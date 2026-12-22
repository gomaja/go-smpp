package pdu

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestTypedTLVs(t *testing.T) {
	p := NewDeliverSM().(*DeliverSM)
	if _, ok, err := p.ReceiptedMessageID(); ok || err != nil {
		t.Fatal("absent ID")
	}
	if _, ok := p.MessagePayload(); ok {
		t.Fatal("absent payload")
	}
	p.AppendOptionalParam(NewField(TagMessagePayload, nil))
	if b, ok := p.MessagePayload(); !ok || len(b) != 0 {
		t.Fatal("empty payload")
	}
	p.RegisterOptionalParam(NewField(TagMessagePayload, []byte("ab")))
	b, _ := p.MessagePayload()
	b[0] = 'x'
	if p.OptionalParameters[0].Data[0] != 'a' {
		t.Fatal("aliased payload")
	}
	id, err := NewFieldCString(TagReceiptedMessageID, "00A")
	if err != nil {
		t.Fatal(err)
	}
	p.AppendOptionalParam(id)
	if v, ok, err := p.ReceiptedMessageID(); !ok || err != nil || v != "00A" {
		t.Fatal(v, err)
	}
	for _, s := range []string{"", "no terminator", "a\x00b\x00", "\x00\x00"} {
		p.RegisterOptionalParam(NewField(TagReceiptedMessageID, []byte(s)))
		if _, ok, err := p.ReceiptedMessageID(); !ok || err == nil {
			t.Fatalf("bad ID %q", s)
		}
	}
	for _, s := range []string{"a\x00", strings.Repeat("x", 65535)} {
		if _, err := NewFieldCString(1, s); err == nil {
			t.Fatal("bad constructor")
		}
	}
	for _, s := range []string{"", strings.Repeat("x", 65534)} {
		f, err := NewFieldCString(1, s)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := f.CString(); err != nil || got != s {
			t.Fatal("C string round trip")
		}
	}
	n := NetworkErrorCode{3, 0x8091}
	f := NewFieldNetworkErrorCode(n)
	if !bytes.Equal(f.Data, []byte{3, 128, 145}) {
		t.Fatal(f)
	}
	p.AppendOptionalParam(f)
	if v, ok, e := p.NetworkErrorCode(); !ok || e != nil || v != n {
		t.Fatal(v, e)
	}
	for i := range 256 {
		m := MessageState(i)
		p.RegisterOptionalParam(NewFieldMessageState(m))
		got, ok, err := p.MessageState()
		if !ok || got != m || (err == nil) != (i >= 1 && i <= 8) || m.Valid() != (err == nil) || m.String() == "" {
			t.Fatal(i)
		}
	}
	if MessageState(7).String() != "UNKNOWN" {
		t.Fatal("state 7")
	}
	p.AppendOptionalParam(NewFieldUint8(TagScInterfaceVersion, 0x34))
	p.AppendOptionalParam(NewFieldUint8(TagUssdServiceOp, 2))
	p.AppendOptionalParam(NewFieldUint8(TagCongestionState, 101))
	p.AppendOptionalParam(NewFieldUint16(TagSourcePort, 0x1234))
	p.AppendOptionalParam(NewFieldUint16(TagDestinationPort, 0x4321))
	if v, ok, e := p.SCInterfaceVersion(); !ok || e != nil || v != 0x34 {
		t.Fatal(v, e)
	}
	if v, ok, e := p.USSDServiceOp(); !ok || e != nil || v != 2 {
		t.Fatal(v, e)
	}
	if v, ok, e := p.CongestionState(); !ok || e != nil || v != 101 || CongestionState(v).Valid() {
		t.Fatal(v, e)
	}
	if v, ok, e := p.SourcePort(); !ok || e != nil || v != 0x1234 {
		t.Fatal(v, e)
	}
	if v, ok, e := p.DestinationPort(); !ok || e != nil || v != 0x4321 {
		t.Fatal(v, e)
	}
	p.RegisterOptionalParam(NewField(TagSourcePort, nil))
	p.AppendOptionalParam(NewFieldUint16(TagSourcePort, 42))
	if _, ok, e := p.SourcePort(); !ok || e == nil {
		t.Fatal("malformed first occurrence")
	}
}

func TestCallbackNumber(t *testing.T) {
	for _, mode := range []byte{0, 1, 2, 255} {
		for _, size := range []int{0, 1, 16, 17} {
			n := CallbackNumber{mode, 1, 1, bytes.Repeat([]byte{0x31}, size)}
			f, err := NewFieldCallbackNumber(n)
			valid := mode < 2 && size > 0 && size <= 16
			if (err == nil) != valid {
				t.Fatal(mode, size)
			}
			if !valid {
				continue
			}
			n.Digits[0] = 0
			got, err := f.CallbackNumber()
			if err != nil || got.DigitMode != mode || got.TON != 1 || got.NPI != 1 || got.Digits[0] != 0x31 {
				t.Fatal(got, err)
			}
			got.Digits[0] = 0
			if f.Data[3] != 0x31 {
				t.Fatal("aliased digits")
			}
		}
	}
}

func TestSARGroup(t *testing.T) {
	p := NewSubmitSM().(*SubmitSM)
	for mask := range 8 {
		p.ClearOptionalParameters()
		for i, f := range []Field{NewFieldUint16(TagSarMsgRefNum, 0xabcd), NewFieldUint8(TagSarTotalSegments, 255), NewFieldUint8(TagSarSegmentSeqnum, 255)} {
			if mask&(1<<i) != 0 {
				p.AppendOptionalParam(f)
			}
		}
		s, ok, err := p.SAR()
		if ok != (mask != 0) || (err != nil) != (mask != 0 && mask != 7) || mask == 7 && s != (SAR{0xabcd, 255, 255}) {
			t.Fatal(mask, s, ok, err)
		}
	}
	p.AppendOptionalParam(NewFieldUint8(0xffff, 42))
	p.AppendOptionalParam(NewFieldUint8(TagSarTotalSegments, 1))
	before := append([]Field(nil), p.OptionalParameters...)
	for _, s := range []SAR{{1, 0, 1}, {1, 1, 0}, {1, 1, 2}} {
		if p.SetSAR(s) == nil || !reflect.DeepEqual(before, p.OptionalParameters) {
			t.Fatal("invalid update")
		}
	}
	if err := p.SetSAR(SAR{1, 2, 1}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before[3:], p.OptionalParameters[3:]) {
		t.Fatal("lost order or duplicate")
	}
	if s, ok, err := p.SAR(); s != (SAR{1, 2, 1}) || !ok || err != nil {
		t.Fatal(s, err)
	}
	p.RegisterOptionalParam(NewFieldUint8(TagSarMsgRefNum, 1))
	if _, ok, e := p.SAR(); !ok || e == nil {
		t.Fatal("malformed reference")
	}
}

func FuzzTypedTLV(f *testing.F) {
	for _, seed := range [][]byte{nil, {0}, {1, 2, 3}, {1, 1, 1, 0x31}, []byte("id\x00")} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 65535 {
			return
		}
		field := NewField(TagReceiptedMessageID, b)
		if s, err := field.CString(); err == nil {
			got, e := NewFieldCString(field.Tag, s)
			if e != nil || !bytes.Equal(got.Data, b) {
				t.Fatal("C string")
			}
		}
		field.Tag = TagCallbackNum
		if n, err := field.CallbackNumber(); err == nil {
			got, e := NewFieldCallbackNumber(n)
			if e != nil || !bytes.Equal(got.Data, b) {
				t.Fatal("callback")
			}
		}
		field.Tag = TagNetworkErrorCode
		if n, err := field.NetworkErrorCode(); err == nil && !bytes.Equal(NewFieldNetworkErrorCode(n).Data, b) {
			t.Fatal("network error")
		}
		field.Tag = TagMessageStateOption
		if n, err := field.MessageState(); err == nil && (!n.Valid() || !bytes.Equal(NewFieldMessageState(n).Data, b)) {
			t.Fatal("state")
		}
		if len(b) >= 4 {
			p := NewDataSM().(*DataSM)
			s := SAR{uint16(b[0])<<8 | uint16(b[1]), b[2], b[3]}
			err := p.SetSAR(s)
			got, ok, e := p.SAR()
			if (err == nil) != s.Valid() || ok != s.Valid() || e != nil || ok && got != s {
				t.Fatal("SAR")
			}
		}
	})
}
