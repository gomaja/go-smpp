package pdu

import (
	"bytes"
	"sync"
	"testing"

	"github.com/gomaja/go-smpp/data"
	"github.com/stretchr/testify/require"
)

func TestDeliverSMSplitOptions(t *testing.T) {
	d := NewDeliverSM().(*DeliverSM)
	d.EsmClass = 0x83
	d.ServiceType = "test"
	d.ProtocolID = 0x7f
	require.False(t, d.ShouldSplit())
	short, err := d.Split()
	require.NoError(t, err)
	require.Same(t, d, short[0])
	require.NoError(t, d.Message.SetUDH(UDH{NewIEConcatMessage(2, 1, 7), {ID: 0x70}}))
	input := bytes.Repeat([]byte{0xac}, 264)
	require.NoError(t, d.Message.SetLongMessageDataWithEncoding(input, data.BINARY8BIT2))
	require.True(t, d.ShouldSplit())
	for _, tag := range []Tag{TagMessagePayload, TagSarMsgRefNum, TagSarTotalSegments, TagSarSegmentSeqnum, TagMessagePayload} {
		d.AppendOptionalParam(NewField(tag, nil))
	}
	d.AppendOptionalParam(NewFieldUint8(TagUserMessageReference, 1))
	d.AppendOptionalParam(NewFieldUint8(TagUserMessageReference, 2))
	refs := &testReferences{value: 0xcafe}
	opts := SplitOptions{References: refs, ReferenceWidth: ReferenceWidth16Bit}
	parts, err := d.SplitWithOptions(opts)
	require.ErrorContains(t, err, "message_payload")
	require.Nil(t, parts)
	require.Empty(t, refs.widths)
	opts.PayloadPolicy = PayloadStrip
	parts, err = d.SplitWithOptions(opts)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	require.Equal(t, []ReferenceWidth{ReferenceWidth16Bit}, refs.widths)
	require.NotEqual(t, parts[0].SequenceNumber, parts[1].SequenceNumber)
	for i, part := range parts {
		require.NotEqual(t, d.SequenceNumber, part.SequenceNumber)
		require.Equal(t, byte(0xc3), part.EsmClass)
		require.Equal(t, d.ServiceType, part.ServiceType)
		require.Equal(t, d.ProtocolID, part.ProtocolID)
		require.Equal(t, d.OptionalParameters[5:], part.OptionalParameters)
		require.Equal(t, NewIEConcatMessage16Bit(2, byte(i+1), 0xcafe), part.Message.UDH()[0])
		require.False(t, part.ShouldSplit())
		b := NewBuffer(nil)
		part.Marshal(b)
		require.NoError(t, b.Err())
		parsed, err := Parse(b)
		require.NoError(t, err)
		require.Equal(t, part.Message.UDH(), parsed.(*DeliverSM).Message.UDH())
		require.Equal(t, part.OptionalParameters, parsed.GetOptionalParameters())
	}
	parts[0].OptionalParameters[0].Data[0] = 42
	parts[0].Message.messageData[0] = 42
	require.Equal(t, byte(1), parts[1].OptionalParameters[0].Data[0])
	require.Equal(t, byte(1), d.OptionalParameters[5].Data[0])
	require.Equal(t, byte(0xac), input[0])
	require.Equal(t, byte(0x83), d.EsmClass)
	require.Len(t, d.OptionalParameters, 7)
}

func TestDeliverSMRejectsNonUserMessages(t *testing.T) {
	for typ := byte(4); typ <= 0x3c; typ += 4 {
		d := NewDeliverSM().(*DeliverSM)
		d.EsmClass = typ | 0xc3
		for _, n := range []int{1, 300} {
			require.NoError(t, d.Message.SetLongMessageDataWithEncoding(make([]byte, n), data.BINARY8BIT1))
			parts, err := d.Split()
			require.ErrorContains(t, err, "deliver_sm")
			require.Nil(t, parts)
		}
	}
}

func TestSubmitSMSplitPayloadPolicy(t *testing.T) {
	s := NewSubmitSM().(*SubmitSM)
	require.NoError(t, s.Message.SetUDH(UDH{NewIEConcatMessage16Bit(2, 1, 7)}))
	require.NoError(t, s.Message.SetLongMessageDataWithEncoding(make([]byte, 268), data.BINARY8BIT2))
	s.AppendOptionalParam(NewField(TagMessagePayload, []byte{1}))
	s.AppendOptionalParam(NewField(TagMessagePayload, []byte{2}))
	_, err := s.Split()
	require.ErrorContains(t, err, "message_payload")
	refs := &testReferences{value: 0x1234}
	parts, err := s.SplitWithOptions(SplitOptions{PayloadPolicy: PayloadStrip, ReferenceWidth: ReferenceWidth8Bit, References: refs})
	require.NoError(t, err)
	require.Len(t, parts, 2)
	require.Equal(t, []ReferenceWidth{ReferenceWidth8Bit}, refs.widths)
	for i, part := range parts {
		require.Equal(t, UDH{NewIEConcatMessage(2, byte(i+1), 0x34)}, part.Message.UDH())
		require.Empty(t, part.OptionalParameters)
	}
	require.Len(t, s.OptionalParameters, 2)
}

func TestSegmentPlanOptions(t *testing.T) {
	var m ShortMessage
	require.NoError(t, m.SetUDH(UDH{NewIEConcatMessage(2, 1, 7), NewIEConcatMessage16Bit(9, 8, 7)}))
	require.NoError(t, m.SetLongMessageDataWithEncoding(make([]byte, 400), data.BINARY8BIT1))
	refs := &testReferences{}
	plan, err := m.PlanSegments(SplitOptions{References: refs})
	require.NoError(t, err)
	require.Equal(t, SegmentPlan{Count: 4, ReferenceWidth: ReferenceWidth16Bit, FirstCapacity: 133, ContinuationCapacity: 133}, plan)
	require.Empty(t, refs.widths)
	for _, opts := range []SplitOptions{{ReferenceWidth: 9}, {PayloadPolicy: 42}} {
		_, err := m.PlanSegments(opts)
		require.Error(t, err)
		_, err = m.SplitWithOptions(opts)
		require.Error(t, err)
	}
}

func TestUDHLengthsAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		header UDH
		size   int
	}{
		{nil, 0}, {UDH{{ID: 0x70}}, 3}, {UDH{{ID: 0x80, Data: make([]byte, 253)}}, 256},
		{UDH{{ID: 0x80, Data: make([]byte, 254)}}, -1},
	} {
		require.Equal(t, tc.size, tc.header.EncodedLen())
		n, ok := tc.header.WireUDHL()
		require.Equal(t, tc.size > 0, ok)
		if ok {
			require.Equal(t, tc.size-1, int(n))
		}
	}
	var m ShortMessage
	header := rawPortHeader()
	require.NoError(t, m.SetUDH(header))
	header[0].Data[0] = 0
	header[0] = InfoElement{ID: 0x70}
	require.Equal(t, rawPortHeader(), m.UDH())
}

func TestIgnoredUDHSplitAndRecovery(t *testing.T) {
	for _, h := range [][]byte{{0}, {3, 0x80, 2, 1}} {
		var m ShortMessage
		wire := append([]byte{4, 0, 255}, h...)
		wire = append(wire, bytes.Repeat([]byte{42}, 255-len(h))...)
		require.NoError(t, m.Unmarshal(NewBuffer(wire), true))
		_, err := m.Split()
		require.ErrorContains(t, err, "SetUDH")
		_, err = m.PlanSegments(SplitOptions{})
		require.ErrorContains(t, err, "ignored UDH")
		buf := NewBuffer(nil)
		require.NoError(t, m.Marshal(buf))
		require.Equal(t, wire, buf.Bytes())
		require.NoError(t, m.SetUDH(nil))
		parts, err := m.Split()
		require.NoError(t, err)
		require.Len(t, parts, 2)
	}
}

func TestConcurrentMarshalDerivesUDHI(t *testing.T) {
	submit := NewSubmitSM().(*SubmitSM)
	deliver := NewDeliverSM().(*DeliverSM)
	multi := NewSubmitMulti().(*SubmitMulti)
	for _, tc := range []struct {
		pd      PDU
		message *ShortMessage
		class   *byte
		offset  int
	}{
		{submit, &submit.Message, &submit.EsmClass, 23},
		{deliver, &deliver.Message, &deliver.EsmClass, 23},
		{multi, &multi.Message, &multi.EsmClass, 21},
	} {
		*tc.class = 0x81
		for _, header := range [][]byte{{2, 0x70, 0}, {3, 0x25, 1, 1}, {0}, {3, 0x80, 2, 1}} {
			wire := append([]byte{4, 0, byte(len(header) + 1)}, header...)
			require.NoError(t, tc.message.Unmarshal(NewBuffer(append(wire, 42)), true))
			var workers sync.WaitGroup
			for range 16 {
				workers.Go(func() {
					buf := NewBuffer(nil)
					tc.pd.Marshal(buf)
					if buf.Err() != nil || buf.Len() <= tc.offset || buf.Bytes()[tc.offset] != 0xc1 {
						t.Errorf("%T failed UDHI derivation: %x %v", tc.pd, buf.Bytes(), buf.Err())
					}
				})
			}
			workers.Wait()
			require.Equal(t, byte(0x81), *tc.class)
			require.Zero(t, tc.pd.GetHeader().CommandLength)
			require.NoError(t, tc.message.SetUDH(nil))
			buf := NewBuffer(nil)
			tc.pd.Marshal(buf)
			require.NoError(t, buf.Err())
			require.Equal(t, byte(0x81), buf.Bytes()[tc.offset])
		}
	}
}

func TestFittingPayloadPolicy(t *testing.T) {
	s := NewSubmitSM().(*SubmitSM)
	s.RegisterOptionalParam(NewField(TagMessagePayload, []byte("only")))
	unchanged, err := s.Split()
	require.NoError(t, err)
	require.Same(t, s, unchanged[0])
	require.NoError(t, s.Message.SetMessageWithEncoding("short", data.ASCII))
	_, err = s.Split()
	require.ErrorContains(t, err, "message_payload")
	parts, err := s.SplitWithOptions(SplitOptions{PayloadPolicy: PayloadStrip})
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.NotSame(t, s, parts[0])
	require.Zero(t, parts[0].EsmClass)
	require.Empty(t, parts[0].OptionalParameters)
	require.Len(t, s.OptionalParameters, 1)
	parts[0].Message.messageData[0] = 'x'
	require.Equal(t, "short", string(s.Message.messageData))
}
