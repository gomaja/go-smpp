package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"sync"
	"time"

	"github.com/gomaja/go-smpp/data"

	gosmpp "github.com/gomaja/go-smpp"
	"github.com/gomaja/go-smpp/pdu"
)

// CustomStore keeps a serialized snapshot until an exact Delete or Clear.
// There is no eviction. A sequence remains reserved even if its record is corrupt.
type CustomStore struct {
	mu           sync.RWMutex
	reservations map[gosmpp.RequestKey][]byte
	written      map[uint64]int
	totalWritten int
}

var _ gosmpp.RequestStore = (*CustomStore)(nil)

func NewCustomStore() *CustomStore {
	return &CustomStore{reservations: make(map[gosmpp.RequestKey][]byte), written: make(map[uint64]int)}
}

func (s *CustomStore) Reserve(ctx context.Context, request gosmpp.Request) error {
	return s.ReserveEncoded(ctx, request, "")
}

// ReserveEncoded stores the frame supplied by the transport, if available.
func (s *CustomStore) ReserveEncoded(ctx context.Context, request gosmpp.Request, encoded string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if request.PDU == nil {
		return errors.New("missing request PDU")
	}
	key := request.Key()
	if _, exists := s.reservations[key]; exists {
		return gosmpp.ErrSequenceInUse
	}
	record, err := serialize(request, encoded)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.reservations[key] = record
	s.countWritten(request, 1)
	return nil
}

// match is called under the write lock so a replacement cannot race completion.
func (s *CustomStore) match(request gosmpp.Request) (gosmpp.Request, bool, error) {
	if request.PDU == nil {
		return gosmpp.Request{}, false, errors.New("missing request PDU")
	}
	key := request.Key()
	record, ok := s.reservations[key]
	if !ok {
		return gosmpp.Request{}, false, nil
	}
	current, err := deserialize(key, record)
	if err != nil {
		return gosmpp.Request{}, false, err
	}
	return current, current.Owner == request.Owner && current.ID == request.ID, nil
}

func (s *CustomStore) MarkWritten(ctx context.Context, request gosmpp.Request, sentAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, ok, err := s.match(request)
	if err != nil || !ok || !current.WrittenAt.IsZero() {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Update only the timestamp and checksum under the write lock. Preserve
	// the exact original frame even when parsing normalizes a wire value.
	current.WrittenAt = sentAt
	record := s.reservations[current.Key()]
	putTimestamp(record[writtenOffset:], sentAt)
	binary.BigEndian.PutUint32(record[len(record)-4:], crc32.ChecksumIEEE(record[:len(record)-4]))
	s.countWritten(current, 1)
	return true, nil
}

func (s *CustomStore) Delete(ctx context.Context, request gosmpp.Request) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, ok, err := s.match(request)
	if !ok || err != nil {
		return false, err
	}
	delete(s.reservations, current.Key())
	s.countWritten(current, -1)
	return true, nil
}

func (s *CustomStore) Get(ctx context.Context, key gosmpp.RequestKey) (gosmpp.Request, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.reservations[key]
	if !ok || ctx.Err() != nil {
		return gosmpp.Request{}, false, ctx.Err()
	}
	request, err := deserialize(key, record)
	return request, err == nil, err
}

func (s *CustomStore) List(ctx context.Context) ([]gosmpp.Request, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	requests := make([]gosmpp.Request, 0, len(s.reservations))
	for key, record := range s.reservations {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		request, err := deserialize(key, record)
		if err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	return requests, nil
}

func (s *CustomStore) Clear(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	clear(s.reservations)
	clear(s.written)
	s.totalWritten = 0
	return nil
}

func (s *CustomStore) Length(ctx context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return len(s.reservations), nil
}

func (s *CustomStore) countWritten(request gosmpp.Request, delta int) {
	if _, enquiry := request.PDU.(*pdu.EnquireLink); enquiry || request.WrittenAt.IsZero() {
		return
	}
	s.totalWritten += delta
	s.written[request.Owner] += delta
	if s.written[request.Owner] == 0 {
		delete(s.written, request.Owner)
	}
}

func (s *CustomStore) WrittenLength(ctx context.Context, excludeOwner uint64) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	count := s.totalWritten
	if excludeOwner != 0 {
		count -= s.written[excludeOwner]
	}
	return count, nil
}

// Big endian: Owner, ID, Lineage (uint64), Expected (uint32), TimeSent and WrittenAt
// (int64 Unix seconds + uint32 nanoseconds), one SMPP frame, then CRC-32.
// Seconds and nanoseconds preserve both the zero time and the Unix epoch.
const (
	sentOffset    = 3*8 + 4
	writtenOffset = sentOffset + 12
	metadataSize  = writtenOffset + 12
)

func putTimestamp(b []byte, stamp time.Time) {
	binary.BigEndian.PutUint64(b, uint64(stamp.Unix()))
	binary.BigEndian.PutUint32(b[8:], uint32(stamp.Nanosecond()))
}

func timestamp(b []byte) time.Time {
	return time.Unix(int64(binary.BigEndian.Uint64(b)), int64(binary.BigEndian.Uint32(b[8:]))).UTC()
}

func serialize(request gosmpp.Request, encoded string) ([]byte, error) {
	if encoded == "" {
		buf := pdu.NewBuffer(nil)
		request.Marshal(buf)
		if err := buf.Err(); err != nil {
			return nil, pdu.NewEncodeError(request.PDU, err)
		}
		encoded = buf.String()
	}
	b := make([]byte, metadataSize, metadataSize+len(encoded)+4)
	binary.BigEndian.PutUint64(b, request.Owner)
	binary.BigEndian.PutUint64(b[8:], request.ID)
	binary.BigEndian.PutUint64(b[16:], request.Lineage)
	binary.BigEndian.PutUint32(b[24:], uint32(request.Expected))
	putTimestamp(b[sentOffset:], request.TimeSent)
	putTimestamp(b[writtenOffset:], request.WrittenAt)
	b = append(b, encoded...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b)), nil
}

func deserialize(key gosmpp.RequestKey, b []byte) (gosmpp.Request, error) {
	if len(b) < metadataSize+4 || crc32.ChecksumIEEE(b[:len(b)-4]) != binary.BigEndian.Uint32(b[len(b)-4:]) {
		return gosmpp.Request{}, errors.New("corrupt request envelope")
	}
	frame := bytes.NewReader(b[metadataSize : len(b)-4])
	pd, err := pdu.Parse(frame)
	if err != nil {
		return gosmpp.Request{}, err
	}
	if frame.Len() != 0 || pd.GetSequenceNumber() != key.Sequence || binary.BigEndian.Uint64(b) != key.Owner {
		return gosmpp.Request{}, errors.New("unexpected request frame")
	}
	return gosmpp.Request{
		PDU:       pd,
		Expected:  data.CommandIDType(binary.BigEndian.Uint32(b[24:])),
		Owner:     binary.BigEndian.Uint64(b),
		ID:        binary.BigEndian.Uint64(b[8:]),
		Lineage:   binary.BigEndian.Uint64(b[16:]),
		TimeSent:  timestamp(b[sentOffset:]),
		WrittenAt: timestamp(b[writtenOffset:]),
	}, nil
}
