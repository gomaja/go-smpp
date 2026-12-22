package pdu

import (
	"github.com/gomaja/go-smpp/data"
)

// Outbind PDU is used by the SMSC to signal an ESME to originate a bind_receiver request to the SMSC.
type Outbind struct {
	base
	SystemID string
	Password Secret
}

// NewOutbind returns Outbind PDU.
func NewOutbind() PDU { return newOutbind(newBase()) }

func newOutbind(initial base) PDU {
	c := &Outbind{
		base: initial,
	}
	c.CommandID = data.OUTBIND
	return c
}

// CanResponse implements PDU interface.
func (c *Outbind) CanResponse() bool {
	return false
}

// GetResponse implements PDU interface.
func (c *Outbind) GetResponse() PDU {
	return nil
}

// Marshal implements PDU interface.
// SMPP v3.4 §3.3: support longer peer-issued credentials for interoperability.
func (c *Outbind) Marshal(b *ByteBuffer) {
	c.base.marshal(b, func(b *ByteBuffer) {
		b.Grow(len(c.SystemID) + c.Password.Len() + 2)

		_ = b.WriteCString(c.SystemID)
		_ = b.WriteCString(c.Password.Value())
	})
}

// Unmarshal implements PDU interface.
func (c *Outbind) Unmarshal(b *ByteBuffer) error {
	return c.base.unmarshal(b, func(b *ByteBuffer) (err error) {
		c.Password = Secret{}
		if c.SystemID, err = b.ReadCString(); err == nil {
			var password string
			password, err = b.ReadCString()
			c.Password = NewSecret(password)
		}
		return
	}, data.OUTBIND)
}
