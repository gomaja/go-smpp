package gosmpp

import (
	"math"
	"sync"
)

type SessionID uint64

func nextSessionID() SessionID {
	for {
		if id := connectionGeneration.Add(1); id != 0 {
			return SessionID(id)
		}
	}
}

type SequenceMode uint8

const (
	SequencePreserveOrAssign SequenceMode = iota
	SequenceAlwaysAssign
)

type SequenceGenerator interface{ Next() (int32, error) }
type SequenceOption func(*MonotonicSequenceGenerator)

// MonotonicSequenceGenerator allocates SMPP v3.4 §5.1.4 sequences concurrently.
type MonotonicSequenceGenerator struct {
	mu    sync.Mutex
	next  int64
	limit int32
	wrap  bool
}

// NewSequenceGenerator starts at start (one for a nonpositive start), wrapping by default.
func NewSequenceGenerator(start int32, opts ...SequenceOption) *MonotonicSequenceGenerator {
	g := &MonotonicSequenceGenerator{next: int64(max(1, start)), limit: math.MaxInt32, wrap: true}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

func WithExhaustionLimit(limit int32) SequenceOption {
	return func(g *MonotonicSequenceGenerator) { g.limit = limit }
}

func WithWrapPolicy(allowWrap bool) SequenceOption {
	return func(g *MonotonicSequenceGenerator) { g.wrap = allowWrap }
}

func (g *MonotonicSequenceGenerator) Next() (int32, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.next > int64(g.limit) || g.next == 0 {
		if !g.wrap || g.limit < 1 {
			return 0, ErrSequenceExhausted
		}
		g.next = 1
	}
	n := g.next
	g.next++
	return int32(n), nil
}
