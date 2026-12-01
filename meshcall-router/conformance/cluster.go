package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/t4wefan/meshcall/meshcall-router/internal/localsock"
	"github.com/t4wefan/meshcall/meshcall-router/internal/router"
)

var clusterTestKey = []byte("conformance-cluster-key-01234567")

func startConformanceCluster(h *harness, store router.ClusterStore) (*router.Router, *router.Router, error) {
	cfg := func(id string) router.Config {
		return router.Config{
			IdleTimeout:     1500 * time.Millisecond,
			DeadlineGrace:   300 * time.Millisecond,
			ShutdownTimeout: 300 * time.Millisecond,
			Cluster: &router.ClusterConfig{
				Store:        store,
				NodeID:       id,
				Listen:       "127.0.0.1:0",
				Key:          clusterTestKey,
				LeaseTTL:     time.Second,
				OfflineGrace: 10 * time.Second,
			},
		}
	}
	a, err := router.Start(cfg("conf-a"))
	if err != nil {
		return nil, nil, err
	}
	b, err := router.Start(cfg("conf-b"))
	if err != nil {
		a.Close()
		return nil, nil, err
	}
	deadline := time.Now().Add(h.opts.Timeout)
	for time.Now().Before(deadline) {
		sa, sb := a.Snapshot().Cluster, b.Snapshot().Cluster
		if sa != nil && sb != nil && sa.Store == "up" && sb.Store == "up" &&
			len(sa.Nodes) == 1 && sa.Nodes[0].Connected &&
			len(sb.Nodes) == 1 && sb.Nodes[0].Connected {
			return a, b, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.Close()
	b.Close()
	return nil, nil, fmt.Errorf("cluster nodes did not link within %s", h.opts.Timeout)
}

type clusterFixture struct {
	cmd    *exec.Cmd
	exited chan struct{}
	mu     sync.Mutex
	out    bytes.Buffer
}

func (f *clusterFixture) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.Write(p)
}

func (f *clusterFixture) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}

func (f *clusterFixture) close() {
	if f.cmd != nil && f.cmd.Process != nil {
		_ = signalGroup(f.cmd.Process, os.Kill)
		<-f.exited
	}
}

func startClusterFixture(h *harness, routerURL, instanceID string) (*clusterFixture, error) {
	cmd := exec.CommandContext(h.ctx, h.opts.Fixture[0], h.opts.Fixture[1:]...)
	ownGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(),
		"MESHCALL_ROUTER_URL="+routerURL,
		"MESHCALL_CONFORMANCE_INSTANCE="+instanceID,
		"MESHCALL_PING_INTERVAL_MS=500",
		fmt.Sprintf("MESHCALL_MAX_FRAME_SIZE=%d", FixtureMaxFrameSize),
		"MESHCALL_STRICT=1",
		"MESHCALL_E2E_PRIVATE_KEY="+b64.EncodeToString(h.e2e.Bytes()),
	)
	cmd.Env = append(cmd.Env, h.peers.env()...)
	cf := &clusterFixture{cmd: cmd, exited: make(chan struct{})}
	cmd.Stdout = cf
	cmd.Stderr = cf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start cluster fixture: %w", err)
	}
	go func() { _ = cmd.Wait(); close(cf.exited) }()
	return cf, nil
}

func waitClusterInstance(r *router.Router, service, instanceID string, timeout time.Duration, exited <-chan struct{}) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if slices.Contains(r.Snapshot().Instances[service], instanceID) {
			return nil
		}
		if exited != nil {
			select {
			case <-exited:
				return fmt.Errorf("fixture exited before registering %s", instanceID)
			default:
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s on router", instanceID)
}

func dialClusterClient(h *harness, routerURL string) (*client, error) {
	ctx, cancel := context.WithTimeout(h.ctx, h.opts.Timeout)
	defer cancel()
	endpoint, err := localsock.Parse(routerURL)
	if err != nil {
		return nil, err
	}
	conn, resp, err := websocket.Dial(ctx, endpoint.URL, &websocket.DialOptions{HTTPClient: endpoint.HTTPClient()})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("dial cluster router: %w", err)
	}
	c := &client{h: h, conn: conn, frames: make(chan frame, 1024), errors: make(chan error, 1)}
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
	if err := c.send(frame{"kind": "hello", "protocol": protocol, "role": "client", "peer_id": "conformance-cluster"}); err != nil {
		c.close()
		return nil, err
	}
	ack, err := c.receive()
	if err != nil || ack["kind"] != "hello.ack" {
		c.close()
		return nil, fmt.Errorf("expected hello.ack, got %v (%v)", ack, err)
	}
	return c, nil
}

// tcpForwarder acts as a bootstrap load-balancer front end whose upstream
// Router address can be switched atomically to test reconnection across edges.
type tcpForwarder struct {
	listener net.Listener
	addr     string
	target   atomic.Value // string
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	closed   atomic.Bool
}

func newTCPForwarder(initialTarget string) (*tcpForwarder, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	f := &tcpForwarder{
		listener: ln,
		addr:     ln.Addr().String(),
		conns:    make(map[net.Conn]struct{}),
	}
	f.target.Store(initialTarget)
	go f.acceptLoop()
	return f, nil
}

func (f *tcpForwarder) setTarget(target string) {
	f.target.Store(target)
}

func (f *tcpForwarder) track(c net.Conn) {
	f.mu.Lock()
	f.conns[c] = struct{}{}
	f.mu.Unlock()
}

func (f *tcpForwarder) untrack(c net.Conn) {
	f.mu.Lock()
	delete(f.conns, c)
	f.mu.Unlock()
}

func (f *tcpForwarder) acceptLoop() {
	for {
		down, err := f.listener.Accept()
		if err != nil {
			return
		}
		if f.closed.Load() {
			_ = down.Close()
			return
		}
		target := f.target.Load().(string)
		up, err := net.DialTimeout("tcp", target, 2*time.Second)
		if err != nil {
			_ = down.Close()
			continue
		}
		f.track(down)
		f.track(up)
		go func(d, u net.Conn) {
			defer func() {
				_ = d.Close()
				_ = u.Close()
				f.untrack(d)
				f.untrack(u)
			}()
			done := make(chan struct{}, 2)
			copyClose := func(dst, src net.Conn) {
				_, _ = io.Copy(dst, src)
				done <- struct{}{}
			}
			go copyClose(u, d)
			go copyClose(d, u)
			<-done
		}(down, up)
	}
}

func (f *tcpForwarder) close() {
	f.closed.Store(true)
	_ = f.listener.Close()
	f.mu.Lock()
	for c := range f.conns {
		_ = c.Close()
	}
	f.mu.Unlock()
}

func clusterTargetedForwarding(h *harness) error {
	if h.opts.Local {
		return nil
	}
	a, b, err := startConformanceCluster(h, router.NewMemoryStore())
	if err != nil {
		return err
	}
	defer a.Close()
	defer b.Close()

	const instID = "cluster-fixture-1"
	cf, err := startClusterFixture(h, fmt.Sprintf("ws://127.0.0.1:%d", b.Ready().Port), instID)
	if err != nil {
		return err
	}
	defer cf.close()

	if err := waitClusterInstance(a, Service, instID, 15*time.Second, cf.exited); err != nil {
		return fmt.Errorf("%w\n%s", err, cf.output())
	}

	c, err := dialClusterClient(h, fmt.Sprintf("ws://127.0.0.1:%d", a.Ready().Port))
	if err != nil {
		return err
	}
	defer c.close()

	res, err := c.unary("echo", frame{"value": 42, "text": "across-nodes"}, frame{"instance_id": instID})
	if err != nil {
		return err
	}
	if res["kind"] != "call.result" {
		return fmt.Errorf("cross-node unary echo failed: %v", res)
	}
	payload, _ := res["payload"].(map[string]any)
	if number(payload["value"]) != 42 || payload["text"] != "across-nodes" {
		return fmt.Errorf("cross-node echo payload = %v", payload)
	}

	// Verify server_stream forwarding with credit grant.
	streamID, err := c.open("count", frame{"n": 3}, frame{"instance_id": instID})
	if err != nil {
		return err
	}
	if err := c.send(frame{"kind": "stream.window", "call_id": streamID, "direction": "server", "credit": 4}); err != nil {
		return err
	}
	var gotItems int
	for {
		f, err := c.receive()
		if err != nil {
			return fmt.Errorf("cross-node count: %w", err)
		}
		if f["call_id"] != streamID {
			continue
		}
		switch f["kind"] {
		case "stream.item":
			gotItems++
		case "call.result":
			if gotItems != 3 {
				return fmt.Errorf("cross-node count items = %d, want 3", gotItems)
			}
			// Stage 3: untargeted cross-node forwarding & cluster idempotency dedup.
			untargeted, err := c.unary("echo", frame{"value": 7, "text": "untargeted"}, nil)
			if err != nil {
				return fmt.Errorf("untargeted cross-node echo: %w", err)
			}
			if untargeted["kind"] != "call.result" {
				return fmt.Errorf("untargeted cross-node echo failed: %v", untargeted)
			}
			firstDedup, err := c.unary("echo", frame{"value": 8, "text": "dedup"}, frame{"idempotency_key": "conf-cluster-k1"})
			if err != nil || firstDedup["kind"] != "call.result" {
				return fmt.Errorf("cluster dedup first call: %v (%w)", firstDedup, err)
			}
			cb, err := dialClusterClient(h, fmt.Sprintf("ws://127.0.0.1:%d", b.Ready().Port))
			if err != nil {
				return err
			}
			defer cb.close()
			replayed, err := cb.unary("echo", frame{"value": 99, "text": "ignored"}, frame{"idempotency_key": "conf-cluster-k1"})
			if err != nil || replayed["kind"] != "call.result" {
				return fmt.Errorf("cluster dedup replay call: %v (%w)", replayed, err)
			}
			replayPayload, _ := replayed["payload"].(map[string]any)
			if number(replayPayload["value"]) != 8 || replayPayload["text"] != "dedup" {
				return fmt.Errorf("cluster dedup replay payload = %v, want value=8 text=dedup", replayPayload)
			}
			return nil
		case "call.error":
			return fmt.Errorf("cross-node count error: %v", f)
		}
	}
}

func clusterInstanceIDHeldRetry(h *harness) error {
	if h.opts.Local {
		return nil
	}
	store := router.NewMemoryStore()
	a, b, err := startConformanceCluster(h, store)
	if err != nil {
		return err
	}
	defer a.Close()
	defer b.Close()

	// Standalone initial edge r0 lets the fixture complete its initial start()
	// cleanly, then shuts down to drive real reconnection through proxy → a.
	r0, err := router.Start(router.Config{ShutdownTimeout: 100 * time.Millisecond})
	if err != nil {
		return err
	}
	defer r0.Close()

	const instID = "cluster-failover-1"
	ctx, cancel := context.WithTimeout(h.ctx, h.opts.Timeout)
	defer cancel()
	holder, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d", b.Ready().Port), nil)
	if err != nil {
		return fmt.Errorf("dial holder: %w", err)
	}
	defer holder.CloseNow()
	writeHolder := func(v any) error {
		data, _ := json.Marshal(v)
		return holder.Write(ctx, websocket.MessageText, data)
	}
	readHolder := func() (frame, error) {
		_, data, err := holder.Read(ctx)
		if err != nil {
			return nil, err
		}
		var f frame
		_ = json.Unmarshal(data, &f)
		return f, nil
	}
	if err := writeHolder(frame{"kind": "hello", "protocol": protocol, "role": "server", "peer_id": "holder", "instance_id": instID}); err != nil {
		return err
	}
	if ack, err := readHolder(); err != nil || ack["kind"] != "hello.ack" {
		return fmt.Errorf("holder hello: %v %v", ack, err)
	}
	if err := writeHolder(frame{
		"kind":        "server.register",
		"instance_id": instID,
		"services": []frame{{
			"name": Service,
			"methods": []frame{{
				"name": "echo", "stream": "unary", "balance": frame{"kind": "round_robin"},
			}},
		}},
	}); err != nil {
		return err
	}
	if ack, err := readHolder(); err != nil || ack["kind"] != "server.register.ack" {
		return fmt.Errorf("holder register: %v %v", ack, err)
	}
	if err := waitClusterInstance(a, Service, instID, 5*time.Second, nil); err != nil {
		return err
	}

	proxy, err := newTCPForwarder(fmt.Sprintf("127.0.0.1:%d", r0.Ready().Port))
	if err != nil {
		return err
	}
	defer proxy.close()

	cf, err := startClusterFixture(h, "ws://"+proxy.addr, instID)
	if err != nil {
		return err
	}
	defer cf.close()

	if err := waitClusterInstance(r0, Service, instID, 15*time.Second, cf.exited); err != nil {
		return fmt.Errorf("initial registration on r0: %w\n%s", err, cf.output())
	}

	// Switch bootstrap target to cluster node a and drop r0; the fixture's
	// reconnect loop hits a while b still holds instID (4503 instance_id_held).
	proxy.setTarget(fmt.Sprintf("127.0.0.1:%d", a.Ready().Port))
	r0.Close()

	time.Sleep(400 * time.Millisecond)
	select {
	case <-cf.exited:
		return fmt.Errorf("fixture gave up instead of retrying 4503 instance_id_held:\n%s", cf.output())
	default:
	}

	// Drop node b (revokes its lease) so the fixture's retries claim instID on a.
	b.Close()
	if err := waitClusterInstance(a, Service, instID, 10*time.Second, cf.exited); err != nil {
		return fmt.Errorf("fixture did not recover after 4503 instance_id_held: %w\n%s", err, cf.output())
	}

	c, err := dialClusterClient(h, fmt.Sprintf("ws://127.0.0.1:%d", a.Ready().Port))
	if err != nil {
		return err
	}
	defer c.close()
	res, err := c.unary("echo", frame{"value": 9, "text": "recovered"}, frame{"instance_id": instID})
	if err != nil {
		return err
	}
	if res["kind"] != "call.result" {
		return fmt.Errorf("call after 4503 recovery failed: %v", res)
	}
	payload, _ := res["payload"].(map[string]any)
	if number(payload["value"]) != 9 || payload["text"] != "recovered" {
		return fmt.Errorf("call after 4503 recovery payload = %v", payload)
	}
	return nil
}

func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func clusterEndpointsAndStoreOutage(h *harness) error {
	if h.opts.Local {
		return nil
	}
	portA, err := freeLoopbackPort()
	if err != nil {
		return err
	}
	portB, err := freeLoopbackPort()
	if err != nil {
		return err
	}
	urlA := fmt.Sprintf("ws://127.0.0.1:%d", portA)
	urlB := fmt.Sprintf("ws://127.0.0.1:%d", portB)

	store := router.NewMemoryStore()
	startNode := func(id string, port int, publicURL string) (*router.Router, error) {
		return router.Start(router.Config{
			Host:             "127.0.0.1",
			Port:             port,
			PublicURLs:       []string{publicURL},
			EndpointsRefresh: 5 * time.Second,
			IdleTimeout:      1500 * time.Millisecond,
			DeadlineGrace:    300 * time.Millisecond,
			ShutdownTimeout:  300 * time.Millisecond,
			Cluster: &router.ClusterConfig{
				Store:        store,
				NodeID:       id,
				Listen:       "127.0.0.1:0",
				Key:          clusterTestKey,
				LeaseTTL:     time.Second,
				OfflineGrace: 10 * time.Second,
			},
		})
	}
	a, err := startNode("conf-ep-a", portA, urlA)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := startNode("conf-ep-b", portB, urlB)
	if err != nil {
		return err
	}
	defer b.Close()

	deadline := time.Now().Add(h.opts.Timeout)
	for time.Now().Before(deadline) {
		sa, sb := a.Snapshot().Cluster, b.Snapshot().Cluster
		if sa != nil && sb != nil && sa.Store == "up" && sb.Store == "up" &&
			len(sa.Nodes) == 1 && sa.Nodes[0].Connected &&
			len(sb.Nodes) == 1 && sb.Nodes[0].Connected {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	const instID = "cluster-ep-fixture-1"
	cf, err := startClusterFixture(h, urlB, instID)
	if err != nil {
		return err
	}
	defer cf.close()
	if err := waitClusterInstance(a, Service, instID, 15*time.Second, cf.exited); err != nil {
		return fmt.Errorf("%w\n%s", err, cf.output())
	}

	c, err := dialClusterClient(h, urlA)
	if err != nil {
		return err
	}
	defer c.close()

	// Wait until Endpoints/list on A includes both urlA (first) and urlB.
	var listPayload map[string]any
	epDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(epDeadline) {
		res, err := c.callService(router.EndpointsService, "list", frame{}, nil)
		if err != nil {
			return fmt.Errorf("Endpoints/list: %w", err)
		}
		if res["kind"] == "call.result" {
			p, _ := res["payload"].(map[string]any)
			eps, _ := p["endpoints"].([]any)
			if len(eps) == 2 {
				listPayload = p
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if listPayload == nil {
		return fmt.Errorf("Endpoints/list did not converge to 2 cluster endpoints")
	}
	if stale, _ := listPayload["stale"].(bool); stale {
		return fmt.Errorf("Endpoints/list unexpected stale=true before outage: %v", listPayload)
	}
	eps := listPayload["endpoints"].([]any)
	firstEP, _ := eps[0].(map[string]any)
	secondEP, _ := eps[1].(map[string]any)
	if firstEP["url"] != urlA || firstEP["node"] != "conf-ep-a" ||
		secondEP["url"] != urlB || secondEP["node"] != "conf-ep-b" {
		return fmt.Errorf("unexpected Endpoints/list ordering: %v", eps)
	}

	// Simulate store outage: cached Endpoints stay available with stale=true,
	// live cross-node traffic keeps working, and new server registrations fail 4503.
	store.SetAvailable(false)
	outageDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(outageDeadline) {
		if a.Snapshot().Cluster.Store == "unavailable" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if a.Snapshot().Cluster.Store != "unavailable" {
		return fmt.Errorf("cluster store did not transition to unavailable")
	}

	staleRes, err := c.callService(router.EndpointsService, "list", frame{}, nil)
	if err != nil || staleRes["kind"] != "call.result" {
		return fmt.Errorf("Endpoints/list during store outage: %v (%v)", staleRes, err)
	}
	stalePayload, _ := staleRes["payload"].(map[string]any)
	staleEps, _ := stalePayload["endpoints"].([]any)
	if stale, _ := stalePayload["stale"].(bool); !stale || len(staleEps) != 2 {
		return fmt.Errorf("Endpoints/list during outage expected stale=true len=2, got %v", stalePayload)
	}

	echoRes, err := c.unary("echo", frame{"value": 11, "text": "during-outage"}, frame{"instance_id": instID})
	if err != nil || echoRes["kind"] != "call.result" {
		return fmt.Errorf("cross-node echo during outage failed: %v (%v)", echoRes, err)
	}

	// New server registration must be refused with 4503 during store outage.
	ctx, cancel := context.WithTimeout(h.ctx, h.opts.Timeout)
	defer cancel()
	srvConn, srvResp, err := websocket.Dial(ctx, urlA, nil)
	if srvResp != nil && srvResp.Body != nil {
		srvResp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("dial server for outage registration check: %w", err)
	}
	defer srvConn.CloseNow()
	writeSrv := func(f frame) error {
		b, _ := json.Marshal(f)
		return srvConn.Write(ctx, websocket.MessageText, b)
	}
	if err := writeSrv(frame{"kind": "hello", "protocol": protocol, "role": "server", "peer_id": "outage-srv", "instance_id": "outage-inst-1"}); err != nil {
		return err
	}
	if _, _, err := srvConn.Read(ctx); err != nil {
		return fmt.Errorf("outage server hello.ack: %w", err)
	}
	if err := writeSrv(frame{
		"kind":        "server.register",
		"instance_id": "outage-inst-1",
		"services": []frame{{
			"name":    Service,
			"methods": []frame{{"name": "echo", "stream": "unary", "balance": frame{"kind": "round_robin"}}},
		}},
	}); err != nil {
		return err
	}
	_, _, regErr := srvConn.Read(ctx)
	if websocket.CloseStatus(regErr) != 4503 {
		return fmt.Errorf("server.register during outage close status = %d (%v), want 4503", websocket.CloseStatus(regErr), regErr)
	}

	// Recover store and confirm Endpoints/list drops stale flag.
	store.SetAvailable(true)
	recDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(recDeadline) {
		res, err := c.callService(router.EndpointsService, "list", frame{}, nil)
		if err == nil && res["kind"] == "call.result" {
			p, _ := res["payload"].(map[string]any)
			if s, _ := p["stale"].(bool); !s {
				return nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("Endpoints/list did not clear stale flag after store recovery")
}
