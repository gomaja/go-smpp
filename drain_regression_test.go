package gosmpp

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

// net.Pipe completes a write only when the peer reads the bytes. Wait until
// the worker is durably blocked, then advance beyond the unbind watchdog.
func observedBoundPeer(t *testing.T, l *pipeListener, bound <-chan *ServerSession) (net.Conn, *ServerSession, <-chan struct{}) {
	t.Helper()
	peer, raw := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	c := &observeDeadlineConn{Conn: raw, deadlines: make(chan time.Time, 8), writes: make(chan struct{}, 8)}
	l.conns <- c
	require.NoError(t, peer.SetDeadline(time.Now().Add(2*time.Second)))
	bindPipe(t, peer, pdu.Transceiver, 0x34)
	waitSignal(t, c.writes)
	return peer, <-bound, c.writes
}

func TestServerDrainAcceptedResponse(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		for _, inHandler := range []bool{false, true} {
			t.Run(fmt.Sprintf("shutdown=%t/handler=%t", shutdown, inHandler), func(t *testing.T) {
				persisted, release := make(chan struct{}), make(chan struct{})
				cfg := SystemIDConfig{WriteTimeout: time.Second}
				if inHandler {
					// A configured unbind limit is not a response deadline.
					cfg = SystemIDConfig{UnbindTimeout: unbindWriteTimeout}
				}
				cfg.OnPDU = func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) {
					close(persisted)
					if inHandler {
						<-release
					}
					r := p.GetResponse().(*pdu.SubmitSMResp)
					r.MessageID = "stored"
					return r, false
				}
				srv, l, bound := serverFixture(t, ServerSettings{}, cfg)
				peer, s, writes := observedBoundPeer(t, l, bound)
				req := pdu.NewSubmitSM()
				writeWire(t, peer, req)
				waitSignal(t, persisted)
				if !inHandler {
					waitSignal(t, writes)
				}
				done := make(chan error, 1)
				go func() {
					if shutdown {
						done <- srv.Shutdown(context.Background())
					} else {
						done <- s.Close()
					}
				}()
				<-s.Done()
				require.ErrorIs(t, s.TrySubmit(pdu.NewDeliverSM()), ErrConnectionClosing)
				close(release)
				if inHandler {
					waitSignal(t, writes)
				}
				time.Sleep(2 * unbindWriteTimeout)
				resp := readPacket(t, peer)
				require.IsType(t, &pdu.SubmitSMResp{}, resp)
				require.Equal(t, req.GetSequenceNumber(), resp.GetSequenceNumber())
				require.Equal(t, "stored", resp.(*pdu.SubmitSMResp).MessageID)
				require.IsType(t, &pdu.Unbind{}, readPacket(t, peer))
				require.NoError(t, <-done)
				assertConnectionClosed(t, peer)
			})
		}
	}
}

func TestAbortDuringServerDrain(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{WriteTimeout: time.Hour, OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) { return p.GetResponse(), false }})
				peer, s, writes := observedBoundPeer(t, l, bound)
				writeWire(t, peer, pdu.NewSubmitSM())
				waitSignal(t, writes)
				ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- srv.Shutdown(ctx) }()
				<-s.Done()
				if stop {
					srv.Stop()
					require.NoError(t, <-done)
				} else {
					require.ErrorIs(t, <-done, context.DeadlineExceeded)
				}
				<-s.finished
				assertConnectionClosed(t, peer)
			})
		})
	}
}

func TestClientDrainAcceptedResponse(t *testing.T) {
	for _, peerClose := range []bool{false, true} {
		for _, create := range []func() pdu.PDU{pdu.NewDeliverSM, pdu.NewSubmitSM, pdu.NewEnquireLink} {
			t.Run(fmt.Sprintf("%T/peer=%t", create(), peerClose), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					persisted := make(chan struct{}, 2)
					s, peer := testClient(t, Settings{WriteTimeout: time.Second, OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) { persisted <- struct{}{}; return p.GetResponse(), false }})
					// Keep the application writer busy while the peer pipelines its request.
					require.NoError(t, s.Submit(pdu.NewSubmitSM()))
					synctest.Wait()
					require.Zero(t, s.Stats().QueueDepth)
					req, unbind := create(), pdu.NewUnbind()
					wire := receiveLifecycleMarshal(t, req)
					if peerClose {
						wire = append(wire, receiveLifecycleMarshal(t, unbind)...)
					}
					_, err := peer.Write(wire)
					require.NoError(t, err)
					waitSignal(t, persisted)
					// Let the reply take the writer lock before closing. Its
					// deadline must survive shutdown and the shorter unbind limit.
					require.IsType(t, &pdu.SubmitSM{}, readPacket(t, peer))
					synctest.Wait()
					if !peerClose {
						go func() { _ = s.Close() }()
						waitSignal(t, s.bound().out.stopped)
					}
					time.Sleep(2 * unbindWriteTimeout)
					ack := readPacket(t, peer)
					require.IsType(t, req.GetResponse(), ack)
					require.Equal(t, req.GetSequenceNumber(), ack.GetSequenceNumber())
					terminal := readPacket(t, peer)
					if peerClose {
						require.IsType(t, &pdu.UnbindResp{}, terminal)
						require.Equal(t, unbind.GetSequenceNumber(), terminal.GetSequenceNumber())
					} else {
						require.IsType(t, &pdu.Unbind{}, terminal)
					}
					<-s.Done()
					assertConnectionClosed(t, peer)
				})
			})
		}
	}
}

func TestClientDrainInterruptsBlockedSubmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accepted, release := make(chan struct{}), make(chan struct{})
		failed := make(chan error, 2)
		s, peer := testClient(t, Settings{
			OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) {
				close(accepted)
				<-release
				return p.GetResponse(), false
			},
			OnSubmitError: func(_ pdu.PDU, err error) { failed <- err },
		})
		require.NoError(t, s.Submit(pdu.NewSubmitSM()))
		synctest.Wait()
		require.Zero(t, s.Stats().QueueDepth)
		req := pdu.NewDeliverSM()
		writeWire(t, peer, req)
		<-accepted
		done := make(chan error, 1)
		go func() { done <- s.Close() }()
		<-s.bound().out.stopped
		synctest.Wait()
		close(release)
		// The peer has not read any application bytes. The accepted
		// reply must be the first complete frame, followed by unbind.
		require.Len(t, failed, 1)
		require.ErrorIs(t, <-failed, ErrConnectionClosing)
		reply := readPacket(t, peer)
		require.IsType(t, &pdu.DeliverSMResp{}, reply)
		require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
		require.IsType(t, &pdu.Unbind{}, readPacket(t, peer))
		require.NoError(t, <-done)
		assertConnectionClosed(t, peer)
	})
}

func TestClientDrainFromPersistedCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s *Session
		var peer net.Conn
		s, peer = testClient(t, Settings{OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) {
			_ = s.Close()
			return p.GetResponse(), false
		}})
		req := pdu.NewDeliverSM()
		writeWire(t, peer, req)
		reply := readPacket(t, peer)
		require.IsType(t, &pdu.DeliverSMResp{}, reply)
		require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
		require.IsType(t, &pdu.Unbind{}, readPacket(t, peer))
		<-s.Done()
	})
}

func TestAutomaticReplyCapacityAndFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			responded, failed := make(chan bool, 1), make(chan error, 1)
			s, peer := testClient(t, Settings{MaxPendingBytes: 1, WriteTimeout: time.Second,
				OnPDU:         func(_ pdu.PDU, ok bool) { responded <- ok },
				OnSubmitError: func(_ pdu.PDU, err error) { failed <- err }})
			req := pdu.NewEnquireLink()
			writeWire(t, peer, req)
			synctest.Wait()
			if fail {
				_ = peer.Close()
				require.False(t, <-responded)
				require.ErrorIs(t, <-failed, io.ErrClosedPipe)
			} else {
				reply := readPacket(t, peer)
				require.IsType(t, &pdu.EnquireLinkResp{}, reply)
				require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
				require.True(t, <-responded)
				require.Empty(t, failed)
			}
			require.Zero(t, s.Stats().PendingBytes)
		})
	}
}

func TestKeepaliveBoundsStalledWrite(t *testing.T) {
	for _, keepalive := range []KeepaliveSettings{
		{Interval: time.Second, ResponseLimit: time.Second, MaxMissed: 1},
		{Interval: time.Second, MaxMissed: 1},
		{Interval: time.Second, ResponseLimit: time.Second},
	} {
		for _, app := range []bool{true, false} {
			synctest.Test(t, func(t *testing.T) {
				s, _ := testClient(t, Settings{Keepalive: keepalive})
				if app {
					require.NoError(t, s.Submit(pdu.NewSubmitSM()))
				}
				select {
				case <-s.Done():
					require.ErrorIs(t, s.ClosedErr(), ErrKeepaliveTimeout)
					if app {
						require.Zero(t, s.Stats().EnquireTimeouts)
					} else {
						require.EqualValues(t, 1, s.Stats().EnquireTimeouts)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("writer still blocked after keepalive deadline")
				}
			})
		}
	}
}

func TestRawUnbindRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, peer := testClient(t, Settings{})
		require.ErrorIs(t, s.Submit(pdu.NewUnbind()), ErrUnbindRequiresClose)
		require.ErrorIs(t, s.TrySubmit(pdu.NewUnbind()), ErrUnbindRequiresClose)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := s.Request(ctx, pdu.NewUnbind())
		requireOutcome(t, transactionResult{err: err}, OutcomeRejected, false)
		require.NoError(t, s.Submit(pdu.NewSubmitSM()))
		require.IsType(t, &pdu.SubmitSM{}, readPacket(t, peer))
	})
	srv, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{})
	_, ss := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	require.ErrorIs(t, ss.Submit(t.Context(), pdu.NewUnbind()), ErrUnbindRequiresClose)
	require.ErrorIs(t, ss.TrySubmit(pdu.NewUnbind()), ErrUnbindRequiresClose)
	_, err := srv.SelectSession("sys", pdu.NewUnbind())
	require.Error(t, err)
}

func TestNegotiatedSubmitErrorWire(t *testing.T) {
	for _, v := range []byte{0x33, 0x34, 0x50} {
		_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) {
			r := p.GetResponse().(*pdu.SubmitSMResp)
			r.MessageID = "diagnostic"
			r.CommandStatus = data.ESME_RTHROTTLED
			r.RegisterOptionalParam(pdu.NewField(pdu.TagAdditionalStatusInfoText, []byte("busy\x00")))
			return r, false
		}})
		peer, _ := boundPeer(t, l, bound, pdu.Transceiver, v)
		req := pdu.NewSubmitSM()
		writeWire(t, peer, req)
		got := readPacket(t, peer).GetHeader()
		require.Equal(t, pdu.Header{CommandLength: 16, CommandID: data.SUBMIT_SM_RESP, CommandStatus: data.ESME_RTHROTTLED, SequenceNumber: req.GetSequenceNumber()}, got)
	}
}

func TestQueuedSubmitExpiry(t *testing.T) {
	for _, window := range []bool{false, true} {
		for _, expired := range []bool{true, false} {
			synctest.Test(t, func(t *testing.T) {
				cfg := Settings{}
				if window {
					cfg = lifecycleSettings()
					cfg.WriteTimeout = 0
				}
				failed := make(chan error, 2)
				cfg.OnSubmitError = func(_ pdu.PDU, err error) { failed <- err }
				s, peer := testClient(t, cfg)
				require.NoError(t, s.Submit(pdu.NewEnquireLinkResp()))
				synctest.Wait()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				req := pdu.NewSubmitSM()
				require.NoError(t, s.SubmitContext(ctx, req))
				if expired {
					time.Sleep(2 * time.Second)
				} else {
					cancel()
				}
				require.IsType(t, &pdu.EnquireLinkResp{}, readPacket(t, peer))
				synctest.Wait()
				require.Len(t, failed, 1, "expired request reached transport")
				require.ErrorIs(t, <-failed, ctx.Err())
				require.Zero(t, s.Stats().PendingBytes)
				require.Zero(t, s.Stats().RequestsOutstanding)
				require.NoError(t, s.TrySubmit(req))
				require.Equal(t, req.GetSequenceNumber(), readPacket(t, peer).GetSequenceNumber())
			})
		}
	}
}

func TestPrivateStoreTimeoutReleasesOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := lifecycleSettings()
		s, peer := testClient(t, cfg)
		out := s.bound().out
		require.NoError(t, s.Submit(pdu.NewSubmitSM()))
		readPacket(t, peer)
		synctest.Wait()
		// Spend the final backend budget before flush, independently of scheduling.
		_, cancel := out.cleanupContext()
		cancel()
		time.Sleep(2 * time.Second)
		_ = peer.Close()
		<-s.Done()
		_, retained := liveRequestOwners.Load(out.owner)
		require.False(t, retained)
		rows, err := s.requestStore.Length(context.Background())
		require.NoError(t, err)
		require.Zero(t, rows)
		require.Zero(t, s.Stats().PendingRepairs)
	})
}

func TestWindowDelayedReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := lifecycleSettings()
		cfg.ExpireCheckTimer = time.Hour
		cfg.PduExpireTimeOut = time.Second
		var expected, unexpected, expired int
		cfg.OnExpectedPduResponse = func(Response) { expected++ }
		cfg.OnUnexpectedPduResponse = func(pdu.PDU) { unexpected++ }
		cfg.OnExpiredPduRequest = func(pdu.PDU) bool { expired++; return false }
		s, peer := testClient(t, cfg)
		req := pdu.NewSubmitSM()
		require.NoError(t, s.Submit(req))
		original := readPacket(t, peer)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		s.bound().expireRequests()
		require.Equal(t, 1, expired)
		require.Zero(t, s.Stats().RequestsOutstanding)
		next := pdu.NewSubmitSM()
		next.SetSequenceNumber(req.GetSequenceNumber())
		require.ErrorIs(t, s.TrySubmit(next), ErrSequenceInUse)
		writeWire(t, peer, original.GetResponse())
		synctest.Wait()
		require.Equal(t, 1, unexpected)
		require.Zero(t, expected)
		require.NoError(t, s.TrySubmit(next))
		writeWire(t, peer, readPacket(t, peer).GetResponse())
		synctest.Wait()
		require.Equal(t, 1, expected)
	})
}

// Deadline installation is inside writeMu, after the queue and store checks.
// Cancellation here must still release the last window slot without a write.
func TestQueuedCancellationAtTransport(t *testing.T) {
	local, peer := net.Pipe()
	gate := &beforeWriteConn{Conn: local, entered: make(chan struct{}), release: make(chan struct{})}
	failed := make(chan error, 1)
	cfg := lifecycleSettings()
	cfg.MaxWindowSize = 1
	cfg.OnSubmitError = func(_ pdu.PDU, err error) { failed <- err }
	s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(gate), nil }}, cfg)
	require.NoError(t, err)
	defer func() { _ = peer.Close(); _ = s.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := pdu.NewSubmitSM()
	require.NoError(t, s.SubmitContext(ctx, req))
	waitSignal(t, gate.entered)
	cancel()
	close(gate.release)
	select {
	case err := <-failed:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation was never reported")
	}
	require.Zero(t, s.Stats().RequestsOutstanding)
	require.Zero(t, s.Stats().PendingBytes)
	require.NoError(t, s.TrySubmit(req))
	require.Equal(t, req.GetSequenceNumber(), readPacket(t, peer).GetSequenceNumber())
}

func TestNegotiatedErrorDiagnostics(t *testing.T) {
	for _, version := range []byte{0x34, 0x50} {
		local, peer := net.Pipe()
		conn := NewConnection(local)
		conn.capabilities = PeerCapabilities{RequestedVersion: 0x50, EffectiveVersion: version, OptionalParams: true}
		t.Cleanup(func() { _ = peer.Close(); _ = conn.Close() })
		for _, p := range []pdu.PDU{pdu.NewBindTransceiverResp(), pdu.NewSubmitSMResp()} {
			p.SetCommandStatus(data.ESME_RSYSERR)
			p.SetSequenceNumber(83)
			p.RegisterOptionalParam(pdu.NewField(pdu.TagAdditionalStatusInfoText, []byte("diagnostic\x00")))
			done := make(chan error, 1)
			go func() { _, err := conn.WritePDU(p); done <- err }()
			reply := readPacket(t, peer)
			require.NoError(t, <-done)
			require.Equal(t, p.GetHeader().CommandID, reply.GetHeader().CommandID)
			require.Equal(t, int32(83), reply.GetSequenceNumber())
			require.Equal(t, data.ESME_RSYSERR, reply.GetHeader().CommandStatus)
			_, ok := reply.GetOptionalParam(pdu.TagAdditionalStatusInfoText)
			require.False(t, ok)
			require.Equal(t, int32(16), reply.GetHeader().CommandLength)
			require.Len(t, p.GetOptionalParameters(), 1)
		}
	}
}

func TestClientAbortInterruptsDrain(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			failed := make(chan error, 1)
			s, peer := testClient(t, Settings{WriteTimeout: time.Hour, OnSubmitError: func(_ pdu.PDU, err error) { failed <- err }})
			writeWire(t, peer, pdu.NewDeliverSM())
			synctest.Wait()
			if graceful {
				go func() { _ = s.Close() }()
				<-s.bound().out.stopped
			}
			start := time.Now()
			require.NoError(t, s.Abort())
			require.Zero(t, time.Since(start))
			require.Len(t, failed, 1)
			assertConnectionClosed(t, peer)
		})
	}
}

func TestServerShutdownDuringAcceptedUnbind(t *testing.T) {
	accepted, release := make(chan struct{}), make(chan struct{})
	srv, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{OnSessionBound: func(s *ServerSession) {
		// Pause after the reader enters the reply gate, before beginClose.
		in := s.trx.Load().in
		handle := in.onUnbind
		in.onUnbind = func() { close(accepted); <-release; handle() }
	}})
	peer, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	req := pdu.NewUnbind()
	req.SetSequenceNumber(1234)
	writeWire(t, peer, req)
	waitSignal(t, accepted)
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(context.Background()) }()
	waitSignal(t, s.Done())
	close(release)
	require.Equal(t, CloseReasonServerShutdown, s.CloseReason())
	reply := readPacket(t, peer)
	require.IsType(t, &pdu.UnbindResp{}, reply)
	require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
	require.True(t, reply.IsOk())
	require.NoError(t, <-done)
	assertConnectionClosed(t, peer)
}

func TestQueuedCancellationMissingRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := lifecycleSettings()
		cfg.MaxWindowSize = 1
		failed := make(chan error, 2)
		cfg.OnSubmitError = func(_ pdu.PDU, err error) { failed <- err }
		s, peer := testClient(t, cfg)
		require.NoError(t, s.Submit(pdu.NewEnquireLinkResp()))
		synctest.Wait()
		req := pdu.NewSubmitSM()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		require.NoError(t, s.SubmitContext(ctx, req))
		rows, err := s.requestStore.List(t.Context())
		require.NoError(t, err)
		require.Len(t, rows, 1)
		removed, err := s.requestStore.Delete(t.Context(), rows[0])
		require.NoError(t, err)
		require.True(t, removed)
		cancel()
		require.IsType(t, &pdu.EnquireLinkResp{}, readPacket(t, peer))
		synctest.Wait()
		require.Len(t, failed, 1)
		require.ErrorIs(t, <-failed, context.Canceled)
		require.Zero(t, s.Stats().RequestsOutstanding)
		require.Zero(t, s.Stats().PendingBytes)
		require.NoError(t, s.TrySubmit(req))
		require.Equal(t, req.GetSequenceNumber(), readPacket(t, peer).GetSequenceNumber())
		synctest.Wait()
		require.Empty(t, failed)
	})
}

func TestCallbackUnbindRejected(t *testing.T) {
	for _, window := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			failed := make(chan error, 2)
			callback := func(pdu.PDU) (pdu.PDU, bool) { return pdu.NewUnbind(), false }
			cfg := Settings{OnAllPDU: callback}
			if window {
				cfg = lifecycleSettings()
				cfg.OnReceivedPduRequest = callback
			}
			cfg.OnSubmitError = func(_ pdu.PDU, err error) { failed <- err }
			s, peer := testClient(t, cfg)
			req := pdu.NewDeliverSM()
			writeWire(t, peer, req)
			reply := readPacket(t, peer)
			require.IsType(t, &pdu.DeliverSMResp{}, reply)
			require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
			require.Equal(t, data.ESME_RSYSERR, reply.GetHeader().CommandStatus)
			require.Len(t, failed, 1)
			require.ErrorIs(t, <-failed, ErrUnbindRequiresClose)
			require.NoError(t, s.TrySubmit(pdu.NewSubmitSM()))
			require.IsType(t, &pdu.SubmitSM{}, readPacket(t, peer))
		})
	}
}

// Observe the writer's pre-lock context check after deadline installation.
type preWriteContext struct {
	context.Context
	armed, checked chan struct{}
	once           sync.Once
}

func (c *preWriteContext) Err() error {
	err := c.Context.Err()
	select {
	case <-c.armed:
		c.once.Do(func() { close(c.checked) })
	default:
	}
	return err
}

func TestCancelWhileWaitingForTransmissionLock(t *testing.T) {
	for _, window := range []bool{false, true} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			local, peer := net.Pipe()
			writes := &lifecycleWriteConn{Conn: local, entered: make(chan struct{})}
			gate := &beforeWriteConn{Conn: writes, entered: make(chan struct{}), release: make(chan struct{})}
			cfg := Settings{WriteTimeout: time.Second}
			if window {
				cfg = lifecycleSettings()
			}
			failed := make(chan error, 2)
			cfg.OnSubmitError = func(_ pdu.PDU, err error) { failed <- err }
			s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return NewConnection(gate), nil }}, cfg)
			require.NoError(t, err)
			defer func() { _ = peer.Close(); _ = s.Close() }()
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := &preWriteContext{Context: parent, armed: gate.release, checked: make(chan struct{})}
			req := pdu.NewSubmitSM()
			require.NoError(t, s.SubmitContext(ctx, req))
			waitSignal(t, gate.entered)
			owner := s.bound().out.ownerState
			func() {
				owner.mu.Lock()
				defer owner.mu.Unlock()
				close(gate.release)
				waitSignal(t, ctx.checked)
				cancel()
			}()
			select {
			case <-writes.entered:
				t.Fatal("cancelled request entered transport Write")
			case err := <-failed:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(2 * time.Second):
				t.Fatal("missing cancellation")
			}
			require.Zero(t, s.Stats().RequestsOutstanding)
			require.NoError(t, s.TrySubmit(req))
			require.Equal(t, req.GetSequenceNumber(), readPacket(t, peer).GetSequenceNumber())
		})
	}
}
