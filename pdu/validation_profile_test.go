package pdu

import (
	"bytes"
	"errors"
	"testing"
)

func TestValidationProfiles(t *testing.T) {
	for _, p := range []PDU{nil, (*DeliverSM)(nil)} {
		for _, profile := range []ValidationProfile{ValidationProfileMaxima, ValidationProfileV34, ValidationProfileV5Compat} {
			if !errors.Is(ValidateWith(p, profile), ErrInvalidPDU) {
				t.Fatal("nil accepted")
			}
		}
	}
	if ValidateWith(NewSubmitSM(), 99) == nil {
		t.Fatal("invalid profile")
	}
	check := func(p PDU, maxima, v34, v5 bool) {
		t.Helper()
		for i, err := range []error{ValidateMaxima(p), Validate(p), ValidateWith(p, ValidationProfileV5Compat)} {
			want := []bool{maxima, v34, v5}[i]
			if (err == nil) != want {
				t.Fatalf("%T profile %d want valid=%v, got %v", p, i, want, err)
			}
			if err != nil {
				var field *ValidationError
				if !errors.As(err, &field) {
					t.Fatal("missing validation error")
				}
			}
		}
	}
	check(NewSubmitMulti(), true, false, false)
	check(&BindRequest{Password: NewSecret("a\x00b")}, true, false, false)
	check(&Outbind{SystemID: "a\x00b"}, true, false, false)
	check(&DataSM{DestAddr: Address{address: "a\x00"}}, true, false, false)
	check(&QuerySMResp{FinalDate: "000000000000000R"}, true, false, false)
	check(&QuerySMResp{FinalDate: "240229120000000+"}, true, true, true)
	check(&ReplaceSM{ScheduleDeliveryTime: "240230120000000+"}, true, false, false)
	check(&SubmitSM{ValidityPeriod: "bad"}, true, false, false)
	check(&DeliverSM{ValidityPeriod: "000000000000001R"}, false, false, false)
	check(&DeliverSM{ScheduleDeliveryTime: "240229120000000+"}, false, false, true)
	s := NewSubmitSM().(*SubmitSM)
	s.Message.udHeader = UDH{{Data: make([]byte, 254)}}
	check(s, false, false, false)
	s.Message = ShortMessage{ignoredUDH: []byte{1, 1}}
	check(s, true, false, false)
	s.Message = ShortMessage{messageData: []byte("x")}
	s.AppendOptionalParam(NewField(TagMessagePayload, nil))
	check(s, true, false, false)
	s.Message = ShortMessage{}
	check(s, true, true, true)
	s.AppendOptionalParam(NewFieldUint8(TagCongestionState, 100))
	check(s, true, true, true)
	s.RegisterOptionalParam(NewFieldUint8(TagCongestionState, 101))
	check(s, true, true, false)
	s.RegisterOptionalParam(NewField(TagCongestionState, nil))
	check(s, true, true, false)
	s.ClearOptionalParameters()
	s.AppendOptionalParam(NewFieldUint16(TagSarMsgRefNum, 0))
	check(s, true, false, false)
	if err := s.SetSAR(SAR{1, 1, 1}); err != nil {
		t.Fatal(err)
	}
	check(s, true, true, true)
	s.RegisterOptionalParam(NewFieldUint8(TagSarSegmentSeqnum, 2))
	check(s, true, false, false)
	s.ClearOptionalParameters()
	for _, bad := range []Field{
		NewFieldUint8(TagMessageStateOption, 0), NewFieldUint8(TagMessageStateOption, 9),
		NewField(TagReceiptedMessageID, []byte("missing terminator")), NewField(TagCallbackNum, []byte{2, 1, 1, 1}),
	} {
		s.OptionalParameters = []Field{bad}
		check(s, true, false, false)
	}
	for _, tc := range []struct {
		tag  Tag
		size int
	}{{TagSourcePort, 2}, {TagDestinationPort, 2}, {TagSarMsgRefNum, 2}, {TagSarTotalSegments, 1}, {TagSarSegmentSeqnum, 1}, {TagScInterfaceVersion, 1}, {TagNetworkErrorCode, 3}, {TagMessageStateOption, 1}, {TagUssdServiceOp, 1}, {TagQosTimeToLive, 4}} {
		s.ClearOptionalParameters()
		if err := s.SetSAR(SAR{1, 1, 1}); err != nil {
			t.Fatal(err)
		}
		s.AppendOptionalParam(NewField(tc.tag, bytes.Repeat([]byte{1}, tc.size)))
		check(s, true, true, true)
		for _, n := range []int{tc.size - 1, tc.size + 1} {
			s.AppendOptionalParam(NewField(tc.tag, make([]byte, n)))
			check(s, true, false, false)
			s.OptionalParameters = s.OptionalParameters[:len(s.OptionalParameters)-1]
		}
	}
}

func TestValidationLeavesTransitFrameIntact(t *testing.T) {
	p := NewDeliverSM().(*DeliverSM)
	p.ValidityPeriod = "bad"
	p.Message.messageData = []byte("forward me")
	p.AppendOptionalParam(NewFieldUint8(TagMessageStateOption, 99))
	p.AppendOptionalParam(NewField(TagMessagePayload, nil))
	p.AppendOptionalParam(NewFieldUint8(0xff01, 3))
	p.AppendOptionalParam(NewField(TagMessageStateOption, nil))
	b := NewBuffer(nil)
	p.Marshal(b)
	if b.Err() != nil {
		t.Fatal(b.Err())
	}
	got, err := Parse(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if Validate(got) == nil {
		t.Fatal("accepted invalid fields")
	}
	round := NewBuffer(nil)
	got.Marshal(round)
	if round.Err() != nil || !bytes.Equal(round.Bytes(), b.Bytes()) {
		t.Fatal("wire changed")
	}
}
