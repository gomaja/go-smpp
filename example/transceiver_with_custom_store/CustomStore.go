package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"log"
	"sync"
	"time"

	gosmpp "github.com/gomaja/go-smpp"
	"github.com/gomaja/go-smpp/pdu"
)

// CustomStore keeps a serialized snapshot until an exact Delete or Clear.
// There is no eviction. A sequence remains reserved even if its record is corrupt.
type CustomStore struct {
	mu           sync.RWMutex
	reservations map[int32][]byte
	written      map[uint64]int
	totalWritten int
}

var _ gosmpp.RequestStore = (*CustomStore)(nil)

func NewCustomStore() *CustomStore {
	return &CustomStore{reservations: make(map[int32][]byte), written: make(map[uint64]int)}
}

func (s *CustomStore) Set(ctx context.Context, request gosmpp.Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if request.PDU == nil {
		return errors.New("missing request PDU")
	}
	key := request.GetSequenceNumber()
	if _, exists := s.reservations[key]; exists {
		return gosmpp.ErrSequenceInUse
	}
	record, err := serialize(request)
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
	key := request.GetSequenceNumber()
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
	record := s.reservations[current.GetSequenceNumber()]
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
	delete(s.reservations, current.GetSequenceNumber())
	s.countWritten(current, -1)
	return true, nil
}

// Get and List have no error result. Report corrupt records and leave them
// reserved for inspection. Never return a partially decoded request.
func readRecord(key int32, record []byte) (gosmpp.Request, bool) {
	request, err := deserialize(key, record)
	if err != nil {
		log.Printf("cannot read reservation %d: %v", key, err)
		return gosmpp.Request{}, false
	}
	return request, true
}

func (s *CustomStore) Get(ctx context.Context, key int32) (gosmpp.Request, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.reservations[key]
	if ctx.Err() != nil || !ok {
		return gosmpp.Request{}, false
	}
	return readRecord(key, record)
}

func (s *CustomStore) List(ctx context.Context) []gosmpp.Request {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if ctx.Err() != nil {
		return nil
	}
	requests := make([]gosmpp.Request, 0, len(s.reservations))
	for key, record := range s.reservations {
		if ctx.Err() != nil {
			return nil
		}
		if request, ok := readRecord(key, record); ok {
			requests = append(requests, request)
		}
	}
	return requests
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

// Big endian: Owner, ID, Lineage (uint64), TimeSent and WrittenAt
// (int64 Unix seconds + uint32 nanoseconds), one SMPP frame, then CRC-32.
// Seconds and nanoseconds preserve both the zero time and the Unix epoch.
const (
	sentOffset    = 3 * 8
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

func serialize(request gosmpp.Request) ([]byte, error) {
	buf := pdu.NewBuffer(nil)
	request.Marshal(buf)
	if err := buf.Err(); err != nil {
		return nil, &pdu.EncodeError{PDU: request.PDU, Err: err}
	}
	b := make([]byte, metadataSize, metadataSize+buf.Len()+4)
	binary.BigEndian.PutUint64(b, request.Owner)
	binary.BigEndian.PutUint64(b[8:], request.ID)
	binary.BigEndian.PutUint64(b[16:], request.Lineage)
	putTimestamp(b[sentOffset:], request.TimeSent)
	putTimestamp(b[writtenOffset:], request.WrittenAt)
	b = append(b, buf.Bytes()...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b)), nil
}

func deserialize(key int32, b []byte) (gosmpp.Request, error) {
	if len(b) < metadataSize+4 || crc32.ChecksumIEEE(b[:len(b)-4]) != binary.BigEndian.Uint32(b[len(b)-4:]) {
		return gosmpp.Request{}, errors.New("corrupt request envelope")
	}
	frame := bytes.NewReader(b[metadataSize : len(b)-4])
	pd, err := pdu.Parse(frame)
	if err != nil {
		return gosmpp.Request{}, err
	}
	if frame.Len() != 0 || pd.GetSequenceNumber() != key {
		return gosmpp.Request{}, errors.New("unexpected request frame")
	}
	return gosmpp.Request{
		PDU:       pd,
		Owner:     binary.BigEndian.Uint64(b),
		ID:        binary.BigEndian.Uint64(b[8:]),
		Lineage:   binary.BigEndian.Uint64(b[16:]),
		TimeSent:  timestamp(b[sentOffset:]),
		WrittenAt: timestamp(b[writtenOffset:]),
	}, nil
}
