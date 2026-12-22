package pdu

import (
	"fmt"
	"log/slog"
)

// Header diagnostics deliberately exclude optional parameters and body fields.
func (h Header) String() string {
	return fmt.Sprintf("%s sequence %d status %s length %d", h.CommandID, h.SequenceNumber, h.CommandStatus, h.CommandLength)
}
func (b BindRequest) String() string { return "BindRequest(" + b.Header.String() + ", [REDACTED])" }
func (b Outbind) String() string     { return "Outbind(" + b.Header.String() + ", [REDACTED])" }
func (e EncodeError) String() string { return e.Error() }
func (e DecodeError) String() string { return e.Error() }

func (h Header) GoString() string     { return h.String() }
func (h Header) LogValue() slog.Value { return slog.StringValue(h.String()) }

func (b BindRequest) GoString() string     { return b.String() }
func (b BindRequest) LogValue() slog.Value { return slog.StringValue(b.String()) }

func (b Outbind) GoString() string     { return b.String() }
func (b Outbind) LogValue() slog.Value { return slog.StringValue(b.String()) }

func (e DecodeError) GoString() string     { return e.String() }
func (e DecodeError) LogValue() slog.Value { return slog.StringValue(e.String()) }

func (e EncodeError) GoString() string     { return e.String() }
func (e EncodeError) LogValue() slog.Value { return slog.StringValue(e.String()) }
