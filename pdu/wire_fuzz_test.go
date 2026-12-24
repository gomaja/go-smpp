package pdu

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/gomaja/go-smpp/data"
)

// SMPP v3.4 §§3.2.1, 5.1.1. Fragment the stream down to individual
// octets and independently compute how far a bounded reader may advance.
func FuzzFrameReader(f *testing.F) {
	for _, n := range []uint32{0, 15, 16, 17, 18, data.MAX_PDU_LEN, data.MAX_PDU_LEN + 1, 0x7fffffff, 0x80000000, 0xffffffff} {
		raw := benchmarkFrame(0x15, []byte{1})
		binary.BigEndian.PutUint32(raw, n)
		f.Add(raw, 0)
		f.Add(raw, 16)
	}
	f.Add([]byte{1, 2, 3}, -1)
	f.Fuzz(func(t *testing.T, raw []byte, limit int) {
		r := bytes.NewReader(raw)
		p, h, n, err := ParseFrame(iotest.OneByteReader(r), limit)
		if n != len(raw)-r.Len() || (p == nil) != (err != nil) {
			t.Fatal("inconsistent read result")
		}
		if len(raw) < 16 {
			if n != len(raw) || h != (Header{}) || !errors.Is(err, ErrIncompletePDU) {
				t.Fatal("partial header")
			}
			return
		}
		size := int64(binary.BigEndian.Uint32(raw))
		if h != ParseHeader([16]byte(raw)) {
			t.Fatal("lost complete header")
		}
		switch {
		case size < 16 || size > data.MAX_PDU_LEN || limit > 0 && size > int64(limit):
			if n != 16 || !errors.Is(err, ErrInvalidCommandLength) {
				t.Fatal("invalid length consumed payload")
			}
		case size > int64(len(raw)):
			if n != len(raw) || !errors.Is(err, ErrIncompletePDU) {
				t.Fatal("partial body")
			}
		default:
			var de *DecodeError
			if int64(n) != size || err != nil && (!errors.As(err, &de) || de.Header != h) {
				t.Fatal("lost frame boundary")
			}
		}
	})
}

// SMPP v3.4 §3.2.4.1. Check widths and order independently of Field.Unmarshal.
func FuzzTLVStream(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{4, 36, 0, 2, 1})
	f.Add([]byte{0xff, 1, 0, 0, 0xff, 1, 0, 1, 5})
	f.Add(benchmarkTLV(0x0424, make([]byte, 32768)))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > data.MAX_PDU_LEN-16 {
			return
		}
		input := bytes.Clone(raw)
		var b base
		err := b.unmarshalOptionalParam(input)
		clear(input)
		fields := b.GetOptionalParameters()
		for len(raw) >= 4 {
			size := int(binary.BigEndian.Uint16(raw[2:4]))
			if size > len(raw)-4 {
				break
			}
			if err == nil {
				if len(fields) == 0 || uint16(fields[0].Tag) != binary.BigEndian.Uint16(raw) || !bytes.Equal(fields[0].Data, raw[4:4+size]) {
					t.Fatal("TLV changed after buffer reuse")
				}
				fields = fields[1:]
			}
			raw = raw[4+size:]
		}
		if (len(raw) == 0) != (err == nil) || len(fields) != 0 {
			t.Fatal("wrong TLV boundary or partial stream committed")
		}
	})
}

func FuzzCStringAddress(f *testing.F) {
	for _, n := range []int{0, 1, 20, 21, 64, 65} {
		f.Add(bytes.Repeat([]byte{0xff}, n), byte(1), byte(1))
	}
	f.Add([]byte("a\x00b"), byte(5), byte(0))
	f.Fuzz(func(t *testing.T, raw []byte, ton, npi byte) {
		if len(raw) > data.MAX_PDU_LEN {
			return
		}
		// SMPP v3.4 §3.1.1. An unterminated C-Octet string returns
		// all remaining bytes with EOF. The address itself requires NUL.
		i := bytes.IndexByte(raw, 0)
		buf := NewBuffer(raw)
		text, err := buf.ReadCString()
		if i < 0 {
			if !errors.Is(err, io.EOF) || text != string(raw) || buf.Len() != 0 {
				t.Fatal("incorrect unterminated string")
			}
		} else if err != nil || text != string(raw[:i]) || !bytes.Equal(buf.Bytes(), raw[i+1:]) {
			t.Fatal("incorrect terminator")
		}
		address, err := NewAddressWithTonNpiAddr(ton, npi, string(raw))
		if (err == nil) != (i < 0 && len(raw) <= 64) {
			t.Fatal("address construction bounds")
		}
		wire := append([]byte{ton, npi}, raw...)
		var decoded Address
		if err := decoded.Unmarshal(NewBuffer(wire)); (err == nil) != (i >= 0) {
			t.Fatal("address termination")
		}
		if i >= 0 {
			clear(wire)
			address = decoded
			raw = raw[:i]
		} else if err != nil {
			return
		}
		out := NewBuffer(nil)
		address.Marshal(out)
		if out.Err() != nil || !bytes.Equal(out.Bytes(), append(append([]byte{ton, npi}, raw...), 0)) {
			t.Fatal("address changed")
		}
	})
}

// Keep command_length valid while the fuzzer changes the body. Public
// Unmarshal must detach strings, message data, UDH elements and TLVs.
func FuzzMessageCodec(f *testing.F) {
	for _, tc := range specificationBodies() {
		switch tc.id {
		case 4, 5, 0x21:
			f.Add(byte(tc.id), []byte(tc.body))
		}
	}
	f.Add(byte(4), benchmarkSubmitSM()[16:])
	f.Add(byte(5), benchmarkDeliverSM()[16:])
	f.Fuzz(func(t *testing.T, command byte, body []byte) {
		if len(body) > data.MAX_PDU_LEN-16 {
			return
		}
		id := data.SUBMIT_MULTI
		switch command {
		case 4:
			id = data.SUBMIT_SM
		case 5:
			id = data.DELIVER_SM
		}
		wire := benchmarkFrame(uint32(id), body)
		input := bytes.Clone(wire)
		p, err := CreatePDUFromCmdID(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Unmarshal(NewBuffer(input)); err != nil {
			return
		}
		clear(input)
		out := NewBuffer(nil)
		p.Marshal(out)
		if out.Err() != nil || !bytes.Equal(out.Bytes(), wire) {
			t.Fatalf("%T changed after input reuse", p)
		}
	})
}

func FuzzPDURoundTrip(f *testing.F) {
	for _, tc := range specificationBodies() {
		f.Add(tc.id, uint32(0), []byte(tc.body))
	}
	f.Add(uint32(0x80000004), uint32(8), []byte("ignored"))
	f.Fuzz(func(t *testing.T, id, status uint32, body []byte) {
		if len(body) > data.MAX_PDU_LEN-16 {
			return
		}
		wire := benchmarkFrame(id, body)
		binary.BigEndian.PutUint32(wire[8:], status)
		p, err := Parse(bytes.NewReader(wire))
		if err != nil {
			return
		}
		if p.CanResponse() {
			reply := p.GetResponse()
			if reply == nil || uint32(reply.GetHeader().CommandID) != id|0x80000000 || reply.GetSequenceNumber() != 7 {
				t.Fatal("response pairing")
			}
		}
		// SMPP v5 §3.2.1.3. Normalize failed responses and tolerated
		// missing response terminators once, then require stable bytes.
		out := NewBuffer(nil)
		p.Marshal(out)
		if out.Err() != nil {
			if len(wire) != data.MAX_PDU_LEN || !trailingResponseString(p) || out.Len() != 0 || !errors.Is(out.Err(), ErrEncode) {
				t.Fatal(out.Err())
			}
			return
		}
		again, err := Parse(bytes.NewReader(out.Bytes()))
		if err != nil || int(again.GetHeader().CommandLength) != out.Len() || uint32(again.GetHeader().CommandStatus) != status || uint32(again.GetHeader().CommandID) != id || again.GetSequenceNumber() != 7 {
			t.Fatal("header changed")
		}
		check := NewBuffer(nil)
		again.Marshal(check)
		if check.Err() != nil || !bytes.Equal(check.Bytes(), out.Bytes()) {
			t.Fatal("unstable PDU")
		}
	})
}
