package pdu

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/gomaja/go-smpp/data"
)

func checkProfiles(t *testing.T, p PDU, field string, v34, v5 bool) {
	t.Helper()
	for _, tc := range []struct {
		profile ValidationProfile
		valid   bool
	}{{ValidationProfileV34, v34}, {ValidationProfileV5Compat, v5}} {
		err := ValidateWith(p, tc.profile)
		var violation *ValidationError
		if tc.valid && err != nil || !tc.valid && (!errors.As(err, &violation) || violation.Field != field) {
			t.Errorf("%T %s profile %d valid=%v, got %v", p, field, tc.profile, tc.valid, err)
		}
	}
}

func TestSemanticHeaderAndMessageType(t *testing.T) {
	s := NewSubmitSM().(*SubmitSM)
	s.CommandStatus = data.ESME_RSYSERR
	checkProfiles(t, s, "command_status", false, false)
	s.CommandStatus = 0
	for _, n := range []int32{-1, 0, 1, 0x7fffffff} {
		s.SequenceNumber = n
		checkProfiles(t, s, "sequence_number", n > 0, n > 0)
	}
	nack := NewGenericNack()
	checkProfiles(t, nack, "command_status", false, false)
	nack.SetCommandStatus(data.ESME_RINVCMDLEN)
	checkProfiles(t, nack, "sequence_number", true, true)
	d := NewDeliverSM().(*DeliverSM)
	for _, bits := range []byte{0x04, 0x20, 0x0c, 0x24, 0x3c} {
		d.EsmClass = bits | 0xc0
		valid := bits == 4 || bits == 0x20
		checkProfiles(t, d, "esm_class", valid, valid)
		s.EsmClass = bits
		checkProfiles(t, s, "esm_class", false, valid)
	}
	s.EsmClass = 2
	checkProfiles(t, s, "esm_class", false, true)
	if ValidateMaxima(s) != nil {
		t.Fatal("maxima applied semantic checks")
	}
}

func TestVersionedMessageBounds(t *testing.T) {
	s := NewSubmitSM().(*SubmitSM)
	s.Message.messageData = make([]byte, 255)
	checkProfiles(t, s, "short_message", false, true)
	m := NewSubmitMulti().(*SubmitMulti)
	m.DestAddrs.l = make([]DestinationAddress, 255)
	checkProfiles(t, m, "number_of_dests", false, true)
	for _, state := range []byte{0, 1, 8, 9, 10} {
		d := NewDeliverSM()
		d.AppendOptionalParam(NewFieldUint8(TagMessageStateOption, state))
		checkProfiles(t, d, "message_state", state >= 1 && state <= 8, state <= 9)
	}
}

func TestSemanticTLVBounds(t *testing.T) {
	for _, tc := range []struct {
		field   string
		param   Field
		v34, v5 bool
	}{
		{"user_message_reference", NewFieldUint8(TagUserMessageReference, 1), false, false},
		{"alert_on_message_delivery", NewField(TagAlertOnMessageDelivery, nil), true, true},
		{"alert_on_message_delivery", NewFieldUint8(TagAlertOnMessageDelivery, 3), false, true},
		{"alert_on_message_delivery", NewFieldUint8(TagAlertOnMessageDelivery, 4), false, false},
		{"ms_validity", NewField(TagMsValidity, []byte{4, 1, 0, 1}), false, true},
		{"ms_validity", NewField(TagMsValidity, []byte{4, 7, 0, 1}), false, false},
		{"source_subaddress", NewFieldUint8(TagSourceSubaddress, 1), false, false},
		{"additional_status_info_text", NewField(TagAdditionalStatusInfoText, []byte("no NUL")), false, false},
		{"additional_status_info_text", NewField(TagAdditionalStatusInfoText, []byte(strings.Repeat("x", 255)+"\x00")), true, true},
		{"sar_segment_seqnum", NewFieldUint8(TagSarSegmentSeqnum, 0), false, false},
		{"sar_total_segments", NewFieldUint8(TagSarTotalSegments, 0), false, false},
		{"unknown", NewField(0xfefe, []byte{1, 2}), true, true},
		{"unknown", NewField(0xfefe, make([]byte, 65535)), true, true},
		{"tlv_length", NewField(0xfefe, make([]byte, 65536)), false, false},
	} {
		s := NewSubmitSM().(*SubmitSM)
		if err := s.SetSAR(SAR{1, 2, 1}); err != nil {
			t.Fatal(err)
		}
		s.AppendOptionalParam(NewFieldUint16(TagUserMessageReference, 2))
		s.AppendOptionalParam(tc.param)
		checkProfiles(t, s, tc.field, tc.v34, tc.v5)
	}
	m := NewSubmitMulti().(*SubmitMulti)
	if err := m.DestAddrs.Add(NewDestinationAddress()); err != nil {
		t.Fatal(err)
	}
	m.AppendOptionalParam(NewField(TagDestSubaddress, []byte{0xa0, 1}))
	checkProfiles(t, m, "dest_subaddress", false, false)
}

func TestOwnedTLVValuesAndBinaryMessages(t *testing.T) {
	// SMPP v3.4 §5.2.19 and TS 23.038 §4. 0xf6 is 8-bit class 2.
	for _, coding := range []byte{0, 4, 8, 0xf6} {
		msg := []byte{2, 0x70, 0, 0x80, 0, 0xff}
		wire := udhFrame(4, msg, true)
		wire[len(wire)-len(msg)-3] = coding
		s := NewSubmitSM().(*SubmitSM)
		if err := s.Unmarshal(NewBuffer(wire)); err != nil {
			t.Fatal(err)
		}
		if s.Message.Encoding().DataCoding() != coding || coding == 0xf6 && !binaryAlphabet(s.Message.Encoding()) {
			t.Fatalf("coding %#x", coding)
		}
		s.AppendOptionalParam(NewFieldUint8(0xff01, 1))
		s.AppendOptionalParam(NewFieldUint8(0xff01, 2))
		out := NewBuffer(nil)
		s.Marshal(out)
		expected := bytes.Clone(out.Bytes())
		var decoded SubmitSM
		if err := decoded.Unmarshal(out); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		_, _ = out.Write(make([]byte, len(expected)))
		a, b := decoded.OptionalParameters[0], decoded.OptionalParameters[1]
		a.Data = append(a.Data, 9)
		if b.Data[0] != 2 {
			t.Fatal("append overwrote next TLV")
		}
		out.Reset()
		decoded.Marshal(out)
		if out.Err() != nil || !bytes.Equal(out.Bytes(), expected) {
			t.Fatalf("input reuse changed coding %#x", coding)
		}
	}
}
