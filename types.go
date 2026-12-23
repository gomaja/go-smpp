package gosmpp

import (
	"github.com/gomaja/go-smpp/pdu"
)

// PDUCallback handles received PDU.
type PDUCallback func(pdu pdu.PDU, responded bool)

// AllPDUCallback returns a response or nil and whether to close the bind.
// Returning a request triggers OnSubmitError and, when a reply is expected,
// a header-only ESME_RSYSERR response. Use Submit to send a new request.
type AllPDUCallback func(pdu pdu.PDU) (responsePdu pdu.PDU, closeBind bool)

// PDUErrorCallback notifies fail-to-submit PDU with along error.
type PDUErrorCallback func(pdu pdu.PDU, err error)

// ErrorCallback notifies happened error while reading PDU.
type ErrorCallback func(error)

// ClosedCallback notifies closed event due to State.
type ClosedCallback func(State)

// RebindCallback notifies rebind event due to State.
type RebindCallback func()
