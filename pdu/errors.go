package pdu

import "errors"

var (
	errEmbeddedTerminator         = errors.New("C-Octet string contains an embedded terminator")
	ErrInvalidPDU                 = errors.New("invalid SMPP PDU")
	ErrUnknownCommandID           = errors.New("unknown SMPP command ID")
	ErrInvalidTime                = errors.New("invalid SMPP time")
	ErrShortMessageLengthTooLarge = errors.New("short message exceeds maximum length")
	ErrUDHTooLong                 = errors.New("user data header exceeds maximum length")
)
