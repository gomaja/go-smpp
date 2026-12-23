package gosmpp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gomaja/go-smpp/pdu"
)

var ErrWindowNotConfigured = errors.New("window settings not configured")

type transceivable struct {
	boundAt      time.Time
	stoppedAt    atomic.Pointer[time.Time]
	reason       CloseReason
	callbacks    callbackScope
	settings     Settings
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	conn         *Connection
	in           *receivable
	out          *transmittable
	started      chan struct{}
	startOnce    sync.Once
	aliveState   int32
	requestStore RequestStore
	stopOnce     sync.Once
	retryOnce    sync.Once
	willRetry    bool
	done         chan struct{}
	closeErr     error
}
type TransceivableOption func(session *Session)

func newTransceivable(conn *Connection, settings Settings, store RequestStore) *transceivable {
	settings.metrics = generationMetrics(settings.metrics)
	if conn != nil && settings.ReadBufferSize > 0 {
		conn.readBufferSize = settings.ReadBufferSize
	}
	t := &transceivable{boundAt: time.Now(), settings: settings, conn: conn, started: make(chan struct{}), done: make(chan struct{}), requestStore: store}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	outbound := settings
	outbound.OnClosed = nil
	t.out = newTransmittable(conn, outbound, store)
	t.out.callbacks.parent = &t.callbacks
	inbound := settings
	inbound.OnClosed = nil
	t.in = newReceivable(conn, inbound, store)
	t.in.callbacks.parent = &t.callbacks
	t.in.owner = t.out.owner
	t.in.out = t.out

	t.in.requestClose = t.stop
	t.out.requestClose = t.stop
	return t
}

func (t *transceivable) start() {
	t.startOnce.Do(func() {
		defer close(t.started)
		if atomic.LoadInt32(&t.aliveState) != Alive {
			return
		}
		if t.settings.WindowedRequestTracking != nil && t.settings.PduExpireTimeOut > 0 && t.settings.ExpireCheckTimer > 0 {
			t.wg.Add(1)
			go func() {
				defer t.wg.Done()
				defer registerCallbackWorker(&t.callbacks)()
				t.windowCleanup()
			}()
		}
		t.out.start()
		t.in.start()
	})
}
func (t *transceivable) awaitStarted()    { t.start(); <-t.started }
func (t *transceivable) SystemID() string { return t.conn.systemID }

// Close stops admission, drains the current inbound reply and interrupts
// remaining I/O. Outside a callback it
// waits for all workers and callbacks, including an already-started shutdown.
// Inside this instance's callback, or when joining would complete a callback wait
// cycle between instances, it only initiates shutdown. The calling callback must
// return before cleanup and remaining callbacks can finish. One-way calls from
// another instance join. Application goroutines are external; their waits are not
// tracked. A later external Close joins completion.
// For a Session or Server connection, cycle detection includes every worker of
// that parent instance and may conservatively escape a connection-only join.
// An external Close joins every pending close callback; its store cleanup is
// time-bounded and unfinished rows retain their identities for silent recovery.
func (t *transceivable) Close() error           { return t.closing(ExplicitClosing) }
func (t *transceivable) Submit(p pdu.PDU) error { return t.out.Submit(p) }
func (t *transceivable) SubmitContext(ctx context.Context, p pdu.PDU) error {
	return t.out.SubmitContext(ctx, p)
}
func (t *transceivable) GetWindowSize() (int, error) {
	if t.settings.WindowedRequestTracking == nil {
		return 0, ErrWindowNotConfigured
	}
	ctx, cancel := context.WithTimeout(context.Background(), t.settings.StoreAccessTimeOut)
	defer cancel()
	count, err := t.requestStore.WrittenLength(ctx, t.out.owner)
	if err != nil {
		t.settings.metrics.StoreErrors.Add(1)
		return 0, err
	}
	return count + t.out.writtenCount(), nil
}

func (t *transceivable) windowCleanup() {
	if t.settings.PduExpireTimeOut <= 0 {
		return
	}
	ticker := time.NewTicker(t.settings.ExpireCheckTimer)
	defer ticker.Stop()
	for {
		if t.ctx.Err() != nil {
			return
		}
		select {
		case <-t.ctx.Done():
			return
		case <-ticker.C:
			t.expireRequests()
		}
	}
}

func (t *transceivable) expireRequests() {
	if t.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(t.ctx, t.settings.StoreAccessTimeOut)
	requests, listErr := t.requestStore.List(ctx)
	if listErr == nil {
		listErr = ctx.Err()
	}
	cancel()
	if t.ctx.Err() != nil {
		return
	}
	if listErr != nil {
		t.out.lineage.orphaned.Store(true)
		t.out.reportStoreError(listErr)
	}
	for _, request := range requests {
		if t.ctx.Err() != nil {
			return
		}
		abandoned := t.out.lineage.discarded(request)
		owned := t.out.owns(request)
		deadOwner := t.out.ownsDead(request)
		foreignClosed := t.out.foreignClosed(request)
		if !owned && !deadOwner && !foreignClosed {
			continue
		}
		// Pending writes are not response-timeout candidates. A dead generation has
		// finished writing and cleanup, so an orphan can be completed even if its
		// written timestamp could not be persisted.

		if request.WrittenAt.IsZero() {
			request.WrittenAt = requestWrittenTime(request)
		}
		if request.WrittenAt.IsZero() && !deadOwner && !foreignClosed && !abandoned {
			continue
		}

		if !foreignClosed && !abandoned && !request.WrittenAt.IsZero() && time.Since(request.WrittenAt) <= t.settings.PduExpireTimeOut {
			continue
		}
		ctx, cancel := context.WithTimeout(t.ctx, t.settings.StoreAccessTimeOut)
		if owned && !abandoned {
			claimed, native := t.out.failNativeChecked(request, OutcomeCancelledAfterWrite, context.DeadlineExceeded)
			if claimed {
				cancel()
				t.settings.metrics.RequestsExpired.Add(1)
				continue
			}
			if native {
				// Shutdown or another completion owns this native waiter; do not
				// delete its local reservation out from under closeNative.
				cancel()
				continue
			}
		}
		removed, err := t.requestStore.Delete(ctx, request)
		if err == nil {
			removed = settleReservation(request, removed, owned && !abandoned) && removed
		}
		cancel()
		if err != nil {
			if t.ctx.Err() != nil {
				return
			}
			t.out.reportStoreError(err)
			continue
		}
		if !removed || foreignClosed {
			continue
		}
		// The local claim has now won. Abandonment before that claim suppresses
		// completion; abandonment after it cannot find the local reservation.
		abandoned = t.out.lineage.discarded(request)
		if !abandoned {
			t.settings.metrics.RequestsExpired.Add(1)
		}
		if !abandoned && t.settings.OnExpiredPduRequest != nil {
			var closing bool
			invokeCallback(&t.callbacks, func() { closing = t.settings.OnExpiredPduRequest(request.PDU) })
			if closing {
				t.stop(handlerClosing)
				return
			}
		}
	}
}

func (t *transceivable) stop(state State) {
	t.stopOnce.Do(func() {
		now := time.Now()
		t.stoppedAt.Store(&now)
		t.out.setCause(ErrConnectionClosing)
		switch state {
		case ExplicitClosing:
			t.reason = CloseReasonExplicit
		case UnbindClosing:
			t.reason = CloseReasonPeerUnbind
		case handlerClosing:
			state = UnbindClosing
			t.reason = CloseReasonHandlerRequested
		default:
			t.reason = CloseReasonTransportError
		}
		if errors.Is(t.out.terminalError(), ErrKeepaliveTimeout) {
			t.reason = CloseReasonKeepaliveTimeout
		}
		if errors.Is(t.out.terminalError(), pdu.ErrInvalidCommandLength) {
			t.reason = CloseReasonProtocolError
		}
		atomic.StoreInt32(&t.aliveState, Closed)
		t.settings.metrics.ActiveSessions.Store(0)
		t.cancel()
		var drained <-chan struct{}
		if state == ExplicitClosing {
			drained = t.in.replies.seal()
		}
		// Reject new submissions and wake waiters immediately. A dispatched
		// handler may itself call Close, so only the join worker may wait.
		t.out.halt(t.out.terminalError())
		if drained == nil {
			t.closeTransport(state)
		} else {
			t.conn.interruptApplicationWrite()
		}
		go func() {
			defer close(t.done)
			defer func() {
				if !t.out.lineage.managed {
					t.out.lineage.markLineageClosed()
				}
			}()
			defer registerCallbackWorker(&t.callbacks)()
			if drained != nil {
				<-drained
				t.closeTransport(state)
			}
			t.awaitStarted()
			<-t.out.done
			<-t.in.done
			t.wg.Wait()
			if t.settings.OnClosed != nil {
				invokeCallback(&t.callbacks, func() { t.settings.OnClosed(state) })
			}
		}()
	})
}

// Interrupt application writes only after the reader relinquishes its reply.
// Transport failures bypass the drain and always interrupt both workers.
func (t *transceivable) closeTransport(state State) {
	t.out.stop(StoppingProcessOnly)
	t.in.stop(StoppingProcessOnly)
	if state == ExplicitClosing && !errors.Is(t.out.terminalError(), ErrPeerUnbind) {
		t.conn.tryUnbind(t.out.nextSequence)
	}
	t.closeErr = t.conn.Close()
}

func (t *transceivable) closing(state State) error {
	t.stop(state)
	if !joinCallbackScope(&t.callbacks, t.done) {
		return nil
	}
	return t.closeErr
}

func (t *transceivable) SessionID() SessionID               { return SessionID(t.out.owner) }
func (t *transceivable) PeerCapabilities() PeerCapabilities { return t.conn.capabilities }
func (t *transceivable) Stats() MetricsSnapshot             { return t.settings.metrics.snapshot() }
