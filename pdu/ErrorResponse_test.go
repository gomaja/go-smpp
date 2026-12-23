package pdu

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/gomaja/go-smpp/data"
)

func TestErrorResponsesRequireExplicitDiagnostics(t *testing.T) {
	for _, create := range []func() PDU{NewBindReceiverResp, NewBindTransmitterResp, NewBindTransceiverResp, NewSubmitSMResp,
		NewDataSMResp, NewDeliverSMResp, NewSubmitMultiResp, NewQuerySMResp,
		NewCancelSMResp, NewReplaceSMResp, NewEnquireLinkResp, NewUnbindResp, NewGenericNack} {
		for _, tlv := range []bool{false, true} {
			response := create()
			response.SetCommandStatus(data.ESME_RSYSERR)
			switch r := response.(type) {
			case *BindResp:
				r.CommandStatus = data.ESME_RBINDFAIL
				r.SystemID = "ignored"
			case *SubmitSMResp:
				r.MessageID = "ignored"
			}
			if tlv {
				response.RegisterOptionalParam(NewField(TagAdditionalStatusInfoText, []byte("error\x00")))
			}
			b := NewBuffer(nil)
			response.Marshal(b)
			if b.Err() != nil {
				t.Fatalf("%T marshal error: %v", response, b.Err())
			}
			if b.Len() != 16 || binary.BigEndian.Uint32(b.Bytes()[:4]) != 16 {
				t.Errorf("%T error length=%d, want 16", response, b.Len())
			}
			b.Reset()
			MarshalWithErrorTLVs(response, b)
			if b.Err() != nil {
				t.Fatal(b.Err())
			}
			parsed, err := Parse(bytes.NewReader(b.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if tlv {
				field, found := parsed.GetOptionalParam(TagAdditionalStatusInfoText)
				if !found || !bytes.Equal(field.Data, []byte("error\x00")) {
					t.Fatalf("%T lost error TLV", parsed)
				}
			}
		}
	}
}
