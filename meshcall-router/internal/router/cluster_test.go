package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const sessionService = "test.v1.Session"

var testClusterKey = []byte("test-only-cluster-key-0123456789")

func clusterConfig(store ClusterStore, id string) Config {
	return Config{Cluster: &ClusterConfig{
		Store: store, NodeID: id, Listen: "127.0.0.1:0", Key: testClusterKey,
		LeaseTTL: time.Second, OfflineGrace: 10 * time.Second,
	}}
}

// startNodes starts n cluster nodes n0, n1, … on store and waits until every
// node has a link to every other.
func startNodes(t *testing.T, store ClusterStore, n int) []*Router {
	t.Helper()
	nodes := make([]*Router, n)
	for i := range n {
		r, err := Start(clusterConfig(store, fmt.Sprint("n", i)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		nodes[i] = r
	}
	waitLinked(t, nodes...)
	return nodes
}

func waitLinked(t *testing.T, nodes ...*Router) {
	t.Helper()
	eventually(t, func() bool {
		for _, r := range nodes {
			status := r.Snapshot().Cluster
			connected := 0
			for _, n := range status.Nodes {
				if n.Connected {
					connected++
				}
			}
			if status.Store != "up" || connected != len(nodes)-1 {
				return false
			}
		}
		return true
	})
}

func registerSession(t *testing.T, r *Router, id string) *websocket.Conn {
	t.Helper()
	conn := dial(t, r, "")
	hello(t, conn, "server", id)
	send(t, conn, sessionRegistration(id))
	if got := receive(t, conn); got.Kind != "server.register.ack" {
		t.Fatalf("registration: %+v", got)
	}
	return conn
}

func sessionRegistration(id string) frame {
	rr := balance{Kind: "round_robin"}
	return frame{Kind: "server.register", InstanceID: id, MaxInflight: 2, Services: []service{{Name: sessionService, Targeted: true, Methods: []method{
		{Name: "get", Stream: "unary", Balance: rr}, {Name: "watch", Stream: "server_stream", Balance: rr},
		{Name: "upload", Stream: "client_stream", Balance: rr}, {Name: "chat", Stream: "duplex", Balance: rr},
	}}}}
}

// sees waits until r's directory has instance id.
func sees(t *testing.T, r *Router, id string, present bool) {
	t.Helper()
	eventually(t, func() bool { return slices.Contains(r.Snapshot().Instances[sessionService], id) == present })
}

func client(t *testing.T, r *Router, authorization string) *websocket.Conn {
	t.Helper()
	conn := dial(t, r, authorization)
	hello(t, conn, "client", "caller")
	return conn
}

func expectError(t *testing.T, f frame, code, reason string, retryable bool) {
	t.Helper()
	if f.Kind != "call.error" || f.Error.Code != code || errorReason(f) != reason || f.Error.Retryable != retryable {
		t.Fatalf("want %s/%s retryable=%v, got %s", code, reason, retryable, f.raw)
	}
}

func credit(n int64) *int64 { return &n }

func TestClusterForwardsTargetedCallsOfEveryShape(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	a, b := nodes[0], nodes[1]
	instance := registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	caller := client(t, a, "")

	// Unary: the caller's cluster_scope is not trusted, and does not reach the instance.
	send(t, caller, frame{Kind: "call.open", CallID: "u1", Service: sessionService, Method: "get", InstanceID: "s1",
		Payload: json.RawMessage(`{"x":1}`), ClusterScope: "p:forged"})
	open := receive(t, instance)
	if open.Kind != "call.open" || open.CallID != "u1" || string(open.Payload) != `{"x":1}` || strings.Contains(string(open.raw), "cluster_scope") {
		t.Fatalf("forwarded open: %s", open.raw)
	}
	send(t, instance, frame{Kind: "call.result", CallID: "u1", Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, caller); got.Kind != "call.result" || string(got.Payload) != `{"ok":true}` {
		t.Fatalf("result: %s", got.raw)
	}

	// Server stream: credit granted at the ingress reaches the home node.
	send(t, caller, frame{Kind: "call.open", CallID: "w1", Service: sessionService, Method: "watch", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	send(t, caller, frame{Kind: "stream.window", CallID: "w1", Direction: "server", Credit: credit(2)})
	receive(t, instance)
	if got := receive(t, instance); got.Kind != "stream.window" || *got.Credit != 2 {
		t.Fatalf("window: %s", got.raw)
	}
	for seq := range int64(2) {
		send(t, instance, frame{Kind: "stream.item", CallID: "w1", Direction: "server", Sequence: &seq, Payload: json.RawMessage(`1`)})
	}
	// Beyond credit: the home node, where the producer is, refuses it.
	over := int64(2)
	send(t, instance, frame{Kind: "stream.item", CallID: "w1", Direction: "server", Sequence: &over, Payload: json.RawMessage(`1`)})
	for range 2 {
		if got := receive(t, caller); got.Kind != "stream.item" {
			t.Fatalf("item: %s", got.raw)
		}
	}
	expectError(t, receive(t, caller), "protocol_error", "flow_control_violation", false)
	if got := receive(t, instance); got.Kind != "call.cancel" {
		t.Fatalf("cancel after violation: %s", got.raw)
	}

	// Client stream.
	send(t, caller, frame{Kind: "call.open", CallID: "c1", Service: sessionService, Method: "upload", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	send(t, instance, frame{Kind: "stream.window", CallID: "c1", Direction: "client", Credit: credit(1)})
	if got := receive(t, caller); got.Kind != "stream.window" {
		t.Fatalf("window: %s", got.raw)
	}
	zero := int64(0)
	send(t, caller, frame{Kind: "stream.item", CallID: "c1", Direction: "client", Sequence: &zero, Payload: json.RawMessage(`"a"`)})
	send(t, caller, frame{Kind: "stream.end", CallID: "c1", Direction: "client"})
	if got := receive(t, instance); got.Kind != "stream.item" || string(got.Payload) != `"a"` {
		t.Fatalf("client item: %s", got.raw)
	}
	if got := receive(t, instance); got.Kind != "stream.end" {
		t.Fatalf("client end: %s", got.raw)
	}
	send(t, instance, frame{Kind: "call.result", CallID: "c1", Payload: json.RawMessage(`1`)})
	if got := receive(t, caller); got.Kind != "call.result" {
		t.Fatalf("upload result: %s", got.raw)
	}

	// Duplex, cancelled by the caller.
	send(t, caller, frame{Kind: "call.open", CallID: "d1", Service: sessionService, Method: "chat", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	send(t, caller, frame{Kind: "call.cancel", CallID: "d1", Reason: "done"})
	if got := receive(t, instance); got.Kind != "call.cancel" || got.CallID != "d1" {
		t.Fatalf("cancel: %s", got.raw)
	}

	// The home node runs the deadline and cancels the instance.
	timeout := int64(50)
	send(t, caller, frame{Kind: "call.open", CallID: "t1", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`), TimeoutMS: &timeout})
	receive(t, instance)
	if got := receive(t, caller); got.Kind != "call.error" || got.Error.Code != "deadline_exceeded" {
		t.Fatalf("deadline: %s", got.raw)
	}
	if got := receive(t, instance); got.Kind != "call.cancel" || got.Reason != "deadline_exceeded" {
		t.Fatalf("deadline cancel: %s", got.raw)
	}

	// The caller disconnecting cancels the call at the instance.
	send(t, caller, frame{Kind: "call.open", CallID: "g1", Service: sessionService, Method: "watch", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	_ = caller.CloseNow()
	if got := receive(t, instance); got.Kind != "call.cancel" || got.Reason != "client_disconnected" {
		t.Fatalf("disconnect cancel: %s", got.raw)
	}
	eventually(t, func() bool { return a.Snapshot().Routes == 0 && b.Snapshot().Routes == 0 })
}

func TestClusterRefusalsComeFromTheHomeNode(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	a, b := nodes[0], nodes[1]
	instance := registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	caller := client(t, a, "")
	open := func(id, method, target string) {
		send(t, caller, frame{Kind: "call.open", CallID: id, Service: sessionService, Method: method, InstanceID: target, Payload: json.RawMessage(`{}`)})
	}
	open("x", "get", "nope")
	expectError(t, receive(t, caller), "unavailable", "instance_unknown", false)
	open("y", "missing", "s1")
	if got := receive(t, caller); got.Error == nil || got.Error.Code != "method_not_found" {
		t.Fatalf("unknown method: %s", got.raw)
	}
	// max_inflight 2 is enforced by the home node even for calls it did not
	// see the ingress count: one local, two forwarded.
	local := client(t, b, "")
	send(t, local, frame{Kind: "call.open", CallID: "l1", Service: sessionService, Method: "watch", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	open("f1", "watch", "s1")
	receive(t, instance)
	receive(t, instance)
	open("f2", "watch", "s1")
	expectError(t, receive(t, caller), "resource_exhausted", "overloaded", true)
	// Draining is in the directory, so the ingress answers it.
	send(t, instance, frame{Kind: "server.drain"})
	receive(t, instance)
	eventually(t, func() bool { return a.Snapshot().Health["s1"].Draining })
	open("f3", "get", "s1")
	expectError(t, receive(t, caller), "unavailable", "instance_draining", true)
}

func TestClusterDeduplicatesTargetedCallsAtTheHomeNode(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 3)
	instance := registerSession(t, nodes[2], "s1")
	sees(t, nodes[0], "s1", true)
	sees(t, nodes[1], "s1", true)
	first, second := client(t, nodes[0], ""), client(t, nodes[1], "")
	keyed := func(id string) frame {
		return frame{Kind: "call.open", CallID: id, Service: sessionService, Method: "get", InstanceID: "s1", Idempotency: "k1", Payload: json.RawMessage(`{}`)}
	}
	send(t, first, keyed("a1"))
	if got := receive(t, instance); got.CallID != "a1" {
		t.Fatalf("first: %s", got.raw)
	}
	send(t, second, keyed("b1")) // joins the call in flight, through another ingress
	eventually(t, func() bool {
		nodes[2].mu.Lock()
		defer nodes[2].mu.Unlock()
		for _, e := range nodes[2].dedup {
			if len(e.waiters) == 1 {
				return true
			}
		}
		return false
	})
	send(t, instance, frame{Kind: "call.result", CallID: "a1", Payload: json.RawMessage(`"once"`)})
	if got := receive(t, first); got.CallID != "a1" || string(got.Payload) != `"once"` {
		t.Fatalf("first result: %s", got.raw)
	}
	if got := receive(t, second); got.CallID != "b1" || string(got.Payload) != `"once"` {
		t.Fatalf("joined result: %s", got.raw)
	}
	send(t, second, keyed("b2")) // replayed by the home node
	if got := receive(t, second); got.CallID != "b2" || string(got.Payload) != `"once"` {
		t.Fatalf("replay: %s", got.raw)
	}
}

func TestClusterRegistryShowsTheWholeCluster(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	registerSession(t, nodes[1], "s1")
	registerSession(t, nodes[0], "s0")
	sees(t, nodes[0], "s1", true)
	caller := client(t, nodes[0], "")
	send(t, caller, frame{Kind: "call.open", CallID: "r", Service: RegistryService, Method: "list", Payload: json.RawMessage(`{}`)})
	got := receive(t, caller)
	var list struct {
		Services []registryService `json:"services"`
		Cluster  *ClusterStatus    `json:"cluster"`
	}
	if err := json.Unmarshal(got.Payload, &list); err != nil || len(list.Services) != 1 || list.Cluster == nil {
		t.Fatalf("list: %s", got.raw)
	}
	nodeOf := map[string]string{}
	for _, inst := range list.Services[0].Instances {
		nodeOf[inst.ID] = inst.Node
	}
	if nodeOf["s0"] != "n0" || nodeOf["s1"] != "n1" || list.Cluster.Node != "n0" || len(list.Cluster.Nodes) != 1 || !list.Cluster.Nodes[0].Connected {
		t.Fatalf("cluster view: %s", got.raw)
	}
	// A registration incompatible with another node's is refused.
	conn := dial(t, nodes[0], "")
	hello(t, conn, "server", "bad")
	bad := sessionRegistration("bad")
	bad.Services[0].Targeted = false
	send(t, conn, bad)
	if _, _, err := conn.Read(context.Background()); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("incompatible registration: %v", err)
	}
}

// killNode stops a node without leaving the cluster, as a crash would: its
// lease expires instead of being revoked.
func killNode(t *testing.T, store *MemoryStore, r *Router) {
	t.Helper()
	store.ExpireLease(r.cluster.lease.Load())
	r.Close()
}

func TestClusterNodeLossAndInstanceFailover(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 2)
	a, b := nodes[0], nodes[1]
	instance := registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	caller := client(t, a, "")
	send(t, caller, frame{Kind: "call.open", CallID: "w1", Service: sessionService, Method: "watch", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)

	killNode(t, store, b)
	expectError(t, receive(t, caller), "unavailable", "node_lost", true)
	sees(t, a, "s1", false)
	send(t, caller, frame{Kind: "call.open", CallID: "w2", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	expectError(t, receive(t, caller), "unavailable", "instance_offline", true)

	// The instance reconnects to the surviving edge and carries on.
	moved := registerSession(t, a, "s1")
	send(t, caller, frame{Kind: "call.open", CallID: "w3", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, moved)
	send(t, moved, frame{Kind: "call.result", CallID: "w3", Payload: json.RawMessage(`1`)})
	if got := receive(t, caller); got.Kind != "call.result" {
		t.Fatalf("after failover: %s", got.raw)
	}

	// After the grace, a lost instance that never came back is unknown.
	a.mu.Lock()
	a.cluster.tombstones["gone"] = time.Now().Add(-time.Millisecond)
	a.mu.Unlock()
	send(t, caller, frame{Kind: "call.open", CallID: "w4", Service: sessionService, Method: "get", InstanceID: "gone", Payload: json.RawMessage(`{}`)})
	expectError(t, receive(t, caller), "unavailable", "instance_unknown", false)
}

func TestClusterGracefulShutdownTakesInstancesOfflineAtOnce(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	a, b := nodes[0], nodes[1]
	registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	b.Close()
	sees(t, a, "s1", false) // revoked, not waiting for the lease
	caller := client(t, a, "")
	send(t, caller, frame{Kind: "call.open", CallID: "x", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	expectError(t, receive(t, caller), "unavailable", "instance_offline", true)
}

func closeStatus(t *testing.T, conn *websocket.Conn) (websocket.StatusCode, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) {
				return closeErr.Code, closeErr.Reason
			}
			t.Fatalf("expected a close frame: %v", err)
		}
	}
}

func TestClusterInstanceIDHeldElsewhereIsRetryable(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	a, b := nodes[0], nodes[1]
	registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	conn := dial(t, a, "")
	hello(t, conn, "server", "s1")
	send(t, conn, sessionRegistration("s1"))
	if code, reason := closeStatus(t, conn); code != StatusAuthUnavailable || reason != "instance_id_held" {
		t.Fatalf("held: %d %q", code, reason)
	}
	// Once the old connection is gone, the id is free on any node.
	b.DropInstance("s1")
	sees(t, a, "s1", false)
	registerSession(t, a, "s1")
	sees(t, b, "s1", true)
	// A second local connection with a live local id is still a plain duplicate.
	dup := dial(t, a, "")
	hello(t, dup, "server", "s1")
	send(t, dup, sessionRegistration("s1"))
	if code, _ := closeStatus(t, dup); code != websocket.StatusPolicyViolation {
		t.Fatalf("local duplicate: %d", code)
	}
}

func TestClusterLinkLossKeepsTheDirectory(t *testing.T) {
	nodes := startNodes(t, NewMemoryStore(), 2)
	a, b := nodes[0], nodes[1]
	instance := registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	caller := client(t, a, "")
	send(t, caller, frame{Kind: "call.open", CallID: "w1", Service: sessionService, Method: "watch", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	a.mu.Lock()
	a.cluster.nodes["n1"].link.cancel()
	a.mu.Unlock()
	expectError(t, receive(t, caller), "unavailable", "node_lost", true)
	if got := receive(t, instance); got.Kind != "call.cancel" || got.Reason != "node_lost" {
		t.Fatalf("home side: %s", got.raw)
	}
	if !slices.Contains(a.Snapshot().Instances[sessionService], "s1") {
		t.Fatal("a link loss removed the instance from the directory")
	}
	waitLinked(t, a, b)
	send(t, caller, frame{Kind: "call.open", CallID: "u1", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	send(t, instance, frame{Kind: "call.result", CallID: "u1", Payload: json.RawMessage(`1`)})
	if got := receive(t, caller); got.Kind != "call.result" {
		t.Fatalf("after relink: %s", got.raw)
	}
}

func readyz(t *testing.T, r *Router) (int, string) {
	t.Helper()
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/readyz", r.Ready().Port))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func TestClusterStoreOutageDegrades(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 2)
	a, b := nodes[0], nodes[1]
	instance := registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	caller := client(t, a, "")

	store.SetAvailable(false)
	eventually(t, func() bool { return a.Snapshot().Cluster.Store == "unavailable" })
	if status, body := readyz(t, a); status != http.StatusOK || !strings.Contains(body, `"cluster_store":"unavailable"`) {
		t.Fatalf("readyz during outage: %d %s", status, body)
	}
	// Registering needs the store: a retryable refusal.
	conn := dial(t, a, "")
	hello(t, conn, "server", "s2")
	send(t, conn, sessionRegistration("s2"))
	if code, reason := closeStatus(t, conn); code != StatusAuthUnavailable || reason != "cluster_store_unavailable" {
		t.Fatalf("registration during outage: %d %q", code, reason)
	}
	// Calls keep flowing on what is cached.
	send(t, caller, frame{Kind: "call.open", CallID: "u1", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	send(t, instance, frame{Kind: "call.result", CallID: "u1", Payload: json.RawMessage(`1`)})
	if got := receive(t, caller); got.Kind != "call.result" {
		t.Fatalf("call during outage: %s", got.raw)
	}
	metrics := httptestMetrics(t, a)
	if !strings.Contains(metrics, "meshcall_router_cluster_store_up 0") {
		t.Fatalf("metrics during outage:\n%s", metrics)
	}

	store.SetAvailable(true)
	eventually(t, func() bool { return a.Snapshot().Cluster.Store == "up" })
	registerSession(t, a, "s2")
	sees(t, b, "s2", true)
}

func httptestMetrics(t *testing.T, r *Router) string {
	t.Helper()
	var b strings.Builder
	r.writeMetrics(&b)
	return b.String()
}

func TestClusterNodeRejoinsAfterLosingItsLease(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 2)
	a, b := nodes[0], nodes[1]
	instance := registerSession(t, b, "s1")
	sees(t, a, "s1", true)
	// A slow node: its lease expires while it is alive and its instance
	// still connected. It rejoins and writes the instance back.
	store.ExpireLease(b.cluster.lease.Load())
	sees(t, a, "s1", false)
	sees(t, a, "s1", true)
	waitLinked(t, a, b)
	caller := client(t, a, "")
	send(t, caller, frame{Kind: "call.open", CallID: "u1", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)

	// If another node took the id meanwhile, the stale connection is closed.
	store.SetAvailable(false) // hold b off while a takes over s1
	time.Sleep(50 * time.Millisecond)
	a.mu.Lock()
	lease := b.cluster.lease.Load()
	a.mu.Unlock()
	store.SetAvailable(true)
	store.ExpireLease(lease)
	sees(t, a, "s1", false)
	if _, err := store.Create(context.Background(), a.cluster.instanceKey("s1"), mustJSON(directoryEntry{Node: "n0", Services: sessionRegistration("s1").Services}), a.cluster.lease.Load()); err != nil {
		t.Fatal(err)
	}
	closeStatus(t, instance) // fenced on b
}

func mustJSON(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

func TestClusterLinksNeedTheClusterKey(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 1)
	config := clusterConfig(store, "intruder")
	config.Cluster.Key = []byte("a-different-key-of-enough-length")
	intruder, err := Start(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(intruder.Close)
	eventually(t, func() bool { return len(nodes[0].Snapshot().Cluster.Nodes) == 1 })
	time.Sleep(300 * time.Millisecond)
	if nodes[0].Snapshot().Cluster.Nodes[0].Connected || intruder.Snapshot().Cluster.Nodes[0].Connected {
		t.Fatal("a node without the cluster key was linked")
	}
}

func TestClusterConfigValidation(t *testing.T) {
	store := NewMemoryStore()
	startNodes(t, store, 1)
	if _, err := Start(clusterConfig(store, "n0")); err == nil || !strings.Contains(err.Error(), "node id") {
		t.Fatalf("duplicate node id: %v", err)
	}
	config := clusterConfig(store, "u")
	config.UnixPath = "/tmp/meshcall-cluster-test.sock"
	if _, err := Start(config); err == nil {
		t.Fatal("a Unix-socket Router joined a cluster")
	}
	config = clusterConfig(store, "k")
	config.Cluster.Key = []byte("short")
	if _, err := Start(config); err == nil {
		t.Fatal("short cluster key accepted")
	}
	config = clusterConfig(store, "w")
	config.Cluster.Listen = "0.0.0.0:0"
	if _, err := Start(config); err == nil || !strings.Contains(err.Error(), "advertise") {
		t.Fatalf("unspecified listen without advertise: %v", err)
	}
}

// With MESHCALL_ETCD_ENDPOINTS set (CI runs an etcd container), the cluster
// tests' core runs against a real etcd.
func TestClusterOnEtcd(t *testing.T) {
	endpoints := os.Getenv("MESHCALL_ETCD_ENDPOINTS")
	if endpoints == "" {
		t.Skip("MESHCALL_ETCD_ENDPOINTS not set")
	}
	store, err := NewEtcdStore(EtcdConfig{Endpoints: strings.Split(endpoints, ",")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	name := "test-" + randomHex(4)
	start := func(id string) *Router {
		config := clusterConfig(store, id)
		config.Cluster.Name = name
		config.Cluster.LeaseTTL = 2 * time.Second
		r, err := Start(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	a, b := start("n0"), start("n1")
	waitLinkedFor(t, 10*time.Second, a, b)
	instance := registerSession(t, b, "s1")
	eventuallyFor(t, 10*time.Second, func() bool { return slices.Contains(a.Snapshot().Instances[sessionService], "s1") })
	caller := client(t, a, "")
	send(t, caller, frame{Kind: "call.open", CallID: "u1", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	receive(t, instance)
	send(t, instance, frame{Kind: "call.result", CallID: "u1", Payload: json.RawMessage(`1`)})
	if got := receive(t, caller); got.Kind != "call.result" {
		t.Fatalf("result: %s", got.raw)
	}
	// Stage 2: temporary token & tunnel round-trip against etcd.
	etcdTokenAndTunnelCheck(t, store)
	// Stage 3: untargeted cross-node balancing & idempotency dedup against etcd.
	etcdUntargetedAndDedupCheck(t, store)
	// Stage 4: Endpoints/list replication against etcd.
	etcdEndpointsCheck(t, store)
	// Crash b: its lease expires in etcd and a sees its instance go offline.
	if err := b.cluster.config.Store.KeepAlive(context.Background(), b.cluster.lease.Load()); err != nil {
		t.Fatal(err)
	}
	b.cluster.lease.Store(0) // Close then has nothing to revoke
	b.Close()
	eventuallyFor(t, 10*time.Second, func() bool { return !slices.Contains(a.Snapshot().Instances[sessionService], "s1") })
	send(t, caller, frame{Kind: "call.open", CallID: "u2", Service: sessionService, Method: "get", InstanceID: "s1", Payload: json.RawMessage(`{}`)})
	expectError(t, receive(t, caller), "unavailable", "instance_offline", true)
}

func eventuallyFor(t *testing.T, limit time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func waitLinkedFor(t *testing.T, limit time.Duration, nodes ...*Router) {
	t.Helper()
	eventuallyFor(t, limit, func() bool {
		for _, r := range nodes {
			status := r.Snapshot().Cluster
			if status.Store != "up" || len(status.Nodes) != len(nodes)-1 || slices.ContainsFunc(status.Nodes, func(n ClusterNodeState) bool { return !n.Connected }) {
				return false
			}
		}
		return true
	})
}
