package gosmpp

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/gomaja/go-smpp/data"
)

var (
	ErrPeerUnbind         = errors.New("peer unbound session")
	ErrServerClosed       = errors.New("server closed")
	ErrAccountStopped     = errors.New("account stopped")
	ErrSessionNotFound    = errors.New("server session not found")
	ErrServerLimitReached = errors.New("server connection or bind limit reached")
	ErrWouldDeadlock      = errors.New("operation would block a transport callback")
	ErrSequenceExhausted  = errors.New("sequence number space exhausted")
	ErrPendingBytesLimit  = errors.New("pending outbound bytes limit exceeded")
	ErrUnexpectedResponse = errors.New("unexpected SMPP response")
	ErrGenericNack        = errors.New("peer rejected request with generic_nack")
	ErrKeepaliveTimeout   = errors.New("keepalive response timed out")
)

type CloseReason uint8

const (
	CloseReasonUnknown CloseReason = iota
	CloseReasonExplicit
	CloseReasonPeerUnbind
	CloseReasonTransportError
	CloseReasonProtocolError
	CloseReasonKeepaliveTimeout
	CloseReasonHandlerRequested
	CloseReasonServerShutdown
	CloseReasonAccountStopped
)

func (v CloseReason) String() string {
	names := [...]string{"Unknown", "Explicit", "PeerUnbind", "TransportError", "ProtocolError", "KeepaliveTimeout", "HandlerRequested", "ServerShutdown", "AccountStopped"}
	if int(v) < len(names) {
		return names[v]
	}
	return fmt.Sprintf("CloseReason(%d)", v)
}

type RequestOutcome uint8

const (
	OutcomeCompleted RequestOutcome = iota
	OutcomeGenericNack
	OutcomeDecodeError
	OutcomeCancelledBeforeWrite
	OutcomeCancelledAfterWrite
	OutcomeEncodeError
	OutcomeWriteError
	OutcomePartialWrite
	OutcomeSessionClosed
	OutcomeRejected
)

func (v RequestOutcome) String() string {
	names := [...]string{"Completed", "GenericNack", "DecodeError", "CancelledBeforeWrite", "CancelledAfterWrite", "EncodeError", "WriteError", "PartialWrite", "SessionClosed", "Rejected"}
	if int(v) < len(names) {
		return names[v]
	}
	return fmt.Sprintf("RequestOutcome(%d)", v)
}

type RequestError struct {
	SessionID SessionID
	Sequence  int32
	CommandID data.CommandIDType
	Written   bool
	Outcome   RequestOutcome
	Err       error `json:"-"`
}

func (e RequestError) Error() string {
	return fmt.Sprintf("session %d %s sequence %d: %s (write started=%t)", e.SessionID, e.CommandID, e.Sequence, e.Outcome, e.Written)
}

func (e RequestError) GoString() string { return e.Error() }
func (e RequestError) Unwrap() error    { return e.Err }
func (e RequestError) LogValue() slog.Value {
	return slog.GroupValue(slog.Uint64("session", uint64(e.SessionID)), slog.Int("sequence", int(e.Sequence)), slog.Int("command", int(e.CommandID)), slog.Bool("written", e.Written), slog.String("outcome", e.Outcome.String()))
}
