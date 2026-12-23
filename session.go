package gosmpp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gomaja/go-smpp/pdu"
)

var (
	ErrWindowSizeEqualZero                   = errors.New("request window size cannot be 0")
	ErrExpireCheckTimerNotSet                = errors.New("ExpireCheckTimer cannot be 0 if PduExpireTimeOut is set")
	ErrStoreAccessTimeOutEqualZero           = errors.New("StoreAccessTimeOut window size cannot be 0")
	ErrWindowSizeNotAvailableOnReceiverBinds = errors.New("window size not available on receiver binds")
)

// Session represents session for TX, RX, TRX.
type Session struct {
	callbacks callbackScope
	c         Connector

	privateStore bool
	invalidStore bool
	terminal     error
	reason       CloseReason
	settings     Settings

	attempt int

	trx atomic.Value // transceivable

	state        int32
	rebinding    int32
	requestStore RequestStore
	lineage      *requestLineage
	mu           sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	rebindWG     sync.WaitGroup
	rebindDone   chan struct{}
	closeOnce    sync.Once
	closeDone    chan struct{}
	closeErr     error
}

type SessionOption func(session *Session)

// NewSession connects and authenticates a logical client session.
func NewSession(c Connector, settings Settings, opts ...SessionOption) (*Session, error) {
	return newSession(context.Background(), false, c, settings, opts...)
}

// NewSessionContext limits the initial connection only. Rebinding has its own lifetime.
func NewSessionContext(ctx context.Context, c Connector, settings Settings, opts ...SessionOption) (*Session, error) {
	if ctx == nil {
		panic("gosmpp: nil context")
	}
	return newSession(ctx, true, c, settings, opts...)
}

func (s Settings) validate() error {
	k := s.Keepalive
	switch {
	case s.ReadTimeout < 0 || s.WriteTimeout < 0 || s.CleanupTimeout < 0:
		return errors.New("negative session timeout")
	case s.MaxInFlightRequests < 0 || s.SubmitQueueSize < 0 || s.MaxUnresolvedRequests < 0 || s.MaxPendingBytes < 0 || s.ReadBufferSize < 0:
		return errors.New("negative session capacity")
	case s.SequenceHighWater < 0 || s.SequenceMode > SequenceAlwaysAssign:
		return errors.New("invalid sequence settings")
	case !s.Rebind.valid():
		return errors.New("invalid rebind policy")
	case k.Interval < 0 || k.ResponseLimit < 0 || k.MaxMissed < 0 || (s.ReadTimeout > 0 && k.Interval >= s.ReadTimeout):
		return errors.New("invalid keepalive settings")
	}
	if s.WindowedRequestTracking != nil {
		if s.MaxWindowSize <= 0 {
			return ErrWindowSizeEqualZero
		}
		if s.StoreAccessTimeOut <= 0 {
			return ErrStoreAccessTimeOutEqualZero
		}
		if s.PduExpireTimeOut < 0 || s.ExpireCheckTimer < 0 {
			return errors.New("negative expiry duration")
		}
		if s.PduExpireTimeOut > 0 && s.ExpireCheckTimer == 0 {
			return ErrExpireCheckTimerNotSet
		}
	}
	return nil
}

func WithRebindPolicy(policy RebindPolicy) SessionOption {
	return func(s *Session) { s.settings.Rebind = policy }
}

func newSession(ctx context.Context, useContext bool, c Connector, settings Settings, opts ...SessionOption) (*Session, error) {
	settings.metrics = &metrics{}
	s := &Session{c: c, settings: settings, closeDone: make(chan struct{})}
	if w := settings.WindowedRequestTracking; w != nil {
		copyWindow := *w
		s.settings.WindowedRequestTracking = &copyWindow
		s.requestStore = NewDefaultStore()
		s.privateStore = true
	}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("nil session option")
		}
		opt(s)
	}
	if err := s.settings.validate(); err != nil {
		return nil, err
	}
	if isNil(c) || s.invalidStore || isNil(ctx) {
		return nil, errors.New("invalid connector, context or store")
	}
	if builtIn, ok := c.(*connector); ok {
		cfg := *builtIn
		if settings.ReadBufferSize > 0 && cfg.readBufferSize >= 0 {
			cfg.readBufferSize = settings.ReadBufferSize
		}
		cfg.newGenerator = settings.NewSequenceGenerator
		s.c = &cfg
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	conn, err := s.connect(ctx, useContext)
	if err != nil {
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.settings.OnClosed = func(state State) {
		s.settings.metrics.ActiveSessions.Add(-1)
		// A rebind worker deliberately stops its old generation. Only a
		// spontaneous loss needs a new policy decision.
		retry := false
		replacing := state == ExplicitClosing && atomic.LoadInt32(&s.rebinding) != 0
		if atomic.LoadInt32(&s.state) == Alive && !replacing {
			old := s.bound()
			cause := old.out.terminalError()
			retry = state != ExplicitClosing && s.decideRebind(old, old.reason, cause)
			if !retry {
				// A reentrant Close joins this decision and preserves its cause.
				s.terminate(old.reason, cause)
			}
		}
		if settings.OnClosed != nil {
			settings.OnClosed(state)
		}
		if retry {
			s.rebind()
		}
	}
	trans := s.publish(conn)
	trans.start()
	s.notifyBound(trans)
	return s, nil
}

func (s *Session) connect(ctx context.Context, useContext bool) (conn *Connection, err error) {
	m := s.settings.metrics
	m.BindAttempts.Add(1)
	m.PendingBinds.Add(1)
	defer func() {
		m.PendingBinds.Add(-1)
		if err != nil {
			m.BindFailed.Add(1)
			o := s.settings.Observability
			if o.Logger != nil || o.Hooks.OnError != nil {
				invokeExternalCallback(&s.callbacks, func() { o.failure(0, err) })
			}
		} else {
			m.BindSucceeded.Add(1)
		}
		if h := s.settings.Observability.Hooks.OnBind; h != nil {
			var id SessionID
			if conn != nil {
				id = conn.id
			}
			invokeExternalCallback(&s.callbacks, func() { h(BindEvent{id, s.bindingType(), classifyRebind(0, err).BindStatus, safeError(err)}) })
		}
	}()
	var gen SequenceGenerator
	if _, builtIn := s.c.(*connector); !builtIn && s.settings.NewSequenceGenerator != nil {
		gen = s.settings.NewSequenceGenerator()
		if isNil(gen) {
			return nil, errors.New("nil sequence generator")
		}
	}
	if cc, ok := s.c.(contextConnector); ok && useContext {
		conn, err = cc.ConnectContext(ctx)
	} else {
		conn, err = s.c.Connect()
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && (conn == nil || isNil(conn.conn)) {
		err = errors.New("connector returned nil connection")
	}
	if err == nil && gen != nil {
		conn.generator = gen
	}
	if err != nil {
		if conn != nil && !isNil(conn.conn) {
			_ = conn.Close()
		}
		return nil, err
	}
	conn.id = nextSessionID()
	return conn, nil
}

func (s *Session) publish(conn *Connection) *transceivable {
	trans := newTransceivable(conn, s.settings, s.requestStore)
	trans.callbacks.parent = &s.callbacks
	trans.settings.metrics.BindAttempts.Store(1)
	trans.settings.metrics.BindSucceeded.Store(1)
	trans.settings.metrics.ActiveSessions.Store(1)
	if s.lineage == nil {
		s.lineage = trans.out.lineage
		s.lineage.managed = true
	} else {
		trans.out.lineage = s.lineage
	}
	trans.in.onTerminal = func(err error) bool {
		if atomic.LoadInt32(&s.state) != Alive {
			return true
		}
		reason := CloseReasonTransportError
		if errors.Is(err, pdu.ErrInvalidCommandLength) {
			reason = CloseReasonProtocolError
		}
		if !s.decideRebind(trans, reason, err) {
			// Record definitive transport/protocol termination before OnReceivingError
			// so a reentrant Session.Close() preserves the real cause.
			s.recordTerminal(reason, err)
		}
		return true
	}
	s.settings.metrics.ActiveSessions.Add(1)
	s.trx.Store(trans)
	return trans
}

func (s *Session) notifyBound(t *transceivable) {
	if h := s.settings.Observability.Hooks.OnSessionBound; h != nil {
		invokeExternalCallback(&s.callbacks, func() { h(SessionEvent{s.info(t)}) })
	}
}

func WithRequestStore(store RequestStore) SessionOption {
	return func(s *Session) {
		s.invalidStore = isNil(store)
		s.requestStore = store
		s.privateStore = false
	}
}

func (s *Session) bound() *transceivable {
	r, _ := s.trx.Load().(*transceivable)
	return r
}

// Transmitter returns bound Transmitter.
func (s *Session) Transmitter() Transmitter {
	return s.bound()
}

// Receiver returns bound Receiver.
func (s *Session) Receiver() Receiver {
	return s.bound()
}

// Transceiver returns bound Transceiver.
func (s *Session) Transceiver() Transceiver {
	return s.bound()
}

// GetWindowSize reports written, unanswered application requests. Pending
// reservations and enquire_link do not count toward the application window.
func (s *Session) GetWindowSize() (int, error) {
	if s.c.GetBindType() == pdu.Transmitter || s.c.GetBindType() == pdu.Transceiver {
		size, err := s.bound().GetWindowSize()
		if err != nil {
			return 0, err
		}
		return size, nil
	}
	return 0, ErrWindowSizeNotAvailableOnReceiverBinds
}

// Close stops admission, drains a dispatched inbound reply, interrupts bind
// I/O and joins rebinding and callbacks. Abort interrupts a blocked reply.
// Inside this session's callback, or when joining would create a cycle between
// instances' callbacks, it initiates shutdown and returns. The calling callback
// must return to let cleanup and remaining callbacks finish. One-way calls from
// another instance still join. Application goroutines are external and their
// waits are not tracked; an external Close always waits for completion.
// Every still-owned transmitted request reaches OnClosePduRequest before that
// external call returns, even if bounded store cleanup must continue later.
// Cycle detection covers the whole Session, including its rebind worker and
// connection generations, even when only Transceiver().Close() is requested.
// A custom Connector lacking ConnectContext must return from
// Connect before that wait can finish.
func (s *Session) Close() error {
	s.terminate(CloseReasonExplicit, ErrConnectionClosing)
	return s.waitClosed()
}

// Abort interrupts the transport immediately, including a response write
// already draining in Close. It has the same callback join rules as Close.
func (s *Session) Abort() error {
	s.terminateSession(CloseReasonExplicit, ErrConnectionClosing, true)
	return s.waitClosed()
}

func (s *Session) waitClosed() error {
	if !joinCallbackScope(&s.callbacks, s.closeDone) {
		return nil
	}
	return s.closeErr
}

func (s *Session) recordTerminal(reason CloseReason, cause error) {
	s.mu.Lock()
	if s.reason == CloseReasonUnknown {
		s.reason = reason
		s.terminal = cause
	}
	s.mu.Unlock()
}

func (s *Session) terminate(reason CloseReason, cause error) {
	s.terminateSession(reason, cause, false)
}

func (s *Session) terminateSession(reason CloseReason, cause error, force bool) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		if s.closeDone == nil {
			s.closeDone = make(chan struct{})
		}
		if s.reason == CloseReasonUnknown {
			s.terminal = cause
			s.reason = reason
		}
		reason, cause = s.reason, s.terminal
		atomic.StoreInt32(&s.state, Closed)
		if s.cancel != nil {
			s.cancel()
		}
		bound := s.bound()
		s.mu.Unlock()
		// Initiate immediately even if rebinding is inside a slow custom Connect.
		if bound != nil && !force {
			bound.stop(ExplicitClosing)
		}
		go func() {
			defer close(s.closeDone)
			defer registerCallbackWorker(&s.callbacks)()
			if bound != nil {
				// Structural aggregation joins this child rather than invoking
				// its callback-facing Close, which shares our worker membership.
				<-bound.done
				s.closeErr = bound.closeErr
			}
			s.rebindWG.Wait()
			if s.lineage != nil {
				s.lineage.markLineageClosed()
				if s.privateStore {
					releasePrivateStore(s.requestStore.(DefaultStore))
				}
			}
			if h := s.settings.Observability.Hooks.OnSessionClosed; h != nil {
				var id SessionID
				if bound != nil {
					id = bound.SessionID()
				}
				h(SessionCloseEvent{id, reason, safeError(cause)})
			}
		}()
	})
	// Outside closeOnce so Abort can interrupt a concurrent graceful close.
	if force {
		if t := s.bound(); t != nil {
			t.out.halt(ErrConnectionClosing)
			t.in.stop(StoppingProcessOnly)
			t.conn.abort()
			t.stop(ExplicitClosing)
		}
	}
}

func (s *Session) close() error {
	if bound := s.bound(); bound != nil {
		return bound.Close()
	}
	return nil
}

type contextConnector interface {
	ConnectContext(context.Context) (*Connection, error)
}

// The rebind worker waits for the old generation's OnClosed to return
// before advancing the counter, so both see the same upcoming attempt.
func (s *Session) decideRebind(trans *transceivable, reason CloseReason, cause error) bool {
	trans.retryOnce.Do(func() {
		policy := s.settings.Rebind
		attempt := s.nextRebindAttempt(trans)
		trans.willRetry = policy.enabled() && reason != CloseReasonProtocolError &&
			(policy.MaxAttempts == 0 || attempt <= policy.MaxAttempts) &&
			policy.retry(classifyRebind(attempt, cause))
	})
	return trans.willRetry
}

func (s *Session) nextRebindAttempt(old *transceivable) int {
	end := time.Now()
	if stopped := old.stoppedAt.Load(); stopped != nil {
		end = *stopped
	}
	if end.Sub(old.boundAt) >= s.settings.Rebind.StableAfter {
		return 1
	}
	return s.attempt + 1
}

func (s *Session) rebind() {
	s.mu.Lock()
	if atomic.LoadInt32(&s.state) != Alive {
		s.mu.Unlock()
		return
	}
	if atomic.LoadInt32(&s.rebinding) != 0 {
		done := s.rebindDone
		s.mu.Unlock()
		joinCallbackScope(&s.callbacks, done)
		return
	}
	atomic.StoreInt32(&s.rebinding, 1)
	done := make(chan struct{})
	s.rebindDone = done
	s.rebindWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.rebindWG.Done()
		defer close(done)
		defer registerCallbackWorker(&s.callbacks)()
		defer func() {
			s.mu.Lock()
			if s.rebindDone == done {
				atomic.StoreInt32(&s.rebinding, 0)
			}
			s.mu.Unlock()
		}()
		policy := s.settings.Rebind
		old := s.bound()
		failure := RebindFailure{Attempt: 1}
		if old != nil {
			old.stop(ExplicitClosing)
			<-old.done
		}
		for s.ctx.Err() == nil {
			if old != nil {
				attempt := s.nextRebindAttempt(old)
				if policy.MaxAttempts > 0 && attempt > policy.MaxAttempts {
					s.terminate(old.reason, old.out.terminalError())
					return
				}
				failure = classifyRebind(attempt, old.out.terminalError())
				old = nil
			}
			s.attempt = failure.Attempt
			delay := policy.delay(s.attempt)
			if h := s.settings.Observability.Hooks.OnRebind; h != nil {
				h(RebindEvent{SessionID: s.bound().SessionID(), Attempt: s.attempt, Delay: delay, Kind: failure.Kind, Err: safeError(failure.Err)})
			}
			timer := time.NewTimer(delay)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			s.settings.metrics.RebindAttempts.Add(1)
			conn, err := s.connect(s.ctx, true)
			s.mu.Lock()
			if atomic.LoadInt32(&s.state) != Alive {
				s.mu.Unlock()
				if conn != nil {
					_ = conn.Close()
				}
				return
			}
			if err == nil {
				trans := s.publish(conn)
				trans.start()
				s.mu.Unlock()
				s.notifyBound(trans)
				if s.settings.OnRebind != nil {
					invokeCallback(&s.callbacks, s.settings.OnRebind)
				}
				s.mu.Lock()
				if atomic.LoadInt32(&s.state) == Alive && !trans.isAlive() {
					s.mu.Unlock()
					// If peer unbind halted outbound admission while unbind_resp is
					// still being written, let the reader finish the terminal reply
					// instead of aborting the transport with ExplicitClosing.
					if !errors.Is(trans.out.terminalError(), ErrPeerUnbind) {
						trans.stop(ExplicitClosing)
					}
					<-trans.done
					old = trans
					continue
				}
				// Reset under the publication lock: a later failure can start its
				// own attempt without this worker clearing that attempt's flag.
				atomic.StoreInt32(&s.rebinding, 0)
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			if s.settings.OnRebindingError != nil {
				invokeCallback(&s.callbacks, func() { s.settings.OnRebindingError(err) })
			}
			failure = classifyRebind(s.attempt+1, err)

			if (policy.MaxAttempts > 0 && s.attempt >= policy.MaxAttempts) || !policy.retry(failure) {
				reason := CloseReasonTransportError
				if failure.Kind == RebindFailureProtocol {
					reason = CloseReasonProtocolError
				}
				s.terminate(reason, err)
				return
			}
		}
	}()
	joinCallbackScope(&s.callbacks, done)
}

func (s *Session) Done() <-chan struct{}    { return s.closeDone }
func (s *Session) ClosedErr() error         { s.mu.Lock(); defer s.mu.Unlock(); return s.terminal }
func (s *Session) CloseReason() CloseReason { s.mu.Lock(); defer s.mu.Unlock(); return s.reason }
func (s *Session) Stats() MetricsSnapshot   { return s.settings.metrics.snapshot() }
func (s *Session) Submit(p pdu.PDU) error   { return s.bound().Submit(p) }

// SubmitContext returns on admission. Keep ctx live until transmission starts.
// If it expires in the queue, OnSubmitError receives ctx.Err() without a write.
func (s *Session) SubmitContext(ctx context.Context, p pdu.PDU) error {
	return s.bound().SubmitContext(ctx, p)
}

func (s *Session) TrySubmit(p pdu.PDU) error { return s.bound().TrySubmit(p) }
func (s *Session) Request(ctx context.Context, p pdu.PDU) (pdu.PDU, error) {
	return s.bound().Request(ctx, p)
}

func (s *Session) NextSequence() (int32, error) { return s.bound().NextSequence() }
func (s *Session) SessionInfo() (SessionInfo, bool) {
	t := s.bound()
	if t == nil || !t.isAlive() {
		return SessionInfo{}, false
	}
	return s.info(t), true
}

func (s *Session) info(t *transceivable) SessionInfo {
	id := t.conn.clientID
	if id == "" {
		id = t.SystemID()
	}
	return SessionInfo{ID: t.SessionID(), SystemID: id, SMSCSystemID: t.SystemID(), BindingType: s.bindingType(), Capabilities: t.PeerCapabilities(), LocalAddr: t.conn.LocalAddr(), RemoteAddr: t.conn.RemoteAddr(), BoundAt: t.boundAt}
}
