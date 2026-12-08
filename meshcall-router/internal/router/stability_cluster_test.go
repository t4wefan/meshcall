package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPoolRebuildMethodsDoesNotCrossContaminateServices(t *testing.T) {
	r := runningRouter(t, nil)
	rr := balance{Kind: "round_robin"}

	// w1 registers BOTH svcA (a1) and svcB (b1).
	w1 := dial(t, r, "")
	hello(t, w1, "server", "w1")
	send(t, w1, frame{Kind: "server.register", InstanceID: "w1", Services: []service{
		{Name: "alpha.v1.Svc", Methods: []method{{Name: "a1", Stream: "unary", Balance: rr}}},
		{Name: "beta.v1.Svc", Methods: []method{{Name: "b1", Stream: "unary", Balance: rr}}},
	}})
	if got := receive(t, w1); got.Kind != "server.register.ack" {
		t.Fatalf("w1 register: %+v", got)
	}

	// w2 registers only svcA (a1).
	w2 := dial(t, r, "")
	hello(t, w2, "server", "w2")
	send(t, w2, frame{Kind: "server.register", InstanceID: "w2", Services: []service{
		{Name: "alpha.v1.Svc", Methods: []method{{Name: "a1", Stream: "unary", Balance: rr}}},
	}})
	if got := receive(t, w2); got.Kind != "server.register.ack" {
		t.Fatalf("w2 register: %+v", got)
	}

	// Disconnect w2 -> triggers pool.rebuildMethods() for alpha.v1.Svc.
	_ = w2.Close(websocket.StatusNormalClosure, "bye")
	eventually(t, func() bool {
		return len(r.Snapshot().Instances["alpha.v1.Svc"]) == 1
	})

	snap := r.Snapshot()
	if _, leaked := snap.Methods["alpha.v1.Svc"]["b1"]; leaked {
		t.Fatalf("alpha.v1.Svc polluted with beta method b1: %+v", snap.Methods["alpha.v1.Svc"])
	}
	if snap.Methods["alpha.v1.Svc"]["a1"] != "unary" {
		t.Fatalf("alpha.v1.Svc missing a1: %+v", snap.Methods["alpha.v1.Svc"])
	}
}

func TestClientDisconnectFailsInFlightDedupAndUnblocksWaiter(t *testing.T) {
	r := runningRouter(t, nil)
	worker := dial(t, r, "")
	registerPeer(t, worker, "w1")

	c1 := clientConn(t, r, "")
	c2 := clientConn(t, r, "")

	openCall(t, c1, "call-1", testService, "echo", `{"v":1}`, map[string]any{"idempotency_key": "k-disc"})
	_ = receive(t, worker) // worker holds the call in flight

	openCall(t, c2, "call-2", testService, "echo", `{"v":1}`, map[string]any{"idempotency_key": "k-disc"})
	eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.routes["call-1"] != nil && r.routes["call-1"].dedup != nil && len(r.routes["call-1"].dedup.waiters) == 1
	})

	// Primary caller disconnects abruptly: joined waiter c2 must receive a retryable cancelled error immediately.
	_ = c1.CloseNow()
	got := receive(t, c2)
	if got.Kind != "call.error" || got.Error == nil || got.Error.Code != "cancelled" || !got.Error.Retryable {
		t.Fatalf("waiter after primary disconnect: %+v", got)
	}

	// Worker receives cancel and a new retry with the same key executes cleanly.
	cancelFrame := receive(t, worker)
	if cancelFrame.Kind != "call.cancel" {
		t.Fatalf("expected call.cancel to worker, got %+v", cancelFrame)
	}

	c3 := clientConn(t, r, "")
	openCall(t, c3, "call-3", testService, "echo", `{"v":1}`, map[string]any{"idempotency_key": "k-disc"})
	routed := receive(t, worker)
	if routed.CallID != "call-3" {
		t.Fatalf("retry did not execute: %+v", routed)
	}
	send(t, worker, frame{Kind: "call.result", CallID: "call-3", Payload: json.RawMessage(`{"ok":true}`)})
	res := receive(t, c3)
	if res.Kind != "call.result" {
		t.Fatalf("retry result: %+v", res)
	}
}

func TestHalfOpenBreakerProbeClearedOnClientCancelAndDisconnect(t *testing.T) {
	r, err := Start(Config{
		BreakerThreshold: 1,
		BreakerCooldown:  60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	worker := dial(t, r, "")
	registerPeer(t, worker, "w1")
	c1 := clientConn(t, r, "")
	c2 := clientConn(t, r, "")

	// Trip breaker with 1 internal failure.
	openCall(t, c1, "fail-1", testService, "echo", `{}`, nil)
	_ = receive(t, worker)
	send(t, worker, callError("fail-1", "internal", "boom", true))
	_ = receive(t, c1)

	// Wait for cooldown -> half_open.
	eventually(t, func() bool {
		return r.Snapshot().Health["w1"].Breaker == "half_open"
	})

	// Client opens probe call, then cancels BEFORE worker answers.
	openCall(t, c1, "probe-1", testService, "echo", `{}`, nil)
	_ = receive(t, worker)
	send(t, c1, frame{Kind: "call.cancel", CallID: "probe-1", Reason: "nevermind"})
	_ = receive(t, worker) // call.cancel forwarded

	// Probing flag must be cleared so c2's call is admitted instead of permanently seeing circuit_open!
	eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.instances["w1"].health.probing
	})

	openCall(t, c2, "probe-2", testService, "echo", `{}`, nil)
	routed := receive(t, worker)
	if routed.CallID != "probe-2" {
		t.Fatalf("second probe not admitted: %+v", routed)
	}
	send(t, worker, frame{Kind: "call.result", CallID: "probe-2", Payload: json.RawMessage(`{"ok":true}`)})
	res := receive(t, c2)
	if res.Kind != "call.result" {
		t.Fatalf("second probe result: %+v", res)
	}
	if state := r.Snapshot().Health["w1"].Breaker; state != "closed" {
		t.Fatalf("breaker state after successful probe = %q, want closed", state)
	}
}

func TestDuplicateInstanceIDTakeoverViaActivePingProbe(t *testing.T) {
	auth, adminHeader := clusterAuth(t)
	r := runningRouter(t, auth)
	r.probeTimeout = 120 * time.Millisecond

	// Issue a temporary token bound to dev-1 with principal "device:dev-1".
	issuer := clientConn(t, r, adminHeader)
	issued := authRPC(t, issuer, "iss-1", "issue_token", IssueTokenRequest{
		TTLSeconds: 60,
		Principal:  "device:dev-1",
		Scopes:     []Scope{{Service: testService, Register: true, InstanceIDs: []string{"dev-1"}}},
	})
	if issued.Error != nil {
		t.Fatalf("issue_token: %+v", issued.Error)
	}
	var tok IssueTokenResult
	_ = json.Unmarshal(issued.Payload, &tok)
	tokHeader := "Bearer " + tok.Token

	regFrame := frame{Kind: "server.register", InstanceID: "dev-1", Services: []service{{
		Name:    testService,
		Methods: []method{{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}}},
	}}}

	// 1. Old connection registers dev-1 and stops reading (simulates half-open NAT ghost).
	ghost := dial(t, r, tokHeader)
	hello(t, ghost, "server", "dev-1")
	send(t, ghost, regFrame)
	if got := receive(t, ghost); got.Kind != "server.register.ack" {
		t.Fatalf("ghost register: %+v", got)
	}

	// 2. Same principal reconnects with dev-1 -> probe times out -> ghost evicted -> newConn admitted!
	live := dial(t, r, tokHeader)
	hello(t, live, "server", "dev-1")
	send(t, live, regFrame)
	if got := receive(t, live); got.Kind != "server.register.ack" {
		t.Fatalf("takeover register: %+v", got)
	}

	// Keep live answering protocol pings so it proves liveness.
	liveCtx, liveCancel := context.WithCancel(context.Background())
	defer liveCancel()
	go func() {
		for {
			f, err := readFrame(liveCtx, live)
			if err != nil {
				return
			}
			if f.Kind == "ping" {
				send(t, live, frame{Kind: "pong", Nonce: f.Nonce})
			}
		}
	}()

	// 3. A second live process with the same credentials is rejected with 1008 because live responds to ping!
	conflict := dial(t, r, tokHeader)
	hello(t, conflict, "server", "dev-1")
	send(t, conflict, regFrame)
	if code, reason := closeStatus(t, conflict); code != websocket.StatusPolicyViolation || !strings.Contains(reason, "duplicate instance_id") {
		t.Fatalf("live conflict closed with %d %q, want 1008 duplicate instance_id", code, reason)
	}

	// 4. Draining local instance returns retryable 4503 instance_id_held instead of 1008.
	send(t, live, frame{Kind: "server.drain"})
	eventually(t, func() bool { return r.Snapshot().Health["dev-1"].Draining })
	drainingDup := dial(t, r, tokHeader)
	hello(t, drainingDup, "server", "dev-1")
	send(t, drainingDup, regFrame)
	if code, reason := closeStatus(t, drainingDup); code != StatusAuthUnavailable || reason != "instance_id_held" {
		t.Fatalf("draining duplicate closed with %d %q, want 4503 instance_id_held", code, reason)
	}
}

func TestClusterRenewTokenCannotResurrectRevokedToken(t *testing.T) {
	store := NewMemoryStore()
	nodes, adminAuth := startAuthNodes(t, store, 3, time.Minute)
	a, b := nodes[0], nodes[1]

	issuerA := clientConn(t, a, adminAuth)
	issued := authRPC(t, issuerA, "iss-1", "issue_token", IssueTokenRequest{
		TTLSeconds: 60,
		Scopes:     []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	var tok IssueTokenResult
	_ = json.Unmarshal(issued.Payload, &tok)
	waitTokenListed(t, b, adminAuth, tok.TokenID, true)

	// Delete the token directly in the store (simulating concurrent revoke on node c before b's watch processes it)
	// while keeping b's local in-memory cache populated by pausing store events via direct call right before renew.
	_ = store.DeleteKey(context.Background(), a.cluster.tokenKey(tok.TokenID))
	// Re-insert locally on b to guarantee prepareRenew passes and reaches Store.PutIfExists.
	b.config.Auth.upsertToken(&User{
		Username: "issuer",
		Roles:    []string{"client"},
		Call:     []string{testService + "/echo"},
		tokenID:  tok.TokenID,
		expires:  time.Now().Add(time.Minute),
		kind:     identityToken,
	})

	issuerB := clientConn(t, b, adminAuth)
	res := authRPC(t, issuerB, "ren-1", "renew_token", map[string]any{"token_id": tok.TokenID, "ttl_seconds": 120})
	if res.Error == nil || errorReason(res) != "token_expired" {
		t.Fatalf("renew of revoked token should fail with token_expired, got: %+v", res)
	}
	if _, found, _ := store.Get(context.Background(), a.cluster.tokenKey(tok.TokenID)); found {
		t.Fatalf("revoked token %s was resurrected in cluster store", tok.TokenID)
	}
}

func TestClusterGCDeletesExpiredTokensAndTunnelsWithoutKickingLivePeers(t *testing.T) {
	store := NewMemoryStore()
	nodes, adminAuth := startAuthNodes(t, store, 3, time.Minute)
	a, b, c := nodes[0], nodes[1], nodes[2]

	hostB, framesB := tunnelHost(t, b, "box-gc", adminAuth, true)
	eventually(t, func() bool {
		return len(a.Snapshot().Instances[testService]) == 1 && len(c.Snapshot().Instances[testService]) == 1
	})

	issuerA := clientConn(t, a, adminAuth)
	// Issue two 1s tokens: one idle, one held by a live WS peer on node b.
	resIdle := authRPC(t, issuerA, "t-idle", "issue_token", IssueTokenRequest{
		TTLSeconds: 1, Scopes: []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	resLive := authRPC(t, issuerA, "t-live", "issue_token", IssueTokenRequest{
		TTLSeconds: 1, Scopes: []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	var tokIdle, tokLive IssueTokenResult
	_ = json.Unmarshal(resIdle.Payload, &tokIdle)
	_ = json.Unmarshal(resLive.Payload, &tokLive)

	// Open two 1s tunnels: one idle, one held by a live WS peer on node c.
	tunIdle := mustOpen(t, issuerA, hostB, framesB, `{"instance_id":"box-gc","principal":"idle","ttl_seconds":1,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)
	tunLive := mustOpen(t, issuerA, hostB, framesB, `{"instance_id":"box-gc","principal":"live","ttl_seconds":1,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)

	// Connect live token peer on b and live tunnel peer on c BEFORE expiry.
	var liveTokConn, liveTunConn *websocket.Conn
	eventually(t, func() bool {
		conn, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", b.Ready().Port), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + tokLive.Token}},
		})
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			return false
		}
		liveTokConn = conn
		return true
	})
	t.Cleanup(func() { _ = liveTokConn.CloseNow() })
	hello(t, liveTokConn, "client", "live-tok")

	eventually(t, func() bool {
		conn, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", c.Ready().Port), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + tunLive.Credential}},
		})
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			return false
		}
		liveTunConn = conn
		return true
	})
	t.Cleanup(func() { _ = liveTunConn.CloseNow() })
	hello(t, liveTunConn, "client", "live-tun")

	// Wait for expiry (1s) + gcGrace (LeaseTTL=1s) + leader GC tick: idle entries must be purged from store!
	eventuallyFor(t, 6*time.Second, func() bool {
		_, tokFound, _ := store.Get(context.Background(), a.cluster.tokenKey(tokIdle.TokenID))
		_, tunFound, _ := store.Get(context.Background(), a.cluster.tunnelKey(tunIdle.TunnelID))
		return !tokFound && !tunFound
	})

	// Even after GC runs on the leader (n0), the live peers on n1 (b) and n2 (c) MUST NOT be kicked:
	// - tokLive is GC'd from the store without kicking liveTokConn on b;
	// - tunLive stays pinned in the store while liveTunConn holds a connection on c!
	eventuallyFor(t, 4*time.Second, func() bool {
		_, tokFound, _ := store.Get(context.Background(), a.cluster.tokenKey(tokLive.TokenID))
		return !tokFound
	})

	// Drain the TunnelHost/closed notice sent to hostB for the GC'd idle tunnel tunIdle.
	closedIdle := next(t, framesB)
	if closedIdle.Service != TunnelHostService || closedIdle.Method != "closed" || !strings.Contains(string(closedIdle.Payload), tunIdle.TunnelID) {
		t.Fatalf("expected TunnelHost/closed for idle tunnel %s, got %+v %s", tunIdle.TunnelID, closedIdle, closedIdle.Payload)
	}

	openCall(t, liveTokConn, "after-gc-tok", testService, "echo", `{"ok":1}`, map[string]any{"instance_id": "box-gc"})
	routed1 := next(t, framesB)
	if routed1.CallID != "after-gc-tok" {
		t.Fatalf("expected routed call after-gc-tok, got %+v", routed1)
	}
	send(t, hostB, frame{Kind: "call.result", CallID: routed1.CallID, Payload: json.RawMessage(`{"ok":1}`)})
	if got := receive(t, liveTokConn); got.Kind != "call.result" {
		t.Fatalf("live token peer kicked or failed after GC: %+v", got)
	}

	openCall(t, liveTunConn, "after-gc-tun", testService, "echo", `{"ok":2}`, nil)
	routed2 := next(t, framesB)
	if routed2.CallID != "after-gc-tun" {
		t.Fatalf("expected routed call after-gc-tun, got %+v", routed2)
	}
	send(t, hostB, frame{Kind: "call.result", CallID: routed2.CallID, Payload: json.RawMessage(`{"ok":2}`)})
	if got := receive(t, liveTunConn); got.Kind != "call.result" {
		t.Fatalf("live tunnel peer kicked or failed after GC: %+v", got)
	}

	// Once live peers disconnect, their pins release and both are cleaned from store and RAM on all nodes!
	_ = liveTokConn.CloseNow()
	_ = liveTunConn.CloseNow()
	eventuallyFor(t, 6*time.Second, func() bool {
		_, tunFound, _ := store.Get(context.Background(), a.cluster.tunnelKey(tunLive.TunnelID))
		b.config.Auth.mu.Lock()
		_, hasTok := b.config.Auth.tokens[tokLive.TokenID]
		b.config.Auth.mu.Unlock()
		c.mu.Lock()
		_, hasTun := c.tunnels[tunLive.TunnelID]
		c.mu.Unlock()
		return !tunFound && !hasTok && !hasTun
	})
}

func TestClusterStaleTunnelPeerGoneCASDoesNotClobberFailoverHost(t *testing.T) {
	store := NewMemoryStore()
	key := "/meshcall/test/tunnels/tun_1"
	oldVal := []byte(`{"tunnel_id":"tun_1","host_node":"n0","host_peer_id":"p0","online":true}`)
	newVal := []byte(`{"tunnel_id":"tun_1","host_node":"n1","host_peer_id":"p1","online":true}`)
	staleOffline := []byte(`{"tunnel_id":"tun_1","host_node":"n0","host_peer_id":"p0","online":false}`)

	if err := store.Put(context.Background(), key, oldVal); err != nil {
		t.Fatal(err)
	}
	// Node n1 takes over the tunnel.
	if err := store.Put(context.Background(), key, newVal); err != nil {
		t.Fatal(err)
	}
	// Delayed tunnelPeerGone from n0 attempts CAS against oldVal -> must NOT overwrite n1's Online:true!
	swapped, err := store.CompareAndPut(context.Background(), key, oldVal, staleOffline)
	if err != nil {
		t.Fatal(err)
	}
	if swapped {
		t.Fatal("stale CompareAndPut unexpectedly succeeded over newer host entry")
	}
	cur, found, _ := store.Get(context.Background(), key)
	if !found || string(cur) != string(newVal) {
		t.Fatalf("store value = %s, want %s", cur, newVal)
	}
}

func TestClusterTunnelWatchLagFetchThrough(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 3)
	a, b, c := nodes[0], nodes[1], nodes[2]

	hostB, framesB := tunnelHost(t, b, "box-lag", "", true)
	eventually(t, func() bool {
		return len(a.Snapshot().Instances[testService]) == 1 && len(c.Snapshot().Instances[testService]) == 1
	})

	issuerA := clientConn(t, a, "")
	opened := mustOpen(t, issuerA, hostB, framesB, `{"instance_id":"box-lag","principal":"user:lag","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)

	// Wait until c has the tunnel, then delete it from b's local RAM map (simulating watch lag on home node b).
	var tunClient *websocket.Conn
	eventually(t, func() bool {
		conn, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", c.Ready().Port), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + opened.Credential}},
		})
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			return false
		}
		tunClient = conn
		return true
	})
	t.Cleanup(func() { _ = tunClient.CloseNow() })
	hello(t, tunClient, "client", "lag-client")

	b.mu.Lock()
	if existing := b.tunnels[opened.TunnelID]; existing != nil {
		delete(b.tunnels, opened.TunnelID)
		delete(b.tunnelsByDigest, existing.digest)
	}
	b.mu.Unlock()

	// Forwarded call from c -> b must fetch-through from store on miss and succeed!
	openCall(t, tunClient, "lag-1", testService, "echo", `{"lag":false}`, nil)
	routed := next(t, framesB)
	if routed.CallID != "lag-1" {
		t.Fatalf("expected routed call lag-1 after watch-lag fetch-through, got %+v", routed)
	}
	send(t, hostB, frame{Kind: "call.result", CallID: "lag-1", Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, tunClient); got.Kind != "call.result" {
		t.Fatalf("call after watch-lag fetch-through failed: %+v", got)
	}
}
