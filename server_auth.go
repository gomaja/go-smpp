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

// ServerLimits bounds work before publication. Zero leaves concurrency
// unlimited, permits eight controls and uses the codec's frame ceiling.
type ServerLimits struct {
	MaxConnections     int
	MaxPendingBinds    int
	MaxConcurrentAuth  int
	MaxPreBindControls int
	MaxPDUSize         int
}

// SessionLimits overrides nonzero fields of the server defaults.
type SessionLimits struct {
	ReadBufferSize  int   // Default 16 KiB.
	SubmitQueueSize int   // Default 64 frames.
	MaxWindowSize   int   // Default 64 native requests.
	MaxPendingBytes int64 // Default unlimited.
}

func (l SessionLimits) validate() error {
	if l.ReadBufferSize < 0 || l.SubmitQueueSize < 0 || l.MaxWindowSize < 0 || l.MaxPendingBytes < 0 {
		return errors.New("negative session limit")
	}
	return nil
}

func (l SessionLimits) withDefaults(d SessionLimits) SessionLimits {
	if l.ReadBufferSize == 0 {
		l.ReadBufferSize = d.ReadBufferSize
	}
	if l.SubmitQueueSize == 0 {
		l.SubmitQueueSize = d.SubmitQueueSize
	}
	if l.MaxPendingBytes == 0 {
		l.MaxPendingBytes = d.MaxPendingBytes
	}
	if l.MaxWindowSize == 0 {
		l.MaxWindowSize = d.MaxWindowSize
	}
	if l.MaxWindowSize == 0 {
		l.MaxWindowSize = 64
	}
	return l
}

func (settings ServerSettings) validate() error {
	l := settings.Limits
	if settings.BindTimeout < 0 || settings.TLSHandshakeTimeout < 0 || settings.UnbindTimeout < 0 {
		return errors.New("negative server timeout")
	}
	if l.MaxConnections < 0 || l.MaxPendingBinds < 0 || l.MaxConcurrentAuth < 0 || l.MaxPreBindControls < 0 || l.MaxPDUSize < 0 {
		return errors.New("negative server limit")
	}
	if settings.BindAuthorizer != nil && isNil(settings.BindAuthorizer) {
		return errors.New("nil bind authorizer")
	}
	return settings.DefaultSessionLimits.validate()
}

func (c SystemIDConfig) validate() error {
	if c.SystemID == "" {
		return errors.New("system ID is required")
	}
	if c.MaxSessions < 0 || c.UnbindTimeout < 0 {
		return errors.New("negative account limit or timeout")
	}
	if err := c.Limits.validate(); err != nil {
		return err
	}
	for _, bt := range c.BindingTypes {
		if bt != pdu.Receiver && bt != pdu.Transmitter && bt != pdu.Transceiver {
			return fmt.Errorf("unknown binding type %d", bt)
		}
	}
	return (Settings{Keepalive: c.Keepalive, ReadTimeout: c.ReadTimeout, WriteTimeout: c.WriteTimeout}).validate()
}

func (c SystemIDConfig) detached() SystemIDConfig {
	c.BindingTypes = slices.Clone(c.BindingTypes)
	return c
}

// BindAttempt contains decoded bind metadata. Only authentication code
// should access the credential.
type BindAttempt struct {
	SystemID         string
	SystemType       string
	BindingType      pdu.BindingType
	InterfaceVersion byte
	AddressRange     pdu.AddressRange
	RemoteAddr       net.Addr
	LocalAddr        net.Addr
	TLS              *tls.ConnectionState
	password         Secret
}

func (a BindAttempt) VerifyPassword(expected Secret) bool { return expected.Equal(a.password) }
func (a BindAttempt) Password() Secret                    { return a.password }
func (BindAttempt) String() string                        { return "BindAttempt([REDACTED])" }
func (a BindAttempt) GoString() string                    { return a.String() }
func (a BindAttempt) LogValue() slog.Value                { return slog.StringValue(a.String()) }

// BindDecision grants a session when Status is ESME_ROK. AccountID is
// the routing and slot key, defaulting to the submitted system ID.
type BindDecision struct {
	AccountID       string
	Status          data.CommandStatusType
	MaxSessions     int
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	UnbindTimeout   time.Duration
	Keepalive       KeepaliveSettings
	Limits          SessionLimits
	SessionSelector SessionSelector
	OnPDU           ServerPDUHandler
	OnSessionBound  func(*ServerSession)
	OnSessionClosed func(ServerSessionCloseEvent)
}

// BindAuthorizer runs outside the server lock and must honor cancellation.
type BindAuthorizer interface {
	AuthorizeBind(context.Context, BindAttempt) (BindDecision, error)
}
type BindAuthorizerFunc func(context.Context, BindAttempt) (BindDecision, error)

func (f BindAuthorizerFunc) AuthorizeBind(ctx context.Context, a BindAttempt) (BindDecision, error) {
	return f(ctx, a)
}

func (s *ServerSession) authorize(ctx context.Context, b *pdu.BindRequest) (BindDecision, error) {
	srv := s.server
	if srv.authSlots != nil {
		select {
		case srv.authSlots <- struct{}{}:
		case <-ctx.Done():
			return BindDecision{}, ctx.Err()
		}
	}
	a := BindAttempt{
		SystemID: b.SystemID, SystemType: b.SystemType, BindingType: b.BindingType,
		InterfaceVersion: b.InterfaceVersion, AddressRange: b.AddressRange, password: b.Password,
		RemoteAddr: cloneAddr(s.conn.RemoteAddr()), LocalAddr: cloneAddr(s.conn.LocalAddr()),
	}
	if c, ok := s.conn.(*tls.Conn); ok {
		state := c.ConnectionState()
		a.TLS = &state
	}

	// A late authorizer cannot extend the wire deadline or free its permit
	// early. The connection owner still joins it before publishing completion.
	s.authDone = make(chan struct{})
	var decision BindDecision
	var err error
	go func() {
		defer close(s.authDone)
		defer registerCallbackWorker(&srv.callbacks)()
		if srv.authSlots != nil {
			defer func() { <-srv.authSlots }()
		}
		if ctx.Err() == nil {
			decision, err = srv.settings.BindAuthorizer.AuthorizeBind(ctx, a)
		}
	}()
	select {
	case <-ctx.Done():
		return BindDecision{}, ctx.Err()
	case <-s.authDone:
		if err != nil || ctx.Err() != nil {
			return BindDecision{}, errOperation
		}
		return decision, nil
	}
}

type accountState struct {
	config         SystemIDConfig
	currentSession int // Includes reserved handshakes across config changes.
	generation     uint64
	cursor         atomic.Uint64
	dynamic        bool
}

func (s *ServerSession) reserveSlot(ctx context.Context, b *pdu.BindRequest) (data.CommandStatusType, string) {
	srv := s.server
	dynamic := srv.settings.BindAuthorizer != nil
	var cfg SystemIDConfig
	id := b.SystemID
	s.bindingType = b.BindingType
	s.interfaceVersion = b.InterfaceVersion
	if dynamic {
		authCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		srv.mu.Lock()
		s.systemID = id
		s.cancelAuth = cancel
		stopped := srv.stopped || s.closing.Load()
		srv.mu.Unlock()
		if stopped {
			return data.ESME_RBINDFAIL, "server stopped"
		}
		d, err := s.authorize(authCtx, b)
		if err != nil {
			return data.ESME_RSYSERR, "bind authorization failed"
		}
		if d.Status != data.ESME_ROK {
			return d.Status, "bind rejected"
		}
		if d.AccountID != "" {
			id = d.AccountID
		}
		cfg = SystemIDConfig{
			SystemID:        id,
			MaxSessions:     d.MaxSessions,
			ReadTimeout:     d.ReadTimeout,
			WriteTimeout:    d.WriteTimeout,
			UnbindTimeout:   d.UnbindTimeout,
			Keepalive:       d.Keepalive,
			Limits:          d.Limits,
			SessionSelector: d.SessionSelector,
			OnPDU:           d.OnPDU,
			OnSessionBound:  d.OnSessionBound,
			OnSessionClosed: d.OnSessionClosed,
		}
		if cfg.validate() != nil {
			return data.ESME_RSYSERR, "invalid bind decision"
		}
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.stopped || s.closing.Load() || srv.revoked[id] {
		return data.ESME_RINVSYSID, "invalid system ID"
	}
	account := srv.credStore[id]
	if dynamic {
		if account == nil {
			account = &accountState{generation: 1, dynamic: true}
			srv.credStore[id] = account
		}
		if !account.dynamic {
			// A local account may further restrict a successful authorization.
			if cfg.MaxSessions > 0 && account.currentSession >= cfg.MaxSessions {
				return data.ESME_RBINDFAIL, "max Sessions reached"
			}
			cfg = account.config
		}
	} else {
		if account == nil {
			return data.ESME_RINVSYSID, "invalid system ID"
		}
		cfg = account.config
		if !cfg.Password.Equal(b.Password) {
			return data.ESME_RINVPASWD, "invalid password"
		}
	}
	if len(cfg.BindingTypes) > 0 && !slices.Contains(cfg.BindingTypes, b.BindingType) {
		return data.ESME_RBINDFAIL, "invalid binding type"
	}
	if cfg.MaxSessions > 0 && account.currentSession >= cfg.MaxSessions {
		return data.ESME_RBINDFAIL, "max Sessions reached"
	}
	if account.dynamic {
		account.config = cfg
	}
	account.currentSession++
	s.account = account
	cfg.Password = Secret{}
	s.config = cfg
	s.systemID = id
	// SMPP v3.4 §§3.4, 5.3.2.25. Older binds receive no version TLV.
	caps := PeerCapabilities{
		RequestedVersion: b.InterfaceVersion,
		EffectiveVersion: min(b.InterfaceVersion, data.SMPP_V34),
		OptionalParams:   b.InterfaceVersion >= data.SMPP_V34,
	}
	if caps.OptionalParams {
		caps.AdvertisedVersion = data.SMPP_V34
	}
	s.connection.capabilities = caps
	s.connection.systemID = id
	s.info = ServerSessionInfo{
		ID:               s.id,
		SystemID:         id,
		SystemType:       b.SystemType,
		InterfaceVersion: b.InterfaceVersion,
		PeerVersion:      b.InterfaceVersion,
		Capabilities:     caps,
		BindingType:      b.BindingType,
		AddressRange:     b.AddressRange,
		LocalAddr:        cloneAddr(s.conn.LocalAddr()),
		RemoteAddr:       cloneAddr(s.conn.RemoteAddr()),
	}
	return data.ESME_ROK, ""
}

type AccountUpdatePolicy uint8

const (
	AccountUpdateFutureBinds AccountUpdatePolicy = iota
	AccountUpdateDrainSessions
	AccountUpdateDisconnectSessions
	AccountUpdateRevoke
)

// UpdateSystemID switches account policy atomically. Reservations already
// issued count against the new cap until the connection workers have exited.
func (srv *Server) UpdateSystemID(c SystemIDConfig, policy AccountUpdatePolicy) error {
	if srv.ctx == nil {
		return ErrServerNotInitialized
	}
	if c.SystemID == "" || policy > AccountUpdateRevoke {
		return errors.New("invalid account update")
	}
	if policy != AccountUpdateRevoke {
		if err := srv.settings.validate(); err != nil {
			return err
		}
		if err := c.validate(); err != nil {
			return err
		}
		c = c.detached()
	}
	srv.mu.Lock()
	account := srv.credStore[c.SystemID]
	if policy == AccountUpdateRevoke {
		delete(srv.credStore, c.SystemID)
		if srv.settings.BindAuthorizer != nil {
			srv.revoked[c.SystemID] = true
		}
	} else {
		if srv.stopped {
			srv.mu.Unlock()
			return ErrServerClosed
		}
		if account == nil {
			srv.mu.Unlock()
			return ErrAccountStopped
		}
		account.generation++
		account.config = c
		account.dynamic = false
	}
	if policy == AccountUpdateFutureBinds {
		srv.mu.Unlock()
		return nil
	}
	var sessions, abort []*ServerSession
	for s := range srv.connections {
		if s.systemID != c.SystemID {
			continue
		}
		sessions = append(sessions, s)
		graceful := policy == AccountUpdateDrainSessions && s.published
		s.beginCloseLocked(CloseReasonAccountStopped, ErrAccountStopped, graceful)
		if !graceful {
			abort = append(abort, s)
		}
	}
	srv.mu.Unlock()
	for _, s := range abort {
		s.abort()
	}
	for _, s := range sessions {
		if !joinCallbackScope(&srv.callbacks, s.finished) {
			break
		}
	}
	return nil
}
