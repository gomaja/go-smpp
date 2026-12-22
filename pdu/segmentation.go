package pdu

import (
	"bytes"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-sms/encoding/gsm7"
	"github.com/gomaja/go-sms/encoding/tpdu"
)

var defaultReference atomic.Uint32

// ReferenceWidth selects the concatenation IE (TS 23.040 §§9.2.3.24.1, 9.2.3.24.8).
type ReferenceWidth uint8

const (
	// ReferenceWidthAuto uses the last staged concatenation IE, defaulting to eight bits.
	ReferenceWidthAuto  ReferenceWidth = 0
	ReferenceWidth8Bit  ReferenceWidth = 8
	ReferenceWidth16Bit ReferenceWidth = 16
)

// ReferenceAllocator supplies one reference per rebuilt message. Only the low
// octet is used for eight-bit references. Shared allocators must be concurrency safe.
type ReferenceAllocator interface {
	Next(width ReferenceWidth) uint16
}

// PayloadPolicy controls message_payload TLVs when generating short_message PDUs.
type PayloadPolicy uint8

const (
	PayloadReject PayloadPolicy = iota
	PayloadStrip
)

// SplitOptions defaults to automatic width, a process-wide atomic reference
// counter and rejection of conflicting message_payload TLVs.
type SplitOptions struct {
	ReferenceWidth ReferenceWidth
	References     ReferenceAllocator
	PayloadPolicy  PayloadPolicy
}

// SegmentPlan reports the exact part count and budgets in septets for GSM7
// (including packed GSM7), octets otherwise. A fitting message needs no new
// reference and has zero continuation capacity.
type SegmentPlan struct {
	Count                int
	ReferenceWidth       ReferenceWidth
	FirstCapacity        int
	ContinuationCapacity int
}

// ShouldSplit is a fit check. PlanSegments also checks whether splitting is possible.
func (c *ShortMessage) ShouldSplit() bool {
	return len(c.messageData) > c.payloadLimit()
}

// PlanSegments performs the same boundary checks as SplitWithOptions without
// changing the message or drawing a reference.
func (c *ShortMessage) PlanSegments(opts SplitOptions) (SegmentPlan, error) {
	prepared, err := c.prepareSegments(opts, c.udHeader)
	if err != nil {
		return SegmentPlan{}, err
	}
	return SegmentPlan{
		Count:                len(prepared.chunks),
		ReferenceWidth:       prepared.width,
		FirstCapacity:        prepared.first.limit,
		ContinuationCapacity: prepared.next.limit,
	}, nil
}

// Split uses the default SplitOptions.
func (c *ShortMessage) Split() ([]*ShortMessage, error) {
	return c.SplitWithOptions(SplitOptions{})
}

// SplitWithOptions resolves a fitting message's nil encoding in place.
// Rebuilding leaves the source unchanged, even if replacing multiple staged
// concatenation IEs reduces the result to one part.
func (c *ShortMessage) SplitWithOptions(opts SplitOptions) ([]*ShortMessage, error) {
	return c.splitWithHeader(opts, c.udHeader)
}

// Keep the source header for decoding packed data. Only the output
// layouts use the additional IEs when computing capacity and fill bits.
func (c *ShortMessage) splitWithHeader(opts SplitOptions, staged UDH) ([]*ShortMessage, error) {
	p, err := c.prepareSegments(opts, staged)
	if err != nil {
		return nil, err
	}
	if p.width == ReferenceWidthAuto {
		c.messageData, c.enc = p.chunks[0], p.enc
		return []*ShortMessage{c}, nil
	}
	var reference uint16
	if opts.References == nil {
		reference = uint16(defaultReference.Add(1))
	} else {
		reference = opts.References.Next(p.width)
	}
	parts := make([]*ShortMessage, len(p.chunks))
	for i, chunk := range p.chunks {
		header := p.layout(i).header.clone()
		header[0] = p.width.concat(byte(len(parts)), byte(i+1), reference)
		part := &ShortMessage{enc: p.enc, SmDefaultMsgID: c.SmDefaultMsgID, messageData: chunk, udHeader: header}
		if p.text != nil {
			part.message = p.text[i]
		}
		parts[i] = part
	}
	return parts, nil
}

func (width ReferenceWidth) concat(total, seq byte, reference uint16) InfoElement {
	if width == ReferenceWidth16Bit {
		return NewIEConcatMessage16Bit(total, seq, reference)
	}
	return NewIEConcatMessage(total, seq, byte(reference))
}

type preparedSegments struct {
	enc         data.Encoding
	width       ReferenceWidth
	first, next segmentLayout
	chunks      [][]byte
	text        []string
}

type segmentLayout struct {
	header              UDH
	limit, octets, fill int
}

func (p *preparedSegments) layout(i int) segmentLayout {
	if i == 0 {
		return p.first
	}
	return p.next
}

func newLayout(header UDH, alpha tpdu.Alphabet) (segmentLayout, error) {
	n := header.EncodedLen()
	limit, err := tpdu.UserDataCapacity(alpha, n)
	if err != nil || limit <= 0 {
		return segmentLayout{}, ErrUDHTooLong
	}
	octets, _ := tpdu.UserDataCapacity(tpdu.Alpha8Bit, n)
	return segmentLayout{header: header, limit: limit, octets: octets, fill: packedFillBits(n)}, nil
}

// TS 23.040 §9.2.3.24.7 and TS 31.115 §§4.1–4.5: put concatenation first,
// preserve staged IE order, and omit all Toolkit IEs on continuations.
func (p *preparedSegments) layouts(staged UDH, width ReferenceWidth, alpha tpdu.Alphabet) error {
	p.width = ReferenceWidth8Bit
	first, next := UDH{{}}, UDH{{}}
	for _, ie := range staged {
		switch ie.ID {
		case data.UDH_CONCAT_MSG_8_BIT_REF:
			p.width = ReferenceWidth8Bit
		case data.UDH_CONCAT_MSG_16_BIT_REF:
			p.width = ReferenceWidth16Bit
		default:
			first = append(first, ie)
			if !tpdu.IsToolkitSecurityHeader(ie.ID) {
				next = append(next, ie)
			}
		}
	}
	if width != ReferenceWidthAuto {
		p.width = width
	}
	first[0] = p.width.concat(1, 1, 0)
	next[0] = first[0]
	var err error
	p.first, err = newLayout(first, alpha)
	if err != nil {
		return err
	}
	p.next, err = newLayout(next, alpha)
	return err
}

func segmentationAlphabet(enc data.Encoding) tpdu.Alphabet {
	if _, gsm := gsm7Options(enc); gsm {
		return tpdu.Alpha7Bit
	}
	codec := baseCodec(enc)
	if codec == data.UCS2 || codec == data.UCS2Strict {
		return tpdu.AlphaUCS2
	}
	return tpdu.Alpha8Bit
}

func (c *ShortMessage) prepareSegments(opts SplitOptions, staged UDH) (preparedSegments, error) {
	var p preparedSegments
	if c.ignoredUDH != nil {
		return p, fmt.Errorf("clear or replace the ignored UDH with SetUDH before splitting")
	}
	if opts.ReferenceWidth != ReferenceWidthAuto && opts.ReferenceWidth != ReferenceWidth8Bit && opts.ReferenceWidth != ReferenceWidth16Bit {
		return p, fmt.Errorf("invalid reference width %d", opts.ReferenceWidth)
	}
	if opts.PayloadPolicy > PayloadStrip {
		return p, fmt.Errorf("invalid payload policy %d", opts.PayloadPolicy)
	}
	p.enc = c.enc
	if p.enc == nil {
		p.enc = data.DefaultGSM7()
	}
	payload := c.messageData
	var err error
	if payload == nil && c.message != "" {
		payload, err = encodeTextWithUDH(c.message, p.enc, c.udHeader)
		if err != nil {
			return p, err
		}
	}
	if c.headerLength() < 0 {
		return p, ErrUDHTooLong
	}
	alpha := segmentationAlphabet(p.enc)
	if limit := c.payloadLimit(); len(payload) <= limit {
		p.first.limit = limit
		if packedGSMAlphabet(p.enc) {
			p.first.limit, _ = tpdu.UserDataCapacity(alpha, c.headerLength())
		}
		p.chunks = [][]byte{payload}
		return p, nil
	}
	if err := p.layouts(staged, opts.ReferenceWidth, alpha); err != nil {
		return p, err
	}
	if err := p.splitPayload(c, payload, alpha); err != nil {
		return p, err
	}
	// TS 23.040 §§9.2.3.24.1, 9.2.3.24.8: total and sequence are 1..255.
	if len(p.chunks) > 255 {
		return p, fmt.Errorf("message requires %d segments, maximum is 255", len(p.chunks))
	}
	if len(p.chunks) == 0 {
		return p, fmt.Errorf("splitter returned no segments")
	}
	return p, nil
}

func (p *preparedSegments) splitPayload(c *ShortMessage, payload []byte, alpha tpdu.Alphabet) error {
	if packedGSMAlphabet(p.enc) {
		return p.splitPacked(c, payload)
	}
	var err error
	switch {
	case binaryAlphabet(p.enc):
		p.chunks, err = splitEncoded(bytes.Clone(payload), alpha, p.first.limit, p.next.limit)
	case alpha == tpdu.Alpha7Bit && c.udHeader.hasNationalLanguage():
		// Received language tables may differ from the sender's codec. Preserve
		// raw septets and their escape sequences (TS 23.038 §6.2.1.1).
		if endsWithGSMEscape(payload) {
			return fmt.Errorf("split limit cannot fit a GSM character")
		}
		p.chunks, err = splitEncoded(bytes.Clone(payload), alpha, p.first.limit, p.next.limit)
		if errors.Is(err, tpdu.ErrOverlength) {
			return fmt.Errorf("split limit cannot fit a GSM character")
		}
	default:
		splitter, ok := p.enc.(data.Splitter)
		if !ok {
			return fmt.Errorf("encoding 0x%02x does not support text segmentation", p.enc.DataCoding())
		}
		text, err := c.verifiedText(p.enc, payload)
		if err != nil {
			return err
		}
		if p.first.limit == p.next.limit {
			p.chunks, err = splitter.EncodeSplit(text, uint(p.first.limit))
			return err
		}
		// An opaque codec owns its character boundaries, even when wrapped in a
		// custom DCS. Use its splitter for both budgets.
		if alpha == tpdu.Alpha8Bit && !singleOctetText(p.enc) {
			parts, err := splitter.EncodeSplit(text, uint(p.first.limit))
			if err != nil {
				return err
			}
			if len(parts) <= 1 {
				p.chunks = parts
				return nil
			}
			rest, err := p.enc.Decode(bytes.Join(parts[1:], nil))
			if err != nil {
				return err
			}
			tail, err := splitter.EncodeSplit(rest, uint(p.next.limit))
			if err != nil {
				return err
			}
			p.chunks = append(parts[:1:1], tail...)
			return nil
		}
		p.chunks, err = splitEncoded(bytes.Clone(payload), alpha, p.first.limit, p.next.limit)
		return err
	}
	return err
}

func singleOctetText(codec data.EncDec) bool {
	codec = baseCodec(codec)
	return codec == data.ASCII || codec == data.LATIN1 || codec == data.CYRILLIC || codec == data.HEBREW
}

func (c *ShortMessage) verifiedText(enc data.Encoding, payload []byte) (string, error) {
	if c.messageData == nil {
		return c.message, nil
	}
	text, err := c.GetMessageWithEncoding(enc)
	if err != nil {
		return "", err
	}
	encoded, err := encodeTextWithHeaderLength(text, enc, c.headerLength())
	if err != nil || !bytes.Equal(encoded, payload) {
		return "", fmt.Errorf("message cannot be resegmented without changing encoded content")
	}
	return text, nil
}

// Until https://github.com/gomaja/go-sms/issues/51 provides two limits,
// adjust only the first boundary (TS 23.040 §§9.2.3.24.1, 9.2.3.24.8).
// The UCS2 capacity is already even. A high surrogate starts the next part.
func splitEncoded(src []byte, alpha tpdu.Alphabet, first, next int) ([][]byte, error) {
	if first == next || len(src) <= first {
		return tpdu.SplitUserData(src, alpha, first)
	}
	n := first
	switch alpha {
	case tpdu.Alpha7Bit:
		if endsWithGSMEscape(src[:n]) {
			n--
		}
	case tpdu.AlphaUCS2:
		if src[n-2]&0xfc == 0xd8 {
			n -= 2
		}
	}
	if n == 0 {
		return nil, ErrUDHTooLong
	}
	head, err := tpdu.SplitUserData(src[:n], alpha, first)
	if err != nil {
		return nil, err
	}
	tail, err := tpdu.SplitUserData(src[n:], alpha, next)
	if err != nil {
		return nil, err
	}
	return append(head, tail...), nil
}

func (p *preparedSegments) splitPacked(c *ShortMessage, payload []byte) error {
	fill := packedFillBits(c.headerLength())
	original, encodeErr := encodeTextWithHeaderLength(c.message, p.enc, c.headerLength())
	matching, headerErr := nationalLanguageHeader(p.enc, c.udHeader)
	known := encodeErr == nil && headerErr == nil && len(matching) == len(c.udHeader) && bytes.Equal(original, payload)
	if !known && packedCountAmbiguous(payload, fill) {
		return fmt.Errorf("resegmenting ambiguous packed data requires the original text or a septet count")
	}
	codec, err := unpackedGSMCodec(p.enc)
	if err != nil {
		return err
	}
	var septets []byte
	nli := c.udHeader.hasNationalLanguage()
	if nli && !known {
		septets = gsm7.Unpack7BitCR(payload, fill)
	} else {
		text := c.message
		if !known {
			text, err = c.verifiedText(p.enc, payload)
			if err != nil {
				return err
			}
		}
		septets, err = codec.Encode(text)
		if err != nil {
			return err
		}
	}
	parts, err := splitPackedSeptets(septets, p.first, p.next)
	if err != nil {
		return err
	}
	p.chunks = make([][]byte, len(parts))
	if !nli {
		p.text = make([]string, len(parts))
	}
	for i, part := range parts {
		if !nli {
			p.text[i], err = codec.Decode(part)
			if err != nil {
				return err
			}
		}
		p.chunks[i], err = gsm7.Pack7BitCR(part, p.layout(i).fill)
		if err != nil {
			return err
		}
	}
	return nil
}

// SMPP has no septet count. Test both the current part and a possible final
// suffix against the CR receive rule with their own UDH fill (TS 23.038
// §§6.1.2.3.1, 6.2.1.1 and TS 23.040 §9.2.3.24).
func (l segmentLayout) unambiguous(src []byte) bool {
	packed, err := gsm7.Pack7BitCR(src, l.fill)
	return err == nil && len(packed) <= l.octets && bytes.Equal(gsm7.Unpack7BitCR(packed, l.fill), src)
}

func splitPackedSeptets(septets []byte, first, next segmentLayout) ([][]byte, error) {
	var parts [][]byte
	for layout := first; len(septets) > 0; layout = next {
		end := min(layout.limit, len(septets))
		for end > 0 {
			if !endsWithGSMEscape(septets[:end]) && layout.unambiguous(septets[:end]) && (len(septets)-end > next.limit || next.unambiguous(septets[end:])) {
				break
			}
			end--
		}
		if end == 0 {
			return nil, fmt.Errorf("packed text cannot be segmented unambiguously without a septet count")
		}
		parts = append(parts, septets[:end:end])
		septets = septets[end:]
	}
	return parts, nil
}

// SMPP v3.4 §5.2.12 and v5 §4.7.12 forbid port TLVs with UDHI.
// TS 23.040 §9.2.3.24.4 puts the destination before the originator
// on every segment. Both TLVs already use network byte order.
func (c *base) splitHeader(message *ShortMessage, esm byte) (UDH, error) {
	header := message.udHeader
	var dst, src []byte
	for _, field := range c.OptionalParameters {
		var port *[]byte
		switch field.Tag {
		case TagDestinationPort:
			port = &dst
		case TagSourcePort:
			port = &src
		default:
			continue
		}
		if len(field.Data) != 2 || *port != nil {
			return nil, fmt.Errorf("invalid or duplicate %s", fixedTLVs[field.Tag].name)
		}
		*port = field.Data
	}
	if dst == nil && src == nil {
		return header, nil
	}
	if !message.ShouldSplit() {
		if message.effectiveEsmClass(esm)&data.SM_UDH_GSM != 0 {
			return nil, errors.New("port TLVs conflict with declared UDH")
		}
		return header, nil
	}
	if len(header) == 0 && esm&data.SM_UDH_GSM != 0 {
		return nil, errors.New("stage the declared UDH before converting port TLVs")
	}
	for _, ie := range header {
		if ie.ID == tpdu.IEIPort8Bit || ie.ID == tpdu.IEIPort16Bit {
			return nil, errors.New("port TLVs conflict with UDH port addressing")
		}
	}
	ports := make([]byte, 4)
	copy(ports, dst)
	copy(ports[2:], src)
	return append(header[:len(header):len(header)], InfoElement{ID: tpdu.IEIPort16Bit, Data: ports}), nil
}

// SMPP v3.4 §§4.4.1, 4.6.1, 5.3.2.32 prohibit sending both payload forms.
// Check before allocating a reference. A payload-only PDU needs no rebuilding.
func (c *base) splitMessages(message *ShortMessage, esm byte, opts SplitOptions) ([]*ShortMessage, error) {
	header, err := c.splitHeader(message, esm)
	if err != nil {
		return nil, err
	}
	_, present := c.GetOptionalParam(TagMessagePayload)
	if present && message.ignoredUDH == nil && (len(message.messageData) > 0 || len(message.udHeader) > 0) {
		if opts.PayloadPolicy == PayloadReject {
			return nil, fmt.Errorf("cannot split short_message with message_payload present; use PayloadStrip to remove it")
		}
		// Even a single fitting short_message needs an independent PDU when
		// removing a conflicting TLV. Leave a payload-only PDU untouched.
		if !message.ShouldSplit() {
			detached := *message
			detached.messageData = bytes.Clone(message.messageData)
			detached.udHeader = message.udHeader.clone()
			message = &detached
		}
	}
	return message.splitWithHeader(opts, header)
}

func (c *base) baseForSplitPart(udhi bool) base {
	b := newBase()
	if b.SequenceNumber == c.SequenceNumber {
		b.AssignSequenceNumber()
	}
	b.CommandID, b.CommandStatus = c.CommandID, c.CommandStatus
	for _, field := range c.OptionalParameters {
		switch field.Tag {
		case TagSourcePort, TagDestinationPort:
			if udhi {
				continue
			}
		case TagSarMsgRefNum, TagSarTotalSegments, TagSarSegmentSeqnum, TagMessagePayload:
			continue
		}
		field.Data = bytes.Clone(field.Data)
		b.OptionalParameters = append(b.OptionalParameters, field)
	}
	return b
}
