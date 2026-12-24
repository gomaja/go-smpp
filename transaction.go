package gosmpp

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

type transactionPhase uint8

const (
	created transactionPhase = iota
	reserved
	queuedForWrite
	transmitting
	written
	responseReceived
)

type transactionResult struct {
	response pdu.PDU
	err      error
}

// The owner lock protects both indexes, phase changes and completion. A
// completed identity can remain in requests for backend repair only.
type transaction struct {
	phase  transactionPhase
	waiter chan transactionResult
	stored bool
}

func responseMatchesExpected(p pdu.PDU, expected data.CommandIDType) bool {
	// SMPP v3.4 §§4.3.1, 5.1.4. A nack identifies no original command.
	if p == nil {
		return false
	}
	id := p.GetHeader().CommandID
	return id == expected || id == data.GENERIC_NACK
}

func (t *transmittable) terminalError() error {
	if cause := t.cause.Load(); cause != nil {
		return *cause
	}
	return ErrConnectionClosing
}

func (t *transmittable) setCause(err error) {
	if err != nil {
		t.cause.CompareAndSwap(nil, &err)
	}
}

// SMPP v3.4 §5.1.4 and v5 §2.6. Keep sequence ownership after an
// asynchronous write or cancelled transmitted request without retaining the PDU
// or charging the request window.
type asyncReservation struct {
	expected data.CommandIDType
	dropLate bool
}

func (s *requestOwnerState) inUse(n int32) bool {
	_, reserved := s.bySequence[n]
	_, pending := s.asyncPending[n]
	return reserved || pending || n == s.probe
}

// SMPP v3.4 §5.1.4 and v5 §2.6. Budget every admission for a
// possible timeout. Moving a request from bySequence to asyncPending
// then never needs to evict a sequence still visible to the peer.
func (s *requestOwnerState) sequenceFull() bool {
	return len(s.bySequence)+len(s.asyncPending) >= max(4096, 4*cap(s.permits))
}

func (s *requestOwnerState) beginAsyncLocked(r Request, dropLate bool) {
	s.releaseSequence(r)
	s.retainSequenceLocked(r.GetSequenceNumber(), r.Expected, dropLate)
}

func (s *requestOwnerState) retainSequenceLocked(n int32, expected data.CommandIDType, dropLate bool) {
	if s.asyncPending == nil {
		s.asyncPending = make(map[int32]asyncReservation)
	}
	s.asyncPending[n] = asyncReservation{expected: expected, dropLate: dropLate}
}

func (t *transmittable) nextLocked(s *requestOwnerState) (int32, error) {
	// Allow one probe and one free candidate beyond the reservations.
	for range len(s.bySequence) + len(s.asyncPending) + 2 {
		n, err := t.generator.Next()
		if err != nil {
			return 0, err
		}
		if n <= 0 {
			return 0, ErrSequenceExhausted
		}
		if !s.inUse(n) {
			return n, nil
		}
	}
	return 0, ErrSequenceExhausted
}

func (t *transmittable) pressure(n int32, err error) {
	if h := t.settings.Observability.Hooks.OnWindowPressure; h != nil {
		invokeExternalCallback(&t.callbacks, func() {
			h(WindowEvent{SessionID(t.owner), n, t.settings.metrics.RequestsOutstanding.Load(), safeError(err)})
		})
	}
}

func (t *transmittable) highWater(n int32) {
	if limit := t.settings.SequenceHighWater; limit > 0 {
		if n < limit {
			t.warned.Store(false)
		} else if !t.warned.Swap(true) {
			t.pressure(n, nil)
		}
	}
}

func (t *transmittable) nextSequence() (int32, error) {
	t.trackRequestOwner()
	s := t.ownerState
	s.mu.Lock()
	n, err := t.nextLocked(s)
	s.mu.Unlock()
	return n, err
}

func (t *transceivable) NextSequence() (int32, error) {
	if !t.isAlive() {
		return 0, ErrConnectionClosing
	}
	n, err := t.out.nextSequence()
	if err == nil {
		t.out.highWater(n)
	}
	return n, err
}

func (t *transmittable) reserveSequence(p pdu.PDU, track bool, waiter chan transactionResult) (Request, error) {
	t.trackRequestOwner()
	s := t.ownerState
	s.mu.Lock()
	n := p.GetSequenceNumber()
	assign := n <= 0 || t.settings.SequenceMode == SequenceAlwaysAssign
	if !assign && s.inUse(n) {
		s.mu.Unlock()
		return Request{}, ErrSequenceInUse
	}
	if s.sequenceFull() {
		s.mu.Unlock()
		return Request{}, ErrSequenceExhausted
	}
	if assign {
		var err error
		n, err = t.nextLocked(s)
		if err != nil {
			s.mu.Unlock()
			return Request{}, err
		}
		p.SetSequenceNumber(n)
	}
	// A synchronous caller may reuse its sequence after Request returns,
	// while MarkWritten or Delete is still running (SMPP v3.4 §5.1.4).
	// Keep the concrete type for stores and their window accounting.
	if waiter != nil && t.tracks(p) {
		p = storedRequestCopy(p)
	}
	r := t.newRequest(p)
	if track {
		if err := s.rememberLocked(r, waiter, t.tracks(p)); err != nil {
			s.mu.Unlock()
			return Request{}, err
		}
	} else {
		s.bySequence[n] = r.ID
	}
	s.mu.Unlock()
	if assign {
		t.highWater(n)
	}
	return r, nil
}

// Only the header needs independent storage. As with Submit, the caller
// must leave shared payloads untouched while the store owns a reservation.
func storedRequestCopy(p pdu.PDU) pdu.PDU {
	switch c := p.(type) {
	case *pdu.SubmitSM:
		return new(*c)
	case *pdu.DeliverSM:
		return new(*c)
	case *pdu.DataSM:
		return new(*c)
	case *pdu.SubmitMulti:
		return new(*c)
	case *pdu.EnquireLink:
		return new(*c)
	case *pdu.QuerySM:
		return new(*c)
	case *pdu.ReplaceSM:
		return new(*c)
	case *pdu.CancelSM:
		return new(*c)
	default:
		// A custom PDU may contain locks and cannot be copied generically.
		return p
	}
}

func (s *requestOwnerState) rememberLocked(r Request, waiter chan transactionResult, stored bool) error {
	s.lineage.mu.Lock()
	full := s.lineage.unresolved >= s.lineage.limit()
	s.lineage.mu.Unlock()
	if full {
		return ErrRequestCleanupFull
	}
	n := r.GetSequenceNumber()
	if s.inUse(n) {
		return ErrSequenceInUse
	}
	if !stored && waiter != nil {
		s.admitted[r.ID] = struct{}{}
	}
	s.bySequence[n] = r.ID
	s.requests[r.ID] = ownedRequest{Request: r, transaction: transaction{phase: reserved, waiter: waiter, stored: stored}}
	s.metrics.RequestsOutstanding.Add(1)
	return nil
}

func (s *requestOwnerState) releaseSequence(r Request) {
	if n := r.GetSequenceNumber(); s.bySequence[n] == r.ID {
		delete(s.bySequence, n)
	}
}

func (t *transmittable) releaseTransient(r Request) {
	if r.ID == 0 {
		return
	}
	s := t.ownerState
	s.mu.Lock()
	s.releaseSequence(r)
	s.mu.Unlock()
}

func (t *transmittable) requestError(p pdu.PDU, outcome RequestOutcome, started bool, err error) *RequestError {
	e := &RequestError{SessionID: SessionID(t.owner), Outcome: outcome, Written: started, Err: err}
	if !isNil(p) {
		h := p.GetHeader()
		e.Sequence = h.SequenceNumber
		e.CommandID = h.CommandID
	}
	return e
}

func (t *transceivable) Request(ctx context.Context, p pdu.PDU) (response pdu.PDU, failure error) {
	if callbackWorkerRegistered(callbackGoroutineID()) {
		return nil, ErrWouldDeadlock
	}
	out := t.out
	if hook := out.settings.Observability.Hooks.OnRequest; hook != nil {
		defer func() {
			if failure == nil || response != nil {
				return
			}
			var e *RequestError
			if errors.As(failure, &e) {
				invokeExternalCallback(&out.callbacks, func() {
					hook(RequestEvent{SessionID: e.SessionID, Sequence: e.Sequence, CommandID: e.CommandID, Outcome: e.Outcome, Written: e.Written, Err: safeError(e.Err)})
				})
			}
		}()
	}
	if isNil(ctx) || isNil(p) || uint32(p.GetHeader().CommandID)&0x80000000 != 0 || expectedResponse(p) == 0 {
		return nil, out.requestError(p, OutcomeRejected, false, errors.New("a context and a response-bearing request are required"))
	}
	waiter := make(chan transactionResult, 1)
	r, err := out.submit(ctx, p, submitChecked, waiter)
	if err != nil {
		outcome := OutcomeRejected
		switch {
		case errors.Is(err, pdu.ErrEncode):
			outcome = OutcomeEncodeError
		case ctx.Err() != nil:
			outcome = OutcomeCancelledBeforeWrite
			err = ctx.Err()
		case errors.Is(err, ErrConnectionClosing):
			outcome = OutcomeSessionClosed
			err = out.terminalError()
		}
		return nil, out.requestError(p, outcome, false, err)
	}
	select {
	case result := <-waiter:
		return result.response, result.err
	case <-ctx.Done():
		out.failNative(r, OutcomeCancelledBeforeWrite, ctx.Err())
		result := <-waiter
		return result.response, result.err
	}
}

// claimLocked transfers completion to one contender and releases local
// admission even if the backend cannot acknowledge a subsequent deletion.
func (s *requestOwnerState) claimLocked(cur ownedRequest) {
	s.releasePermit(cur.ID)
	s.releaseSequence(cur.Request)
	s.metrics.RequestsOutstanding.Add(-1)
	if countsInWindow(cur.Request) {
		s.written--
	}
	cur.completed = true
	cur.transmitting = false
	cur.phase = responseReceived
	cur.WrittenAt = time.Time{}
	cur.waiter = nil
	s.requests[cur.ID] = cur
}

func (t *transmittable) failNative(r Request, outcome RequestOutcome, cause error) bool {
	claimed, _ := t.failNativeChecked(r, outcome, cause)
	return claimed
}

func (t *transmittable) failNativeChecked(r Request, outcome RequestOutcome, cause error) (claimed, native bool) {
	t.trackRequestOwner()
	s := t.ownerState
	s.mu.Lock()
	cur, ok := s.requests[r.ID]
	if !ok || r.Owner != t.owner || cur.Key() != r.Key() {
		s.mu.Unlock()
		return false, false
	}
	native = cur.waiter != nil
	if !native || cur.completed || cur.uncertain {
		s.mu.Unlock()
		return false, native
	}
	if !s.alive || t.stopCtx.Err() != nil || t.stopping() {
		s.mu.Unlock()
		return false, true
	}
	wasTransmitting := cur.transmitting
	if outcome == OutcomeCancelledBeforeWrite && wasTransmitting {
		outcome = OutcomeCancelledAfterWrite
	}
	s.claimLocked(cur)
	if wasTransmitting && outcome != OutcomeWriteError && cur.Expected != 0 {
		// The peer may still send a delayed reply; prevent immediate sequence
		// reuse until that reply arrives or the generation ends (SMPP v3.4 §5.1.4).
		s.beginAsyncLocked(cur.Request, true)
	}
	if cur.stored {
		// Retain cleanup identity outside the failed-admission uncertainty cap
		// so accepted rows are never orphaned if deletion fails or races.
		s.retainCloseLocked(cur.Request)
	}
	if outcome == OutcomeWriteError {
		cur.transmitting = false
	}
	s.mu.Unlock()
	t.deliverFailure(cur, outcome, cause)
	return true, true
}

func (t *transmittable) deliverFailure(cur ownedRequest, outcome RequestOutcome, cause error) {
	t.settings.metrics.RequestsAbandoned.Add(1)
	if !cur.stored {
		forgetRequest(cur.Request)
	}
	err := t.requestError(cur.PDU, outcome, cur.transmitting, cause)
	cur.waiter <- transactionResult{err: err}
	if cur.stored && outcome != OutcomeSessionClosed {
		if _, delErr := t.deleteRequest(cur.Request); delErr != nil {
			t.lineage.orphaned.Store(true)
			t.reportStoreError(delErr)
			t.reclaimDeadRequests()
		}
	}
}

// Take every outstanding native claim in a single critical section. No
// callback or remote operation is allowed to hold up shutdown arbitration.
func (t *transmittable) closeNative() {
	t.trackRequestOwner()
	s := t.ownerState
	var pending []ownedRequest
	s.mu.Lock()
	for _, cur := range s.requests {
		if cur.waiter != nil && cur.phase >= queuedForWrite {
			s.claimLocked(cur)
			if cur.stored {
				s.retainCloseLocked(cur.Request)
			}
			pending = append(pending, cur)
		}
	}
	s.mu.Unlock()
	for _, cur := range pending {
		t.deliverFailure(cur, OutcomeSessionClosed, t.terminalError())
	}
}

func (t *transmittable) markQueued(r Request) {
	s := t.ownerState
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.requests[r.ID]; ok {
		cur.phase = queuedForWrite
		s.requests[r.ID] = cur
	}
}

func (t *transmittable) matchResponse(p pdu.PDU, decodeErr error) (ownedRequest, bool) {
	t.trackRequestOwner()
	s := t.ownerState
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.stopping() {
		return ownedRequest{}, false
	}
	n := p.GetSequenceNumber()
	if n == s.probe && n != 0 && p.GetHeader().CommandID == data.ENQUIRE_LINK_RESP && decodeErr == nil {
		s.probe = 0
		s.missed = 0
		return ownedRequest{}, true
	}
	cur, ok := s.requests[s.bySequence[n]]
	if !ok || cur.Owner != t.owner || cur.GetSequenceNumber() != n || !cur.transmitting || cur.completed || !responseMatchesExpected(p, cur.Expected) {
		if pending, exists := s.asyncPending[n]; exists && responseMatchesExpected(p, pending.expected) {
			delete(s.asyncPending, n)
			if pending.dropLate {
				// Late reply to a cancelled or expired request: consume on
				// non-windowed transports so it never reaches unrelated handlers;
				// windowed transports still surface it via OnUnexpectedPduResponse.
				if t.settings.WindowedRequestTracking == nil {
					s.metrics.UnexpectedResponses.Add(1)
					return ownedRequest{}, true
				}
				return ownedRequest{}, false
			}
			// The application still owns delivery of this response.
			return ownedRequest{transaction: transaction{phase: responseReceived}}, false
		}
		// A command mismatch on a native sequence is still unexpected
		// when no application window is configured.
		return cur, false
	}
	s.claimLocked(cur)
	return cur, true
}

func (t *transmittable) complete(cur ownedRequest, p pdu.PDU, decodeErr error, at time.Time) time.Duration {
	var rtt time.Duration
	if !cur.WrittenAt.IsZero() {
		rtt = max(0, at.Sub(cur.WrittenAt))
	}
	outcome := OutcomeCompleted
	cause := decodeErr
	if cause != nil {
		outcome = OutcomeDecodeError
	} else if p.IsGNack() {
		outcome = OutcomeGenericNack
		cause = ErrGenericNack
	}
	t.settings.metrics.RequestsCompleted.Add(1)
	// Capture metadata and finish local housekeeping before waking a
	// synchronous caller. Store operations still run after notification.
	header := cur.GetHeader()
	if !cur.stored {
		forgetRequest(cur.Request)
	}
	if cur.waiter != nil {
		result := transactionResult{response: p}
		if cause != nil {
			result.err = t.requestError(cur.PDU, outcome, true, cause)
		}
		cur.waiter <- result
	} else if h := t.settings.OnExpectedPduResponse; h != nil {
		// Application completion is independent of backend response latency.
		invokeCallback(&t.callbacks, func() { h(Response{PDU: p, OriginalRequest: cur.Request, Err: decodeErr}) })
	}
	if cur.stored {
		ctx, cancel := context.WithTimeout(context.Background(), t.settings.StoreAccessTimeOut)
		row, found, err := t.requestStore.Get(ctx, cur.Key())
		if err == nil && !found {
			err = ctx.Err()
		}
		cancel()
		if err == nil && found && sameReservation(row, cur.Request) && row.Key() == cur.Key() {
			ctx, cancel = context.WithTimeout(context.Background(), t.settings.StoreAccessTimeOut)
			_, err = t.requestStore.Delete(ctx, cur.Request)
			cancel()
		}
		if err != nil {
			abandonRequest(cur.Request)
			t.reportStoreError(err)
		} else {
			forgetRequest(cur.Request)
		}
	}
	if h := t.settings.Observability.Hooks.OnRequest; h != nil {
		h(RequestEvent{SessionID(t.owner), header.CommandID, header.SequenceNumber, true, rtt, outcome, safeError(cause)})
	}

	return rtt
}

func (t *transmittable) takeBytes(ctx context.Context, n int64, try bool, caller *uint64) error {
	maxBytes := t.settings.MaxPendingBytes
	if maxBytes > 0 && n > maxBytes {
		return ErrPendingBytesLimit
	}
	for {
		t.bytesMu.Lock()
		if maxBytes == 0 || n <= maxBytes-t.pendingBytes {
			t.pendingBytes += n
			t.settings.metrics.PendingBytes.Add(n)
			t.bytesMu.Unlock()
			return nil
		}
		if try {
			t.bytesMu.Unlock()
			return ErrPendingBytesLimit
		}
		if t.bytesChanged == nil {
			t.bytesChanged = make(chan struct{})
		}
		changed := t.bytesChanged
		t.bytesMu.Unlock()
		release, allowed := t.beginSubmitWait(caller, true)
		if !allowed {
			return ErrSubmitQueueFull
		}
		select {
		case <-changed:
			release()
		case <-ctx.Done():
			release()
			return ctx.Err()
		case <-t.stopped:
			release()
			return ErrConnectionClosing
		}
	}
}

func (t *transmittable) releaseBytes(n int64) {
	t.bytesMu.Lock()
	defer t.bytesMu.Unlock()
	t.pendingBytes -= n
	t.settings.metrics.PendingBytes.Add(-n)
	if t.bytesChanged != nil {
		close(t.bytesChanged)
		t.bytesChanged = nil
	}
}

func expectedResponse(p pdu.PDU) data.CommandIDType {
	if p.CanResponse() {
		// SMPP v3.4 §5.1.2, Table 5-1. Response IDs set bit 31.
		// Preserve the GetResponse contract for custom commands.
		switch id := p.GetHeader().CommandID; id {
		case data.BIND_RECEIVER, data.BIND_TRANSMITTER, data.BIND_TRANSCEIVER, data.UNBIND,
			data.SUBMIT_SM, data.SUBMIT_MULTI, data.DELIVER_SM, data.DATA_SM, data.QUERY_SM,
			data.CANCEL_SM, data.REPLACE_SM, data.ENQUIRE_LINK:
			return data.CommandIDType(uint32(id) | 0x80000000)
		}
		if resp := p.GetResponse(); !isNil(resp) {
			return resp.GetHeader().CommandID
		}
	}
	return 0
}

func (t *transmittable) now() time.Time {
	if t.settings.now != nil {
		return t.settings.now()
	}
	return time.Now()
}

// The writer also schedules probes. A blocked application or probe write
// must therefore have its own transport deadline when monitoring is on.
func (s Settings) writeLimit() (time.Duration, bool) {
	k := s.Keepalive
	if k.Interval > 0 && (k.MaxMissed > 0 || k.ResponseLimit > 0) {
		limit := k.ResponseLimit
		if limit == 0 {
			limit = k.Interval
		}
		if s.WriteTimeout <= 0 || limit < s.WriteTimeout {
			return limit, true
		}
	}
	return s.WriteTimeout, false
}

func (t *transmittable) writeFrame(frame []byte, begin func() bool) (int, error) {
	limit, guard := t.settings.writeLimit()
	n, err := t.conn.writeFrameWithTimeout(frame, limit, begin)
	if guard && err != nil && !t.stopping() {
		if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
			err = errors.Join(ErrKeepaliveTimeout, err)
			t.setCause(err)
		}
	}
	return n, err
}

// keepalive runs on the writer. Housekeeping owns one independent slot and
// never visits the application store (SMPP v3.4 §§4.11, 5.1.4).
func (t *transmittable) keepalive(now time.Time) bool {
	k := t.settings.Keepalive
	if t.stopping() {
		return true
	}
	if k.Interval <= 0 {
		return false
	}
	limit := k.ResponseLimit
	if limit == 0 {
		limit = k.Interval
	}
	s := t.ownerState
	s.mu.Lock()
	if s.probe != 0 {
		if now.Sub(s.probeAt) < limit {
			s.mu.Unlock()
			return false
		}
		s.missed++
		t.settings.metrics.EnquireTimeouts.Add(1)
		if k.MaxMissed > 0 && s.missed >= k.MaxMissed {
			s.mu.Unlock()
			t.setCause(ErrKeepaliveTimeout)
			t.closing(ConnectionIssue)
			return true
		}
		// A delayed enquire_link_resp must not acknowledge a later
		// probe or an application enquiry with the same sequence.
		if s.sequenceFull() {
			s.mu.Unlock()
			t.setCause(ErrSequenceExhausted)
			t.closing(ConnectionIssue)
			return true
		}
		s.retainSequenceLocked(s.probe, data.ENQUIRE_LINK_RESP, true)
		s.probe = 0
	}
	if now.Sub(s.probeAt) < k.Interval || k.IdleOnly && now.Sub(time.Unix(0, t.activity.Load())) < k.Interval {
		s.mu.Unlock()
		return false
	}
	n, err := t.nextLocked(s)
	if err == nil {
		s.probe = n
		s.probeAt = now
	}
	s.mu.Unlock()
	if err != nil {
		t.setCause(err)
		t.closing(ConnectionIssue)
		return true
	}
	t.highWater(n)
	packet := pdu.NewEnquireLink()
	packet.SetSequenceNumber(n)
	start := time.Now()
	frame, err := t.conn.encodeFrame(packet)
	var wrote int
	if err == nil {
		wrote, err = t.writeFrame(frame, func() bool { return !t.stopping() })
		if errors.Is(err, ErrKeepaliveTimeout) {
			t.settings.metrics.EnquireTimeouts.Add(1)
		}
	}
	at := time.Now()
	if t.stopping() && errors.Is(err, ErrConnectionClosing) {
		// A terminal reply owns the socket. A skipped probe must not close it.
		return true
	}
	if err == nil {
		t.activity.Store(t.now().UnixNano())
	}
	t.observeWrite(packet.GetHeader(), wrote, err, time.Time{}, start, at)
	return t.check(packet, wrote, err)
}
