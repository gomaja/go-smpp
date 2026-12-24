package gosmpp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

type alteredWire struct {
	pdu.PDU
	alter func(*pdu.Header)
}

func (a alteredWire) Marshal(b *pdu.ByteBuffer) {
	h := a.GetHeader()
	h.CommandLength = 16
	a.alter(&h)
	h.Marshal(b)
}

func TestSessionChecksEncodedHeader(t *testing.T) {
	s, peer := testClient(t, Settings{})
	for _, alter := range []func(*pdu.Header){
		func(h *pdu.Header) { h.CommandLength++ },
		func(h *pdu.Header) { h.CommandID = data.UNBIND },
		func(h *pdu.Header) { h.CommandStatus = data.ESME_RSYSERR },
		func(h *pdu.Header) { h.SequenceNumber++ },
	} {
		req := pdu.NewEnquireLink()
		err := s.TrySubmit(alteredWire{req, alter})
		require.ErrorIs(t, err, pdu.ErrEncode)
		require.NoError(t, s.TrySubmit(req))
		wire := readPacket(t, peer)
		require.Equal(t, req.GetSequenceNumber(), wire.GetSequenceNumber())
		writeWire(t, peer, wire.GetResponse())
	}
}

func TestHandlerResponsePairing(t *testing.T) {
	for _, path := range []string{"client", "window", "server", "legacy"} {
		for _, kind := range []string{"command", "sequence", "wire", "reset", "nack"} {
			t.Run(path+"/"+kind, func(t *testing.T) {
				handler := func(p pdu.PDU) (pdu.PDU, bool) {
					resp := p.GetResponse()
					switch kind {
					case "sequence":
						p.SetSequenceNumber(123)
						resp.SetSequenceNumber(123)
					case "command":
						resp = pdu.NewEnquireLinkResp()
						resp.SetSequenceNumber(p.GetSequenceNumber())
					case "wire":
						resp.AppendOptionalParam(pdu.NewFieldUint8(0xff01, 1))
						resp = alteredWire{resp, func(h *pdu.Header) { h.CommandID = data.UNBIND }}
					case "reset":
						// An encoder can reset its own header after taking a copy.
						original := resp
						original.SetSequenceNumber(123)
						resp = alteredWire{resp, func(*pdu.Header) { original.SetSequenceNumber(77) }}
					case "nack":
						resp = pdu.NewGenericNack()
						resp.SetCommandStatus(data.ESME_RINVCMDID)
						resp.SetSequenceNumber(p.GetSequenceNumber())
					}
					return resp, false
				}
				req := pdu.NewDeliverSM()
				if path == "server" || path == "legacy" {
					_, l, bound := serverFixture(t, ServerSettings{}, SystemIDConfig{OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) { return handler(p) }})
					version := byte(0x34)
					if path == "legacy" {
						version = 0x33
					}
					c, _ := boundPeer(t, l, bound, pdu.Transceiver, version)
					req = pdu.NewSubmitSM()
					req.SetSequenceNumber(77)
					writeWire(t, c, req)
					checkPairedReply(t, readPacket(t, c), data.SUBMIT_SM_RESP, kind == "nack")
					return
				}
				cfg := Settings{OnAllPDU: handler}
				if path == "window" {
					cfg = lifecycleSettings()
					cfg.OnReceivedPduRequest = handler
				}
				_, peer := testClient(t, cfg)
				req.SetSequenceNumber(77)
				writeWire(t, peer, req)
				checkPairedReply(t, readPacket(t, peer), data.DELIVER_SM_RESP, kind == "nack")
			})
		}
	}
}

func checkPairedReply(t *testing.T, reply pdu.PDU, want data.CommandIDType, nack bool) {
	t.Helper()
	status := data.ESME_RSYSERR
	if nack {
		want = data.GENERIC_NACK
		status = data.ESME_RINVCMDID
	}
	require.Equal(t, pdu.Header{CommandLength: 16, CommandID: want, CommandStatus: status, SequenceNumber: 77}, reply.GetHeader())
}

func TestRequestHeaderReuse(t *testing.T) {
	for _, window := range []bool{false, true} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			cfg := Settings{}
			if window {
				cfg = lifecycleSettings()
			}
			s, peer := testClient(t, cfg)
			req := pdu.NewSubmitSM()
			for i := int32(1); i <= 32; i++ {
				req.SetSequenceNumber(i)
				done := asyncRequest(t.Context(), s.bound(), req)
				inbound := readPacket(t, peer)
				require.Equal(t, i, inbound.GetSequenceNumber())
				writeWire(t, peer, inbound.GetResponse())
				require.NoError(t, awaitResult(t, done).err)
			}
		})
	}
}

func TestConcurrentSubmitDeliverAndClose(t *testing.T) {
	bound := make(chan *ServerSession, 1)
	serverTLS, clientTLS := testTLSConfigs(t)
	srv, addr := startTestServer(t, ServerSettings{TLSConfig: serverTLS, OnSessionBound: func(s *ServerSession) { bound <- s }})
	require.NoError(t, srv.StartSystemID(SystemIDConfig{SystemID: "sys", Password: NewSecret("pw"), OnPDU: func(_ ServerSessionInfo, p pdu.PDU) (pdu.PDU, bool) { return p.GetResponse(), false }}))
	s, err := NewSession(TRXConnector(NonTLSDialer, Auth{SMSC: addr, SystemID: "sys", Password: NewSecret("pw")}, WithTLSConfig(clientTLS)), Settings{WriteTimeout: time.Second, SubmitQueueSize: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var remote *ServerSession
	select {
	case remote = <-bound:
	case <-time.After(2 * time.Second):
		t.Fatal("missing server bind")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = s.Request(ctx, pdu.NewSubmitSM())
	require.NoError(t, err)
	_, err = remote.Request(ctx, pdu.NewDeliverSM())
	require.NoError(t, err)
	var wg sync.WaitGroup
	start := make(chan struct{})
	traffic := make(chan struct{})
	ready := sync.OnceFunc(func() { close(traffic) })
	for range 8 {
		wg.Go(func() {
			<-start
			for range 16 {
				if err := s.SubmitContext(ctx, pdu.NewSubmitSM()); err != nil {
					if !errors.Is(err, ErrConnectionClosing) {
						t.Errorf("submit: %v", err)
					}
					return
				}
				if err := remote.Submit(ctx, pdu.NewDeliverSM()); err != nil {
					if !errors.Is(err, ErrConnectionClosing) && !errors.Is(err, ErrNoLiveSession) {
						t.Errorf("deliver: %v", err)
					}
					return
				}
				ready()
			}
		})
	}
	for range 3 {
		wg.Go(func() { <-traffic; _ = s.Close() })
		wg.Go(func() { <-traffic; _ = remote.Close() })
	}
	close(start)
	select {
	case <-traffic:
	case <-ctx.Done():
		ready()
		t.Fatal("no bidirectional traffic before close")
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("close did not release producers")
	}
	require.Zero(t, s.Stats().RequestsOutstanding)
	require.Zero(t, remote.Stats().RequestsOutstanding)
	require.Zero(t, s.Stats().PendingBytes)
	require.Zero(t, remote.Stats().PendingBytes)
}

func TestClientBoundDirection(t *testing.T) {
	for _, kind := range []string{"TX", "RX", "TRX"} {
		t.Run(kind, func(t *testing.T) {
			local, peer := net.Pipe()
			t.Cleanup(func() { _ = peer.Close() })
			dial := DialerFunc(func(context.Context, string) (net.Conn, error) { return local, nil })
			var connector Connector
			switch kind {
			case "TX":
				connector = TXConnector(dial, Auth{}, WithStrictBindDirection(true))
			case "RX":
				connector = RXConnector(dial, Auth{}, WithStrictBindDirection(true))
			default:
				connector = TRXConnector(dial, Auth{}, WithStrictBindDirection(true))
			}
			go func() {
				req, err := pdu.Parse(peer)
				if err != nil || !writeTestPDU(peer, req.GetResponse()) {
					_ = peer.Close()
				}
			}()
			s, err := NewSession(connector, Settings{WriteTimeout: time.Second})
			require.NoError(t, err)
			t.Cleanup(func() { _ = peer.Close(); _ = s.Close() })
			for _, p := range []pdu.PDU{pdu.NewOutbind(), pdu.NewBindReceiver(), pdu.NewDeliverSM(), pdu.NewAlertNotification()} {
				require.ErrorIs(t, s.TrySubmit(p), pdu.ErrInvalidPDU)
			}
			if kind == "RX" {
				require.ErrorIs(t, s.Transceiver().Submit(pdu.NewSubmitSM()), pdu.ErrInvalidPDU)
				_, err = s.Request(t.Context(), pdu.NewDataSM())
				require.ErrorIs(t, err, pdu.ErrInvalidPDU)
			} else {
				require.NoError(t, s.Submit(pdu.NewSubmitSM()))
				submit := readPacket(t, peer)
				require.Equal(t, data.SUBMIT_SM, submit.GetHeader().CommandID)
				writeWire(t, peer, submit.GetResponse())
			}
			delivery := pdu.NewDeliverSM()
			writeWire(t, peer, delivery)
			resp := readPacket(t, peer)
			require.Equal(t, delivery.GetSequenceNumber(), resp.GetSequenceNumber())
			require.Equal(t, data.DELIVER_SM_RESP, resp.GetHeader().CommandID)
			if kind == "TX" {
				require.Equal(t, data.ESME_RINVBNDSTS, resp.GetHeader().CommandStatus)
			} else {
				require.True(t, resp.IsOk())
			}
			writeWire(t, peer, pdu.NewOutbind())
			writeWire(t, peer, pdu.NewEnquireLink())
			require.Equal(t, data.ENQUIRE_LINK_RESP, readPacket(t, peer).GetHeader().CommandID)
		})
	}
}

// SMPP v5 §2.4. A routing entity uses ESME and message-centre operations
// on one session, so an ordinary client bind sends and accepts both.
func TestClientBindCarriesBothRolesByDefault(t *testing.T) {
	local, peer := net.Pipe()
	go func() {
		if req, err := pdu.Parse(peer); err == nil {
			writeTestPDU(peer, req.GetResponse())
		}
	}()
	dial := DialerFunc(func(context.Context, string) (net.Conn, error) { return local, nil })
	s, err := NewSession(TRXConnector(dial, Auth{}), Settings{OnAllPDU: func(p pdu.PDU) (pdu.PDU, bool) { return p.GetResponse(), false }})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close(); _ = s.Close() })
	require.NoError(t, s.TrySubmit(pdu.NewDeliverSM()))
	require.Equal(t, data.DELIVER_SM, readPacket(t, peer).GetHeader().CommandID)
	writeWire(t, peer, pdu.NewSubmitSM())
	resp := readPacket(t, peer)
	require.Equal(t, data.SUBMIT_SM_RESP, resp.GetHeader().CommandID)
	require.True(t, resp.IsOk())
}
