package gosmpp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync/atomic"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

// ServerSessionInfo is a snapshot of one successful bind.
type ServerSessionInfo struct {
	ID               SessionID
	SystemID         string
	SystemType       string
	BindingType      pdu.BindingType
	InterfaceVersion byte
	PeerVersion      byte
	Capabilities     PeerCapabilities
	AddressRange     pdu.AddressRange
	LocalAddr        net.Addr
	RemoteAddr       net.Addr
	BoundAt          time.Time
}

type ServerSessionCloseEvent struct {
	Info   ServerSessionInfo
	Reason CloseReason
	Err    error
}

// ServerSession identifies a single transport generation. Keep the handle
// to observe its final state even after it disappears from server routing.
type ServerSession struct {
	server                 *Server
	conn                   net.Conn
	connection             *Connection
	id                     SessionID
	info                   ServerSessionInfo
	systemID               string
	bindingType            pdu.BindingType
	interfaceVersion       byte
	account                *accountState
	config                 SystemIDConfig
	cancelAuth             context.CancelFunc
	authDone               chan struct{}
	bindDiagnosticReported bool
	trx                    atomic.Pointer[transceivable]
	startGate              chan struct{}
	published              bool // server.mu
	closing                atomic.Bool
	closed                 atomic.Bool
	reason                 CloseReason
	cause                  error
	graceful               bool
	drained                <-chan struct{}
	done                   chan struct{}
	transportDone          chan struct{}
	finished               chan struct{}
}

func newServerSession(conn net.Conn, srv *Server) *ServerSession {
	return &ServerSession{
		server:        srv,
		conn:          conn,
		id:            nextSessionID(),
		startGate:     make(chan struct{}),
		done:          make(chan struct{}),
		transportDone: make(chan struct{}),
		finished:      make(chan struct{}),
	}
}

func cloneAddr(a net.Addr) net.Addr {
	if tcp, ok := a.(*net.TCPAddr); ok {
		c := *tcp
		c.IP = slices.Clone(tcp.IP)
		return &c
	}
	return a
}

func (s *ServerSession) ID() SessionID { return s.id }
func (s *ServerSession) Info() ServerSessionInfo {
	i := s.info
	i.LocalAddr = cloneAddr(i.LocalAddr)
	i.RemoteAddr = cloneAddr(i.RemoteAddr)
	return i
}

// Done closes after removal from routing and completion of native waiters.
// Close also joins the workers and close callbacks outside callback cycles.
func (s *ServerSession) Done() <-chan struct{} { return s.done }
func (s *ServerSession) CloseReason() CloseReason {
	select {
	case <-s.done:
		return s.reason
	default:
		return CloseReasonUnknown
	}
}
func (s *ServerSession) ClosedErr() error {
	select {
	case <-s.done:
		return s.cause
	default:
		return nil
	}
}
func (s *ServerSession) Stats() MetricsSnapshot { return s.trx.Load().Stats() }
func (s *ServerSession) NextSequence() (int32, error) {
	if s.closing.Load() {
		return 0, ErrConnectionClosing
	}
	return s.trx.Load().NextSequence()
}

func (s *ServerSession) validateOutbound(p pdu.PDU) error {
	if isNil(p) {
		return errors.New("nil PDU")
	}
	return s.eligible(p.GetHeader().CommandID, hasOptionalParameters(p))
}

// Submit validates and encodes once, waiting only for admission.
func (s *ServerSession) Submit(ctx context.Context, p pdu.PDU) error {
	if err := s.validateOutbound(p); err != nil {
		return err
	}
	_, err := s.trx.Load().out.submit(ctx, p, submitChecked, nil)
	return err
}

func (s *ServerSession) TrySubmit(p pdu.PDU) error {
	if err := s.validateOutbound(p); err != nil {
		return err
	}
	return s.trx.Load().TrySubmit(p)
}

// Request registers a waiter before transmission. Inspect IsOk on typed
// replies, and RequestError.Written before considering any retry.
func (s *ServerSession) Request(ctx context.Context, p pdu.PDU) (pdu.PDU, error) {
	if callbackWorkerRegistered(callbackGoroutineID()) {
		return nil, ErrWouldDeadlock
	}
	t := s.trx.Load()
	if !isNil(p) && uint32(p.GetHeader().CommandID)&0x80000000 != 0 {
		return nil, t.out.requestError(p, OutcomeRejected, false, errors.New("response command cannot initiate a request"))
	}
	if err := s.validateOutbound(p); err != nil {
		if errors.Is(err, ErrConnectionClosing) {
			<-s.done
			return nil, t.out.requestError(p, OutcomeSessionClosed, false, s.cause)
		}
		return nil, t.out.requestError(p, OutcomeRejected, false, err)
	}
	return t.Request(ctx, p)
}

func (s *ServerSession) Close() error {
	srv := s.server
	srv.mu.Lock()
	s.beginCloseLocked(CloseReasonExplicit, ErrConnectionClosing, true)
	srv.mu.Unlock()
	joinCallbackScope(&srv.callbacks, s.finished)
	return nil
}

// The first terminal transition owns the reason. Accepted replies drain independently.
// No network operation or application callback runs under the routing lock.
func (s *ServerSession) beginCloseLocked(reason CloseReason, cause error, graceful bool) bool {
	if s.closing.Load() {
		return false
	}
	t := s.trx.Load()
	if t != nil {
		s.drained = t.in.replies.seal()
	}
	s.closing.Store(true)
	s.reason, s.cause, s.graceful = reason, cause, graceful
	if s.cancelAuth != nil {
		s.cancelAuth()
	}
	srv := s.server
	if s.published {
		delete(srv.sessionsByID, s.id)
		list := srv.sessions[s.systemID]
		i := slices.Index(list, s)
		list = slices.Delete(list, i, i+1)
		if len(list) == 0 {
			delete(srv.sessions, s.systemID)
		} else {
			srv.sessions[s.systemID] = list
		}
	}
	if t != nil {
		t.out.halt(cause)
	}
	close(s.done)
	return true
}

func (s *ServerSession) draining() bool {
	select {
	case <-s.done:
		return s.graceful
	default:
		return false
	}
}

func (s *ServerSession) beginClose(reason CloseReason, cause error) bool {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	return s.beginCloseLocked(reason, cause, false)
}

func (s *ServerSession) transportFailure(err error) bool {
	reason := CloseReasonTransportError
	if errors.Is(err, ErrKeepaliveTimeout) {
		reason = CloseReasonKeepaliveTimeout
	}
	if errors.Is(err, pdu.ErrInvalidCommandLength) {
		reason = CloseReasonProtocolError
	}
	return s.beginClose(reason, err)
}

func (s *ServerSession) closeTransport() {
	if s.closed.CompareAndSwap(false, true) {
		_ = s.conn.Close()
		close(s.transportDone)
	}
}

// Interrupt a blocked write or TLS close_notify, including during drain.
func (s *ServerSession) abort() {
	if c, ok := s.conn.(*tls.Conn); ok {
		_ = c.NetConn().Close()
	}
	s.closeTransport()
}

func (s *ServerSession) close() {
	s.beginClose(CloseReasonExplicit, ErrConnectionClosing)
	s.closeTransport()
}

func (s *ServerSession) finish() {
	s.close()
	if s.authDone != nil {
		<-s.authDone
	}
	if t := s.trx.Load(); t != nil {
		t.stop(ConnectionIssue)
		<-t.done
	}
	srv := s.server
	srv.mu.Lock()
	if s.account != nil {
		s.account.currentSession--
		if s.account.dynamic && s.account.currentSession == 0 && srv.credStore[s.systemID] == s.account {
			delete(srv.credStore, s.systemID)
		}
		s.account = nil
	}
	if s.published {
		srv.metrics.ActiveSessions.Add(-1)
	}
	srv.mu.Unlock()
	if s.published {
		s.notifyClosed()
	}
	srv.mu.Lock()
	delete(srv.connections, s)
	close(s.finished)
	srv.mu.Unlock()
}

func (s *ServerSession) unbindTimeout() time.Duration {
	if s.config.UnbindTimeout > 0 {
		return s.config.UnbindTimeout
	}
	if s.server.settings.UnbindTimeout > 0 {
		return s.server.settings.UnbindTimeout
	}
	return unbindWriteTimeout
}

func (s *ServerSession) responseWriteTimeout(control bool) time.Duration {
	if s.config.WriteTimeout > 0 {
		return s.config.WriteTimeout
	}
	// An application acknowledgement has its own budget even when
	// UnbindTimeout is explicitly configured for terminal traffic.
	if !control {
		return DefaultBindTimeout
	}
	if s.config.UnbindTimeout > 0 {
		return s.config.UnbindTimeout
	}
	if s.server.settings.UnbindTimeout > 0 {
		return s.server.settings.UnbindTimeout
	}
	return DefaultBindTimeout
}

// SMPP v3.4 §4.2. Accepted handlers keep their response write budget.
// Start the shorter unbind watchdog only after the last reply finishes.
func (s *ServerSession) unbind() {
	if s.drained != nil {
		select {
		case <-s.drained:
		case <-s.transportDone:
			return
		}
	}
	if s.closed.Load() {
		return
	}
	timeout := s.unbindTimeout()
	defer s.closeTransport()
	n, err := s.trx.Load().out.nextSequence()
	if err != nil {
		return
	}
	p := pdu.NewUnbind()
	p.SetSequenceNumber(n)
	if err = s.writeResponse(p, timeout, true); err != nil {
		s.reportResponseError(p, err)
	}
}

func (s *ServerSession) startIO() error {
	if err := s.conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	cfg := s.config
	limits := cfg.Limits.withDefaults(s.server.settings.DefaultSessionLimits)
	settings := Settings{
		ReadTimeout:         cfg.ReadTimeout,
		WriteTimeout:        cfg.WriteTimeout,
		Keepalive:           cfg.Keepalive,
		ReadBufferSize:      limits.ReadBufferSize,
		SubmitQueueSize:     limits.SubmitQueueSize,
		MaxInFlightRequests: limits.MaxWindowSize,
		MaxPendingBytes:     limits.MaxPendingBytes,
		metrics:             &s.server.metrics,
		Observability:       s.server.settings.Observability,
		OnAllPDU:            s.handlePDU,
		OnReceivingError:    s.reportIOError,
		OnSubmitError:       s.reportSubmitError,
	}
	if s.connection == nil {
		s.connection = NewConnection(s.conn)
		s.connection.id = s.id
	}
	t := newTransceivable(s.connection, settings, nil)
	t.callbacks.parent = &s.server.callbacks
	t.in.startGate = s.startGate
	t.out.keepaliveGate = s.startGate
	t.in.onWriteTimeout = s.replyTimeout
	t.in.settings.WriteTimeout = s.responseWriteTimeout(true)
	t.in.maxPDUSize = s.server.settings.Limits.MaxPDUSize
	t.in.onTerminal = s.transportFailure
	t.in.onUnbind = func() { s.beginClose(CloseReasonPeerUnbind, ErrPeerUnbind) }
	t.in.requestClose = func(State) {
		s.transportFailure(t.out.terminalError())
		if !s.graceful {
			s.closeTransport()
		}
	}
	t.out.onWriteFailure = func(err error) {
		if s.transportFailure(err) || (s.CloseReason() == CloseReasonPeerUnbind && !errors.Is(err, ErrConnectionClosing)) {
			s.closeTransport()
		}
	}
	t.out.requestClose = func(State) {
		if err := t.out.terminalError(); s.transportFailure(err) {
			s.closeTransport()
			s.server.settings.Observability.failure(s.id, err)
		}
	}
	s.trx.Store(t)
	t.start()
	return nil
}

func (s *ServerSession) replyTimeout() {
	s.transportFailure(context.DeadlineExceeded)
	s.abort()
}

func (s *ServerSession) writeResponse(p pdu.PDU, timeout time.Duration, final bool) error {
	out := s.trx.Load().out
	frame, err := s.connection.encodeFrame(p)
	if err != nil {
		out.settings.metrics.EncodeErrors.Add(1)
		return err
	}
	start := time.Now()
	n, err := s.connection.writeFrameBounded(frame, timeout, final, s.replyTimeout)
	if err == nil {
		out.activity.Store(out.now().UnixNano())
	} else if s.transportFailure(err) {
		s.closeTransport()
	}
	out.observeWrite(p, n, err, time.Time{}, start, time.Now())
	return err
}

// SMPP v3.4 §§2.8, 4.2, 4.11, 5.1.3–4. A terminal reply belongs
// to the reader. Queued application writes lose admission before it starts.
func (s *ServerSession) handlePDU(p pdu.PDU) (pdu.PDU, bool) {
	var response pdu.PDU
	var closeBind bool
	seq := p.GetSequenceNumber()
	fallback := func(status data.CommandStatusType) pdu.PDU {
		if !p.CanResponse() {
			return nil
		}
		r := p.GetResponse()
		r.SetCommandStatus(status)
		r.SetSequenceNumber(seq)
		return headerOnlyResponse{r}
	}
	switch request := p.(type) {
	case *pdu.Unbind:
		// SMPP v5 §2.3.5. Admission precedes onUnbind, so local
		// shutdown may own the reason. Close before releasing the reply
		// gate to prevent a second, locally initiated unbind.
		defer s.closeTransport()
		closeBind = true
		response = request.GetResponse()
	case *pdu.EnquireLink:
		response = request.GetResponse()
	case *pdu.BindRequest:
		response = request.GetResponse()
		response.SetCommandStatus(data.ESME_RALYBND)
	default:
		if s.closed.Load() || (s.closing.Load() && !p.CanResponse()) {
			return nil, false
		}
		if !s.permitsInbound(p) {
			response = fallback(data.ESME_RINVBNDSTS)
		} else if s.config.OnPDU != nil {
			expected := expectedResponse(p)
			response, closeBind = s.config.OnPDU(s.Info(), p)
			if closeBind {
				closeBind = s.beginClose(CloseReasonHandlerRequested, ErrConnectionClosing)
				if closeBind {
					defer s.closeTransport()
				}
			}
			if s.closed.Load() {
				return nil, false
			}
			if response != nil && (isNil(response) || expected == 0 || response.GetSequenceNumber() != seq || !responseMatchesExpected(response, expected)) {
				s.server.reportWorkerError(s.contextError(fmt.Errorf("mismatched handler response: expected command %v or generic_nack with sequence %d", expected, seq)))
				response = fallback(data.ESME_RSYSERR)
			}
		} else {
			response = fallback(data.ESME_RSYSERR)
		}
	}
	if response == nil {
		return nil, false
	}
	_, unbind := p.(*pdu.Unbind)
	timeout := s.responseWriteTimeout(unbind)
	prepared, err := s.preparePDU(response)
	if err == nil {
		err = s.writeResponse(prepared, timeout, closeBind)
	}
	if err != nil {
		s.reportResponseError(response, err)
		if errors.Is(err, pdu.ErrEncode) {
			replacement := fallback(data.ESME_RSYSERR)
			if replacement == nil {
				return nil, false
			}
			err = s.writeResponse(replacement, timeout, closeBind)
			if err != nil {
				s.reportResponseError(replacement, err)
			}
		}
		if err != nil {
			s.transportFailure(err)
			s.closeTransport()
		}
	}
	return nil, false
}

func (s *ServerSession) observeBind(err error) {
	o := s.server.settings.Observability
	if o.Hooks.OnBind == nil && o.Logger == nil {
		return
	}
	e := BindEvent{SessionID: s.id, BindingType: s.bindingType, Err: safeError(err)}
	if err != nil {
		e.Status = data.ESME_RBINDFAIL
		if b, ok := errors.AsType[*ServerBindError](err); ok && b.CommandStatus != data.ESME_ROK {
			e.Status = b.CommandStatus
		}
	}
	if l := o.Logger; l != nil && l.Enabled(context.Background(), slog.LevelInfo) {
		l.Info("SMPP bind", "session", s.id, "status", e.Status)
	}
	if h := o.Hooks.OnBind; h != nil {
		h(e)
	}
}
func (s *ServerSession) notifyBound() {
	if h := s.config.OnSessionBound; h != nil {
		h(s)
	}
	if h := s.server.settings.OnSessionBound; h != nil {
		h(s)
	}
	if h := s.server.settings.Observability.Hooks.OnSessionBound; h != nil {
		i := s.Info()
		h(SessionEvent{SessionInfo{
			ID:           i.ID,
			SystemID:     i.SystemID,
			SMSCSystemID: s.server.settings.SystemID,
			BindingType:  i.BindingType,
			Capabilities: i.Capabilities,
			LocalAddr:    i.LocalAddr,
			RemoteAddr:   i.RemoteAddr,
			BoundAt:      i.BoundAt,
		}})
	}
}
func (s *ServerSession) notifyClosed() {
	if h := s.config.OnSessionClosed; h != nil {
		h(ServerSessionCloseEvent{s.Info(), s.reason, s.cause})
	}
	if h := s.server.settings.OnSessionClosed; h != nil {
		h(ServerSessionCloseEvent{s.Info(), s.reason, s.cause})
	}
	o := s.server.settings.Observability
	if l := o.Logger; l != nil && l.Enabled(context.Background(), slog.LevelInfo) {
		l.Info("SMPP session closed", "session", s.id, "reason", s.reason)
	}
	if h := o.Hooks.OnSessionClosed; h != nil {
		h(SessionCloseEvent{s.id, s.reason, safeError(s.cause)})
	}
}
