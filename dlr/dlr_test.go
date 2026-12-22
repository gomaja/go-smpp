package dlr

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

const sample = "id:0000123456 sub:001 dlvrd:001 submit date:2402291213 done date:2402291214 stat:DELIVRD err:000 text:hello"

func TestAppendixB(t *testing.T) {
	r, err := Parse([]byte(sample))
	if err != nil || len(r.Diagnostics) != 0 || r.Source != SourceText || r.MessageID != "0000123456" || *r.Submitted != 1 || *r.Delivered != 1 || r.State != pdu.MessageStateDelivered || r.ErrorCode != "000" || string(r.Text) != "hello" {
		t.Fatal(r, err)
	}
	if !r.SubmitDate.Valid || r.SubmitDate.Precision != PrecisionMinutes || !r.SubmitDate.Time.Equal(time.Date(2024, 2, 29, 12, 13, 0, 0, time.UTC)) {
		t.Fatal(r.SubmitDate)
	}
	for _, strict := range []bool{false, true} {
		b, err := Format(r, FormatOptions{Strict: strict})
		if err != nil || string(b) != sample {
			t.Fatal(string(b), err)
		}
	}
	for i, s := range []string{"ENROUTE", "DELIVRD", "EXPIRED", "DELETED", "UNDELIV", "ACCEPTD", "UNKNOWN", "REJECTD"} {
		state := pdu.MessageState(i + 1)
		for _, token := range []string{strings.ToLower(s), state.String()} {
			x, err := ParseWithOptions([]byte("stat:"+token+" id:0"), ParseOptions{})
			if err != nil || x.State != state || x.RawState != token {
				t.Fatal(x, err)
			}
			out, err := Format(x, FormatOptions{})
			if err != nil || string(out) != "id:0 stat:"+s+" text:" {
				t.Fatal(string(out), err)
			}
		}
	}
}

func TestCarrierVariants(t *testing.T) {
	for _, id := range []string{"000014", "0xDEadBeef", "01234567-89ab-cdef-0123-456789abcdef", "aB_4"} {
		excerpt := "  id:no stat:FAILED err:oops text:again\r\n\xff\x00"
		b := []byte("\r\n ID : " + id + "\tSUBMIT   Date:991231235959\r\nDone\tDATE:20000229131415 STAT:Vendor_X ERR:0x00123 TeXt:" + excerpt)
		r, err := ParseWithOptions(b, ParseOptions{Century: 1900, AllowUnknownState: true})
		if err != nil || r.MessageID != id || r.Submitted != nil || r.Delivered != nil || r.State != pdu.MessageStateUnknown || r.RawState != "Vendor_X" || r.ErrorCode != "0x00123" || len(r.Diagnostics) < 3 {
			t.Fatal(r, err)
		}
		if !r.SubmitDate.Valid || r.SubmitDate.Precision != PrecisionSeconds || r.SubmitDate.Time.Year() != 1999 || r.SubmitDate.Time.Second() != 59 || !r.DoneDate.Valid || r.DoneDate.Precision != PrecisionFullYear || r.DoneDate.Time.Year() != 2000 {
			t.Fatal(r)
		}
		clear(b)
		if string(r.Text) != excerpt {
			t.Fatal("excerpt lost or aliased")
		}
		out, err := Format(r, FormatOptions{})
		if err != nil {
			t.Fatal(err)
		}
		again, err := Parse(out)
		if err != nil || again.RawState != r.RawState || again.MessageID != id || !bytes.Equal(again.Text, r.Text) || again.SubmitDate.Raw != r.SubmitDate.Raw {
			t.Fatal(again, err)
		}
	}
	r, err := Parse([]byte("id:1 sub:99999999999 dlvrd:x submit date:0000000000 done date:2302290000 stat:pending"))
	if err != nil || r.SubmitDate.Valid || r.DoneDate.Valid || r.SubmitDate.Raw != "0000000000" || r.Submitted != nil || r.Delivered != nil || len(r.Diagnostics) < 5 {
		t.Fatal(r, err)
	}
	if _, err = ParseWithOptions([]byte("id:A stat:pending"), ParseOptions{}); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatal(err)
	}
	if _, err = ParseWithOptions([]byte(sample), ParseOptions{Century: 1950}); err == nil {
		t.Fatal("bad century")
	}
	for _, s := range []string{"", "garbage", "id:12", "stat:DELIVRD", "text:id:42 stat:DELIVRD"} {
		if _, err = Parse([]byte(s)); !errors.Is(err, ErrInvalidReceipt) {
			t.Error(s, err)
		}
	}
}

func TestFormatBounds(t *testing.T) {
	r, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	over := uint32(1000)
	for i, change := range []func(*Receipt){
		func(r *Receipt) { r.MessageID = "00000000001" }, func(r *Receipt) { r.MessageID = "A1" },
		func(r *Receipt) { r.Delivered = &over }, func(r *Receipt) { r.Submitted = nil },
		func(r *Receipt) { r.ErrorCode = "0001" }, func(r *Receipt) { r.Text = make([]byte, 21) },
		func(r *Receipt) { r.SubmitDate.Raw = "240229000000" }, func(r *Receipt) { r.DoneDate.Raw = "0000000000" },
		func(r *Receipt) { r.State = pdu.MessageStateEnRoute },
	} {
		x := r
		change(&x)
		if _, err := Format(x, FormatOptions{Strict: true}); err == nil {
			t.Errorf("%d accepted", i)
		}
		if _, err := Format(x, FormatOptions{}); err != nil {
			t.Error(i, err)
		}
	}
	r.MessageID = "id stat:UNKNOWN"
	if _, err := Format(r, FormatOptions{}); err == nil {
		t.Error("allowed injected label")
	}
	r.MessageID = "1"
	r.SubmitDate.Raw = ""
	r.DoneDate.Raw = ""
	r.Text = bytes.Repeat([]byte{0xff}, 20)
	out, err := Format(r, FormatOptions{Strict: true})
	if err != nil || !strings.Contains(string(out), "submit date:2402291213 done date:2402291214") {
		t.Fatal(string(out), err)
	}
}

func TestReceiptFromPDU(t *testing.T) {
	for _, p := range []pdu.PDU{nil, (*pdu.DataSM)(nil), (*pdu.DeliverSM)(nil), pdu.NewSubmitSM()} {
		if _, err := FromPDU(p, ParseOptions{}); !errors.Is(err, ErrNotReceipt) {
			t.Fatal(err)
		}
	}
	for _, p := range []pdu.PDU{pdu.NewDeliverSM(), pdu.NewDataSM()} {
		id, err := pdu.NewFieldCString(pdu.TagReceiptedMessageID, "00A")
		if err != nil {
			t.Fatal(err)
		}
		p.AppendOptionalParam(id)
		p.AppendOptionalParam(pdu.NewFieldMessageState(pdu.MessageStateExpired))
		n := pdu.NetworkErrorCode{NetworkType: 3, ErrorCode: 0x1234}
		p.AppendOptionalParam(pdu.NewFieldNetworkErrorCode(n))
		if _, err := FromPDU(p, ParseOptions{}); !errors.Is(err, ErrNotReceipt) {
			t.Fatal("class", err)
		}
		if _, err := FromPDU(p, ParseOptions{AllowUnmarked: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := FromPDU(p, ParseOptions{AllowUnmarked: true, RequireESMClass: true}); !errors.Is(err, ErrNotReceipt) {
			t.Fatal("class override")
		}
		switch c := p.(type) {
		case *pdu.DeliverSM:
			c.EsmClass = 0x07
		case *pdu.DataSM:
			c.EsmClass = 0xa0
		}
		r, err := FromPDU(p, ParseOptions{})
		if err != nil || r.Source != SourceTLV || r.MessageID != "00A" || r.State != pdu.MessageStateExpired || r.NetworkError == nil || *r.NetworkError != n {
			t.Fatal(r, err)
		}
		if d, ok := p.(*pdu.DeliverSM); ok {
			d.Message, err = pdu.NewBinaryShortMessage([]byte(sample))
			if err != nil {
				t.Fatal(err)
			}
		} else {
			p.AppendOptionalParam(pdu.NewField(pdu.TagMessagePayload, []byte(sample)))
		}
		buf := pdu.NewBuffer(nil)
		p.Marshal(buf)
		if buf.Err() != nil {
			t.Fatal(buf.Err())
		}
		got, err := pdu.Parse(buf)
		if err != nil {
			t.Fatal(err)
		}
		for _, prefer := range []bool{true, false} {
			r, err = FromPDU(got, ParseOptions{PreferTLV: prefer})
			if err != nil || r.Source != SourceBoth || len(r.Diagnostics) != 2 || r.RawState != "DELIVRD" || r.NetworkError == nil || *r.NetworkError != n {
				t.Fatal(r, err)
			}
			if prefer && (r.MessageID != "00A" || r.State != pdu.MessageStateExpired) || !prefer && (r.MessageID != "0000123456" || r.State != pdu.MessageStateDelivered) {
				t.Error(r)
			}
		}
		for _, tag := range []pdu.Tag{pdu.TagNetworkErrorCode, pdu.TagMessageStateOption, pdu.TagReceiptedMessageID} {
			got.RegisterOptionalParam(pdu.NewField(tag, nil))
		}
		r, err = FromPDU(got, ParseOptions{PreferTLV: true})
		if err != nil || r.State != pdu.MessageStateDelivered || r.NetworkError != nil || len(r.Diagnostics) != 3 {
			t.Fatal(r, err)
		}
	}
}

func TestPDUReceiptCompleteness(t *testing.T) {
	p := pdu.NewDeliverSM().(*pdu.DeliverSM)
	p.EsmClass = 4
	p.AppendOptionalParam(pdu.NewField(pdu.TagMessagePayload, []byte("id:opaque")))
	if _, err := FromPDU(p, ParseOptions{}); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatal(err)
	}
	p.AppendOptionalParam(pdu.NewFieldMessageState(pdu.MessageStateAccepted))
	if r, err := FromPDU(p, ParseOptions{}); err != nil || r.State != pdu.MessageStateAccepted || r.MessageID != "opaque" {
		t.Fatal(r, err)
	}
	p.EsmClass = 0x24
	if _, err := FromPDU(p, ParseOptions{}); !errors.Is(err, ErrNotReceipt) {
		t.Fatal("invalid combined flags")
	}

	// PreferTLV with valid MessageStateUnknown (7) must not be rejected due to
	// an unrecognized text state token when AllowUnknownState is false.
	q := pdu.NewDeliverSM().(*pdu.DeliverSM)
	q.EsmClass = 4
	if err := q.Message.SetMessageWithEncoding("id:777 stat:CUSTOMX", data.ASCII); err != nil {
		t.Fatal(err)
	}
	q.RegisterOptionalParam(pdu.NewFieldMessageState(pdu.MessageStateUnknown))
	if r, err := FromPDU(q, ParseOptions{PreferTLV: true, AllowUnknownState: false}); err != nil || r.State != pdu.MessageStateUnknown {
		t.Fatalf("PreferTLV state=UNKNOWN failed: %+v %v", r, err)
	}

	// UCS2-encoded DeliverSM receipt should decode and parse cleanly.
	u := pdu.NewDeliverSM().(*pdu.DeliverSM)
	u.EsmClass = 4
	if err := u.Message.SetMessageWithEncoding("id:ucs2-42 sub:001 dlvrd:001 submit date:2612221430 done date:2612221431 stat:DELIVRD err:000 text:hi", data.UCS2); err != nil {
		t.Fatal(err)
	}
	if r, err := FromPDU(u, ParseOptions{}); err != nil || r.MessageID != "ucs2-42" || r.State != pdu.MessageStateDelivered || string(r.Text) != "hi" {
		t.Fatalf("UCS2 DeliverSM receipt failed: %+v %v", r, err)
	}
}
