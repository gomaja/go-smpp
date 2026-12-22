// This example accepts an ESME account, handles submissions, sends deliveries,
// and joins connection cleanup on an interrupt. It does not persist messages.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"time"

	gosmpp "github.com/gomaja/go-smpp"
	"github.com/gomaja/go-smpp/pdu"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	server := gosmpp.NewServer(gosmpp.ServerSettings{
		Address: "127.0.0.1:2775", SystemID: "smsc",
		OnSessionBound:  func(s *gosmpp.ServerSession) { log.Printf("Session %d bound as %v", s.ID(), s.Info().BindingType) },
		OnSessionClosed: func(e gosmpp.ServerSessionCloseEvent) { log.Printf("Session %d closed (%s)", e.Info.ID, e.Reason) },
		OnError:         func(err error) { log.Print(err) },
	})
	defer server.Stop()
	var messageIDs atomic.Uint32
	if err := server.StartSystemID(gosmpp.SystemIDConfig{
		SystemID: "esme", Password: gosmpp.NewSecret("secret"), MaxSessions: 4,
		ReadTimeout: 2 * time.Minute, WriteTimeout: 5 * time.Second,
		Keepalive: gosmpp.KeepaliveSettings{Interval: time.Minute},
		OnPDU: func(_ gosmpp.ServerSessionInfo, request pdu.PDU) (pdu.PDU, bool) {
			log.Printf("Received %T", request)
			if submit, ok := request.(*pdu.SubmitSM); ok {
				response := submit.GetResponse().(*pdu.SubmitSMResp)
				response.MessageID = fmt.Sprintf("%08x", messageIDs.Add(1))
				return response, false
			}
			if request.CanResponse() {
				return request.GetResponse(), false
			}
			return nil, false
		},
	}); err != nil {
		log.Print(err)
		return
	}
	if err := server.Start(); err != nil {
		log.Print(err)
		return
	}
	log.Printf("Listening on %s", server.Addr())
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			drain, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if err := server.Shutdown(drain); err != nil {
				log.Print(err)
			}
			stats := server.Stats()
			log.Printf("Completed %d requests, abandoned %d", stats.RequestsCompleted, stats.RequestsAbandoned)
			return
		case <-ticker.C:
			delivery := pdu.NewDeliverSM().(*pdu.DeliverSM)
			if err := delivery.Message.SetMessageWithEncoding("Hello from SMSC", nil); err != nil {
				log.Print(err)
				continue
			}
			// Wait for deliver_sm_resp outside the server callbacks.
			deadline, stop := context.WithTimeout(ctx, time.Second)
			info, resp, err := server.RequestToSystemID(deadline, "esme", delivery)
			stop()
			if err != nil {
				var failure *gosmpp.RequestError
				if errors.As(err, &failure) && failure.Written {
					log.Printf("Delivery on session %d may have reached peer, avoid automatic retry", info.ID)
				}
				log.Print(err)
			} else if !resp.IsOk() {
				log.Printf("Delivery rejected on session %d (%v)", info.ID, resp.GetHeader().CommandStatus)
			}
		}
	}
}
