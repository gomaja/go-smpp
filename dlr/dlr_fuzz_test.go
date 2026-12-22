package dlr

import (
	"bytes"
	"testing"

	"github.com/gomaja/go-smpp/pdu"
)

func FuzzParseReceipt(f *testing.F) {
	for _, s := range []string{sample, "", "id:0 stat:X text:id:3 stat:other\x00", "Id:A\r\nstat:DELIVRD", "id:ab sub:2 submit date:0000000000 stat:UNKNOWN"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := Parse(b)
		if err != nil {
			return
		}
		if !r.State.Valid() || r.MessageID == "" || r.Source != SourceText {
			t.Fatal("incomplete receipt")
		}
		out, err := Format(r, FormatOptions{})
		if err != nil {
			return
		}
		again, err := Parse(out)
		if err != nil || again.MessageID != r.MessageID || again.State != r.State || !bytes.Equal(again.Text, r.Text) {
			t.Fatal("receipt round trip")
		}
	})
}

func FuzzReceiptFromPDU(f *testing.F) {
	f.Add(byte(4), []byte(sample), []byte("001\x00"), []byte{2}, []byte{3, 4, 5})
	f.Add(byte(0x20), []byte{}, []byte("AB\x00"), []byte{8}, []byte{})
	f.Fuzz(func(t *testing.T, class byte, body, id, state, network []byte) {
		for _, p := range []pdu.PDU{pdu.NewDeliverSM(), pdu.NewDataSM()} {
			switch c := p.(type) {
			case *pdu.DeliverSM:
				c.EsmClass = class
				m, err := pdu.NewBinaryShortMessage(body)
				if err != nil {
					continue
				}
				c.Message = m
			case *pdu.DataSM:
				c.EsmClass = class
				c.AppendOptionalParam(pdu.NewField(pdu.TagMessagePayload, body))
			}
			p.AppendOptionalParam(pdu.NewField(pdu.TagReceiptedMessageID, id))
			p.AppendOptionalParam(pdu.NewField(pdu.TagMessageStateOption, state))
			p.AppendOptionalParam(pdu.NewField(pdu.TagNetworkErrorCode, network))
			r, err := FromPDU(p, ParseOptions{PreferTLV: true})
			if err == nil && (!r.State.Valid() || r.MessageID == "" || class&0x3c != 4 && class&0x3c != 0x20) {
				t.Fatal("invalid result")
			}
		}
	})
}
