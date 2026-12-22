package gosmpp

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

func TestSessionValidationPrecedesDial(t *testing.T) {
	c := lifecycleConnector{connect: func() (*Connection, error) { t.Fatal("dial before validation"); return nil, nil }}
	for _, cfg := range []Settings{
		{ReadTimeout: -1}, {WriteTimeout: -1}, {CleanupTimeout: -1}, {MaxPendingBytes: -1}, {MaxUnresolvedRequests: -1}, {ReadBufferSize: -1}, {SubmitQueueSize: -1},
		{ReadTimeout: time.Second, Keepalive: KeepaliveSettings{Interval: time.Second}},
		{Keepalive: KeepaliveSettings{MaxMissed: -1}}, {Keepalive: KeepaliveSettings{Interval: -1}}, {Keepalive: KeepaliveSettings{ResponseLimit: -1}},
		{Rebind: RebindPolicy{Jitter: 1.1}}, {Rebind: RebindPolicy{Multiplier: 0.1}}, {Rebind: RebindPolicy{InitialDelay: -1}}, {Rebind: RebindPolicy{MaximumDelay: -1}},
		{Rebind: RebindPolicy{StableAfter: -1}}, {Rebind: RebindPolicy{MaxAttempts: -1}},
		{WindowedRequestTracking: &WindowedRequestTracking{MaxWindowSize: -1, StoreAccessTimeOut: time.Second}},
		{WindowedRequestTracking: &WindowedRequestTracking{MaxWindowSize: 1, StoreAccessTimeOut: -1}},
	} {
		_, err := NewSession(c, cfg)
		require.Error(t, err)
	}
	var store *DefaultStore
	_, err := NewSession(c, Settings{}, WithRequestStore(store))
	require.Error(t, err)
	var connector *connector
	_, err = NewSession(connector, Settings{})
	require.Error(t, err)
}

func TestBindNegotiatesOptionalParameters(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		requested, advertised, effective byte
		allow, supported                 bool
	}{
		{"missing", 0x34, 0, 0x33, false, false}, {"override", 0x34, 0, 0x33, true, true},
		{"legacy", 0x34, 0x33, 0x33, true, false}, {"modern", 0x34, 0x50, 0x34, false, true}, {"low request", 0x33, 0x34, 0x33, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer func() { _ = peer.Close() }()
			bind := make(chan *pdu.BindRequest, 1)
			go func() {
				packet, err := pdu.Parse(peer)
				if err != nil {
					return
				}
				req := packet.(*pdu.BindRequest)
				bind <- req
				resp := req.GetResponse().(*pdu.BindResp)
				resp.SystemID = "remote"
				if tc.advertised != 0 {
					resp.RegisterOptionalParam(pdu.NewFieldUint8(pdu.TagScInterfaceVersion, tc.advertised))
				}
				_ = writeTestPDU(peer, resp)
			}()
			dial := DialerFunc(func(context.Context, string) (net.Conn, error) { return local, nil })
			c := TRXConnector(dial, Auth{SystemID: "local"}, WithInterfaceVersion(tc.requested), WithAllowUnadvertisedOptionalParams(tc.allow), WithReadBufferSize(8192))
			s, err := NewSession(c, Settings{})
			require.NoError(t, err)
			defer func() { _ = peer.Close(); _ = s.Close() }()
			req := <-bind
			require.Equal(t, tc.requested, req.InterfaceVersion)
			info, ok := s.SessionInfo()
			require.True(t, ok)
			require.Equal(t, "local", info.SystemID)
			require.Equal(t, "remote", info.SMSCSystemID)
			require.NotZero(t, info.ID)
			require.False(t, info.BoundAt.IsZero())
			require.NotNil(t, info.LocalAddr)
			require.NotNil(t, info.RemoteAddr)
			require.Equal(t, SystemIDStatus{
				ID: info.ID, SystemID: "local", BindingType: pdu.Transceiver,
				InterfaceVersion: tc.effective, Capabilities: info.Capabilities,
				BoundAt: info.BoundAt, LocalAddr: info.LocalAddr, RemoteAddr: info.RemoteAddr,
				Status: SessionActive,
			}, s.GetSystemIDStatus())
			require.Equal(t, PeerCapabilities{tc.requested, tc.advertised, tc.effective, tc.supported}, info.Capabilities)
			require.Equal(t, 8192, s.bound().conn.reader.Size())
			seq, err := s.NextSequence()
			require.NoError(t, err)
			require.Equal(t, req.SequenceNumber+1, seq)
			msg := pdu.NewSubmitSM()
			msg.RegisterOptionalParam(pdu.NewField(pdu.TagMessagePayload, []byte("body")))
			err = s.TrySubmit(msg)
			if tc.supported {
				require.NoError(t, err)
				require.Len(t, readPacket(t, peer).GetOptionalParameters(), 1)
			} else {
				var v *UnsupportedOptionalParametersError
				require.ErrorAs(t, err, &v)
				_, err = s.Request(t.Context(), msg)
				require.ErrorAs(t, err, &v)
				require.False(t, v.Stripped)
			}
			require.Len(t, msg.GetOptionalParameters(), 1)
		})
	}
}

func TestRebindRetryAndTermination(t *testing.T) {
	policy := RebindPolicy{InitialDelay: time.Second, MaximumDelay: 5 * time.Second, Multiplier: 2}
	for i, want := range []time.Duration{1, 2, 4, 5, 5} {
		require.Equal(t, want*time.Second, policy.delay(i+1))
	}
	policy.Jitter = .25
	for range 100 {
		delay := policy.delay(2)
		require.GreaterOrEqual(t, delay, 1500*time.Millisecond)
		require.LessOrEqual(t, delay, 2500*time.Millisecond)
	}
	for _, err := range []error{io.EOF, context.DeadlineExceeded, BindError{data.ESME_RTHROTTLED}, BindError{data.ESME_RSYSERR}} {
		require.True(t, policy.retry(classifyRebind(1, err)))
	}
	for _, err := range []error{BindError{data.ESME_RINVPASWD}, x509.UnknownAuthorityError{}, ErrUnexpectedResponse, io.EOF} {
		var attempts, closed atomic.Int32
		a, b := net.Pipe()
		s, e := NewSession(lifecycleConnector{connect: func() (*Connection, error) {
			if attempts.Add(1) == 1 {
				return NewConnection(a), nil
			}
			return nil, err
		}}, Settings{Rebind: RebindPolicy{MaxAttempts: 3}, Observability: Observability{Hooks: Hooks{OnSessionClosed: func(SessionCloseEvent) { closed.Add(1) }}}})
		require.NoError(t, e)
		_ = b.Close()
		lifecycleWait(t, s.Done())
		require.ErrorIs(t, s.ClosedErr(), err)
		_ = s.Close()
		require.ErrorIs(t, s.ClosedErr(), err)
		require.EqualValues(t, 1, closed.Load())
		want := 1
		if errors.Is(err, io.EOF) {
			want = 3
		}
		require.EqualValues(t, want, s.Stats().RebindAttempts)
		require.EqualValues(t, want, s.Stats().BindFailed)
		require.Zero(t, s.Stats().ActiveSessions)
	}
}

func TestRebindResetsOnlyAfterStableConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peers := make(chan net.Conn, 5)
		delays := make(chan time.Duration, 5)
		s, err := NewSession(lifecycleConnector{connect: func() (*Connection, error) {
			a, b := net.Pipe()
			peers <- b
			return NewConnection(a), nil
		}}, Settings{Rebind: RebindPolicy{InitialDelay: time.Second, StableAfter: 10 * time.Second, Multiplier: 2}, Observability: Observability{Hooks: Hooks{OnRebind: func(e RebindEvent) { delays <- e.Delay }}}})
		require.NoError(t, err)
		for i, want := range []time.Duration{1, 2, 1} {
			peer := <-peers
			synctest.Wait()
			if i == 2 {
				time.Sleep(11 * time.Second)
			}
			_ = peer.Close()
			require.Equal(t, want*time.Second, <-delays)
		}
		last := <-peers
		synctest.Wait()
		_ = s.Close()
		_ = last.Close()
	})
}

func TestKeepaliveIdleMatchingAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := lifecycleSettings()
		cfg.Keepalive = KeepaliveSettings{Interval: time.Second, MaxMissed: 2, IdleOnly: true}
		var unexpected atomic.Int32
		cfg.OnUnexpectedPduResponse = func(pdu.PDU) { unexpected.Add(1) }
		s, peer := testClient(t, cfg)
		time.Sleep(500 * time.Millisecond)
		app := pdu.NewEnquireLink()
		require.NoError(t, s.Submit(app))
		_ = readPacket(t, peer)
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		require.EqualValues(t, 1, s.Stats().PDUsWritten)
		time.Sleep(time.Second)
		probe := readPacket(t, peer)
		require.NotEqual(t, app.GetSequenceNumber(), probe.GetSequenceNumber())
		writeWire(t, peer, probe.GetResponse())
		synctest.Wait()
		require.Zero(t, unexpected.Load())
		require.EqualValues(t, 1, s.Stats().RequestsOutstanding)
		writeWire(t, peer, app.GetResponse())
		synctest.Wait()
		require.EqualValues(t, 1, s.Stats().RequestsCompleted)
		for range 2 {
			time.Sleep(time.Second)
			_ = readPacket(t, peer)
			synctest.Wait()
		}
		time.Sleep(time.Second)
		<-s.Done()
		require.Equal(t, CloseReasonKeepaliveTimeout, s.CloseReason())
		require.ErrorIs(t, s.ClosedErr(), ErrKeepaliveTimeout)
		require.EqualValues(t, 2, s.Stats().EnquireTimeouts)
	})
}

func TestKeepaliveDeadlineBetweenIntervals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := KeepaliveSettings{Interval: time.Second, ResponseLimit: 1500 * time.Millisecond, MaxMissed: 1}
		s, peer := testClient(t, Settings{Keepalive: k})
		start := time.Now()
		_ = readPacket(t, peer)
		<-s.Done()
		require.Equal(t, k.Interval+k.ResponseLimit, time.Since(start))
		require.Equal(t, CloseReasonKeepaliveTimeout, s.CloseReason())
		require.EqualValues(t, 1, s.Stats().EnquireTimeouts)
	})
}
