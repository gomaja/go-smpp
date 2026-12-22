package dlr

import (
	"fmt"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

type receiptFields interface {
	ReceiptedMessageID() (string, bool, error)
	MessageState() (pdu.MessageState, bool, error)
	NetworkErrorCode() (pdu.NetworkErrorCode, bool, error)
	MessagePayload() ([]byte, bool)
}

// FromPDU reconciles Appendix B text with the first occurrence of each
// receipt TLV (SMPP v3.4 §§5.3.2.12, 5.3.2.31–32, 5.3.2.35).
func FromPDU(p pdu.PDU, opts ParseOptions) (Receipt, error) {
	century, err := opts.century()
	if err != nil {
		return Receipt{}, err
	}
	var fields receiptFields
	var class byte
	var body []byte
	switch c := p.(type) {
	case *pdu.DeliverSM:
		if c == nil {
			return Receipt{}, ErrNotReceipt
		}
		fields, class = c, c.EsmClass
		body, err = c.Message.GetMessageData()
		if err != nil {
			return Receipt{}, err
		}
		// Decode UCS2 receipts so UTF-16BE wire text parses cleanly; keep raw
		// bytes for ASCII/8-bit/Latin-1 receipts to preserve arbitrary text:.
		if enc := c.Message.Encoding(); enc != nil && enc.DataCoding() == data.UCS2Coding && len(body) > 0 {
			if decoded, decErr := c.Message.GetMessage(); decErr == nil && len(decoded) > 0 {
				body = []byte(decoded)
			}
		}
	case *pdu.DataSM:
		if c == nil {
			return Receipt{}, ErrNotReceipt
		}
		fields, class = c, c.EsmClass
	default:
		return Receipt{}, ErrNotReceipt
	}
	// §5.2.12 encodes a message type in bits 5..2, not independent flags.
	kind := class & 0x3c
	if (opts.RequireESMClass || !opts.AllowUnmarked) && kind != data.SM_SMSC_DLV_RCPT_TYPE && kind != data.SM_INTMD_DLV_NOTIFY_TYPE {
		return Receipt{}, ErrNotReceipt
	}
	payload, present := fields.MessagePayload()
	both := present && len(body) > 0
	if len(body) == 0 {
		body = payload
	}
	var r Receipt
	if len(body) > 0 {
		r = parseText(body, century)
		if r.MessageID == "" && r.RawState == "" {
			r = Receipt{}
			r.note("text", "no receipt fields recognized")
		}
	}
	if both {
		r.note("message_payload", "short_message also present, using short_message")
	}
	id, hasID, idErr := fields.ReceiptedMessageID()
	state, hasState, stateErr := fields.MessageState()
	network, hasNetwork, networkErr := fields.NetworkErrorCode()
	if hasID || hasState || hasNetwork {
		if r.Source == SourceText {
			r.Source = SourceBoth
		} else {
			r.Source = SourceTLV
		}
	}
	if hasID {
		if idErr != nil || id == "" {
			r.note("receipted_message_id", "malformed TLV")
		} else {
			if r.MessageID != "" && r.MessageID != id {
				r.note("id", "TLV and text disagree")
			}
			if r.MessageID == "" || opts.PreferTLV {
				r.MessageID = id
			}
		}
	}
	stateFromTLV := false
	if hasState {
		if stateErr != nil {
			r.note("message_state", "malformed TLV")
		} else {
			if r.State.Valid() && r.State != state {
				r.note("stat", "TLV and text disagree")
			}
			if !r.State.Valid() || opts.PreferTLV {
				r.State = state
				stateFromTLV = true
			}
		}
	}
	if hasNetwork {
		if networkErr != nil {
			r.note("network_error_code", "malformed TLV")
		} else {
			r.NetworkError = &network
		}
	}
	if r.Source == 0 {
		return r, fmt.Errorf("%w: no text or receipt TLVs", ErrInvalidReceipt)
	}
	return r, r.validate(opts, stateFromTLV)
}
