package pdu

import "github.com/gomaja/go-smpp/data"

// AddressRange smpp address range of src and dst.
type AddressRange struct {
	Ton          byte
	Npi          byte
	AddressRange string
}

// NewAddressRange create new AddressRange with default max length.
func NewAddressRange() AddressRange {
	d := data.DefaultAddressDefaults()
	return AddressRange{Ton: d.TON, Npi: d.NPI}
}

// NewAddressRangeWithAddr create new AddressRange.
func NewAddressRangeWithAddr(addr string) AddressRange {
	ar := NewAddressRange()
	ar.AddressRange = addr
	return ar
}

// NewAddressRangeWithTonNpi create new AddressRange with ton, npi.
func NewAddressRangeWithTonNpi(ton, npi byte) AddressRange {
	return AddressRange{Ton: ton, Npi: npi}
}

// NewAddressRangeWithTonNpiAddr returns new address with ton, npi, addr string.
func NewAddressRangeWithTonNpiAddr(ton, npi byte, addr string) AddressRange {
	ar := NewAddressRangeWithTonNpi(ton, npi)
	ar.AddressRange = addr
	return ar
}

// Unmarshal from buffer.
func (c *AddressRange) Unmarshal(b *ByteBuffer) (err error) {
	if c.Ton, err = b.ReadByte(); err == nil {
		if c.Npi, err = b.ReadByte(); err == nil {
			c.AddressRange, err = b.ReadCString()
		}
	}
	return
}

// Marshal to buffer.
// SMPP v3.4 §3.3: longer bind address ranges are supported for interoperability.
func (c *AddressRange) Marshal(b *ByteBuffer) {
	b.Grow(3 + len(c.AddressRange))

	_ = b.WriteByte(c.Ton)
	_ = b.WriteByte(c.Npi)
	_ = b.WriteCString(c.AddressRange)
}
