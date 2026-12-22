package pdu_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	smpp "github.com/gomaja/go-smpp"
	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

func TestCredentialRedaction(t *testing.T) {
	const canary = "Ze9YQp_canary_1"
	password := data.NewSecret(canary)
	if password.Value() != canary || password.Len() != len(canary) || password.IsEmpty() || !(data.Secret{}).IsEmpty() || !password.Equal(smpp.NewSecret(canary)) || password.Equal(pdu.NewSecret(canary+"!")) || password.Equal(data.NewSecret("!"+canary[1:])) {
		t.Fatal("secret value or comparison")
	}
	text, err := password.MarshalText()
	if err != nil || string(text) != "[REDACTED]" || fmt.Sprintf("%#v", password) != "Secret([REDACTED])" || password.String() != "[REDACTED]" {
		t.Fatal("redaction marker")
	}
	bind := pdu.NewBindRequest(pdu.Transceiver)
	bind.Password = password
	bind.SetSequenceNumber(345)
	out := pdu.NewOutbind().(*pdu.Outbind)
	out.Password = password
	auth := smpp.Auth{Password: password}
	cfg := smpp.SystemIDConfig{Password: password}
	for _, p := range []pdu.PDU{bind, out} {
		err := pdu.Validate(p)
		if err == nil || strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), fmt.Sprint(len(canary)+1)) {
			t.Fatal("unsafe validation error")
		}
	}
	cause := errors.New(canary)
	enc := pdu.NewEncodeError(bind, cause)
	bind.SetSequenceNumber(111)
	if enc.CommandID != data.BIND_TRANSCEIVER || enc.SequenceNumber != 345 || !errors.Is(enc, cause) {
		t.Fatal("encode metadata")
	}
	dec := pdu.DecodeError{Header: bind.Header, Err: cause}
	rejection := smpp.ServerBindError{Err: cause}
	for _, v := range []any{password, &password, bind, *bind, out, *out, auth, &auth, cfg, &cfg, enc, *enc, dec, &dec, rejection, &rejection, bind.Header, &bind.Header} {
		t.Run(fmt.Sprintf("%T", v), func(t *testing.T) {
			check := func(s string) {
				t.Helper()
				if strings.Contains(s, canary) {
					t.Fatal("credential visible")
				}
			}
			for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
				check(fmt.Sprintf(format, v))
			}
			j, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			check(string(j))
			if _, ok := v.(data.Secret); ok && string(j) != `"[REDACTED]"` {
				t.Fatal("JSON marker")
			}
			check(fmt.Errorf("diagnostic: %v", v).Error())
			var b bytes.Buffer
			for _, h := range []slog.Handler{slog.NewTextHandler(&b, nil), slog.NewJSONHandler(&b, nil)} {
				slog.New(h).Info("diagnostic", "value", v)
				check(b.String())
				b.Reset()
			}
			if e, ok := v.(error); ok {
				check(e.Error())
				wrapped := fmt.Errorf("outer: %w", e)
				for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
					check(fmt.Sprintf(format, wrapped))
				}
				if !errors.Is(wrapped, cause) {
					t.Fatal("lost cause")
				}
			}
		})
	}
}
