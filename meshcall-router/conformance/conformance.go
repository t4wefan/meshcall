// Package conformance drives any MeshCall runtime through the protocol.
//
// The suite starts a real Router in-process, launches a fixture program that
// must register the service `conformance.v1.Fixture` (see FIXTURE.md), and
// then plays scripted frame exchanges against it as a raw client. A runtime
// is conformant when every scenario passes for its fixture.
package conformance

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/t4wefan/meshcall/meshcall-router/internal/localsock"
	"github.com/t4wefan/meshcall/meshcall-router/internal/router"
)

const (
	Service    = "conformance.v1.Fixture"
	InstanceID = "fixture-1"
	protocol   = "meshcall/1"
)

// The harness never waits unboundedly for the fixture process: a run ends
// with a report, never with a hang.
const (
	fixtureWaitDelay   = 2 * time.Second
	fixtureExitTimeout = 10 * time.Second
)

// Options configures one run.
type Options struct {
	// Fixture is the command that starts the runtime under test; it receives
	// MESHCALL_ROUTER_URL, MESHCALL_CONFORMANCE_INSTANCE and
	// MESHCALL_PING_INTERVAL_MS in its environment.
	Fixture []string
	// Only runs scenarios whose name contains this substring.
	Only string
	// Verbose prints fixture output even on success.
	Verbose bool
	// Timeout bounds any single wait for a frame.
	Timeout time.Duration
	// Local runs the Router on the local transport (a Unix socket, or a named
	// pipe on Windows) instead of TCP; the fixture receives a unix:// or
	// pipe:// MESHCALL_ROUTER_URL.
	Local bool
}

// Result is the outcome of one scenario.
type Result struct {
	Name     string        `json:"name"`
	Passed   bool          `json:"passed"`
	Error    string        `json:"error,omitempty"`
	Duration time.Duration `json:"duration_ns"`
}

type scenario struct {
	name string
	run  func(h *harness) error
}

// Run executes every scenario and writes a human-readable report to out.
// The returned error is non-nil when the harness itself failed; individual
// scenario failures are reported through Results.
func Run(ctx context.Context, opts Options, out io.Writer) ([]Result, error) {
	if opts.Timeout == 0 {
		opts.Timeout = 5 * time.Second
	}
	h, err := newHarness(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer h.close()

	var results []Result
	for _, s := range scenarios {
		if opts.Only != "" && !strings.Contains(s.name, opts.Only) {
			continue
		}
		started := time.Now()
		err := h.guard(s.run)
		result := Result{Name: s.name, Passed: err == nil, Duration: time.Since(started)}
		if err != nil {
			result.Error = err.Error()
		}
		results = append(results, result)
		status := "ok  "
		if err != nil {
			status = "FAIL"
		}
		fmt.Fprintf(out, "%s %-48s %6dms\n", status, s.name, result.Duration.Milliseconds())
		if err != nil {
			fmt.Fprintf(out, "     %s\n", strings.ReplaceAll(err.Error(), "\n", "\n     "))
		}
	}
	failed := 0
	for _, r := range results {
		if !r.Passed {
			failed++
		}
	}
	if failed > 0 || opts.Verbose {
		fmt.Fprintf(out, "\n--- fixture output ---\n%s\n", h.fixtureOutput())
	}
	fmt.Fprintf(out, "\n%d scenarios, %d failed\n", len(results), failed)
	return results, nil
}

// --- harness ---------------------------------------------------------------

type harness struct {
	ctx     context.Context
	opts    Options
	router  *router.Router
	port    int
	local   string // Unix socket path or pipe name, with Options.Local
	tempDir string
	fixture *exec.Cmd
	output  bytes.Buffer
	outMu   sync.Mutex
	exited  chan struct{}
	// The fixture's end-to-end key pair (MESHCALL_E2E_PRIVATE_KEY).
	e2e *ecdh.PrivateKey
	// The client key and pairings the fixture accepts (MESHCALL_E2E_PEERS,
	// MESHCALL_E2E_PAIRINGS).
	peers e2ePeers
}

func newHarness(ctx context.Context, opts Options) (*harness, error) {
	if len(opts.Fixture) == 0 {
		return nil, errors.New("a fixture command is required")
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	peers, err := newE2EPeers(4)
	if err != nil {
		return nil, err
	}
	h := &harness{ctx: ctx, opts: opts, e2e: key, peers: peers}
	// Short Router idle timeout so the keepalive scenario is observable.
	if err := h.startRouter(); err != nil {
		return nil, err
	}
	if err := h.startFixture(); err != nil {
		h.close()
		return nil, err
	}
	if err := h.waitRegistered(15 * time.Second); err != nil {
		h.close()
		return nil, fmt.Errorf("fixture did not register %s as %s: %w\n%s", Service, InstanceID, err, h.fixtureOutput())
	}
	return h, nil
}

// startRouter starts the Router, on the same port, socket or pipe as before
// when restarting.
func (h *harness) startRouter() error {
	config := router.Config{Port: h.port, IdleTimeout: 1500 * time.Millisecond, DeadlineGrace: 300 * time.Millisecond, ShutdownTimeout: 300 * time.Millisecond}
	if h.opts.Local {
		if h.local == "" {
			if localsock.UnixSupported() {
				dir, err := os.MkdirTemp("/tmp", "meshcall-conformance-")
				if err != nil {
					return err
				}
				h.tempDir, h.local = dir, filepath.Join(dir, "router.sock")
			} else {
				h.local = fmt.Sprintf("meshcall-conformance-%d-%d", os.Getpid(), time.Now().UnixNano())
			}
		}
		if localsock.UnixSupported() {
			config.UnixPath = h.local
		} else {
			config.Pipe = h.local
		}
	}
	r, err := router.Start(config)
	if err != nil {
		return err
	}
	h.router = r
	if !h.opts.Local {
		h.port = r.Ready().Port
	}
	return nil
}

// routerURL is how the fixture and the raw clients reach the Router.
func (h *harness) routerURL() string {
	switch {
	case !h.opts.Local:
		return fmt.Sprintf("ws://127.0.0.1:%d", h.port)
	case localsock.UnixSupported():
		return "unix://" + h.local
	default:
		return "pipe://" + h.local
	}
}

func (h *harness) endpoint() localsock.Endpoint {
	endpoint, err := localsock.Parse(h.routerURL())
	if err != nil {
		panic(err) // the harness built the URL itself
	}
	return endpoint
}

func (h *harness) startFixture() error {
	cmd := exec.CommandContext(h.ctx, h.opts.Fixture[0], h.opts.Fixture[1:]...)
	cmd.Env = append(os.Environ(),
		"MESHCALL_ROUTER_URL="+h.routerURL(),
		"MESHCALL_CONFORMANCE_INSTANCE="+InstanceID,
		"MESHCALL_PING_INTERVAL_MS=500",
		fmt.Sprintf("MESHCALL_MAX_FRAME_SIZE=%d", FixtureMaxFrameSize),
		"MESHCALL_STRICT=1",
		"MESHCALL_E2E_PRIVATE_KEY="+b64.EncodeToString(h.e2e.Bytes()),
	)
	cmd.Env = append(cmd.Env, h.peers.env()...)
	cmd.Stdout = &lockedWriter{h: h}
	cmd.Stderr = &lockedWriter{h: h}
	isolate(cmd)
	cmd.Cancel = func() error { return killFixture(cmd.Process) }
	// A launcher (`uv run`, `npx`) may exit while the program it started
	// still holds the output pipes; Wait then gives up on them instead of
	// waiting for an EOF that never comes.
	cmd.WaitDelay = fixtureWaitDelay
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start fixture: %w", err)
	}
	h.fixture = cmd
	h.exited = make(chan struct{})
	go func() { _ = cmd.Wait(); close(h.exited) }()
	return nil
}

type lockedWriter struct{ h *harness }

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.h.outMu.Lock()
	defer w.h.outMu.Unlock()
	return w.h.output.Write(p)
}

func (h *harness) fixtureOutput() string {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	return h.output.String()
}

func (h *harness) close() {
	if h.fixture != nil && h.fixture.Process != nil {
		_ = killFixture(h.fixture.Process)
		select {
		case <-h.exited:
		case <-time.After(fixtureExitTimeout):
			fmt.Fprintf(os.Stderr, "conformance: fixture (pid %d) did not exit within %s of being killed; abandoning it\n",
				h.fixture.Process.Pid, fixtureExitTimeout)
		}
	}
	if h.router != nil {
		h.router.Close()
	}
	if h.tempDir != "" {
		_ = os.RemoveAll(h.tempDir)
	}
}

func (h *harness) guard(run func(h *harness) error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic: %v", rec)
		}
	}()
	return run(h)
}

func (h *harness) registered() bool {
	ids := h.router.Snapshot().Instances[Service]
	for _, id := range ids {
		if id == InstanceID {
			return true
		}
	}
	return false
}

func (h *harness) waitRegistered(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if h.registered() {
			return nil
		}
		select {
		case <-h.exited:
			return errors.New("fixture exited")
		case <-time.After(20 * time.Millisecond):
		}
	}
	return errors.New("timeout")
}

func (h *harness) waitUnregistered(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !h.registered() {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("instance still registered")
}

// --- raw client ------------------------------------------------------------

type frame = map[string]any

type client struct {
	h      *harness
	conn   *websocket.Conn
	frames chan frame
	errors chan error
}

func (h *harness) client() (*client, error) { return h.clientWith("", "") }

// clientWith connects with credentials in the upgrade's Authorization header,
// or in hello (as a browser must) when helloAuth is set.
func (h *harness) clientWith(header, helloAuth string) (*client, error) {
	ctx, cancel := context.WithTimeout(h.ctx, h.opts.Timeout)
	defer cancel()
	endpoint := h.endpoint()
	options := &websocket.DialOptions{HTTPClient: endpoint.HTTPClient()}
	if header != "" {
		options.HTTPHeader = http.Header{"Authorization": {header}}
	}
	conn, resp, err := websocket.Dial(ctx, endpoint.URL, options)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("dial router: %w", err)
	}
	c := &client{h: h, conn: conn, frames: make(chan frame, 1024), errors: make(chan error, 1)}
	// A single reader goroutine: cancelling a websocket.Read closes the
	// connection, so waits are implemented on the channel instead.
	go func() {
		for {
			_, data, err := conn.Read(h.ctx)
			if err != nil {
				c.errors <- fmt.Errorf("receive: %w", err)
				close(c.frames)
				return
			}
			var f frame
			if err := json.Unmarshal(data, &f); err != nil {
				c.errors <- fmt.Errorf("decode %q: %w", data, err)
				close(c.frames)
				return
			}
			if f["kind"] == "pong" {
				continue
			}
			c.frames <- f
		}
	}()
	// The Router drops silent peers; keep this raw client alive like a real one.
	go func() {
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-h.ctx.Done():
				return
			case <-ticker.C:
				if c.send(frame{"kind": "ping", "nonce": fmt.Sprint(time.Now().UnixNano())}) != nil {
					return
				}
			}
		}
	}()
	hello := frame{"kind": "hello", "protocol": protocol, "role": "client", "peer_id": "conformance"}
	if helloAuth != "" {
		hello["authorization"] = helloAuth
	}
	if err := c.send(hello); err != nil {
		return nil, err
	}
	ack, err := c.receive()
	if err != nil {
		return nil, err
	}
	if ack["kind"] != "hello.ack" {
		return nil, fmt.Errorf("expected hello.ack, got %v", ack)
	}
	return c, nil
}

func (c *client) close() { _ = c.conn.CloseNow() }

func (c *client) send(f frame) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.h.ctx, c.h.opts.Timeout)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, data)
}

var errNoFrame = errors.New("no frame within the wait")

var callSeq atomic.Int64

func (c *client) receive() (frame, error) { return c.receiveWithin(c.h.opts.Timeout) }

func (c *client) receiveWithin(timeout time.Duration) (frame, error) {
	select {
	case f, ok := <-c.frames:
		if !ok {
			return nil, <-c.errors
		}
		return f, nil
	case <-time.After(timeout):
		return nil, errNoFrame
	case <-c.h.ctx.Done():
		return nil, c.h.ctx.Err()
	}
}

// expectNothing fails if any frame arrives within d.
func (c *client) expectNothing(d time.Duration) error {
	f, err := c.receiveWithin(d)
	if err == nil {
		return fmt.Errorf("unexpected frame %v", f)
	}
	if errors.Is(err, errNoFrame) {
		return nil
	}
	return err
}

// callID is unique across every client of a run: the Router keys routes by
// call_id, so two clients must never pick the same one.
func (c *client) callID() string {
	return fmt.Sprintf("call-%d-%d", os.Getpid(), callSeq.Add(1))
}

func (c *client) open(method string, payload any, extra frame) (string, error) {
	id := c.callID()
	f := frame{"kind": "call.open", "call_id": id, "service": Service, "method": method, "payload": payload}
	for k, v := range extra {
		f[k] = v
	}
	return id, c.send(f)
}

// unary opens a call and returns its terminal frame.
func (c *client) unary(method string, payload any, extra frame) (frame, error) {
	id, err := c.open(method, payload, extra)
	if err != nil {
		return nil, err
	}
	for {
		f, err := c.receive()
		if err != nil {
			return nil, err
		}
		if f["call_id"] != id {
			continue
		}
		switch f["kind"] {
		case "call.result", "call.error":
			return f, nil
		}
	}
}

func errorOf(f frame) (code, message string, retryable bool, details map[string]any) {
	e, _ := f["error"].(map[string]any)
	code, _ = e["code"].(string)
	message, _ = e["message"].(string)
	retryable, _ = e["retryable"].(bool)
	details, _ = e["details"].(map[string]any)
	return
}

func number(v any) float64 {
	n, _ := v.(float64)
	return n
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
