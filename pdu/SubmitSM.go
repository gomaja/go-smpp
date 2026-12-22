package pdu

import (
	"github.com/gomaja/go-smpp/data"
)

// SubmitSM PDU is used by an ESME to submit a short message to the SMSC for onward
// transmission to a specified short message entity (SME). The submit_sm PDU does
// not support the transaction message mode.
type SubmitSM struct {
	base
	ServiceType          string
	SourceAddr           Address
	DestAddr             Address
	EsmClass             byte
	ProtocolID           byte
	PriorityFlag         byte
	ScheduleDeliveryTime string // not used
	ValidityPeriod       string // not used
	RegisteredDelivery   byte
	ReplaceIfPresentFlag byte // not used
	Message              ShortMessage
}

// NewSubmitSM returns SubmitSM PDU.
func NewSubmitSM() PDU { return newSubmitSM(newBase()) }

func newSubmitSM(initial base) PDU {
	message, _ := NewShortMessage("")
	c := &SubmitSM{
		base:                 initial,
		ServiceType:          data.DFLT_SRVTYPE,
		SourceAddr:           NewAddress(),
		DestAddr:             NewAddress(),
		EsmClass:             data.DFLT_ESM_CLASS,
		ProtocolID:           data.DFLT_PROTOCOLID,
		PriorityFlag:         data.DFLT_PRIORITY_FLAG,
		ScheduleDeliveryTime: data.DFLT_SCHEDULE,
		ValidityPeriod:       data.DFLT_VALIDITY,
		RegisteredDelivery:   data.DFLT_REG_DELIVERY,
		ReplaceIfPresentFlag: data.DFLT_REPLACE_IFP,
		Message:              message,
	}
	c.CommandID = data.SUBMIT_SM
	return c
}

// CanResponse implements PDU interface.
func (c *SubmitSM) CanResponse() bool {
	return true
}

// GetResponse implements PDU interface.
func (c *SubmitSM) GetResponse() PDU {
	return NewSubmitSMRespFromReq(c)
}

// ShouldSplit reports whether the message exceeds its single-part budget.
func (c *SubmitSM) ShouldSplit() bool { return c.Message.ShouldSplit() }

// Split uses the default SplitOptions.
func (c *SubmitSM) Split() ([]*SubmitSM, error) { return c.SplitWithOptions(SplitOptions{}) }

// SplitWithOptions returns the source when it fits and needs no TLV changes.
// Rebuilt PDUs
// have fresh sequence numbers, an independent UDH and no stale SAR tags.
func (c *SubmitSM) SplitWithOptions(opts SplitOptions) ([]*SubmitSM, error) {
	messages, err := c.splitMessages(&c.Message, opts)
	if err != nil {
		return nil, err
	}
	if len(messages) == 1 && messages[0] == &c.Message {
		return []*SubmitSM{c}, nil
	}
	parts := make([]*SubmitSM, len(messages))
	for i, msg := range messages {
		part := *c
		part.base = c.baseForSplitPart()
		part.Message = *msg
		if len(msg.udHeader) > 0 {
			part.EsmClass |= data.SM_UDH_GSM
		}
		parts[i] = &part
	}
	return parts, nil
}

// Marshal implements PDU interface.
// SMPP v3.4 §4.4.1 Table 4-10: C-Octet maxima include NUL.
func (c *SubmitSM) Marshal(b *ByteBuffer) {
	// Keep the derived CommandLength local for concurrent Marshal calls.
	frame := c.base
	frame.marshal(b, func(b *ByteBuffer) {
		b.Grow(len(c.ServiceType) + len(c.ScheduleDeliveryTime) + len(c.ValidityPeriod) + 10)

		_ = b.WriteCString(c.ServiceType)
		c.SourceAddr.Marshal(b)
		c.DestAddr.Marshal(b)
		// SMPP v3.4 §5.2.12 and TS 23.040 §9.2.3.24.
		esmClass := c.EsmClass
		if len(c.Message.udHeader) > 0 || len(c.Message.ignoredUDH) > 0 {
			esmClass |= data.SM_UDH_GSM
		}
		_ = b.WriteByte(esmClass)
		_ = b.WriteByte(c.ProtocolID)
		_ = b.WriteByte(c.PriorityFlag)
		_ = b.WriteCString(c.ScheduleDeliveryTime)
		_ = b.WriteCString(c.ValidityPeriod)
		_ = b.WriteByte(c.RegisteredDelivery)
		_ = b.WriteByte(c.ReplaceIfPresentFlag)
		if err := c.Message.validateUDHI(esmClass&data.SM_UDH_GSM != 0); err != nil {
			b.setError(err)
			return
		}
		_ = c.Message.Marshal(b)
	})
}

// Unmarshal implements PDU interface.
func (c *SubmitSM) Unmarshal(b *ByteBuffer) error {
	return c.base.unmarshal(b, func(b *ByteBuffer) (err error) {
		if c.ServiceType, err = b.ReadCString(); err == nil {
			if err = c.SourceAddr.unmarshal(b, data.ESME_RINVSRCADR); err == nil {
				if err = c.DestAddr.unmarshal(b, data.ESME_RINVDSTADR); err == nil {
					if c.EsmClass, err = b.ReadByte(); err == nil {
						if c.ProtocolID, err = b.ReadByte(); err == nil {
							if c.PriorityFlag, err = b.ReadByte(); err == nil {
								if c.ScheduleDeliveryTime, err = b.ReadCString(); err == nil {
									if c.ValidityPeriod, err = b.ReadCString(); err == nil {
										if c.RegisteredDelivery, err = b.ReadByte(); err == nil {
											if c.ReplaceIfPresentFlag, err = b.ReadByte(); err == nil {
												err = c.Message.Unmarshal(b, (c.EsmClass&data.SM_UDH_GSM) > 0)
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
		return
	}, data.SUBMIT_SM)
}
