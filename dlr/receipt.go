// Package dlr reads and writes SMPP delivery receipts. Message identifiers
// and carrier error codes are opaque strings, including any leading zeroes.
package dlr

import (
	"errors"
	"time"

	"github.com/gomaja/go-smpp/pdu"
)

type ReceiptSource uint8

const (
	SourceText ReceiptSource = iota + 1
	SourceTLV
	SourceBoth
)

// DatePrecision is the number of digits supplied by the carrier.
type DatePrecision uint8

const (
	PrecisionMinutes  DatePrecision = 10
	PrecisionSeconds  DatePrecision = 12
	PrecisionFullYear DatePrecision = 14
)

// ReceiptDate preserves invalid dates too. Time uses UTC as a neutral
// location because Appendix B supplies no UTC offset.
type ReceiptDate struct {
	Raw       string
	Time      time.Time
	Valid     bool
	Precision DatePrecision
}

type Diagnostic struct{ Field, Message string }

type Receipt struct {
	MessageID            string
	Submitted, Delivered *uint32
	SubmitDate, DoneDate ReceiptDate
	State                pdu.MessageState
	RawState             string
	ErrorCode            string
	Text                 []byte
	NetworkError         *pdu.NetworkErrorCode
	Source               ReceiptSource
	Diagnostics          []Diagnostic
}

func (r *Receipt) note(field, message string) {
	r.Diagnostics = append(r.Diagnostics, Diagnostic{field, message})
}

type ParseOptions struct {
	// Century is a multiple of 100. Zero selects 2000.
	Century int
	// PreferTLV resolves conflicts in favor of TLVs. Text wins by default.
	PreferTLV bool
	// AllowUnknownState retains vendor names as RawState and maps them to UNKNOWN.
	AllowUnknownState bool
	// FromPDU checks esm_class by default. AllowUnmarked opts out for peers
	// omitting the receipt marker. RequireESMClass takes precedence over it.
	RequireESMClass bool
	AllowUnmarked   bool
}

type FormatOptions struct {
	// Strict enforces the Appendix B example's bounds and final state names.
	// The zero value allows carrier-specific tokens and missing optional fields.
	Strict bool
}

var (
	ErrInvalidReceipt = errors.New("invalid delivery receipt")
	ErrNotReceipt     = errors.New("not an SMPP delivery receipt")
)

func (o ParseOptions) century() (int, error) {
	if o.Century == 0 {
		return 2000, nil
	}
	if o.Century < 0 || o.Century > 9900 || o.Century%100 != 0 {
		return 0, errors.New("invalid receipt century")
	}
	return o.Century, nil
}

// SMPP v3.4 Appendix B, Table B-2. ENROUTE is also useful for
// intermediate notifications (§5.2.12), outside the final-state table.
var stateTokens = [...]string{"", "ENROUTE", "DELIVRD", "EXPIRED", "DELETED", "UNDELIV", "ACCEPTD", "UNKNOWN", "REJECTD"}
