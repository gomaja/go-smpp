package pdu

import (
	"github.com/gomaja/go-smpp/data"
)

// SubmitMultiResp PDU.
type SubmitMultiResp struct {
	base
	MessageID     string
	UnsuccessSMEs UnsuccessSMEs
}

// NewSubmitMultiResp returns new SubmitMultiResp.
func NewSubmitMultiResp() PDU {
	c := &SubmitMultiResp{
		base:          newEmptyBase(),
		MessageID:     data.DFLT_MSGID,
		UnsuccessSMEs: NewUnsuccessSMEs(),
	}
	c.CommandID = data.SUBMIT_MULTI_RESP
	return c
}

// NewSubmitMultiRespFromReq returns new SubmitMultiResp.
func NewSubmitMultiRespFromReq(req *SubmitMulti) PDU {
	c := NewSubmitMultiResp().(*SubmitMultiResp)
	if req != nil {
		c.SequenceNumber = req.SequenceNumber
	}
	return c
}

// CanResponse implements PDU interface.
func (c *SubmitMultiResp) CanResponse() bool {
	return false
}

// GetResponse implements PDU interface.
func (c *SubmitMultiResp) GetResponse() PDU {
	return nil
}

// Marshal implements PDU interface.
// SMPP v3.4 §4.5.2 Table 4-16: message_id maximum is 65 with NUL.
func (c *SubmitMultiResp) Marshal(b *ByteBuffer) {
	c.base.marshal(b, func(b *ByteBuffer) {
		b.Grow(len(c.MessageID) + 1)

		_ = b.WriteCString(c.MessageID)
		c.UnsuccessSMEs.Marshal(b)
	})
}

// Unmarshal implements PDU interface.
func (c *SubmitMultiResp) Unmarshal(b *ByteBuffer) error {
	c.MessageID = ""
	c.UnsuccessSMEs = UnsuccessSMEs{l: []UnsuccessSME{}}
	return c.base.unmarshal(b, func(b *ByteBuffer) (err error) {
		if c.MessageID, err = b.ReadCString(); err == nil {
			err = c.UnsuccessSMEs.Unmarshal(b)
		}
		return
	}, data.SUBMIT_MULTI_RESP)
}
