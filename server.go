package gosmpp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

// ErrNoLiveSession indicates that a system ID has no session able to accept a
// PDU: either it has no sessions at all, or every session it has is closed.
// SubmitToSystemID returns it so callers can distinguish "nothing to submit to"
// from a submit that reached a session and failed.
var ErrNoLiveSession = errors.New("no live session for system id")

// ErrServerNotInitialized indicates that NewServer was not used to create the server.
var ErrServerNotInitialized = errors.New("server must be created with NewServer")

// UnsupportedOptionalParametersError indicates that an older peer cannot receive
// a PDU's optional parameters. Stripped is true only for handler responses whose
// optional parameters were removed; submitted PDUs are rejected without sending.
type UnsupportedOptionalParametersError struct {
	SystemID         string
	InterfaceVersion byte
	Stripped         bool
}

func (e *UnsupportedOptionalParametersError) Error() string {
	return fmt.Sprintf("system ID %q: interface version %#x cannot receive optional parameters (stripped=%t)", e.SystemID, e.InterfaceVersion, e.Stripped)
}

// ServerPDUHandler handles an application PDU permitted in the session's bind state.
// SMPP v3.4 §§2.5–2.6 and v5 §2.4 restrict inbound data_sm to TX/TRX
// and inbound data_sm_resp to RX/TRX.
// Its response is written before closing when closeBind is true.
// ServerPDUHandler callbacks may call Stop or StopSystemID to initiate shutdown.
// The callback must return before cleanup finishes; an external call joins it.
type ServerPDUHandler func(ServerSessionInfo, pdu.PDU) (resp pdu.PDU, closeBind bool)

// ServerSettings configures an SMSC listener and its bind exchange.
type ServerSettings struct {
	Observability        Observability
	TLSHandshakeTimeout  time.Duration
	UnbindTimeout        time.Duration
	Limits               ServerLimits
	DefaultSessionLimits SessionLimits
	BindAuthorizer       BindAuthorizer
	SessionSelector      SessionSelector
	OnSessionBound       func(*ServerSession)
	OnSessionClosed      func(ServerSessionCloseEvent)
	// Address is the TCP listen address.
	Address string
	// SystemID identifies this SMSC; it may contain at most 15 octets, without NUL.
	SystemID string
	// TLSConfig optionally enables TLS on the listener.
	TLSConfig *tls.Config
	// BindTimeout bounds the entire bind exchange; zero uses DefaultBindTimeout.
	// Enquiries, generic nacks and intact unknown commands default to eight
	// pre-bind messages; none extends the deadline. Unknown commands receive a nack.
	BindTimeout time.Duration
	// OnError receives bind, accept and bound I/O errors without passwords.
	// Pre-bind unknown commands report their first occurrence and one aggregate
	// with control counts when the handshake ends. Its terminal error is included
	// in that aggregate; intentional shutdown suppresses the final diagnostic.
	// OnError callbacks may call Stop or StopSystemID to initiate shutdown.
	// The callback must return before cleanup finishes; an external call joins it.
	OnError ErrorCallback
}

// DefaultBindTimeout is the bind exchange deadline applied when
// ServerSettings.BindTimeout or the client connector bind timeout is not set.
const DefaultBindTimeout = 30 * time.Second

// SystemIDConfig configures an ESME account. Empty BindingTypes allows TX, RX
// and TRX; zero MaxSessions is unlimited. Negative timeouts are invalid.
// OnPDU handles traffic other than enquire_link, unbind and repeated binds.
// Callbacks must return for external Stop and StopSystemID calls to finish.
type SystemIDConfig struct {
	UnbindTimeout   time.Duration
	Limits          SessionLimits
	SessionSelector SessionSelector               `json:"-"`
	OnSessionBound  func(*ServerSession)          `json:"-"`
	OnSessionClosed func(ServerSessionCloseEvent) `json:"-"`
	// SystemID is the required, non-empty ESME account identifier.
	SystemID string
	// Password is compared against the bind password in constant time.
	Password Secret
	// BindingTypes permits these bind types; empty permits TX, RX and TRX.
	BindingTypes []pdu.BindingType
	// MaxSessions limits bound sessions and reserved handshakes; zero is unlimited.
	MaxSessions int
	// ReadTimeout bounds idle reads; zero disables the deadline.
	ReadTimeout time.Duration
	// WriteTimeout bounds each write. Zero uses a bounded fallback for replies.
	WriteTimeout time.Duration
	// Keepalive configures bound connections for this account.
	Keepalive KeepaliveSettings
	// OnPDU handles application PDUs, optionally responding and then closing.
	OnPDU ServerPDUHandler `json:"-"`
}

// Server accepts and manages SMPP v3.4 ESME sessions.
// A Server may be started once and cannot be restarted after Stop.
// NewServer is required. A zero Server's error-returning methods report
// ErrServerNotInitialized; accessors return empty values and shutdown is a no-op.
type Server struct {
	metrics      metrics
	callbacks    callbackScope
	settings     ServerSettings
	authSlots    chan struct{}
	revoked      map[string]bool
	sessionsByID map[SessionID]*ServerSession
	mu           sync.Mutex
	listener     net.Listener
	started      bool
	stopped      bool
	stopDone     chan struct{}
	wg           sync.WaitGroup
	ctx          context.Context
	cancel       context.CancelFunc
	active       atomic.Bool
	credStore    map[string]*accountState
	sessions     map[string][]*ServerSession
	// Tracks both handshaking and bound connections until cleanup completes.
	connections map[*ServerSession]struct{}
}

// NewServer creates a server without opening its listener.
func NewServer(settings ServerSettings) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	var authSlots chan struct{}
	if settings.Limits.MaxConcurrentAuth > 0 {
		authSlots = make(chan struct{}, settings.Limits.MaxConcurrentAuth)
	}
	return &Server{
		settings: settings, authSlots: authSlots, ctx: ctx, cancel: cancel,
		stopDone:     make(chan struct{}),
		revoked:      make(map[string]bool),
		sessionsByID: make(map[SessionID]*ServerSession),
		credStore:    make(map[string]*accountState),
		sessions:     make(map[string][]*ServerSession),
		connections:  make(map[*ServerSession]struct{}),
	}
}

// StartSystemID registers an ESME account, rejecting invalid or duplicate settings.
func (srv *Server) StartSystemID(config SystemIDConfig) error {
	if srv.ctx == nil {
		return ErrServerNotInitialized
	}
	if err := srv.settings.validate(); err != nil {
		return err
	}
	if err := config.validate(); err != nil {
		return err
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.stopped {
		return ErrServerClosed
	}
	if _, ok := srv.credStore[config.SystemID]; ok {
		return fmt.Errorf("systemID %v is already started", config.SystemID)
	}
	srv.credStore[config.SystemID] = &accountState{config: config.detached(), generation: 1}
	delete(srv.revoked, config.SystemID)
	return nil
}

// StopSystemID revokes an account and joins its connections outside callback cycles.
func (srv *Server) StopSystemID(systemID string) {
	if systemID != "" {
		_ = srv.UpdateSystemID(SystemIDConfig{SystemID: systemID}, AccountUpdateRevoke)
	}
}

// Start opens the TCP listener, optionally with TLS, and accepts connections.
func (srv *Server) Start() error {
	if srv.ctx == nil {
		return ErrServerNotInitialized
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if err := srv.settings.validate(); err != nil {
		return err
	}
	if srv.started || srv.stopped {
		return errors.New("server already started or stopped")
	}
	// SMPP v3.4 §§4.1.2, 4.1.4, 4.1.6: SMSC system_id is a
	// C-Octet String of at most 16 octets, including the terminator.
	if len(srv.settings.SystemID) > 15 || strings.ContainsRune(srv.settings.SystemID, '\x00') {
		return errors.New("SMSC system ID must be at most 15 octets without NUL")
	}
	if cfg := srv.settings.TLSConfig; cfg != nil && len(cfg.Certificates) == 0 && cfg.GetCertificate == nil && cfg.GetConfigForClient == nil {
		return errors.New("tls: neither Certificates, GetCertificate, nor GetConfigForClient set in Config")
	}
	ln, err := net.Listen("tcp", srv.settings.Address)
	if err != nil {
		return err
	}
	if srv.settings.TLSConfig != nil {
		ln = tls.NewListener(ln, srv.settings.TLSConfig.Clone())
	}
	srv.listener = ln
	srv.started = true
	srv.active.Store(true)
	srv.wg.Add(1)
	go srv.acceptLoop()
	return nil
}

// Addr returns the listener address, or nil before a successful Start.
func (srv *Server) Addr() net.Addr {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.listener == nil {
		return nil
	}
	return srv.listener.Addr()
}

// Stop closes all connections and waits for workers and application callbacks.
// Concurrent external calls join the same shutdown. Inside this server's callback,
// or when joining would complete a wait cycle between instances, Stop initiates
// shutdown and returns; remaining callbacks can run during cleanup. The calling
// callback must return. One-way calls from another instance join. Application
// goroutines are external and their waits are not tracked.
// Cycle detection includes all workers in the Server as one lifecycle target.
func (srv *Server) Stop() {
	if srv.ctx == nil {
		return
	}
	srv.stop(false)
	joinCallbackScope(&srv.callbacks, srv.stopDone)
}

// Shutdown drains published sessions concurrently. Expiry interrupts the
// remaining transports. A later Stop joins any callbacks still running.
func (srv *Server) Shutdown(ctx context.Context) error {
	if srv.ctx == nil {
		return ErrServerNotInitialized
	}
	if isNil(ctx) {
		return errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		srv.stop(false)
		return err
	}
	srv.stop(true)
	if ctx.Done() == nil {
		joinCallbackScope(&srv.callbacks, srv.stopDone)
		return nil
	}
	// Keep the caller's dependency edge on the actual callback goroutine.
	done := make(chan struct{})
	var shutdownErr error
	go func() {
		defer close(done)
		select {
		case <-srv.stopDone:
		case <-ctx.Done():
			shutdownErr = ctx.Err()
			srv.stop(false)
		}
	}()
	if !joinCallbackScope(&srv.callbacks, done) {
		return nil
	}
	return shutdownErr
}

func (srv *Server) stop(graceful bool) {
	srv.mu.Lock()
	first := !srv.stopped
	srv.stopped = true
	srv.active.Store(false)
	ln := srv.listener
	var abort []*ServerSession
	for s := range srv.connections {
		s.beginCloseLocked(CloseReasonServerShutdown, ErrServerClosed, graceful && s.published)
		if !graceful || !s.published {
			abort = append(abort, s)
		}
	}
	srv.mu.Unlock()
	if first {
		srv.cancel()
		if ln != nil {
			_ = ln.Close()
		}
	}
	for _, s := range abort {
		s.abort()
	}
	if first {
		go func() { srv.wg.Wait(); close(srv.stopDone) }()
	}
}

const (
	acceptRetryDelayMin = 5 * time.Millisecond
	acceptRetryDelayMax = time.Second
)

func (srv *Server) acceptLoop() {
	defer srv.wg.Done()
	defer registerCallbackWorker(&srv.callbacks)()
	var retryDelay time.Duration
	for srv.active.Load() {
		conn, err := srv.listener.Accept()
		if err != nil {
			if !srv.active.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			srv.reportWorkerError(err)
			if retryDelay == 0 {
				retryDelay = acceptRetryDelayMin
			} else {
				retryDelay = min(retryDelay*2, acceptRetryDelayMax)
			}
			timer := time.NewTimer(retryDelay)
			select {
			case <-srv.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		retryDelay = 0
		srv.metrics.ConnectionsAccepted.Add(1)
		srv.mu.Lock()
		limits := srv.settings.Limits
		if srv.stopped || limits.MaxConnections > 0 && len(srv.connections) >= limits.MaxConnections ||
			limits.MaxPendingBinds > 0 && srv.metrics.PendingBinds.Load() >= int64(limits.MaxPendingBinds) {
			stopped := srv.stopped
			srv.mu.Unlock()
			_ = conn.Close()
			if stopped {
				return
			}
			srv.reportWorkerError(ErrServerLimitReached)
			continue
		}
		sess := newServerSession(conn, srv)
		srv.metrics.PendingBinds.Add(1)
		srv.connections[sess] = struct{}{}
		srv.wg.Add(1)
		srv.mu.Unlock()
		go srv.handleConnection(sess)
	}
}

func (srv *Server) reportError(err error) {
	if srv.settings.OnError != nil {
		invokeExternalCallback(&srv.callbacks, func() { srv.settings.OnError(err) })
	}
}

func (srv *Server) reportWorkerError(err error) {
	srv.settings.Observability.failure(0, err)
	if srv.settings.OnError != nil {
		invokeCallback(&srv.callbacks, func() { srv.settings.OnError(err) })
	}
}

func (srv *Server) handleConnection(s *ServerSession) {
	defer srv.wg.Done()
	defer registerCallbackWorker(&srv.callbacks)()
	defer s.finish()
	srv.metrics.BindAttempts.Add(1)
	err := s.handleBind()
	if err == nil {
		if e := s.startIO(); e != nil {
			err = s.contextError(e)
		}
	}
	if err == nil && !srv.addSession(s.systemID, s) {
		err = ErrConnectionClosing
	}
	if err != nil {
		srv.metrics.PendingBinds.Add(-1)
		srv.metrics.BindFailed.Add(1)
		s.observeBind(err)
		if srv.active.Load() && !s.closing.Load() && !s.bindDiagnosticReported {
			srv.reportWorkerError(err)
		}
		return
	}
	s.observeBind(nil)
	s.notifyBound()
	if !s.closing.Load() {
		close(s.startGate)
	}
	<-s.done
	if s.graceful {
		s.unbind()
	}
	<-s.transportDone
}

func (srv *Server) addSession(id string, s *ServerSession) bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	trx := s.trx.Load()
	if srv.stopped || s.closing.Load() || s.closed.Load() || trx == nil || !trx.isAlive() || s.account == nil || srv.credStore[id] != s.account {
		return false
	}
	select {
	case <-trx.started:
	default:
		return false
	}
	s.published = true
	s.info.BoundAt = time.Now()
	srv.sessions[id] = append(srv.sessions[id], s)
	srv.sessionsByID[s.ID()] = s
	srv.metrics.PendingBinds.Add(-1)
	srv.metrics.BindSucceeded.Add(1)
	srv.metrics.ActiveSessions.Add(1)
	trx.settings.metrics.ConnectionsAccepted.Store(1)
	trx.settings.metrics.BindAttempts.Store(1)
	trx.settings.metrics.BindSucceeded.Store(1)
	trx.settings.metrics.ActiveSessions.Store(1)
	return true
}

func (srv *Server) bindTimeout() time.Duration {
	if srv.settings.BindTimeout > 0 {
		return srv.settings.BindTimeout
	}
	return DefaultBindTimeout
}

func (s *ServerSession) handleBind() (bindErr error) {
	deadline := time.Now().Add(s.server.bindTimeout())
	ctx, cancel := context.WithDeadline(s.server.ctx, deadline)
	defer cancel()
	if err := s.conn.SetDeadline(deadline); err != nil {
		return s.newServerBindError("set bind deadline", err)
	}
	if tc, ok := s.conn.(*tls.Conn); ok {
		tlsCtx, stop := boundedContext(ctx, s.server.settings.TLSHandshakeTimeout)
		err := tc.HandshakeContext(tlsCtx)
		stop()
		if err != nil {
			return s.newServerBindError("TLS handshake failed", err)
		}
	}
	s.connection = NewConnection(s.conn)
	s.connection.id = s.id
	// Bound Open-state work independently of the absolute bind deadline. The
	// limit is local policy; SMPP specifies no pre-bind traffic count limit.
	controls := 0
	var enquiries, nacks, unknowns int
	firstReported := false
	defer func() {
		// Permitted controls alone are not errors. Unknown commands and a
		// terminal failure after controls get one summary instead of per-frame
		// diagnostics. Include the first rejected control in these counts.
		if unknowns == 0 && (bindErr == nil || controls == 0) {
			return
		}
		s.server.mu.Lock()
		stopped := s.server.stopped
		s.server.mu.Unlock()
		if stopped || s.closing.Load() {
			return
		}
		reason := fmt.Sprintf("pre-bind control messages: enquire_link=%d generic_nack=%d unknown_command=%d", enquiries, nacks, unknowns)
		if bindErr != nil {
			reason += "; " + bindErr.Error()
		}
		s.bindDiagnosticReported = true
		s.server.reportWorkerError(s.newServerBindError(reason, bindErr))
	}()
	consumeControl := func() error {
		limit := s.server.settings.Limits.MaxPreBindControls
		if limit == 0 {
			limit = 8
		}
		if controls >= limit {
			return s.newServerBindError("pre-bind control message limit exceeded", nil)
		}
		controls++
		return nil
	}
	var br *pdu.BindRequest
	for br == nil {
		// Raw reads leave pipelined post-bind bytes on the socket. The retained
		// Connection's buffered reader takes ownership only after binding.
		p, header, n, err := pdu.ParseFrame(s.conn, s.server.settings.Limits.MaxPDUSize)
		if err != nil {
			var decoded *pdu.DecodeError
			if errors.As(err, &decoded) {
				if decoded.Status == data.ESME_RINVCMDID {
					unknowns++
					if err := consumeControl(); err != nil {
						return err
					}
					// SMPP v3.4 §§3.3, 4.3: nack an intact unknown command.
					// Its fully consumed frame permits the bind wait to continue.
					replyErr := s.writeBindErrorResponse(pdu.NewGenericNack(), decoded.Status, decoded.Header.SequenceNumber, err)
					if !replyErr.ResponseSent {
						return replyErr
					}
					if !firstReported {
						firstReported = true
						s.server.reportWorkerError(replyErr)
					}
					continue
				}
				switch decoded.Header.CommandID {
				case data.BIND_RECEIVER, data.BIND_TRANSMITTER, data.BIND_TRANSCEIVER:
					// SMPP v3.4 §2.8: a body error uses its matching response,
					// with the parser's suggested error status and no body.
					response, _ := pdu.CreatePDUFromCmdID(data.CommandIDType(uint32(decoded.Header.CommandID) | 0x80000000))
					return s.writeBindErrorResponse(response, decoded.Status, decoded.Header.SequenceNumber, err)
				}
			} else if n > 0 {
				// SMPP v3.4 §§4.3, 4.3.1: damaged framing gets RINVCMDLEN;
				// retain the sequence only when the full header was received.
				return s.writeBindErrorResponse(pdu.NewGenericNack(), data.ESME_RINVCMDLEN, header.SequenceNumber, err)
			}
			return s.newServerBindError(bindReadSummary(err), err)
		}
		// SMPP v5 §2.4 Table 2-1 permits enquiry and nack in Open
		// (https://smpp.org/SMPP_v5.pdf). v3.4 Issue 1.2 §2.3 Table 2-1
		// lists only bound states (https://smpp.org/SMPP_v3_4_Issue1_2.pdf).
		// Keep the original deadline across these Open-state exchanges.
		switch request := p.(type) {
		case *pdu.EnquireLink:
			enquiries++
			if err := consumeControl(); err != nil {
				return err
			}
			// v3.4 §4.11: echo the enquiry's sequence in its response.
			if _, err := s.connection.WritePDU(request.GetResponse()); err != nil {
				return s.newServerBindError("write enquire_link response", err)
			}
		case *pdu.GenericNack:
			nacks++
			if err := consumeControl(); err != nil {
				return err
			}
			// No server bind request is outstanding to correlate this nack.
		case *pdu.BindRequest:
			br = request
		default:
			return s.newServerBindError("first message is not bind request", errors.New("first message is not bind request"))
		}
	}
	status, reason := s.reserveSlot(ctx, br)
	resp := br.GetResponse().(*pdu.BindResp)
	// SMPP v3.4 §5.1.3: request command_status is unused. Derive the
	// response status solely from local bind validation.
	resp.CommandStatus = status
	if status == data.ESME_ROK {
		// SMPP v3.4 §§4.1.2, 4.1.4, 4.1.6: return the SMSC identifier.
		resp.SystemID = s.server.settings.SystemID
		// SMPP v3.4 §3.4 and §5.3.2.25: advertise v3.4 only to peers
		// supporting TLVs. §4.1.5 includes interface_version per erratum
		// SMPPV3.4-05Oct99-01 (incorporated in Issue 1.2).
		if br.InterfaceVersion >= data.SMPP_V34 {
			resp.RegisterOptionalParam(pdu.NewFieldUint8(pdu.TagScInterfaceVersion, data.SMPP_V34))
		}
	}
	_, err := s.connection.WritePDU(resp)
	if status != data.ESME_ROK {
		return s.newDecodedServerBindError(br, status, reason, err, err == nil)
	}
	if err != nil {
		return s.newDecodedServerBindError(br, status, "write bind response", err, false)
	}
	return nil
}

// SMPP v3.4 §§2.8, 4.3 and v5 §3.2.1.3 require header-only error
// responses (https://smpp.org/SMPP_v3_4_Issue1_2.pdf,
// https://smpp.org/SMPP_v5.pdf). No undecoded credentials are exposed.
func (s *ServerSession) writeBindErrorResponse(response pdu.PDU, status data.CommandStatusType, sequence int32, cause error) *ServerBindError {
	response.SetCommandStatus(status)
	response.SetSequenceNumber(sequence)
	_, writeErr := s.connection.WritePDU(headerOnlyResponse{response})
	err := s.newServerBindError(bindReadSummary(cause), errors.Join(cause, writeErr))
	err.CommandStatus = status
	err.ResponseSent = writeErr == nil
	return err
}

func (s *ServerSession) newServerBindError(reason string, err error) *ServerBindError {
	return &ServerBindError{LocalAddr: s.conn.LocalAddr(), RemoteAddr: s.conn.RemoteAddr(), summary: reason, Err: err}
}
func (s *ServerSession) newDecodedServerBindError(br *pdu.BindRequest, status data.CommandStatusType, reason string, err error, sent bool) *ServerBindError {
	e := s.newServerBindError(reason, err)
	e.SystemID = br.SystemID
	e.BindingType = br.BindingType
	e.CommandStatus = status
	e.BindDecoded = true
	e.ResponseSent = sent
	return e
}
func (s *ServerSession) contextError(err error) error {
	return fmt.Errorf("system ID %q remote %s: %w", s.systemID, s.conn.RemoteAddr(), err)
}

func (s *ServerSession) reportIOError(err error) {
	// Suppress transport-close errors caused by our own shutdown. A genuine
	// write failure can precede close but reach its callback afterward.
	if s.closing.Load() && s.CloseReason() != CloseReasonTransportError && s.CloseReason() != CloseReasonProtocolError {
		return
	}
	// The receiver already emitted the error event with this session ID.
	if h := s.server.settings.OnError; h != nil {
		h(s.contextError(err))
	}
}

// SubmitError identifies a PDU that could not be written, including queued
// PDUs discarded during shutdown. ServerSettings.OnError receives this error
// wrapped with account and address context; errors.As retrieves the PDU.
type SubmitError struct {
	PDU pdu.PDU
	Err error
}

func (e *SubmitError) Error() string {
	return fmt.Sprintf("submit %T sequence %d: %v", e.PDU, e.PDU.GetSequenceNumber(), e.Err)
}
func (e *SubmitError) Unwrap() error { return e.Err }

func (s *ServerSession) reportSubmitError(p pdu.PDU, err error) {
	failure := s.contextError(&SubmitError{PDU: p, Err: err})
	s.server.settings.Observability.failure(s.id, failure)
	if h := s.server.settings.OnError; h != nil {
		h(failure)
	}
}

func (s *ServerSession) reportResponseError(p pdu.PDU, err error) {
	// A handler that stopped its account cannot respond afterward. Queued
	// application submissions still go through reportSubmitError unconditionally.
	if (s.closed.Load() || s.closing.Load() && !s.draining()) && (errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, ErrConnectionClosing)) {
		return
	}
	s.reportSubmitError(p, err)
}

func (s *ServerSession) preparePDU(p pdu.PDU) (pdu.PDU, error) {
	// SMPP v3.4 §3.4 forbids sending optional parameters to older ESMEs,
	// including application responses and server-originated delivery PDUs.
	if p == nil || s.interfaceVersion >= data.SMPP_V34 {
		return p, nil
	}
	// SMPP v3.4 §4.4.2. The failed body is absent even on legacy
	// connections, so its message ID and TLVs are never forwarded.
	if p.GetHeader().CommandID == data.SUBMIT_SM_RESP && !p.IsOk() {
		return headerOnlyResponse{p}, nil
	}
	// SMPP v3.4 §3.4 limits generated message IDs to eight octets for
	// v3.3 and earlier. Truncation could collapse distinct submissions.
	var id string
	switch response := p.(type) {
	case *pdu.SubmitSMResp:
		id = response.MessageID
	case *pdu.SubmitMultiResp:
		id = response.MessageID
	case *pdu.DeliverSMResp:
		id = response.MessageID
	case *pdu.DataSMResp:
		id = response.MessageID
	case *pdu.QuerySMResp:
		id = response.MessageID
	}
	if len(id) > 8 {
		return nil, pdu.NewEncodeError(p, errors.New("legacy message_id exceeds eight octets"))
	}
	if !hasOptionalParameters(p) {
		return p, nil
	}
	b := pdu.NewBuffer(nil)
	p.Marshal(b)
	if err := b.Err(); err != nil {
		return nil, pdu.NewEncodeError(p, err)
	}
	copyPDU, err := pdu.Parse(bytes.NewReader(b.Bytes()))
	if err != nil {
		return nil, s.contextError(err)
	}
	copyPDU.ClearOptionalParameters()
	s.server.reportWorkerError(s.contextError(&UnsupportedOptionalParametersError{SystemID: s.systemID, InterfaceVersion: s.interfaceVersion, Stripped: true}))
	return copyPDU, nil
}

func hasOptionalParameters(p pdu.PDU) bool {
	return len(p.GetOptionalParameters()) != 0
}

// permitsInbound follows SMPP v3.4 §2.3 Table 2-1, clarified by §§2.5–2.7:
// data_sm and replace_sm require TX/TRX; data_sm_resp requires RX/TRX.
// These directions are confirmed by v5 §2.4 Table 2-1. Housekeeping requests
// are handled before this check.
func (s *ServerSession) permitsInbound(p pdu.PDU) bool {
	switch p.(type) {
	case *pdu.SubmitSM, *pdu.SubmitMulti, *pdu.QuerySM, *pdu.CancelSM, *pdu.ReplaceSM, *pdu.DataSM:
		return s.bindingType == pdu.Transmitter || s.bindingType == pdu.Transceiver
	case *pdu.UnbindResp, *pdu.EnquireLinkResp, *pdu.GenericNack:
		return true
	case *pdu.DeliverSMResp, *pdu.DataSMResp:
		return s.bindingType == pdu.Receiver || s.bindingType == pdu.Transceiver
	default:
		return false
	}
}

type headerOnlyResponse struct{ pdu.PDU }

func (r headerOnlyResponse) Marshal(b *pdu.ByteBuffer) {
	// SMPP v5 §3.2.1.3: non-NULL status responses omit the body.
	h := r.GetHeader()
	h.CommandLength = data.PDU_HEADER_SIZE
	h.Marshal(b)
}

// Stats reports aggregate server counters across connections.
func (srv *Server) Stats() MetricsSnapshot { return srv.metrics.snapshot() }
