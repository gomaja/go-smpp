package gosmpp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

// SystemIDStatus describes a bound session at the instant it was inspected.
type SystemIDStatus struct {
	ID               SessionID
	SystemID         string
	BindingType      pdu.BindingType
	InterfaceVersion byte
	Capabilities     PeerCapabilities
	LocalAddr        net.Addr
	RemoteAddr       net.Addr
	BoundAt          time.Time
	Status           SessionStatus
}

type SessionCandidate struct {
	Info        ServerSessionInfo
	QueueDepth  int
	Outstanding int
	WindowLimit int
}

// SessionSelector chooses an ID from a detached snapshot of eligible sessions.
type SessionSelector func([]SessionCandidate, pdu.Header) (SessionID, error)

// Sessions returns a detached slice in publication order.
func (srv *Server) Sessions(id string) []*ServerSession {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return slices.Clone(srv.sessions[id])
}

func (srv *Server) Session(id SessionID) (*ServerSession, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	s, ok := srv.sessionsByID[id]
	return s, ok
}

func (srv *Server) SystemIDs() []string {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	ids := make([]string, 0, len(srv.sessions))
	for id := range srv.sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (srv *Server) GetSystemIDStatus(systemID string) []SystemIDStatus {
	sessions := srv.Sessions(systemID)
	var statuses []SystemIDStatus
	for _, s := range sessions {
		i := s.Info()
		statuses = append(statuses, SystemIDStatus{
			ID:               i.ID,
			SystemID:         i.SystemID,
			BindingType:      i.BindingType,
			InterfaceVersion: i.InterfaceVersion,
			Capabilities:     i.Capabilities,
			LocalAddr:        i.LocalAddr,
			RemoteAddr:       i.RemoteAddr,
			BoundAt:          i.BoundAt,
			Status:           SessionActive,
		})
	}
	return statuses
}

// SMPP v3.4 §§2.3–2.7, 4.2, 4.6, 4.11–4.12 and v5 §2.4 Table 2-1.
// Responses to inbound commands go through the handler's reply path.
func (s *ServerSession) eligible(cmd data.CommandIDType, optional bool) error {
	if s.closing.Load() {
		return ErrConnectionClosing
	}
	switch cmd {
	case data.DELIVER_SM, data.DATA_SM, data.ALERT_NOTIFICATION:
		if s.bindingType != pdu.Receiver && s.bindingType != pdu.Transceiver {
			return ErrNoLiveSession
		}
	case data.UNBIND:
		return ErrUnbindRequiresClose
	case data.ENQUIRE_LINK:
	default:
		return ErrNoLiveSession
	}
	if optional && !s.info.Capabilities.OptionalParams {
		return &UnsupportedOptionalParametersError{SystemID: s.systemID, InterfaceVersion: s.interfaceVersion}
	}
	return nil
}

// SelectSession uses per-account round robin unless a selector is configured.
func (srv *Server) SelectSession(id string, p pdu.PDU) (*ServerSession, error) {
	if srv.ctx == nil {
		return nil, ErrServerNotInitialized
	}
	if isNil(p) {
		return nil, errors.New("nil PDU")
	}
	h, optional := p.GetHeader(), hasOptionalParameters(p)
	if h.CommandID == data.UNBIND {
		return nil, ErrUnbindRequiresClose
	}
	srv.mu.Lock()
	account := srv.credStore[id]
	if account == nil || len(srv.sessions[id]) == 0 {
		srv.mu.Unlock()
		return nil, ErrNoLiveSession
	}
	selector := account.config.SessionSelector
	if selector == nil {
		selector = srv.settings.SessionSelector
	}
	available := make([]*ServerSession, 0, len(srv.sessions[id]))
	why := ErrNoLiveSession
	for _, s := range srv.sessions[id] {
		if err := s.eligible(h.CommandID, optional); err != nil {
			if _, old := err.(*UnsupportedOptionalParametersError); old {
				why = err
			}
			continue
		}
		available = append(available, s)
	}
	srv.mu.Unlock()
	if len(available) == 0 {
		return nil, why
	}
	if selector == nil {
		return available[(account.cursor.Add(1)-1)%uint64(len(available))], nil
	}
	candidates := make([]SessionCandidate, 0, len(available))
	for _, s := range available {
		out := s.trx.Load().out
		candidates = append(candidates, SessionCandidate{
			Info:        s.Info(),
			QueueDepth:  len(out.input),
			Outstanding: int(out.settings.metrics.RequestsOutstanding.Load()),
			WindowLimit: cap(out.ownerState.permits),
		})
	}
	var chosen SessionID
	var err error
	invokeExternalCallback(&srv.callbacks, func() { chosen, err = selector(candidates, h) })
	if err != nil {
		return nil, err
	}
	s, ok := srv.Session(chosen)
	if !ok || s.systemID != id || !slices.Contains(available, s) {
		return nil, ErrNoLiveSession
	}
	if err = s.eligible(h.CommandID, optional); err != nil {
		return nil, err
	}
	return s, nil
}

func (srv *Server) SubmitToSession(ctx context.Context, id SessionID, p pdu.PDU) error {
	if srv.ctx == nil {
		return ErrServerNotInitialized
	}
	s, ok := srv.Session(id)
	if !ok {
		return ErrSessionNotFound
	}
	return s.Submit(ctx, p)
}

// SubmitToSystemID returns the selected session. Success means queued.
// Subsequent failures are reported through OnError. No automatic replay.
func (srv *Server) SubmitToSystemID(ctx context.Context, id string, p pdu.PDU) (ServerSessionInfo, error) {
	if isNil(ctx) {
		return ServerSessionInfo{}, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return ServerSessionInfo{}, fmt.Errorf("submit to system ID %q: %w", id, err)
	}
	s, err := srv.SelectSession(id, p)
	if err != nil {
		return ServerSessionInfo{}, err
	}
	if err := s.Submit(ctx, p); err != nil {
		return s.Info(), fmt.Errorf("submit to system ID %q: %w", id, err)
	}
	return s.Info(), nil
}

// RequestToSystemID selects once and correlates the reply on that generation.
func (srv *Server) RequestToSystemID(ctx context.Context, id string, p pdu.PDU) (ServerSessionInfo, pdu.PDU, error) {
	if callbackWorkerRegistered(callbackGoroutineID()) {
		return ServerSessionInfo{}, nil, ErrWouldDeadlock
	}
	s, err := srv.SelectSession(id, p)
	if err != nil {
		return ServerSessionInfo{}, nil, err
	}
	resp, err := s.Request(ctx, p)
	return s.Info(), resp, err
}

func (srv *Server) CloseSession(id SessionID) error {
	if srv.ctx == nil {
		return ErrServerNotInitialized
	}
	srv.mu.Lock()
	s := srv.sessionsByID[id]
	if s == nil {
		// Keep a join target while a removed session's close callbacks run.
		for c := range srv.connections {
			if c.id == id && c.published {
				s = c
				break
			}
		}
	}
	srv.mu.Unlock()
	if s == nil {
		return ErrSessionNotFound
	}
	return s.Close()
}
