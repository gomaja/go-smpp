package gosmpp

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

type PeerCapabilities struct {
	RequestedVersion, AdvertisedVersion, EffectiveVersion byte
	OptionalParams                                        bool
}

type SessionInfo struct {
	ID                     SessionID
	SystemID, SMSCSystemID string
	BindingType            pdu.BindingType
	Capabilities           PeerCapabilities
	LocalAddr, RemoteAddr  net.Addr
	BoundAt                time.Time
}

type Observability struct {
	Logger *slog.Logger
	Hooks  Hooks
}

// Hooks run synchronously and may be called concurrently by different workers.
type Hooks struct {
	OnBind           func(BindEvent)
	OnSessionBound   func(SessionEvent)
	OnSessionClosed  func(SessionCloseEvent)
	OnRebind         func(RebindEvent)
	OnPDU            func(PDUEvent)
	OnRequest        func(RequestEvent)
	OnWindowPressure func(WindowEvent)
	OnError          func(ErrorEvent)
}

type Direction uint8

const (
	DirectionInbound Direction = iota
	DirectionOutbound
)

type BindEvent struct {
	SessionID   SessionID
	BindingType pdu.BindingType
	Status      data.CommandStatusType
	Err         error
}

type SessionEvent struct{ SessionInfo }
type SessionCloseEvent struct {
	SessionID SessionID
	Reason    CloseReason
	Err       error
}

type RebindEvent struct {
	SessionID SessionID
	Attempt   int
	Delay     time.Duration
	Kind      RebindFailureKind
	Err       error
}

type PDUEvent struct {
	SessionID              SessionID
	Direction              Direction
	CommandID              data.CommandIDType
	Status                 data.CommandStatusType
	Sequence               int32
	Bytes                  int
	QueueTime, IOTime, RTT time.Duration
	Outcome                RequestOutcome
	Err                    error
}

type RequestEvent struct {
	SessionID SessionID
	CommandID data.CommandIDType
	Sequence  int32
	Written   bool
	RTT       time.Duration
	Outcome   RequestOutcome
	Err       error
}

type WindowEvent struct {
	SessionID   SessionID
	Sequence    int32
	Outstanding int64
	Err         error
}

type ErrorEvent struct {
	SessionID SessionID
	Err       error
}

var errOperation = errors.New("SMPP operation failed")

// Errors from dialers, user codecs and stores may contain arbitrary text.
// Export only known classifications, never their original wrappers.
func safeError(err error) error {
	if err == nil {
		return nil
	}
	for _, e := range [...]error{context.Canceled, context.DeadlineExceeded, ErrPeerUnbind, ErrServerClosed, ErrAccountStopped, ErrSessionNotFound, ErrServerLimitReached, ErrConnectionClosing, ErrSequenceInUse, ErrSequenceExhausted, ErrPendingBytesLimit, ErrWindowsFull, ErrSubmitQueueFull, ErrUnexpectedResponse, ErrGenericNack, ErrKeepaliveTimeout, pdu.ErrEncode, pdu.ErrInvalidPDU} {
		if errors.Is(err, e) {
			return e
		}
	}
	return errOperation
}

func (o Observability) logPDU(e PDUEvent) {
	ctx := context.Background()
	if l := o.Logger; l != nil && l.Enabled(ctx, slog.LevelDebug) {
		l.LogAttrs(ctx, slog.LevelDebug, "SMPP PDU", slog.Uint64("session", uint64(e.SessionID)), slog.Int("direction", int(e.Direction)), slog.Int("command", int(e.CommandID)), slog.Int("status", int(e.Status)), slog.Int("sequence", int(e.Sequence)), slog.Int("bytes", e.Bytes), slog.Duration("queue", e.QueueTime), slog.Duration("io", e.IOTime), slog.Duration("rtt", e.RTT), slog.String("outcome", e.Outcome.String()))
	}
}

func (o Observability) packet(e PDUEvent) {
	o.logPDU(e)
	if h := o.Hooks.OnPDU; h != nil {
		e.Err = safeError(e.Err)
		h(e)
	}
}

func (o Observability) failure(id SessionID, err error) {
	ctx := context.Background()
	if l := o.Logger; l != nil && l.Enabled(ctx, slog.LevelWarn) {
		l.LogAttrs(ctx, slog.LevelWarn, "SMPP error", slog.Uint64("session", uint64(id)), slog.String("error", safeError(err).Error()))
	}
	if h := o.Hooks.OnError; h != nil {
		h(ErrorEvent{id, safeError(err)})
	}
}
