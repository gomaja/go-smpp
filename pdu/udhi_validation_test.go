package pdu

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gomaja/go-smpp/data"
	"github.com/stretchr/testify/require"
)

func TestDeclaredUDHValidation(t *testing.T) {
	a, b, c := NewSubmitSM().(*SubmitSM), NewDeliverSM().(*DeliverSM), NewSubmitMulti().(*SubmitMulti)
	require.NoError(t, c.DestAddrs.Add(NewDestinationAddress()))
	for _, tc := range []struct {
		p   PDU
		msg *ShortMessage
		esm *byte
	}{{a, &a.Message, &a.EsmClass}, {b, &b.Message, &b.EsmClass}, {c, &c.Message, &c.EsmClass}} {
		require.NoError(t, tc.msg.SetMessageDataWithEncoding([]byte{5, 0}, data.GSM7BIT))
		require.NoError(t, Validate(tc.p))
		*tc.esm = data.SM_UDH_GSM
		require.NoError(t, ValidateMaxima(tc.p))
		for _, profile := range []ValidationProfile{ValidationProfileV34, ValidationProfileV5Compat} {
			require.ErrorContains(t, ValidateWith(tc.p, profile), "declared UDH")
		}
		buf := NewBuffer([]byte("prefix"))
		tc.p.Marshal(buf)
		require.ErrorContains(t, buf.Err(), "declared UDH")
		require.Equal(t, "prefix", buf.String())
		require.NoError(t, tc.msg.SetMessageDataWithEncoding([]byte{5, 0, 3, 1, 2, 1}, data.GSM7BIT))
		require.NoError(t, Validate(tc.p))
		buf.Reset()
		tc.p.Marshal(buf)
		require.NoError(t, buf.Err())
	}
}

func TestRawShortMessageUDHInformationElements(t *testing.T) {
	p := NewSubmitSM().(*SubmitSM)
	// The second IE claims two bytes, but only one is inside UDHL.
	raw := []byte{6, 0x80, 1, 'A', 0x81, 2, 'B', 'C'}
	require.NoError(t, p.Message.SetMessageDataWithEncoding(raw, data.GSM7BIT))
	require.NoError(t, Validate(p))
	p.EsmClass = data.SM_UDH_GSM
	require.NoError(t, ValidateMaxima(p))
	for _, profile := range []ValidationProfile{ValidationProfileV34, ValidationProfileV5Compat} {
		var e *ValidationError
		require.ErrorAs(t, ValidateWith(p, profile), &e)
		require.Equal(t, "short_message", e.Field)
		require.Equal(t, data.ESME_RINVMSGLEN, e.Status)
		require.ErrorContains(t, e, "malformed user data header")
	}
}

func TestUDHIExcludesPortsAndSAR(t *testing.T) {
	for _, fields := range [][]Field{
		{NewFieldUint16(TagSourcePort, 1)},
		{NewFieldUint16(TagDestinationPort, 2)},
		{NewFieldUint16(TagSarMsgRefNum, 3), NewField(TagSarTotalSegments, []byte{2}), NewField(TagSarSegmentSeqnum, []byte{1})},
	} {
		submit := NewSubmitSM().(*SubmitSM)
		deliver := NewDeliverSM().(*DeliverSM)
		multi := NewSubmitMulti().(*SubmitMulti)
		require.NoError(t, multi.DestAddrs.Add(NewDestinationAddress()))
		d := NewDataSM().(*DataSM)
		for _, p := range []PDU{submit, deliver, multi, d} {
			for _, f := range fields {
				p.AppendOptionalParam(f)
			}
			require.NoError(t, Validate(p))
		}
		require.NoError(t, submit.Message.SetUDH(UDH{NewIEConcatMessage(2, 1, 3)}))
		deliver.EsmClass, multi.EsmClass, d.EsmClass = data.SM_UDH_GSM, data.SM_UDH_GSM, data.SM_UDH_GSM
		for _, p := range []PDU{submit, deliver, multi, d} {
			require.NoError(t, ValidateMaxima(p))
			for _, profile := range []ValidationProfile{ValidationProfileV34, ValidationProfileV5Compat} {
				var e *ValidationError
				require.ErrorAs(t, ValidateWith(p, profile), &e)
				require.Equal(t, data.ESME_ROPTPARNOTALLWD, e.Status)
			}
		}
	}
}

func TestDeclaredPayloadUDH(t *testing.T) {
	a, b, c, d := NewSubmitSM().(*SubmitSM), NewDeliverSM().(*DeliverSM), NewSubmitMulti().(*SubmitMulti), NewDataSM().(*DataSM)
	require.NoError(t, c.DestAddrs.Add(NewDestinationAddress()))
	for _, tc := range []struct {
		p   PDU
		esm *byte
	}{{a, &a.EsmClass}, {b, &b.EsmClass}, {c, &c.EsmClass}, {d, &d.EsmClass}} {
		tc.p.AppendOptionalParam(NewField(TagMessagePayload, []byte{5, 0, 3, 1, 2, 1}))
		tc.p.AppendOptionalParam(NewField(TagMessagePayload, []byte{5, 0}))
		require.NoError(t, Validate(tc.p))
		*tc.esm = data.SM_UDH_GSM
		require.NoError(t, ValidateMaxima(tc.p))
		for _, profile := range []ValidationProfile{ValidationProfileV34, ValidationProfileV5Compat} {
			var e *ValidationError
			require.ErrorAs(t, ValidateWith(tc.p, profile), &e)
			require.Equal(t, "message_payload", e.Field)
			require.Equal(t, data.ESME_RINVMSGLEN, e.Status)
			require.ErrorContains(t, e, "declared UDH")
		}
		tc.p.ClearOptionalParameters()
		tc.p.AppendOptionalParam(NewField(TagMessagePayload, []byte{5, 0, 3, 1, 2, 1}))
		require.NoError(t, Validate(tc.p))
	}
}

func TestPayloadUDHInformationElements(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload []byte
		valid   bool
	}{
		{"truncated data", []byte{0x03, 0x80, 0x02, 0x41}, false},
		{"missing length", []byte{1, 0x80}, false},
		{"second IE crosses UDHL", []byte{6, 0x80, 1, 'A', 0x81, 2, 'B', 'C'}, false},
		{"two IEs and text", []byte{6, 0x80, 1, 'A', 0x81, 1, 'B', 'C'}, true},
		{"empty header", []byte{0, 'A'}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewDataSM().(*DataSM)
			p.AppendOptionalParam(NewField(TagMessagePayload, []byte{3, 0x80, 1, 'A'}))
			p.AppendOptionalParam(NewField(TagMessagePayload, tc.payload))
			require.NoError(t, Validate(p))
			p.EsmClass = data.SM_UDH_GSM
			require.NoError(t, ValidateMaxima(p))
			for _, profile := range []ValidationProfile{ValidationProfileV34, ValidationProfileV5Compat} {
				err := ValidateWith(p, profile)
				if tc.valid {
					require.NoError(t, err)
					continue
				}
				var e *ValidationError
				require.ErrorAs(t, err, &e)
				require.Equal(t, "message_payload", e.Field)
				require.Equal(t, data.ESME_RINVMSGLEN, e.Status)
			}
		})
	}
}

func TestSplitPortAddressing(t *testing.T) {
	src, dst := NewFieldUint16(TagSourcePort, 0x158b), NewFieldUint16(TagDestinationPort, 0x158a)
	for _, tc := range []struct {
		fields []Field
		want   []byte
	}{
		{[]Field{dst}, []byte{5, 4, 0x15, 0x8a, 0, 0}},
		{[]Field{src}, []byte{5, 4, 0, 0, 0x15, 0x8b}},
		{[]Field{src, dst}, []byte{5, 4, 0x15, 0x8a, 0x15, 0x8b}},
	} {
		a, b := NewSubmitSM().(*SubmitSM), NewDeliverSM().(*DeliverSM)
		for _, f := range tc.fields {
			a.AppendOptionalParam(f)
			b.AppendOptionalParam(f)
		}
		require.NoError(t, a.Message.SetLongMessageWithEnc(strings.Repeat("x", 160), data.GSM7BIT))
		one, err := a.Split()
		require.NoError(t, err)
		require.Same(t, a, one[0])
		require.Equal(t, tc.fields, a.GetOptionalParameters())
		for _, n := range []int{161, 292, 293} {
			input := strings.Repeat("x", n)
			require.NoError(t, a.Message.SetLongMessageWithEnc(input, data.GSM7BIT))
			b.Message = a.Message
			submit, err := a.Split()
			require.NoError(t, err)
			deliver, err := b.Split()
			require.NoError(t, err)
			count := (n + 145) / 146
			require.Len(t, submit, count)
			require.Len(t, deliver, count)
			for i := range count {
				for _, part := range []PDU{submit[i], deliver[i]} {
					require.Empty(t, part.GetOptionalParameters())
					require.NoError(t, Validate(part))
					require.NoError(t, ValidateWith(part, ValidationProfileV5Compat))
					buf := NewBuffer(nil)
					part.Marshal(buf)
					require.NoError(t, buf.Err())
					parsed, err := Parse(bytes.NewReader(buf.Bytes()))
					require.NoError(t, err)
					var msg ShortMessage
					var esm byte
					switch v := parsed.(type) {
					case *SubmitSM:
						msg, esm = v.Message, v.EsmClass
					case *DeliverSM:
						msg, esm = v.Message, v.EsmClass
					}
					require.NotZero(t, esm&data.SM_UDH_GSM)
					header, err := msg.UDH().MarshalBinary()
					require.NoError(t, err)
					require.Len(t, header, 12)
					require.Equal(t, tc.want, header[6:])
					require.Equal(t, []byte{byte(count), byte(i + 1)}, header[4:6])
					got, err := msg.GetMessage()
					require.NoError(t, err)
					require.Equal(t, input[i*146:min(n, (i+1)*146)], got)
				}
			}
			require.Empty(t, a.Message.UDH())
			require.Equal(t, tc.fields, a.GetOptionalParameters())
			require.Equal(t, tc.fields, b.GetOptionalParameters())
		}
	}
}

func TestSplitPortWithStagedPayload(t *testing.T) {
	for _, enc := range []data.Encoding{data.GSM7BIT, data.GSM7BITPACKED, data.UCS2} {
		p := NewSubmitSM().(*SubmitSM)
		extra := InfoElement{ID: 0x80, Data: []byte{7}}
		require.NoError(t, p.Message.SetUDH(UDH{extra}))
		input := strings.Repeat("abc", 180)
		require.NoError(t, p.Message.SetLongMessageWithEnc(input, enc))
		p.AppendOptionalParam(NewFieldUint16(TagDestinationPort, 5514))
		p.AppendOptionalParam(NewField(TagMessagePayload, []byte("original")))
		p.AppendOptionalParam(NewFieldUint16(TagSarMsgRefNum, 1))
		keep := NewField(Tag(0x1400), []byte{1})
		p.AppendOptionalParam(keep)
		refs := &testReferences{value: 0xabcd}
		parts, err := p.SplitWithOptions(SplitOptions{PayloadPolicy: PayloadStrip, ReferenceWidth: ReferenceWidth16Bit, References: refs})
		require.NoError(t, err)
		require.Equal(t, []ReferenceWidth{ReferenceWidth16Bit}, refs.widths)
		var joined strings.Builder
		for _, part := range parts {
			require.NoError(t, Validate(part))
			require.Equal(t, []Field{keep}, part.GetOptionalParameters())
			h := part.Message.UDH()
			require.Len(t, h, 3)
			require.Equal(t, extra, h[1])
			require.Equal(t, InfoElement{ID: 5, Data: []byte{0x15, 0x8a, 0, 0}}, h[2])
			require.False(t, part.Message.ShouldSplit())
			text, err := part.Message.GetMessage()
			require.NoError(t, err)
			joined.WriteString(text)
		}
		require.Equal(t, input, joined.String())
		require.Len(t, p.GetOptionalParameters(), 4)
		require.Equal(t, UDH{extra}, p.Message.UDH())
	}
}

func TestSplitRejectsPortConflicts(t *testing.T) {
	for _, header := range []UDH{rawPortHeader(), {{ID: 4, Data: []byte{1, 2}}}} {
		p := NewSubmitSM().(*SubmitSM)
		require.NoError(t, p.Message.SetUDH(header))
		p.AppendOptionalParam(NewFieldUint16(TagDestinationPort, 5514))
		refs := &testReferences{}
		for _, n := range []int{1, 161} {
			require.NoError(t, p.Message.SetLongMessageWithEnc(strings.Repeat("a", n), data.GSM7BIT))
			_, err := p.SplitWithOptions(SplitOptions{References: refs})
			require.Error(t, err)
			require.Empty(t, refs.widths)
		}
	}
	p := NewSubmitSM().(*SubmitSM)
	p.EsmClass = data.SM_UDH_GSM
	p.AppendOptionalParam(NewFieldUint16(TagSourcePort, 12))
	_, err := p.Split()
	require.Error(t, err)
	p.EsmClass = 0
	require.NoError(t, p.Message.SetLongMessageWithEnc(strings.Repeat("x", 161), data.GSM7BIT))
	p.AppendOptionalParam(NewFieldUint16(TagSourcePort, 13))
	_, err = p.Split()
	require.Error(t, err)
	p.ClearOptionalParameters()
	p.AppendOptionalParam(NewField(TagDestinationPort, []byte{1}))
	_, err = p.Split()
	require.Error(t, err)
}

func TestSplitFittingPayloadStripPreservesPort(t *testing.T) {
	p := NewSubmitSM().(*SubmitSM)
	require.NoError(t, p.Message.SetLongMessageWithEnc("short", data.GSM7BIT))
	port := NewFieldUint16(TagDestinationPort, 5514)
	p.AppendOptionalParam(port)
	p.AppendOptionalParam(NewField(TagMessagePayload, []byte("original")))
	parts, err := p.SplitWithOptions(SplitOptions{PayloadPolicy: PayloadStrip})
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.Equal(t, []Field{port}, parts[0].GetOptionalParameters())
	require.Empty(t, parts[0].Message.UDH())
	require.NoError(t, Validate(parts[0]))
	require.Len(t, p.GetOptionalParameters(), 2)
}

func TestPortSegmentationLimit(t *testing.T) {
	// TS 23.040 §§9.2.3.24.1, 9.2.3.24.4. The extra IE can push
	// a message that fits a header-free plan beyond 255 parts.
	p := NewSubmitSM().(*SubmitSM)
	p.AppendOptionalParam(NewFieldUint16(TagDestinationPort, 5514))
	refs := &testReferences{}
	opts := SplitOptions{References: refs}
	const limit = 146 * 255
	require.NoError(t, p.Message.SetLongMessageWithEnc(strings.Repeat("x", limit+1), data.GSM7BIT))
	plan, err := p.Message.PlanSegments(opts)
	require.NoError(t, err)
	require.Less(t, plan.Count, 255)
	_, err = p.SplitWithOptions(opts)
	require.ErrorContains(t, err, "maximum is 255")
	require.Empty(t, refs.widths)
	require.NoError(t, p.Message.SetLongMessageWithEnc(strings.Repeat("x", limit), data.GSM7BIT))
	parts, err := p.SplitWithOptions(opts)
	require.NoError(t, err)
	require.Len(t, parts, 255)
	require.Len(t, refs.widths, 1)
}
