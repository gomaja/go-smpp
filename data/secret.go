package data

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
)

// Secret redacts credentials in diagnostics. Value explicitly reveals the
// original bytes for authentication or transport. The zero value is empty.
type Secret struct{ value string }

func NewSecret(value string) Secret { return Secret{value: value} }
func (s Secret) Value() string      { return s.value }
func (s Secret) Len() int           { return len(s.value) }
func (s Secret) IsEmpty() bool      { return s.value == "" }

// Equal compares fixed-width digests without a prefix or length early exit.
// Hashing still processes every input byte. The digests are never stored.
func (s Secret) Equal(other Secret) bool {
	a := sha256.Sum256([]byte(s.value))
	b := sha256.Sum256([]byte(other.value))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

const redacted = "[REDACTED]"

func (Secret) String() string   { return redacted }
func (Secret) GoString() string { return "Secret([REDACTED])" }
func (s Secret) Format(f fmt.State, verb rune) {
	text := s.String()
	if verb == 'v' && f.Flag('#') {
		text = s.GoString()
	}
	_, _ = io.WriteString(f, text)
}
func (Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }
