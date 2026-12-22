package data

import (
	"unicode"

	"github.com/gomaja/go-sms/encoding/gsm7"
)

// FindEncoding selects unpacked GSM7 or UCS2 using the default profile.
func FindEncoding(s string) Encoding { return DefaultCodecProfile().FindEncoding(s) }

// FindEncoding returns the profile alphabet when s can be encoded using the GSM 7-bit
// default alphabet and default extension table (TS 23.038 §§6.2.1–6.2.1.1),
// and UCS2 otherwise, including invalid UTF-8. Extension characters take two
// septets. National language tables are not considered: this helper returns
// only an Encoding and cannot supply the required language IEs. The selected
// codec must also accept s.
func (p CodecProfile) FindEncoding(s string) Encoding {
	if _, err := gsm7.Encode([]byte(s)); err == nil {
		candidate := p.DefaultGSM7()
		if _, err := candidate.Encode(s); err == nil {
			return candidate
		}
	}
	return UCS2
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > unicode.MaxASCII {
			return false
		}
	}
	return true
}
