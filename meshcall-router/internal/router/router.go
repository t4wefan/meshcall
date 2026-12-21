package router

import (
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/t4wefan/meshcall/meshcall-router/internal/localsock"
)

type Config struct {
	Host     string
	Port     int
	UnixPath string
	// Pipe is a named pipe name (\\.\pipe\<Pipe>); Windows only, where it is
	// the local transport instead of a Unix socket.
	Pipe         string
	MaxFrameSize int
	// MaxCallsPerConnection bounds the calls one connection has in flight
	// (0: DefaultMaxCallsPerConnection; negative: no limit).
	MaxCallsPerConnection int
	// ShutdownTimeout is how long Shutdown lets calls in flight finish
	// (0: DefaultShutdownTimeout; negative: no wait).
	ShutdownTimeout time.Duration
	// OutboxSize bounds the bytes queued for one peer that is not reading;
	// it must hold at least one frame of MaxFrameSize.
	OutboxSize int
	Auth       *Auth
	// DeadlineGrace is added to every call's timeout_ms before the router
	// enforces it, so the service's own deadline_exceeded normally arrives first.
	DeadlineGrace time.Duration
	// IdleTimeout closes a connection that has sent no frame for this long.
	// Connecting peers must ping more often than this.
	IdleTimeout time.Duration
	// BreakerThreshold consecutive failures open an instance's circuit for
	// BreakerCooldown; then one probe call is admitted. See breaker.go.
	BreakerThreshold int
	BreakerCooldown  time.Duration
	// MaxAnonymousConnections bounds WebSocket connections made without
	// credentials, inside MaxConnections, so anonymous load cannot lock out
	// credentialed clients and services. Zero means the default.
	MaxAnonymousConnections int
	// HTTP calls (httpapi.go). HTTPDefaultTimeout applies to unary and
	// client-stream calls that send no MeshCall-Timeout-Ms; HTTPMaxTimeout,
	// when set, refuses longer requested or default timeouts; HTTPMaxInflight
	// caps concurrent HTTP calls (429 beyond); HTTPCORSOrigins lists browser
	// origins allowed to call (exact match, or "*").
	HTTPDefaultTimeout time.Duration
	HTTPMaxTimeout     time.Duration
	HTTPMaxInflight    int
	HTTPCORSOrigins    []string
	// MaxConnections bounds open WebSocket connections; past it new upgrades
	// are refused with 503. HTTP calls are not counted: their admission is a
	// separate design (#8). Zero means the default.
	MaxConnections int
	// TokenMaxTTL bounds issue_token and renew_token ttl_seconds (0: the
	// default, 30 days). MaxTokens bounds outstanding temporary tokens,
	// expired ones still holding connections included (0: the default).
	TokenMaxTTL time.Duration
	MaxTokens   int
	// MaxTunnels bounds active tunnels plus in-flight offers (0: DefaultMaxTunnels).
	MaxTunnels int
	// MaxRoutes bounds concurrent calls routed on this node (0: DefaultMaxRoutes).
	MaxRoutes int
	// MetricsListen, when set, serves Prometheus metrics on this TCP address
	// (never on the public listener: labels name services and methods).
	MetricsListen string
	// PublicURLs advertises ws:// / wss:// addresses for this Router via
	// meshcall.router.v1.Endpoints/list. EndpointsRefresh sets refresh_after_seconds.
	PublicURLs       []string
	EndpointsRefresh time.Duration
	// Cluster, when set, makes this Router one node of a Router cluster
	// (cluster.go). Only a TCP Router can be one.
	Cluster *ClusterConfig
}

const (
	DefaultDeadlineGrace           = 500 * time.Millisecond
	DefaultIdleTimeout             = 45 * time.Second
	DefaultMaxConnections          = 10000
	DefaultMaxAnonymousConnections = 1000
	DefaultHTTPDefaultTimeout      = 30 * time.Second
	DefaultHTTPMaxInflight         = 10000
	// DefaultMaxFrameSize is also the largest frame size accepted.
	DefaultMaxFrameSize = 64 << 20
	DefaultOutboxSize   = 256 << 20

	DefaultTokenMaxTTL = 30 * 24 * time.Hour
	DefaultMaxTokens   = 65536
	DefaultMaxTunnels  = 65536
	DefaultMaxRoutes   = 65536

	DefaultMaxCallsPerConnection = 1000
	DefaultShutdownTimeout       = 10 * time.Second
)

// closeReason fits text into a WebSocket close frame (at most 123 bytes).
func closeReason(text string) string {
	if len(text) <= 123 {
		return text
	}
	cut := 120
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

// Credentials in hello are refused with 4000 + the HTTP status the same
// credentials get in an Authorization header (docs/protocol.md → Connection
// handshake): 4401 unauthenticated, 4403 permission denied, 4429 a
// temporary limit, 4503 temporarily unable to authenticate.
const (
	StatusPermissionDenied  websocket.StatusCode = 4403
	StatusResourceExhausted websocket.StatusCode = 4429
	StatusAuthUnavailable   websocket.StatusCode = 4503
)

func (f *authFailure) closeStatus() websocket.StatusCode {
	switch f.status {
	case http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return websocket.StatusCode(4000 + f.status)
	}
	return StatusUnauthenticated
}

// StatusUnauthenticated closes a WebSocket whose hello credentials failed:
// the HTTP 401 of an upgrade, sent after it.
const StatusUnauthenticated websocket.StatusCode = 4401

// closeGrace bounds how long Close waits for connections to flush their last
// frames and finish the closing handshake before cutting them.
const closeGrace = 2 * time.Second

type Ready struct {
	Kind     string `json:"kind"`
	Protocol string `json:"protocol"`
	PID      int    `json:"pid"`
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
	UnixPath string `json:"unix_path,omitempty"`
	Pipe     string `json:"pipe,omitempty"`
	// Metrics is the address /metrics is served on, when enabled.
	Metrics string `json:"metrics,omitempty"`
	// Node and ClusterAddress identify a cluster node and its node links.
	Node           string `json:"node,omitempty"`
	ClusterAddress string `json:"cluster_address,omitempty"`
}

type peer struct {
	conn        *websocket.Conn
	ctx         context.Context
	cancel      context.CancelFunc
	out         *outbox
	user        *User
	id          string
	role        string
	instanceID  string
	services    []service
	inflight    int // calls routed to this instance
	calls       int // calls this client has open, including joined idempotent calls
	maxInflight int // 0 = unlimited
	health      health
	draining    bool
	drops       *atomic.Uint64 // the Router's outbox-overflow counter
	// capabilities from hello; "tunnels" means the instance answers offers.
	capabilities []string
	admitted     bool                   // counted against a tunnel's connections
	tokenCounted bool                   // counted against its token's connections
	refusal      atomic.Pointer[string] // why the Router is ending it, once refused
	// home is set on an instance registered on another cluster node: it has
	// no connection here, and its calls go over the home node's link.
	home         *clusterNode
	remoteOwner  string
	remotePeerID string
	// node is set on a node link (role "node"): the node at the other end.
	node *clusterNode
	// Active liveness probe state used when the same principal reconnects with
	// a duplicate instance_id (e.g. after sleep or NAT drop).
	probeMu    sync.Mutex
	probeNonce string
	probeAck   chan struct{}
}

func (p *peer) notifyPong(nonce string) {
	p.probeMu.Lock()
	if p.probeAck != nil && (p.probeNonce == "" || nonce == p.probeNonce) {
		ch := p.probeAck
		p.probeAck = nil
		p.probeNonce = ""
		close(ch)
	}
	p.probeMu.Unlock()
}

// probeAlive sends a protocol ping and waits up to timeout for a matching pong.
// Returns true iff the peer responds before timeout and its context stays alive.
func (p *peer) probeAlive(timeout time.Duration) bool {
	if p.ctx == nil || p.ctx.Err() != nil || p.out == nil {
		return false
	}
	nonce := "probe-" + randomHex(8)
	ack := make(chan struct{})
	p.probeMu.Lock()
	if p.probeAck != nil {
		// Join an already in-flight probe on this peer.
		ack = p.probeAck
		p.probeMu.Unlock()
	} else {
		p.probeNonce = nonce
		p.probeAck = ack
		p.probeMu.Unlock()
		p.send(frame{Kind: "ping", Nonce: nonce})
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ack:
		return true
	case <-p.ctx.Done():
		return false
	case <-timer.C:
		p.probeMu.Lock()
		if p.probeAck == ack {
			p.probeAck = nil
			p.probeNonce = ""
		}
		p.probeMu.Unlock()
		return false
	}
}

func (p *peer) send(f frame) {
	if p.out == nil {
		return // another node's instance; routes reach it through route.link
	}
	if !p.out.push(f) {
		if p.drops != nil {
			p.drops.Add(1)
		}
		p.cancel() // Disconnect a slow peer instead of growing memory indefinitely.
	}
}

// writeLoop sends queued frames. goingAway reports, once the queue is empty,
// that a stopping Router is done with the peer: it is closed with 1001.
func (p *peer) writeLoop(maxFrameSize int, goingAway func() bool) {
	for {
		f, ok := p.out.pop()
		if !ok {
			if goingAway() {
				_ = p.conn.Close(websocket.StatusGoingAway, "router shutting down")
				p.cancel()
				return
			}
			select {
			case <-p.ctx.Done():
				return
			case <-p.out.ready:
				continue
			}
		}
		if len(f.raw) > maxFrameSize {
			p.cancel()
			return
		}
		ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
		err := p.conn.Write(ctx, websocket.MessageText, f.raw)
		cancel()
		if err != nil {
			// Refused: writes fail once the close frame is out, and cutting the
			// socket now would reset it before the client reads that frame.
			if p.refusal.Load() == nil {
				p.cancel()
			}
			return
		}
	}
}

type route struct {
	id       string
	service  string
	method   string
	started  time.Time
	client   *peer
	instance *peer
	probe    bool // claimed a half-open circuit breaker probe slot
	deadline time.Time
	index    int         // position in Router.deadlines, or -1
	dedup    *dedupEntry // set when the call carries an idempotency key
	// link is set when instance is on another cluster node: the node link
	// the call was opened on, which carries all its frames. outID is set when
	// rt.client == rt.link (I -> O -> I loopback) so the outbound call uses a
	// distinct wire call_id on the shared link.
	link  *peer
	outID string
	// Item credit outstanding in each direction: granted by the consumer's
	// stream.window frames, spent by the producer's stream.item frames.
	clientCredit, serverCredit int64
}

// toInstance sends a frame towards the route's instance.
func (rt *route) toInstance(f frame) {
	if rt.link != nil {
		if rt.outID != "" && f.CallID != rt.outID {
			f = withCallID(f, rt.outID)
		}
		rt.link.send(f)
		return
	}
	rt.instance.send(f)
}

// credit applies a stream.window or stream.item to the route's credit and
// reports whether the frame may be forwarded: false for an item beyond it.
// allowedFrame has already matched each direction to the role that sends it.
func (rt *route) credit(f frame) bool {
	counter := &rt.clientCredit
	if f.Direction == "server" {
		counter = &rt.serverCredit
	}
	switch f.Kind {
	case "stream.window":
		if *counter > math.MaxInt64-*f.Credit {
			*counter = math.MaxInt64
		} else {
			*counter += *f.Credit
		}
	case "stream.item":
		if *counter == 0 {
			return false
		}
		*counter--
	}
	return true
}

type Router struct {
	config     Config
	listener   net.Listener
	socketInfo os.FileInfo
	http       *http.Server
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	closed     bool
	// draining is set by Shutdown and Close; stopping mirrors it for the
	// writers' unlocked fast path.
	draining     bool
	stopping     atomic.Bool
	drained      chan struct{} // closed when a draining Router has no routes
	peersGone    chan struct{} // closed when a closed Router has no peers
	peers        map[*peer]struct{}
	instances    map[string]*peer
	services     map[string]*pool
	routes       map[string]*route
	forwarded    map[string]*route
	deadlines    deadlineHeap
	deadlineWake chan struct{}
	dedup        map[string]*dedupEntry
	// Tunnels (tunnel.go): by id, by credential digest, offers in flight by
	// the Router's call id, and by the issuer's call id.
	tunnels         map[string]*tunnel
	tunnelsByDigest map[[32]byte]*tunnel
	offers          map[string]*offer
	opening         map[string]*offer
	// connections counts admitted WebSocket connections; anonymous counts
	// those among them made without credentials.
	connections   atomic.Int64
	anonymous     atomic.Int64
	httpInflight  atomic.Int64
	metrics       *metrics
	metricsServer *http.Server
	cluster       *cluster // nil unless Config.Cluster is set
	dedupOrder    *list.List
	wg            sync.WaitGroup
	closeOnce     sync.Once
	done          chan struct{}
	ready         Ready
	probeTimeout  time.Duration // liveness probe wait on same-principal duplicate instance_id (default 2s)
}

func Start(config Config) (*Router, error) {
	if config.MaxFrameSize == 0 {
		config.MaxFrameSize = DefaultMaxFrameSize
	}
	if config.MaxFrameSize < 1 || config.MaxFrameSize > DefaultMaxFrameSize {
		return nil, errors.New("max-frame-size must be between 1 and 67108864")
	}
	if config.MaxCallsPerConnection == 0 {
		config.MaxCallsPerConnection = DefaultMaxCallsPerConnection
	}
	if config.TokenMaxTTL == 0 {
		config.TokenMaxTTL = DefaultTokenMaxTTL
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = DefaultMaxTokens
	}
	if config.TokenMaxTTL < time.Second || config.MaxTokens < 1 {
		return nil, errors.New("token-max-ttl must be at least 1s and max-tokens at least 1")
	}
	if config.MaxTunnels == 0 {
		config.MaxTunnels = DefaultMaxTunnels
	}
	if config.MaxTunnels < 1 {
		return nil, errors.New("max-tunnels must be at least 1")
	}
	if config.MaxRoutes == 0 {
		config.MaxRoutes = DefaultMaxRoutes
	}
	if config.MaxRoutes < 1 {
		return nil, errors.New("max-routes must be at least 1")
	}
	if config.Auth != nil {
		config.Auth.setTokenLimits(config.TokenMaxTTL, config.MaxTokens)
	}
	if config.ShutdownTimeout == 0 {
		config.ShutdownTimeout = DefaultShutdownTimeout
	}
	if config.OutboxSize == 0 {
		config.OutboxSize = DefaultOutboxSize
	}
	if config.OutboxSize < config.MaxFrameSize {
		return nil, errors.New("outbox-size must be at least max-frame-size")
	}
	if config.DeadlineGrace == 0 {
		config.DeadlineGrace = DefaultDeadlineGrace
	}
	if config.IdleTimeout == 0 {
		config.IdleTimeout = DefaultIdleTimeout
	}
	if config.DeadlineGrace < 0 || config.IdleTimeout < time.Second {
		return nil, errors.New("deadline-grace must be non-negative and idle-timeout at least 1s")
	}
	if config.MaxConnections == 0 {
		config.MaxConnections = DefaultMaxConnections
	}
	if config.MaxConnections < 0 {
		return nil, errors.New("max connections must be positive")
	}
	if config.HTTPDefaultTimeout == 0 {
		config.HTTPDefaultTimeout = DefaultHTTPDefaultTimeout
	}
	if config.HTTPMaxInflight == 0 {
		config.HTTPMaxInflight = DefaultHTTPMaxInflight
	}
	if config.HTTPDefaultTimeout < 0 || config.HTTPMaxTimeout < 0 || config.HTTPMaxInflight < 0 {
		return nil, errors.New("HTTP timeouts and limits must be positive")
	}
	if config.HTTPMaxTimeout > 0 && config.HTTPDefaultTimeout > config.HTTPMaxTimeout {
		config.HTTPDefaultTimeout = config.HTTPMaxTimeout
	}
	if config.MaxAnonymousConnections == 0 {
		config.MaxAnonymousConnections = DefaultMaxAnonymousConnections
	}
	if config.MaxAnonymousConnections < 0 {
		return nil, errors.New("max anonymous connections must be positive")
	}
	if config.BreakerThreshold == 0 {
		config.BreakerThreshold = DefaultBreakerThreshold
	}
	if config.BreakerCooldown == 0 {
		config.BreakerCooldown = DefaultBreakerCooldown
	}
	if config.BreakerThreshold < 1 || config.BreakerCooldown <= 0 {
		return nil, errors.New("breaker-threshold must be positive and breaker-cooldown greater than zero")
	}
	if config.Port < 0 || config.Port > 65535 {
		return nil, errors.New("port must be between 0 and 65535")
	}
	if config.Cluster != nil && (config.Pipe != "" || config.UnixPath != "") {
		return nil, errors.New("a cluster node listens on TCP: a Router on a Unix socket or named pipe is local and never joins a cluster")
	}
	var err error
	if config.PublicURLs, err = validatePublicURLs(config.PublicURLs); err != nil {
		return nil, err
	}
	var listener net.Listener
	if config.Pipe != "" {
		if config.Host != "" || config.Port != 0 || config.UnixPath != "" {
			return nil, errors.New("a named pipe cannot be combined with host, port or a Unix socket")
		}
		if config.Pipe, err = localsock.PipeName(config.Pipe); err != nil {
			return nil, err
		}
		listener, err = localsock.ListenPipe(config.Pipe)
	} else if config.UnixPath != "" {
		if !localsock.UnixSupported() {
			return nil, localsock.ErrUnixOnWindows
		}
		if config.Host != "" || config.Port != 0 {
			return nil, errors.New("Unix socket cannot be combined with host or port")
		}
		config.UnixPath, err = filepath.Abs(config.UnixPath)
		if err != nil {
			return nil, err
		}
		if len(config.UnixPath) > 103 {
			return nil, errors.New("Unix socket path exceeds the portable 103-byte limit")
		}
		if _, err := os.Lstat(config.UnixPath); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("Unix socket path already exists or is inaccessible")
		}
		if err := os.MkdirAll(filepath.Dir(config.UnixPath), 0750); err != nil {
			return nil, err
		}
		listener, err = net.Listen("unix", config.UnixPath)
	} else {
		if config.Host == "" {
			config.Host = "127.0.0.1"
		}
		listener, err = net.Listen("tcp", net.JoinHostPort(config.Host, fmt.Sprint(config.Port)))
	}
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	var socketInfo os.FileInfo
	if unix, ok := listener.(*net.UnixListener); ok {
		unix.SetUnlinkOnClose(false)
		socketInfo, err = os.Lstat(config.UnixPath)
		if err != nil {
			_ = listener.Close()
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Router{
		config: config, listener: listener, socketInfo: socketInfo, ctx: ctx, cancel: cancel,
		peers: make(map[*peer]struct{}), instances: make(map[string]*peer),
		services: make(map[string]*pool), routes: make(map[string]*route), forwarded: make(map[string]*route), done: make(chan struct{}),
		drained: make(chan struct{}), peersGone: make(chan struct{}),
		deadlineWake: make(chan struct{}, 1),
		dedup:        make(map[string]*dedupEntry),
		tunnels:      make(map[string]*tunnel), tunnelsByDigest: make(map[[32]byte]*tunnel),
		offers: make(map[string]*offer), opening: make(map[string]*offer),
		dedupOrder: list.New(),
		metrics:    newMetrics(),
	}
	r.wg.Add(1)
	go r.expireLoop()
	if config.Auth != nil {
		r.wg.Add(1)
		go r.tokenReapLoop()
	}
	r.ready = Ready{Kind: "router.ready", Protocol: Protocol, PID: os.Getpid(), UnixPath: config.UnixPath, Pipe: config.Pipe}
	if tcp, ok := listener.Addr().(*net.TCPAddr); ok {
		r.ready.Host, r.ready.Port = config.Host, tcp.Port
	}
	if config.MetricsListen != "" {
		if err := r.startMetrics(config.MetricsListen); err != nil {
			cancel()
			_ = listener.Close()
			return nil, err
		}
	}
	if config.Cluster != nil {
		if r.cluster, err = startCluster(r, *config.Cluster); err != nil {
			cancel()
			_ = listener.Close()
			if r.metricsServer != nil {
				_ = r.metricsServer.Close()
			}
			return nil, err
		}
		r.ready.Node, r.ready.ClusterAddress = r.cluster.id, r.cluster.advertise
	}
	r.http = &http.Server{
		Handler: http.HandlerFunc(r.handle), ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 16 * 1024,
	}
	go func() {
		if err := r.http.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !r.stopping.Load() {
			slog.Error("router listener stopped", "error", err)
			go r.Close()
		}
	}()
	return r, nil
}

// Snapshot is a read-only view of registration state for tooling and tests.
type Snapshot struct {
	// Instances maps a service name to the ids of instances currently in its
	// pool (draining instances are excluded).
	Instances map[string][]string
	// Methods maps a service name to its registered methods and stream kinds.
	Methods map[string]map[string]string
	// Contracts holds the portable contract entry registered for each
	// service, when the instances provided one.
	Contracts map[string]json.RawMessage
	// Targeted lists services whose calls must name an instance.
	Targeted map[string]bool
	Routes   int
	Peers    int
	// Health describes every registered instance.
	Health map[string]InstanceHealth
	// Tunnels lists open tunnels, without credentials.
	Tunnels []TunnelInfo
	// Cluster is this node's view of its cluster, when it is a node.
	Cluster *ClusterStatus
}

type InstanceHealth struct {
	Inflight    int
	MaxInflight int
	Breaker     string // closed | open | half_open
	Failures    int
	Draining    bool
	// Node is the cluster node the instance is connected to, in a cluster.
	// For another node's instance, Inflight and the breaker are this node's
	// view of the calls it forwarded.
	Node string
}

func (r *Router) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := Snapshot{
		Instances: make(map[string][]string, len(r.services)),
		Methods:   make(map[string]map[string]string, len(r.services)),
		Contracts: make(map[string]json.RawMessage, len(r.services)),
		Targeted:  make(map[string]bool, len(r.services)),
		Routes:    len(r.routes),
		Peers:     len(r.peers),
		Health:    make(map[string]InstanceHealth, len(r.instances)),
		Tunnels:   r.tunnelSnapshot(),
	}
	if r.cluster != nil {
		snapshot.Cluster = r.cluster.status()
	}
	now := time.Now()
	for id, p := range r.instances {
		snapshot.Health[id] = InstanceHealth{
			Inflight: p.inflight, MaxInflight: p.maxInflight,
			Breaker: string(p.health.state(now)), Failures: p.health.failures, Draining: p.draining,
			Node: r.nodeOf(p),
		}
	}
	for name, pool := range r.services {
		ids := make([]string, 0, len(pool.instances))
		for _, p := range pool.instances {
			ids = append(ids, p.instanceID)
		}
		snapshot.Instances[name] = ids
		methods := make(map[string]string, len(pool.methods))
		for _, m := range pool.methods {
			methods[m.Name] = m.Stream
		}
		snapshot.Methods[name] = methods
		if pool.targeted {
			snapshot.Targeted[name] = true
		}
		if pool.contract != nil {
			snapshot.Contracts[name] = pool.contract
		}
	}
	return snapshot
}

// DropInstance closes a registered instance's connection as if the network
// had dropped it, so its runtime reconnects; for tests and tooling.
func (r *Router) DropInstance(instanceID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.instances[instanceID]
	if p == nil || p.home != nil {
		return false
	}
	p.cancel()
	return true
}

// nodeOf names the cluster node an instance is connected to ("" outside a
// cluster). Called under r.mu.
func (r *Router) nodeOf(p *peer) string {
	switch {
	case r.cluster == nil:
		return ""
	case p.home != nil:
		return p.home.id
	}
	return r.cluster.id
}

func (r *Router) Ready() Ready          { return r.ready }
func (r *Router) Done() <-chan struct{} { return r.done }

// Shutdown drains the Router: no new connections or calls, idle connections
// close with 1001, and calls in flight get ShutdownTimeout to finish before
// Close ends the rest. See "Router shutdown" in docs/protocol.md.
func (r *Router) Shutdown() {
	r.mu.Lock()
	r.startDraining()
	if len(r.routes) == 0 {
		r.markDrained()
	}
	r.mu.Unlock()
	if r.config.ShutdownTimeout > 0 {
		timer := time.NewTimer(r.config.ShutdownTimeout)
		select {
		case <-r.drained:
		case <-r.ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	r.Close()
}

// startDraining stops admitting calls and closes idle connections. Called
// under r.mu.
func (r *Router) startDraining() {
	if r.draining {
		return
	}
	r.draining = true
	r.stopping.Store(true)
	for p := range r.peers {
		p.out.wake()
	}
}

func (r *Router) markDrained() {
	select {
	case <-r.drained:
	default:
		close(r.drained)
	}
}

// goingAway reports that a stopping Router has nothing left for p. Called by
// p's writer with an empty queue; holding r.mu orders it after any terminal
// frame queued together with the end of p's last call.
func (r *Router) goingAway(p *peer) bool {
	if !r.stopping.Load() {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return (r.closed || (p.calls == 0 && p.inflight == 0)) && p.out.empty()
}

// Close ends every call in flight with retryable unavailable (router_shutdown),
// cancels it at the instance, closes connections with 1001 once their last
// frames are written, and stops. Shutdown drains before calling it.
func (r *Router) Close() {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.startDraining()
		r.closed = true
		for id, rt := range r.routes {
			shutdown := routerError(id, "unavailable", "Router shut down", true, "router_shutdown", "")
			if rt.dedup != nil && rt.dedup.route == rt {
				r.dedupFail(rt.dedup, shutdown, nil)
			}
			r.finishRoute(rt, "unavailable")
			rt.client.send(shutdown)
			rt.toInstance(frame{Kind: "call.cancel", CallID: id, Reason: "router_shutdown"})
			r.endRoute(id, rt)
		}
		r.markDrained()
		if len(r.peers) == 0 {
			close(r.peersGone) // remove closes it otherwise, never both
		}
		r.mu.Unlock()
		if r.cluster != nil {
			r.cluster.stop() // other nodes see this node's instances go offline at once
		}
		grace, stop := context.WithTimeout(context.Background(), closeGrace)
		_ = r.http.Shutdown(grace) // HTTP calls end with the frames queued above
		_ = r.listener.Close()     // Also covers Close racing with the Serve goroutine.
		select {
		case <-r.peersGone:
		case <-grace.Done():
		}
		stop()
		r.cancel()
		_ = r.http.Close()
		if r.metricsServer != nil {
			_ = r.metricsServer.Close()
		}
		r.wg.Wait()
		if r.socketInfo != nil {
			if current, err := os.Lstat(r.config.UnixPath); err == nil && os.SameFile(r.socketInfo, current) {
				_ = os.Remove(r.config.UnixPath)
			}
		}
		close(r.done)
	})
}

func (r *Router) handle(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/healthz" || req.URL.Path == "/readyz" {
		r.serveHealth(w, req)
		return
	}
	if strings.HasPrefix(req.URL.Path, httpPrefix) && !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		r.serveHTTP(w, req)
		return
	}
	if r.stopping.Load() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "router is shutting down", http.StatusServiceUnavailable)
		return
	}
	// Admission before authentication, so a flood cannot even reach the
	// password check. The slot is held for the connection's life.
	if r.connections.Add(1) > int64(r.config.MaxConnections) {
		r.connections.Add(-1)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "connection limit reached", http.StatusServiceUnavailable)
		return
	}
	defer r.connections.Add(-1)
	header := req.Header.Get("Authorization")
	user, failure := r.authenticateRequest(header)
	user, ok := authenticate(w, user, failure)
	if !ok {
		return
	}
	anonymous := false
	if user != nil && user.kind == identityAnonymous {
		if r.anonymous.Add(1) > int64(r.config.MaxAnonymousConnections) {
			r.anonymous.Add(-1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "anonymous connection limit reached", http.StatusServiceUnavailable)
			return
		}
		anonymous = true
		defer func() {
			if anonymous {
				r.anonymous.Add(-1)
			}
		}()
	}
	// Browsers send Origin; only the origins allowed for HTTP calls may open
	// a WebSocket from another origin (Node/Python/Go clients send none).
	conn, err := websocket.Accept(w, req, r.acceptOptions(req))
	if err != nil {
		return
	}
	conn.SetReadLimit(int64(r.config.MaxFrameSize))
	// A token's expiry bounds new connections only: this one lives until it
	// closes or the token is revoked.
	ctx, cancel := context.WithCancel(r.ctx)
	p := &peer{conn: conn, ctx: ctx, cancel: cancel, user: user, out: newOutbox(r.config.OutboxSize), drops: &r.metrics.outboxDrops}
	r.mu.Lock()
	if r.draining || !r.admit(p) {
		r.mu.Unlock()
		cancel()
		_ = conn.CloseNow()
		return
	}
	r.peers[p] = struct{}{}
	r.wg.Add(1)
	r.mu.Unlock()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		p.writeLoop(r.config.MaxFrameSize, func() bool { return r.goingAway(p) })
	}()
	defer func() {
		cancel()
		p.out.close()
		_ = conn.CloseNow()
		<-writerDone
		r.remove(p)
		r.wg.Done()
	}()
	handshake, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	f, err := readFrame(handshake, conn)
	if err != nil || f.Kind != "hello" {
		return
	}
	if f.Authorization != "" {
		// Credentials in hello, for peers that cannot set the header. Only a
		// connection that came without credentials may present them here.
		if header != "" {
			_ = conn.Close(websocket.StatusPolicyViolation, "credentials sent twice")
			return
		}
		helloUser, failure := r.authenticateRequest(f.Authorization)
		if failure != nil {
			_ = conn.Close(failure.closeStatus(), closeReason(failure.message))
			return
		}
		r.mu.Lock()
		r.release(p)
		previous := p.user
		p.user = helloUser
		admitted := r.admit(p)
		full := false
		if t := helloUser.tunnelOrNil(); !admitted && t != nil && !t.closed && time.Now().Before(t.expires) {
			full = t.maxConnections > 0 && t.connections >= t.maxConnections
		}
		if !admitted {
			p.user = previous
		}
		r.mu.Unlock()
		if full { // another connection took the last place since the check
			_ = conn.Close(StatusResourceExhausted, "tunnel connection limit reached")
			return
		}
		if !admitted {
			_ = conn.Close(StatusUnauthenticated, "authentication failed")
			return
		}
		if anonymous {
			anonymous = false
			r.anonymous.Add(-1)
		}
	}
	user = p.user
	if !user.allowsRole(f.Role) {
		_ = conn.Close(websocket.StatusPolicyViolation, "permission denied for role")
		return
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return
	}
	p.id, p.role, p.capabilities = hex.EncodeToString(id), f.Role, f.Capabilities
	p.send(frame{Kind: "hello.ack", Protocol: Protocol, Connection: p.id})
	if p.role == "server" {
		registration, err := readFrame(handshake, conn)
		if err != nil || registration.Kind != "server.register" || f.InstanceID == "" || f.InstanceID != registration.InstanceID {
			return
		}
		if err := r.register(p, registration); err != nil {
			slog.Warn("registration rejected", "reason", err)
			if retry := (*registrationRetry)(nil); errors.As(err, &retry) {
				// Retryable: the SDKs reconnect with backoff, as after a loss.
				_ = conn.Close(StatusAuthUnavailable, retry.reason)
				return
			}
			_ = conn.Close(websocket.StatusPolicyViolation, closeReason("registration rejected: "+err.Error()))
			return
		}
	}
	stop()
	for {
		// A peer that sends nothing for IdleTimeout is treated as gone; connecting
		// peers keep the connection alive with protocol pings.
		read, idle := context.WithTimeout(ctx, r.config.IdleTimeout)
		f, err := readFrame(read, conn)
		idle()
		if err != nil {
			// A malformed call frame that still names its call is answered for
			// that call alone; anything else makes the connection unsafe.
			if f.CallID != "" && p.role == "client" && f.Kind != "" {
				p.send(callError(f.CallID, "protocol_error", "Invalid "+f.Kind+" frame", false))
				continue
			}
			return
		}
		if f.Kind == "ping" {
			p.send(frame{Kind: "pong", Nonce: f.Nonce})
			continue
		}
		if f.Kind == "pong" {
			p.notifyPong(f.Nonce)
			continue
		}
		if f.Kind == "server.drain" {
			// Graceful exit: leave every pool now, keep serving routed calls.
			if p.role != "server" {
				_ = conn.Close(websocket.StatusPolicyViolation, "frame not allowed for role")
				return
			}
			r.drain(p)
			p.send(frame{Kind: "server.drain.ack", InstanceID: p.instanceID})
			continue
		}
		if !allowedFrame(p.role, f) && !(p.role == "server" && f.Kind == "call.open" && f.Service == EndpointsService) {
			_ = conn.Close(websocket.StatusPolicyViolation, "frame not allowed for role")
			return
		}
		r.forward(p, f)
	}
}

func readFrame(ctx context.Context, conn *websocket.Conn) (frame, error) {
	_, data, err := conn.Read(ctx)
	if err != nil {
		return frame{}, err
	}
	f, err := decode(data)
	if err != nil {
		// Keep whatever decoded so the caller can attribute the failure.
		return frame{Kind: f.Kind, CallID: f.CallID}, err
	}
	return f, nil
}

var (
	nameSegment    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	majorSegment   = regexp.MustCompile(`^v(0|[1-9][0-9]*)$`)
	numericSegment = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	patchSegment   = regexp.MustCompile(`^(0|[1-9][0-9]*)(-[0-9A-Za-z-]+)?$`)
)

// validServiceName accepts the normalised form the SDKs register: dotted
// segments with exactly one version group (`v1` or `v1.2.0[-pre]`).
func validServiceName(name string) bool {
	segments := strings.Split(name, ".")
	versions, names := 0, 0
	for i := 0; i < len(segments); {
		s := segments[i]
		switch {
		case majorSegment.MatchString(s):
			versions++
			if i+2 < len(segments) && numericSegment.MatchString(segments[i+1]) && patchSegment.MatchString(segments[i+2]) {
				i += 3
			} else {
				i++
			}
		case nameSegment.MatchString(s):
			names++
			i++
		default:
			return false
		}
	}
	return versions == 1 && names > 0
}

func allowedFrame(role string, f frame) bool {
	if role == "client" {
		return f.Kind == "call.open" || f.Kind == "call.cancel" ||
			((f.Kind == "stream.item" || f.Kind == "stream.end") && f.Direction == "client") ||
			(f.Kind == "stream.window" && f.Direction == "server")
	}
	return f.Kind == "call.result" || f.Kind == "call.error" ||
		((f.Kind == "stream.item" || f.Kind == "stream.end") && f.Direction == "server") ||
		(f.Kind == "stream.window" && f.Direction == "client")
}

func sameAuthenticatedPrincipal(a, b *User) bool {
	if a == nil || b == nil {
		return false
	}
	return a.owner() == b.owner() && a.tokenPrincipal() == b.tokenPrincipal()
}

func (r *Router) effectiveProbeTimeout() time.Duration {
	if r.probeTimeout > 0 {
		return r.probeTimeout
	}
	return 2 * time.Second
}

// tryEvictDeadDuplicate probes an existing local peer holding instanceID when
// the same authenticated principal reconnects. If the old peer fails to answer
// a ping within probeTimeout (e.g. half-open TCP after OS sleep / Wi-Fi drop),
// it is evicted immediately so the new connection can take over without waiting
// for IdleTimeout. Called without r.mu.
func (r *Router) tryEvictDeadDuplicate(p *peer, instanceID string) {
	r.mu.Lock()
	existing := r.instances[instanceID]
	canProbe := existing != nil && existing != p && existing.home == nil && !existing.draining &&
		sameAuthenticatedPrincipal(existing.user, p.user)
	r.mu.Unlock()
	if !canProbe {
		return
	}
	if existing.probeAlive(r.effectiveProbeTimeout()) {
		return
	}
	r.mu.Lock()
	evicted := r.instances[instanceID] == existing
	if evicted {
		slog.Info("evicting unresponsive duplicate instance", "instance", instanceID, "old_peer", existing.id)
		delete(r.instances, instanceID)
		r.leavePools(existing)
		r.tunnelPeerGone(existing)
		existing.cancel()
	}
	r.mu.Unlock()
	if evicted && r.cluster != nil {
		_ = r.cluster.unclaimSync(instanceID)
	}
}

func (r *Router) register(p *peer, f frame) error {
	seen := make(map[string]bool)
	for _, s := range f.Services {
		if !validServiceName(s.Name) || strings.HasPrefix(s.Name, reservedPrefix) || seen[s.Name] || !p.user.allowsRegistration(s.Name) {
			return errors.New("duplicate, invalid, or unauthorized service")
		}
		if !p.user.allowsInstance(s.Name, f.InstanceID) {
			return errors.New("instance_id not allowed for these credentials (instance_ids)")
		}
		seen[s.Name] = true
		methods := make(map[string]bool)
		for _, m := range s.Methods {
			if m.Name == "" || methods[m.Name] || !slices.Contains([]string{"unary", "server_stream", "client_stream", "duplex"}, m.Stream) ||
				!slices.Contains([]string{"round_robin", "least_inflight", "random", "sticky", "disabled"}, m.Balance.Kind) {
				return errors.New("invalid method registration")
			}
			if m.Balance.Kind == "sticky" && (m.Balance.Key == nil || !strings.HasPrefix(*m.Balance.Key, "request.") || strings.HasSuffix(*m.Balance.Key, ".")) {
				return errors.New("sticky key must address a request field")
			}
			methods[m.Name] = true
		}
	}
	// If the same authenticated principal already holds this instance_id on this
	// node via an unresponsive half-open socket, probe and evict it before checking.
	r.tryEvictDeadDuplicate(p, f.InstanceID)
	if r.cluster != nil {
		// Check before claiming the id cluster-wide, and again after: the
		// claim waits for the store without holding r.mu.
		r.mu.Lock()
		err := r.checkRegistration(f)
		r.mu.Unlock()
		if err != nil {
			return err
		}
		if err := r.cluster.claim(p, f); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cluster != nil {
		// The claim succeeded, so an entry still cached here for another node
		// is one whose removal has not arrived yet.
		r.cluster.removeRemote(f.InstanceID, false)
		delete(r.cluster.tombstones, f.InstanceID)
	}
	if err := r.checkRegistration(f); err != nil {
		if r.cluster != nil {
			r.cluster.unclaim(f.InstanceID)
		}
		return err
	}
	p.instanceID, p.services, p.maxInflight = f.InstanceID, f.Services, f.MaxInflight
	r.instances[p.instanceID] = p
	// Queue the ack before exposing the instance to calls.
	p.send(frame{Kind: "server.register.ack", InstanceID: p.instanceID})
	r.joinPools(p)
	r.instanceRegistered(p)
	return nil
}

// checkRegistration checks a registration against what is registered.
// Called under r.mu.
func (r *Router) checkRegistration(f frame) error {
	if existing := r.instances[f.InstanceID]; existing != nil {
		if existing.home != nil || existing.draining {
			return errInstanceHeld
		}
		return errors.New("duplicate instance_id")
	}
	for _, s := range f.Services {
		if s.Contract != nil && !json.Valid(s.Contract) {
			return errors.New("invalid service contract")
		}
		// Supersets are fine (rolling upgrades); the same method must mean
		// the same thing, and targeted is a property of the whole service.
		if pool := r.services[s.Name]; pool != nil {
			if pool.targeted != s.Targeted {
				return errors.New("incompatible service registration: targeted differs")
			}
			for _, m := range s.Methods {
				if existing, ok := pool.methods[m.Name]; ok && (existing.Stream != m.Stream || !reflect.DeepEqual(existing.Balance, m.Balance)) {
					return errors.New("incompatible service registration: method " + m.Name + " differs")
				}
			}
		}
	}
	return nil
}

// joinPools adds an instance to the pool of each service it registered.
// Called under r.mu.
func (r *Router) joinPools(p *peer) {
	for _, s := range p.services {
		if r.services[s.Name] == nil {
			r.services[s.Name] = &pool{name: s.Name, targeted: s.Targeted, methods: make(map[string]method), cursors: make(map[string]int)}
		}
		pool := r.services[s.Name]
		for _, m := range s.Methods {
			pool.methods[m.Name] = m
		}
		// The Registry serves the widest contract it has seen.
		if s.Contract != nil && (pool.contract == nil || len(s.Methods) > pool.contractMethods) {
			pool.contract, pool.contractMethods = s.Contract, len(s.Methods)
		}
		pool.instances = append(pool.instances, p)
		slices.SortFunc(pool.instances, func(a, b *peer) int { return strings.Compare(a.instanceID, b.instanceID) })
	}
}

func (r *Router) forward(p *peer, f frame) {
	var afterLock func()
	defer func() {
		if afterLock != nil {
			afterLock()
		}
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.ctx.Err() != nil || !r.config.Auth.live(p.user) || (p.user != nil && p.user.tunnel != nil && p.user.tunnel.closed) {
		// A refused peer is being closed with a reason: cancelling now would
		// cut the socket before its client reads that reason.
		if p.refusal.Load() == nil {
			p.cancel()
		}
		return
	}
	if p.role == "server" {
		if o := r.offers[f.CallID]; o != nil && o.instance == p {
			r.answerOffer(o, f)
			return
		}
	} else if o := r.opening[f.CallID]; o != nil && o.client == p && f.Kind == "call.cancel" {
		r.abandonOffer(o)
		return
	}
	if f.Kind == "call.open" {
		// refuse answers the call itself and records it.
		refuse := func(e frame) {
			if e.Error != nil {
				r.refuse(f, e.Error.Code)
			}
			p.send(e)
		}
		if !(f.Service == AuthService && f.Method == "whoami") && !(f.Service == EndpointsService && f.Method == "list") && !p.user.allowsCall(f.Service, f.Method) {
			if t := p.user.tunnelOf(); t != nil {
				refuse(tunnelScopeError(f.CallID, t))
				return
			}
			refuse(callError(f.CallID, "permission_denied", "Call is not permitted", false))
			return
		}
		if r.routes[f.CallID] != nil {
			refuse(callError(f.CallID, "protocol_error", "Duplicate call_id", false))
			return
		}
		if r.draining {
			refuse(routerError(f.CallID, "unavailable", "Router is shutting down", true, "router_draining", ""))
			return
		}
		handshake := false
		if t := p.user.tunnelOf(); t != nil && t.e2eKey != "" && isHandshake(f) {
			handshake = true // routed to the tunnel's target, not answered here
		} else if strings.HasPrefix(f.Service, reservedPrefix) {
			afterLock = r.management(p, f)
			return
		}
		if t := p.user.tunnelOf(); t != nil {
			var refusal *frame
			if f, refusal = r.tunnelCall(t, f); refusal != nil {
				refuse(*refusal)
				return
			}
		} else {
			f = applyRouterMetadata(f, p.user.tokenPrincipal())
		}
		f.ClusterScope, f.ClusterTarget = "", ""
		if limit := r.config.MaxCallsPerConnection; limit > 0 && p.calls >= limit {
			refuse(routerError(f.CallID, "resource_exhausted", "Too many calls in flight on this connection", true, "overloaded", ""))
			return
		}
		if len(r.routes) >= r.config.MaxRoutes {
			refuse(routerError(f.CallID, "resource_exhausted", "Router call capacity reached", true, "overloaded", ""))
			return
		}
		stream := r.methodStream(f.Service, f.Method)
		if f.Idempotency != "" && stream == "duplex" {
			refuse(routerError(f.CallID, "invalid_argument", "Duplex calls are never replayed and take no idempotency key", false, "idempotency_key_on_duplex", ""))
			return
		}
		// A call to another node's instance is deduplicated there: every
		// targeted call to that instance passes through its home node.
		remoteTargeted := f.InstanceID != "" && r.instances[f.InstanceID] != nil && r.instances[f.InstanceID].home != nil
		keyedUnary := f.Idempotency != "" && stream == "unary" && f.Sealed == ""
		isTargetedSvc := r.services[f.Service] != nil && r.services[f.Service].targeted
		if r.cluster != nil && f.InstanceID == "" && !isTargetedSvc && keyedUnary {
			scope := dedupScope(p)
			key := dedupKeyFor(f, scope)
			if owner := r.cluster.dedupOwner(key); owner != nil {
				rt := &route{id: f.CallID, service: f.Service, method: f.Method, started: time.Now(), client: p, link: owner.link, index: -1}
				r.routes[f.CallID] = rt
				p.calls++
				if f.TimeoutMS != nil {
					r.track(rt, time.Duration(*f.TimeoutMS)*time.Millisecond+2*clusterDeadlineSlack)
				}
				f.ClusterScope, f.ClusterTarget, f.raw = scope, "", nil
				r.cluster.forwardedOut.Add(1)
				rt.toInstance(f)
				return
			}
		}
		// A sealed call's terminal frame opens only in its own session: never
		// replay it to another caller.
		dedup := !remoteTargeted && keyedUnary
		var entry *dedupEntry
		var avoid *peer
		if dedup {
			key := dedupKeyFor(f, dedupScope(p))
			if entry = r.dedupLookup(key); entry != nil {
				if entry.result != nil {
					p.send(withCallID(*entry.result, f.CallID))
					return
				}
				if entry.route != nil {
					entry.waiters = append(entry.waiters, dedupWaiter{client: p, callID: f.CallID})
					p.calls++
					return
				}
				avoid = entry.lastInstance
				r.dedupRemove(entry)
				entry = nil
			}
		}
		var instance *peer
		var isProbe bool
		var errorFrame *frame
		if handshake {
			instance = r.instances[p.user.tunnelOf().instanceID] // tunnelCall checked it is online
		} else {
			instance, isProbe, errorFrame = r.selectInstance(f, avoid)
		}
		if errorFrame != nil {
			refuse(*errorFrame)
			return
		}
		rt := &route{id: f.CallID, service: f.Service, method: f.Method, started: time.Now(), client: p, instance: instance, probe: isProbe, index: -1}
		var slack time.Duration
		if instance.home != nil {
			// targetInstance / selectInstance checked the link is up. The home
			// node runs the deadline; this one is a backstop.
			rt.link, slack = instance.home.link, clusterDeadlineSlack
			if f.InstanceID != "" {
				f.ClusterScope, f.ClusterTarget, f.raw = dedupScope(p), "", nil
			} else {
				f.ClusterTarget, f.ClusterScope, f.raw = instance.instanceID, "", nil
			}
			r.cluster.forwardedOut.Add(1)
		}
		r.routes[f.CallID] = rt
		instance.inflight++
		p.calls++
		if f.TimeoutMS != nil {
			r.track(rt, time.Duration(*f.TimeoutMS)*time.Millisecond+slack)
		}
		if dedup {
			r.dedupInsert(dedupKeyFor(f, dedupScope(p)), rt)
		}
		rt.toInstance(f)
		return
	}
	rt := r.routes[f.CallID]
	if rt == nil {
		if p.role == "client" && f.Kind == "call.cancel" {
			r.dedupCancelWaiter(p, f.CallID)
		}
		return
	}
	if p.role == "client" && rt.client == p {
		r.relayFromClient(rt, f)
	} else if p.role == "server" && rt.instance == p {
		r.relayFromInstance(rt, f)
	}
}

// relayFromClient forwards a caller's frame on an open call. Called under r.mu.
func (r *Router) relayFromClient(rt *route, f frame) {
	if !rt.credit(f) {
		r.flowViolation(rt, false)
		return
	}
	rt.toInstance(f)
	if f.Kind == "call.cancel" {
		if rt.dedup != nil && rt.dedup.route == rt {
			r.dedupFail(rt.dedup, routerError(rt.id, "cancelled", "Call cancelled", true, "cancelled", ""), nil)
		}
		// The client has given up; forget the route now so a service that
		// ignores cancellation cannot pin router capacity.
		r.finishRoute(rt, "cancelled")
		r.endRoute(f.CallID, rt)
	}
}

// relayFromInstance forwards an instance's frame on an open call. Called
// under r.mu.
func (r *Router) relayFromInstance(rt *route, f frame) {
	if !rt.credit(f) {
		r.flowViolation(rt, true)
		return
	}
	rt.client.send(f)
	if f.Kind == "call.result" || f.Kind == "call.error" {
		if rt.instance != nil {
			r.observe(rt.instance, !instanceFailed(f))
		}
		if rt.dedup != nil {
			if fail, avoidInst := dedupTransportFailure(f); rt.link != nil && fail {
				var lost *peer
				if avoidInst {
					lost = rt.instance
				}
				r.dedupFail(rt.dedup, f, lost)
			} else {
				r.dedupSettle(rt.dedup, f)
			}
		}
		code := "ok"
		if f.Error != nil {
			code = f.Error.Code
		}
		r.finishRoute(rt, code)
		r.endRoute(f.CallID, rt)
	}
}

// flowViolation fails a call whose producer sent a stream item beyond the
// consumer's credit. The item is not forwarded: the producer is at fault, so
// the receiver's buffer never holds what it did not ask for, and only this
// call ends; both connections stay up. Called under r.mu.
func (r *Router) flowViolation(rt *route, byInstance bool) {
	message, instance := "Client sent a stream item beyond granted credit", ""
	if byInstance {
		if rt.instance != nil {
			instance = rt.instance.instanceID
			r.observe(rt.instance, false)
		}
		message = "Service instance sent a stream item beyond granted credit"
	}
	violation := routerError(rt.id, "protocol_error", message, false, "flow_control_violation", instance)
	if rt.dedup != nil && rt.dedup.route == rt {
		r.dedupFail(rt.dedup, violation, nil)
	}
	rt.client.send(violation)
	rt.toInstance(frame{Kind: "call.cancel", CallID: rt.id, Reason: "flow_control_violation"})
	r.endRoute(rt.id, rt)
}

// methodStream returns the registered stream kind of a method, or "".
func (r *Router) methodStream(service, method string) string {
	pool := r.services[service]
	if pool == nil {
		return ""
	}
	return pool.methods[method].Stream
}

// drain removes an instance from every pool so no new call is routed to it
// while its in-flight calls finish. The instance id stays reserved until the
// connection closes. Idempotent.
func (r *Router) drain(p *peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.draining || r.instances[p.instanceID] != p {
		return
	}
	p.draining = true
	r.leavePools(p)
	if r.cluster != nil {
		r.cluster.update(p.instanceID, r.cluster.entryFor(p))
	}
}

func (r *Router) leavePools(p *peer) {
	for _, s := range p.services {
		pool := r.services[s.Name]
		if pool == nil {
			continue
		}
		pool.instances = slices.DeleteFunc(pool.instances, func(candidate *peer) bool { return candidate == p })
		if len(pool.instances) == 0 {
			delete(r.services, s.Name)
			continue
		}
		pool.rebuildMethods()
	}
}

func (r *Router) remove(p *peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.peers, p)
	if r.closed && len(r.peers) == 0 {
		select {
		case <-r.peersGone:
		default:
			close(r.peersGone)
		}
	}
	if r.instances[p.instanceID] == p {
		delete(r.instances, p.instanceID)
		r.leavePools(p)
		if r.cluster != nil {
			r.cluster.unclaim(p.instanceID)
		}
	}
	r.tunnelPeerGone(p)
	r.release(p)
	for id, rt := range r.routes {
		switch {
		case rt.client == p:
			if rt.dedup != nil && rt.dedup.route == rt {
				r.dedupFail(rt.dedup, routerError(id, "cancelled", "Client disconnected", true, "cancelled", ""), nil)
				rt.dedup = nil
			}
			r.finishRoute(rt, "cancelled")
			r.endRoute(id, rt)
			rt.toInstance(frame{Kind: "call.cancel", CallID: id, Reason: "client_disconnected"})
		case rt.instance == p:
			lost := routerError(id, "unavailable", "Service instance disconnected", true, "instance_lost", p.instanceID)
			if rt.dedup != nil && rt.dedup.route == rt {
				r.dedupFail(rt.dedup, lost, p)
				rt.dedup = nil
			}
			r.finishRoute(rt, "unavailable")
			r.endRoute(id, rt)
			rt.client.send(lost)
		}
	}
	for _, entry := range r.dedup {
		before := len(entry.waiters)
		entry.waiters = slices.DeleteFunc(entry.waiters, func(w dedupWaiter) bool { return w.client == p })
		for range before - len(entry.waiters) {
			r.callEnded(p)
		}
	}
}
