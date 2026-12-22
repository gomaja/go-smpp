package pdu

import (
	"errors"
	"testing"
	"time"
)

func TestSMPPTime(t *testing.T) {
	if v, err := ParseTime(""); err != nil || v.Kind != TimeEmpty {
		t.Fatal(v, err)
	}
	for _, s := range []string{"000229235959948-", "240101000000000+", "991231235959948+", "230228000000001-", "000229235959900-"} {
		v, err := ParseTime(s)
		if err != nil || v.Kind != TimeAbsolute {
			t.Fatal(s, v, err)
		}
		a := v.Absolute
		if a.NegativeZero != (s[13:] == "00-") {
			t.Fatal(s)
		}
		if a.Year == 0 {
			if _, err = a.Time(2100); !errors.Is(err, ErrInvalidTime) {
				t.Fatal("2100")
			}
		}
		if _, err = a.Time(2025); err == nil {
			t.Fatal("invalid century")
		}
	}
	for _, s := range []string{
		"0", "000101000000000+0", "010229000000000+", "001300000000000+",
		"000001000000000+", "000100000000000+", "000431000000000+",
		"000101240000000+", "000101006000000+", "000101000060000+",
		"000101000000x00+", "000101000000049-", "000101000000049+", "000101000000000Z",
		"000000000000001R", "000000000000100R", "001200000000000R", "000031000000000R",
		"000000240000000R", "000000006000000R", "000000000060000R", "00000x000000000R",
	} {
		if _, err := ParseTime(s); !errors.Is(err, ErrInvalidTime) {
			t.Error(s)
		}
	}
	for _, off := range []int{1, -60, 43201, 44100, -44100} {
		if _, err := FormatAbsolute(time.Unix(0, 0).In(time.FixedZone("", off))); err == nil {
			t.Error(off)
		}
	}
	for _, year := range []int{-1, 10000} {
		if _, err := FormatAbsolute(time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, ErrInvalidTime) {
			t.Error(year, err)
		}
	}
	base := time.Date(2024, 2, 29, 1, 2, 3, 789123456, time.FixedZone("", -20700))
	if s, err := FormatAbsolute(base); err != nil || s != "240229010203723-" {
		t.Error(s, err)
	}
	v, err := ParseTime("020610233429000R")
	if err != nil || v.Kind != TimeRelative || v.Relative != (RelativeTime{2, 6, 10, 23, 34, 29}) || !v.Relative.AddTo(base).Equal(base.AddDate(2, 6, 10).Add(23*time.Hour+34*time.Minute+29*time.Second)) {
		t.Error(v, err)
	}
	for _, r := range []RelativeTime{{Years: 100}, {Months: 12}, {Days: 31}, {Hours: 24}, {Minutes: 60}, {Seconds: 60}, {Years: -1}, {Months: -1}, {Days: -1}, {Hours: -1}, {Minutes: -1}, {Seconds: -1}} {
		if _, err := FormatRelative(r); err == nil {
			t.Error(r)
		}
	}
}

func TestSMPPTimeBoundaries(t *testing.T) {
	for q := -48; q <= 48; q++ {
		base := time.Date(2000, 2, 29, 23, 59, 59, 999999999, time.FixedZone("", q*900))
		wire, err := FormatAbsolute(base)
		if err != nil {
			t.Fatal(q, err)
		}
		parsed, err := ParseTime(wire)
		if err != nil || parsed.Absolute.OffsetQuarters != q || parsed.Absolute.Tenth != 9 {
			t.Fatal(wire, err)
		}
		got, err := parsed.Absolute.Time(2000)
		if err != nil || !got.Equal(base.Truncate(100*time.Millisecond)) {
			t.Fatal(got, err)
		}
	}
	for _, raw := range []string{"000000000000000R", "991130235959000R"} {
		parsed, err := ParseTime(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := FormatRelative(parsed.Relative); err != nil || got != raw {
			t.Error(got, err)
		}
	}
}

func FuzzSMPPTime(f *testing.F) {
	for _, s := range []string{"", "000229235959948-", "991231000000000-", "991130235959000R", "000000000000000R", "240231000000000+"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseTime(s)
		if err != nil {
			return
		}
		var got string
		switch v.Kind {
		case TimeEmpty:
		case TimeAbsolute:
			a, e := v.Absolute.Time(2000)
			if e != nil {
				t.Fatal(e)
			}
			got, err = FormatAbsolute(a)
			if v.Absolute.NegativeZero {
				s = s[:15] + "+"
			}
		case TimeRelative:
			got, err = FormatRelative(v.Relative)
		default:
			t.Fatal(v.Kind)
		}
		if err != nil || got != s {
			t.Fatalf("%q => %q %v", s, got, err)
		}
	})
}
