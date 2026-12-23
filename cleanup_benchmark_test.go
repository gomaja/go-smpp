package gosmpp

import (
	"fmt"
	"testing"
	"time"
)

// Each writer checks the cleanup hint once per tick. The shared store
// also has one retired generation per still-open lineage.
func BenchmarkSessionCleanup(b *testing.B) {
	for _, kind := range []string{"private", "shared"} {
		for _, size := range []int{1, 16, 64, 256} {
			b.Run(fmt.Sprintf("%s/%d", kind, size), func(b *testing.B) {
				cfg := Settings{WindowedRequestTracking: &WindowedRequestTracking{MaxWindowSize: 1, StoreAccessTimeOut: time.Second}}
				store := NewDefaultStore()
				writers := make([]*transmittable, size)
				for i := range writers {
					if kind == "private" {
						store = NewDefaultStore()
					}
					w := newTransmittable(nil, cfg, store)
					w.trackRequestOwner()
					writers[i] = w
					b.Cleanup(w.retireRequestOwner)
					b.Cleanup(w.cancelStore)
					if kind == "shared" {
						owner := uint64(nextSessionID())
						indexRetired(store, owner, w.lineage)
						b.Cleanup(func() { unindexRetired(store, owner) })
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					for _, w := range writers {
						if w.pendingStoreCleanup() {
							b.Fatal("unexpected pending cleanup")
						}
					}
				}
			})
		}
	}
}

func TestSharedCleanupTracksFinalClose(t *testing.T) {
	a, b := NewDefaultStore(), NewDefaultStore()
	first, second := newTransmittable(nil, Settings{}, a), newTransmittable(nil, Settings{}, b)
	defer first.cancelStore()
	defer second.cancelStore()
	l := &requestLineage{id: 1}
	// Keep an unrelated lineage open so removing the last owner of l
	// must clear its hint even though the store index survives.
	indexRetired(a, 4, &requestLineage{id: 2})
	defer unindexRetired(a, 4)
	indexRetired(a, 1, l)
	indexRetired(a, 2, l)
	indexRetired(b, 3, l)
	defer unindexRetired(a, 1)
	defer unindexRetired(a, 2)
	defer unindexRetired(b, 3)
	check := func(w *transmittable, ready bool) {
		t.Helper()
		list := w.closedStoreLineages()
		if w.pendingStoreCleanup() != ready || (ready && (len(list) != 1 || list[0] != l)) || (!ready && len(list) != 0) {
			t.Fatalf("cleanup hint or lineage list disagrees with ready=%t", ready)
		}
	}
	check(first, false)
	check(second, false)
	unindexRetired(b, 3)
	l.markLineageClosed()
	l.markLineageClosed()
	check(first, true)
	check(second, false)
	indexRetired(b, 3, l)
	check(second, true)
	unindexRetired(a, 1)
	check(first, true)
	unindexRetired(a, 2)
	check(first, false)
	check(second, true)
}
