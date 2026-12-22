package dlr

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gomaja/go-smpp/pdu"
)

// Parse accepts carrier state names and records them in Diagnostics.
func Parse(data []byte) (Receipt, error) {
	return ParseWithOptions(data, ParseOptions{AllowUnknownState: true})
}

func ParseWithOptions(data []byte, opts ParseOptions) (Receipt, error) {
	century, err := opts.century()
	if err != nil {
		return Receipt{}, err
	}
	r := parseText(data, century)
	return r, r.validate(opts, false)
}

func (r Receipt) validate(opts ParseOptions, stateFromTLV bool) error {
	switch {
	case r.MessageID == "":
		return fmt.Errorf("%w: missing id", ErrInvalidReceipt)
	case !r.State.Valid():
		return fmt.Errorf("%w: missing stat", ErrInvalidReceipt)
	case !stateFromTLV && !opts.AllowUnknownState && r.State == pdu.MessageStateUnknown && r.RawState != "" && !strings.EqualFold(r.RawState, "UNKNOWN"):
		return fmt.Errorf("%w: unrecognized stat", ErrInvalidReceipt)
	}
	return nil
}

func space(b byte) bool { return b == ' ' || b == '\t' || b == '\r' || b == '\n' }
func skipSpace(b []byte, i int) int {
	for i < len(b) && space(b[i]) {
		i++
	}
	return i
}
func wordEnd(b []byte, i int) int {
	for i < len(b) && !space(b[i]) && b[i] != ':' {
		i++
	}
	return i
}

// scan consumes whitespace-delimited tokens once. Only the two date labels
// span words. Everything after text: belongs to the opaque excerpt.
func scan(b []byte, r *Receipt) map[string]string {
	fields := make(map[string]string, 8)
	for i := 0; i < len(b); {
		i = skipSpace(b, i)
		start := i
		i = wordEnd(b, i)
		if i == start {
			i++
			continue
		}
		key := strings.ToLower(string(b[start:i]))
		i = skipSpace(b, i)
		if key == "submit" || key == "done" {
			end := wordEnd(b, i)
			if !bytes.EqualFold(b[i:end], []byte("date")) {
				continue
			}
			key += " date"
			i = skipSpace(b, end)
		}
		if i >= len(b) || b[i] != ':' {
			continue
		}
		i++
		if key == "text" {
			r.Text = bytes.Clone(b[i:])
			fields[key] = ""
			break
		}
		i = skipSpace(b, i)
		start = i
		for i < len(b) && !space(b[i]) {
			i++
		}
		switch key {
		case "id", "sub", "dlvrd", "submit date", "done date", "stat", "err":
			if _, ok := fields[key]; ok {
				r.note(key, "duplicate field ignored")
				continue
			}
			fields[key] = string(b[start:i])
		}
	}
	return fields
}

func parseText(b []byte, century int) Receipt {
	r := Receipt{Source: SourceText}
	fields := scan(b, &r)
	r.MessageID, r.RawState, r.ErrorCode = fields["id"], fields["stat"], fields["err"]
	for _, key := range []string{"sub", "dlvrd", "submit date", "done date", "err", "text"} {
		if _, ok := fields[key]; !ok {
			r.note(key, "missing optional field")
		}
	}
	count := func(key string) *uint32 {
		s, ok := fields[key]
		if !ok {
			return nil
		}
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			r.note(key, "invalid count")
			return nil
		}
		v := uint32(n)
		return &v
	}
	r.Submitted, r.Delivered = count("sub"), count("dlvrd")
	date := func(key string) ReceiptDate {
		s, ok := fields[key]
		if !ok {
			return ReceiptDate{}
		}
		d := parseDate(s, century)
		if !d.Valid {
			r.note(key, "invalid or unset timestamp")
		} else if d.Precision != PrecisionMinutes {
			r.note(key, "extended timestamp")
		}
		return d
	}
	r.SubmitDate, r.DoneDate = date("submit date"), date("done date")
	if r.RawState != "" {
		if state, ok := parseState(r.RawState); ok {
			r.State = state
		} else {
			r.State = pdu.MessageStateUnknown
			r.note("stat", "unknown carrier state")
		}
	}
	return r
}

func parseState(s string) (pdu.MessageState, bool) {
	for m := pdu.MessageStateEnRoute; m <= pdu.MessageStateRejected; m++ {
		if strings.EqualFold(s, stateTokens[m]) || strings.EqualFold(s, m.String()) {
			return m, true
		}
	}
	return 0, false
}

func decimal(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Appendix B Table B-1 has minute precision. Accept carrier extensions
// with seconds and full years without applying time.Parse's two-digit pivot.
func parseDate(s string, century int) ReceiptDate {
	d := ReceiptDate{Raw: s}
	switch len(s) {
	case 10, 12, 14:
		d.Precision = DatePrecision(len(s))
	default:
		return d
	}
	if !decimal(s) {
		return d
	}
	if len(s) < 14 {
		s = fmt.Sprintf("%02d%s", century/100, s)
		if d.Precision == PrecisionMinutes {
			s += "00"
		}
	}
	t, err := time.Parse("20060102150405", s)
	if err == nil {
		d.Time = t
		d.Valid = true
	}
	return d
}
