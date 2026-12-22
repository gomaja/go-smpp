package pdu

import (
	"fmt"
	"time"
)

// TimeKind distinguishes an omitted timestamp from an absolute or relative
// SMPP v3.4 §7.1.1 time.
type TimeKind uint8

const (
	TimeEmpty TimeKind = iota
	TimeAbsolute
	TimeRelative
)

type SMPPTime struct {
	Kind     TimeKind
	Absolute AbsoluteTime
	Relative RelativeTime
}

// AbsoluteTime retains the two-digit year. OffsetQuarters is signed, positive
// east of UTC. NegativeZero preserves the wire spelling of a zero offset.
type AbsoluteTime struct {
	Year, Month, Day, Hour, Minute, Second, Tenth, OffsetQuarters int
	NegativeZero                                                  bool
}
type RelativeTime struct{ Years, Months, Days, Hours, Minutes, Seconds int }

// ParseTime validates YY against 2000..2099 so 00 permits February 29.
// Use AbsoluteTime.Time to recheck the calendar in another century (Appendix C).
func ParseTime(s string) (SMPPTime, error) {
	if s == "" {
		return SMPPTime{}, nil
	}
	if len(s) != 16 {
		return SMPPTime{}, ErrInvalidTime
	}
	for i := range 15 {
		if s[i] < '0' || s[i] > '9' {
			return SMPPTime{}, ErrInvalidTime
		}
	}
	pair := func(i int) int { return int(s[i]-'0')*10 + int(s[i+1]-'0') }
	switch s[15] {
	case 'R':
		r := RelativeTime{pair(0), pair(2), pair(4), pair(6), pair(8), pair(10)}
		if s[12:15] != "000" || !r.valid() {
			return SMPPTime{}, ErrInvalidTime
		}
		return SMPPTime{Kind: TimeRelative, Relative: r}, nil
	case '+', '-':
		a := AbsoluteTime{Year: pair(0), Month: pair(2), Day: pair(4), Hour: pair(6), Minute: pair(8), Second: pair(10), Tenth: int(s[12] - '0'), OffsetQuarters: pair(13)}
		if s[15] == '-' {
			a.OffsetQuarters = -a.OffsetQuarters
			a.NegativeZero = a.OffsetQuarters == 0
		}
		if _, err := a.Time(2000); err != nil {
			return SMPPTime{}, err
		}
		return SMPPTime{Kind: TimeAbsolute, Absolute: a}, nil
	default:
		return SMPPTime{}, ErrInvalidTime
	}
}

const quarterSeconds = 15 * 60

// Time resolves a century base such as 2000. Reject dates that time.Date
// would normalize, including 29 February 2100 (SMPP v3.4 §7.1.1.1).
func (a AbsoluteTime) Time(century int) (time.Time, error) {
	if century < 0 || century > 9900 || century%100 != 0 || a.Year < 0 || a.Year > 99 || a.Month < 1 || a.Month > 12 || a.Day < 1 || a.Day > 31 ||
		a.Hour < 0 || a.Hour > 23 || a.Minute < 0 || a.Minute > 59 || a.Second < 0 || a.Second > 59 || a.Tenth < 0 || a.Tenth > 9 ||
		a.OffsetQuarters < -48 || a.OffsetQuarters > 48 || a.NegativeZero && a.OffsetQuarters != 0 {
		return time.Time{}, ErrInvalidTime
	}
	t := time.Date(century+a.Year, time.Month(a.Month), a.Day, a.Hour, a.Minute, a.Second, a.Tenth*1e8, time.FixedZone("", a.OffsetQuarters*quarterSeconds))
	if t.Day() != a.Day {
		return time.Time{}, ErrInvalidTime
	}
	return t, nil
}

// FormatAbsolute truncates sub-tenth fractions and uses + for UTC.
func FormatAbsolute(t time.Time) (string, error) {
	if t.Year() < 0 || t.Year() > 9999 {
		return "", ErrInvalidTime
	}
	_, offset := t.Zone()
	if offset%quarterSeconds != 0 || offset < -12*3600 || offset > 12*3600 {
		return "", ErrInvalidTime
	}
	sign := '+'
	if offset < 0 {
		offset = -offset
		sign = '-'
	}
	return fmt.Sprintf("%s%d%02d%c", t.Format("060102150405"), t.Nanosecond()/1e8, offset/quarterSeconds, sign), nil
}

// SMPP v3.4 §7.1.1.2 counts elapsed components. Zero is meaningful for
// each component. Use normalized months (0..11) and days (0..30).
func (r RelativeTime) valid() bool {
	return r.Years >= 0 && r.Years <= 99 && r.Months >= 0 && r.Months <= 11 && r.Days >= 0 && r.Days <= 30 &&
		r.Hours >= 0 && r.Hours <= 23 && r.Minutes >= 0 && r.Minutes <= 59 && r.Seconds >= 0 && r.Seconds <= 59
}
func FormatRelative(r RelativeTime) (string, error) {
	if !r.valid() {
		return "", ErrInvalidTime
	}
	return fmt.Sprintf("%02d%02d%02d%02d%02d%02d000R", r.Years, r.Months, r.Days, r.Hours, r.Minutes, r.Seconds), nil
}

// AddTo applies calendar units with time.AddDate (including its month-end
// normalization), then adds the elapsed hours, minutes and seconds.
func (r RelativeTime) AddTo(base time.Time) time.Time {
	return base.AddDate(r.Years, r.Months, r.Days).Add(time.Duration(r.Hours*3600+r.Minutes*60+r.Seconds) * time.Second)
}
