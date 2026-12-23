package gosmpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

func TestAsyncDeliverySequenceOwnership(t *testing.T) {
	for _, side := range []string{"client", "server"} {
		t.Run(side, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				forwarded := make(chan pdu.PDU, 2)
				var peer net.Conn
				var submit func(pdu.PDU) error
				var request func(context.Context, pdu.PDU) (pdu.PDU, error)
				if side == "server" {
					_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) { forwarded <- p; return nil, false }})
					c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
					peer, submit, request = c, func(p pdu.PDU) error { return s.Submit(t.Context(), p) }, s.Request
				} else {
					s, c := testClient(t, Settings{OnPDU: func(p pdu.PDU, _ bool) { forwarded <- p }})
					peer, submit, request = c, s.Submit, s.Request
				}
				delivery := pdu.NewDeliverSM()
				delivery.SetSequenceNumber(1)
				require.NoError(t, submit(delivery))
				first := readPacket(t, peer)
				synctest.Wait()
				require.EqualValues(t, 1, first.GetSequenceNumber())
				wrong := pdu.NewEnquireLinkResp()
				wrong.SetSequenceNumber(1)
				writeWire(t, peer, wrong)
				synctest.Wait()
				require.Len(t, forwarded, 1)
				require.IsType(t, wrong, <-forwarded)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				_, err := request(ctx, delivery)
				require.ErrorIs(t, err, ErrSequenceInUse)
				next := pdu.NewDeliverSM()
				next.SetSequenceNumber(0)
				done := make(chan transactionResult, 1)
				go func() { p, err := request(t.Context(), next); done <- transactionResult{p, err} }()
				second := readPacket(t, peer)
				require.EqualValues(t, 2, second.GetSequenceNumber())
				writeWire(t, peer, first.GetResponse())
				synctest.Wait()
				require.Empty(t, done)
				require.Len(t, forwarded, 1)
				require.EqualValues(t, 1, (<-forwarded).GetSequenceNumber())
				writeWire(t, peer, second.GetResponse())
				result := awaitResult(t, done)
				require.NoError(t, result.err)
				require.EqualValues(t, 2, result.response.GetSequenceNumber())
				require.NoError(t, submit(delivery))
				require.EqualValues(t, 1, readPacket(t, peer).GetSequenceNumber())
			})
		})
	}
}

func TestAsyncEnquiryReservesProbeSequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, c := testClient(t, Settings{Keepalive: KeepaliveSettings{Interval: time.Second}})
		p := pdu.NewEnquireLink()
		p.SetSequenceNumber(1)
		require.NoError(t, s.Submit(p))
		readPacket(t, c)
		time.Sleep(time.Second)
		probe := readPacket(t, c)
		require.EqualValues(t, 2, probe.GetSequenceNumber())
		writeWire(t, c, p.GetResponse())
		synctest.Wait()
		require.ErrorIs(t, s.Submit(probe), ErrSequenceInUse)
		writeWire(t, c, probe.GetResponse())
	})
}

func TestClientTerminalFrame(t *testing.T) {
	for _, mode := range []string{"unbind", "manual", "window"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var s *Session
				var c net.Conn
				submitted := make(chan error, 1)
				cfg := Settings{SubmitQueueSize: 1, Keepalive: KeepaliveSettings{Interval: time.Second}}
				incoming := pdu.NewDeliverSM()
				closeReply := func(p pdu.PDU) (pdu.PDU, bool) { return p.GetResponse(), true }
				switch mode {
				case "unbind":
					incoming = pdu.NewUnbind()
					cfg.OnPDU = func(pdu.PDU, bool) { submitted <- s.Submit(pdu.NewSubmitSM()) }
				case "manual":
					cfg.OnAllPDU = closeReply
				case "window":
					cfg.WindowedRequestTracking = &WindowedRequestTracking{MaxWindowSize: 5, StoreAccessTimeOut: time.Second, OnReceivedPduRequest: closeReply}
				}
				s, c = testClient(t, cfg)
				// Keep an application write in progress with another queued behind it.
				require.NoError(t, s.Submit(pdu.NewSubmitSM()))
				synctest.Wait()
				require.NoError(t, s.Submit(pdu.NewSubmitSM()))
				writeWire(t, c, incoming)
				lifecycleWait(t, s.bound().out.stopped)
				require.ErrorIs(t, s.TrySubmit(pdu.NewSubmitSM()), ErrConnectionClosing)
				require.IsType(t, &pdu.SubmitSM{}, readPacket(t, c))
				reply := readPacket(t, c)
				require.Equal(t, incoming.GetResponse().GetHeader().CommandID, reply.GetHeader().CommandID)
				require.Equal(t, incoming.GetSequenceNumber(), reply.GetSequenceNumber())
				assertConnectionClosed(t, c)
				lifecycleWait(t, s.Done())
				if mode == "unbind" {
					require.Len(t, submitted, 1)
					require.ErrorIs(t, <-submitted, ErrConnectionClosing)
					require.Equal(t, CloseReasonPeerUnbind, s.CloseReason())
				} else {
					require.Equal(t, CloseReasonHandlerRequested, s.CloseReason())
				}
			})
		})
	}
}

func TestStoredNativeCloseBeyondUnresolvedLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := lifecycleSettings()
		cfg.MaxWindowSize = 5
		cfg.MaxUnresolvedRequests = 1
		store := NewDefaultStore()
		s, c := testClient(t, cfg, WithRequestStore(store))
		var results []<-chan transactionResult
		for range 5 {
			results = append(results, asyncRequest(t.Context(), s.bound(), pdu.NewSubmitSM()))
			readPacket(t, c)
		}
		synctest.Wait()
		check := func(want int) {
			n, err := store.Length(t.Context())
			require.NoError(t, err)
			require.Equal(t, want, n)
			n, err = store.WrittenLength(t.Context(), 0)
			require.NoError(t, err)
			require.Equal(t, want, n)
		}
		check(5)
		require.NoError(t, s.Close())
		for _, result := range results {
			requireOutcome(t, awaitResult(t, result), OutcomeSessionClosed, true)
		}
		check(0)
		require.Zero(t, s.Stats().PendingRepairs)
	})
}

func TestRequestRejectsResponseBit(t *testing.T) {
	client, _ := testClient(t, Settings{})
	_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{})
	_, server := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	msg := pdu.NewSubmitSM().(*pdu.SubmitSM)
	msg.CommandID = data.SUBMIT_SM_RESP
	for _, request := range []func(context.Context, pdu.PDU) (pdu.PDU, error){client.Request, server.Request} {
		done := make(chan transactionResult, 1)
		go func() { resp, err := request(t.Context(), msg); done <- transactionResult{resp, err} }()
		requireOutcome(t, awaitResult(t, done), OutcomeRejected, false)
	}
	_, err := client.bound().out.submit(t.Context(), msg, submitChecked, make(chan transactionResult, 1))
	require.Error(t, err)
	require.Zero(t, client.Stats().RequestsOutstanding)
}

func TestRebindDropDecisionAndTerminalCause(t *testing.T) {
	for _, mode := range []string{"disabled", "declined", "declined with close", "second declined"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dials atomic.Int32
				local, peer := net.Pipe()
				var s *Session
				var err error
				var failures []RebindFailure
				cfg := Settings{}
				if mode != "disabled" {
					cfg.Rebind = RebindPolicy{InitialDelay: time.Millisecond, Retry: func(f RebindFailure) bool {
						failures = append(failures, f)
						return mode == "second declined" && len(failures) == 1
					}}
				}
				if mode == "disabled" || mode == "declined with close" {
					cfg.OnClosed = func(State) { _ = s.Close() }
				}
				dialErr := errors.New("dial failed")
				s, err = NewSession(lifecycleConnector{connect: func() (*Connection, error) {
					if dials.Add(1) == 1 {
						return NewConnection(local), nil
					}
					return nil, dialErr
				}}, cfg)
				require.NoError(t, err)
				defer func() { _ = s.Close() }()
				synctest.Wait() // Wait for Read so the peer close produces EOF.
				require.NoError(t, peer.Close())
				lifecycleWait(t, s.Done())
				require.Equal(t, CloseReasonTransportError, s.CloseReason())
				if mode == "second declined" {
					require.EqualValues(t, 2, dials.Load())
					require.Len(t, failures, 2)
					require.Equal(t, 2, failures[1].Attempt)
					require.ErrorIs(t, failures[1].Err, dialErr)
					require.ErrorIs(t, s.ClosedErr(), dialErr)
				} else {
					require.EqualValues(t, 1, dials.Load())
					require.ErrorIs(t, s.ClosedErr(), io.EOF)
				}
				if mode != "disabled" {
					require.NotEmpty(t, failures)
					require.Equal(t, 1, failures[0].Attempt)
					require.Equal(t, RebindFailureTransport, failures[0].Kind)
					require.ErrorIs(t, failures[0].Err, io.EOF)
				}
			})
		})
	}
}

func TestLegacyClientTerminalReply(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	go func() {
		req, err := pdu.Parse(peer)
		if err != nil {
			return
		}
		resp := req.GetResponse().(*pdu.BindResp)
		resp.SystemID = "legacy"
		_ = writeTestPDU(peer, resp)
	}()
	rejected := make(chan error, 1)
	observed := make(chan error, 1)
	cfg := Settings{
		OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) {
			resp := p.GetResponse()
			resp.RegisterOptionalParam(pdu.NewFieldUint8(pdu.TagMessageStateOption, 1))
			return resp, true
		},
		OnSubmitError: func(_ pdu.PDU, err error) { rejected <- err },
		Observability: Observability{Hooks: Hooks{OnError: func(e ErrorEvent) { observed <- e.Err }}},
	}
	dial := DialerFunc(func(context.Context, string) (net.Conn, error) { return local, nil })
	s, err := NewSession(TRXConnector(dial, Auth{SystemID: "local"}), cfg)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	req := pdu.NewDeliverSM()
	writeWire(t, peer, req)
	reply := readPacket(t, peer)
	require.Equal(t, data.ESME_RSYSERR, reply.GetHeader().CommandStatus)
	require.Equal(t, data.DELIVER_SM_RESP, reply.GetHeader().CommandID)
	require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
	require.EqualValues(t, 16, reply.GetHeader().CommandLength)
	require.Empty(t, reply.GetOptionalParameters())
	assertConnectionClosed(t, peer)
	lifecycleWait(t, s.Done())
	require.Len(t, rejected, 1)
	var unsupported *UnsupportedOptionalParametersError
	require.ErrorAs(t, <-rejected, &unsupported)
	require.Equal(t, "legacy", unsupported.SystemID)
	require.EqualValues(t, 0x33, unsupported.InterfaceVersion)
	require.Len(t, observed, 1)
	require.Error(t, <-observed)
	require.Equal(t, CloseReasonHandlerRequested, s.CloseReason())
}

func TestCleanupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, budget := range []time.Duration{0, 3 * time.Second} {
			cfg := lifecycleSettings()
			cfg.CleanupTimeout = budget
			out := newTransmittable(nil, cfg, NewDefaultStore())
			ctx, cancel := out.cleanupContext()
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			want := budget
			if want == 0 {
				want = cfg.StoreAccessTimeOut
			}
			require.Equal(t, want, time.Until(deadline))
			time.Sleep(time.Second / 2)
			again, stop := out.cleanupContext()
			end, ok := again.Deadline()
			require.True(t, ok)
			require.Equal(t, deadline, end)
			out.cleanupRequests(again, []Request{{}}, func(op context.Context, _ Request) cleanupResult {
				d, ok := op.Deadline()
				if !ok || time.Until(d) != min(cfg.StoreAccessTimeOut, time.Until(deadline)) {
					t.Error("wrong operation deadline")
				}
				return cleanupResult{}
			})
			stop()
			cancel()
			out.cancelStore()
		}
	})
}

func TestNilSubmissions(t *testing.T) {
	s, _ := testClient(t, Settings{})
	for _, p := range []pdu.PDU{nil, (*pdu.SubmitSM)(nil)} {
		require.Error(t, s.Submit(p))
		require.Error(t, s.SubmitContext(t.Context(), p))
		require.Error(t, s.TrySubmit(p))
	}
}

// Publish a tracked write directly in ledger tests.
func (t *transmittable) beginTransmission(r Request) bool {
	s := t.ownerState
	s.mu.Lock()
	defer s.mu.Unlock()
	return !t.stopping() && s.beginTransmissionLocked(r)
}

// Reserve the last slot before expiry. Even already admitted work must
// have room to transfer to the late-response table without eviction.
func TestExpiredSequenceCapacity(t *testing.T) {
	for _, window := range []int{1, 1025} {
		cfg := lifecycleSettings()
		cfg.MaxWindowSize = window
		w := newTransmittable(nil, cfg, NewDefaultStore())
		w.trackRequestOwner()
		t.Cleanup(w.retireRequestOwner)
		t.Cleanup(w.cancelStore)
		s := w.ownerState
		limit := max(4096, 4*window)
		makeRequest := func(n int) pdu.PDU {
			p := pdu.NewSubmitSM()
			p.SetSequenceNumber(int32(n))
			return p
		}
		for i := 1; i < limit; i++ {
			r, err := w.reserveSequence(makeRequest(i), true, nil)
			require.NoError(t, err)
			require.True(t, w.beginTransmission(r))
			require.True(t, settleReservation(r, true, true))
		}
		last, err := w.reserveSequence(makeRequest(limit), true, nil)
		require.NoError(t, err)
		_, err = w.reserveSequence(makeRequest(limit+1), false, nil)
		require.ErrorIs(t, err, ErrSequenceExhausted)
		require.True(t, w.beginTransmission(last))
		require.True(t, settleReservation(last, true, true))
		_, err = w.reserveSequence(makeRequest(limit+1), true, nil)
		require.ErrorIs(t, err, ErrSequenceExhausted)
		require.Len(t, s.asyncPending, limit)
		_, err = w.reserveSequence(makeRequest(0), false, nil)
		require.ErrorIs(t, err, ErrSequenceExhausted)
		_, err = w.reserveSequence(makeRequest(1), true, nil)
		require.ErrorIs(t, err, ErrSequenceInUse)
		require.True(t, s.inUse(1))
		wrong := pdu.NewEnquireLinkResp()
		wrong.SetSequenceNumber(1)
		_, matched := w.matchResponse(wrong, nil)
		require.False(t, matched)
		require.True(t, s.inUse(1))
		cur, matched := w.matchResponse(makeRequest(1).GetResponse(), nil)
		require.False(t, matched)
		require.Nil(t, cur.PDU)
		next, err := w.reserveSequence(makeRequest(1), true, nil)
		require.NoError(t, err)
		require.True(t, forgetRequest(next))
	}
}

func TestAsyncPendingFastResponse(t *testing.T) {
	local, peer := net.Pipe()
	gate := &windowResponsePostWireConn{Conn: local, entered: make(chan struct{}), release: make(chan struct{})}
	delivered := make(chan struct{}, 1)
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(gate), nil }}, Settings{OnPDU: func(pdu.PDU, bool) { delivered <- struct{}{} }})
	require.NoError(t, err)
	defer func() { close(gate.release); _ = peer.Close(); _ = s.Close() }()
	req := pdu.NewSubmitSM()
	require.NoError(t, s.Submit(req))
	wire := readPacket(t, peer)
	lifecycleWait(t, gate.entered)
	writeWire(t, peer, wire.GetResponse())
	lifecycleWait(t, delivered)
	require.NoError(t, s.TrySubmit(req))
}

func TestClientTerminalFramePreemptsProbe(t *testing.T) {
	local, peer := net.Pipe()
	gate := &beforeWriteConn{Conn: local, entered: make(chan struct{}), release: make(chan struct{})}
	tick := make(chan time.Time, 1)
	cfg := Settings{Keepalive: KeepaliveSettings{Interval: time.Second}, tick: tick}
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(gate), nil }}, cfg)
	require.NoError(t, err)
	unblock := sync.OnceFunc(func() { close(gate.release) })
	defer func() { unblock(); _ = peer.Close(); _ = s.Close() }()
	tick <- time.Now()
	lifecycleWait(t, gate.entered)
	writeWire(t, peer, pdu.NewUnbind())
	lifecycleWait(t, s.bound().out.stopped)
	unblock()
	require.IsType(t, &pdu.UnbindResp{}, readPacket(t, peer))
	assertConnectionClosed(t, peer)
	lifecycleWait(t, s.Done())
	require.Equal(t, CloseReasonPeerUnbind, s.CloseReason())
}

func TestClientTerminalPartialWriteStopsAdmission(t *testing.T) {
	local, peer := net.Pipe()
	raw := &lifecycleTransportFailureConn{Conn: local, mode: "partial"}
	reported := make(chan error, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	cfg := Settings{
		OnAllPDU:      func(p pdu.PDU) (pdu.PDU, bool) { return p.GetResponse(), true },
		OnSubmitError: func(_ pdu.PDU, err error) { reported <- err; <-release },
	}
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(raw), nil }}, cfg)
	require.NoError(t, err)
	defer func() { unblock(); _ = peer.Close(); _ = s.Close() }()
	writeWire(t, peer, pdu.NewDeliverSM())
	select {
	case err := <-reported:
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	case <-time.After(time.Second):
		t.Fatal("missing terminal write error")
	}
	require.ErrorIs(t, s.Submit(pdu.NewSubmitSM()), ErrConnectionClosing)
	unblock()
	lifecycleWait(t, s.Done())
	require.EqualValues(t, 1, raw.writes.Load())
}

func TestCancelledNativeRequestDoesNotMiscorrelateNextRequest(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	var leaked atomic.Int32
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(local), nil }}, Settings{
		OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) { leaked.Add(1); return nil, false },
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	first := pdu.NewSubmitSM().(*pdu.SubmitSM)
	first.SetSequenceNumber(0)
	reqCtx, cancel := context.WithCancel(context.Background())
	firstErrCh := make(chan error, 1)
	go func() {
		_, reqErr := s.Request(reqCtx, first)
		firstErrCh <- reqErr
	}()
	wire1 := readPacket(t, peer)
	require.Equal(t, int32(1), wire1.GetSequenceNumber())
	cancel()
	var reqErr *RequestError
	require.ErrorAs(t, <-firstErrCh, &reqErr)
	require.True(t, reqErr.Written)
	require.Equal(t, OutcomeCancelledAfterWrite, reqErr.Outcome)

	second := pdu.NewSubmitSM().(*pdu.SubmitSM)
	second.SetSequenceNumber(0)
	type res struct {
		p   pdu.PDU
		err error
	}
	secondCh := make(chan res, 1)
	go func() {
		resp, e := s.Request(context.Background(), second)
		secondCh <- res{resp, e}
	}()
	wire2 := readPacket(t, peer)
	require.Equal(t, int32(2), wire2.GetSequenceNumber())

	// Delayed response to the cancelled first request must not complete the second.
	stale := wire1.GetResponse().(*pdu.SubmitSMResp)
	stale.MessageID = "STALE-1"
	writeWire(t, peer, stale)
	select {
	case got := <-secondCh:
		t.Fatalf("second request completed by stale reply: %+v", got)
	case <-time.After(30 * time.Millisecond):
	}
	require.Zero(t, leaked.Load())

	fresh := wire2.GetResponse().(*pdu.SubmitSMResp)
	fresh.MessageID = "FRESH-2"
	writeWire(t, peer, fresh)
	got := <-secondCh
	require.NoError(t, got.err)
	require.Equal(t, "FRESH-2", got.p.(*pdu.SubmitSMResp).MessageID)
	require.EqualValues(t, 1, s.Stats().UnexpectedResponses)
}

type failThenAllowDeleteStore struct {
	DefaultStore
	failDelete atomic.Bool
}

func (s *failThenAllowDeleteStore) Delete(ctx context.Context, r Request) (bool, error) {
	if s.failDelete.Load() {
		return false, errors.New("transient delete failure")
	}
	return s.DefaultStore.Delete(ctx, r)
}

func TestCancelledStoredNativeRequestsDoNotOrphanBeyondUnresolvedCap(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	store := &failThenAllowDeleteStore{DefaultStore: NewDefaultStore()}
	store.failDelete.Store(true)
	cfg := Settings{
		MaxUnresolvedRequests: 1,
		WindowedRequestTracking: &WindowedRequestTracking{
			MaxWindowSize:      3,
			StoreAccessTimeOut: 200 * time.Millisecond,
		},
	}
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(local), nil }}, cfg, WithRequestStore(store))
	require.NoError(t, err)

	cancels := make([]context.CancelFunc, 3)
	errs := make([]chan error, 3)
	for i := range 3 {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		errs[i] = make(chan error, 1)
		req := pdu.NewSubmitSM().(*pdu.SubmitSM)
		go func(ch chan error, c context.Context, p pdu.PDU) {
			_, e := s.Request(c, p)
			ch <- e
		}(errs[i], ctx, req)
		readPacket(t, peer)
	}
	for i := range 3 {
		cancels[i]()
		var re *RequestError
		require.ErrorAs(t, <-errs[i], &re)
		require.True(t, re.Written)
	}
	// Allow Delete to succeed before Close so final flush cleans all 3 rows.
	store.failDelete.Store(false)
	require.NoError(t, s.Close())
	n, err := store.Length(context.Background())
	require.NoError(t, err)
	require.Zero(t, n)
	w, err := store.WrittenLength(context.Background(), 0)
	require.NoError(t, err)
	require.Zero(t, w)
}

func TestExpiryDoesNotStrandNativeWaiterDuringStop(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	store := NewDefaultStore()
	cfg := Settings{
		WindowedRequestTracking: &WindowedRequestTracking{
			MaxWindowSize:      2,
			StoreAccessTimeOut: 200 * time.Millisecond,
			PduExpireTimeOut:   time.Nanosecond,
			ExpireCheckTimer:   time.Hour,
		},
	}
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(local), nil }}, cfg, WithRequestStore(store))
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	done := make(chan error, 1)
	req := pdu.NewSubmitSM().(*pdu.SubmitSM)
	go func() {
		_, e := s.Request(context.Background(), req)
		done <- e
	}()
	wire := readPacket(t, peer)
	trx := s.bound()
	await(t, func() bool {
		return trx.out.writtenCount() == 1
	})

	// Simulate the race window where aliveState is Closed before closeNative runs.
	atomic.StoreInt32(&trx.out.aliveState, Closed)
	trx.expireRequests()

	// settleRequest and expireRequests must not have deleted the unclaimed waiter.
	stored, found, getErr := store.Get(context.Background(), RequestKey{Owner: trx.out.owner, Sequence: wire.GetSequenceNumber()})
	require.NoError(t, getErr)
	require.True(t, found)
	require.False(t, settleRequest(stored, true))

	trx.out.closeNative()
	select {
	case err := <-done:
		var re *RequestError
		require.ErrorAs(t, err, &re)
		require.Equal(t, OutcomeSessionClosed, re.Outcome)
	case <-time.After(time.Second):
		t.Fatal("native waiter stranded by expiry during stop")
	}
}

func TestRebindDoesNotInterruptPeerUnbindReply(t *testing.T) {
	c1, p1 := net.Pipe()
	c2, p2 := net.Pipe()
	c3, p3 := net.Pipe()
	defer func() { _ = p1.Close(); _ = p2.Close(); _ = p3.Close() }()
	var dialCount atomic.Int32
	onRebindEntered := make(chan struct{}, 2)
	onRebindRelease := make(chan struct{})
	var releaseOnce sync.Once
	unblockRebind := func() { releaseOnce.Do(func() { close(onRebindRelease) }) }
	defer unblockRebind()
	var secondUnbindDone sync.WaitGroup
	secondUnbindDone.Add(1)
	conns := []*Connection{NewConnection(c1), NewConnection(c2), NewConnection(c3)}
	s, err := NewSession(
		lifecycleConnector{connect: func() (*Connection, error) {
			idx := int(dialCount.Add(1)) - 1
			if idx >= len(conns) {
				return nil, io.EOF
			}
			return conns[idx], nil
		}},
		Settings{
			Rebind: RebindPolicy{InitialDelay: time.Millisecond, MaximumDelay: 5 * time.Millisecond},
			OnRebind: func() {
				onRebindEntered <- struct{}{}
				<-onRebindRelease
			},
		},
	)
	require.NoError(t, err)
	defer func() { unblockRebind(); _ = s.Close() }()

	// Drop first connection to trigger rebind to c2.
	_ = p1.Close()
	lifecycleWait(t, onRebindEntered)

	// While OnRebind is still running on c2, peer sends unbind on c2.
	ub := pdu.NewUnbind()
	ub.SetSequenceNumber(77)
	go func() {
		defer secondUnbindDone.Done()
		writeWire(t, p2, ub)
	}()
	// Let peer unbind halt c2's outbound admission before releasing OnRebind.
	await(t, func() bool { return s.bound() != nil && s.bound().out.stopping() })
	unblockRebind()

	// Peer on c2 must still receive matching unbind_resp (not an abrupt close).
	reply := readPacket(t, p2)
	require.IsType(t, &pdu.UnbindResp{}, reply)
	require.Equal(t, int32(77), reply.GetSequenceNumber())
	secondUnbindDone.Wait()
	// Session continues rebinding cleanly to c3.
	lifecycleWait(t, onRebindEntered)
}

func TestOnReceivingErrorClosePreservesTransportCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		var sess *Session
		var mu sync.Mutex
		s, err := NewSession(
			lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(local), nil }},
			Settings{
				OnReceivingError: func(error) {
					mu.Lock()
					target := sess
					mu.Unlock()
					if target != nil {
						_ = target.Close()
					}
				},
			},
		)
		require.NoError(t, err)
		mu.Lock()
		sess = s
		mu.Unlock()
		synctest.Wait()
		require.NoError(t, peer.Close())
		lifecycleWait(t, s.Done())
		require.Equal(t, CloseReasonTransportError, s.CloseReason())
		require.ErrorIs(t, s.ClosedErr(), io.EOF)
	})
}

type recordDeleteDeadlineStore struct {
	DefaultStore
	deadlines chan time.Duration
}

func (s *recordDeleteDeadlineStore) Delete(ctx context.Context, r Request) (bool, error) {
	if dl, ok := ctx.Deadline(); ok {
		select {
		case s.deadlines <- time.Until(dl):
		default:
		}
	}
	return s.DefaultStore.Delete(ctx, r)
}

func TestQueueDrainRespectsPerOpStoreTimeout(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	store := &recordDeleteDeadlineStore{DefaultStore: NewDefaultStore(), deadlines: make(chan time.Duration, 4)}
	gate := &beforeWriteConn{Conn: local, entered: make(chan struct{}), release: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(gate.release) })
	defer unblock()
	cfg := Settings{
		CleanupTimeout: 500 * time.Millisecond,
		WindowedRequestTracking: &WindowedRequestTracking{
			MaxWindowSize:      4,
			StoreAccessTimeOut: 40 * time.Millisecond,
		},
	}
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(gate), nil }}, cfg, WithRequestStore(store))
	require.NoError(t, err)
	// First PDU blocks in writer; second sits in queue to be drained on Close.
	require.NoError(t, s.Submit(pdu.NewSubmitSM()))
	lifecycleWait(t, gate.entered)
	require.NoError(t, s.Submit(pdu.NewSubmitSM()))
	go func() {
		time.Sleep(5 * time.Millisecond)
		unblock()
	}()
	require.NoError(t, s.Close())
	select {
	case rem := <-store.deadlines:
		require.LessOrEqual(t, rem, 80*time.Millisecond, "drain Delete must honor per-op StoreAccessTimeOut, not full 500ms CleanupTimeout")
	case <-time.After(time.Second):
		t.Fatal("missing Delete deadline")
	}
}

func TestNativeEncodeFailureDoesNotLeakPermit(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	s, err := NewSession(
		lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(local), nil }},
		Settings{MaxInFlightRequests: 1},
	)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	// Fail encoding on the single available permit; pre-enqueue rollback must
	// release both the permit and sequence reservation immediately.
	bad := pdu.NewSubmitSM().(*pdu.SubmitSM)
	bad.ServiceType = "bad\x00svc"
	_, err = s.Request(context.Background(), bad)
	var re *RequestError
	require.ErrorAs(t, err, &re)
	require.Equal(t, OutcomeEncodeError, re.Outcome)
	require.False(t, re.Written)
	require.Zero(t, s.Stats().RequestsOutstanding)

	// A subsequent healthy Request must acquire the permit without blocking.
	good := pdu.NewSubmitSM().(*pdu.SubmitSM)
	respCh := make(chan pdu.PDU, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, reqErr := s.Request(context.Background(), good)
		respCh <- resp
		errCh <- reqErr
	}()
	wire := readPacket(t, peer)
	reply := wire.GetResponse().(*pdu.SubmitSMResp)
	reply.MessageID = "PERMIT-OK"
	writeWire(t, peer, reply)
	require.NoError(t, <-errCh)
	require.Equal(t, "PERMIT-OK", (<-respCh).(*pdu.SubmitSMResp).MessageID)
}

func TestLateEnquiryCannotClaimReusedSequence(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprint(automatic), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := lifecycleSettings()
				if automatic {
					cfg.Keepalive.Interval = time.Second
				}
				s, peer := testClient(t, cfg)
				enquiry := func() pdu.PDU {
					if automatic {
						time.Sleep(time.Second)
					} else {
						require.NoError(t, s.Submit(pdu.NewEnquireLink()))
					}
					r := readPacket(t, peer)
					require.IsType(t, &pdu.EnquireLink{}, r)
					synctest.Wait()
					return r
				}
				first := enquiry()
				second := enquiry()
				require.NotEqual(t, first.GetSequenceNumber(), second.GetSequenceNumber())
				require.ErrorIs(t, s.TrySubmit(first), ErrSequenceInUse)
				writeWire(t, peer, first.GetResponse())
				synctest.Wait()
				require.ErrorIs(t, s.TrySubmit(second), ErrSequenceInUse)
				require.NoError(t, s.TrySubmit(first))
				require.Equal(t, first.GetSequenceNumber(), readPacket(t, peer).GetSequenceNumber())
			})
		})
	}
}

func TestMissedProbeAtSequenceCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, peer := testClient(t, Settings{Keepalive: KeepaliveSettings{Interval: time.Second}})
		time.Sleep(time.Second)
		probe := readPacket(t, peer)
		require.IsType(t, &pdu.EnquireLink{}, probe)
		synctest.Wait()
		owner := s.bound().out.ownerState
		owner.mu.Lock()
		for n := int32(2); n <= 4097; n++ {
			owner.retainSequenceLocked(n, data.SUBMIT_SM_RESP, true)
		}
		owner.mu.Unlock()
		req := pdu.NewSubmitSM()
		req.SetSequenceNumber(5000)
		require.ErrorIs(t, s.TrySubmit(req), ErrSequenceExhausted)
		time.Sleep(time.Second)
		synctest.Wait()
		require.ErrorIs(t, s.ClosedErr(), ErrSequenceExhausted)
		assertConnectionClosed(t, peer)
	})
}
