package gosmpp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

var (
	// NonTLSDialer opens a TCP connection and cancels dialing with ctx.
	NonTLSDialer Dialer = networkDialer{}
)

// Dialer opens a connection using ctx to cancel dialing or TLS handshaking.
// Custom implementations should honor cancellation. If an implementation
// ignores it, the connector returns promptly and closes a late connection, but
// the dial function's goroutine cannot finish until that function returns.
type Dialer interface {
	DialContext(ctx context.Context, addr string) (net.Conn, error)
}

// DialerFunc adapts a context-aware dial function to Dialer.
type DialerFunc func(ctx context.Context, addr string) (net.Conn, error)

func (f DialerFunc) DialContext(ctx context.Context, addr string) (net.Conn, error) {
	return f(ctx, addr)
}

type networkDialer struct{}

func (networkDialer) DialContext(ctx context.Context, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}

// Built-in dialers honor cancellation, so their caller joins the actual dial.
// The private marker distinguishes this ownership without function identity.
func (networkDialer) builtinDialer() {}

// Auth represents basic authentication to SMSC.
type Auth struct {
	// SMSC is SMSC address.
	SMSC       string
	SystemID   string
	Password   Secret
	SystemType string
}

type BindError struct {
	CommandStatus data.CommandStatusType
}

func (err BindError) Error() string {
	return fmt.Sprintf("binding error (%s): %s", err.CommandStatus, err.CommandStatus.Desc())
}

func newBindRequest(s Auth, bindingType pdu.BindingType, addressRange pdu.AddressRange) (bindReq *pdu.BindRequest) {
	bindReq = pdu.NewBindRequest(bindingType)
	bindReq.SystemID = s.SystemID
	bindReq.Password = s.Password
	bindReq.SystemType = s.SystemType
	bindReq.AddressRange = addressRange
	return
}

// Connector is connection factory interface.
type Connector interface {
	Connect() (conn *Connection, err error)
	GetBindType() pdu.BindingType
}

type connector struct {
	dialer                        Dialer
	auth                          Auth
	bindingType                   pdu.BindingType
	addressRange                  pdu.AddressRange
	bindTimeout                   time.Duration
	dialTimeout, handshakeTimeout time.Duration
	tlsConfig                     *tls.Config
	interfaceVersion              byte
	allowUnadvertised             bool
	strictBindDirection           bool
	readBufferSize                int
	newGenerator                  func() SequenceGenerator
	invalid                       bool
}

func (c *connector) GetBindType() pdu.BindingType {
	return c.bindingType
}

func (c *connector) Connect() (conn *Connection, err error) {
	return c.ConnectContext(context.Background())
}

// ConnectContext authenticates a connection and permits cancellation of both
// dialing and bind I/O. A late connection from a canceled dial is closed.
func (c *connector) ConnectContext(ctx context.Context) (*Connection, error) {
	req := newBindRequest(c.auth, c.bindingType, c.addressRange)
	if c.interfaceVersion != 0 {
		req.InterfaceVersion = c.interfaceVersion
	}
	return c.connect(ctx, req)
}

func connect(dialer Dialer, addr string, bindReq *pdu.BindRequest) (c *Connection, err error) {
	return connectContext(context.Background(), dialer, addr, bindReq, DefaultBindTimeout)
}

func connectContext(ctx context.Context, dialer Dialer, addr string, bindReq *pdu.BindRequest, timeout time.Duration) (c *Connection, err error) {
	return (&connector{auth: Auth{SMSC: addr}, dialer: dialer, bindTimeout: timeout}).connect(ctx, bindReq)
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Func, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

func boundedContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return ctx, func() {}
}

func (cfg *connector) connect(ctx context.Context, bindReq *pdu.BindRequest) (c *Connection, err error) {
	if cfg.invalid || isNil(cfg.dialer) || isNil(ctx) || bindReq == nil || cfg.dialTimeout < 0 || cfg.bindTimeout < 0 || cfg.handshakeTimeout < 0 || cfg.readBufferSize < 0 {
		return nil, errors.New("invalid connector configuration")
	}
	timeout := cfg.bindTimeout
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	var g SequenceGenerator = NewSequenceGenerator(1)
	if cfg.newGenerator != nil {
		g = cfg.newGenerator()
	}
	if isNil(g) {
		return nil, errors.New("nil sequence generator")
	}
	seq, err := g.Next()
	if err != nil {
		return nil, err
	}
	if seq <= 0 {
		return nil, ErrSequenceExhausted
	}
	bindReq.SetSequenceNumber(seq)
	dialCtx, cancelDial := boundedContext(ctx, cfg.dialTimeout)
	conn, err := dialConnection(dialCtx, cfg.dialer, cfg.auth.SMSC)
	cancelDial()
	if err != nil {
		return
	}

	if isNil(conn) {
		return nil, errors.New("dialer returned nil connection")
	}
	if cfg.tlsConfig != nil {
		config := cfg.tlsConfig.Clone()
		if config.ServerName == "" {
			config.ServerName, _, _ = net.SplitHostPort(cfg.auth.SMSC)
		}
		client := tls.Client(conn, config)
		tlsCtx, cancel := boundedContext(ctx, cfg.handshakeTimeout)
		err = client.HandshakeContext(tlsCtx)
		cancel()
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = client
	}
	c = NewConnectionWithOptions(conn, ConnectionOptions{ReadBufferSize: cfg.readBufferSize})
	c.generator = g
	c.clientID = bindReq.SystemID
	cancelDone := make(chan struct{})
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = conn.Close()
		close(cancelDone)
	})
	defer func() {
		// AfterFunc's stop does not join an already-started callback. Join it
		// here so it cannot close a successfully returned connection later.
		if !stopCancellation() {
			<-cancelDone
		}
		if contextErr := ctx.Err(); contextErr != nil {
			err = contextErr
		} else if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			// The I/O deadline can fire before the context's timer publishes Err.
			err = context.DeadlineExceeded
		}
		if err != nil {
			c = nil
			_ = conn.Close()
		}
	}()
	if timeout <= 0 {
		timeout = DefaultBindTimeout
	}
	deadline := time.Now().Add(timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err = conn.SetDeadline(deadline); err != nil {
		return
	}

	// Send the bind request. It carries the password, so it is encoded here
	// rather than through WritePDU: an encoding failure is reported from its
	// cause alone, never with the request attached, where logging the error
	// (%#v, a reflection-based or JSON logger) would print the credential.
	buf := pdu.NewBuffer(nil)
	bindReq.Marshal(buf)
	if err = buf.Err(); err != nil {
		err = fmt.Errorf("%w: bind request: %w", pdu.ErrEncode, err)
		return
	}
	var n int
	if n, err = c.Write(buf.Bytes()); err == nil && n != buf.Len() {
		err = io.ErrShortWrite
	}
	if err != nil {
		return
	}

	var response pdu.PDU
	for {
		if response, err = pdu.Parse(c); err != nil {
			return
		}
		// SMPP v5 §2.4 Table 2-1 permits enquire_link in the OPEN state.
		// Reply while retaining the original bind exchange deadline.
		if response.GetHeader().CommandID != data.ENQUIRE_LINK {
			break
		}
		if _, err = c.WritePDU(response.GetResponse()); err != nil {
			return
		}
	}
	// SMPP v3.4 §4.3.1 permits a NULL sequence when the original PDU
	// cannot be decoded. During bind this still carries the failure status.
	if response.IsGNack() && (response.GetSequenceNumber() == 0 || response.GetSequenceNumber() == bindReq.GetSequenceNumber()) {
		return nil, BindError{CommandStatus: response.GetHeader().CommandStatus}
	}
	// SMPP v3.4 §§3.2.1, 5.1.4: responses preserve the request's sequence.
	if response.GetSequenceNumber() != bindReq.GetSequenceNumber() {
		return nil, fmt.Errorf("unexpected bind response sequence number %d, want %d: %w", response.GetSequenceNumber(), bindReq.GetSequenceNumber(), ErrUnexpectedResponse)
	}
	expectedCommand := bindReq.GetResponse().GetHeader().CommandID
	// SMPP v3.4 §§4.1.2, 4.1.4, 4.1.6: each bind has its own response.
	resp, ok := response.(*pdu.BindResp)
	if !ok || response.GetHeader().CommandID != expectedCommand {
		return nil, fmt.Errorf("unexpected bind response command ID %s, want %s: %w", response.GetHeader().CommandID, expectedCommand, ErrUnexpectedResponse)
	}
	if !resp.IsOk() {
		return nil, BindError{CommandStatus: resp.CommandStatus}
	}
	// SMPP v3.4 §§3.4, 5.3.2.25. An absent version implies legacy support.
	v := bindReq.InterfaceVersion
	caps := PeerCapabilities{RequestedVersion: v, EffectiveVersion: min(v, 0x33), OptionalParams: cfg.allowUnadvertised && v >= data.SMPP_V34}
	if field, exists := resp.GetOptionalParam(pdu.TagScInterfaceVersion); exists {
		if len(field.Data) != 1 {
			return nil, fmt.Errorf("sc_interface_version length: %w", ErrUnexpectedResponse)
		}
		caps.AdvertisedVersion = field.Data[0]
		caps.EffectiveVersion = min(v, caps.AdvertisedVersion)
		caps.OptionalParams = caps.EffectiveVersion >= data.SMPP_V34
	}
	c.capabilities = caps
	if cfg.strictBindDirection {
		c.clientBind = bindReq.CommandID
	}
	c.systemID = resp.SystemID
	err = conn.SetDeadline(time.Time{})

	return
}

func dialConnection(ctx context.Context, dialer Dialer, addr string) (net.Conn, error) {
	if _, builtin := dialer.(interface{ builtinDialer() }); builtin {
		return dialer.DialContext(ctx, addr)
	}
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result)
	go func() {
		conn, err := dialer.DialContext(ctx, addr)
		select {
		case results <- result{conn: conn, err: err}:
		case <-ctx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	select {
	case r := <-results:
		if contextErr := ctx.Err(); contextErr != nil {
			if r.conn != nil {
				_ = r.conn.Close()
			}
			return nil, contextErr
		}
		if r.err != nil && r.conn != nil {
			_ = r.conn.Close()
		}
		return r.conn, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TXConnector returns a Transmitter (TX) connector.
func TXConnector(dialer Dialer, auth Auth, opts ...connectorOption) Connector {
	c := &connector{
		dialer:      dialer,
		auth:        auth,
		bindingType: pdu.Transmitter,
	}
	for _, opt := range opts {
		if opt == nil {
			c.invalid = true
			continue
		}
		opt(c)
	}
	return c
}

// RXConnector returns a Receiver (RX) connector.
func RXConnector(dialer Dialer, auth Auth, opts ...connectorOption) Connector {
	c := &connector{
		dialer:      dialer,
		auth:        auth,
		bindingType: pdu.Receiver,
	}
	for _, opt := range opts {
		if opt == nil {
			c.invalid = true
			continue
		}
		opt(c)
	}
	return c
}

// TRXConnector returns a Transceiver (TRX) connector.
func TRXConnector(dialer Dialer, auth Auth, opts ...connectorOption) Connector {
	c := &connector{
		dialer:      dialer,
		auth:        auth,
		bindingType: pdu.Transceiver,
	}
	for _, opt := range opts {
		if opt == nil {
			c.invalid = true
			continue
		}
		opt(c)
	}
	return c
}

type connectorOption func(c *connector)

func WithAddressRange(addressRange pdu.AddressRange) connectorOption {
	return func(c *connector) {
		c.addressRange = addressRange
	}
}

// WithBindTimeout bounds writing the bind request and reading its response.
// A zero timeout uses DefaultBindTimeout, shared with the server.
// Dialing is controlled by the Dialer and is outside this timeout.
func WithBindTimeout(timeout time.Duration) connectorOption {
	return func(c *connector) {
		c.bindTimeout = timeout
	}
}

func WithDialTimeout(d time.Duration) connectorOption {
	return func(c *connector) { c.dialTimeout = d }
}

func WithTLSConfig(config *tls.Config) connectorOption {
	return func(c *connector) {
		if config == nil {
			c.invalid = true
			return
		}
		c.tlsConfig = config.Clone()
	}
}

func WithTLSHandshakeTimeout(d time.Duration) connectorOption {
	return func(c *connector) { c.handshakeTimeout = d }
}

func WithInterfaceVersion(v byte) connectorOption {
	return func(c *connector) { c.interfaceVersion = v }
}

func WithAllowUnadvertisedOptionalParams(allow bool) connectorOption {
	return func(c *connector) { c.allowUnadvertised = allow }
}

// WithStrictBindDirection limits the session to the operations that SMPP v5
// §2.4 Table 2-1 lists for an ESME on its bind type. It is off by default,
// because a routing entity acts as ESME and message centre on one session.
func WithStrictBindDirection(strict bool) connectorOption {
	return func(c *connector) { c.strictBindDirection = strict }
}

func WithReadBufferSize(n int) connectorOption { return func(c *connector) { c.readBufferSize = n } }
