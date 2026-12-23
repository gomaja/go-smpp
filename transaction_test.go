package gosmpp

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

func testClient(t *testing.T, settings Settings, options ...SessionOption) (*Session, net.Conn) {
	t.Helper()
	local, peer := net.Pipe()
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(local), nil }}, settings, options...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close(); _ = s.Close() })
	return s, peer
}

func asyncRequest(ctx context.Context, t *transceivable, p pdu.PDU) <-chan transactionResult {
	ch := make(chan transactionResult, 1)
	go func() { resp, err := t.Request(ctx, p); ch <- transactionResult{resp, err} }()
	return ch
}

func awaitResult(t *testing.T, ch <-chan transactionResult) transactionResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("request did not complete")
		return transactionResult{}
	}
}

func requireOutcome(t *testing.T, result transactionResult, expected RequestOutcome, written bool) {
	t.Helper()
	var e *RequestError
	require.ErrorAs(t, result.err, &e)
	require.Equal(t, expected, e.Outcome)
	require.Equal(t, written, e.Written)
	require.NotZero(t, e.SessionID)
}

func readPacket(t *testing.T, c net.Conn) pdu.PDU {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(2*time.Second)))
	p, err := pdu.Parse(c)
	require.NoError(t, err)
	return p
}

func TestTransactionResponseCorrelation(t *testing.T) {
	for _, tracking := range []bool{false, true} {
		for _, kind := range []string{"ok", "non-ok", "nack", "decode"} {
			t.Run(fmt.Sprintf("window=%t/%s", tracking, kind), func(t *testing.T) {
				var forwarded, unexpected atomic.Int32
				cfg := Settings{}
				if tracking {
					cfg = lifecycleSettings()
					cfg.OnExpectedPduResponse = func(Response) { forwarded.Add(1) }
					cfg.OnUnexpectedPduResponse = func(pdu.PDU) { unexpected.Add(1) }
				}
				cfg.OnAllPDU = func(pdu.PDU) (pdu.PDU, bool) { forwarded.Add(1); return nil, false }
				session, peer := testClient(t, cfg)
				ch := asyncRequest(t.Context(), session.bound(), pdu.NewSubmitSM())
				req := readPacket(t, peer)
				n := req.GetSequenceNumber()
				wrong := pdu.NewEnquireLinkResp()
				wrong.SetSequenceNumber(n)
				writeWire(t, peer, wrong)
				broken := []byte{0, 4, 36, 0, 2, 1}
				receiveLifecycleWrite(t, peer, receiveLifecycleHeader(data.DELIVER_SM_RESP, n, broken))
				receiveLifecycleWrite(t, peer, receiveLifecycleHeader(data.CommandIDType(-1234567), n, nil))
				nack := readPacket(t, peer)
				require.True(t, nack.IsGNack())
				require.Equal(t, n, nack.GetSequenceNumber())
				require.Equal(t, data.ESME_RINVCMDID, nack.GetHeader().CommandStatus)
				require.EqualValues(t, 1, session.Stats().RequestsOutstanding)
				require.EqualValues(t, 2, session.Stats().UnexpectedResponses)
				if tracking {
					require.EqualValues(t, 2, unexpected.Load())
				}
				select {
				case <-ch:
					t.Fatal("unrelated response claimed request")
				default:
				}
				switch kind {
				case "decode":
					receiveLifecycleWrite(t, peer, receiveLifecycleHeader(data.SUBMIT_SM_RESP, n, broken))
				case "nack":
					nack.SetCommandStatus(data.ESME_RINVCMDID)
					writeWire(t, peer, nack)
				default:
					resp := req.GetResponse()
					if kind == "non-ok" {
						resp.SetCommandStatus(data.ESME_RSYSERR)
					}
					writeWire(t, peer, resp)
				}
				result := awaitResult(t, ch)
				require.NotNil(t, result.response)
				require.Equal(t, n, result.response.GetSequenceNumber())
				switch kind {
				case "decode":
					requireOutcome(t, result, OutcomeDecodeError, true)
					var de *pdu.DecodeError
					require.ErrorAs(t, result.err, &de)
				case "nack":
					requireOutcome(t, result, OutcomeGenericNack, true)
					require.ErrorIs(t, result.err, ErrGenericNack)
				default:
					require.NoError(t, result.err)
					require.Equal(t, kind == "ok", result.response.IsOk())
				}
				want := int32(1)
				if tracking {
					want = 0
				}
				require.Equal(t, want, forwarded.Load())
				require.Zero(t, session.Stats().RequestsOutstanding)
				require.EqualValues(t, 1, session.Stats().RequestsCompleted)
			})
		}
	}
}

func TestCallbackRequestCannotReuseSequence(t *testing.T) {
	for _, window := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("window=%t/cancelled=%t", window, cancelled), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					duplicate := pdu.NewSubmitSM()
					duplicate.SetSequenceNumber(71)
					callback := func(pdu.PDU) (pdu.PDU, bool) { return duplicate, false }
					cfg := Settings{OnAllPDU: callback}
					if window {
						cfg = lifecycleSettings()
						cfg.OnReceivedPduRequest = callback
					}
					failed := make(chan error, 1)
					cfg.OnSubmitError = func(_ pdu.PDU, err error) { failed <- err }
					s, peer := testClient(t, cfg)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					req := pdu.NewSubmitSM()
					req.SetSequenceNumber(71)
					done := asyncRequest(ctx, s.bound(), req)
					original := readPacket(t, peer)
					require.EqualValues(t, 71, original.GetSequenceNumber())
					synctest.Wait()
					if cancelled {
						cancel()
						requireOutcome(t, awaitResult(t, done), OutcomeCancelledAfterWrite, true)
					}

					inbound := pdu.NewDeliverSM()
					inbound.SetSequenceNumber(72)
					writeWire(t, peer, inbound)
					reply := readPacket(t, peer)
					require.IsType(t, &pdu.DeliverSMResp{}, reply)
					require.EqualValues(t, 72, reply.GetSequenceNumber())
					require.Equal(t, data.ESME_RSYSERR, reply.GetHeader().CommandStatus)
					require.Len(t, failed, 1)
					require.ErrorIs(t, <-failed, pdu.ErrInvalidPDU)
					require.ErrorIs(t, s.TrySubmit(duplicate), ErrSequenceInUse)

					writeWire(t, peer, original.GetResponse())
					synctest.Wait()
					if !cancelled {
						require.NoError(t, awaitResult(t, done).err)
					}
					require.NoError(t, s.TrySubmit(duplicate))
					require.EqualValues(t, 71, readPacket(t, peer).GetSequenceNumber())
				})
			})
		}
	}
}

type requestAsReply struct{ pdu.PDU }

func (r requestAsReply) Marshal(b *pdu.ByteBuffer) {
	req := pdu.NewEnquireLink()
	req.SetSequenceNumber(r.GetSequenceNumber())
	req.Marshal(b)
}

func TestCallbackCannotEncodeRequestAsReply(t *testing.T) {
	_, peer := testClient(t, Settings{OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) {
		return requestAsReply{p.GetResponse()}, false
	}})
	req := pdu.NewDeliverSM()
	writeWire(t, peer, req)
	reply := readPacket(t, peer)
	require.IsType(t, &pdu.DeliverSMResp{}, reply)
	require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
	require.Equal(t, data.ESME_RSYSERR, reply.GetHeader().CommandStatus)
}

func TestWindowWrongCommandThenMatchingResponse(t *testing.T) {
	cfg := lifecycleSettings()
	completed := make(chan Response, 1)
	cfg.OnExpectedPduResponse = func(r Response) { completed <- r }
	s, peer := testClient(t, cfg)
	req := pdu.NewSubmitSM()
	require.NoError(t, s.Submit(req))
	wire := readPacket(t, peer)
	wrong := pdu.NewEnquireLinkResp()
	wrong.SetSequenceNumber(wire.GetSequenceNumber())
	writeWire(t, peer, wrong)
	writeWire(t, peer, wire.GetResponse())
	select {
	case r := <-completed:
		require.Equal(t, data.SUBMIT_SM_RESP, r.GetHeader().CommandID)
		require.Same(t, req, r.OriginalRequest.PDU)
	case <-time.After(time.Second):
		t.Fatal("missing response")
	}
	require.EqualValues(t, 1, s.Stats().UnexpectedResponses)
}

func TestNativeCancellationAndClose(t *testing.T) {
	for _, op := range []string{"cancel", "timeout", "close", "peer"} {
		t.Run(op, func(t *testing.T) {
			s, peer := testClient(t, lifecycleSettings())
			ctx, cancel := context.WithCancel(t.Context())
			if op == "timeout" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			defer cancel()
			ch := asyncRequest(ctx, s.bound(), pdu.NewSubmitSM())
			_ = readPacket(t, peer)
			switch op {
			case "cancel":
				cancel()
			case "close":
				_ = s.Close()
			case "peer":
				_ = peer.Close()
			}
			result := awaitResult(t, ch)
			require.Nil(t, result.response)
			if op == "cancel" || op == "timeout" {
				requireOutcome(t, result, OutcomeCancelledAfterWrite, true)
				require.ErrorIs(t, result.err, ctx.Err())
			} else {
				requireOutcome(t, result, OutcomeSessionClosed, true)
				lifecycleWait(t, s.Done())
				require.ErrorIs(t, result.err, s.ClosedErr())
			}
			require.Zero(t, s.Stats().RequestsOutstanding)
		})
	}
}

func TestRequestRejectionAndCallbackGuard(t *testing.T) {
	var session *Session
	callback := make(chan error, 1)
	cfg := Settings{OnPDU: func(pdu.PDU, bool) { _, err := session.Request(t.Context(), pdu.NewSubmitSM()); callback <- err }}
	s, peer := testClient(t, cfg)
	session = s
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Request(ctx, pdu.NewSubmitSM())
	requireOutcome(t, transactionResult{err: err}, OutcomeCancelledBeforeWrite, false)
	for _, p := range []pdu.PDU{nil, (*pdu.SubmitSM)(nil), pdu.NewSubmitSMResp(), pdu.NewGenericNack()} {
		_, err = s.Request(t.Context(), p)
		requireOutcome(t, transactionResult{err: err}, OutcomeRejected, false)
	}
	invalid := pdu.NewSubmitSM().(*pdu.SubmitSM)
	invalid.ServiceType = "a\x00b"
	_, err = s.Request(t.Context(), invalid)
	requireOutcome(t, transactionResult{err: err}, OutcomeEncodeError, false)
	writeWire(t, peer, pdu.NewEnquireLink())
	// OnPDU reports actual write completion, so let the pipe consume the reply.
	require.Equal(t, data.ENQUIRE_LINK_RESP, readPacket(t, peer).GetHeader().CommandID)
	select {
	case err := <-callback:
		require.ErrorIs(t, err, ErrWouldDeadlock)
	case <-time.After(time.Second):
		t.Fatal("callback blocked")
	}
}

type delayedMarkStore struct {
	DefaultStore
	started, release chan struct{}
}

func (s *delayedMarkStore) MarkWritten(ctx context.Context, r Request, at time.Time) (bool, error) {
	close(s.started)
	select {
	case <-s.release:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return s.DefaultStore.MarkWritten(ctx, r, at)
}

func TestRequestCanCompleteBeforeMarkWritten(t *testing.T) {
	store := &delayedMarkStore{NewDefaultStore(), make(chan struct{}), make(chan struct{})}
	s, peer := testClient(t, lifecycleSettings(), WithRequestStore(store))
	defer close(store.release)
	ch := asyncRequest(t.Context(), s.bound(), pdu.NewSubmitSM())
	req := readPacket(t, peer)
	lifecycleWait(t, store.started)
	writeWire(t, peer, req.GetResponse())
	require.NoError(t, awaitResult(t, ch).err)
	require.Zero(t, s.Stats().RequestsOutstanding)
}

func TestSequenceAllocationAndCollision(t *testing.T) {
	g := NewSequenceGenerator(0x7fffffff)
	for _, want := range []int32{0x7fffffff, 1, 2} {
		got, err := g.Next()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	g = NewSequenceGenerator(2, WithExhaustionLimit(2), WithWrapPolicy(false))
	_, err := g.Next()
	require.NoError(t, err)
	_, err = g.Next()
	require.ErrorIs(t, err, ErrSequenceExhausted)
	var high atomic.Int32
	cfg := Settings{SequenceMode: SequenceAlwaysAssign, NewSequenceGenerator: func() SequenceGenerator { return NewSequenceGenerator(1, WithExhaustionLimit(2)) }, SequenceHighWater: 2}
	cfg.Observability.Hooks.OnWindowPressure = func(WindowEvent) { high.Add(1) }
	s, peer := testClient(t, cfg)
	s2, _ := testClient(t, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, want := range []int32{1, 2} {
		go func() { _, _ = s.Request(ctx, pdu.NewSubmitSM()) }()
		require.Equal(t, want, readPacket(t, peer).GetSequenceNumber())
	}
	_, err = s.NextSequence()
	require.ErrorIs(t, err, ErrSequenceExhausted)
	n, err := s2.NextSequence()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.EqualValues(t, 1, high.Load())
	resp := pdu.NewSubmitSMResp()
	resp.SetSequenceNumber(42)
	require.NoError(t, s.TrySubmit(resp))
	require.EqualValues(t, 42, readPacket(t, peer).GetSequenceNumber())
}

type slowCleanupStore struct{ DefaultStore }

func (s slowCleanupStore) Delete(ctx context.Context, _ Request) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func TestWindowAdmissionScaleAndAggregateCleanup(t *testing.T) {
	for _, size := range []int{256, 1024, 4096} {
		cfg := lifecycleSettings()
		cfg.MaxWindowSize = size
		cfg.SubmitQueueSize = size + 1
		store := NewDefaultStore()
		conn, cleanup := newPipePair()
		v := newTransceivable(conn, cfg, store)
		for range size {
			require.NoError(t, v.TrySubmit(pdu.NewSubmitSM()))
		}
		require.ErrorIs(t, v.TrySubmit(pdu.NewSubmitSM()), ErrWindowsFull)
		n, err := store.Length(t.Context())
		require.NoError(t, err)
		require.Equal(t, size, n)
		require.EqualValues(t, size, v.Stats().QueueHighWater)
		_ = v.Close()
		cleanup()
		require.Zero(t, v.Stats().PendingBytes)
	}
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		cfg := lifecycleSettings()
		cfg.MaxWindowSize = 128
		cfg.SubmitQueueSize = 128
		cfg.CleanupTimeout = 100 * time.Millisecond
		v := newTransceivable(NewConnection(local), cfg, slowCleanupStore{NewDefaultStore()})
		for range 128 {
			require.NoError(t, v.Submit(pdu.NewSubmitSM()))
		}
		start := time.Now()
		_ = v.closing(ConnectionIssue)
		require.Equal(t, cfg.CleanupTimeout, time.Since(start))
		// Settle synthetic outage identities before leaving the clock bubble.
		for _, r := range uncertainSnapshot(v.out.lineage) {
			forgetRequest(r)
		}
	})
}

func TestQueueCapacityAndByteBudget(t *testing.T) {
	local, peer := net.Pipe()
	v := newTransceivable(NewConnection(local), Settings{SubmitQueueSize: 8, MaxPendingBytes: 128}, nil)
	defer func() { _ = peer.Close(); _ = v.Close() }()
	for range 8 {
		require.NoError(t, v.TrySubmit(pdu.NewEnquireLinkResp()))
	}
	require.ErrorIs(t, v.TrySubmit(pdu.NewEnquireLinkResp()), ErrPendingBytesLimit)
	done := make(chan error, 64)
	for range 64 {
		go func() { done <- v.Submit(pdu.NewEnquireLinkResp()) }()
	}
	v.start()
	for range 72 {
		_ = readPacket(t, peer)
	}
	for range 64 {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("stranded producer")
		}
	}
	windowResponseAwait(t, func() bool { return v.Stats().PendingBytes == 0 && v.Stats().PDUsWritten == 72 })
	require.EqualValues(t, 72, v.Stats().PDUsWritten)
}

func TestNativeStoreFailures(t *testing.T) {
	for _, op := range []string{"get", "delete"} {
		t.Run(op, func(t *testing.T) {
			store := &windowResponseFailureStore{DefaultStore: NewDefaultStore(), getEntered: make(chan struct{}, 1)}
			cfg := lifecycleSettings()
			cfg.StoreAccessTimeOut = 20 * time.Millisecond
			store.failGet.Store(op == "get")
			store.failDelete.Store(op == "delete")
			s, peer := testClient(t, cfg, WithRequestStore(store))
			ch := asyncRequest(t.Context(), s.bound(), pdu.NewSubmitSM())
			req := readPacket(t, peer)
			writeWire(t, peer, req.GetResponse())
			result := awaitResult(t, ch)
			require.NoError(t, result.err)
			require.NotNil(t, result.response)
			windowResponseAwait(t, func() bool { return s.Stats().StoreErrors > 0 })
			require.Zero(t, s.Stats().RequestsOutstanding)
			store.failDelete.Store(false)
			store.failGet.Store(false)
		})
	}
}

func TestQueuedCancellationAndProducerWakeups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		v := newTransceivable(NewConnection(a), Settings{SubmitQueueSize: 4}, nil)
		defer func() { _ = b.Close(); _ = v.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		ch := asyncRequest(ctx, v, pdu.NewSubmitSM())
		synctest.Wait()
		require.EqualValues(t, 1, v.Stats().QueueDepth)
		cancel()
		requireOutcome(t, <-ch, OutcomeCancelledBeforeWrite, false)
		require.Zero(t, v.Stats().RequestsOutstanding)
		for range 3 {
			require.NoError(t, v.TrySubmit(pdu.NewEnquireLinkResp()))
		}
		require.ErrorIs(t, v.TrySubmit(pdu.NewEnquireLinkResp()), ErrSubmitQueueFull)
		done := make(chan error, 32)
		for range 32 {
			go func() { done <- v.Submit(pdu.NewEnquireLinkResp()) }()
		}
		synctest.Wait()
		v.start()
		for range 35 {
			require.Equal(t, data.ENQUIRE_LINK_RESP, readPacket(t, b).GetHeader().CommandID)
		}
		for range 32 {
			require.NoError(t, <-done)
		}
		synctest.Wait()
		require.Zero(t, v.Stats().PendingBytes)
		require.Zero(t, v.Stats().QueueDepth)
	})
}

func TestCloseDuringNativeReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		store := &closeCompletionRound7Store{DefaultStore: NewDefaultStore(), set: func(ctx context.Context, _ Request) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}}
		s, _ := testClient(t, lifecycleSettings(), WithRequestStore(store))
		ch := asyncRequest(t.Context(), s.bound(), pdu.NewSubmitSM())
		<-entered
		start := time.Now()
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		requireOutcome(t, <-ch, OutcomeSessionClosed, false)
		require.Zero(t, time.Since(start))
		require.NoError(t, <-closed)
		require.Zero(t, s.Stats().RequestsOutstanding)
	})
}

type countingPDU struct {
	pdu.PDU
	calls atomic.Int32
}

func (p *countingPDU) Marshal(b *pdu.ByteBuffer) {
	p.calls.Add(1)
	p.PDU.Marshal(b)
}

func TestSinglePassSubmit(t *testing.T) {
	s, peer := testClient(t, Settings{})
	for _, submit := range []func(pdu.PDU) error{s.Submit, s.TrySubmit} {
		msg := &countingPDU{PDU: pdu.NewSubmitSM()}
		require.NoError(t, submit(msg))
		_ = readPacket(t, peer)
		require.EqualValues(t, 1, msg.calls.Load())
	}
	srv, l := pipeServer(t, ServerSettings{}, 0)
	pipeAccount(t, srv, pdu.Transceiver, 0)
	c := pipeDial(t, l)
	bindPipe(t, c, pdu.Transceiver, 0x34)
	await(t, func() bool { return len(srv.GetSystemIDStatus("sys")) == 1 })
	msg := &countingPDU{PDU: pdu.NewDeliverSM()}
	_, submitErr := srv.SubmitToSystemID(t.Context(), "sys", msg)
	require.NoError(t, submitErr)
	_ = readPacket(t, c)
	require.EqualValues(t, 1, msg.calls.Load())
}
