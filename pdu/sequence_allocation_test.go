package pdu

import (
	"sync/atomic"
	"testing"
)

func TestInboundAndResponseSequences(t *testing.T) {
	for id, newPDU := range pduMap {
		before := atomic.LoadInt32(&sequenceNumber)
		packet := newPDU()
		if uint32(id)>>31 == 0 {
			if packet.GetSequenceNumber() <= 0 {
				t.Fatal(id)
			}
			before = atomic.LoadInt32(&sequenceNumber)
			if packet.CanResponse() {
				_ = packet.GetResponse()
			}
		}
		buf := NewBuffer(nil)
		packet.Marshal(buf)
		if buf.Err() != nil {
			t.Fatal(id, buf.Err())
		}
		if _, err := Parse(buf); err != nil {
			t.Fatal(id, err)
		}
		if atomic.LoadInt32(&sequenceNumber) != before {
			t.Fatalf("%v consumed a sequence", id)
		}
	}
}
