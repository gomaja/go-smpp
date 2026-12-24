package gosmpp

import (
	"testing"
	"time"

	"github.com/gomaja/go-smpp/pdu"
)

// One outstanding request over a bound TCP connection to the loopback SMSC.
// Include both ends of each exchange, excluding connect, bind and shutdown.
func BenchmarkSessionLoopback(b *testing.B) {
	s, err := NewSession(TRXConnector(NonTLSDialer, nextAuth()), Settings{
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	template := newSubmitSM("12345")
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		req := *template
		req.AssignSequenceNumber()
		resp, err := s.Request(ctx, &req)
		if err != nil {
			b.Fatal(err)
		}
		if _, ok := resp.(*pdu.SubmitSMResp); !ok || !resp.IsOk() || resp.GetSequenceNumber() != req.GetSequenceNumber() {
			b.Fatal("unexpected submit_sm response")
		}
	}
}
