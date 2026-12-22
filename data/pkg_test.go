package data

import "testing"

func TestIndependentDefaults(t *testing.T) {
	a := DefaultAddressDefaults()
	a.TON, a.NPI = 19, 13
	if a == DefaultAddressDefaults() || DefaultAddressDefaults() != (AddressDefaults{}) {
		t.Fatal("address defaults shared")
	}
	for _, enc := range []Encoding{ASCII, GSM7BITPACKED, GSM7BIT, nil} {
		t.Run("profile", func(t *testing.T) {
			t.Parallel()
			profile := CodecProfile{DefaultAlphabet: enc}
			for code := range 256 {
				if profile.FromDataCoding(byte(code)).DataCoding() != byte(code) {
					t.Fatalf("lost coding %d", code)
				}
			}
			if DefaultGSM7() != GSM7BIT || profile.DefaultGSM7() == nil {
				t.Fatal("invalid default")
			}
		})
	}
}
