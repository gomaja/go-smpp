package pdu

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/gomaja/go-smpp/data"
)

// PDU represents PDU interface.
type PDU interface {
	// Marshal PDU to buffer.
	Marshal(*ByteBuffer)

	// Unmarshal PDU from buffer.
	Unmarshal(*ByteBuffer) error

	// CanResponse indicates that PDU could response to SMSC.
	CanResponse() bool

	// GetResponse PDU.
	GetResponse() PDU

	// RegisterOptionalParam assigns an optional param.
	RegisterOptionalParam(Field)

	// AppendOptionalParam appends an instance without replacing earlier tags.
	AppendOptionalParam(Field)

	// GetOptionalParam returns the first instance of a tag.
	GetOptionalParam(Tag) (Field, bool)

	// GetOptionalParams returns all instances of a tag in wire order.
	GetOptionalParams(Tag) []Field

	// GetOptionalParameters returns every optional parameter in wire order.
	GetOptionalParameters() []Field

	// ClearOptionalParameters removes every optional parameter.
	ClearOptionalParameters()

	// SetCommandStatus sets the command_status of the header.
	SetCommandStatus(data.CommandStatusType)

	// GetHeader returns PDU header.
	GetHeader() Header

	// IsOk returns true if command status is OK.
	IsOk() bool

	// IsGNack returns true if PDU is GNack.
	IsGNack() bool

	// AssignSequenceNumber assigns sequence number auto-incrementally.
	AssignSequenceNumber()

	// ResetSequenceNumber resets sequence number.
	ResetSequenceNumber()

	// GetSequenceNumber returns assigned sequence number.
	GetSequenceNumber() int32

	// SetSequenceNumber manually sets sequence number.
	SetSequenceNumber(int32)
}

type base struct {
	Header
	// OptionalParameters preserves wire order and duplicate tags. Indexes are
	// slice positions, not tags; use GetOptionalParam (first wins) or
	// GetOptionalParams for tag lookups. A two-value range yields index, field.
	OptionalParameters []Field
}

func newEmptyBase() base { return base{OptionalParameters: make([]Field, 0)} }

func newBase() (v base) {
	v = newEmptyBase()
	v.AssignSequenceNumber()
	return
}

// GetOptionalParameters returns the PDU's optional parameters in wire order,
// duplicates included. The slice belongs to the PDU; callers must synchronize
// any access or modification. Clear detaches the slice, so later appends do
// not overwrite a slice retained by the caller.
func (c *base) GetOptionalParameters() []Field { return c.OptionalParameters }

// ClearOptionalParameters removes every optional parameter.
func (c *base) ClearOptionalParameters() { c.OptionalParameters = nil }

// SetCommandStatus sets the response status code.
func (c *base) SetCommandStatus(status data.CommandStatusType) { c.CommandStatus = status }

// GetHeader returns pdu header.
func (c *base) GetHeader() Header {
	return c.Header
}

func (c *base) unmarshal(b *ByteBuffer, bodyReader func(*ByteBuffer) error, commandIDs ...data.CommandIDType) (err error) {
	if b.parsed.CommandLength != 0 {
		c.Header = b.parsed
		b.parsed = Header{}
	} else if err = c.Header.Unmarshal(b); err != nil {
		return err
	}
	// SMPP v3.4 §§3.2.1, 5.1.1: command_length bounds this PDU,
	// including when callers supply several frames to public Unmarshal.
	if c.CommandLength < data.PDU_HEADER_SIZE || c.CommandLength > data.MAX_PDU_LEN {
		return fmt.Errorf("%w (%d): %w", ErrInvalidCommandLength, c.CommandLength, ErrInvalidPDU)
	}
	n := int(c.CommandLength) - data.PDU_HEADER_SIZE
	if b.Len() < n {
		return ErrBufferNotEnoughByteToRead
	}
	frame := b
	if b.Len() != n {
		// Next bounds the body without copying it. Field readers copy any
		// values they retain; Parse already supplies exactly one frame.
		frame = &ByteBuffer{Buffer: bytes.NewBuffer(b.Next(n))}
	}
	// SMPP v3.4 §5.1.2, Table 5-1: the complete command_id identifies
	// the PDU type, including when a caller invokes Unmarshal directly.
	if len(commandIDs) > 0 {
		matched := false
		for _, id := range commandIDs {
			if c.CommandID == id {
				matched = true
				break
			}
		}
		if !matched {
			frame.Next(frame.Len())
			return &DecodeError{Header: c.Header, Status: data.ESME_RINVCMDID, Err: ErrUnknownCommandID}
		}
	}
	// Optional fields belong only to the current frame (§3.2.4.1).
	c.OptionalParameters = make([]Field, 0)
	// SMPP v5 §3.2.1.3 permits body omission on failure. Also tolerate
	// successful header-only responses from peers, with empty body fields.
	headerOnlyResponse := uint32(c.CommandID)&0x80000000 != 0 && frame.Len() == 0
	if bodyReader != nil && !headerOnlyResponse {
		if err = bodyReader(frame); err != nil {
			frame.Next(frame.Len())
			return err
		}
	}
	if frame.Len() > 0 {
		return c.unmarshalOptionalParam(frame.Next(frame.Len()))
	}
	return nil
}

func (c *base) unmarshalOptionalParam(wire []byte) error {
	// SMPP v3.4 §§3.2.4.1, 5.1.3. Check the whole stream before
	// allocating or publishing any fields, including a partial final TLV.
	count := 0
	for rest := wire; len(rest) > 0; count++ {
		n, ok := tlvSize(rest)
		if !ok {
			return withDecodeStatus(ErrBufferNotEnoughByteToRead, data.ESME_RINVOPTPARSTREAM)
		}
		rest = rest[n:]
	}
	fields := make([]Field, count)
	values := make([]byte, len(wire)-4*count)
	for i := range fields {
		fields[i].Tag = Tag(endianese.Uint16(wire))
		n := int(endianese.Uint16(wire[2:]))
		if n > 0 {
			// Own the values independently of the read buffer. Limit capacity
			// so appending to a field cannot overwrite its neighbour.
			fields[i].Data = values[:n:n]
			copy(fields[i].Data, wire[4:4+n])
			values = values[n:]
		}
		wire = wire[4+n:]
	}
	// SMPP v3.4 §4.7.1 Table 4-20: repeatable callbacks and their
	// presentation/alpha tags are associated by occurrence order.
	c.OptionalParameters = fields
	return nil
}

// encodeFailure identifies a marshalling failure as ErrEncode while keeping only
// its cause's text: EncodeError and the bind request error add ErrEncode's text
// once, so repeating it here would print "cannot encode PDU" twice.
type encodeFailure struct{ err error }

func (e *encodeFailure) Error() string        { return e.err.Error() }
func (e *encodeFailure) Unwrap() error        { return e.err }
func (e *encodeFailure) Is(target error) bool { return target == ErrEncode }

// MarshalWithErrorTLVs explicitly enables extended response diagnostics
// (SMPP v5 §4.8.4.1) for a peer that accepts them.
func MarshalWithErrorTLVs(p PDU, b *ByteBuffer) {
	previous := b.errorTLVs
	b.errorTLVs = true
	defer func() { b.errorTLVs = previous }()
	p.Marshal(b)
}

// Write directly into the destination. Backpatch command_length relative
// to this frame, rolling back only this append on failure (v3.4 §5.1.1).
func (c *base) marshal(b *ByteBuffer, bodyWriter func(*ByteBuffer)) {
	if b.Err() != nil {
		return
	}
	// SMPP v5 §3.2.1.3 and v3.4 §§4.1.2, 4.1.4, 4.1.6, 4.4.2.
	// Omit the whole failure body without discarding caller-owned TLVs.
	if uint32(c.CommandID)>>31 != 0 && !c.IsOk() && (!b.errorTLVs || len(c.OptionalParameters) == 0) {
		c.CommandLength = data.PDU_HEADER_SIZE
		c.Header.Marshal(b)
		return
	}
	start := b.Len()
	c.Header.Marshal(b)
	if bodyWriter != nil {
		bodyWriter(b)
	}
	for _, v := range c.OptionalParameters {
		v.Marshal(b)
	}
	length := b.Len() - start
	if length > data.MAX_PDU_LEN {
		b.setError(fmt.Errorf("PDU length exceeds supported maximum %d", data.MAX_PDU_LEN))
	}
	if err := b.Err(); err != nil {
		b.Truncate(start)
		b.err = &encodeFailure{err: err}
		return
	}
	c.CommandLength = int32(length)
	endianese.PutUint32(b.Bytes()[start:], uint32(length))
}

// RegisterOptionalParam replaces the first instance of a tag, or appends it
// when absent. Later instances and their ordering are preserved.
func (c *base) RegisterOptionalParam(tlv Field) {
	for i := range c.OptionalParameters {
		if c.OptionalParameters[i].Tag == tlv.Tag {
			c.OptionalParameters[i] = tlv
			return
		}
	}
	c.AppendOptionalParam(tlv)
}

// AppendOptionalParam appends a parameter, preserving duplicate tags and order.
func (c *base) AppendOptionalParam(tlv Field) {
	c.OptionalParameters = append(c.OptionalParameters, tlv)
}

// GetOptionalParam returns the first parameter with the given tag.
// Its Data aliases the PDU's data.
func (c *base) GetOptionalParam(tag Tag) (Field, bool) {
	for _, field := range c.OptionalParameters {
		if field.Tag == tag {
			return field, true
		}
	}
	return Field{}, false
}

// GetOptionalParams returns all parameters with the given tag in wire order.
// The returned fields' Data slices alias the PDU's data.
func (c *base) GetOptionalParams(tag Tag) []Field {
	var fields []Field
	for _, field := range c.OptionalParameters {
		if field.Tag == tag {
			fields = append(fields, field)
		}
	}
	return fields
}

// IsOk is status ok.
func (c *base) IsOk() bool {
	return c.CommandStatus == data.ESME_ROK
}

// IsGNack is generic n-ack.
func (c *base) IsGNack() bool {
	return c.CommandID == data.GENERIC_NACK
}

// GetSARConcatInfo reads the first occurrence of each SAR tag. A missing or
// malformed first occurrence returns found=false, even if later ones are valid.
func (c *base) GetSARConcatInfo() (totalParts, partNum byte, mref uint16, found bool) {
	// Like GetOptionalParam, each SAR tag uses its first wire occurrence.
	reference, hasRef := c.GetOptionalParam(TagSarMsgRefNum)
	total, hasTotal := c.GetOptionalParam(TagSarTotalSegments)
	sequence, hasSequence := c.GetOptionalParam(TagSarSegmentSeqnum)
	found = hasRef && hasTotal && hasSequence && len(reference.Data) == 2 && len(total.Data) == 1 && len(sequence.Data) == 1
	if found {
		mref = uint16(reference.Data[0])<<8 | uint16(reference.Data[1])
		totalParts = total.Data[0]
		partNum = sequence.Data[0]
	}
	return
}

// GetOptionalMessagePayload returns the message bytes from the MessagePayload optional TLV
// parameter (tag 0x0424). This is used when the message content is sent as a TLV parameter
// instead of in the short_message field. Returns the message data and a boolean indicating
// whether usable payload data was found. The first wire occurrence wins.
//
// A MessagePayload parameter that is present but carries no data reports found = false, since
// an empty payload is not usable as message content. Callers that need to distinguish an absent
// parameter from a present-but-empty one can use MessagePayload for an owned copy.
//
// The returned slice is the PDU's own buffer, not a copy; mutating it mutates the PDU.
func (c *base) GetOptionalMessagePayload() (data []byte, found bool) {
	if field, exists := c.GetOptionalParam(TagMessagePayload); exists && len(field.Data) > 0 {
		data = field.Data
		found = true
	}
	return
}

// Parse reads one complete PDU frame from r. Invalid content returns a
// DecodeError after consuming the frame. Incomplete reads wrap ErrIncompletePDU
// and the reader error; unsupported command lengths wrap ErrInvalidCommandLength.
func Parse(r io.Reader) (PDU, error) { return ParseWithLimit(r, data.MAX_PDU_LEN) }

// ParseWithLimit enforces a local frame limit before allocating the body.
// Zero uses the codec ceiling. A framing error requires disconnecting.
func ParseWithLimit(r io.Reader, limit int) (PDU, error) {
	p, _, _, err := ParseFrame(r, limit)
	return p, err
}

// ParseFrame applies ParseWithLimit's bounds and returns the header and
// number of bytes consumed even on error. A partial header returns Header{}.
func ParseFrame(r io.Reader, limit int) (pdu PDU, header Header, n int, err error) {
	if limit <= 0 || limit > data.MAX_PDU_LEN {
		limit = data.MAX_PDU_LEN
	}
	var headerBytes [16]byte

	if n, err = io.ReadFull(r, headerBytes[:]); err != nil {
		err = fmt.Errorf("read PDU header: %w: %w", ErrIncompletePDU, err)
		return
	}

	header = ParseHeader(headerBytes)
	if header.CommandLength < 16 || int(header.CommandLength) > limit {
		err = fmt.Errorf("%w (%d): %w", ErrInvalidCommandLength, header.CommandLength, ErrInvalidPDU)
		return
	}

	// SMPP v3.4 §§4.2, 4.11. A complete housekeeping header needs
	// no body reader. Keep nonempty frames on the normal TLV path.
	if header.CommandLength == data.PDU_HEADER_SIZE {
		b := newEmptyBase()
		b.Header = header
		switch header.CommandID {
		case data.ENQUIRE_LINK:
			return &EnquireLink{base: b}, header, n, nil
		case data.ENQUIRE_LINK_RESP:
			return &EnquireLinkResp{base: b}, header, n, nil
		case data.UNBIND:
			return &Unbind{base: b}, header, n, nil
		case data.UNBIND_RESP:
			return &UnbindResp{base: b}, header, n, nil
		}
	}

	// Allocate just the bounded body. Unmarshal consumes the already
	// decoded header instead of rebuilding and reparsing a complete frame.
	body := make([]byte, int(header.CommandLength)-data.PDU_HEADER_SIZE)
	read, readErr := io.ReadFull(r, body)
	n += read
	if readErr != nil {
		err = fmt.Errorf("read PDU body: %w: %w", ErrIncompletePDU, readErr)
		return
	}
	if pdu, err = createPDUForUnmarshal(header.CommandID); err == nil {
		buf := NewBuffer(body)
		buf.parsed = header
		err = pdu.Unmarshal(buf)
	}
	if err != nil {
		// SMPP v3.4 §§2.8, 3.3, 4.3, 5.1.3: a readable header and
		// fully consumed body allow an error response for this PDU.
		status := data.ESME_RINVPARLEN
		var field *decodeFieldError
		if errors.As(err, &field) {
			status = field.status
		}
		// SMPP v3.4 §4.3: a frame too short for mandatory fields has
		// an invalid command_length, even when the frame itself was fully read.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || (errors.Is(err, ErrBufferNotEnoughByteToRead) && field == nil) {
			status = data.ESME_RINVCMDLEN
		} else if errors.Is(err, ErrUnknownCommandID) {
			status = data.ESME_RINVCMDID
		}
		err = &DecodeError{Header: header, Status: status, Err: err}
		pdu = nil
	}

	return
}
