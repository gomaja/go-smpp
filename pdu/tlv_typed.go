package pdu

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/gomaja/go-smpp/data"
)

// CString decodes exactly one terminated C-Octet String (SMPP v3.4 §3.1.1).
func (f Field) CString() (string, error) {
	if len(f.Data) == 0 || bytes.IndexByte(f.Data, 0) != len(f.Data)-1 {
		return "", fmt.Errorf("tlv %s: invalid C-Octet String", f.Tag.Hex())
	}
	return string(f.Data[:len(f.Data)-1]), nil
}

func NewFieldCString(tag Tag, s string) (Field, error) {
	if strings.IndexByte(s, 0) >= 0 {
		return Field{}, errEmbeddedTerminator
	}
	if len(s) >= 65535 {
		return Field{}, errors.New("C-Octet String exceeds TLV length")
	}
	b := make([]byte, len(s)+1)
	copy(b, s)
	return Field{Tag: tag, Data: b}, nil
}

// MessageState is the v3.4 state in §§5.2.28 and 5.3.2.35.
type MessageState uint8

const (
	MessageStateEnRoute       MessageState = data.SM_STATE_EN_ROUTE
	MessageStateDelivered     MessageState = data.SM_STATE_DELIVERED
	MessageStateExpired       MessageState = data.SM_STATE_EXPIRED
	MessageStateDeleted       MessageState = data.SM_STATE_DELETED
	MessageStateUndeliverable MessageState = data.SM_STATE_UNDELIVERABLE
	MessageStateAccepted      MessageState = data.SM_STATE_ACCEPTED
	MessageStateUnknown       MessageState = data.SM_STATE_UNKNOWN
	MessageStateRejected      MessageState = data.SM_STATE_REJECTED
)

func (m MessageState) Valid() bool { return m >= MessageStateEnRoute && m <= MessageStateRejected }
func (m MessageState) String() string {
	if !m.Valid() {
		return fmt.Sprintf("MessageState(%d)", m)
	}
	return [...]string{"", "ENROUTE", "DELIVERED", "EXPIRED", "DELETED", "UNDELIVERABLE", "ACCEPTED", "UNKNOWN", "REJECTED"}[m]
}
func NewFieldMessageState(m MessageState) Field { return NewFieldUint8(TagMessageStateOption, byte(m)) }
func (f Field) MessageState() (MessageState, error) {
	if f.Tag != TagMessageStateOption {
		return 0, errors.New("expected message_state tag")
	}
	n, err := f.Uint8()
	if err != nil {
		return 0, err
	}
	state := MessageState(n)
	if !state.Valid() {
		return state, fmt.Errorf("invalid message_state %d", n)
	}
	return state, nil
}

// NetworkErrorCode carries the network's two-octet code in network order
// (SMPP v3.4 §5.3.2.31).
type NetworkErrorCode struct {
	NetworkType byte
	ErrorCode   uint16
}

func NewFieldNetworkErrorCode(n NetworkErrorCode) Field {
	return Field{Tag: TagNetworkErrorCode, Data: binary.BigEndian.AppendUint16([]byte{n.NetworkType}, n.ErrorCode)}
}
func (f Field) NetworkErrorCode() (NetworkErrorCode, error) {
	if f.Tag != TagNetworkErrorCode || len(f.Data) != 3 {
		return NetworkErrorCode{}, errors.New("expected three-octet network_error_code")
	}
	return NetworkErrorCode{f.Data[0], binary.BigEndian.Uint16(f.Data[1:])}, nil
}

// CallbackNumber retains the original digit octets (0 for DTMF, 1 for ASCII).
// SMPP v3.4 §5.3.2.36 limits the entire value to 4..19 octets.
type CallbackNumber struct {
	DigitMode, TON, NPI byte
	Digits              []byte
}

func (n CallbackNumber) valid() bool {
	return n.DigitMode <= 1 && len(n.Digits) >= 1 && len(n.Digits) <= 16
}
func NewFieldCallbackNumber(n CallbackNumber) (Field, error) {
	if !n.valid() {
		return Field{}, errors.New("invalid callback_num")
	}
	return Field{Tag: TagCallbackNum, Data: append([]byte{n.DigitMode, n.TON, n.NPI}, n.Digits...)}, nil
}
func (f Field) CallbackNumber() (CallbackNumber, error) {
	if f.Tag != TagCallbackNum || len(f.Data) < 4 {
		return CallbackNumber{}, errors.New("invalid callback_num")
	}
	n := CallbackNumber{f.Data[0], f.Data[1], f.Data[2], f.Data[3:]}
	if !n.valid() {
		return CallbackNumber{}, errors.New("invalid callback_num")
	}
	n.Digits = bytes.Clone(n.Digits)
	return n, nil
}

// Each typed lookup uses the first occurrence, including malformed ones.
func lookup[T any](c *base, tag Tag, decode func(Field) (T, error)) (T, bool, error) {
	f, ok := c.GetOptionalParam(tag)
	if !ok {
		var zero T
		return zero, false, nil
	}
	v, err := decode(f)
	return v, true, err
}

func (c *base) MessageState() (MessageState, bool, error) {
	return lookup(c, TagMessageStateOption, Field.MessageState)
}
func (c *base) NetworkErrorCode() (NetworkErrorCode, bool, error) {
	return lookup(c, TagNetworkErrorCode, Field.NetworkErrorCode)
}
func (c *base) ReceiptedMessageID() (string, bool, error) {
	return lookup(c, TagReceiptedMessageID, Field.CString)
}
func (c *base) SCInterfaceVersion() (byte, bool, error) {
	return lookup(c, TagScInterfaceVersion, Field.Uint8)
}
func (c *base) SourcePort() (uint16, bool, error) { return lookup(c, TagSourcePort, Field.Uint16) }
func (c *base) DestinationPort() (uint16, bool, error) {
	return lookup(c, TagDestinationPort, Field.Uint16)
}
func (c *base) USSDServiceOp() (byte, bool, error) { return lookup(c, TagUssdServiceOp, Field.Uint8) }

// CongestionState preserves the raw octet. The v5 profile enforces §4.8.4.18.
type CongestionState uint8

func (v CongestionState) Valid() bool { return v <= 100 }
func (c *base) CongestionState() (uint8, bool, error) {
	return lookup(c, TagCongestionState, Field.Uint8)
}

// MessagePayload returns an owned copy, including a true presence flag for
// a zero-length parameter (SMPP v3.4 §5.3.2.32).
func (c *base) MessagePayload() ([]byte, bool) {
	f, ok := c.GetOptionalParam(TagMessagePayload)
	return bytes.Clone(f.Data), ok
}

// SAR combines the three segmentation TLVs (SMPP v3.4 §§5.3.2.22–24).
type SAR struct {
	Reference       uint16
	Total, Sequence uint8
}

func (s SAR) Valid() bool { return s.Total >= 1 && s.Sequence >= 1 && s.Sequence <= s.Total }

var errIncompleteSAR = errors.New("incomplete SAR parameters")
var errInvalidSAR = errors.New("invalid SAR sequence or total")

func (c *base) SAR() (SAR, bool, error) {
	ref, r, re := lookup(c, TagSarMsgRefNum, Field.Uint16)
	total, t, te := lookup(c, TagSarTotalSegments, Field.Uint8)
	seq, q, se := lookup(c, TagSarSegmentSeqnum, Field.Uint8)
	if !r && !t && !q {
		return SAR{}, false, nil
	}
	if !r || !t || !q {
		return SAR{}, true, errIncompleteSAR
	}
	if err := errors.Join(re, te, se); err != nil {
		return SAR{}, true, err
	}
	s := SAR{ref, total, seq}
	if !s.Valid() {
		return s, true, errInvalidSAR
	}
	return s, true, nil
}

// SetSAR updates first occurrences in place and appends missing parameters.
func (c *base) SetSAR(s SAR) error {
	if !s.Valid() {
		return errInvalidSAR
	}
	c.RegisterOptionalParam(NewFieldUint16(TagSarMsgRefNum, s.Reference))
	c.RegisterOptionalParam(NewFieldUint8(TagSarTotalSegments, s.Total))
	c.RegisterOptionalParam(NewFieldUint8(TagSarSegmentSeqnum, s.Sequence))
	return nil
}
