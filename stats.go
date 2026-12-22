package gosmpp

import "sync/atomic"

// MetricsSnapshot contains cumulative counters and instantaneous gauges.
type MetricsSnapshot struct {
	ConnectionsAccepted int64
	BindAttempts        int64
	BindSucceeded       int64
	BindFailed          int64
	ActiveSessions      int64
	PendingBinds        int64
	PDUsReceived        int64
	PDUsWritten         int64
	BytesReceived       int64
	BytesWritten        int64
	EncodeErrors        int64
	DecodeErrors        int64
	TransportErrors     int64
	RequestsOutstanding int64
	RequestsCompleted   int64
	RequestsExpired     int64
	RequestsAbandoned   int64
	UnexpectedResponses int64
	QueueDepth          int64
	QueueHighWater      int64
	PendingBytes        int64
	WindowFull          int64
	StoreErrors         int64
	PendingRepairs      int64
	RebindAttempts      int64
	EnquireTimeouts     int64
}

// A generation increments its own counters and the logical session or
// server aggregate. Retired transports therefore retain a stable snapshot.
type counter struct {
	atomic.Int64
	parent *counter
}

func (c *counter) Add(delta int64) int64 {
	if c.parent != nil {
		c.parent.Add(delta)
	}
	return c.Int64.Add(delta)
}

func generationMetrics(parent *metrics) *metrics {
	m := &metrics{}
	if parent != nil {
		m.PDUsReceived.parent = &parent.PDUsReceived
		m.PDUsWritten.parent = &parent.PDUsWritten
		m.BytesReceived.parent = &parent.BytesReceived
		m.BytesWritten.parent = &parent.BytesWritten
		m.EncodeErrors.parent = &parent.EncodeErrors
		m.DecodeErrors.parent = &parent.DecodeErrors
		m.TransportErrors.parent = &parent.TransportErrors
		m.RequestsOutstanding.parent = &parent.RequestsOutstanding
		m.RequestsCompleted.parent = &parent.RequestsCompleted
		m.RequestsExpired.parent = &parent.RequestsExpired
		m.RequestsAbandoned.parent = &parent.RequestsAbandoned
		m.UnexpectedResponses.parent = &parent.UnexpectedResponses
		m.PendingBytes.parent = &parent.PendingBytes
		m.WindowFull.parent = &parent.WindowFull
		m.StoreErrors.parent = &parent.StoreErrors
		m.PendingRepairs.parent = &parent.PendingRepairs
		m.EnquireTimeouts.parent = &parent.EnquireTimeouts
		m.parent = parent
	}
	return m
}

type metrics struct {
	parent              *metrics
	ConnectionsAccepted counter
	BindAttempts        counter
	BindSucceeded       counter
	BindFailed          counter
	ActiveSessions      counter
	PendingBinds        counter
	PDUsReceived        counter
	PDUsWritten         counter
	BytesReceived       counter
	BytesWritten        counter
	EncodeErrors        counter
	DecodeErrors        counter
	TransportErrors     counter
	RequestsOutstanding counter
	RequestsCompleted   counter
	RequestsExpired     counter
	RequestsAbandoned   counter
	UnexpectedResponses counter
	QueueDepth          counter
	QueueHighWater      counter
	PendingBytes        counter
	WindowFull          counter
	StoreErrors         counter
	PendingRepairs      counter
	RebindAttempts      counter
	EnquireTimeouts     counter
}

func (m *metrics) snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{}
	}
	return MetricsSnapshot{
		ConnectionsAccepted: m.ConnectionsAccepted.Load(),
		BindAttempts:        m.BindAttempts.Load(),
		BindSucceeded:       m.BindSucceeded.Load(),
		BindFailed:          m.BindFailed.Load(),
		ActiveSessions:      m.ActiveSessions.Load(),
		PendingBinds:        m.PendingBinds.Load(),
		PDUsReceived:        m.PDUsReceived.Load(),
		PDUsWritten:         m.PDUsWritten.Load(),
		BytesReceived:       m.BytesReceived.Load(),
		BytesWritten:        m.BytesWritten.Load(),
		EncodeErrors:        m.EncodeErrors.Load(),
		DecodeErrors:        m.DecodeErrors.Load(),
		TransportErrors:     m.TransportErrors.Load(),
		RequestsOutstanding: m.RequestsOutstanding.Load(),
		RequestsCompleted:   m.RequestsCompleted.Load(),
		RequestsExpired:     m.RequestsExpired.Load(),
		RequestsAbandoned:   m.RequestsAbandoned.Load(),
		UnexpectedResponses: m.UnexpectedResponses.Load(),
		QueueDepth:          m.QueueDepth.Load(),
		QueueHighWater:      m.QueueHighWater.Load(),
		PendingBytes:        m.PendingBytes.Load(),
		WindowFull:          m.WindowFull.Load(),
		StoreErrors:         m.StoreErrors.Load(),
		PendingRepairs:      m.PendingRepairs.Load(),
		RebindAttempts:      m.RebindAttempts.Load(),
		EnquireTimeouts:     m.EnquireTimeouts.Load(),
	}
}

func (m *metrics) queued() {
	if m.parent != nil {
		m.parent.queued()
	}
	n := m.QueueDepth.Add(1)
	for high := m.QueueHighWater.Load(); n > high; high = m.QueueHighWater.Load() {
		if m.QueueHighWater.CompareAndSwap(high, n) {
			break
		}
	}
}

func (m *metrics) dequeued() {
	m.QueueDepth.Add(-1)
	if m.parent != nil {
		m.parent.dequeued()
	}
}
