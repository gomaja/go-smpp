package gosmpp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

var (
	ErrConnectionClosing   = errors.New("connection is closing, can not send PDU to SMSC")
	ErrUnbindRequiresClose = errors.New("use Close to unbind the session")
	ErrWindowsFull         = errors.New("window full")
	// ErrSubmitQueueFull rejects a callback submission that cannot safely wait
	// for queue or application-window capacity without blocking library workers.
	ErrSubmitQueueFull = errors.New("submission capacity unavailable in callback")
	// ErrRequestCleanupFull rejects tracked work while a session already retains
	// 1024 unresolved reservation identities. Recovery must settle some first.
	ErrRequestCleanupFull = errors.New("request cleanup backlog is full")
)

var connectionGeneration atomic.Uint64
var requestIdentity atomic.Uint64

type outboundPDU struct {
	ctx             context.Context
	frame           []byte
	encodeErr       error
	queuedAt        time.Time
	native, tracked bool
	pdu             pdu.PDU
	request         Request
	reserved        bool
}

type transmittable struct {
	stopCtx         context.Context
	cancelStore     context.CancelFunc
	generator       SequenceGenerator
	warned          atomic.Bool
	cause           atomic.Pointer[error]
	activity        atomic.Int64
	keepaliveGate   <-chan struct{}
	bytesMu         sync.Mutex
	pendingBytes    int64
	bytesChanged    chan struct{}
	cleanupOnce     sync.Once
	cleanupDeadline time.Time
	callbacks       callbackScope
	settings        Settings
	wg              sync.WaitGroup
	reclaimWG       sync.WaitGroup
	writerID        atomic.Uint64
	ownerOnce       sync.Once
	ownerState      *requestOwnerState
	reclaimMu       sync.Mutex
	reclaimRunning  bool
	nextReclaim     time.Time
	input           chan outboundPDU
	queueSpace      chan struct{}
	conn            *Connection
	started         chan struct{}
	startOnce       sync.Once
	aliveState      int32
	pendingWrite    int32
	requestStore    RequestStore
	indexedStore    bool
	owner           uint64
	lineage         *requestLineage
	submitMu        sync.Mutex
	submitWG        sync.WaitGroup
	stopOnce        sync.Once
	stopped         chan struct{}
	done            chan struct{}
	closeErr        error
	requestClose    func(State)
	onWriteFailure  func(error)
	lastEnquiry     Request // Writer-owned, for successive application enquiries only.
}

func newTransmittable(conn *Connection, settings Settings, requestStore RequestStore) *transmittable {
	if settings.metrics == nil {
		settings.metrics = &metrics{}
	}
	size := settings.SubmitQueueSize
	if size <= 0 {
		size = 64
	}
	var id SessionID
	var gen SequenceGenerator
	if conn != nil {
		id = conn.id
		gen = conn.generator
	}
	if id == 0 {
		id = nextSessionID()
	}
	if gen == nil && settings.NewSequenceGenerator != nil {
		gen = settings.NewSequenceGenerator()
	}
	if isNil(gen) {
		gen = NewSequenceGenerator(1)
	}
	owner := uint64(id)
	t := &transmittable{
		generator: gen, owner: owner, requestStore: requestStore,
		indexedStore: sameRequestStore(requestStore, requestStore),
		lineage:      &requestLineage{id: owner, maxUnresolved: settings.MaxUnresolvedRequests},
		settings:     settings, conn: conn,
		input: make(chan outboundPDU, size), queueSpace: make(chan struct{}, size),
		started: make(chan struct{}), stopped: make(chan struct{}), done: make(chan struct{}),
	}
	t.stopCtx, t.cancelStore = context.WithCancel(context.Background())
	t.activity.Store(t.now().UnixNano())
	return t
}

func (t *transmittable) stopping() bool { return atomic.LoadInt32(&t.aliveState) != Alive }

// halt closes admission and resolves native waiters without interrupting
// a terminal response that still owns the transport.
func (t *transmittable) halt(cause error) {
	t.submitMu.Lock()
	if !t.stopping() {
		t.setCause(cause)
		atomic.StoreInt32(&t.aliveState, Closed)
		close(t.stopped)
	}
	t.submitMu.Unlock()
	t.closeNative()
}

func (t *transmittable) stop(state State) {
	t.stopOnce.Do(func() {
		t.halt(ErrConnectionClosing)
		t.cancelStore()
		// Interrupt pending transport operations before waiting for either worker.
		if state != StoppingProcessOnly {
			if state == ExplicitClosing {
				t.conn.tryUnbind(t.nextSequence)
			}
			t.closeErr = t.conn.Close()
		} else {
			_ = t.conn.SetWriteDeadline(time.Now())
		}
		go func() {
			defer close(t.done)
			defer func() {
				if t.callbacks.parent == nil && !t.lineage.managed {
					t.lineage.markLineageClosed()
				}
			}()
			defer registerCallbackWorker(&t.callbacks)()
			t.awaitStarted()
			t.submitWG.Wait()
			close(t.input)
			t.wg.Wait()
			t.reclaimWG.Wait()
			t.drain()
			t.flushRequests()
			if t.settings.OnClosed != nil {
				invokeCallback(&t.callbacks, func() { t.settings.OnClosed(state) })
			}
		}()
	})
}

func (t *transmittable) close(state State) error {
	t.stop(state)
	if !joinCallbackScope(&t.callbacks, t.done) {
		return nil
	}
	return t.closeErr
}

func (t *transmittable) closing(state State) {
	if t.requestClose != nil {
		t.requestClose(state)
	} else {
		t.stop(state)
	}
}

type submitMode uint8

const (
	// submitAsync delivers encoding errors through the writer callback.
	submitAsync submitMode = iota
	submitChecked
	submitTry
)

func (t *transmittable) Submit(p pdu.PDU) error { return t.SubmitContext(context.Background(), p) }
func (t *transmittable) SubmitContext(ctx context.Context, p pdu.PDU) error {
	_, err := t.submit(ctx, p, submitAsync, nil)
	return err
}

func (t *transceivable) TrySubmit(p pdu.PDU) error {
	_, err := t.out.submit(context.Background(), p, submitTry, nil)
	return err
}

func (t *transmittable) submit(ctx context.Context, p pdu.PDU, mode submitMode, waiter chan transactionResult) (r Request, err error) {
	try := mode == submitTry
	if isNil(ctx) {
		return r, errors.New("nil context")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	t.submitMu.Lock()
	if atomic.LoadInt32(&t.aliveState) != Alive {
		t.submitMu.Unlock()
		return r, ErrConnectionClosing
	}
	t.submitWG.Add(1)
	atomic.AddInt32(&t.pendingWrite, 1)
	t.submitMu.Unlock()
	defer t.submitWG.Done()
	defer atomic.AddInt32(&t.pendingWrite, -1)
	if isNil(p) {
		return r, errors.New("nil PDU")
	}
	// SMPP v3.4 §4.2, v5 §§2.3.5–6. Only the terminal path can
	// deregister a session and exclude later traffic.
	id := p.GetHeader().CommandID
	if id == data.UNBIND {
		return r, ErrUnbindRequiresClose
	}
	if !t.conn.clientMaySend(id) {
		return r, pdu.ErrInvalidPDU
	}
	if err = t.conn.validateOptionalParameters(p); err != nil {
		return r, err
	}
	stored := t.tracks(p)
	track := stored || waiter != nil
	q := outboundPDU{ctx: ctx, pdu: p, native: waiter != nil, tracked: track}
	var caller uint64
	if uint32(id)>>31 == 0 {
		if stored && t.lineage.orphaned.Load() {
			t.reclaimDeadRequests()
		}
		native := !stored && waiter != nil
		if native || (try && !stored && p.CanResponse()) {
			t.trackRequestOwner()
			if err = t.takePermit(ctx, p.GetSequenceNumber(), &caller, try); err != nil {
				return
			}
			if t.stopping() || ctx.Err() != nil {
				<-t.ownerState.permits
				if t.stopping() {
					return r, ErrConnectionClosing
				}
				return r, ctx.Err()
			}
			if !native {
				defer func() { <-t.ownerState.permits }()
			}
		}
		r, err = t.reserveSequence(p, track, waiter)
		if err != nil {
			if native {
				<-t.ownerState.permits
			}
			return
		}
		q.request = r
		q.pdu = r.PDU
		defer func() {
			if err == nil {
				return
			}
			if !track {
				t.releaseTransient(r)
				return
			}
			if !q.reserved {
				forgetRequest(r)
				return
			}
			releaseRequestPermit(r)
			if waiter != nil && atomic.LoadInt32(&t.aliveState) != Alive {
				abandonRequest(r)
				return
			}
			_, cleanupErr := t.deleteRequest(r)
			if cleanupErr != nil {
				abandonRequest(r)
				t.settings.metrics.StoreErrors.Add(1)
				err = errors.Join(err, cleanupErr)
			}
		}()
	}
	if waiter != nil && r.ID == 0 {
		return r, errors.New("request has no sequence reservation")
	}
	q.frame, q.encodeErr = t.conn.encodeFrame(p)
	if q.encodeErr != nil {
		t.settings.metrics.EncodeErrors.Add(1)
		if t.settings.Observability.Hooks.OnError != nil || t.settings.Observability.Logger != nil {
			invokeExternalCallback(&t.callbacks, func() { t.settings.Observability.failure(SessionID(t.owner), q.encodeErr) })
		}
		if mode != submitAsync {
			return r, q.encodeErr
		}
	}
	if err = t.takeBytes(ctx, int64(len(q.frame)), try, &caller); err != nil {
		return
	}
	defer func() {
		if err != nil {
			t.releaseBytes(int64(len(q.frame)))
		}
	}()
	if track {
		_, enquiry := p.(*pdu.EnquireLink)
		if stored && (!enquiry || waiter != nil) {
			if _, err = t.acquireRequestPermit(ctx, r, &caller, try); err != nil {
				return
			}
		}
		if try && stored && !enquiry {
			storeCtx, cancel := context.WithTimeout(ctx, t.settings.StoreAccessTimeOut)
			foreign, countErr := t.requestStore.WrittenLength(storeCtx, t.owner)
			cancel()
			if countErr != nil {
				t.settings.metrics.StoreErrors.Add(1)
				return r, countErr
			}
			if foreign+t.writtenCount() >= t.settings.MaxWindowSize {
				t.settings.metrics.WindowFull.Add(1)
				t.pressure(r.GetSequenceNumber(), ErrWindowsFull)
				return r, ErrWindowsFull
			}
		}
		if try && len(t.input) == cap(t.input) {
			return r, ErrSubmitQueueFull
		}
		if stored {
			storeCtx, cancel := context.WithTimeout(ctx, t.settings.StoreAccessTimeOut)
			q.reserved = true
			stop := context.AfterFunc(t.stopCtx, cancel)
			err = t.reserveStore(storeCtx, r, q.frame)
			stop()
			cancel()
			if err != nil && atomic.LoadInt32(&t.aliveState) != Alive {
				err = ErrConnectionClosing
			}
			if err != nil {
				if errors.Is(err, ErrSequenceInUse) {
					q.reserved = false
				} else {
					abandonRequest(r)
					t.settings.metrics.StoreErrors.Add(1)
				}
				return
			}
		}
	}
	q.queuedAt = time.Now()
	if admitted, e := t.tryEnqueue(ctx, q); admitted || e != nil {
		return r, e
	}
	if try {
		return r, ErrSubmitQueueFull
	}
	release, allowed := t.beginSubmitWait(&caller, false)
	if !allowed {
		return r, ErrSubmitQueueFull
	}
	defer release()
	for {
		select {
		case <-t.stopped:
			return r, ErrConnectionClosing
		case <-ctx.Done():
			return r, ctx.Err()
		case <-t.queueSpace:
		}
		if admitted, e := t.tryEnqueue(ctx, q); admitted || e != nil {
			if !admitted {
				t.signalQueueSpace()
			}
			return r, e
		}
	}
}

// Admission and stop use the same lock. A select containing both a queue send
// and a closed stop channel can choose the send after the writer drains, so
// capacity notifications must retry this nonblocking operation instead.
func (t *transmittable) tryEnqueue(ctx context.Context, queued outboundPDU) (bool, error) {
	t.submitMu.Lock()
	defer t.submitMu.Unlock()
	if atomic.LoadInt32(&t.aliveState) != Alive {
		return false, ErrConnectionClosing
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(t.input) == cap(t.input) {
		return false, nil
	}
	if queued.tracked {
		t.markQueued(queued.request)
	}
	t.settings.metrics.queued()
	t.input <- queued
	return true, nil
}

func (t *transmittable) signalQueueSpace() {
	select {
	case t.queueSpace <- struct{}{}:
	default:
	}
}

func (t *transmittable) start() {
	t.startOnce.Do(func() {
		defer close(t.started)
		if atomic.LoadInt32(&t.aliveState) != Alive {
			return
		}
		t.trackRequestOwner()
		t.wg.Add(1)
		go func() {
			defer t.wg.Done()
			id := callbackGoroutineID()
			defer registerCallbackWorkerID(&t.callbacks, id)()
			t.writerID.Store(id)
			defer t.writerID.Store(0)
			t.loop()
		}()
	})
}

func (t *transmittable) awaitStarted() { t.start(); <-t.started }

func (t *transmittable) submitError(p pdu.PDU, err error) {
	if p != nil && t.settings.OnSubmitError != nil {
		invokeCallback(&t.callbacks, func() { t.settings.OnSubmitError(p, err) })
	}
}

func (t *transmittable) drain() {
	for queued := range t.input {
		t.settings.metrics.dequeued()
		t.signalQueueSpace()
		t.discardQueued(queued)
	}
}

func (t *transmittable) cleanupContext() (context.Context, context.CancelFunc) {
	t.cleanupOnce.Do(func() {
		budget := t.settings.CleanupTimeout
		if budget == 0 {
			budget = t.settings.StoreAccessTimeOut
		}
		t.cleanupDeadline = time.Now().Add(budget)
	})
	return context.WithDeadline(context.Background(), t.cleanupDeadline)
}

func (t *transmittable) discardQueued(queued outboundPDU) {
	t.releaseBytes(int64(len(queued.frame)))
	if !queued.tracked {
		t.releaseTransient(queued.request)
	}
	if queued.native {
		return
	}
	if queued.reserved {
		releaseRequestPermit(queued.request)
		ctx, cancel := t.cleanupContext()
		defer cancel()
		var removed bool
		err := ctx.Err()
		if err == nil {
			opCtx, opCancel := context.WithTimeout(ctx, t.settings.StoreAccessTimeOut)
			removed, err = t.deleteRequestContext(opCtx, queued.request)
			opCancel()
		}
		if err != nil {
			// Drain owns this unsent completion even if store cleanup needs
			// retrying later. Flush must not issue a second close callback.
			abandonRequest(queued.request)
			t.lineage.orphaned.Store(true)
			t.reportStoreError(err)
		} else if !removed {
			return
		}
	}
	t.submitError(queued.pdu, ErrConnectionClosing)
}

func (t *transmittable) loop() {
	gate := t.keepaliveGate
	var timer *time.Timer
	var tick <-chan time.Time
	k := t.settings.Keepalive
	arm := func() {
		tick = t.settings.tick
		if k.Interval > 0 && tick == nil {
			timer = time.NewTimer(k.Interval)
			tick = timer.C
		}
	}
	if gate == nil {
		arm()
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var cleanupTick <-chan time.Time
	if t.settings.WindowedRequestTracking != nil {
		interval := t.settings.ExpireCheckTimer
		if interval <= 0 {
			interval = time.Second
		}
		cleanupTicker := time.NewTicker(interval)
		defer cleanupTicker.Stop()
		cleanupTick = cleanupTicker.C
	}
	defer t.drain()
	for {
		var queued outboundPDU

		select {
		case <-t.stopped:
			return
		case <-gate:
			gate = nil
			t.activity.Store(t.now().UnixNano())
			arm()
			continue
		case <-cleanupTick:
			if t.lineage.orphaned.Load() || t.pendingStoreCleanup() {
				t.reclaimDeadRequests()
			}
			continue
		case now := <-tick:
			if timer != nil {
				now = t.now()
			}
			if t.keepalive(now) {
				return
			}
			if timer != nil {
				// Wake at the response deadline even when it falls between probe ticks.
				next := now.Add(k.Interval)
				s := t.ownerState
				s.mu.Lock()
				if due := s.probeAt.Add(k.Interval); due.After(now) && due.Before(next) {
					next = due
				}
				if s.probe != 0 && k.ResponseLimit > 0 {
					if expires := s.probeAt.Add(k.ResponseLimit); expires.Before(next) {
						next = expires
					}
				}
				s.mu.Unlock()
				timer.Reset(next.Sub(t.now()))
			}
			continue
		case next, ok := <-t.input:
			if !ok {
				return
			}
			t.settings.metrics.dequeued()
			t.signalQueueSpace()
			queued = next
		}
		p := queued.pdu
		if p == nil {
			continue
		}
		if atomic.LoadInt32(&t.aliveState) != Alive {
			t.discardQueued(queued)
			return
		}
		n, err := t.writeQueued(queued)
		if t.stopping() && n == 0 && errors.Is(err, ErrConnectionClosing) {
			// The reader may still be writing a terminal response.
			if !queued.native {
				t.submitError(p, err)
			}
			return
		}
		if !queued.native && n == 0 && queued.ctx != nil && err != nil && errors.Is(err, queued.ctx.Err()) {
			if _, completed := errors.AsType[*completedRequestError](err); !completed {
				t.submitError(p, err)
			}
			continue
		}
		if queued.native && err != nil {
			if n > 0 || t.conn.writeFailed.Load() || errors.Is(err, ErrKeepaliveTimeout) {
				t.setCause(err)
				t.closing(ConnectionIssue)
				return
			}
			continue
		}
		if t.check(p, n, err) {
			return
		}
	}
}

func (t *transmittable) check(p pdu.PDU, n int, err error) (closing bool) {
	if err == nil {
		return false
	}
	if t.stopping() && t.onWriteFailure == nil {
		err = errors.Join(ErrConnectionClosing, err)
	}
	// Encoding and a full window reject one PDU without damaging the stream.
	closing = n > 0 || (!errors.Is(err, ErrWindowsFull) && !errors.Is(err, ErrSequenceInUse) && !errors.Is(err, ErrRequestCleanupFull) && !errors.Is(err, pdu.ErrEncode))
	if _, completed := errors.AsType[*completedRequestError](err); !completed {
		t.submitError(p, err)
	}
	if closing {
		t.setCause(err)
		t.closing(ConnectionIssue)
	}
	return closing
}

func (t *transmittable) owns(request Request) bool {
	return request.Owner == 0 || request.Owner == t.owner
}

func (t *transmittable) flushRequests() {
	defer t.retireRequestOwner()
	if t.settings.WindowedRequestTracking == nil {
		return
	}
	// Local bookkeeping is outside the backend budget. Close completes every
	// accepted request even if List is truncated or deletion cannot finish.
	requests := t.localRequests()
	uncertain := uncertainSnapshot(t.lineage)
	known := make(map[uint64]bool, len(requests))
	for _, request := range requests {
		known[request.ID] = true
	}
	ctx, cancel := t.cleanupContext()
	var completed []Request
	var failures []error
	opCtx, opCancel := context.WithTimeout(ctx, t.settings.StoreAccessTimeOut)
	listed, listErr := t.requestStore.List(opCtx)
	if listErr != nil {
		failures = append(failures, listErr)
	}
	for _, request := range listed {
		// Owned requests come from the ledger. Keep supporting caller-installed
		// legacy entries, which have no local owner identity.
		if request.Owner == 0 || (request.Owner == t.owner && !known[request.ID] && t.lineage.discarded(request)) {
			requests = append(requests, request)
		}
	}
	if err := opCtx.Err(); err != nil {
		failures = append(failures, err)
	}
	opCancel()
	results, _ := t.cleanupRequests(ctx, requests, func(ctx context.Context, request Request) cleanupResult {
		removed, err := t.deleteRequestContext(ctx, request)
		// Completion owns the local claim before checking abandonment. A response
		// whose lookup failed while Delete ran must never be offered for retry.
		return cleanupResult{request: request, err: err, completed: removed && !t.lineage.discarded(request)}
	})
	for _, result := range results {
		if result.err != nil {
			failures = append(failures, result.err)
		}
		if result.completed {
			completed = append(completed, result.request)
		}
	}
	gets := 0
	// Final close is time-bounded, with no background-scan lookup-count cap.
	failures = append(failures, t.resolveUncertainSnapshot(ctx, t.lineage, uncertain, &gets, 0)...)
	if ctx.Err() != nil && len(failures) == 0 {
		failures = append(failures, ctx.Err())
	}
	cancel()
	for _, request := range requests {
		if claimCloseRequest(request) {
			completed = append(completed, request)
		}
	}
	for _, err := range failures {
		t.reportStoreError(err)
	}
	t.settings.metrics.RequestsAbandoned.Add(int64(len(completed)))
	if t.settings.OnClosePduRequest != nil {
		for _, request := range completed {
			invokeCallback(&t.callbacks, func() { t.settings.OnClosePduRequest(request.PDU) })
		}
	}
}

func (t *transmittable) tracks(p pdu.PDU) bool {
	return t.settings.WindowedRequestTracking != nil && t.settings.MaxWindowSize != 0 && isAllowPDU(p)
}

func (t *transmittable) newRequest(p pdu.PDU) Request {
	return Request{PDU: p, Expected: expectedResponse(p), TimeSent: time.Now(), Owner: t.owner, ID: requestIdentity.Add(1), Lineage: t.lineage.id}
}

func (t *transmittable) write(p pdu.PDU) (int, error) {
	return t.writeQueued(outboundPDU{pdu: p})
}

func (t *transmittable) writeQueued(q outboundPDU) (n int, err error) {
	p := q.pdu
	r := q.request
	stored := t.tracks(p)
	tracked := stored || q.native
	held := int64(len(q.frame))
	defer func() {
		if held > 0 {
			t.releaseBytes(held)
		}
	}()
	async := !tracked && r.ID != 0 && p.CanResponse()
	if !tracked && r.ID != 0 {
		defer t.releaseTransient(r)
	}
	if atomic.LoadInt32(&t.aliveState) != Alive && r.ID == 0 {
		return 0, ErrConnectionClosing
	}
	var started, settled bool
	defer func() {
		if settled || err == nil || !tracked || r.ID == 0 {
			return
		}
		if q.native {
			outcome := OutcomeWriteError
			if n > 0 {
				outcome = OutcomePartialWrite
			} else if !started {
				outcome = OutcomeRejected
				if q.ctx != nil && errors.Is(err, q.ctx.Err()) {
					outcome = OutcomeCancelledBeforeWrite
				}
			}
			t.failNative(r, outcome, err)
			return
		}
		if !q.reserved {
			return
		}
		releaseRequestPermit(r)
		claimed, deleteErr := t.deleteRequest(r)
		if deleteErr != nil {
			abandonRequest(r)
			t.reportStoreError(deleteErr)
			err = errors.Join(err, deleteErr)
		} else if !claimed {
			err = &completedRequestError{err}
		}
	}()
	if q.ctx != nil && q.ctx.Err() != nil {
		return 0, q.ctx.Err()
	}
	if q.encodeErr != nil {
		return 0, q.encodeErr
	}
	if q.frame == nil {
		q.frame, err = t.conn.encodeFrame(p)
		if err != nil {
			return
		}
	}
	if atomic.LoadInt32(&t.aliveState) != Alive {
		return 0, ErrConnectionClosing
	}
	_, enquiry := p.(*pdu.EnquireLink)
	if stored {
		ctx, cancel := context.WithTimeout(context.Background(), t.settings.StoreAccessTimeOut)
		defer cancel()
		if t.lineage.orphaned.Load() {
			t.reclaimDeadRequests()
		}
		if !enquiry {
			length, countErr := t.requestStore.WrittenLength(ctx, t.owner)
			if countErr != nil {
				t.settings.metrics.StoreErrors.Add(1)
				return 0, countErr
			}
			if length+t.writtenCount() >= t.settings.MaxWindowSize {
				t.settings.metrics.WindowFull.Add(1)
				t.pressure(p.GetSequenceNumber(), ErrWindowsFull)
				t.reclaimDeadRequests()
				return 0, ErrWindowsFull
			}
		}
		if !q.reserved {
			r = t.newRequest(p)
			if err = t.rememberRequest(r); err != nil {
				return
			}
			q.reserved = true
			if err = t.reserveStore(ctx, r, q.frame); err != nil {
				abandonRequest(r)
				return
			}
		}
		cancel()
		if enquiry && !q.native {
			t.retireEnquiry()
		}
	}
	// The phase changes under the connection write lock, immediately before Write.
	start := time.Now()
	var cancelled error
	n, err = t.writeFrame(q.frame, func() bool {
		// Store access, writer contention and deadline setup can each outlive
		// the caller. Recheck under writeMu before publishing transmission.
		if q.ctx != nil {
			cancelled = q.ctx.Err()
			if cancelled != nil {
				return false
			}
		}
		if tracked || async {
			s := t.ownerState
			s.mu.Lock()
			defer s.mu.Unlock()
			// The owner lock may itself block. Publish only if the
			// caller is still live at this arbitration point.
			if q.ctx != nil {
				cancelled = q.ctx.Err()
			}
			if cancelled != nil || t.stopping() {
				return false
			}
			if tracked && !s.beginTransmissionLocked(r) {
				return false
			}
			if async {
				s.beginAsyncLocked(r, false)
			}
		} else if t.stopping() {
			return false
		}
		started = true
		start = time.Now()
		return true
	})
	if cancelled != nil {
		return 0, cancelled
	}
	at := time.Now()
	if err != nil && started && async {
		s := t.ownerState
		s.mu.Lock()
		delete(s.asyncPending, r.GetSequenceNumber())
		s.mu.Unlock()
	}
	if held > 0 {
		t.releaseBytes(held)
		held = 0
	}
	if err == nil {
		t.activity.Store(t.now().UnixNano())
		if tracked {
			t.rememberWritten(r, at)
		}
		if stored && enquiry && !q.native {
			t.lastEnquiry = r
		}
	}
	if err != nil && t.onWriteFailure != nil {
		if _, skipped := errors.AsType[*completedRequestError](err); !skipped {
			// Settle this write with its known byte count before closing all
			// other waiters. User error and packet hooks may block or call Stop.
			if q.native {
				outcome := OutcomeWriteError
				if n > 0 {
					outcome = OutcomePartialWrite
				}
				settled = t.failNative(r, outcome, err)
			}
			t.onWriteFailure(err)
			if q.native {
				t.settings.Observability.failure(SessionID(t.owner), err)
			}
		}
	}
	if started {
		// A fast response can return ownership of the request header to
		// its caller before Write returns. Observe the immutable wire image.
		h := pdu.ParseHeader([data.PDU_HEADER_SIZE]byte(q.frame))
		t.observeWrite(h, n, err, q.queuedAt, start, at)
	}
	if err != nil {
		var completed *completedRequestError
		if !started && q.native && errors.As(err, &completed) {
			return 0, nil
		}
		if t.stopping() && t.onWriteFailure == nil {
			err = errors.Join(ErrConnectionClosing, err)
		}
		return
	}
	if stored {
		ctx, cancel := context.WithTimeout(context.Background(), t.settings.StoreAccessTimeOut)
		_, markErr := t.requestStore.MarkWritten(ctx, r, at)
		cancel()
		if markErr != nil {
			t.rememberMetadataFailure(r)
			t.lineage.orphaned.Store(true)
			t.reportStoreError(markErr)
			t.reclaimDeadRequests()
		}
	}
	return n, nil
}

func (t *transmittable) observeWrite(h pdu.Header, n int, err error, queued, start, end time.Time) {
	m := t.settings.metrics
	m.BytesWritten.Add(int64(n))
	outcome := OutcomeCompleted
	if err == nil {
		m.PDUsWritten.Add(1)
	} else {
		m.TransportErrors.Add(1)
		outcome = OutcomeWriteError
		if n > 0 {
			outcome = OutcomePartialWrite
		}
	}
	var wait time.Duration
	if !queued.IsZero() {
		wait = start.Sub(queued)
	}
	t.settings.Observability.packet(PDUEvent{SessionID: SessionID(t.owner), Direction: DirectionOutbound, CommandID: h.CommandID, Status: h.CommandStatus, Sequence: h.SequenceNumber, Bytes: n, QueueTime: wait, IOTime: end.Sub(start), Outcome: outcome, Err: err})
}

func (t *transmittable) retireEnquiry() {
	request := t.lastEnquiry
	t.lastEnquiry = Request{}
	if request.PDU == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), t.settings.StoreAccessTimeOut)
	defer cancel()
	removed, err := t.requestStore.Delete(ctx, request)
	if err != nil {
		abandonRequest(request)
		t.reportStoreError(err)
		return
	}
	// Superseding a written enquiry expires its store entry, not its
	// wire sequence (SMPP v3.4 §§4.11, 5.1.4).
	settleReservation(request, removed, true)
}

func isAllowPDU(p pdu.PDU) bool {
	if p.CanResponse() {
		switch p.(type) {
		case *pdu.BindRequest, *pdu.Unbind:
			return false
		}
		return true
	}
	return false
}
