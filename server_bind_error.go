package gosmpp

import (
	"errors"
	"log/slog"
	"net"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

// ServerBindError reports safe operational metadata for a server-side bind
// rejection. It intentionally omits the bind password.
type ServerBindError struct {
	LocalAddr     net.Addr `json:"-"`
	RemoteAddr    net.Addr `json:"-"`
	SystemID      string   `json:"-"`
	BindingType   pdu.BindingType
	CommandStatus data.CommandStatusType
	BindDecoded   bool
	ResponseSent  bool
	Err           error `json:"-"`
	summary       string
}

// Only include fixed diagnostics from the parser. A custom transport may
// include the input bytes in its error text.
func bindReadSummary(err error) string {
	if decoded, ok := errors.AsType[*pdu.DecodeError](err); ok {
		return decoded.Error()
	}
	if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
		return "read bind request: timeout"
	}
	if errors.Is(err, pdu.ErrInvalidCommandLength) {
		return "read bind request: invalid command length"
	}
	return "read bind request failed"
}

// Use only the server's diagnostic snapshot. Arbitrary caller-supplied
// reasons, addresses and wrapped errors can contain credentials.
func (e ServerBindError) Error() string {
	if e.summary != "" {
		return e.summary
	}
	return "server bind rejected"
}
func (e ServerBindError) String() string       { return e.Error() }
func (e ServerBindError) GoString() string     { return e.Error() }
func (e ServerBindError) LogValue() slog.Value { return slog.StringValue(e.Error()) }
func (e ServerBindError) Unwrap() error        { return e.Err }
