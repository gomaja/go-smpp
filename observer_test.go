package gosmpp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

func BenchmarkDisabledLogging(b *testing.B) {
	for _, tc := range []struct {
		name string
		l    *slog.Logger
	}{{"nil", nil}, {"disabled", slog.New(slog.NewTextHandler(io.Discard, nil))}} {
		b.Run(tc.name, func(b *testing.B) {
			o := Observability{Logger: tc.l}
			b.ReportAllocs()
			for b.Loop() {
				o.packet(PDUEvent{})
			}
		})
	}
}

type eventRecorder struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *eventRecorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(b)
}

func (r *eventRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func TestObserverRedaction(t *testing.T) {
	const secret = "CANARY-credential-or-body"
	var buf eventRecorder
	record := func(e any) { _, _ = fmt.Fprintf(&buf, "%+v %#v", e, e) }
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	o := Observability{Logger: logger, Hooks: Hooks{OnPDU: func(e PDUEvent) { record(e) }, OnBind: func(e BindEvent) { record(e) }, OnError: func(e ErrorEvent) { record(e) }, OnRequest: func(e RequestEvent) { record(e) }}}
	cause := errors.New(secret)
	e := &RequestError{Err: cause, Outcome: OutcomeWriteError}
	record(e)
	if logger.Enabled(t.Context(), slog.LevelInfo) {
		logger.LogAttrs(t.Context(), slog.LevelInfo, "request", slog.Any("result", e))
	}
	o.failure(1, cause)
	o.packet(PDUEvent{Err: cause})
	_, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) { return nil, cause }}, Settings{Observability: o})
	require.Error(t, err)
	s, peer := testClient(t, Settings{Observability: o})
	bind := pdu.NewBindRequest(pdu.Transceiver)
	bind.Password = NewSecret(secret)
	out := pdu.NewOutbind().(*pdu.Outbind)
	out.Password = NewSecret(secret)
	msg := pdu.NewSubmitSM()
	msg.RegisterOptionalParam(pdu.NewField(pdu.TagMessagePayload, []byte(secret)))
	for _, p := range []pdu.PDU{bind, out, msg} {
		require.NoError(t, s.Submit(p))
		_ = readPacket(t, peer)
	}
	_ = peer.Close()
	_ = s.Close()
	require.NotContains(t, buf.String(), secret)
	require.Contains(t, buf.String(), "SMPP PDU")
}

func TestPartialWriteTelemetry(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	events := make(chan PDUEvent, 2)
	v := newTransceivable(NewConnection(lifecyclePartialConn{Conn: a, n: 7}), Settings{Observability: Observability{Hooks: Hooks{OnPDU: func(e PDUEvent) { events <- e }}}}, nil)
	v.start()
	defer func() { _ = v.Close() }()
	result := awaitResult(t, asyncRequest(t.Context(), v, pdu.NewSubmitSM()))
	requireOutcome(t, result, OutcomePartialWrite, true)
	event := <-events
	require.Equal(t, 7, event.Bytes)
	require.Equal(t, OutcomePartialWrite, event.Outcome)
	require.EqualValues(t, 7, v.Stats().BytesWritten)
	require.Zero(t, v.Stats().PDUsWritten)
}

func TestPDUEventTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan PDUEvent, 4)
		a, b := net.Pipe()
		defer func() { _ = b.Close() }()
		v := newTransceivable(NewConnection(a), Settings{Observability: Observability{Hooks: Hooks{OnPDU: func(e PDUEvent) { events <- e }}}}, nil)
		ch := asyncRequest(t.Context(), v, pdu.NewSubmitSM())
		synctest.Wait()
		time.Sleep(2 * time.Second)
		v.start()
		synctest.Wait()
		time.Sleep(3 * time.Second)
		req := readPacket(t, b)
		out := <-events
		require.Equal(t, 2*time.Second, out.QueueTime)
		require.Equal(t, 3*time.Second, out.IOTime)
		time.Sleep(4 * time.Second)
		writeWire(t, b, req.GetResponse())
		in := <-events
		require.Equal(t, 4*time.Second, in.RTT)
		require.Equal(t, DirectionInbound, in.Direction)
		require.NoError(t, (<-ch).err)
		require.EqualValues(t, in.Bytes, v.Stats().BytesReceived)
		require.EqualValues(t, out.Bytes, v.Stats().BytesWritten)
		_ = v.Close()
	})
}
