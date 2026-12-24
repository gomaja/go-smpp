package pdu

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// Tag is the tag of a Tag-Length-Value (TLV) optional parameter; see SMPP v3.4
// Issue 1.2 sections 3.2.4.1 and 5.3.2. Portions of these definitions are
// derived from fiorix/go-smpp; see LICENSES/fiorix-go-smpp-MIT.txt.
type Tag uint16

// Hex returns hexadecimal representation of tag
func (t Tag) Hex() string {
	var bin [2]byte
	binary.BigEndian.PutUint16(bin[:], uint16(t))
	return hex.EncodeToString(bin[:])
}

// Common Tag-Length-Value (TLV) tags.
const (
	TagDestAddrSubunit          Tag = 0x0005
	TagDestNetworkType          Tag = 0x0006
	TagDestBearerType           Tag = 0x0007
	TagDestTelematicsID         Tag = 0x0008
	TagSourceAddrSubunit        Tag = 0x000D
	TagSourceNetworkType        Tag = 0x000E
	TagSourceBearerType         Tag = 0x000F
	TagSourceTelematicsID       Tag = 0x0010
	TagQosTimeToLive            Tag = 0x0017
	TagPayloadType              Tag = 0x0019
	TagAdditionalStatusInfoText Tag = 0x001D
	TagReceiptedMessageID       Tag = 0x001E
	TagMsMsgWaitFacilities      Tag = 0x0030
	TagPrivacyIndicator         Tag = 0x0201
	TagSourceSubaddress         Tag = 0x0202
	TagDestSubaddress           Tag = 0x0203
	TagUserMessageReference     Tag = 0x0204
	TagUserResponseCode         Tag = 0x0205
	TagSourcePort               Tag = 0x020A
	TagDestinationPort          Tag = 0x020B
	TagSarMsgRefNum             Tag = 0x020C
	TagLanguageIndicator        Tag = 0x020D
	TagSarTotalSegments         Tag = 0x020E
	TagSarSegmentSeqnum         Tag = 0x020F
	TagCallbackNumPresInd       Tag = 0x0302
	TagCallbackNumAtag          Tag = 0x0303
	TagNumberOfMessages         Tag = 0x0304
	TagCallbackNum              Tag = 0x0381
	TagDpfResult                Tag = 0x0420
	TagSetDpf                   Tag = 0x0421
	TagMsAvailabilityStatus     Tag = 0x0422
	TagNetworkErrorCode         Tag = 0x0423
	TagMessagePayload           Tag = 0x0424
	TagDeliveryFailureReason    Tag = 0x0425
	TagMoreMessagesToSend       Tag = 0x0426
	TagMessageStateOption       Tag = 0x0427
	TagCongestionState          Tag = 0x0428 // SMPP v5 §4.8.4.18
	TagUssdServiceOp            Tag = 0x0501
	TagDisplayTime              Tag = 0x1201
	TagSmsSignal                Tag = 0x1203
	TagMsValidity               Tag = 0x1204
	TagAlertOnMessageDelivery   Tag = 0x130C
	TagItsReplyType             Tag = 0x1380
	TagItsSessionInfo           Tag = 0x1383
)

// TagScInterfaceVersion is the SMSC version (SMPP v3.4 §5.3.2.25).
const TagScInterfaceVersion Tag = 0x0210

// Field is a PDU Tag-Length-Value (TLV) field
type Field struct {
	Tag  Tag
	Data []byte
}

// NewField returns a TLV field with a defensive copy of data.
func NewField(tag Tag, data []byte) Field {
	return Field{
		Tag:  tag,
		Data: append([]byte(nil), data...),
	}
}

// NewFieldUint8 returns an Integer TLV field with a 1-octet value.
// SMPP v3.4 Issue 1.2 section 3.1 defines Integer fields as unsigned and
// transmitted MSB-first.
func NewFieldUint8(tag Tag, value uint8) Field {
	return Field{Tag: tag, Data: []byte{value}}
}

// NewFieldUint16 returns an Integer TLV field with a 2-octet value.
// SMPP v3.4 Issue 1.2 section 3.1 defines Integer fields as unsigned and
// transmitted MSB-first.
func NewFieldUint16(tag Tag, value uint16) Field {
	var data [2]byte
	binary.BigEndian.PutUint16(data[:], value)
	return NewField(tag, data[:])
}

// NewFieldUint32 returns an Integer TLV field with a 4-octet value.
// SMPP v3.4 Issue 1.2 section 3.1 defines Integer fields as unsigned and
// transmitted MSB-first.
func NewFieldUint32(tag Tag, value uint32) Field {
	var data [4]byte
	binary.BigEndian.PutUint32(data[:], value)
	return NewField(tag, data[:])
}

// String implements the Data interface.
func (t *Field) String() string {
	if l := len(t.Data); l > 0 && t.Data[l-1] == 0x00 {
		return string(t.Data[:l-1])
	}
	return string(t.Data)
}

// Uint8 returns the TLV value as an exact-width 1-octet Integer.
func (t Field) Uint8() (uint8, error) {
	if len(t.Data) != 1 {
		return 0, fmt.Errorf("tlv %s has %d octets, want 1", t.Tag.Hex(), len(t.Data))
	}
	return t.Data[0], nil
}

// Uint16 returns the TLV value as an exact-width 2-octet Integer.
func (t Field) Uint16() (uint16, error) {
	if len(t.Data) != 2 {
		return 0, fmt.Errorf("tlv %s has %d octets, want 2", t.Tag.Hex(), len(t.Data))
	}
	return binary.BigEndian.Uint16(t.Data), nil
}

// Uint32 returns the TLV value as an exact-width 4-octet Integer.
func (t Field) Uint32() (uint32, error) {
	if len(t.Data) != 4 {
		return 0, fmt.Errorf("tlv %s has %d octets, want 4", t.Tag.Hex(), len(t.Data))
	}
	return binary.BigEndian.Uint32(t.Data), nil
}

// Marshal to writer.
func (t *Field) Marshal(w *ByteBuffer) {
	if len(t.Data) > 65535 {
		w.setError(fmt.Errorf("TLV length %d exceeds unsigned 16-bit maximum", len(t.Data)))
		return
	}
	// SMPP v3.4 §3.2.4.1: tag and unsigned length are always present,
	// including the zero-length alert_on_message_delivery (§5.3.2.41).
	w.Grow(4 + len(t.Data))
	w.WriteShort(int16(t.Tag))
	w.WriteShort(int16(len(t.Data)))
	_, _ = w.Write(t.Data)
}

// Unmarshal from reader.
func (t *Field) Unmarshal(b *ByteBuffer) (err error) {
	wire := b.Bytes()
	n, ok := tlvSize(wire)
	if !ok {
		return ErrBufferNotEnoughByteToRead
	}
	t.Tag = Tag(binary.BigEndian.Uint16(wire))
	t.Data = append([]byte(nil), wire[4:n]...)
	b.Next(n)
	return nil
}

func tlvSize(wire []byte) (int, bool) {
	// SMPP v3.4 §§3.1, 3.2.4.1: length is an unsigned two-octet
	// integer. Check the entire TLV before consuming any part of it.
	if len(wire) < 4 {
		return 0, false
	}
	n := 4 + int(binary.BigEndian.Uint16(wire[2:4]))
	return n, n <= len(wire)
}
