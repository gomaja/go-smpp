// Package multipart provides bounded text reassembly for the receive examples.
package multipart

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gomaja/go-smpp/pdu"
	"github.com/gomaja/go-sms/encoding/tpdu"
)

const maxMessages = 32
const retention = 5 * time.Minute

type referenceKind byte

const (
	udh8 referenceKind = iota
	udh16
	sar16
)

type key struct {
	source, destination pdu.Address
	reference           uint16
	referenceType       referenceKind
	coding              byte
}

type message struct {
	parts    []string
	seen     []bool
	payloads [][]byte
	count    int
	created  time.Time
}

// Receiver holds at most 32 messages of at most 255 parts each. Incomplete
// messages expire after five minutes; this is an example resource policy.
type Receiver struct {
	mu      sync.Mutex
	pending map[key]*message
}

// Add returns completed text, or ready=false while waiting for more parts.
// Invalid concatenation information is ignored and the text is returned alone.
// A decoding error returns any decoded text with ready=false; that segment is
// not retained for reassembly (TS 23.040 §§9.2.3.24.1, 9.2.3.24.8).
func (r *Receiver) Add(pd *pdu.DeliverSM) (text string, ready bool, err error) {
	text, err = pd.Message.GetMessage()
	if err != nil {
		return text, false, err
	}
	udh := pd.Message.UDH()
	header := make(tpdu.UserDataHeader, len(udh))
	for i, ie := range udh {
		header[i] = tpdu.InformationElement{ID: ie.ID, Data: ie.Data}
	}
	// Use the same last-applicable IE and reference width as GetConcatInfo
	// (TS 23.040 §§9.2.3.24, 9.2.3.24.1, 9.2.3.24.8).
	info, found := header.ConcatInfo()
	kind := udh8
	if info.Ref16Bit {
		kind = udh16
	}
	if !found {
		kind = sar16
		// SAR TLVs carry a 16-bit reference (SMPP v3.4 §§5.3.2.22–24). Valid
		// applies the bounds of TS 23.040 §9.2.3.24.8 to them: zero
		// total or sequence, or sequence > total, is ignored.
		total, sequence, reference, sar := pd.GetSARConcatInfo()
		info = tpdu.ConcatInfo{Ref: int(reference), Ref16Bit: true, Total: int(total), Seqno: int(sequence)}
		found = sar && info.Valid()
	}
	if !found {
		return text, true, nil
	}
	total, sequence, reference := info.Total, info.Seqno, uint16(info.Ref)
	if total == 1 {
		return text, true, nil
	}
	payload, err := pd.Message.GetMessageData()
	if err != nil {
		return "", false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = make(map[key]*message)
	}
	now := time.Now()
	for k, m := range r.pending {
		if now.Sub(m.created) >= retention {
			delete(r.pending, k)
		}
	}
	var coding byte
	if encoding := pd.Message.Encoding(); encoding != nil {
		coding = encoding.DataCoding()
	}
	k := key{pd.SourceAddr, pd.DestAddr, reference, kind, coding}
	m := r.pending[k]
	if m != nil && len(m.parts) != total {
		// A reused reference with a different total must not index the old buffer.
		delete(r.pending, k)
		m = nil
	}
	if m == nil {
		if len(r.pending) >= maxMessages {
			// Drop the new fragment without reporting an incomplete message.
			return "", false, nil
		}
		m = &message{
			parts:    make([]string, total),
			seen:     make([]bool, total),
			payloads: make([][]byte, total),
			created:  now,
		}
		r.pending[k] = m
	}
	i := sequence - 1
	if m.seen[i] {
		if !bytes.Equal(m.payloads[i], payload) || m.parts[i] != text {
			delete(r.pending, k)
			return "", false, errors.New("conflicting duplicate segment")
		}
		return "", false, nil
	}
	m.payloads[i] = bytes.Clone(payload)
	m.parts[i], m.seen[i] = text, true
	m.count++
	if m.count != len(m.parts) {
		return "", false, nil
	}
	delete(r.pending, k)
	return strings.Join(m.parts, ""), true, nil
}
