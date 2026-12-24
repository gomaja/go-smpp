package pdu

import (
	"bytes"
	"fmt"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-sms/encoding/gsm7"
	"github.com/gomaja/go-sms/encoding/tpdu"
)

// ShortMessage message.
type ShortMessage struct {
	SmDefaultMsgID byte
	message        string
	enc            data.Encoding
	udHeader       UDH
	ignoredUDH     []byte
	messageData    []byte
}

// NewShortMessage returns new ShortMessage.
func NewShortMessage(message string) (s ShortMessage, err error) {
	err = s.SetMessageWithEncoding(message, data.DefaultGSM7())
	return
}

// NewShortMessageWithEncoding returns new ShortMessage with predefined encoding.
func NewShortMessageWithEncoding(message string, enc data.Encoding) (s ShortMessage, err error) {
	err = s.SetMessageWithEncoding(message, enc)
	return
}

// NewBinaryShortMessage returns new ShortMessage.
func NewBinaryShortMessage(messageData []byte) (s ShortMessage, err error) {
	err = s.SetMessageDataWithEncoding(messageData, data.BINARY8BIT2)
	return
}

// NewBinaryShortMessageWithEncoding returns new ShortMessage with predefined encoding.
func NewBinaryShortMessageWithEncoding(messageData []byte, enc data.Encoding) (s ShortMessage, err error) {
	err = s.SetMessageDataWithEncoding(messageData, enc)
	return
}

// NewLongMessage returns long message splitted into multiple short message
func NewLongMessage(message string) (s []*ShortMessage, err error) {
	return NewLongMessageWithEncoding(message, data.DefaultGSM7())
}

// NewLongMessageWithEncoding returns long message splitted into multiple short message with encoding of choice
func NewLongMessageWithEncoding(message string, enc data.Encoding) (s []*ShortMessage, err error) {
	if enc == nil {
		enc = data.DefaultGSM7()
	}
	sm := &ShortMessage{message: message, enc: enc}
	if opts, gsm := gsm7Options(enc); gsm && (opts.LockingShift != 0 || opts.SingleShift != 0) {
		if err := sm.SetLongMessageWithEnc(message, enc); err != nil {
			return nil, err
		}
	}
	return sm.Split()
}

// SetMessageWithEncoding sets message with encoding.
func (c *ShortMessage) SetMessageWithEncoding(message string, enc data.Encoding) error {
	return c.setTextMessage(message, enc, false)
}

// SetLongMessageWithEnc encodes text without the 254-octet short_message limit,
// including UDH (SMPP v3.4 §§5.2.21–22). Call Split before sending the message.
func (c *ShortMessage) SetLongMessageWithEnc(message string, enc data.Encoding) error {
	return c.setTextMessage(message, enc, true)
}

func (c *ShortMessage) setTextMessage(message string, enc data.Encoding, long bool) error {
	if enc == nil {
		enc = data.DefaultGSM7()
	}
	next := *c
	var err error
	next.udHeader, err = nationalLanguageHeader(enc, c.udHeader)
	if err != nil {
		return err
	}
	if c.ignoredUDH != nil && next.udHeader.hasNationalLanguage() {
		return fmt.Errorf("replace the ignored UDH before selecting national language tables")
	}
	header, err := next.headerBytes()
	if err != nil {
		return err
	}
	payload, err := encodeTextWithHeaderLength(message, enc, len(header))
	if err != nil {
		return err
	}
	if !long {
		if err := next.validatePayload(payload); err != nil {
			return err
		}
	}
	next.message, next.enc, next.messageData = message, enc, payload
	*c = next
	return nil
}

// UDH gets user data header for short message
func (c *ShortMessage) UDH() UDH {
	return c.udHeader
}

// IgnoredUDH returns a copy of a bounded header ignored under TS 23.040
// §9.2.3.24 because its final information element was truncated, or an empty
// header received as 00. UDH returns no parsed elements for such a header;
// the original bytes remain on marshal.
func (c *ShortMessage) IgnoredUDH() []byte { return append([]byte(nil), c.ignoredUDH...) }

func (c *ShortMessage) headerBytes() ([]byte, error) {
	if c.ignoredUDH != nil {
		return c.ignoredUDH, nil
	}
	return c.udHeader.MarshalBinary()
}
func (c *ShortMessage) headerLength() int {
	if c.ignoredUDH != nil {
		return len(c.ignoredUDH)
	}
	return c.udHeader.EncodedLen()
}

func (c *ShortMessage) validatePayload(payload []byte) error {
	header, err := c.headerBytes()
	if err != nil {
		return err
	}
	if len(header)+len(payload) > data.SM_MSG_LEN {
		return ErrShortMessageLengthTooLarge
	}
	return nil
}

// SetUDH copies the user data header after validating the complete encoded field.
func (c *ShortMessage) SetUDH(udh UDH) error {
	// Preserve the selected sender tables when callers replace other IEs.
	// An empty/raw message may stage a header before selecting its text codec.
	opts, gsm := gsm7Options(c.enc)
	if gsm && (c.message != "" || opts.LockingShift != 0 || opts.SingleShift != 0) {
		var err error
		udh, err = nationalLanguageHeader(c.enc, udh)
		if err != nil {
			return err
		}
	}
	enc := c.enc
	if enc == nil {
		enc = data.DefaultGSM7()
	}
	payload := c.messageData
	if packedGSMAlphabet(enc) && packedFillBits(c.headerLength()) != packedFillBits(udh.EncodedLen()) {
		// Raw packed data has no septet count. Changing its alignment must
		// not turn padding into an extra character; use verified source text.
		original, err := encodeTextWithHeaderLength(c.message, enc, c.headerLength())
		if err != nil || !bytes.Equal(original, payload) {
			return fmt.Errorf("changing packed UDH alignment requires the original text")
		}
		payload, err = encodeTextWithUDH(c.message, enc, udh)
		if err != nil {
			return err
		}
	}
	if _, err := encodedMessageLength(payload, udh); err != nil {
		return err
	}
	c.udHeader, c.messageData, c.ignoredUDH = udh.clone(), payload, nil
	return nil
}

// SetMessageDataWithEncoding sets the raw data used for PDU marshaling.
// A nil encoding remains nil and marshals as SMSC-default coding 0
// (SMPP v3.4 Issue 1.2 §5.2.19). Split resolves it on returned parts.
func (c *ShortMessage) SetMessageDataWithEncoding(d []byte, enc data.Encoding) error {
	if err := c.validatePayload(d); err != nil {
		return err
	}
	c.messageData, c.enc, c.message = d, enc, ""
	return nil
}

// SetLongMessageDataWithEncoding sets raw data without the 254-octet
// short_message limit, including UDH (SMPP v3.4 §§5.2.21–22), for example
// message_payload octets (§5.3.2.32). It retains d without copying and enc as
// given, including nil, clears retained text, and preserves the staged header.
// Stage any UDH with SetUDH first, since SetUDH validates the complete field.
// Only a header marshal error is returned. Call Split before sending the message.
func (c *ShortMessage) SetLongMessageDataWithEncoding(d []byte, enc data.Encoding) error {
	if _, err := c.headerBytes(); err != nil {
		return err
	}
	c.messageData, c.enc, c.message = d, enc, ""
	return nil
}

// encodedMessageLength validates SMPP v3.4 §§5.2.21–22: sm_length
// is at most 254 octets, including the UDH.
func encodedMessageLength(payload []byte, udh UDH) ([]byte, error) {
	header, err := udh.MarshalBinary()
	if err != nil {
		return nil, err
	}
	if len(header)+len(payload) > data.SM_MSG_LEN {
		return nil, ErrShortMessageLengthTooLarge
	}
	return header, nil
}

// GetMessageData returns underlying binary message.
func (c *ShortMessage) GetMessageData() (d []byte, err error) {
	return c.messageData, nil
}

// GetMessageWithProfile interprets the wire data_coding for one SMSC,
// without changing the message or its on-wire alphabet identifier.
func (c *ShortMessage) GetMessageWithProfile(p data.CodecProfile) (string, error) {
	var code byte
	if c.enc != nil {
		code = c.enc.DataCoding()
	}
	return c.GetMessageWithEncoding(p.FromDataCoding(code))
}

// GetMessage returns underlying message.
func (c *ShortMessage) GetMessage() (st string, err error) {
	enc := c.enc
	if enc == nil {
		enc = data.DefaultGSM7()
	}
	st, err = c.GetMessageWithEncoding(enc)
	return
}

// GetMessageWithEncoding returns (decoded) underlying message.
// A nil encoding selects data.DefaultGSM7(), independently of the stored codec.
func (c *ShortMessage) GetMessageWithEncoding(enc data.Encoding) (st string, err error) {
	if enc == nil {
		enc = data.DefaultGSM7()
	}
	if packedGSMAlphabet(enc) {
		// SMPP carries an octet length, not a septet count. Retain exact
		// source text only while its encoding and all selected NLI IEs
		// match the current bytes/header (TS 23.040 §9.2.3.24.15–16).
		encoded, encodeErr := encodeTextWithHeaderLength(c.message, enc, c.headerLength())
		matchingHeader, headerErr := nationalLanguageHeader(enc, c.udHeader)
		if encodeErr == nil && headerErr == nil && len(matchingHeader) == len(c.udHeader) && bytes.Equal(encoded, c.messageData) {
			return c.message, nil
		}
		septets := gsm7.Unpack7BitCR(c.messageData, packedFillBits(c.headerLength()))
		opts, _ := gsm7Options(enc)
		if c.udHeader.hasNationalLanguage() || opts.LockingShift != 0 || opts.SingleShift != 0 {
			return decodeGSM7WithUDH(septets, c.udHeader)
		}
		codec, err := unpackedGSMCodec(enc)
		if err != nil {
			return "", err
		}
		return codec.Decode(septets)
	}
	if unpackedGSMAlphabet(enc) && c.udHeader.hasNationalLanguage() {
		return decodeGSM7WithUDH(c.messageData, c.udHeader)
	}
	if opts, gsm := gsm7Options(enc); gsm && (opts.LockingShift != 0 || opts.SingleShift != 0) {
		// An explicit decode codec selects packing, while received UDH selects
		// the tables. Absent IEs mean defaults for this segment.
		return decodeGSM7WithUDH(c.messageData, c.udHeader)
	}
	if len(c.messageData) > 0 {
		st, err = enc.Decode(c.messageData)
	}
	return
}

// encodeTextWithUDH aligns packed GSM after the header to a septet boundary
// (TS 23.040 §9.2.3.24). All other encodings start on an octet boundary.
func encodeTextWithUDH(text string, enc data.Encoding, udh UDH) ([]byte, error) {
	header, err := udh.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return encodeTextWithHeaderLength(text, enc, len(header))
}
func encodeTextWithHeaderLength(text string, enc data.Encoding, headerLength int) ([]byte, error) {
	if !packedGSMAlphabet(enc) {
		return enc.Encode(text)
	}
	if text == "" {
		return nil, nil
	}
	codec, err := unpackedGSMCodec(enc)
	if err != nil {
		return nil, err
	}
	septets, err := codec.Encode(text)
	if err != nil {
		return nil, err
	}
	return gsm7.Pack7BitCR(septets, packedFillBits(headerLength))
}

func packedFillBits(headerLength int) int {
	return (7 - (headerLength*8)%7) % 7
}

func (c *ShortMessage) payloadLimit() int {
	enc := c.enc
	if enc == nil {
		enc = data.DefaultGSM7()
	}
	headerLength := c.headerLength()
	if headerLength < 0 {
		return -1
	}
	// A custom codec without segmentation defines its own representation.
	// Construct one complete field within SMPP v3.4 §§5.2.21–22's 254 octets.
	if _, ok := enc.(*data.CustomEncoding); ok && !binaryAlphabet(enc) {
		if !supportsTextSegmentation(enc) {
			return data.SM_MSG_LEN - headerLength
		}
	}
	alpha := tpdu.Alpha8Bit
	if unpackedGSMAlphabet(enc) {
		alpha = tpdu.Alpha7Bit
	}
	// TS 23.040 §§9.2.3.16, 9.2.3.24: count the complete marshalled
	// header. Keep the octet fit test for raw UCS2, including odd lengths;
	// whole-character limits apply only when chunking becomes necessary.
	limit, err := tpdu.UserDataCapacity(alpha, headerLength)
	if err != nil {
		return -1
	}
	return limit
}

// Marshal encodes the message with data_coding. Errors also appear in b.Err().
func (c *ShortMessage) Marshal(b *ByteBuffer) error {
	return c.marshal(b, true)
}

func (c *ShortMessage) marshal(b *ByteBuffer, withDataCoding bool) (err error) {
	defer func() { b.setError(err) }()
	header, err := c.headerBytes()
	if err == nil && len(header)+len(c.messageData) > 255 {
		err = ErrShortMessageLengthTooLarge
	}
	if err != nil {
		return err
	}
	b.Grow(len(header) + len(c.messageData) + 3)
	if withDataCoding {
		var coding byte
		if c.enc != nil {
			coding = c.enc.DataCoding()
		}
		_ = b.WriteByte(coding)
	}
	_ = b.WriteByte(c.SmDefaultMsgID)
	_ = b.WriteByte(byte(len(header) + len(c.messageData)))
	_, _ = b.Write(header)
	_, _ = b.Write(c.messageData)
	return nil
}

// Unmarshal decodes a message containing data_coding.
func (c *ShortMessage) Unmarshal(b *ByteBuffer, udhi bool) error {
	return c.unmarshal(b, udhi, true)
}

func (c *ShortMessage) unmarshal(b *ByteBuffer, udhi, withDataCoding bool) (err error) {
	// SMPP v3.4 §§5.1.3, 5.2.21–22: malformed short_message,
	// including its UDH, reports a message-length error for this PDU.
	defer func() { err = withDecodeStatus(err, data.ESME_RINVMSGLEN) }()
	var coding byte
	if withDataCoding {
		if coding, err = b.ReadByte(); err != nil {
			return err
		}
	}
	var next ShortMessage
	if next.SmDefaultMsgID, err = b.ReadByte(); err != nil {
		return err
	}
	n, err := b.ReadByte()
	if err != nil {
		return err
	}
	// SMPP v3.4 §3.3: receive all one-octet lengths when the bytes fit.
	if next.messageData, err = b.ReadN(int(n)); err != nil {
		return err
	}
	next.enc = data.FromDataCoding(coding)
	if udhi && n > 0 {
		if len(next.messageData) < 1+int(next.messageData[0]) {
			return fmt.Errorf("declared UDH exceeds short_message")
		}
		var header tpdu.UserDataHeader
		consumed, err := header.UnmarshalBinary(next.messageData)
		if err != nil {
			return err
		}
		if len(header) == 0 {
			// TS 23.040 §9.2.3.24: a truncated final IE causes the whole
			// bounded UDH to be ignored. Preserve empty headers too.
			next.ignoredUDH = append([]byte(nil), next.messageData[:consumed]...)
		} else {
			next.udHeader = udhFromSMS(header)
		}
		next.messageData = next.messageData[consumed:]
	}
	*c = next
	return nil
}

// Encoding returns message encoding.
func (c *ShortMessage) Encoding() data.Encoding {
	return c.enc
}

// FromDataCoding resolves TS 23.038 §4 alphabet bits. An explicitly supplied
// custom codec, particularly SMSC-default coding 0, retains its own alphabet.
func unpackedGSMAlphabet(enc data.Encoding) bool {
	opts, gsm := gsm7Options(enc)
	return gsm && !opts.Packed
}

func binaryAlphabet(enc data.Encoding) bool {
	if custom, ok := enc.(*data.CustomEncoding); ok {
		base, ok := custom.BaseEncoding().(data.Encoding)
		return ok && binaryAlphabet(base)
	}
	return enc == data.BINARY8BIT1 || enc == data.BINARY8BIT2
}

func packedCountAmbiguous(src []byte, fill int) bool {
	return !bytes.Equal(gsm7.Unpack7Bit(src, fill), gsm7.Unpack7BitCR(src, fill))
}

// SMPP v3.4 §5.2.12 and v5 §4.7.12. Structured and retained raw
// headers both set UDHI on the wire, even if the caller omitted the bit.
func (c *ShortMessage) effectiveEsmClass(esm byte) byte {
	if len(c.udHeader) > 0 || len(c.ignoredUDH) > 0 {
		esm |= data.SM_UDH_GSM
	}
	return esm
}

func (c *ShortMessage) validateUDHI(udhi bool) error {
	// Structured headers are checked and serialized by marshal. Only raw
	// payloads need a separate UDHL bound check (TS 23.040 §9.2.3.24).
	if !udhi || c.headerLength() != 0 {
		return nil
	}
	if len(c.messageData) > 0 && 1+int(c.messageData[0]) > len(c.messageData) {
		return fmt.Errorf("declared UDH exceeds short_message")
	}
	return nil
}

func (c *ShortMessage) validateSemanticUDHI(udhi bool) error {
	if !udhi {
		return nil
	}
	header, err := c.headerBytes()
	if err != nil {
		return err
	}
	if len(header) > 0 {
		return nil
	}
	return validateRawUDH(c.messageData, "short_message")
}

func packedGSMAlphabet(enc data.Encoding) bool {
	opts, gsm := gsm7Options(enc)
	return gsm && opts.Packed
}

func baseCodec(codec data.EncDec) data.EncDec {
	for {
		custom, ok := codec.(*data.CustomEncoding)
		if !ok {
			break
		}
		codec = custom.BaseEncoding()
	}
	return codec
}

func supportsTextSegmentation(codec data.EncDec) bool {
	_, ok := baseCodec(codec).(data.Splitter)
	return ok
}
