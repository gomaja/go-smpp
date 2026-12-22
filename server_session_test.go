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

func serverFixture(t *testing.T, settings ServerSettings, cfg SystemIDConfig) (*Server, *pipeListener, <-chan *ServerSession) {
	t.Helper()
	bound := make(chan *ServerSession, 8)
	original := settings.OnSessionBound
	settings.OnSessionBound = func(s *ServerSession) {
		bound <- s
		if original != nil {
			original(s)
		}
	}
	srv, l := pipeServer(t, settings, 0)
	if settings.BindAuthorizer == nil {
		cfg.SystemID, cfg.Password = "sys", NewSecret("pw")
		require.NoError(t, srv.StartSystemID(cfg))
	}
	return srv, l, bound
}

func boundPeer(t *testing.T, l *pipeListener, bound <-chan *ServerSession, bt pdu.BindingType, v byte) (net.Conn, *ServerSession) {
	t.Helper()
	c := pipeDial(t, l)
	require.Equal(t, data.ESME_ROK, pdu.ParseHeader([16]byte(bindPipe(t, c, bt, v))).CommandStatus)
	select {
	case s := <-bound:
		return c, s
	case <-time.After(2 * time.Second):
		t.Fatal("missing bound notification")
		return nil, nil
	}
}

func serverRequest(ctx context.Context, s *ServerSession, p pdu.PDU) <-chan transactionResult {
	ch := make(chan transactionResult, 1)
	go func() { resp, err := s.Request(ctx, p); ch <- transactionResult{resp, err} }()
	return ch
}

type admissionContext struct {
	context.Context
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *admissionContext) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.entered)
		if c.release != nil {
			<-c.release
		}
	})
	return c.Context.Done()
}

func TestServerDurableCloseBeforeSubmitReturns(t *testing.T) {
	events := make(chan ServerSessionCloseEvent, 2)
	srv, l, bound := serverFixture(t, ServerSettings{OnSessionClosed: func(e ServerSessionCloseEvent) { events <- e }}, SystemIDConfig{Limits: SessionLimits{SubmitQueueSize: 1}})
	c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	writeWire(t, c, pdu.NewEnquireLink())
	readPacket(t, c)
	// Fill the active write and its one-element queue. The third submit
	// must register a wait edge and clear it before returning.
	for range 2 {
		require.NoError(t, s.Submit(t.Context(), pdu.NewDeliverSM()))
	}
	ctx := &admissionContext{Context: t.Context(), entered: make(chan struct{})}
	result := make(chan error, 1)
	d := pdu.NewDeliverSM()
	go func() {
		info, err := srv.SubmitToSystemID(ctx, "sys", d)
		if info.ID != s.ID() {
			err = errors.New("changed generation")
		}
		result <- err
	}()
	waitSignal(t, ctx.entered)
	func() {
		// Delay only the deferred wait-edge removal. Both transport workers
		// already registered before we filled the queue.
		callbackRegistry.Lock()
		defer callbackRegistry.Unlock()
		for range 2 {
			readPacket(t, c)
		}
		require.Equal(t, d.GetSequenceNumber(), readPacket(t, c).GetSequenceNumber())
		require.NoError(t, c.Close())
		waitSignal(t, s.Done())
		select {
		case err := <-result:
			t.Fatalf("submit returned before wait edge removal (%v)", err)
		default:
		}
	}()
	require.NoError(t, <-result)
	waitSignal(t, s.finished)
	select {
	case <-s.Done():
	default:
		t.Fatal("late observer missed close")
	}
	require.ErrorIs(t, s.ClosedErr(), io.EOF)
	require.Equal(t, CloseReasonTransportError, s.CloseReason())
	require.Len(t, events, 1)
	e := <-events
	require.Equal(t, s.ID(), e.Info.ID)
	require.Equal(t, s.CloseReason(), e.Reason)
	require.Equal(t, s.ClosedErr(), e.Err)
	require.ErrorIs(t, srv.CloseSession(s.ID()), ErrSessionNotFound)
}

func TestServerFastResponseAndCorrelation(t *testing.T) {
	for _, kind := range []string{"ok", "throttled", "nack", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			forwarded := make(chan pdu.PDU, 4)
			completed := make(chan RequestEvent, 2)
			_, l, bound := serverFixture(t, ServerSettings{Observability: Observability{Hooks: Hooks{OnRequest: func(e RequestEvent) { completed <- e }}}}, SystemIDConfig{OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) { forwarded <- p; return nil, false }})
			c, s := boundPeer(t, l, bound, pdu.Receiver, 0x34)
			ctx := &admissionContext{Context: t.Context(), entered: make(chan struct{}), release: make(chan struct{})}
			defer func() {
				select {
				case <-ctx.release:
				default:
					close(ctx.release)
				}
			}()
			d := &countingPDU{PDU: pdu.NewDeliverSM()}
			ch := serverRequest(ctx, s, d)
			req := readPacket(t, c)
			waitSignal(t, ctx.entered)
			n := req.GetSequenceNumber()
			wrong := pdu.NewEnquireLinkResp()
			wrong.SetSequenceNumber(n)
			writeWire(t, c, wrong)
			unsolicited := req.GetResponse()
			unsolicited.SetSequenceNumber(n + 1)
			writeWire(t, c, unsolicited)
			resp := req.GetResponse()
			switch kind {
			case "throttled":
				resp.SetCommandStatus(data.ESME_RTHROTTLED)
			case "nack":
				resp = pdu.NewGenericNack()
				resp.SetSequenceNumber(n)
				resp.SetCommandStatus(data.ESME_RINVCMDID)
			}
			if kind == "malformed" {
				receiveLifecycleWrite(t, c, receiveLifecycleHeader(data.DELIVER_SM_RESP, n, []byte{0, 4, 36, 0, 2, 1}))
			} else {
				writeWire(t, c, resp)
			}
			select {
			case e := <-completed:
				require.Equal(t, s.ID(), e.SessionID)
			case <-time.After(time.Second):
				t.Fatal("reader failed to claim response")
			}
			close(ctx.release)
			r := awaitResult(t, ch)
			require.EqualValues(t, 1, d.calls.Load())
			require.Len(t, forwarded, 2)
			require.IsType(t, wrong, <-forwarded)
			require.Equal(t, n+1, (<-forwarded).GetSequenceNumber())
			switch kind {
			case "nack":
				requireOutcome(t, r, OutcomeGenericNack, true)
				require.True(t, r.response.IsGNack())
			case "malformed":
				requireOutcome(t, r, OutcomeDecodeError, true)
			default:
				require.NoError(t, r.err)
				require.IsType(t, &pdu.DeliverSMResp{}, r.response)
				require.Equal(t, kind == "ok", r.response.IsOk())
			}
		})
	}
}

func TestServerNativeBackpressure(t *testing.T) {
	pressure := make(chan WindowEvent, 4)
	srv, l, bound := serverFixture(t, ServerSettings{Observability: Observability{Hooks: Hooks{OnWindowPressure: func(e WindowEvent) { pressure <- e }}}}, SystemIDConfig{Limits: SessionLimits{MaxWindowSize: 2}})
	c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	a := serverRequest(t.Context(), s, pdu.NewDeliverSM())
	first := readPacket(t, c)
	b := serverRequest(t.Context(), s, pdu.NewDeliverSM())
	second := readPacket(t, c)
	require.ErrorIs(t, s.TrySubmit(pdu.NewDeliverSM()), ErrWindowsFull)
	require.EqualValues(t, 2, (<-pressure).Outstanding)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	third := pdu.NewDeliverSM()

	third.SetSequenceNumber(0)
	ch := serverRequest(ctx, s, third)
	select {
	case <-pressure:
	case <-time.After(time.Second):
		t.Fatal("request did not wait for capacity")
	}
	require.Zero(t, third.GetSequenceNumber())
	require.EqualValues(t, 2, s.Stats().RequestsOutstanding)
	select {
	case <-ch:
		t.Fatal("full registry rejected blocking request")
	default:
	}
	cancelled, stop := context.WithCancel(t.Context())
	pending := serverRequest(cancelled, s, pdu.NewDeliverSM())
	<-pressure
	stop()
	requireOutcome(t, awaitResult(t, pending), OutcomeCancelledBeforeWrite, false)
	writeWire(t, c, first.GetResponse())
	require.NoError(t, awaitResult(t, a).err)
	last := readPacket(t, c)
	writeWire(t, c, second.GetResponse())
	writeWire(t, c, last.GetResponse())
	require.NoError(t, awaitResult(t, b).err)
	require.NoError(t, awaitResult(t, ch).err)
	for _, m := range []MetricsSnapshot{srv.Stats(), s.Stats()} {
		require.EqualValues(t, 3, m.RequestsCompleted)
		require.Zero(t, m.RequestsOutstanding)
		require.EqualValues(t, 3, m.WindowFull)
	}
}

func TestServerSelectedSessionLoss(t *testing.T) {
	for _, peerUnbind := range []bool{false, true} {
		t.Run(fmt.Sprint(peerUnbind), func(t *testing.T) {
			events := make(chan ServerSessionCloseEvent, 4)
			srv, l, bound := serverFixture(t, ServerSettings{OnSessionClosed: func(e ServerSessionCloseEvent) { events <- e }}, SystemIDConfig{})
			c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
			other, live := boundPeer(t, l, bound, pdu.Receiver, 0x34)
			ch := make(chan transactionResult, 1)
			go func() {
				i, p, err := srv.RequestToSystemID(t.Context(), "sys", pdu.NewDeliverSM())
				if i.ID != s.ID() {
					err = errors.New("wrong session")
				}
				ch <- transactionResult{p, err}
			}()
			readPacket(t, c)
			want := CloseReasonTransportError
			if peerUnbind {
				want = CloseReasonPeerUnbind
				writeWire(t, c, pdu.NewUnbind())
				waitSignal(t, s.Done())
				require.ErrorIs(t, s.TrySubmit(pdu.NewDeliverSM()), ErrConnectionClosing)
				require.IsType(t, &pdu.UnbindResp{}, readPacket(t, c))
				assertConnectionClosed(t, c)
			} else {
				require.NoError(t, c.Close())
			}
			r := awaitResult(t, ch)
			requireOutcome(t, r, OutcomeSessionClosed, true)
			if peerUnbind {
				require.ErrorIs(t, r.err, ErrPeerUnbind)
			} else {
				require.ErrorIs(t, r.err, io.EOF)
			}
			waitSignal(t, s.finished)
			require.Equal(t, want, s.CloseReason())
			require.Len(t, events, 1)
			require.Equal(t, want, (<-events).Reason)
			require.EqualValues(t, 1, s.Stats().RequestsAbandoned)
			require.EqualValues(t, 1, srv.Stats().ActiveSessions)
			select {
			case <-live.Done():
				t.Fatal("unrelated connection closed")
			default:
			}
			i, err := srv.SubmitToSystemID(t.Context(), "sys", pdu.NewDeliverSM())
			require.NoError(t, err)
			require.Equal(t, live.ID(), i.ID)
			readPacket(t, other)
			_, again := boundPeer(t, l, bound, pdu.Receiver, 0x34)
			require.Equal(t, s.Info().RemoteAddr, again.Info().RemoteAddr)
			require.NotEqual(t, s.ID(), again.ID())
		})
	}
}

type deliveryFault struct {
	net.Conn
	n int
}

func (c deliveryFault) Write(b []byte) (int, error) {
	if pdu.ParseHeader([16]byte(b)).CommandID == data.DELIVER_SM {
		return c.n, io.ErrUnexpectedEOF
	}
	return c.Conn.Write(b)
}

func TestServerNativeWriteFailure(t *testing.T) {
	for _, n := range []int{0, 7} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{})
			c, raw := net.Pipe()
			defer func() { _ = c.Close() }()
			l.conns <- deliveryFault{raw, n}
			bindPipe(t, c, pdu.Transceiver, 0x34)
			s := <-bound
			r := awaitResult(t, serverRequest(t.Context(), s, pdu.NewDeliverSM()))
			if n == 0 {
				requireOutcome(t, r, OutcomeWriteError, false)
			} else {
				requireOutcome(t, r, OutcomePartialWrite, true)
			}
			waitSignal(t, s.Done())
			require.ErrorIs(t, s.ClosedErr(), io.ErrUnexpectedEOF)
		})
	}
}

func TestServerPublicationAndCloseOrder(t *testing.T) {
	events := make(chan string, 10)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var srv *Server
	var l *pipeListener
	settings := ServerSettings{
		OnSessionBound:  func(s *ServerSession) { events <- "server bound"; <-release },
		OnSessionClosed: func(ServerSessionCloseEvent) { events <- "server closed" },
		Observability:   Observability{Hooks: Hooks{OnSessionBound: func(SessionEvent) { events <- "hook bound" }, OnSessionClosed: func(SessionCloseEvent) { events <- "hook closed" }}}}
	srv, l = pipeServer(t, settings, 0)
	require.NoError(t, srv.StartSystemID(SystemIDConfig{SystemID: "sys", Password: NewSecret("pw"),
		OnSessionBound: func(s *ServerSession) {
			if current, ok := srv.Session(s.ID()); !ok || current != s || len(srv.Sessions("sys")) != 1 {
				t.Error("not published")
			}
			events <- "account bound"
		},
		OnSessionClosed: func(ServerSessionCloseEvent) { events <- "account closed" },
		OnPDU:           func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) { events <- "PDU"; return p.GetResponse(), true }}))
	c := pipeDial(t, l)
	b := pdu.NewBindRequest(pdu.Transceiver)
	b.SystemID, b.Password = "sys", NewSecret("pw")
	both := append(receiveLifecycleMarshal(t, b), receiveLifecycleMarshal(t, pdu.NewSubmitSM())...)
	sent := make(chan error, 1)
	go func() { _, err := c.Write(both); sent <- err }()
	readPacket(t, c)
	require.Equal(t, "account bound", <-events)
	require.Equal(t, "server bound", <-events)
	select {
	case err := <-sent:
		t.Fatalf("pipelined request read before bound callback returned (%v)", err)
	case <-time.After(30 * time.Millisecond):
	}
	s := srv.Sessions("sys")[0]
	unblock()
	require.NoError(t, <-sent)
	readPacket(t, c)
	waitSignal(t, s.finished)
	require.Equal(t, CloseReasonHandlerRequested, s.CloseReason())
	for _, want := range []string{"hook bound", "PDU", "account closed", "server closed", "hook closed"} {
		require.Equal(t, want, <-events)
	}
	require.Empty(t, events)
}

func TestServerPublicationRace(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprint(published), func(t *testing.T) {
			var binds, closes atomic.Int32
			srv, l, bound := serverFixture(t, ServerSettings{OnSessionBound: func(*ServerSession) { binds.Add(1) }, OnSessionClosed: func(ServerSessionCloseEvent) { closes.Add(1) }}, SystemIDConfig{})
			c, g := gatedDial(t, l, true)
			bindPipe(t, c, pdu.Transceiver, 0x34)
			waitSignal(t, g.entered)
			srv.mu.Lock()
			var session *ServerSession
			for s := range srv.connections {
				session = s
			}
			srv.mu.Unlock()
			if published {
				close(g.release)
				<-bound
			}
			stopped := make(chan struct{})
			go func() { srv.Stop(); close(stopped) }()
			waitSignal(t, session.Done())
			if !published {
				close(g.release)
			}
			waitSignal(t, stopped)
			require.Equal(t, published, binds.Load() == 1)
			require.Equal(t, binds.Load(), closes.Load())
		})
	}
}

func TestServerCallbackShutdownMatrix(t *testing.T) {
	for _, where := range []string{"bound", "pdu", "closed"} {
		for _, op := range []string{"session", "id", "account", "stop", "shutdown"} {
			t.Run(where+"/"+op, func(t *testing.T) {
				var srv *Server
				var l *pipeListener
				var s *ServerSession
				ready := make(chan *ServerSession, 1)
				returned := make(chan struct{})
				run := func() {
					defer close(returned)
					switch op {
					case "session":
						if err := s.Close(); err != nil {
							t.Error(err)
						}
					case "id":
						if err := srv.CloseSession(s.ID()); err != nil {
							t.Error(err)
						}
					case "account":
						srv.StopSystemID("sys")
					case "stop":
						srv.Stop()
					case "shutdown":
						if err := srv.Shutdown(t.Context()); err != nil {
							t.Error(err)
						}
					}
				}
				guard := func() {
					if _, err := s.Request(context.Background(), nil); !errors.Is(err, ErrWouldDeadlock) {
						t.Errorf("callback guard must precede validation: %v", err)
					}
					_, err := s.Request(t.Context(), pdu.NewDeliverSM())
					if !errors.Is(err, ErrWouldDeadlock) {
						t.Errorf("request guard: %v", err)
					}
					_, _, err = srv.RequestToSystemID(t.Context(), "sys", pdu.NewDeliverSM())
					if !errors.Is(err, ErrWouldDeadlock) || s.Stats().RequestsOutstanding != 0 {
						t.Error("routing bypassed guard")
					}
				}
				srv, l = pipeServer(t, ServerSettings{OnSessionBound: func(v *ServerSession) {
					s = v
					ready <- s
					if where == "bound" {
						guard()
						run()
					}
				}, OnSessionClosed: func(ServerSessionCloseEvent) {
					if where == "closed" {
						run()
					}
				}}, 0)
				require.NoError(t, srv.StartSystemID(SystemIDConfig{SystemID: "sys", Password: NewSecret("pw"), OnPDU: func(ServerSessionInfo, pdu.PDU) (pdu.PDU, bool) { guard(); run(); return nil, false }}))
				c := pipeDial(t, l)
				bindPipe(t, c, pdu.Transceiver, 0x34)
				v := <-ready
				if where == "pdu" {
					writeWire(t, c, pdu.NewSubmitSM())
				}
				if where == "closed" {
					require.NoError(t, c.Close())
				}
				waitSignal(t, returned)
				waitSignal(t, v.finished)
			})
		}
	}
}

func TestServerCrossCallbackCloseCycle(t *testing.T) {
	both := make(chan struct{}, 2)
	proceed := make(chan struct{})
	var sessions [2]*ServerSession
	var peers [2]net.Conn
	for i := range sessions {
		_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{OnPDU: func(ServerSessionInfo, pdu.PDU) (pdu.PDU, bool) {
			both <- struct{}{}
			<-proceed
			if err := sessions[1-i].Close(); err != nil {
				t.Error(err)
			}
			return nil, false
		}})
		peers[i], sessions[i] = boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	}
	for _, c := range peers {
		writeWire(t, c, pdu.NewSubmitSM())
		waitSignal(t, both)
	}
	close(proceed)
	for _, s := range sessions {
		waitSignal(t, s.finished)
	}
}

func TestServerConcurrentCloseJoinsCallbacks(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var count atomic.Int32
	srv, l, bound := serverFixture(t, ServerSettings{OnSessionClosed: func(ServerSessionCloseEvent) { count.Add(1); close(entered); <-release }}, SystemIDConfig{})
	c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	joins := make(chan struct{}, 4)
	go func() { _ = srv.CloseSession(s.ID()); joins <- struct{}{} }()
	waitSignal(t, s.Done())
	require.NoError(t, c.Close())
	waitSignal(t, entered)
	go func() { srv.Stop(); joins <- struct{}{} }()
	go func() { srv.StopSystemID("sys"); joins <- struct{}{} }()
	go func() { _ = srv.Shutdown(t.Context()); joins <- struct{}{} }()
	select {
	case <-joins:
		t.Fatal("external close escaped callback")
	default:
	}
	unblock()
	for range 4 {
		waitSignal(t, joins)
	}
	require.EqualValues(t, 1, count.Load())
	require.Equal(t, CloseReasonExplicit, s.CloseReason())
	require.ErrorIs(t, s.ClosedErr(), ErrConnectionClosing)
}

func TestServerSelectionAndDirectAPIs(t *testing.T) {
	srv, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{})
	var order []SessionID
	for range 3 {
		_, s := boundPeer(t, l, bound, pdu.Receiver, 0x34)
		order = append(order, s.ID())
	}
	for i := range 12 {
		s, err := srv.SelectSession("sys", pdu.NewDeliverSM())
		require.NoError(t, err)
		require.Equal(t, order[i%3], s.ID())
	}
	sessions := srv.Sessions("sys")
	sessions[0] = nil
	require.NotNil(t, srv.Sessions("sys")[0])
	_, tx := boundPeer(t, l, bound, pdu.Transmitter, 0x34)
	_, old := boundPeer(t, l, bound, pdu.Receiver, 0x33)
	require.ErrorIs(t, tx.Submit(t.Context(), pdu.NewDeliverSM()), ErrNoLiveSession)
	require.ErrorIs(t, tx.TrySubmit(pdu.NewDataSM()), ErrNoLiveSession)
	require.ErrorIs(t, tx.TrySubmit(pdu.NewAlertNotification()), ErrNoLiveSession)
	require.ErrorIs(t, old.TrySubmit(pdu.NewOutbind()), ErrNoLiveSession)
	require.ErrorAs(t, old.TrySubmit(payloadDelivery()), new(*UnsupportedOptionalParametersError))
	var nilPDU *pdu.DeliverSM
	require.Error(t, tx.TrySubmit(nilPDU))
	require.Error(t, old.Submit(t.Context(), nil))
	_, err := old.Request(t.Context(), pdu.NewAlertNotification())
	requireOutcome(t, transactionResult{err: err}, OutcomeRejected, false)
	for _, bad := range []SessionID{tx.ID(), old.ID()} {
		cfg := SystemIDConfig{SystemID: "sys", SessionSelector: func(c []SessionCandidate, h pdu.Header) (SessionID, error) {
			require.Len(t, srv.Sessions("sys"), 5)
			require.Len(t, c, 3)
			require.Equal(t, data.DELIVER_SM, h.CommandID)
			require.Equal(t, 64, c[0].WindowLimit)
			c[0].Info.ID = bad
			return bad, nil
		}}
		require.NoError(t, srv.UpdateSystemID(cfg, AccountUpdateFutureBinds))
		_, err = srv.SelectSession("sys", payloadDelivery())
		require.ErrorIs(t, err, ErrNoLiveSession)
	}
	seq, err := tx.NextSequence()
	require.NoError(t, err)
	ping := pdu.NewEnquireLink()
	ping.SetSequenceNumber(seq)
	require.NoError(t, srv.SubmitToSession(t.Context(), tx.ID(), ping))
	require.ErrorIs(t, srv.SubmitToSession(t.Context(), 0, ping), ErrSessionNotFound)
}

func TestServerTrySubmitInCallback(t *testing.T) {
	result := make(chan error, 1)
	writer := make(chan struct{})
	_, l, bound := serverFixture(t, ServerSettings{OnSessionBound: func(s *ServerSession) {
		if err := s.TrySubmit(pdu.NewDeliverSM()); err != nil {
			result <- err
			return
		}
		<-writer
		if err := s.TrySubmit(pdu.NewDeliverSM()); err != nil {
			result <- err
			return
		}
		result <- s.TrySubmit(pdu.NewDeliverSM())
	}}, SystemIDConfig{Limits: SessionLimits{SubmitQueueSize: 1}})
	c, raw := net.Pipe()
	defer func() { _ = c.Close() }()
	observed := &observeDeadlineConn{Conn: raw, deadlines: make(chan time.Time, 8), writes: make(chan struct{}, 8)}
	l.conns <- observed
	bindPipe(t, c, pdu.Transceiver, 0x34)
	<-bound
	waitSignal(t, observed.writes)
	waitSignal(t, observed.writes)
	close(writer)
	require.ErrorIs(t, <-result, ErrSubmitQueueFull)
}

func TestServerHandlerCorrelationAndDeadline(t *testing.T) {
	for _, kind := range []string{"sequence", "command", "encode", "valid"} {
		t.Run(kind, func(t *testing.T) {
			errs := make(chan error, 4)
			_, l, bound := serverFixture(t, ServerSettings{OnError: func(err error) { errs <- err }}, SystemIDConfig{OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) {
				r := p.GetResponse()
				switch kind {
				case "sequence":
					r.SetSequenceNumber(p.GetSequenceNumber() + 1)
				case "command":
					r = pdu.NewDeliverSMResp()
					r.SetSequenceNumber(p.GetSequenceNumber())
				case "encode":
					r.(*pdu.SubmitSMResp).MessageID = "bad\x00id"
				}
				return r, true
			}})
			c, raw := net.Pipe()
			defer func() { _ = c.Close() }()
			observed := &observeDeadlineConn{Conn: raw, deadlines: make(chan time.Time, 8), writes: make(chan struct{}, 8)}
			l.conns <- observed
			bindPipe(t, c, pdu.Transceiver, 0x34)
			s := <-bound
			req := pdu.NewSubmitSM()
			writeWire(t, c, req)
			r := readPacket(t, c)
			require.IsType(t, &pdu.SubmitSMResp{}, r)
			require.Equal(t, req.GetSequenceNumber(), r.GetSequenceNumber())
			require.False(t, (<-observed.deadlines).IsZero())
			waitSignal(t, s.finished)
			require.Equal(t, CloseReasonHandlerRequested, s.CloseReason())
			if kind == "valid" {
				require.True(t, r.IsOk())
				return
			}
			require.Equal(t, data.ESME_RSYSERR, r.GetHeader().CommandStatus)
			require.EqualValues(t, 16, r.GetHeader().CommandLength)
			require.ErrorContains(t, <-errs, "remote pipe")
		})
	}
}

// Pause immediately before the writer's final admission check.
type beforeWriteConn struct {
	net.Conn
	once             sync.Once
	entered, release chan struct{}
}

func (c *beforeWriteConn) SetWriteDeadline(d time.Time) error {
	c.once.Do(func() { close(c.entered); <-c.release })
	return c.Conn.SetWriteDeadline(d)
}

func TestServerPeerUnbindStopsWaitingWriter(t *testing.T) {
	_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{})
	c, raw := net.Pipe()
	defer func() { _ = c.Close() }()
	g := &beforeWriteConn{Conn: raw, entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(g.release) }) }
	defer unblock()
	l.conns <- g
	bindPipe(t, c, pdu.Transceiver, 0x34)
	s := <-bound
	pending := serverRequest(t.Context(), s, pdu.NewDeliverSM())
	waitSignal(t, g.entered)
	require.NoError(t, s.TrySubmit(pdu.NewDeliverSM()))
	writeWire(t, c, pdu.NewUnbind())
	waitSignal(t, s.Done())
	r := awaitResult(t, pending)
	requireOutcome(t, r, OutcomeSessionClosed, false)
	require.ErrorIs(t, r.err, ErrPeerUnbind)
	unblock()
	require.IsType(t, &pdu.UnbindResp{}, readPacket(t, c))
	assertConnectionClosed(t, c)
	waitSignal(t, s.finished)
	require.EqualValues(t, 1, s.Stats().PDUsWritten)
}

func TestServerKeepaliveAndPendingByteLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{
			Limits: SessionLimits{MaxPendingBytes: 16}, Keepalive: KeepaliveSettings{Interval: time.Second, MaxMissed: 1},
		})
		c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
		require.ErrorIs(t, s.TrySubmit(pdu.NewDeliverSM()), ErrPendingBytesLimit)
		require.NoError(t, c.SetDeadline(time.Time{}))
		require.IsType(t, &pdu.EnquireLink{}, readPacket(t, c))
		<-s.finished
		require.ErrorIs(t, s.ClosedErr(), ErrKeepaliveTimeout)
		require.Equal(t, CloseReasonKeepaliveTimeout, s.CloseReason())
		require.EqualValues(t, 1, s.Stats().EnquireTimeouts)
	})
}

func TestServerReplyWatchdogBehindWriter(t *testing.T) {
	closed := make(chan ServerSessionCloseEvent, 1)
	srv, l, bound := serverFixture(t, ServerSettings{OnSessionClosed: func(e ServerSessionCloseEvent) { closed <- e }}, SystemIDConfig{MaxSessions: 1, UnbindTimeout: 50 * time.Millisecond})
	peer, raw := net.Pipe()
	defer func() { _ = peer.Close() }()
	observed := &observeDeadlineConn{Conn: raw, deadlines: make(chan time.Time, 8), writes: make(chan struct{}, 8)}
	l.conns <- observed
	bindPipe(t, peer, pdu.Transceiver, 0x34)
	s := <-bound
	waitSignal(t, observed.writes)
	require.NoError(t, s.Submit(t.Context(), pdu.NewDeliverSM()))
	waitSignal(t, observed.writes)
	// The delivery holds writeMu until the transport is interrupted.
	bad := receiveLifecycleHeader(data.SUBMIT_SM, 9, nil)
	bad[3] = 15
	receiveLifecycleWrite(t, peer, bad)
	select {
	case <-s.finished:
	case <-time.After(time.Second):
		t.Fatal("framing response blocked behind application write")
	}
	require.Len(t, closed, 1)
	require.Equal(t, CloseReasonProtocolError, (<-closed).Reason)
	require.Zero(t, srv.Stats().ActiveSessions)
	_, replacement := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	require.NotEqual(t, s.ID(), replacement.ID())
}

func TestServerReplyWatchdogStopsBeforeHook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		settings := ServerSettings{Observability: Observability{Hooks: Hooks{OnPDU: func(e PDUEvent) {
			if e.Direction == DirectionOutbound && e.CommandID == data.ENQUIRE_LINK_RESP && calls.Add(1) == 1 {
				time.Sleep(100 * time.Millisecond)
			}
		}}}}
		_, l, bound := serverFixture(t, settings, SystemIDConfig{UnbindTimeout: 30 * time.Millisecond})
		c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
		writeWire(t, c, pdu.NewEnquireLink())
		readPacket(t, c)
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())
		require.Equal(t, CloseReasonUnknown, s.CloseReason())
		writeWire(t, c, pdu.NewEnquireLink())
		require.IsType(t, &pdu.EnquireLinkResp{}, readPacket(t, c))
	})
}

func TestServerKeepalivePublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		settings := ServerSettings{OnSessionBound: func(s *ServerSession) {
			if err := s.Submit(t.Context(), pdu.NewDeliverSM()); err != nil {
				t.Error(err)
			}
			<-release
		}}
		k := KeepaliveSettings{Interval: 20 * time.Millisecond, ResponseLimit: 20 * time.Millisecond, MaxMissed: 1}
		_, l, bound := serverFixture(t, settings, SystemIDConfig{Keepalive: k, WriteTimeout: time.Second})
		c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
		require.IsType(t, &pdu.DeliverSM{}, readPacket(t, c))
		time.Sleep(5 * k.Interval)
		synctest.Wait()
		// An early probe could be blocked in Write even with no timeout recorded.
		require.True(t, s.connection.writeMu.TryLock(), "probe attempted before publication")
		s.connection.writeMu.Unlock()
		require.Equal(t, CloseReasonUnknown, s.CloseReason())
		unblock()
		synctest.Wait()
		start := time.Now()
		probe := readPacket(t, c)
		require.Equal(t, k.Interval, time.Since(start))
		require.IsType(t, &pdu.EnquireLink{}, probe)
		writeWire(t, c, probe.GetResponse())
		writeWire(t, c, pdu.NewEnquireLink())
		require.IsType(t, &pdu.EnquireLinkResp{}, readPacket(t, c))
		require.Zero(t, s.Stats().EnquireTimeouts)
	})
}

func TestServerLegacyMessageID(t *testing.T) {
	errs := make(chan error, 4)
	ids := make(chan string, 2)
	_, l, bound := serverFixture(t, ServerSettings{OnError: func(err error) { errs <- err }}, SystemIDConfig{OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) {
		r := p.GetResponse().(*pdu.SubmitSMResp)
		r.MessageID = <-ids
		return r, false
	}})
	c, s := boundPeer(t, l, bound, pdu.Transmitter, 0x33)
	for _, id := range []string{"123456789", "12345678"} {
		ids <- id
		req := pdu.NewSubmitSM()
		writeWire(t, c, req)
		reply := readPacket(t, c).(*pdu.SubmitSMResp)
		require.Equal(t, req.GetSequenceNumber(), reply.GetSequenceNumber())
		if len(id) == 8 {
			require.True(t, reply.IsOk())
			require.Equal(t, id, reply.MessageID)
			require.Empty(t, errs)
		} else {
			require.Equal(t, data.ESME_RSYSERR, reply.CommandStatus)
			require.EqualValues(t, 16, reply.CommandLength)
			require.Len(t, errs, 1)
			require.ErrorIs(t, <-errs, pdu.ErrEncode)
		}
	}
	for _, p := range []pdu.PDU{&pdu.SubmitMultiResp{MessageID: "1234567é"}, &pdu.DeliverSMResp{MessageID: "123456789"}, &pdu.DataSMResp{MessageID: "123456789"}, &pdu.QuerySMResp{MessageID: "123456789"}} {
		_, err := s.preparePDU(p)
		require.ErrorIs(t, err, pdu.ErrEncode)
	}
}
