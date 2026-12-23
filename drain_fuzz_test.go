package gosmpp

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/gomaja/go-smpp/pdu"
	"github.com/stretchr/testify/require"
)

// Replay a sequence of window transitions on a bound, full-duplex transport.
// Keep one wire sequence to force collisions. End every trace with a stored
// delivery and a blocked acknowledgement racing local, remote or simultaneous shutdown.
func FuzzBoundSessionDrain(f *testing.F) {
	f.Add([]byte{0, 1, 0, 2, 0, 2}, byte(0))
	f.Add([]byte{0, 2, 0, 1, 3, 2}, byte(1))
	f.Add([]byte{0, 1, 0}, byte(2))
	f.Add([]byte{3, 3, 0}, byte(3))
	f.Add([]byte{0, 1, 2, 0}, byte(5))
	f.Add([]byte{0, 3, 2}, byte(7))
	f.Fuzz(func(t *testing.T, ops []byte, mode byte) {
		synctest.Test(t, func(t *testing.T) {
			cfg := lifecycleSettings()
			cfg.ReadBufferSize = 16 // Do not rely on read-ahead across PDU boundaries.
			cfg.PduExpireTimeOut = time.Second
			cfg.ExpireCheckTimer = time.Hour
			var matches, late, expired int
			cfg.OnExpectedPduResponse = func(Response) { matches++ }
			cfg.OnUnexpectedPduResponse = func(pdu.PDU) { late++ }
			cfg.OnExpiredPduRequest = func(pdu.PDU) bool { expired++; return false }
			simultaneous := mode&5 == 5
			accepted, answer := make(chan struct{}), make(chan struct{})
			persisted, release := make(chan struct{}), make(chan struct{})
			cfg.OnReceivedPduRequest = func(p pdu.PDU) (pdu.PDU, bool) {
				if _, ok := p.(*pdu.DeliverSM); ok {
					close(persisted)
					<-release
				}
				if _, ok := p.(*pdu.Unbind); ok && simultaneous {
					close(accepted)
					<-answer
				}
				return p.GetResponse(), false
			}
			s, peer := testClient(t, cfg)
			var pending, quarantined bool
			var wantMatches, wantLate, wantExpired int
			for _, op := range ops[:min(len(ops), 16)] {
				req := pdu.NewSubmitSM()
				req.SetSequenceNumber(71)
				switch op % 4 {
				case 0:
					err := s.TrySubmit(req)
					if pending || quarantined {
						require.ErrorIs(t, err, ErrSequenceInUse)
					} else {
						require.NoError(t, err)
						got := readPacket(t, peer)
						require.IsType(t, req, got)
						require.Equal(t, int32(71), got.GetSequenceNumber())
						pending = true
					}
				case 1:
					time.Sleep(2 * time.Second)
					s.bound().expireRequests()
					if pending {
						pending, quarantined = false, true
						wantExpired++
					}
				case 2:
					writeWire(t, peer, req.GetResponse())
					if pending {
						wantMatches++
					} else {
						wantLate++
					}
					pending, quarantined = false, false
				case 3:
					// A different response command must not release either reservation.
					wrong := pdu.NewEnquireLinkResp()
					wrong.SetSequenceNumber(71)
					writeWire(t, peer, wrong)
					wantLate++
				}
				synctest.Wait()
				require.Equal(t, []int{wantMatches, wantLate, wantExpired}, []int{matches, late, expired})
			}
			delivery, unbind := pdu.NewDeliverSM(), pdu.NewUnbind()
			delivery.SetSequenceNumber(72)
			unbind.SetSequenceNumber(73)
			writeWire(t, peer, delivery)
			<-persisted
			remote := mode&1 != 0
			var sent chan error
			if remote {
				raw := receiveLifecycleMarshal(t, unbind)
				sent = make(chan error, 1)
				go func() {
					_, err := peer.Write(raw)
					sent <- err
				}()
			}
			if mode&2 != 0 {
				close(release)
				synctest.Wait()
			}
			if !remote {
				go func() { _ = s.Close() }()
				go func() { _ = s.Close() }()
				<-s.bound().out.stopped
			}
			if mode&2 == 0 {
				close(release)
			}
			synctest.Wait()
			time.Sleep(2 * unbindWriteTimeout)
			r := readPacket(t, peer)
			require.IsType(t, &pdu.DeliverSMResp{}, r)
			require.Equal(t, int32(72), r.GetSequenceNumber())
			if remote {
				require.NoError(t, <-sent)
			}
			if simultaneous {
				// Both shutdowns are in progress. Hold the accepted peer
				// request until local Close is waiting for its reply.
				<-accepted
				go func() { _ = s.Close() }()
				synctest.Wait()
				close(answer)
			}
			terminal := readPacket(t, peer)
			if remote {
				require.IsType(t, &pdu.UnbindResp{}, terminal)
				require.Equal(t, int32(73), terminal.GetSequenceNumber())
			} else {
				require.IsType(t, &pdu.Unbind{}, terminal)
			}
			<-s.Done()
			assertConnectionClosed(t, peer)
			require.Zero(t, s.Stats().RequestsOutstanding)
		})
	})
}
