package dlr

import (
	"fmt"
	"strings"

	"github.com/gomaja/go-smpp/pdu"
)

// Format writes the fields in SMPP v3.4 Appendix B Table B-1 order. Missing
// counts and dates are omitted in carrier mode. Text is copied verbatim.
func Format(r Receipt, opts FormatOptions) ([]byte, error) {
	if !token(r.MessageID) {
		return nil, fmt.Errorf("%w: invalid id", ErrInvalidReceipt)
	}
	state := ""
	if r.State.Valid() {
		state = stateTokens[r.State]
	}
	if r.RawState != "" {
		m, known := parseState(r.RawState)
		if !r.State.Valid() && known {
			state = stateTokens[m]
		}
		if !known && (!r.State.Valid() || r.State == pdu.MessageStateUnknown) {
			state = r.RawState
		}
	}
	if !token(state) {
		return nil, fmt.Errorf("%w: invalid stat", ErrInvalidReceipt)
	}
	submit, done := dateString(r.SubmitDate), dateString(r.DoneDate)
	if opts.Strict {
		if len(r.MessageID) > 10 || !decimal(r.MessageID) {
			return nil, fmt.Errorf("%w: expected up to ten decimal id digits", ErrInvalidReceipt)
		}
		if r.Submitted == nil || r.Delivered == nil || *r.Submitted > 999 || *r.Delivered > 999 {
			return nil, fmt.Errorf("%w: expected three-digit counts", ErrInvalidReceipt)
		}
		if len(submit) != 10 || len(done) != 10 || !parseDate(submit, 2000).Valid || !parseDate(done, 2000).Valid {
			return nil, fmt.Errorf("%w: expected minute precision dates", ErrInvalidReceipt)
		}
		if m, ok := parseState(state); !ok || m == pdu.MessageStateEnRoute || len(r.ErrorCode) != 3 || len(r.Text) > 20 {
			return nil, fmt.Errorf("%w: invalid final state, err or text length", ErrInvalidReceipt)
		}
	}
	for _, s := range []string{submit, done, r.ErrorCode} {
		if s != "" && !token(s) {
			return nil, fmt.Errorf("%w: invalid field token", ErrInvalidReceipt)
		}
	}
	out := append([]byte("id:"), r.MessageID...)
	if r.Submitted != nil {
		out = fmt.Appendf(out, " sub:%03d", *r.Submitted)
	}
	if r.Delivered != nil {
		out = fmt.Appendf(out, " dlvrd:%03d", *r.Delivered)
	}
	if submit != "" {
		out = fmt.Appendf(out, " submit date:%s", submit)
	}
	if done != "" {
		out = fmt.Appendf(out, " done date:%s", done)
	}
	out = fmt.Appendf(out, " stat:%s", state)
	if r.ErrorCode != "" {
		out = fmt.Appendf(out, " err:%s", r.ErrorCode)
	}
	out = append(out, " text:"...)
	return append(out, r.Text...), nil
}

func token(s string) bool { return s != "" && !strings.ContainsAny(s, " \t\r\n\x00") }

func dateString(d ReceiptDate) string {
	if d.Raw != "" || !d.Valid {
		return d.Raw
	}
	switch d.Precision {
	case PrecisionFullYear:
		return d.Time.Format("20060102150405")
	case PrecisionSeconds:
		return d.Time.Format("060102150405")
	default:
		return d.Time.Format("0601021504")
	}
}
