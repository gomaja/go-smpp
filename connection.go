package gosmpp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

// Connection wraps over net.Conn with buffered data reader.
type Connection struct {
	systemID       string
	clientID       string
	id             SessionID
	capabilities   PeerCapabilities
	clientBind     data.CommandIDType // zero unless the connector enforces bind direction
	generator      SequenceGenerator
	readBufferSize int
	conn           net.Conn
	reader         *bufio.Reader
	readerOnce     sync.Once
	writeMu        sync.Mutex
	deadlineMu     sync.Mutex
	appWriting     bool
	closeOnce      sync.Once
	closeErr       error
	closing        atomic.Bool
	writeFailed    atomic.Bool
	replyExpired   atomic.Bool
}

// SMPP v3.4 §§2.2.1, 2.3–2.7 and v5 §2.4 Table 2-1. Enforce the
// negotiated direction on client binds using WithStrictBindDirection. Other
// connections allow both roles, as v5 §2.4 permits for a routing entity.
// Vendor commands have no entry in the matrix.
func (c *Connection) clientMaySend(id data.CommandIDType) bool {
	if c == nil || c.clientBind == 0 {
		return true
	}
	switch id {
	case data.BIND_RECEIVER, data.BIND_TRANSMITTER, data.BIND_TRANSCEIVER,
		data.BIND_RECEIVER_RESP, data.BIND_TRANSMITTER_RESP, data.BIND_TRANSCEIVER_RESP,
		data.OUTBIND, data.DELIVER_SM, data.ALERT_NOTIFICATION,
		data.SUBMIT_SM_RESP, data.SUBMIT_MULTI_RESP, data.REPLACE_SM_RESP, data.CANCEL_SM_RESP, data.QUERY_SM_RESP:
		return false
	case data.SUBMIT_SM, data.SUBMIT_MULTI, data.DATA_SM, data.REPLACE_SM, data.CANCEL_SM, data.QUERY_SM:
		return c.clientBind != data.BIND_RECEIVER
	case data.DELIVER_SM_RESP, data.DATA_SM_RESP:
		return c.clientBind != data.BIND_TRANSMITTER
	}
	return true
}

func (c *Connection) clientMayReceiveRequest(id data.CommandIDType) bool {
	if c.clientBind == 0 {
		return true
	}
	switch id {
	case data.UNBIND, data.ENQUIRE_LINK:
		return true
	case data.DELIVER_SM, data.DATA_SM, data.ALERT_NOTIFICATION:
		return c.clientBind != data.BIND_TRANSMITTER
	}
	return false
}

// NewConnection returns a Connection. Its read buffer is allocated on the first
// Read, so idle connections and raw bind exchanges retain no read buffer.
func NewConnection(conn net.Conn) (c *Connection) {
	return NewConnectionWithOptions(conn, ConnectionOptions{})
}

type ConnectionOptions struct{ ReadBufferSize int }

func NewConnectionWithOptions(conn net.Conn, opts ConnectionOptions) *Connection {
	size := opts.ReadBufferSize
	if size <= 0 {
		size = 16 << 10
	}
	return &Connection{conn: conn, readBufferSize: size}
}

// Read reads data from the connection.
// Read can be made to time out and return an Error with Timeout() == true
// after a fixed time limit; see SetDeadline and SetReadDeadline.
func (c *Connection) Read(b []byte) (n int, err error) {
	c.readerOnce.Do(func() { c.reader = bufio.NewReaderSize(c.conn, c.readBufferSize) })
	n, err = c.reader.Read(b)
	return
}

// Write writes data to the connection.
// Write can be made to time out and return an Error with Timeout() == true
// after a fixed time limit; see SetDeadline and SetWriteDeadline.
func (c *Connection) Write(b []byte) (n int, err error) {
	n, err = c.conn.Write(b)
	return
}

// WritePDU writes a PDU to the connection. After shutdown, a partial write or a
// permanent transport error, it returns ErrConnectionClosing, including for a
// writer waiting for transport access. Encoding errors and zero-byte timeouts
// leave the transport usable.
func (c *Connection) WritePDU(p pdu.PDU) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closing.Load() || c.writeFailed.Load() {
		return 0, ErrConnectionClosing
	}
	return c.writePDU(p)
}

// writePDUWithTimeout applies the deadline only after the preceding write has
// finished. Otherwise a waiting response could extend an active delivery's
// deadline, or spend its own timeout waiting for the writer lock.
func (c *Connection) writePDUWithTimeout(p pdu.PDU, timeout time.Duration) (int, error) {
	frame, err := c.encodeFrame(p)
	if err != nil {
		return 0, err
	}
	return c.writeFrameWithTimeout(frame, timeout, nil)
}

func (c *Connection) interruptApplicationWrite() {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.appWriting {
		_ = c.conn.SetWriteDeadline(time.Now())
	}
}

func (c *Connection) writeFrameWithTimeout(frame []byte, timeout time.Duration, begin func() bool) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closing.Load() || c.writeFailed.Load() {
		return 0, ErrConnectionClosing
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	c.deadlineMu.Lock()
	err := c.conn.SetWriteDeadline(deadline)
	if err != nil {
		c.deadlineMu.Unlock()
		return 0, err
	}
	if begin != nil && !begin() {
		c.deadlineMu.Unlock()
		return 0, &completedRequestError{ErrConnectionClosing}
	}
	if begin != nil {
		c.appWriting = true
	}
	c.deadlineMu.Unlock()
	if begin != nil {
		defer func() {
			c.deadlineMu.Lock()
			c.appWriting = false
			c.deadlineMu.Unlock()
		}()
	}
	n, err := c.writeFrame(frame)
	// A reply watchdog may interrupt an active delivery at the same instant
	// as its own deadline. Preserve both the timeout and transport error.
	if err != nil && c.replyExpired.Load() && (errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed)) {
		err = errors.Join(context.DeadlineExceeded, err)
	}
	return n, err
}

// Bound both writer acquisition and transport I/O. If the watchdog won,
// join its abort before returning to any observer or application callback.
func (c *Connection) writeFrameBounded(frame []byte, timeout time.Duration, final bool, onTimeout func()) (int, error) {
	var timer *time.Timer
	var aborted chan struct{}
	if timeout > 0 {
		aborted = make(chan struct{})
		timer = time.AfterFunc(timeout, func() {
			defer close(aborted)
			c.replyExpired.Store(true)
			c.closing.Store(true)
			onTimeout()
		})
	}
	var n int
	var err error
	if final {
		n, err = c.writeFinalFrame(frame, timeout)
	} else {
		n, err = c.writeFrameWithTimeout(frame, timeout, nil)
	}
	if timer != nil && !timer.Stop() {
		<-aborted
		// Preserve the transport cause so shutdown can recognize a reply
		// interrupted by a concurrent write failure.
		err = errors.Join(context.DeadlineExceeded, err)
	}
	return n, err
}

func (c *Connection) abort() {
	if tlsConn, ok := c.conn.(*tls.Conn); ok {
		_ = tlsConn.NetConn().Close()
	}
	_ = c.Close()
}

// SMPP v3.4 §3.4 applies to both queued submissions and direct replies.
func (c *Connection) validateOptionalParameters(p pdu.PDU) error {
	if c != nil && c.capabilities.RequestedVersion != 0 && !c.capabilities.OptionalParams && hasOptionalParameters(p) {
		return &UnsupportedOptionalParametersError{SystemID: c.systemID, InterfaceVersion: c.capabilities.EffectiveVersion}
	}
	return nil
}

// writeFinalFrame serializes a terminal PDU after any active
// write and prevents a waiting response from following it (SMPP v3.4 §4.2).
func (c *Connection) writeFinalFrame(frame []byte, timeout time.Duration) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closing.Swap(true) || c.writeFailed.Load() {
		return 0, ErrConnectionClosing
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	c.deadlineMu.Lock()
	err := c.conn.SetWriteDeadline(deadline)
	c.deadlineMu.Unlock()
	if err != nil {
		return 0, err
	}
	return c.writeFrame(frame)
}

func (c *Connection) writePDU(p pdu.PDU) (int, error) {
	frame, err := c.encodeFrame(p)
	if err != nil {
		return 0, err
	}
	return c.writeFrame(frame)
}

func (c *Connection) encodeFrame(p pdu.PDU) ([]byte, error) {
	// Use the received length for forwarded PDUs, and allow space for a
	// full SMS on freshly constructed message requests.
	want := p.GetHeader()
	size := int(want.CommandLength)
	if size < 16 || size > 512 {
		switch p.(type) {
		case *pdu.SubmitSM, *pdu.DeliverSM, *pdu.SubmitMulti:
			size = 256
		default:
			size = 64
		}
	}
	buf := pdu.NewBuffer(make([]byte, 0, size))
	// SMPP v5 §3.2.1.3. Version negotiation alone does not opt in
	// to extended diagnostics on failed responses.
	p.Marshal(buf)
	if err := buf.Err(); err != nil {
		return nil, pdu.NewEncodeError(p, err)
	}
	frame := buf.Bytes()
	// SMPP v3.4 §§5.1.1–4, v5 §3.2.1. Custom Marshal implementations
	// must emit exactly the frame admitted by the session. CommandLength
	// is derived during encoding, so compare it with the actual byte count.
	if len(frame) < data.PDU_HEADER_SIZE || len(frame) > data.MAX_PDU_LEN {
		return nil, pdu.NewEncodeError(p, pdu.ErrInvalidCommandLength)
	}
	want.CommandLength = int32(len(frame))
	if pdu.ParseHeader([data.PDU_HEADER_SIZE]byte(frame)) != want {
		return nil, pdu.NewEncodeError(p, pdu.ErrInvalidPDU)
	}
	return frame, nil
}

func (c *Connection) writeFrame(frame []byte) (n int, err error) {
	n, err = c.conn.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	var networkError net.Error
	if err != nil && (n > 0 || !errors.As(err, &networkError) || !networkError.Timeout()) {
		c.writeFailed.Store(true)
	}
	return n, err
}

const unbindWriteTimeout = 50 * time.Millisecond

// SMPP v3.4 §4.2 and v5 §§2.3.5–2.3.6: explicitly deregister before
// dropping the transport. Do not queue behind an active (possibly partial)
// write, or wait indefinitely for a peer that has stopped reading.
func (c *Connection) tryUnbind(next ...func() (int32, error)) {
	// Reject writers already waiting for the lock as well as future writers;
	// otherwise one can append application traffic after our unbind.
	if c.closing.Swap(true) || !c.writeMu.TryLock() {
		return
	}
	defer c.writeMu.Unlock()
	// An interrupted write can release the lock before shutdown gets here.
	// Its frame may be incomplete, so no further PDU can safely be appended.
	if c.writeFailed.Load() {
		return
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(unbindWriteTimeout)); err != nil {
		return
	}
	p := pdu.NewUnbind()
	if len(next) > 0 {
		seq, err := next[0]()
		if err != nil {
			return
		}
		p.SetSequenceNumber(seq)
	}
	_, _ = c.writePDU(p)
}

// Close closes the connection.
// Any blocked Read or Write operations will be unblocked and return errors.
// For TLS, the underlying Close may wait for its close_notify write timeout.
func (c *Connection) Close() error {
	c.closing.Store(true)
	c.closeOnce.Do(func() { c.closeErr = c.conn.Close() })
	return c.closeErr
}

// LocalAddr returns the local network address.
func (c *Connection) LocalAddr() net.Addr {
	return c.conn.LocalAddr()
}

// RemoteAddr returns the remote network address.
func (c *Connection) RemoteAddr() net.Addr {
	return c.conn.RemoteAddr()
}

// SetDeadline sets the read and write deadlines associated
// with the connection. It is equivalent to calling both
// SetReadDeadline and SetWriteDeadline.
//
// A deadline is an absolute time after which I/O operations
// fail with a timeout (see type Error) instead of
// blocking. The deadline applies to all future and pending
// I/O, not just the immediately following call to Read or
// Write. After a deadline has been exceeded, the connection
// can be refreshed by setting a deadline in the future.
//
// An idle timeout can be implemented by repeatedly extending
// the deadline after successful Read or Write calls.
//
// A zero value for t means I/O operations will not time out.
//
// Note that if a TCP connection has keep-alive turned on,
// which is the default unless overridden by Dialer.KeepAlive
// or ListenConfig.KeepAlive, then a keep-alive failure may
// also return a timeout error. On Unix systems a keep-alive
// failure on I/O can be detected using
// errors.Is(err, syscall.ETIMEDOUT).
func (c *Connection) SetDeadline(t time.Time) error {
	return c.conn.SetDeadline(t)
}

// SetReadDeadline sets the deadline for future Read calls
// and any currently-blocked Read call.
// A zero value for t means Read will not time out.
func (c *Connection) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

// SetReadTimeout is equivalent to ReadDeadline(now + timeout)
func (c *Connection) SetReadTimeout(t time.Duration) error {
	return c.conn.SetReadDeadline(time.Now().Add(t))
}

// SetWriteDeadline sets the deadline for future Write calls
// and any currently-blocked Write call.
// Even if write times out, it may return n > 0, indicating that
// some of the data was successfully written.
// A zero value for t means Write will not time out.
func (c *Connection) SetWriteDeadline(t time.Time) error {
	return c.conn.SetWriteDeadline(t)
}

// SetWriteTimeout is equivalent to WriteDeadline(now + timeout)
func (c *Connection) SetWriteTimeout(t time.Duration) error {
	return c.conn.SetWriteDeadline(time.Now().Add(t))
}
