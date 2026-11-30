package router

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func listEndpoints(t *testing.T, r *Router, auth, role string) EndpointsResponse {
	t.Helper()
	conn := dial(t, r, auth)
	if role == "server" {
		send(t, conn, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "srv-" + randomHex(4), InstanceID: "srv-" + randomHex(4)})
		_ = receive(t, conn)
		send(t, conn, frame{Kind: "server.register", InstanceID: "srv-" + randomHex(4), Services: []service{}})
		// Note: above used a mismatched instance_id only if not reusing; register properly when role == server.
	} else {
		hello(t, conn, "client", "cl-"+randomHex(4))
	}
	send(t, conn, frame{Kind: "call.open", CallID: "ep-" + randomHex(4), Service: EndpointsService, Method: "list", Payload: json.RawMessage(`{}`)})
	res := receive(t, conn)
	if res.Kind != "call.result" {
		t.Fatalf("Endpoints/list failed: %+v", res.Error)
	}
	var out EndpointsResponse
	if err := json.Unmarshal(res.Payload, &out); err != nil {
		t.Fatalf("decode EndpointsResponse: %v (%s)", err, res.Payload)
	}
	return out
}

func TestEndpointsStandaloneAndValidation(t *testing.T) {
	if _, err := Start(Config{PublicURLs: []string{"http://bad.example"}}); err == nil {
		t.Fatal("accepted http:// public URL")
	}
	if _, err := Start(Config{PublicURLs: []string{"unix:///tmp/r.sock"}}); err == nil {
		t.Fatal("accepted unix:// public URL")
	}
	if _, err := Start(Config{PublicURLs: []string{"ws://"}}); err == nil {
		t.Fatal("accepted hostless ws:// public URL")
	}

	empty := runningRouter(t, nil)
	gotEmpty := listEndpoints(t, empty, "", "client")
	if len(gotEmpty.Endpoints) != 0 || gotEmpty.RefreshAfterSeconds != 60 || gotEmpty.Stale {
		t.Fatalf("standalone without public URLs: %+v", gotEmpty)
	}

	withURLs, err := Start(Config{
		PublicURLs:       []string{"wss://edge.example:443/ws", "wss://edge.example:443/ws", " ws://127.0.0.1:8765 "},
		EndpointsRefresh: 15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(withURLs.Close)
	got := listEndpoints(t, withURLs, "", "client")
	if got.RefreshAfterSeconds != 15 || got.Stale || len(got.Endpoints) != 2 ||
		got.Endpoints[0].URL != "wss://edge.example:443/ws" || got.Endpoints[1].URL != "ws://127.0.0.1:8765" ||
		got.Endpoints[0].Node != "" {
		t.Fatalf("standalone with public URLs: %+v", got)
	}
}

func TestEndpointsClusterDiscoverySpreadAndOutage(t *testing.T) {
	store := NewMemoryStore()
	startEdge := func(id string, urls ...string) *Router {
		cfg := clusterConfig(store, id)
		cfg.PublicURLs = urls
		cfg.EndpointsRefresh = 20 * time.Second
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	a := startEdge("n0", "wss://edge0.example:8765")
	b := startEdge("n1", "wss://edge1.example:8765")
	c := startEdge("n2", "wss://edge2.example:8765")
	waitLinked(t, a, b, c)

	// Wait until all nodes see each other's publicURLs.
	eventually(t, func() bool {
		return len(listEndpoints(t, a, "", "client").Endpoints) == 3
	})

	// Answering node is always first; remaining edges are spread by rendezvous hashing
	// across distinct caller connection IDs.
	secondSeen := map[string]bool{}
	for range 24 {
		res := listEndpoints(t, a, "", "client")
		if len(res.Endpoints) != 3 || res.RefreshAfterSeconds != 20 || res.Stale {
			t.Fatalf("endpoints response: %+v", res)
		}
		if res.Endpoints[0].Node != "n0" || res.Endpoints[0].URL != "wss://edge0.example:8765" {
			t.Fatalf("first endpoint must be answering node n0, got %+v", res.Endpoints[0])
		}
		secondSeen[res.Endpoints[1].Node] = true
		if len(secondSeen) == 2 {
			break
		}
	}
	if !secondSeen["n1"] || !secondSeen["n2"] {
		t.Fatalf("rendezvous spread did not balance across n1 and n2: %+v", secondSeen)
	}

	// Outage: cached list stays available with stale=true; recovers when store is back.
	store.SetAvailable(false)
	eventually(t, func() bool { return a.Snapshot().Cluster.Store == "unavailable" })
	outageRes := listEndpoints(t, a, "", "client")
	if !outageRes.Stale || len(outageRes.Endpoints) != 3 {
		t.Fatalf("during store outage: %+v", outageRes)
	}
	store.SetAvailable(true)
	eventually(t, func() bool { return a.Snapshot().Cluster.Store == "up" })
	recoveredRes := listEndpoints(t, a, "", "client")
	if recoveredRes.Stale || len(recoveredRes.Endpoints) != 3 {
		t.Fatalf("after store recovery: %+v", recoveredRes)
	}

	// Losing c removes c from a and b's endpoints list.
	c.Close()
	eventually(t, func() bool {
		res := listEndpoints(t, a, "", "client")
		return len(res.Endpoints) == 2 && !strings.Contains(fmt.Sprint(res.Endpoints), "n2")
	})
}

func TestEndpointsCallableByServerTokenAndE2ETunnel(t *testing.T) {
	store := NewMemoryStore()
	hash, err := HashPassword("test-only-password")
	if err != nil {
		t.Fatal(err)
	}
	authJSON, _ := json.Marshal(map[string]any{
		"users": []map[string]any{
			{
				"username":      "srvonly",
				"password_hash": hash,
				"roles":         []string{"server"},
				"register":      []string{"*"},
				"call":          []string{},
			},
			{
				"username":      "admin",
				"password_hash": hash,
				"roles":         []string{"client", "server"},
				"register":      []string{"*"},
				"call":          []string{"*"},
			},
		},
	})
	auth, err := ParseAuth(authJSON)
	if err != nil {
		t.Fatal(err)
	}
	cfgA := clusterConfig(store, "n0")
	cfgA.Auth = auth
	cfgA.PublicURLs = []string{"ws://127.0.0.1:9000"}
	a, err := Start(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	adminAuth := basicHeader("admin", "test-only-password")
	srvAuth := basicHeader("srvonly", "test-only-password")

	// Server-only identity (call: []) can list endpoints.
	srv := dial(t, a, srvAuth)
	send(t, srv, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "s-only", InstanceID: "s-only"})
	_ = receive(t, srv)
	send(t, srv, frame{Kind: "server.register", InstanceID: "s-only", Services: []service{{Name: "test.v1.ServerOnly", Methods: []method{{Name: "ping", Stream: "unary", Balance: balance{Kind: "round_robin"}}}}}})
	if got := receive(t, srv); got.Kind != "server.register.ack" {
		t.Fatalf("server register: %+v", got)
	}
	send(t, srv, frame{Kind: "call.open", CallID: "s-ep", Service: EndpointsService, Method: "list", Payload: json.RawMessage(`{}`)})
	srvRes := receive(t, srv)
	if srvRes.Kind != "call.result" || !strings.Contains(string(srvRes.Payload), "ws://127.0.0.1:9000") {
		t.Fatalf("server-only Endpoints/list: %s", srvRes.raw)
	}

	// Unsealed E2E tunnel client can list endpoints too.
	host, frames := tunnelHost(t, a, "box-ep", adminAuth, true)
	issuer := clientConn(t, a, adminAuth)
	const e2eKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-ep","principal":"user:ep","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}],"e2e_key":"`+e2eKey+`"}`)
	tun := clientConn(t, a, "Bearer "+opened.Credential)
	res := call(t, tun, "t-ep", EndpointsService, "list", `{}`, nil)
	if res.Kind != "call.result" || !strings.Contains(string(res.Payload), "ws://127.0.0.1:9000") {
		t.Fatalf("E2E tunnel Endpoints/list: %s", res.raw)
	}
}

func etcdEndpointsCheck(t *testing.T, store ClusterStore) {
	t.Helper()
	name := "test-ep-" + randomHex(4)
	start := func(id, pub string) *Router {
		cfg := clusterConfig(store, id)
		cfg.Cluster.Name = name
		cfg.Cluster.LeaseTTL = 2 * time.Second
		cfg.PublicURLs = []string{pub}
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	n0, n1 := start("p0", "wss://p0.example:8765"), start("p1", "wss://p1.example:8765")
	waitLinkedFor(t, 10*time.Second, n0, n1)
	eventuallyFor(t, 10*time.Second, func() bool {
		return len(listEndpoints(t, n0, "", "client").Endpoints) == 2
	})
	res := listEndpoints(t, n0, "", "client")
	if res.Endpoints[0].Node != "p0" || res.Endpoints[1].Node != "p1" {
		t.Fatalf("etcd endpoints order: %+v", res.Endpoints)
	}
}
