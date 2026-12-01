package meshcall

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ClientOptions configures a Client.
type ClientOptions struct {
	// Authorization is sent with the WebSocket upgrade ("Basic …", "Bearer mk_…").
	Authorization string
	// AuthSource, instead of Authorization, is asked for a bearer credential
	// before every connection; a Router refusing it asks it once more
	// (docs/protocol.md → Credential sources).
	AuthSource   CredentialSource
	PeerID       string
	MaxFrameSize int
	// Keepalive: ping when idle this long (negative disables); close when a
	// pong takes longer than PingTimeout.
	PingInterval time.Duration
	PingTimeout  time.Duration
	// DeadlineGrace is how long past a call's timeout to wait for the peer's
	// own deadline error before failing locally (default max(1s, 10%)).
	DeadlineGrace    time.Duration
	HandshakeTimeout time.Duration
	// Reconnect paces reconnecting after a lost connection.
	Reconnect ReconnectPolicy
	// Retry re-sends unary calls that failed with a retryable error, when the
	// method is idempotent or the call has an idempotency key.
	Retry        *RetryPolicy
	Interceptors []ClientInterceptor
	Logger       *slog.Logger
	// E2EKey is the pinned public key of a tunnel's instance: every call is
	// sealed end to end after a handshake on each connection.
	E2EKey string
	// E2EIdentity is this client's own key: it authenticates itself to the
	// instance (IK, or IKpsk2 to pair first). It needs E2EKey.
	E2EIdentity *E2EIdentity

	// e2ePaired is set once the instance confirmed the pairing; a Mesh
	// shares it across the clients it makes.
	e2ePaired *atomic.Bool
}

// e2eConfirmTimeout bounds a pairing confirmation, which may wait for a
// person at the instance.
const e2eConfirmTimeout = 120 * time.Second

// RetryPolicy is the built-in unary retry (docs/protocol.md → Idempotency keys).
type RetryPolicy struct {
	Disabled     bool
	MaxAttempts  int
	InitialDelay time.Duration
	MaxDelay     time.Duration
	Multiplier   float64
	Jitter       float64
	RetryCodes   []string
}

// DefaultRetry matches the other runtimes.
var DefaultRetry = RetryPolicy{MaxAttempts: 3, InitialDelay: 100 * time.Millisecond, MaxDelay: 2 * time.Second,
	Multiplier: 2, Jitter: 0.2, RetryCodes: []string{CodeUnavailable, CodeResourceExhausted}}

func (p RetryPolicy) delay(attempt int) time.Duration {
	base := min(float64(p.MaxDelay), float64(p.InitialDelay)*pow(p.Multiplier, attempt-1))
	spread := base * p.Jitter
	return time.Duration(max(0, base+(rand.Float64()*2-1)*spread))
}

func pow(x float64, n int) float64 {
	out := 1.0
	for range n {
		out *= x
	}
	return out
}

// CallOptions are one call's options; interceptors may change them.
type CallOptions struct {
	Timeout        time.Duration
	IdleTimeout    time.Duration
	Metadata       map[string]string
	IdempotencyKey string
	Instance       string
	// Idempotent states the method's own semantics; generated clients set it.
	Idempotent bool
}

// CallOption sets a call option.
type CallOption func(*CallOptions)

// WithTimeout bounds the whole call (also enforced by the server and Router).
// The context's deadline applies too; the earlier one wins.
func WithTimeout(d time.Duration) CallOption { return func(o *CallOptions) { o.Timeout = d } }

// WithIdleTimeout bounds the gap between stream items.
func WithIdleTimeout(d time.Duration) CallOption { return func(o *CallOptions) { o.IdleTimeout = d } }

// WithMetadata attaches request metadata (trace context, tenant ids…).
func WithMetadata(md map[string]string) CallOption {
	return func(o *CallOptions) {
		if o.Metadata == nil {
			o.Metadata = map[string]string{}
		}
		for k, v := range md {
			o.Metadata[k] = v
		}
	}
}

// WithIdempotencyKey names the call's intent so retries are safe (unary
// calls are deduplicated by the Router). Not for duplex calls.
func WithIdempotencyKey(key string) CallOption {
	return func(o *CallOptions) { o.IdempotencyKey = key }
}

// WithInstance addresses one service instance; required for targeted services.
func WithInstance(id string) CallOption { return func(o *CallOptions) { o.Instance = id } }

// IdempotentCall marks the method as safe to retry; generated clients pass it.
func IdempotentCall() CallOption { return func(o *CallOptions) { o.Idempotent = true } }

// CallInfo is what a client interceptor sees for one call.
type CallInfo struct {
	Service string
	Method  string
	Stream  string // unary | server_stream | client_stream | duplex
	Options *CallOptions
	// Trailers is set for unary and client-stream calls once next returns.
	Trailers map[string]string
}

// ClientCallNext runs the rest of the chain: the whole call for unary and
// client-stream calls, opening it for streams. It may be called again to retry.
type ClientCallNext func(ctx context.Context, info *CallInfo) error

// ClientInterceptor wraps every outgoing call; the first one is outermost.
type ClientInterceptor func(ctx context.Context, info *CallInfo, next ClientCallNext) error

// Caller is satisfied by both *Router and *Client so generated clients can be
// constructed from either a shared Router or a standalone Client.
// Caller is the transport a generated client speaks through: *Client
// (WebSocket), *Router (its shared WebSocket client) or *HTTPRouter.
//
// The methods are raw JSON so the generic helpers below stay type-safe and
// every transport only implements the wire mapping it supports. Duplex is
// WebSocket-only; HTTPRouter returns a method_not_found error for it.
type Caller interface {
	unaryRaw(ctx context.Context, service, method string, request json.RawMessage, opts []CallOption) (json.RawMessage, map[string]string, error)
	serverStreamRaw(ctx context.Context, service, method string, request json.RawMessage, opts []CallOption) (streamSource, error)
	clientStreamRaw(ctx context.Context, service, method string, request json.RawMessage, items func(yield func(json.RawMessage) bool), opts []CallOption) (json.RawMessage, map[string]string, error)
	duplexRaw(ctx context.Context, service, method string, request json.RawMessage, opts []CallOption) (rawDuplex, error)
	// withOptions backs the generated clients' WithOptions, which must keep
	// the concrete transport type (so the next call still has it).
	WithCallOptions(CallOptions) Caller
}

func (c *Client) WithCallOptions(opts CallOptions) Caller { return c.WithOptions(opts) }

type clientState struct {
	mu            sync.Mutex
	cursor        int
	conn          *conn
	connecting    chan struct{}
	everConnected bool
	closed        bool
	// refused is the Router's 4401 answer (revoked or expired credentials):
	// later calls fail with it, reason included, instead of reconnecting.
	refused       *Error
	calls         map[string]*clientCall
	internalCalls map[string]chan frame
	activeURL     string
	discovered    []endpoint
	onClose       func()
}

// Client connects lazily to a Router or direct server and makes calls.
type Client struct {
	opts        ClientOptions
	endpoints   []endpoint
	logger      *slog.Logger
	defaultOpts []CallOption
	*clientState
}

// NewClient creates a client for one endpoint, or several tried in order
// starting from the last one that worked (failover without Router-side
// coordination). Endpoints are ws://, wss://, unix:///path or pipe://NAME.
func NewClient(opts ClientOptions, endpoints ...string) (*Client, error) {
	if len(endpoints) == 0 {
		return nil, errors.New("meshcall: NewClient needs an endpoint")
	}
	c := &Client{opts: opts, clientState: &clientState{calls: map[string]*clientCall{}, internalCalls: map[string]chan frame{}}}
	for _, raw := range endpoints {
		e, err := parseEndpoint(raw)
		if err != nil {
			return nil, err
		}
		c.endpoints = append(c.endpoints, e)
	}
	if c.opts.PeerID == "" {
		c.opts.PeerID = randomID()
	}
	if c.opts.MaxFrameSize == 0 {
		c.opts.MaxFrameSize = DefaultMaxFrameSize
	}
	if c.opts.PingInterval == 0 {
		c.opts.PingInterval = DefaultPingInterval
	}
	if c.opts.PingTimeout == 0 {
		c.opts.PingTimeout = DefaultPingTimeout
	}
	// A credential and the key must agree before anything is sent: an
	// end-to-end tunnel never sees an unsealed payload by mistake. A source's
	// credentials are checked the same way before each connection.
	if c.opts.AuthSource == nil {
		if err := checkE2EAgreement(strings.TrimPrefix(c.opts.Authorization, "Bearer "), c.opts.E2EKey); err != nil {
			return nil, err
		}
	}
	switch {
	case c.opts.E2EIdentity != nil && c.opts.E2EKey == "":
		return nil, errors.New("meshcall: an E2EIdentity authenticates this client to the instance whose key you pinned: pass E2EKey too")
	}
	if c.opts.E2EIdentity != nil {
		if err := checkE2EIdentity(*c.opts.E2EIdentity); err != nil {
			return nil, err
		}
		identity := *c.opts.E2EIdentity // the caller's copy may change; this one does not
		if identity.Pairing != nil {
			pairing := *identity.Pairing
			identity.Pairing = &pairing
		}
		c.opts.E2EIdentity = &identity
	}
	if c.opts.e2ePaired == nil {
		c.opts.e2ePaired = new(atomic.Bool)
	}
	if c.opts.HandshakeTimeout == 0 {
		c.opts.HandshakeTimeout = 10 * time.Second
	}
	if c.opts.Retry == nil {
		retry := DefaultRetry
		c.opts.Retry = &retry
	}
	c.logger = opts.Logger
	if c.logger == nil {
		c.logger = slog.Default()
	}
	return c, nil
}

// Client implements Caller.
func (c *Client) Client() *Client { return c }

// WithOptions returns a lightweight shallow copy of Client that shares the
// underlying connection and merges opts into every call made through it.
func (c *Client) WithOptions(opts CallOptions) *Client {
	clone := *c
	merged := make([]CallOption, 0, len(c.defaultOpts)+5)
	merged = append(merged, c.defaultOpts...)
	if opts.Timeout > 0 {
		merged = append(merged, WithTimeout(opts.Timeout))
	}
	if opts.IdleTimeout > 0 {
		merged = append(merged, WithIdleTimeout(opts.IdleTimeout))
	}
	if len(opts.Metadata) > 0 {
		md := make(map[string]string, len(opts.Metadata))
		for k, v := range opts.Metadata {
			md[k] = v
		}
		merged = append(merged, WithMetadata(md))
	}
	if opts.IdempotencyKey != "" {
		merged = append(merged, WithIdempotencyKey(opts.IdempotencyKey))
	}
	if opts.Instance != "" {
		merged = append(merged, WithInstance(opts.Instance))
	}
	if opts.Idempotent {
		merged = append(merged, IdempotentCall())
	}
	clone.defaultOpts = merged
	return &clone
}

// Close closes the connection; calls in flight fail with unavailable.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.conn = nil
	onClose := c.onClose
	c.onClose = nil
	c.mu.Unlock()
	if conn != nil {
		conn.close()
	}
	c.failAll(&Error{Code: CodeUnavailable, Message: "Client is closed"})
	if onClose != nil {
		onClose()
	}
	return nil
}

// connection returns the live connection, connecting if needed. After a
// loss it retries with backoff; ctx bounds the wait.
func (c *Client) connection(ctx context.Context) (*conn, error) {
	for {
		c.mu.Lock()
		if c.conn != nil {
			conn := c.conn
			c.mu.Unlock()
			return conn, nil
		}
		if c.refused != nil {
			refused := c.refused
			c.mu.Unlock()
			return nil, refused
		}
		if c.connecting != nil {
			wait := c.connecting
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, contextError(ctx)
			}
		}
		c.closed = false
		c.connecting = make(chan struct{})
		retry := c.everConnected
		c.mu.Unlock()

		conn, err := c.connectWithBackoff(ctx, retry)
		c.mu.Lock()
		close(c.connecting)
		c.connecting = nil
		var activeURL string
		if err == nil {
			c.conn = conn
			c.everConnected = true
			activeURL = c.activeURL
		}
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		go c.readLoop(conn)
		go conn.keepAlive(c.opts.PingInterval, c.opts.PingTimeout)
		if isWSURL(activeURL) {
			go c.refreshEndpointsLoop(conn, activeURL)
		}
		return conn, nil
	}
}

func (c *Client) connectWithBackoff(ctx context.Context, retry bool) (*conn, error) {
	next := c.opts.Reconnect.delays()
	askedAgain := false
	for {
		conn, err := c.connectAny(ctx)
		if err == nil {
			return conn, nil
		}
		// A source may have a new credential: ask it once more, at once.
		if c.opts.AuthSource != nil && !askedAgain && isRouterRefusal(err) {
			askedAgain = true
			continue
		}
		var kind *CredentialSourceError
		if errors.As(err, &kind) {
			return nil, err
		}
		// Refused credentials fail the same way again: report them at once.
		if e, isMesh := AsError(err); isMesh && (e.Code == CodeUnauthenticated || e.Code == CodePermissionDenied) {
			return nil, e
		}
		delay, ok := next()
		if !retry || !ok {
			if e, isMesh := AsError(err); isMesh {
				return nil, e
			}
			return nil, &Error{Code: CodeUnavailable, Message: "Could not connect: " + err.Error(), Retryable: true}
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, contextError(ctx)
		}
	}
}

// connectAny makes one pass over candidate endpoints: discovered alternate edges
// first after a loss, then configured endpoints starting from the last good one.
func (c *Client) connectAny(ctx context.Context) (*conn, error) {
	c.mu.Lock()
	cursor := c.cursor
	discovered := c.discovered
	activeURL := c.activeURL
	useDiscovered := c.everConnected && len(discovered) > 0
	c.mu.Unlock()

	var candidates []endpoint
	if useDiscovered {
		candidates = buildFailoverCandidates(discovered, c.endpoints, cursor, activeURL)
	} else {
		candidates = make([]endpoint, len(c.endpoints))
		for offset := range c.endpoints {
			candidates[offset] = c.endpoints[(cursor+offset)%len(c.endpoints)]
		}
	}

	var last error
	for _, ep := range candidates {
		conn, err := c.handshake(ctx, ep)
		if err == nil {
			c.mu.Lock()
			c.activeURL = ep.text
			for i, cfgEp := range c.endpoints {
				if cfgEp.text == ep.text {
					c.cursor = i
					break
				}
			}
			c.mu.Unlock()
			return conn, nil
		}
		last = err
	}
	return nil, last
}

func (c *Client) handshake(ctx context.Context, e endpoint) (*conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.opts.HandshakeTimeout)
	defer cancel()
	header := http.Header{}
	authorization := c.opts.Authorization
	if c.opts.AuthSource != nil {
		token, err := askCredentialSource(ctx, c.opts.AuthSource, func(credential string) error {
			return checkE2EAgreement(credential, c.opts.E2EKey)
		})
		if err != nil {
			return nil, err
		}
		authorization = "Bearer " + token
	}
	if authorization != "" {
		header.Set("Authorization", authorization)
	}
	conn, err := e.connect(ctx, header, c.opts.MaxFrameSize)
	if err != nil {
		return nil, err
	}
	if err := conn.send(frame{Kind: "hello", Protocol: Protocol, Role: "client", PeerID: c.opts.PeerID}); err != nil {
		conn.close()
		return nil, err
	}
	ack, err := receiveWithin(conn, c.opts.HandshakeTimeout)
	if err != nil || ack.Kind != "hello.ack" || ack.Protocol != Protocol {
		conn.close()
		if e, ok := AsError(err); ok {
			return nil, e // the Router closed with a status that says why
		}
		return nil, &Error{Code: CodeProtocolError, Message: "Expected a compatible hello.ack"}
	}
	if c.opts.E2EKey != "" {
		if conn.e2e, err = c.e2eHandshake(conn, strings.TrimPrefix(authorization, "Bearer ")); err != nil {
			conn.close()
			return nil, err
		}
	}
	return conn, nil
}

// e2eHandshake runs the Noise handshake with the pinned instance key over a
// new connection, before any call: TunnelHost/handshake, routed by the
// Router to the tunnel's instance, then a pairing's confirmation. It never
// falls back to plain calls or to a weaker handshake.
func (c *Client) e2eHandshake(conn *conn, credential string) (*e2eSession, error) {
	failed := func(why string) *Error {
		return detailed(CodeUnauthenticated, "End-to-end handshake failed: "+why, "client", "e2e_handshake_failed", false)
	}
	pinned, err := parsePublicKey(c.opts.E2EKey)
	if err != nil {
		return nil, failed(err.Error())
	}
	// The prologue binds the session to this credential's tunnel (and, for
	// IK and IKpsk2, to the instance whose key was pinned).
	hs, request, pairing, err := startE2EHandshake(credential, pinned, c.opts.E2EIdentity, c.opts.e2ePaired.Load(), nil)
	if err != nil {
		return nil, failed(err.Error())
	}
	answer, err := c.tunnelHostCall(conn, request, c.opts.HandshakeTimeout)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(answer, &reply)
	msg2, err := b64.DecodeString(reply.Message)
	if err != nil {
		return nil, failed("malformed message 2")
	}
	if _, err := hs.readMessage(msg2); err != nil {
		return nil, failed("message 2 is not from the pinned instance key")
	}
	sess := hs.split()
	if pairing != nil {
		// Prove the PSK; the instance accepts this client only then.
		if _, err := c.tunnelHostCall(conn, e2eConfirmRequest(sess), e2eConfirmTimeout); err != nil {
			return nil, err
		}
		c.opts.e2ePaired.Store(true)
	}
	return sess, nil
}

func isHandshakeRefusal(reason string) bool {
	return reason == "e2e_handshake_failed" || reason == "pairing_unknown"
}

// tunnelHostCall makes one TunnelHost/handshake call on a connection before
// any other call, and returns its result.
func (c *Client) tunnelHostCall(conn *conn, payload map[string]string, timeout time.Duration) (json.RawMessage, error) {
	failed := func(why string) *Error {
		return detailed(CodeUnauthenticated, "End-to-end handshake failed: "+why, "client", "e2e_handshake_failed", false)
	}
	withHandshakeStage := func(err error) *Error {
		var base *Error
		switch e, ok := AsError(err); {
		case ok:
			if isHandshakeRefusal(e.Reason()) {
				return e
			}
			cp := *e
			base = &cp
		case errors.Is(err, context.DeadlineExceeded) || err.Error() == "handshake timed out":
			base = detailed(CodeDeadlineExceeded, "End-to-end handshake timed out", "client", "", false)
		case errors.Is(err, context.Canceled):
			base = detailed(CodeCancelled, err.Error(), "client", "", false)
		default:
			base = detailed(CodeUnavailable, "End-to-end handshake interrupted: "+err.Error(), "client", "", true)
		}
		details := make(map[string]any, len(base.Details)+1)
		for k, v := range base.Details {
			details[k] = v
		}
		details["stage"] = "e2e_handshake"
		base.Details = details
		return base
	}
	id := randomID()
	request, _ := json.Marshal(payload)
	timeoutMS := timeout.Milliseconds()
	if err := conn.send(frame{Kind: "call.open", CallID: id, Service: tunnelHostService, Method: "handshake", Payload: request, TimeoutMS: &timeoutMS}); err != nil {
		return nil, withHandshakeStage(err)
	}
	deadline := time.Now().Add(timeout)
	for {
		f, err := receiveWithin(conn, max(time.Millisecond, time.Until(deadline)))
		if err != nil {
			return nil, withHandshakeStage(err)
		}
		if f.CallID != id {
			continue
		}
		switch f.Kind {
		case "call.error":
			e := errorFromPayload(f.Error)
			if isHandshakeRefusal(e.Reason()) {
				return nil, e // the instance's own answer: it refused the handshake
			}
			return nil, withHandshakeStage(e)
		case "call.result":
			return f.Payload, nil
		default:
			return nil, failed("unexpected " + f.Kind)
		}
	}
}

func (c *Client) readLoop(conn *conn) {
	for {
		f, err := conn.receive()
		if err != nil {
			if conn.ctx.Err() == nil {
				continue // a malformed frame
			}
			break
		}
		c.mu.Lock()
		if ch := c.internalCalls[f.CallID]; ch != nil {
			delete(c.internalCalls, f.CallID)
			c.mu.Unlock()
			select {
			case ch <- f:
			default:
			}
			continue
		}
		call := c.calls[f.CallID]
		c.mu.Unlock()
		if call != nil {
			call.deliver(f)
		}
	}
	c.mu.Lock()
	// With a source, the next connection asks it for a new credential instead.
	if lost := conn.lost(); lost.Code == CodeUnauthenticated && c.opts.AuthSource == nil {
		c.refused = lost
	}
	if c.conn == conn {
		c.conn = nil
		// The next connect starts from the following endpoint: the one that
		// just died is the least likely to come back first.
		if len(c.endpoints) > 1 {
			c.cursor = (c.cursor + 1) % len(c.endpoints)
		}
	}
	c.mu.Unlock()
	c.failAll(conn.lost(), conn)
}

func (c *Client) callInternal(ctx context.Context, conn *conn, service, method string, payload json.RawMessage) (frame, error) {
	id := randomID()
	ch := make(chan frame, 1)
	c.mu.Lock()
	c.internalCalls[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.internalCalls, id)
		c.mu.Unlock()
	}()
	timeoutMS := int64(5000)
	if err := conn.send(frame{Kind: "call.open", CallID: id, Service: service, Method: method, Payload: payload, TimeoutMS: &timeoutMS}); err != nil {
		return frame{}, err
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case f := <-ch:
		return f, nil
	case <-conn.closed:
		return frame{}, conn.lost()
	case <-ctx.Done():
		return frame{}, ctx.Err()
	case <-timer.C:
		return frame{}, detailed(CodeDeadlineExceeded, "Endpoints request timed out", "client", "", true)
	}
}

func (c *Client) refreshEndpointsLoop(conn *conn, activeURL string) {
	for {
		f, err := c.callInternal(conn.ctx, conn, routerEndpointsService, "list", json.RawMessage("{}"))
		if err != nil {
			return
		}
		if f.Kind == "call.error" {
			if f.Error != nil && f.Error.Code == CodeMethodNotFound {
				return
			}
			select {
			case <-conn.closed:
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		others, refreshAfter, ok := filterDiscoveredEndpoints(activeURL, f.Payload)
		if ok {
			c.mu.Lock()
			if c.conn == conn {
				c.discovered = others
			}
			c.mu.Unlock()
		} else {
			refreshAfter = 60 * time.Second
		}
		timer := time.NewTimer(refreshAfter)
		select {
		case <-conn.closed:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Client) failAll(e *Error, only ...*conn) {
	c.mu.Lock()
	var calls []*clientCall
	for _, call := range c.calls {
		if len(only) == 0 || call.conn == only[0] {
			calls = append(calls, call)
		}
	}
	c.mu.Unlock()
	for _, call := range calls {
		call.fail(e)
	}
}

func contextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return detailed(CodeDeadlineExceeded, "Call deadline exceeded", "client", "", false)
	}
	return &Error{Code: CodeCancelled, Message: "Call was cancelled"}
}

// --- one call --------------------------------------------------------------

type clientCall struct {
	client *Client
	conn   *conn
	id     string
	stream string
	e2e    *e2eCall // non-nil: sealed end to end

	mu       sync.Mutex
	queue    []frame
	wake     chan struct{}
	failure  error
	terminal bool
	trailers map[string]string

	inputCredit *creditWindow
	inputSeq    int64
	inputClosed bool

	outputAllowance int64
	expectedSeq     int64
	outputEnded     bool
	itemSchema      *orderedObject

	timer     *time.Timer
	idle      time.Duration
	idleTimer *time.Timer
	stop      func() bool
}

func (c *Client) open(ctx context.Context, info *CallInfo, payload json.RawMessage) (*clientCall, error) {
	o := info.Options
	if err := checkMetadata(o.Metadata); err != nil {
		return nil, err
	}
	timeout := o.Timeout
	if deadline, ok := ctx.Deadline(); ok {
		if until := time.Until(deadline); timeout == 0 || until < timeout {
			timeout = max(time.Millisecond, until)
		}
	}
	started := time.Now()
	connectCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		connectCtx, cancel = context.WithTimeout(ctx, timeout+c.grace(timeout))
		defer cancel()
	}
	conn, err := c.connection(connectCtx)
	if err != nil {
		return nil, err
	}
	call := &clientCall{client: c, conn: conn, id: randomID(), stream: info.Stream, wake: make(chan struct{}), idle: o.IdleTimeout}
	if info.Stream == "client_stream" || info.Stream == "duplex" {
		call.inputCredit = newCreditWindow()
	}
	open := frame{Kind: "call.open", CallID: call.id, Service: info.Service, Method: info.Method, Payload: payload,
		Idempotency: o.IdempotencyKey, InstanceID: o.Instance}
	if len(o.Metadata) > 0 {
		open.Metadata = o.Metadata
	}
	// The Router answers its own services itself: those calls stay clear.
	if conn.e2e != nil && !strings.HasPrefix(info.Service, routerServicePrefix) {
		call.e2e = &e2eCall{session: conn.e2e, service: info.Service, method: info.Method}
	}
	if timeout > 0 {
		open.TimeoutMS = int64p(max(1, timeout.Milliseconds()))
		budget := timeout + c.grace(timeout) - time.Since(started)
		call.timer = time.AfterFunc(max(0, budget), func() {
			call.abort(detailed(CodeDeadlineExceeded, "Call deadline exceeded", "client", "", false), "deadline_exceeded")
		})
	}
	if o.IdleTimeout > 0 {
		open.IdleTimeout = int64p(max(1, o.IdleTimeout.Milliseconds()))
	}
	c.mu.Lock()
	c.calls[call.id] = call
	c.mu.Unlock()
	call.stop = context.AfterFunc(ctx, func() {
		reason := "caller_cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "deadline_exceeded"
		}
		call.abort(contextError(ctx), reason)
	})
	if call.e2e != nil {
		open = call.e2e.sealFrame(open)
	}
	if err := conn.send(open); err != nil {
		if e := frameTooLarge("client", err); e != nil {
			call.fail(e)
		} else {
			call.fail(conn.lostAfterSend())
		}
		return nil, call.failure
	}
	if info.Stream == "server_stream" || info.Stream == "duplex" {
		call.outputAllowance = initialStreamCredit
		_ = conn.send(frame{Kind: "stream.window", CallID: call.id, Direction: "server", Credit: int64p(initialStreamCredit)})
		call.armIdle()
	}
	return call, nil
}

// dropConn retires a connection whose end-to-end session is stale; the next
// call connects and handshakes again.
func (c *Client) dropConn(conn *conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.mu.Unlock()
	conn.close()
}

func (c *Client) grace(timeout time.Duration) time.Duration {
	if c.opts.DeadlineGrace > 0 {
		return c.opts.DeadlineGrace
	}
	return max(time.Second, timeout/10)
}

func (call *clientCall) deliver(f frame) {
	if call.e2e != nil {
		opened, err := call.e2e.openFrame(f)
		if err != nil {
			// A frame the instance did not seal: not from the other end. The
			// session stays; only this call ends.
			call.abort(detailed(CodeUnauthenticated, "Sealed frame rejected: "+err.Error(), "client", "e2e_frame_rejected", false), "e2e_frame_rejected")
			return
		}
		f = opened
		if f.Kind == "call.error" && f.Error != nil && f.Error.Details["reason"] == "e2e_session_unknown" {
			// The instance lost the session: whatever the call shape, the
			// next call handshakes again on a new connection.
			go call.client.dropConn(call.conn)
		}
	}
	switch f.Kind {
	case "stream.window":
		if f.Direction != "client" || call.inputCredit == nil || f.Credit == nil || *f.Credit <= 0 {
			call.fail(&Error{Code: CodeProtocolError, Message: "Invalid input stream window"})
			return
		}
		call.inputCredit.grant(*f.Credit)
		return
	case "stream.item":
		call.mu.Lock()
		ok := f.Direction == "server" && !call.outputEnded && call.outputAllowance > 0 && f.Sequence != nil && *f.Sequence == call.expectedSeq
		if ok {
			call.outputAllowance--
			call.expectedSeq++
		}
		call.mu.Unlock()
		if !ok {
			call.fail(&Error{Code: CodeProtocolError, Message: "Invalid output stream item, sequence, or credit"})
			return
		}
		call.armIdle()
	case "stream.end":
		call.mu.Lock()
		call.outputEnded = true
		if call.idleTimer != nil {
			call.idleTimer.Stop()
		}
		call.mu.Unlock()
		return // the consumer sees the end with the terminal frame
	case "call.result", "call.error":
		call.mu.Lock()
		call.terminal = true
		call.trailers = f.Metadata
		call.mu.Unlock()
		call.done()
	}
	call.mu.Lock()
	call.queue = append(call.queue, f)
	close(call.wake)
	call.wake = make(chan struct{})
	call.mu.Unlock()
}

// next returns the next item or terminal frame for this call.
func (call *clientCall) next() (frame, error) {
	for {
		call.mu.Lock()
		if len(call.queue) > 0 {
			f := call.queue[0]
			call.queue = call.queue[1:]
			call.mu.Unlock()
			return f, nil
		}
		if call.failure != nil {
			err := call.failure
			call.mu.Unlock()
			return frame{}, err
		}
		wake := call.wake
		call.mu.Unlock()
		<-wake
	}
}

func (call *clientCall) fail(err error) {
	call.mu.Lock()
	if call.failure != nil || (call.terminal && len(call.queue) > 0) {
		call.mu.Unlock()
		return
	}
	call.failure = err
	call.terminal = true
	close(call.wake)
	call.wake = make(chan struct{})
	call.mu.Unlock()
	call.done()
}

// abort fails the call locally and tells the peer.
func (call *clientCall) abort(err error, reason string) {
	call.mu.Lock()
	finished := call.terminal
	call.mu.Unlock()
	if finished {
		return
	}
	call.fail(err)
	_ = call.conn.send(frame{Kind: "call.cancel", CallID: call.id, Reason: reason})
}

func (call *clientCall) done() {
	if call.timer != nil {
		call.timer.Stop()
	}
	call.mu.Lock()
	if call.idleTimer != nil {
		call.idleTimer.Stop()
	}
	call.mu.Unlock()
	if call.stop != nil {
		call.stop()
	}
	if call.inputCredit != nil {
		call.inputCredit.close(&Error{Code: CodeCancelled, Message: "Call is closed"})
	}
	call.client.mu.Lock()
	if call.client.calls[call.id] == call {
		delete(call.client.calls, call.id)
	}
	call.client.mu.Unlock()
}

func (call *clientCall) armIdle() {
	if call.idle <= 0 {
		return
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.idleTimer != nil {
		call.idleTimer.Stop()
	}
	if call.outputEnded || call.terminal {
		return
	}
	call.idleTimer = time.AfterFunc(call.idle, func() {
		call.abort(detailed(CodeDeadlineExceeded, "Output stream idle timeout", "client", "idle", false), "deadline_exceeded")
	})
}

// consumed grants the server one more output credit.
func (call *clientCall) consumed() {
	call.mu.Lock()
	open := !call.outputEnded && !call.terminal
	if open {
		call.outputAllowance++
	}
	call.mu.Unlock()
	if open {
		_ = call.conn.send(frame{Kind: "stream.window", CallID: call.id, Direction: "server", Credit: int64p(1)})
	}
}

func (call *clientCall) sendInput(ctx context.Context, payload json.RawMessage) error {
	call.mu.Lock()
	closed := call.inputClosed
	call.mu.Unlock()
	if closed {
		return &Error{Code: CodeProtocolError, Message: "Input stream is closed"}
	}
	if err := call.inputCredit.acquire(ctx); err != nil {
		call.mu.Lock()
		failure := call.failure
		call.mu.Unlock()
		if failure != nil {
			return failure
		}
		return err
	}
	call.mu.Lock()
	seq := call.inputSeq
	call.inputSeq++
	call.mu.Unlock()
	item := frame{Kind: "stream.item", CallID: call.id, Direction: "client", Sequence: &seq, Payload: payload}
	if call.e2e != nil {
		item = call.e2e.sealFrame(item)
	}
	err := call.conn.send(item)
	if e := frameTooLarge("client", err); e != nil {
		call.abort(e, "frame_too_large") // the call is open at the peer
		return e
	}
	if err != nil {
		return call.conn.lostAfterSend()
	}
	return nil
}

func (call *clientCall) closeInput() error {
	call.mu.Lock()
	closed := call.inputClosed
	call.inputClosed = true
	call.mu.Unlock()
	if closed {
		return nil
	}
	if err := call.conn.send(frame{Kind: "stream.end", CallID: call.id, Direction: "client"}); err != nil {
		return call.conn.lostAfterSend()
	}
	return nil
}

// result waits for the terminal frame of a unary or client-stream call.
func (call *clientCall) result() (json.RawMessage, map[string]string, error) {
	for {
		f, err := call.next()
		if err != nil {
			return nil, nil, err
		}
		switch f.Kind {
		case "call.result":
			return f.Payload, f.Metadata, nil
		case "call.error":
			return nil, f.Metadata, errorFromPayload(f.Error)
		}
	}
}

// --- typed calls -----------------------------------------------------------

func (c *Client) buildInfo(service, method, stream string, opts []CallOption) *CallInfo {
	o := &CallOptions{}
	for _, opt := range c.defaultOpts {
		opt(o)
	}
	for _, opt := range opts {
		opt(o)
	}
	return &CallInfo{Service: service, Method: method, Stream: stream, Options: o}
}

func (c *Client) runChain(ctx context.Context, info *CallInfo, innermost ClientCallNext) error {
	next := innermost
	for i := len(c.opts.Interceptors) - 1; i >= 0; i-- {
		interceptor, inner := c.opts.Interceptors[i], next
		next = func(ctx context.Context, info *CallInfo) error { return interceptor(ctx, info, inner) }
	}
	if info.Stream == "unary" && !c.opts.Retry.Disabled {
		inner := next
		next = func(ctx context.Context, info *CallInfo) error { return c.retry(ctx, info, inner) }
	}
	return next(ctx, info)
}

func (c *Client) retry(ctx context.Context, info *CallInfo, next ClientCallNext) error {
	policy := *c.opts.Retry
	if policy.MaxAttempts == 0 {
		policy.MaxAttempts = DefaultRetry.MaxAttempts
	}
	if policy.InitialDelay == 0 {
		policy.InitialDelay, policy.MaxDelay, policy.Multiplier, policy.Jitter = DefaultRetry.InitialDelay, DefaultRetry.MaxDelay, DefaultRetry.Multiplier, DefaultRetry.Jitter
	}
	if policy.RetryCodes == nil {
		policy.RetryCodes = DefaultRetry.RetryCodes
	}
	mayRetry := info.Options.Idempotent || info.Options.IdempotencyKey != ""
	var deadline time.Time
	if info.Options.Timeout > 0 {
		deadline = time.Now().Add(info.Options.Timeout)
	}
	for attempt := 1; ; attempt++ {
		err := next(ctx, info)
		e, ok := AsError(err)
		if err == nil || !ok || !mayRetry || !e.Retryable || !slices.Contains(policy.RetryCodes, e.Code) || attempt >= policy.MaxAttempts {
			if ok && attempt > 1 {
				details := map[string]any{}
				for k, v := range e.Details {
					details[k] = v
				}
				details["attempts"] = attempt
				return &Error{Code: e.Code, Message: e.Message, Retryable: e.Retryable, Details: details}
			}
			return err
		}
		delay := policy.delay(attempt)
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= delay {
				return err
			}
			info.Options.Timeout = remaining - delay
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return contextError(ctx)
		}
	}
}

// decodeReceived checks what the server sent against this client's types:
// a mismatch is version skew between the two (protocol_error from the client).
func decodeReceived[T any](raw json.RawMessage, reason string) (T, error) {
	var value T
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	if vs := validate(schemaOf(reflect.TypeFor[T]()), raw); len(vs) > 0 {
		message := "Invalid response"
		if reason == "invalid_output_item" {
			message = "Invalid output stream item"
		}
		e := detailed(CodeProtocolError, message, "client", reason, false)
		e.Details["violations"] = violationList(vs)
		return value, e
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, detailed(CodeProtocolError, "Invalid response", "client", reason, false)
	}
	return value, nil
}

// Unary makes a request–response call.
func Unary[Req, Resp any](ctx context.Context, c Caller, service, method string, req Req, opts ...CallOption) (Resp, error) {
	var resp Resp
	payload, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	raw, _, err := c.unaryRaw(ctx, service, method, payload, opts)
	if err != nil {
		return resp, err
	}
	resp, err = decodeReceived[Resp](raw, "invalid_response")
	return resp, err
}

// unaryRaw is *Client's WebSocket implementation of Caller.
func (c *Client) unaryRaw(ctx context.Context, service, method string, payload json.RawMessage, opts []CallOption) (json.RawMessage, map[string]string, error) {
	var result json.RawMessage
	var trailers map[string]string
	info := c.buildInfo(service, method, "unary", opts)
	err := c.runChain(ctx, info, func(ctx context.Context, info *CallInfo) error {
		for attempt := 0; ; attempt++ {
			call, err := c.open(ctx, info, payload)
			if err != nil {
				return err
			}
			raw, terminal, err := call.result()
			if e, ok := AsError(err); ok && e.Reason() == "e2e_session_unknown" && attempt == 0 {
				// The instance lost the session (it reconnected): the call
				// never ran. Handshake again on a new connection and retry.
				c.dropConn(call.conn)
				continue
			}
			info.Trailers = terminal
			trailers = terminal
			result = raw
			return err
		}
	})
	return result, trailers, err
}

// ClientStream sends items and returns the server's single answer.
func ClientStream[Req, Item, Resp any](ctx context.Context, c Caller, service, method string, req Req, items func(yield func(Item) bool), opts ...CallOption) (Resp, error) {
	var resp Resp
	payload, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	raw, _, err := c.clientStreamRaw(ctx, service, method, payload, func(yield func(json.RawMessage) bool) {
		for item := range items {
			encoded, err := json.Marshal(item)
			if err != nil || !yield(encoded) {
				return
			}
		}
	}, opts)
	if err != nil {
		return resp, err
	}
	resp, err = decodeReceived[Resp](raw, "invalid_response")
	return resp, err
}

// clientStreamRaw is *Client's WebSocket implementation of Caller.
func (c *Client) clientStreamRaw(ctx context.Context, service, method string, payload json.RawMessage, items func(yield func(json.RawMessage) bool), opts []CallOption) (json.RawMessage, map[string]string, error) {
	var result json.RawMessage
	var trailers map[string]string
	info := c.buildInfo(service, method, "client_stream", opts)
	err := c.runChain(ctx, info, func(ctx context.Context, info *CallInfo) error {
		call, err := c.open(ctx, info, payload)
		if err != nil {
			return err
		}
		pumpCtx, stopPump := context.WithCancel(ctx)
		defer stopPump()
		go func() {
			for raw := range items {
				if call.sendInput(pumpCtx, raw) != nil {
					return
				}
			}
			_ = call.closeInput()
		}()
		raw, terminal, err := call.result()
		info.Trailers = terminal
		trailers = terminal
		result = raw
		return err
	})
	return result, trailers, err
}

// ClientStreamSeq sends items from an iter.Seq2[Item, error] and returns the server's single answer.
func ClientStreamSeq[Req, Item, Resp any](ctx context.Context, c Caller, service, method string, req Req, items iter.Seq2[Item, error], opts ...CallOption) (Resp, error) {
	var resp Resp
	payload, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	var producerErr error
	raw, _, err := c.clientStreamRaw(ctx, service, method, payload, func(yield func(json.RawMessage) bool) {
		for item, itemErr := range items {
			if itemErr != nil {
				producerErr = itemErr
				return
			}
			encoded, err := json.Marshal(item)
			if err != nil {
				producerErr = err
				return
			}
			if !yield(encoded) {
				return
			}
		}
	}, opts)
	if err != nil {
		return resp, err
	}
	if producerErr != nil {
		return resp, producerErr
	}
	resp, err = decodeReceived[Resp](raw, "invalid_response")
	return resp, err
}

// streamSource is what Stream needs from an open stream: the WebSocket
// clientCall and the HTTP NDJSON reader both implement it.
type streamSource interface {
	next() (frame, error)
	consumed()
	abort(err error, reason string)
}

// rawDuplex is an open duplex call; WebSocket only.
type rawDuplex interface {
	streamSource
	send(item json.RawMessage) error
	closeSend() error
}

// Stream is a stream of items from the server.
type Stream[Item any] struct {
	source   streamSource
	done     bool
	trailers map[string]string
}

// Recv returns the next item, io.EOF when the stream ends normally, or the
// call's error.
func (s *Stream[Item]) Recv() (Item, error) {
	var zero Item
	if s.done {
		return zero, io.EOF
	}
	for {
		f, err := s.source.next()
		if err != nil {
			s.done = true
			return zero, err
		}
		switch f.Kind {
		case "stream.item":
			item, err := decodeReceived[Item](f.Payload, "invalid_output_item")
			if err != nil {
				s.source.abort(err, "invalid_output_item")
				s.done = true
				return zero, err
			}
			s.source.consumed()
			return item, nil
		case "call.result":
			s.done, s.trailers = true, f.Metadata
			return zero, io.EOF
		case "call.error":
			s.done, s.trailers = true, f.Metadata
			return zero, errorFromPayload(f.Error)
		}
	}
}

// All ranges over the stream: for item, err := range stream.All() { … }.
func (s *Stream[Item]) All() func(yield func(Item, error) bool) {
	return func(yield func(Item, error) bool) {
		for {
			item, err := s.Recv()
			if err == io.EOF {
				return
			}
			if !yield(item, err) || err != nil {
				if err == nil {
					s.Close()
				}
				return
			}
		}
	}
}

// Trailers are the server's trailers once the stream has ended.
func (s *Stream[Item]) Trailers() map[string]string { return s.trailers }

// Close cancels the stream if it is still running.
func (s *Stream[Item]) Close() {
	if !s.done {
		s.done = true
		s.source.abort(&Error{Code: CodeCancelled, Message: "Call was cancelled"}, "client_closed")
	}
}

func openStream[Item any](ctx context.Context, c *Client, service, method, shape string, payload json.RawMessage, opts []CallOption) (*clientCall, error) {
	info := c.buildInfo(service, method, shape, opts)
	var call *clientCall
	err := c.runChain(ctx, info, func(ctx context.Context, info *CallInfo) error {
		var err error
		call, err = c.open(ctx, info, payload)
		return err
	})
	return call, err
}

// ServerStream opens a call that streams items back.
func ServerStream[Req, Item any](ctx context.Context, c Caller, service, method string, req Req, opts ...CallOption) (*Stream[Item], error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	source, err := c.serverStreamRaw(ctx, service, method, payload, opts)
	if err != nil {
		return nil, err
	}
	return &Stream[Item]{source: source}, nil
}

// serverStreamRaw is *Client's WebSocket implementation of Caller.
func (c *Client) serverStreamRaw(ctx context.Context, service, method string, payload json.RawMessage, opts []CallOption) (streamSource, error) {
	info := c.buildInfo(service, method, "server_stream", opts)
	var call *clientCall
	err := c.runChain(ctx, info, func(ctx context.Context, info *CallInfo) error {
		var err error
		call, err = c.open(ctx, info, payload)
		return err
	})
	if err != nil {
		return nil, err
	}
	return call, nil
}

// ServerStreamSeq returns an iter.Seq2[Item, error] that opens a server-stream call
// on first iteration and yields items until io.EOF or error.
func ServerStreamSeq[Req, Item any](ctx context.Context, c Caller, service, method string, req Req, opts ...CallOption) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		var zero Item
		stream, err := ServerStream[Req, Item](ctx, c, service, method, req, opts...)
		if err != nil {
			yield(zero, err)
			return
		}
		defer stream.Close()
		for {
			item, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if !yield(item, err) || err != nil {
				return
			}
		}
	}
}

// DuplexCall is an open duplex call: Send input items while Recv-ing output.
// Read output concurrently with sending: a caller that only sends stalls
// once the server's output credit runs out.
type DuplexCall[In, Out any] struct {
	Stream[Out]
	raw rawDuplex
}

// Send sends one input item, waiting for the server's credit.
func (d *DuplexCall[In, Out]) Send(item In) error {
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	return d.raw.send(raw)
}

// CloseSend half-closes the input.
func (d *DuplexCall[In, Out]) CloseSend() error { return d.raw.closeSend() }

// clientRawDuplex adapts an open WebSocket call to rawDuplex.
type clientRawDuplex struct {
	call *clientCall
	ctx  context.Context
}

func (d *clientRawDuplex) next() (frame, error)            { return d.call.next() }
func (d *clientRawDuplex) consumed()                       { d.call.consumed() }
func (d *clientRawDuplex) abort(err error, reason string)  { d.call.abort(err, reason) }
func (d *clientRawDuplex) send(item json.RawMessage) error { return d.call.sendInput(d.ctx, item) }
func (d *clientRawDuplex) closeSend() error                { return d.call.closeInput() }

// duplexRaw is *Client's WebSocket implementation of Caller.
func (c *Client) duplexRaw(ctx context.Context, service, method string, payload json.RawMessage, opts []CallOption) (rawDuplex, error) {
	info := c.buildInfo(service, method, "duplex", opts)
	var call *clientCall
	err := c.runChain(ctx, info, func(ctx context.Context, info *CallInfo) error {
		var err error
		call, err = c.open(ctx, info, payload)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &clientRawDuplex{call: call, ctx: ctx}, nil
}

// Duplex opens a duplex call (docs/protocol.md → Duplex calls). It is never
// retried and takes no idempotency key; HTTP transports refuse it.
func Duplex[Req, In, Out any](ctx context.Context, c Caller, service, method string, req Req, opts ...CallOption) (*DuplexCall[In, Out], error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	raw, err := c.duplexRaw(ctx, service, method, payload, opts)
	if err != nil {
		return nil, err
	}
	return &DuplexCall[In, Out]{Stream: Stream[Out]{source: raw}, raw: raw}, nil
}
