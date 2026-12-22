package gosmpp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

func sendBind(t *testing.T, c net.Conn, id, password string) {
	t.Helper()
	b := pdu.NewBindRequest(pdu.Transceiver)
	b.SystemID = id
	b.Password = NewSecret(password)
	b.SystemType = "app"
	b.AddressRange.AddressRange = "12*"
	writeWire(t, c, b)
}

func TestServerDynamicAuthIsolation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	authorizer := BindAuthorizerFunc(func(ctx context.Context, a BindAttempt) (BindDecision, error) {
		if a.SystemID == "slow" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return BindDecision{}, ctx.Err()
			}
		}
		return BindDecision{AccountID: "group-" + a.SystemID, MaxSessions: 1, Limits: SessionLimits{MaxWindowSize: 3}}, nil
	})
	srv, l, bound := serverFixture(t, ServerSettings{BindAuthorizer: authorizer, Limits: ServerLimits{MaxConcurrentAuth: 2}, DefaultSessionLimits: SessionLimits{SubmitQueueSize: 5}}, SystemIDConfig{})
	slow := pipeDial(t, l)
	sendBind(t, slow, "slow", "pw")
	waitSignal(t, entered)
	fast := pipeDial(t, l)
	sendBind(t, fast, "fast", "pw")
	require.True(t, readPacket(t, fast).IsOk())
	s := <-bound
	require.Equal(t, "group-fast", s.Info().SystemID)
	require.Equal(t, "app", s.Info().SystemType)
	require.Equal(t, "12*", s.Info().AddressRange.AddressRange)
	require.Equal(t, 3, cap(s.trx.Load().out.ownerState.permits))
	require.Equal(t, 5, cap(s.trx.Load().out.input))
	require.Len(t, srv.Sessions("group-fast"), 1)
	info, err := srv.SubmitToSystemID(t.Context(), "group-fast", pdu.NewDeliverSM())
	require.NoError(t, err)
	require.Equal(t, s.ID(), info.ID)
	readPacket(t, fast)
	duplicate := pipeDial(t, l)
	sendBind(t, duplicate, "fast", "pw")
	require.Equal(t, data.ESME_RBINDFAIL, readPacket(t, duplicate).GetHeader().CommandStatus)
	close(release)
	require.True(t, readPacket(t, slow).IsOk())
	require.Equal(t, "group-slow", (<-bound).Info().SystemID)
}

func TestServerAuthConcurrencyAndRevoke(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan string, 2)
		release := make(chan struct{})
		auth := BindAuthorizerFunc(func(ctx context.Context, a BindAttempt) (BindDecision, error) {
			entered <- a.SystemID
			select {
			case <-ctx.Done():
				return BindDecision{}, ctx.Err()
			case <-release:
				return BindDecision{}, nil
			}
		})
		srv, l, bound := serverFixture(t, ServerSettings{Limits: ServerLimits{MaxConcurrentAuth: 1}, BindAuthorizer: auth}, SystemIDConfig{})
		a, b := pipeDial(t, l), pipeDial(t, l)
		sendBind(t, a, "A", "")
		require.Equal(t, "A", <-entered)
		sendBind(t, b, "B", "")
		synctest.Wait()
		require.Empty(t, entered)
		require.EqualValues(t, 2, srv.Stats().PendingBinds)
		srv.StopSystemID("A")
		require.Equal(t, "B", <-entered)
		close(release)
		require.True(t, readPacket(t, b).IsOk())
		require.Equal(t, "B", (<-bound).Info().SystemID)
		require.Empty(t, srv.Sessions("A"))
	})
}

func TestServerBindAndSessionTelemetry(t *testing.T) {
	const secret = "canary-credential"
	var log eventRecorder
	logger := slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	record := func(e any) { _, _ = fmt.Fprintf(&log, "%v %#v\n", e, e) }
	var binds, closed, opened, packets, requests, failures atomic.Int32
	o := Observability{Logger: logger, Hooks: Hooks{
		OnBind:          func(e BindEvent) { record(e); binds.Add(1) },
		OnSessionBound:  func(e SessionEvent) { record(e); opened.Add(1) },
		OnSessionClosed: func(e SessionCloseEvent) { record(e); closed.Add(1) },
		OnError:         func(e ErrorEvent) { record(e); failures.Add(1) },
		OnPDU:           func(e PDUEvent) { record(e); packets.Add(1) },
		OnRequest:       func(e RequestEvent) { record(e); requests.Add(1) },
	}}
	auth := BindAuthorizerFunc(func(ctx context.Context, a BindAttempt) (BindDecision, error) {
		record(a)
		logger.InfoContext(ctx, "bind", "attempt", a)
		if !a.VerifyPassword(NewSecret(secret)) || !a.Password().Equal(NewSecret(secret)) {
			t.Error("wrong credential")
		}
		switch a.SystemID {
		case "bad":
			return BindDecision{}, errors.New(secret)
		case "denied":
			return BindDecision{Status: data.ESME_RINVPASWD}, nil
		}
		return BindDecision{}, nil
	})
	srv, l, bound := serverFixture(t, ServerSettings{BindAuthorizer: auth, Observability: o, OnError: func(err error) { record(err) }}, SystemIDConfig{})
	for id, status := range map[string]data.CommandStatusType{"bad": data.ESME_RSYSERR, "denied": data.ESME_RINVPASWD} {
		c := pipeDial(t, l)
		sendBind(t, c, id, secret)
		require.Equal(t, status, readPacket(t, c).GetHeader().CommandStatus)
		assertConnectionClosed(t, c)
	}
	c := pipeDial(t, l)
	sendBind(t, c, "good", secret)
	require.True(t, readPacket(t, c).IsOk())
	s := <-bound
	a := serverRequest(t.Context(), s, pdu.NewDeliverSM())
	writeWire(t, c, readPacket(t, c).GetResponse())
	require.NoError(t, awaitResult(t, a).err)
	b := serverRequest(t.Context(), s, pdu.NewDeliverSM())
	readPacket(t, c)
	writeWire(t, c, pdu.NewUnbind())
	requireOutcome(t, awaitResult(t, b), OutcomeSessionClosed, true)
	readPacket(t, c)
	srv.Stop()
	require.EqualValues(t, 3, binds.Load())
	require.EqualValues(t, 1, opened.Load())
	require.EqualValues(t, 1, closed.Load())
	require.EqualValues(t, 5, packets.Load())
	require.EqualValues(t, 2, requests.Load())
	require.GreaterOrEqual(t, failures.Load(), int32(2))
	require.NotContains(t, log.String(), secret)
	require.Contains(t, log.String(), "[REDACTED]")
	for i, m := range []MetricsSnapshot{s.Stats(), srv.Stats()} {
		require.EqualValues(t, 1+2*i, m.ConnectionsAccepted)
		require.EqualValues(t, 1+2*i, m.BindAttempts)
		require.EqualValues(t, 1, m.BindSucceeded)
		require.EqualValues(t, 2*i, m.BindFailed)
		require.Zero(t, m.PendingBinds)
		require.Zero(t, m.ActiveSessions)
		require.EqualValues(t, 2, m.PDUsReceived)
		require.EqualValues(t, 3, m.PDUsWritten)
		require.EqualValues(t, 1, m.RequestsCompleted)
		require.EqualValues(t, 1, m.RequestsAbandoned)
		require.Zero(t, m.RequestsOutstanding)
	}
}

func TestServerPreBindLimits(t *testing.T) {
	for _, lmt := range []ServerLimits{{MaxConnections: 1}, {MaxPendingBinds: 1}} {
		t.Run(fmt.Sprint(lmt), func(t *testing.T) {
			errorsSeen := make(chan error, 4)
			srv, l := pipeServer(t, ServerSettings{Limits: lmt, OnError: func(e error) { errorsSeen <- e }}, 0)
			_ = pipeDial(t, l)
			rejected := pipeDial(t, l)
			assertConnectionClosed(t, rejected)
			require.ErrorIs(t, <-errorsSeen, ErrServerLimitReached)
			require.EqualValues(t, 1, srv.Stats().PendingBinds)
			require.EqualValues(t, 2, srv.Stats().ConnectionsAccepted)
			srv.Stop()
			require.EqualValues(t, 1, srv.Stats().BindAttempts)
		})
	}
	t.Run("controls", func(t *testing.T) {
		_, l := pipeServer(t, ServerSettings{Limits: ServerLimits{MaxPreBindControls: 1}}, 0)
		c := pipeDial(t, l)
		writeWire(t, c, pdu.NewEnquireLink())
		readPacket(t, c)
		writeWire(t, c, pdu.NewEnquireLink())
		assertConnectionClosed(t, c)
	})
}

func TestServerFrameSizeBeforeBody(t *testing.T) {
	for _, bind := range []bool{false, true} {
		t.Run(fmt.Sprint(bind), func(t *testing.T) {
			_, l, bound := serverFixture(t, ServerSettings{Limits: ServerLimits{MaxPDUSize: 64}}, SystemIDConfig{})
			var c net.Conn
			var s *ServerSession
			if bind {
				c, s = boundPeer(t, l, bound, pdu.Transceiver, 0x34)
			} else {
				c = pipeDial(t, l)
			}
			h := pdu.Header{CommandLength: 65, CommandID: data.SUBMIT_SM, SequenceNumber: 309}
			buf := pdu.NewBuffer(nil)
			h.Marshal(buf)
			_, err := c.Write(buf.Bytes())
			require.NoError(t, err)
			r := readPacket(t, c)
			require.True(t, r.IsGNack())
			require.Equal(t, data.ESME_RINVCMDLEN, r.GetHeader().CommandStatus)
			require.Equal(t, h.SequenceNumber, r.GetSequenceNumber())
			assertConnectionClosed(t, c)
			if bind {
				waitSignal(t, s.Done())
				require.Equal(t, CloseReasonProtocolError, s.CloseReason())
			}
		})
	}
}

func TestServerTLSAndAuthDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config, _ := testTLSConfigs(t)
		_, l := pipeServer(t, ServerSettings{TLSConfig: config, BindTimeout: time.Minute, TLSHandshakeTimeout: time.Second}, 0)
		c := pipeDial(t, l)
		require.NoError(t, c.SetDeadline(time.Time{}))
		start := time.Now()
		_, err := c.Read(make([]byte, 1))
		require.Error(t, err)
		require.Equal(t, time.Second, time.Since(start))
	})
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan BindEvent, 1)
		srv, l := pipeServer(t, ServerSettings{BindTimeout: time.Second, Observability: Observability{Hooks: Hooks{OnBind: func(e BindEvent) { failed <- e }}}, BindAuthorizer: BindAuthorizerFunc(func(ctx context.Context, _ BindAttempt) (BindDecision, error) {
			<-ctx.Done()
			return BindDecision{}, nil
		})}, 0)
		c := pipeDial(t, l)
		sendBind(t, c, "sys", "pw")
		require.Equal(t, data.ESME_RSYSERR, (<-failed).Status)
		srv.Stop()
		require.EqualValues(t, 1, srv.Stats().BindFailed)
	})
}

func TestServerAccountPolicyTransitions(t *testing.T) {
	cfg := SystemIDConfig{MaxSessions: 1}
	srv, l, bound := serverFixture(t, ServerSettings{UnbindTimeout: time.Second}, cfg)
	c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
	cfg.SystemID, cfg.Password = "sys", NewSecret("next")
	require.NoError(t, srv.UpdateSystemID(cfg, AccountUpdateFutureBinds))
	srv.mu.Lock()
	same := srv.credStore["sys"] == s.account && s.account.generation == 2 && s.account.currentSession == 1
	srv.mu.Unlock()
	require.True(t, same)
	for pass, status := range map[string]data.CommandStatusType{"next": data.ESME_RBINDFAIL, "pw": data.ESME_RINVPASWD} {
		test := pipeDial(t, l)
		sendBind(t, test, "sys", pass)
		require.Equal(t, status, readPacket(t, test).GetHeader().CommandStatus)
	}
	result := make(chan error, 1)
	cfg.Password = NewSecret("pw")
	go func() { result <- srv.UpdateSystemID(cfg, AccountUpdateDrainSessions) }()
	require.IsType(t, &pdu.Unbind{}, readPacket(t, c))
	require.NoError(t, <-result)
	require.ErrorIs(t, s.ClosedErr(), ErrAccountStopped)
	for _, policy := range []AccountUpdatePolicy{AccountUpdateDisconnectSessions, AccountUpdateRevoke} {
		c, s = boundPeer(t, l, bound, pdu.Transceiver, 0x34)
		if policy == AccountUpdateRevoke {
			cfg.MaxSessions = -1
		}
		require.NoError(t, srv.UpdateSystemID(cfg, policy))
		require.Equal(t, CloseReasonAccountStopped, s.CloseReason())
		assertConnectionClosed(t, c)
	}
	require.Equal(t, data.ESME_RINVSYSID, pdu.ParseHeader([16]byte(bindPipe(t, pipeDial(t, l), pdu.Transceiver, 0x34))).CommandStatus)
}

func TestServerShutdownDrainAndAbort(t *testing.T) {
	for _, expire := range []bool{true, false} {
		t.Run(fmt.Sprint(expire), func(t *testing.T) {
			srv, l, bound := serverFixture(t, ServerSettings{UnbindTimeout: time.Minute}, SystemIDConfig{})
			a, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
			b, other := boundPeer(t, l, bound, pdu.Receiver, 0x34)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- srv.Shutdown(ctx) }()
			waitSignal(t, s.Done())
			waitSignal(t, other.Done())
			require.Empty(t, srv.SystemIDs())
			require.IsType(t, &pdu.Unbind{}, readPacket(t, b))
			if expire {
				cancel()
				require.ErrorIs(t, <-result, context.Canceled)
			} else {
				require.IsType(t, &pdu.Unbind{}, readPacket(t, a))
				require.NoError(t, <-result)
			}
			srv.Stop()
			require.ErrorIs(t, s.ClosedErr(), ErrServerClosed)
			require.Equal(t, CloseReasonServerShutdown, other.CloseReason())
			require.Zero(t, srv.Stats().ActiveSessions)
		})
	}
}

func TestServerRejectsInvalidLimits(t *testing.T) {
	for _, settings := range []ServerSettings{{BindTimeout: -1}, {TLSHandshakeTimeout: -1}, {UnbindTimeout: -1}, {Limits: ServerLimits{MaxPDUSize: -1}}, {DefaultSessionLimits: SessionLimits{MaxWindowSize: -1}}} {
		require.ErrorContains(t, NewServer(settings).Start(), "negative")
	}
	srv := NewServer(ServerSettings{})
	require.NoError(t, srv.StartSystemID(SystemIDConfig{SystemID: "sys"}))
	for _, cfg := range []SystemIDConfig{{UnbindTimeout: -1}, {WriteTimeout: -1}, {ReadTimeout: 1, Keepalive: KeepaliveSettings{Interval: 1}}, {MaxSessions: -1}, {Limits: SessionLimits{MaxPendingBytes: -1}}} {
		cfg.SystemID = "sys"
		require.Error(t, NewServer(ServerSettings{}).StartSystemID(cfg))
		require.Error(t, srv.UpdateSystemID(cfg, AccountUpdateFutureBinds))
	}
}

func TestServerShutdownDeadlineInterruptsUnbind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, l, bound := serverFixture(t, ServerSettings{UnbindTimeout: time.Minute}, SystemIDConfig{})
		c, s := boundPeer(t, l, bound, pdu.Transceiver, 0x34)
		require.NoError(t, c.SetDeadline(time.Time{}))
		request := serverRequest(t.Context(), s, pdu.NewDeliverSM())
		readPacket(t, c)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		require.ErrorIs(t, srv.Shutdown(ctx), context.DeadlineExceeded)
		require.Equal(t, time.Second, time.Since(start))
		r := awaitResult(t, request)
		requireOutcome(t, r, OutcomeSessionClosed, true)
		require.ErrorIs(t, r.err, ErrServerClosed)
		srv.Stop()
		require.Equal(t, CloseReasonServerShutdown, s.CloseReason())
		require.Zero(t, srv.Stats().ActiveSessions)
	})
}

func TestServerDynamicTLSAttempt(t *testing.T) {
	cfg, client := testTLSConfigs(t)
	tlsBound := make(chan bool, 1)
	_, l, bound := serverFixture(t, ServerSettings{TLSConfig: cfg, BindAuthorizer: BindAuthorizerFunc(func(_ context.Context, a BindAttempt) (BindDecision, error) {
		tlsBound <- a.TLS != nil && a.TLS.HandshakeComplete && a.TLS.Version == tls.VersionTLS13
		return BindDecision{}, nil
	})}, SystemIDConfig{})
	peer := tls.Client(pipeDial(t, l), client)
	bindPipe(t, peer, pdu.Transceiver, 0x34)
	require.True(t, <-tlsBound)
	s := <-bound
	require.True(t, s.Info().Capabilities.OptionalParams)
}
