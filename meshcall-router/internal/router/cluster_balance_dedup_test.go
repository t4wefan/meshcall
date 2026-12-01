package router

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const balanceService = "test.v1.Work"

func registerWorker(t *testing.T, r *Router, id string, maxInflight int, methods []method) *websocket.Conn {
	t.Helper()
	conn := dial(t, r, "")
	hello(t, conn, "server", id)
	send(t, conn, frame{
		Kind:        "server.register",
		InstanceID:  id,
		MaxInflight: maxInflight,
		Services:    []service{{Name: balanceService, Methods: methods}},
	})
	if got := receive(t, conn); got.Kind != "server.register.ack" {
		t.Fatalf("register %s: %+v", id, got)
	}
	return conn
}

func waitPoolCount(t *testing.T, nodes []*Router, count int) {
	t.Helper()
	for _, n := range nodes {
		eventually(t, func() bool {
			return len(n.Snapshot().Instances[balanceService]) == count
		})
	}
}

func findKeyForOwner(t *testing.T, r *Router, f frame, scope, prefix, wantOwnerNodeID string) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range 2000 {
		candidate := fmt.Sprintf("%s-%s-%d", prefix, wantOwnerNodeID, i)
		f.Idempotency = candidate
		key := dedupKeyFor(f, scope)
		owner := r.cluster.dedupOwner(key)
		if (owner == nil && r.cluster.id == wantOwnerNodeID) || (owner != nil && owner.id == wantOwnerNodeID) {
			return candidate
		}
	}
	t.Fatalf("could not find dedup key hashing to %s", wantOwnerNodeID)
	return ""
}

func TestClusterUntargetedFallbackAndLocalPreference(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	a, b := nodes[0], nodes[1]

	keyName := "request.tenant"
	methods := []method{
		{Name: "rr", Stream: "unary", Balance: balance{Kind: "round_robin"}},
		{Name: "li", Stream: "unary", Balance: balance{Kind: "least_inflight"}},
		{Name: "rnd", Stream: "unary", Balance: balance{Kind: "random"}},
		{Name: "stream", Stream: "server_stream", Balance: balance{Kind: "round_robin"}},
		{Name: "dup", Stream: "duplex", Balance: balance{Kind: "round_robin"}},
		{Name: "pinned", Stream: "unary", Balance: balance{Kind: "sticky", Key: &keyName}},
		{Name: "single", Stream: "unary", Balance: balance{Kind: "disabled"}},
	}

	workerB := registerWorker(t, b, "w-b", 4, methods)
	waitPoolCount(t, nodes, 1)

	callerA := client(t, a, "")

	// Remote fallback for unary (instance_id stays empty at the server).
	send(t, callerA, frame{Kind: "call.open", CallID: "u1", Service: balanceService, Method: "rr", Payload: json.RawMessage(`{"x":1}`)})
	reqB := receive(t, workerB)
	if reqB.CallID != "u1" || reqB.InstanceID != "" {
		t.Fatalf("untargeted fallback frame on b: %s", reqB.raw)
	}
	send(t, workerB, frame{Kind: "call.result", CallID: "u1", Payload: json.RawMessage(`"from-b"`)})
	if res := receive(t, callerA); res.Kind != "call.result" || string(res.Payload) != `"from-b"` {
		t.Fatalf("fallback unary result: %s", res.raw)
	}

	// Remote fallback for server_stream + credit window.
	send(t, callerA, frame{Kind: "call.open", CallID: "s1", Service: balanceService, Method: "stream", Payload: json.RawMessage(`{}`)})
	if got := receive(t, workerB); got.CallID != "s1" || got.InstanceID != "" {
		t.Fatalf("remote stream open: %s", got.raw)
	}
	win := int64(2)
	send(t, callerA, frame{Kind: "stream.window", CallID: "s1", Direction: "server", Credit: &win})
	if got := receive(t, workerB); got.Kind != "stream.window" {
		t.Fatalf("stream window on b: %s", got.raw)
	}
	seq := int64(0)
	send(t, workerB, frame{Kind: "stream.item", CallID: "s1", Direction: "server", Sequence: &seq, Payload: json.RawMessage(`1`)})
	send(t, workerB, frame{Kind: "call.result", CallID: "s1", Payload: json.RawMessage(`{}`)})
	if item := receive(t, callerA); item.Kind != "stream.item" {
		t.Fatalf("stream item on a: %s", item.raw)
	}
	if end := receive(t, callerA); end.Kind != "call.result" {
		t.Fatalf("stream end on a: %s", end.raw)
	}

	// Remote fallback for duplex.
	send(t, callerA, frame{Kind: "call.open", CallID: "d1", Service: balanceService, Method: "dup", Payload: json.RawMessage(`{}`)})
	_ = receive(t, workerB)
	send(t, callerA, frame{Kind: "stream.window", CallID: "d1", Direction: "server", Credit: &win})
	_ = receive(t, workerB)
	send(t, workerB, frame{Kind: "stream.window", CallID: "d1", Direction: "client", Credit: &win})
	_ = receive(t, callerA)
	send(t, callerA, frame{Kind: "stream.end", CallID: "d1", Direction: "client"})
	_ = receive(t, workerB)
	send(t, workerB, frame{Kind: "call.result", CallID: "d1", Payload: json.RawMessage(`{}`)})
	_ = receive(t, callerA)

	// Add healthy local worker on a (max_inflight = 1): round_robin & least_inflight prefer local.
	workerA := registerWorker(t, a, "w-a", 1, methods)
	waitPoolCount(t, nodes, 2)

	send(t, callerA, frame{Kind: "call.open", CallID: "loc1", Service: balanceService, Method: "rr", Payload: json.RawMessage(`{}`)})
	if got := receive(t, workerA); got.CallID != "loc1" {
		t.Fatalf("expected local call loc1, got %s", got.raw)
	}
	// While workerA is saturated (inflight == max_inflight == 1), call spills over to workerB.
	send(t, callerA, frame{Kind: "call.open", CallID: "spill1", Service: balanceService, Method: "rr", Payload: json.RawMessage(`{}`)})
	if got := receive(t, workerB); got.CallID != "spill1" {
		t.Fatalf("expected spillover to workerB, got %s", got.raw)
	}
	send(t, workerA, frame{Kind: "call.result", CallID: "loc1", Payload: json.RawMessage(`{}`)})
	send(t, workerB, frame{Kind: "call.result", CallID: "spill1", Payload: json.RawMessage(`{}`)})
	_ = receive(t, callerA)
	_ = receive(t, callerA)

	// Trip workerA's circuit breaker (DefaultBreakerThreshold failures) -> calls spill over to workerB.
	for i := range DefaultBreakerThreshold {
		cid := fmt.Sprintf("fail-%d", i)
		send(t, callerA, frame{Kind: "call.open", CallID: cid, Service: balanceService, Method: "li", Payload: json.RawMessage(`{}`)})
		_ = receive(t, workerA)
		send(t, workerA, frame{Kind: "call.error", CallID: cid, Error: &errorPayload{Code: "internal", Message: "boom"}})
		_ = receive(t, callerA)
	}
	send(t, callerA, frame{Kind: "call.open", CallID: "cb-spill", Service: balanceService, Method: "li", Payload: json.RawMessage(`{}`)})
	if got := receive(t, workerB); got.CallID != "cb-spill" {
		t.Fatalf("expected breaker spillover to workerB, got %s", got.raw)
	}
	send(t, workerB, frame{Kind: "call.result", CallID: "cb-spill", Payload: json.RawMessage(`{}`)})
	_ = receive(t, callerA)
}

func TestClusterStickyAndDisabledAcrossNodes(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 3)
	a, b, c := nodes[0], nodes[1], nodes[2]

	keyName := "request.tenant"
	methods := []method{
		{Name: "pinned", Stream: "unary", Balance: balance{Kind: "sticky", Key: &keyName}},
		{Name: "single", Stream: "unary", Balance: balance{Kind: "disabled"}},
	}
	w0 := registerWorker(t, a, "w-0", 4, methods)
	w1 := registerWorker(t, b, "w-1", 4, methods)
	w2 := registerWorker(t, c, "w-2", 4, methods)
	waitPoolCount(t, nodes, 3)

	wChans := []<-chan frame{pump(t, w0), pump(t, w1), pump(t, w2)}
	workers := []*websocket.Conn{w0, w1, w2}
	winner := -1
	for nodeIdx, node := range nodes {
		cl := client(t, node, "")
		cid := fmt.Sprintf("stk-%d", nodeIdx)
		send(t, cl, frame{Kind: "call.open", CallID: cid, Service: balanceService, Method: "pinned", Payload: json.RawMessage(`{"tenant":"acme"}`)})
		var got frame
		var idx int
		select {
		case got = <-wChans[0]:
			idx = 0
		case got = <-wChans[1]:
			idx = 1
		case got = <-wChans[2]:
			idx = 2
		case <-time.After(3 * time.Second):
			t.Fatalf("sticky call from node %d timed out", nodeIdx)
		}
		if winner == -1 {
			winner = idx
		} else if idx != winner {
			t.Fatalf("sticky call from node %d went to w-%d, want w-%d", nodeIdx, idx, winner)
		}
		send(t, workers[idx], frame{Kind: "call.result", CallID: got.CallID, Payload: json.RawMessage(fmt.Sprintf("%d", idx))})
		if res := receive(t, cl); res.Kind != "call.result" {
			t.Fatalf("sticky result: %s", res.raw)
		}
	}

	// balance=disabled refuses calls when >1 instances exist anywhere in cluster.
	clA := client(t, a, "")
	send(t, clA, frame{Kind: "call.open", CallID: "dis-multi", Service: balanceService, Method: "single", Payload: json.RawMessage(`{}`)})
	expectError(t, receive(t, clA), "unavailable", "balance_disabled", true)

	// Narrow to singleton w-1 on b -> calls from a and c succeed.
	_ = w0.CloseNow()
	_ = w2.CloseNow()
	waitPoolCount(t, nodes, 1)
	send(t, clA, frame{Kind: "call.open", CallID: "dis-one", Service: balanceService, Method: "single", Payload: json.RawMessage(`{}`)})
	req1 := next(t, wChans[1])
	send(t, w1, frame{Kind: "call.result", CallID: req1.CallID, Payload: json.RawMessage(`"sole"`)})
	if res := receive(t, clA); res.Kind != "call.result" || string(res.Payload) != `"sole"` {
		t.Fatalf("singleton result: %s", res.raw)
	}
}

func TestClusterUntargetedDedupOwnersAcrossNodes(t *testing.T) {
	store := NewMemoryStore()
	nodes, adminAuth := startAuthNodes(t, store, 3, time.Minute)
	a, b, c := nodes[0], nodes[1], nodes[2]

	// Issue two temporary tokens carrying distinct principals to verify principal isolation across nodes.
	issuerA := clientConn(t, a, adminAuth)
	tokAliceRes := authRPC(t, issuerA, "tok-a", "issue_token", IssueTokenRequest{
		TTLSeconds: 60, Principal: "user:alice",
		Scopes: []Scope{{Service: balanceService, Methods: []string{"rr"}}},
	})
	tokBobRes := authRPC(t, issuerA, "tok-b", "issue_token", IssueTokenRequest{
		TTLSeconds: 60, Principal: "user:bob",
		Scopes: []Scope{{Service: balanceService, Methods: []string{"rr"}}},
	})
	var tokAlice, tokBob IssueTokenResult
	_ = json.Unmarshal(tokAliceRes.Payload, &tokAlice)
	_ = json.Unmarshal(tokBobRes.Payload, &tokBob)
	waitTokenListed(t, b, adminAuth, tokAlice.TokenID, true)
	waitTokenListed(t, c, adminAuth, tokBob.TokenID, true)

	// Helper to register authenticated worker on any node.
	regAuthWorker := func(r *Router, id string) (*websocket.Conn, <-chan frame) {
		conn := dial(t, r, adminAuth)
		hello(t, conn, "server", id)
		send(t, conn, frame{Kind: "server.register", InstanceID: id, Services: []service{{
			Name:    balanceService,
			Methods: []method{{Name: "rr", Stream: "unary", Balance: balance{Kind: "round_robin"}}},
		}}})
		if got := receive(t, conn); got.Kind != "server.register.ack" {
			t.Fatalf("register %s: %+v", id, got)
		}
		return conn, pump(t, conn)
	}

	probe := frame{Kind: "call.open", Service: balanceService, Method: "rr"}

	// Case A: worker ONLY on a; pick key whose dedup owner is b -> exercises I(a) -> O(b) -> I(a) loopback,
	// plus join from ingress b, replay from ingress c, and principal isolation!
	wA, framesA := regAuthWorker(a, "w-a")
	waitPoolCount(t, nodes, 1)

	kLoop := findKeyForOwner(t, a, probe, "p:user:alice", "loop", "n1")
	aliceA := clientConn(t, a, "Bearer "+tokAlice.Token)
	aliceB := clientConn(t, b, "Bearer "+tokAlice.Token)
	aliceC := clientConn(t, c, "Bearer "+tokAlice.Token)
	bobC := clientConn(t, c, "Bearer "+tokBob.Token)

	// 1) alice on a opens call -> a -> owner b -> loopback to wA on a.
	openCall(t, aliceA, "lp-1", balanceService, "rr", `{"v":1}`, map[string]any{"idempotency_key": kLoop})
	execA := next(t, framesA)

	// 2) alice on b opens duplicate in flight -> joins on owner b without hitting wA again.
	openCall(t, aliceB, "lp-2", balanceService, "rr", `{"v":1}`, map[string]any{"idempotency_key": kLoop})
	eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, e := range b.dedup {
			if len(e.waiters) == 1 {
				return true
			}
		}
		return false
	})

	// 3) bob on c uses the exact same idempotency_key -> distinct principal scope, executes independently!
	openCall(t, bobC, "bob-1", balanceService, "rr", `{"v":2}`, map[string]any{"idempotency_key": kLoop})
	execBob := next(t, framesA)
	if execBob.CallID == execA.CallID {
		t.Fatal("distinct principals shared dedup execution")
	}
	send(t, wA, frame{Kind: "call.result", CallID: execBob.CallID, Payload: json.RawMessage(`"bob"`)})
	if res := receive(t, bobC); res.Kind != "call.result" || string(res.Payload) != `"bob"` {
		t.Fatalf("bob result: %s", res.raw)
	}

	// Settle alice's execution -> both aliceA (a) and aliceB (b) receive "alice".
	send(t, wA, frame{Kind: "call.result", CallID: execA.CallID, Payload: json.RawMessage(`"alice"`)})
	if res := receive(t, aliceA); res.Kind != "call.result" || string(res.Payload) != `"alice"` {
		t.Fatalf("aliceA result: %s", res.raw)
	}
	if res := receive(t, aliceB); res.Kind != "call.result" || string(res.Payload) != `"alice"` {
		t.Fatalf("aliceB joined result: %s", res.raw)
	}

	// 4) alice on c replays settled result -> zero worker invocations.
	openCall(t, aliceC, "lp-3", balanceService, "rr", `{"v":1}`, map[string]any{"idempotency_key": kLoop})
	if res := receive(t, aliceC); res.Kind != "call.result" || string(res.Payload) != `"alice"` {
		t.Fatalf("aliceC replay result: %s", res.raw)
	}
	select {
	case extra := <-framesA:
		t.Fatalf("unexpected extra execution on replay: %s", extra.raw)
	default:
	}

	// Case B: O != H (owner is n2/c, worker moves to b), application call.error settles & replays,
	// while instance_lost fails waiters without caching and retries on surviving worker!
	_ = wA.CloseNow()
	waitPoolCount(t, nodes, 0)
	wB1, framesB1 := regAuthWorker(b, "w-b1")
	wC2, framesC2 := regAuthWorker(c, "w-c2")
	waitPoolCount(t, nodes, 2)

	// Application error replay test using admin caller (empty scope).
	kAppErr := findKeyForOwner(t, a, probe, "", "apperr", "n2")
	callerA := clientConn(t, a, adminAuth)
	callerB := clientConn(t, b, adminAuth)
	openCall(t, callerA, "app-1", balanceService, "rr", `{}`, map[string]any{"idempotency_key": kAppErr})
	var appExec frame
	var appConn *websocket.Conn
	select {
	case appExec = <-framesB1:
		appConn = wB1
	case appExec = <-framesC2:
		appConn = wC2
	case <-time.After(3 * time.Second):
		t.Fatal("app error call timed out")
	}
	send(t, appConn, frame{Kind: "call.error", CallID: appExec.CallID, Error: &errorPayload{Code: "invalid_argument", Message: "bad input"}})
	if res := receive(t, callerA); res.Error == nil || res.Error.Code != "invalid_argument" {
		t.Fatalf("app error first: %s", res.raw)
	}
	openCall(t, callerB, "app-2", balanceService, "rr", `{}`, map[string]any{"idempotency_key": kAppErr})
	if res := receive(t, callerB); res.Error == nil || res.Error.Code != "invalid_argument" {
		t.Fatalf("app error replay: %s", res.raw)
	}
	select {
	case extra := <-framesB1:
		t.Fatalf("unexpected replay execution on wB1: %s", extra.raw)
	case extra := <-framesC2:
		t.Fatalf("unexpected replay execution on wC2: %s", extra.raw)
	default:
	}

	// Instance crash mid-call: force execution onto wB1 by starting when only wB1 is up,
	// wait for join on owner n2 (c), crash wB1, bring wC2 / retry from callerA -> must not cache error & must succeed!
	_ = wC2.CloseNow()
	waitPoolCount(t, nodes, 1)

	kCrash := findKeyForOwner(t, a, probe, "", "crash", "n2")
	openCall(t, callerA, "cr-1", balanceService, "rr", `{}`, map[string]any{"idempotency_key": kCrash})
	_ = next(t, framesB1)
	openCall(t, callerB, "cr-2", balanceService, "rr", `{}`, map[string]any{"idempotency_key": kCrash})
	eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, e := range c.dedup {
			if len(e.waiters) == 1 && !strings.Contains(e.key, "p:") {
				return true
			}
		}
		return false
	})

	// Crash wB1 while wC3 is registered on c.
	wC3, framesC3 := regAuthWorker(c, "w-c3")
	waitPoolCount(t, nodes, 2)
	_ = wB1.CloseNow()

	for _, cl := range []*websocket.Conn{callerA, callerB} {
		expectError(t, receive(t, cl), "unavailable", "instance_lost", true)
	}
	waitPoolCount(t, nodes, 1)

	// Retry with same idempotency_key from callerA: routes to wC3 and succeeds!
	openCall(t, callerA, "cr-3", balanceService, "rr", `{}`, map[string]any{"idempotency_key": kCrash})
	retryExec := next(t, framesC3)
	send(t, wC3, frame{Kind: "call.result", CallID: retryExec.CallID, Payload: json.RawMessage(`"recovered"`)})
	if res := receive(t, callerA); res.Kind != "call.result" || string(res.Payload) != `"recovered"` {
		t.Fatalf("retry result: %s", res.raw)
	}
	// Replay of recovered result from callerB.
	openCall(t, callerB, "cr-4", balanceService, "rr", `{}`, map[string]any{"idempotency_key": kCrash})
	if res := receive(t, callerB); res.Kind != "call.result" || string(res.Payload) != `"recovered"` {
		t.Fatalf("recovered replay: %s", res.raw)
	}
}

func etcdUntargetedAndDedupCheck(t *testing.T, store ClusterStore) {
	t.Helper()
	name := "test-bal-" + randomHex(4)
	start := func(id string) *Router {
		cfg := clusterConfig(store, id)
		cfg.Cluster.Name = name
		cfg.Cluster.LeaseTTL = 2 * time.Second
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	n0, n1 := start("b0"), start("b1")
	waitLinkedFor(t, 10*time.Second, n0, n1)

	w1 := registerWorker(t, n1, "w-etcd", 4, []method{{Name: "rr", Stream: "unary", Balance: balance{Kind: "round_robin"}}})
	eventuallyFor(t, 10*time.Second, func() bool { return slices.Contains(n0.Snapshot().Instances[balanceService], "w-etcd") })

	c0, c1 := client(t, n0, ""), client(t, n1, "")
	send(t, c0, frame{Kind: "call.open", CallID: "eb-1", Service: balanceService, Method: "rr", Idempotency: "etcd-k1", Payload: json.RawMessage(`{}`)})
	req := receive(t, w1)
	if req.InstanceID != "" {
		t.Fatalf("etcd untargeted call carried instance_id: %s", req.raw)
	}
	send(t, w1, frame{Kind: "call.result", CallID: req.CallID, Payload: json.RawMessage(`"etcd-ok"`)})
	if res := receive(t, c0); res.Kind != "call.result" || string(res.Payload) != `"etcd-ok"` {
		t.Fatalf("etcd untargeted result: %s", res.raw)
	}
	send(t, c1, frame{Kind: "call.open", CallID: "eb-2", Service: balanceService, Method: "rr", Idempotency: "etcd-k1", Payload: json.RawMessage(`{}`)})
	if res := receive(t, c1); res.Kind != "call.result" || string(res.Payload) != `"etcd-ok"` {
		t.Fatalf("etcd dedup replay on other node: %s", res.raw)
	}
}
