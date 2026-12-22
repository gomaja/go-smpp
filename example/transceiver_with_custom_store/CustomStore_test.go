package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	gosmpp "github.com/gomaja/go-smpp"
	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

func TestCustomStorePreservesRequestTimestamp(t *testing.T) {
	store := NewCustomStore()
	request := gosmpp.Request{PDU: pdu.NewEnquireLink(), TimeSent: time.Unix(123456789, 987654321)}
	if err := store.Reserve(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	stored, ok, _ := store.Get(context.Background(), request.Key())
	if !ok {
		t.Fatal("stored request is missing")
	}
	if !stored.TimeSent.Equal(request.TimeSent) {
		t.Errorf("stored timestamp = %v, want %v", stored.TimeSent, request.TimeSent)
	}
}

func TestCustomStoreRejectsEncodingFailureWithoutAddingRequest(t *testing.T) {
	store := NewCustomStore()
	request := gosmpp.Request{PDU: pdu.NewEnquireLink(), TimeSent: time.Unix(123456789, 0)}
	if err := store.Reserve(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	invalid := pdu.NewSubmitSM().(*pdu.SubmitSM)
	invalid.SetSequenceNumber(request.GetSequenceNumber() + 1)
	invalid.ServiceType = "invalid\x00service"
	if err := store.Reserve(context.Background(), gosmpp.Request{PDU: invalid, TimeSent: request.TimeSent}); !errors.Is(err, pdu.ErrEncode) {
		t.Errorf("Set error = %v, want encoding error", err)
	}
	stored, ok, _ := store.Get(context.Background(), request.Key())
	if !ok {
		t.Fatal("encoding failure replaced the valid request with corrupt data")
	}
	if length, err := store.Length(context.Background()); err != nil || length != 1 {
		t.Errorf("encoding failure added reservation: length=%d error=%v", length, err)
	}
	if _, ok := stored.PDU.(*pdu.EnquireLink); !ok {
		t.Errorf("encoding failure replaced the valid request with %T", stored.PDU)
	}
}

func TestCustomStoreListReportsCorruptEntry(t *testing.T) {
	store := NewCustomStore()
	request := gosmpp.Request{PDU: pdu.NewEnquireLink(), TimeSent: time.Unix(123456789, 0)}
	if err := store.Reserve(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	store.reservations[gosmpp.RequestKey{Sequence: -1}] = []byte{0xff}
	requests, err := store.List(context.Background())
	if err == nil || requests != nil {
		t.Errorf("List returned invalid reservations: %+v", requests)
	}
}

func TestCustomStoreClearRemovesRetainedReservations(t *testing.T) {
	store := NewCustomStore()
	request := gosmpp.Request{PDU: pdu.NewEnquireLink(), TimeSent: time.Now(), Owner: 67, ID: 71}
	if err := store.Reserve(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.Get(context.Background(), request.Key()); ok {
		t.Error("Clear retained a pending reservation")
	}
	if length, err := store.Length(context.Background()); err != nil || length != 0 {
		t.Errorf("Length after Clear = %d, %v", length, err)
	}
	if requests, _ := store.List(context.Background()); len(requests) != 0 {
		t.Errorf("List after Clear = %+v", requests)
	}
	if removed, err := store.Delete(context.Background(), request); err != nil || removed {
		t.Errorf("Delete after Clear = %t, %v", removed, err)
	}
}

func TestCustomStorePreservesReservationMetadata(t *testing.T) {
	store := NewCustomStore()
	request := gosmpp.Request{
		PDU:      pdu.NewEnquireLink(),
		TimeSent: time.Now(),
		Owner:    1<<63 + 17,
		ID:       1<<63 + 99,
	}
	if err := store.Reserve(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	stored, ok, _ := store.Get(context.Background(), request.Key())
	if !ok || stored.Owner != request.Owner || stored.ID != request.ID || !stored.TimeSent.Equal(request.TimeSent) {
		t.Fatalf("serialized reservation = %+v, want %+v", stored, request)
	}
	listed, _ := store.List(context.Background())
	if len(listed) != 1 || listed[0].Owner != request.Owner || listed[0].ID != request.ID || !listed[0].TimeSent.Equal(request.TimeSent) {
		t.Errorf("listed reservation = %+v, want %+v", listed, request)
	}
	removed, err := store.Delete(context.Background(), request)
	if err != nil || !removed {
		t.Errorf("delete original reservation after serialization = %t, %v", removed, err)
	}
}

func TestCustomStoreConditionalDeletePreservesReplacement(t *testing.T) {
	changes := []struct {
		name   string
		change func(*gosmpp.Request)
	}{
		{name: "connection owner", change: func(request *gosmpp.Request) { request.Owner++ }},
		{name: "reservation ID", change: func(request *gosmpp.Request) { request.ID++ }},
	}
	for _, change := range changes {
		t.Run(change.name, func(t *testing.T) {
			store := NewCustomStore()
			original := gosmpp.Request{PDU: pdu.NewEnquireLink(), TimeSent: time.Unix(123456789, 0), Owner: 3, ID: 4}
			if err := store.Reserve(context.Background(), original); err != nil {
				t.Fatal(err)
			}
			if removed, err := store.Delete(context.Background(), original); err != nil || !removed {
				t.Fatalf("remove original before replacement = %t, %v", removed, err)
			}
			replacement := original
			change.change(&replacement)
			if err := store.Reserve(context.Background(), replacement); err != nil {
				t.Fatal(err)
			}
			removed, err := store.Delete(context.Background(), original)
			if err != nil || removed {
				t.Errorf("stale reservation removed replacement = %t, %v", removed, err)
			}
			stored, ok, _ := store.Get(context.Background(), replacement.Key())
			if !ok || stored.Owner != replacement.Owner || stored.ID != replacement.ID || !stored.TimeSent.Equal(replacement.TimeSent) {
				t.Fatalf("replacement was lost: %+v", stored)
			}
			removed, err = store.Delete(context.Background(), replacement)
			if err != nil || !removed {
				t.Errorf("current reservation removal = %t, %v", removed, err)
			}
			removed, err = store.Delete(context.Background(), replacement)
			if err != nil || removed {
				t.Errorf("absent reservation removal = %t, %v", removed, err)
			}
		})
	}
}

func TestCustomStoreConditionalDeleteHasOneWinner(t *testing.T) {
	store := NewCustomStore()
	request := gosmpp.Request{PDU: pdu.NewEnquireLink(), TimeSent: time.Now(), Owner: 31, ID: 47}
	if err := store.Reserve(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	type result struct {
		removed bool
		err     error
	}
	const contenders = 64
	start := make(chan struct{})
	results := make(chan result, contenders)
	var workers sync.WaitGroup
	workers.Add(contenders)
	for range contenders {
		copiedStore := store
		go func() {
			defer workers.Done()
			<-start
			removed, err := copiedStore.Delete(context.Background(), request)
			results <- result{removed: removed, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	winners := 0
	for result := range results {
		if result.err != nil {
			t.Errorf("conditional deletion: %v", result.err)
		}
		if result.removed {
			winners++
		}
	}
	if winners != 1 {
		t.Errorf("completion winners = %d, want exactly one", winners)
	}
}

func TestSerializedReservationSnapshot(t *testing.T) {
	ctx := t.Context()
	s := NewCustomStore()
	submit := pdu.NewSubmitSM().(*pdu.SubmitSM)
	submit.ServiceType = "text"
	r := gosmpp.Request{PDU: submit, Expected: data.SUBMIT_SM_RESP, Owner: 1<<63 + 1, ID: 1<<63 + 2, Lineage: 1<<63 + 3, TimeSent: time.Unix(0, 0)}
	if err := s.Reserve(ctx, r); err != nil {
		t.Fatal(err)
	}
	submit.ServiceType = "other"
	key := r.Key()
	first, ok, _ := s.Get(ctx, key)
	if !ok || !first.WrittenAt.IsZero() || first.PDU.(*pdu.SubmitSM).ServiceType != "text" {
		t.Fatalf("bad pending snapshot: %+v", first)
	}
	first.PDU.(*pdu.SubmitSM).ServiceType = "edit"
	written := time.Unix(15, 123456789)
	if ok, err := s.MarkWritten(ctx, r, written); err != nil || !ok {
		t.Fatalf("mark written: %t, %v", ok, err)
	}
	got, ok, _ := s.Get(ctx, key)
	if !ok || got.Expected != r.Expected || got.Owner != r.Owner || got.ID != r.ID || got.Lineage != r.Lineage || !got.TimeSent.Equal(r.TimeSent) || !got.WrittenAt.Equal(written) || got.PDU.(*pdu.SubmitSM).ServiceType != "text" {
		t.Fatalf("bad written snapshot: %+v", got)
	}
}

func TestCorruptRecordRemainsReserved(t *testing.T) {
	s := NewCustomStore()
	ctx := t.Context()
	r := gosmpp.Request{PDU: pdu.NewSubmitSM(), Owner: 1, ID: 2}
	if err := s.Reserve(ctx, r); err != nil {
		t.Fatal(err)
	}
	key := r.Key()
	record := s.reservations[key]
	for i := range record {
		if _, err := deserialize(key, record[:i]); err == nil {
			t.Fatalf("accepted truncated record of %d bytes", i)
		}
	}
	record[0] ^= 1
	if _, ok, err := s.Get(ctx, key); ok || err == nil {
		t.Fatal("corrupt read succeeded")
	}
	if ok, err := s.MarkWritten(ctx, r, time.Now()); ok || err == nil {
		t.Fatal("corrupt mark succeeded")
	}
	if ok, err := s.Delete(ctx, r); ok || err == nil {
		t.Fatal("corrupt delete succeeded")
	}
	if err := s.Reserve(ctx, r); !errors.Is(err, gosmpp.ErrSequenceInUse) {
		t.Fatalf("lost reservation: %v", err)
	}
}

func TestCanceledOperationsPreserveReservation(t *testing.T) {
	s := NewCustomStore()
	r := gosmpp.Request{PDU: pdu.NewSubmitSM()}
	if err := s.Reserve(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rows, listErr := s.List(ctx)
	if _, ok, err := s.Get(ctx, r.Key()); ok || err == nil || rows != nil || listErr == nil {
		t.Fatal("canceled read")
	}
	if ok, err := s.MarkWritten(ctx, r, time.Now()); ok || !errors.Is(err, context.Canceled) {
		t.Fatal("canceled mark")
	}
	if ok, err := s.Delete(ctx, r); ok || !errors.Is(err, context.Canceled) {
		t.Fatal("canceled delete")
	}
	if err := s.Clear(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled clear")
	}
	if _, err := s.Length(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled length")
	}
	if got, ok, _ := s.Get(t.Context(), r.Key()); !ok || !got.WrittenAt.IsZero() {
		t.Fatal("reservation changed")
	}
}
