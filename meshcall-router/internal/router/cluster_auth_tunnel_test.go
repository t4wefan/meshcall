package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func clusterAuth(t *testing.T) (*Auth, string) {
	t.Helper()
	hash, err := HashPassword("test-only-password")
	if err != nil {
		t.Fatal(err)
	}
	authJSON, _ := json.Marshal(map[string]any{
		"users": []map[string]any{{
			"username":      "issuer",
			"password_hash": hash,
			"roles":         []string{"client", "server"},
			"register":      []string{"*"},
			"call":          []string{"*"},
		}},
	})
	auth, err := ParseAuth(authJSON)
	if err != nil {
		t.Fatal(err)
	}
	return auth, basicHeader("issuer", "test-only-password")
}

func startAuthNodes(t *testing.T, store ClusterStore, n int, grace time.Duration) ([]*Router, string) {
	t.Helper()
	nodes := make([]*Router, n)
	var header string
	for i := range n {
		auth, h := clusterAuth(t)
		header = h
		cfg := clusterConfig(store, fmt.Sprint("n", i))
		cfg.Auth = auth
		cfg.Cluster.StoreGrace = grace
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		nodes[i] = r
	}
	waitLinked(t, nodes...)
	return nodes, header
}

func authRPC(t *testing.T, conn *websocket.Conn, callID, method string, payload any) frame {
	t.Helper()
	data, _ := json.Marshal(payload)
	send(t, conn, frame{Kind: "call.open", CallID: callID, Service: AuthService, Method: method, Payload: data})
	return receive(t, conn)
}

func waitHTTPStatus(t *testing.T, url, authHeader string, want int) {
	t.Helper()
	eventuallyFor(t, 5*time.Second, func() bool {
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
		req.Header.Set("Authorization", authHeader)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == want
	})
}

func waitTokenListed(t *testing.T, r *Router, adminAuth, tokenID string, want bool) {
	t.Helper()
	issuer := clientConn(t, r, adminAuth)
	defer func() { _ = issuer.CloseNow() }()
	eventuallyFor(t, 5*time.Second, func() bool {
		res := authRPC(t, issuer, "list-"+randomHex(4), "list_tokens", map[string]any{})
		return strings.Contains(string(res.Payload), tokenID) == want
	})
}

func TestClusterTemporaryTokensAcrossNodes(t *testing.T) {
	store := NewMemoryStore()
	nodes, adminAuth := startAuthNodes(t, store, 3, time.Minute)
	a, b, c := nodes[0], nodes[1], nodes[2]

	// Host instance registers on node c.
	worker := dial(t, c, adminAuth)
	hello(t, worker, "server", "box-1")
	send(t, worker, frame{Kind: "server.register", InstanceID: "box-1", Services: []service{{
		Name:     testService,
		Targeted: true,
		Methods: []method{
			{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}},
			{Name: "download", Stream: "server_stream", Balance: balance{Kind: "round_robin"}},
		},
	}}})
	if got := receive(t, worker); got.Kind != "server.register.ack" {
		t.Fatalf("register: %+v", got)
	}
	eventually(t, func() bool { return len(b.Snapshot().Instances[testService]) == 1 })

	// Issue temporary token on node a.
	issuerA := clientConn(t, a, adminAuth)
	issued := authRPC(t, issuerA, "issue-1", "issue_token", IssueTokenRequest{
		TTLSeconds: 60,
		Principal:  "user:alice",
		Scopes:     []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	if issued.Error != nil {
		t.Fatalf("issue_token: %+v", issued.Error)
	}
	var tok IssueTokenResult
	if err := json.Unmarshal(issued.Payload, &tok); err != nil || !strings.HasPrefix(tok.Token, tokenPrefix) {
		t.Fatalf("issue_token payload: %s", issued.Payload)
	}
	tokenHeader := "Bearer " + tok.Token

	// Token replicates to b and authorizes both WS and HTTP there.
	var tokClient *websocket.Conn
	eventually(t, func() bool {
		conn, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", b.Ready().Port), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {tokenHeader}},
		})
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			return false
		}
		tokClient = conn
		return true
	})
	t.Cleanup(func() { _ = tokClient.CloseNow() })
	hello(t, tokClient, "client", "tok-peer")

	// Cross-node call from b -> c stamps meshcall-token-principal and enforces scope.
	openCall(t, tokClient, "c1", testService, "echo", `{"msg":"hi"}`, map[string]any{"instance_id": "box-1"})
	routed := receive(t, worker)
	var meta map[string]string
	_ = json.Unmarshal(routed.Metadata, &meta)
	if meta[tokenPrincipalKey] != "user:alice" {
		t.Fatalf("forwarded token principal metadata = %+v, raw=%s", meta, routed.raw)
	}
	send(t, worker, frame{Kind: "call.result", CallID: "c1", Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, tokClient); got.Kind != "call.result" {
		t.Fatalf("token ws call result: %+v", got)
	}
	if denied := call(t, tokClient, "deny-dl", testService, "download", `{}`, map[string]any{"instance_id": "box-1"}); denied.Error == nil || denied.Error.Code != "permission_denied" {
		t.Fatalf("out-of-scope method: %+v", denied)
	}

	// HTTP call on b targeting worker on c.
	req, _ := http.NewRequest(http.MethodPost, httpURL(b, "/v1/call/"+testService+"/echo"), strings.NewReader(`{"via":"http"}`))
	req.Header.Set("Authorization", tokenHeader)
	req.Header.Set("MeshCall-Instance", "box-1")
	httpDone := make(chan *http.Response, 1)
	go func() {
		resp, _ := http.DefaultClient.Do(req)
		httpDone <- resp
	}()
	httpRouted := receive(t, worker)
	send(t, worker, frame{Kind: "call.result", CallID: httpRouted.CallID, Payload: json.RawMessage(`{"http":true}`)})
	resp := <-httpDone
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("http token call: %+v", resp)
	}
	resp.Body.Close()

	// Renew on b and verify list on c.
	issuerB := clientConn(t, b, adminAuth)
	renewed := authRPC(t, issuerB, "renew-1", "renew_token", map[string]any{"token_id": tok.TokenID, "ttl_seconds": 120})
	if renewed.Error != nil {
		t.Fatalf("renew_token: %+v", renewed.Error)
	}
	issuerC := clientConn(t, c, adminAuth)
	listed := authRPC(t, issuerC, "list-1", "list_tokens", map[string]any{})
	if !strings.Contains(string(listed.Payload), tok.TokenID) {
		t.Fatalf("list_tokens on c missing %s: %s", tok.TokenID, listed.Payload)
	}

	// Revoke on c -> live WS connection on b closes with 4401 token_revoked, new dial on a fails with 401.
	revoked := authRPC(t, issuerC, "rev-1", "revoke_token", map[string]any{"token_id": tok.TokenID})
	if revoked.Error != nil || !strings.Contains(string(revoked.Payload), `"revoked":true`) {
		t.Fatalf("revoke_token: %+v", revoked)
	}
	if code, reason := closeStatus(t, tokClient); code != StatusUnauthenticated || reason != "token_revoked" {
		t.Fatalf("revoked live token peer closed with %d %q, want 4401 token_revoked", code, reason)
	}
	waitHTTPStatus(t, httpURL(a, "/v1/call/"+testService+"/echo"), tokenHeader, http.StatusUnauthorized)
}

func TestClusterTunnelsAndFailoverAcrossNodes(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 3)
	a, b, c := nodes[0], nodes[1], nodes[2]

	// Box registers on b with tunnel capability; a & c learn of it.
	hostB, framesB := tunnelHost(t, b, "box-a", "", true)
	eventually(t, func() bool {
		return len(a.Snapshot().Instances[testService]) == 1 && len(c.Snapshot().Instances[testService]) == 1
	})

	// Issuer opens tunnel on a -> offer forwarded to b -> accepted -> credential returned to a.
	issuerA := clientConn(t, a, "")
	req := `{"instance_id":"box-a","principal":"user:bob","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`
	offer, openRes := openTunnelVia(t, issuerA, hostB, framesB, req, true)
	if !strings.Contains(string(offer.Payload), `"principal":"user:bob"`) {
		t.Fatalf("offer payload: %s", offer.Payload)
	}
	var opened openedTunnel
	if err := json.Unmarshal(openRes.Payload, &opened); err != nil || !strings.HasPrefix(opened.Credential, tunnelPrefix) {
		t.Fatalf("opened tunnel: %+v", openRes)
	}

	// Tunnel client connects on c.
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
	hello(t, tunClient, "client", "tun-client")

	// Scoped Registry/list on c sees only test.v1.Echo/echo on box-a.
	list := call(t, tunClient, "reg-1", RegistryService, "list", `{}`, nil)
	if !strings.Contains(string(list.Payload), `"box-a"`) || strings.Contains(string(list.Payload), otherService) || strings.Contains(string(list.Payload), `"download"`) {
		t.Fatalf("tunnel registry view on c: %s", list.Payload)
	}

	// Call on c forwards through b to hostB with tunnel metadata.
	openCall(t, tunClient, "tc-1", testService, "echo", `{"n":1}`, nil)
	routed := next(t, framesB)
	var meta map[string]string
	_ = json.Unmarshal(routed.Metadata, &meta)
	if routed.InstanceID != "box-a" || meta[tunnelIDKey] != opened.TunnelID || meta[tunnelPrincipalKey] != "user:bob" {
		t.Fatalf("routed tunnel call on b: %s", routed.raw)
	}
	send(t, hostB, frame{Kind: "call.result", CallID: "tc-1", Payload: json.RawMessage(`{"n":1}`)})
	if got := receive(t, tunClient); got.Kind != "call.result" {
		t.Fatalf("tunnel result on c: %+v", got)
	}

	// Failover: hostB leaves b, tunnel goes offline everywhere, box-a reconnects on a -> resumed re-offer.
	_ = hostB.Close(websocket.StatusNormalClosure, "move")
	eventually(t, func() bool {
		tuns := c.Snapshot().Tunnels
		return len(tuns) == 1 && !tuns[0].Online
	})
	if offline := call(t, tunClient, "tc-off", testService, "echo", `{}`, nil); offline.Error == nil || offline.Error.Code != "unavailable" || errorReason(offline) != "instance_offline" {
		t.Fatalf("call while host offline: %+v", offline)
	}

	hostA, framesA := tunnelHost(t, a, "box-a", "", true)
	reoffer := next(t, framesA)
	if reoffer.Kind != "call.open" || reoffer.Service != TunnelHostService || reoffer.Method != "offer" || !strings.Contains(string(reoffer.Payload), `"resumed":true`) {
		t.Fatalf("failover re-offer on a: %+v %s", reoffer, reoffer.Payload)
	}
	send(t, hostA, frame{Kind: "call.result", CallID: reoffer.CallID, Payload: json.RawMessage(`{"accept":true}`)})
	eventually(t, func() bool {
		tuns := c.Snapshot().Tunnels
		return len(tuns) == 1 && tuns[0].Online
	})

	// Tunnel client on c now reaches hostA on a!
	openCall(t, tunClient, "tc-2", testService, "echo", `{"n":2}`, nil)
	routedA := next(t, framesA)
	if routedA.CallID != "tc-2" || routedA.InstanceID != "box-a" {
		t.Fatalf("failover routed call on a: %+v", routedA)
	}
	send(t, hostA, frame{Kind: "call.result", CallID: "tc-2", Payload: json.RawMessage(`{"n":2}`)})
	if got := receive(t, tunClient); got.Kind != "call.result" {
		t.Fatalf("failover result on c: %+v", got)
	}

	// Issuer revokes on b -> client on c gets 4401 tunnel_revoked and hostA gets TunnelHost/closed.
	issuerB := clientConn(t, b, "")
	rev := call(t, issuerB, "rev-t", TunnelService, "revoke", `{"tunnel_id":"`+opened.TunnelID+`"}`, nil)
	if string(rev.Payload) != `{"revoked":true}` {
		t.Fatalf("tunnel revoke on b: %+v", rev)
	}
	if code, reason := closeStatus(t, tunClient); code != StatusUnauthenticated || reason != "tunnel_revoked" {
		t.Fatalf("revoked tunnel client closed with %d %q, want 4401 tunnel_revoked", code, reason)
	}
	closedNotice := next(t, framesA)
	if closedNotice.Kind != "call.open" || closedNotice.Service != TunnelHostService || closedNotice.Method != "closed" {
		t.Fatalf("host closed notice on a: %+v", closedNotice)
	}
}

func TestClusterE2ETunnelAcrossNodes(t *testing.T) {
	store := NewMemoryStore()
	nodes := startNodes(t, store, 3)
	a, b, c := nodes[0], nodes[1], nodes[2]

	hostB, framesB := tunnelHost(t, b, "box-a", "", true)
	eventually(t, func() bool {
		return len(a.Snapshot().Instances[testService]) == 1 && len(c.Snapshot().Instances[testService]) == 1
	})

	issuerA := clientConn(t, a, "")
	const e2eKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	offer, openRes := openTunnelVia(t, issuerA, hostB, framesB, `{"instance_id":"box-a","principal":"user:e2e","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}],"e2e_key":"`+e2eKey+`"}`, true)
	var opened openedTunnel
	if err := json.Unmarshal(openRes.Payload, &opened); err != nil || !strings.HasPrefix(opened.Credential, "mtun_e2e.") {
		t.Fatalf("opened e2e tunnel: %s", openRes.Payload)
	}
	digest := sha256.Sum256([]byte(opened.Credential))
	if !strings.Contains(string(offer.Payload), hex.EncodeToString(digest[:])) {
		t.Fatalf("offer missing credential_digest: %s", offer.Payload)
	}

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
	hello(t, tunClient, "client", "e2e-client")

	// Plain call refused on c.
	if got := call(t, tunClient, "plain-1", testService, "echo", `{"x":1}`, nil); errorReason(got) != "tunnel_e2e_required" {
		t.Fatalf("plain call on e2e tunnel: %+v", got)
	}

	// TunnelHost/handshake routes cross-node c -> b.
	openCall(t, tunClient, "hs-1", TunnelHostService, "handshake", `{"message":"m1"}`, nil)
	hs := next(t, framesB)
	if hs.Service != TunnelHostService || hs.Method != "handshake" || !strings.Contains(string(hs.Metadata), opened.TunnelID) {
		t.Fatalf("handshake on b: %s", hs.raw)
	}
	send(t, hostB, frame{Kind: "call.result", CallID: "hs-1", Payload: json.RawMessage(`{"message":"m2"}`)})
	if got := receive(t, tunClient); got.Kind != "call.result" {
		t.Fatalf("handshake response: %+v", got)
	}

	// Sealed call passes untouched c -> b -> c.
	openCall(t, tunClient, "seal-1", testService, "echo", `null`, map[string]any{"e2e_session": "sess1", "sealed": "c2VhbGVk"})
	sealed := next(t, framesB)
	if sealed.Sealed != "c2VhbGVk" || sealed.E2ESession != "sess1" {
		t.Fatalf("sealed forward: %s", sealed.raw)
	}
	send(t, hostB, frame{Kind: "call.result", CallID: "seal-1", Payload: json.RawMessage(`null`), Sealed: "cmVzdWx0"})
	if got := receive(t, tunClient); got.Kind != "call.result" || got.Sealed != "cmVzdWx0" {
		t.Fatalf("sealed return: %+v", got)
	}
}

func TestClusterStoreOutageGraceForAuthAndTunnels(t *testing.T) {
	store := NewMemoryStore()
	const grace = 450 * time.Millisecond
	nodes, adminAuth := startAuthNodes(t, store, 2, grace)
	a, b := nodes[0], nodes[1]

	// Register tunnel host on b.
	hostB, framesB := tunnelHost(t, b, "box-a", adminAuth, true)
	eventually(t, func() bool { return len(a.Snapshot().Instances[testService]) == 1 })

	// Issue token and open tunnel on a, wait for replication to b.
	issuerA := clientConn(t, a, adminAuth)
	tokRes := authRPC(t, issuerA, "tok-1", "issue_token", IssueTokenRequest{
		TTLSeconds: 60,
		Scopes:     []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	var tok IssueTokenResult
	_ = json.Unmarshal(tokRes.Payload, &tok)
	opened := mustOpen(t, issuerA, hostB, framesB, `{"instance_id":"box-a","principal":"user:g","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)

	waitTokenListed(t, b, adminAuth, tok.TokenID, true)
	eventually(t, func() bool {
		return len(b.Snapshot().Tunnels) == 1
	})

	// Keep a live token connection on b before outage.
	liveTok := clientConn(t, b, "Bearer "+tok.Token)

	// Outage starts.
	store.SetAvailable(false)
	eventually(t, func() bool {
		return a.Snapshot().Cluster.Store == "unavailable" && b.Snapshot().Cluster.Store == "unavailable"
	})

	// Within grace: cached token & tunnel still admit new connections on b.
	graceTok := clientConn(t, b, "Bearer "+tok.Token)
	graceTun := clientConn(t, b, "Bearer "+opened.Credential)
	_ = graceTok.CloseNow()
	_ = graceTun.CloseNow()

	// Writes to store during outage fail with retryable cluster_store_unavailable.
	failTok := authRPC(t, issuerA, "tok-fail", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: []Scope{{Service: testService, Methods: []string{"echo"}}}})
	if failTok.Error == nil || failTok.Error.Code != "unavailable" || errorReason(failTok) != "cluster_store_unavailable" || !failTok.Error.Retryable {
		t.Fatalf("issue_token during outage: %+v", failTok)
	}
	failTun := call(t, issuerA, "tun-fail", TunnelService, "open", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`, nil)
	if failTun.Error == nil || failTun.Error.Code != "unavailable" || errorReason(failTun) != "cluster_store_unavailable" || !failTun.Error.Retryable {
		t.Fatalf("TunnelService/open during outage: %+v", failTun)
	}

	// Wait past StoreGrace: new temp token & tunnel handshakes fail with 503 / 4503,
	// while static Basic auth and existing live connections keep working.
	waitHTTPStatus(t, httpURL(b, "/v1/call/"+testService+"/echo"), "Bearer "+tok.Token, http.StatusServiceUnavailable)
	waitHTTPStatus(t, httpURL(b, "/v1/call/"+testService+"/echo"), "Bearer "+opened.Credential, http.StatusServiceUnavailable)

	// Static Basic auth still admits connections.
	staticConn := clientConn(t, b, adminAuth)
	_ = staticConn.CloseNow()

	// Live token connection established before grace expired still sends calls.
	openCall(t, liveTok, "live-1", testService, "echo", `{"live":true}`, map[string]any{"instance_id": "box-a"})
	routed := next(t, framesB)
	send(t, hostB, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"live":true}`)})
	if got := receive(t, liveTok); got.Kind != "call.result" {
		t.Fatalf("live token call after grace expiry: %+v", got)
	}

	// Store recovers: token & tunnel connections succeed again.
	store.SetAvailable(true)
	eventually(t, func() bool { return b.Snapshot().Cluster.Store == "up" })
	recovered := clientConn(t, b, "Bearer "+opened.Credential)
	_ = recovered.CloseNow()
}

func etcdTokenAndTunnelCheck(t *testing.T, store ClusterStore) {
	t.Helper()
	name := "test-auth-" + randomHex(4)
	var adminAuth string
	start := func(id string) *Router {
		auth, h := clusterAuth(t)
		adminAuth = h
		cfg := clusterConfig(store, id)
		cfg.Auth = auth
		cfg.Cluster.Name = name
		cfg.Cluster.LeaseTTL = 2 * time.Second
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	n0, n1 := start("e0"), start("e1")
	waitLinkedFor(t, 10*time.Second, n0, n1)

	host, frames := tunnelHost(t, n1, "box-e", adminAuth, true)
	eventuallyFor(t, 10*time.Second, func() bool { return len(n0.Snapshot().Instances[testService]) == 1 })

	issuer := clientConn(t, n0, adminAuth)
	tokRes := authRPC(t, issuer, "e-tok", "issue_token", IssueTokenRequest{
		TTLSeconds: 60, Scopes: []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	var tok IssueTokenResult
	if err := json.Unmarshal(tokRes.Payload, &tok); err != nil || tok.TokenID == "" {
		t.Fatalf("etcd issue_token: %+v", tokRes)
	}
	waitTokenListed(t, n1, adminAuth, tok.TokenID, true)
	revoker := clientConn(t, n1, adminAuth)
	if rev := authRPC(t, revoker, "e-rev", "revoke_token", map[string]any{"token_id": tok.TokenID}); rev.Error != nil {
		t.Fatalf("etcd revoke_token: %+v", rev.Error)
	}
	waitTokenListed(t, n0, adminAuth, tok.TokenID, false)

	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-e","principal":"user:etcd","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)
	eventuallyFor(t, 10*time.Second, func() bool { return len(n1.Snapshot().Tunnels) == 1 })
	tunClient := clientConn(t, n1, "Bearer "+opened.Credential)
	if rev := call(t, issuer, "e-tun-rev", TunnelService, "revoke", `{"tunnel_id":"`+opened.TunnelID+`"}`, nil); rev.Error != nil {
		t.Fatalf("etcd tunnel revoke: %+v", rev.Error)
	}
	if code, reason := closeStatus(t, tunClient); code != StatusUnauthenticated || reason != "tunnel_revoked" {
		t.Fatalf("etcd revoked tunnel closed with %d %q", code, reason)
	}
}

func TestClusterTunnelIntersectScopesAndDescribeInstance(t *testing.T) {
	store := NewMemoryStore()
	hash, err := HashPassword("test-only-password")
	if err != nil {
		t.Fatal(err)
	}
	authJSON, _ := json.Marshal(map[string]any{
		"users": []map[string]any{
			{
				"username": "issuer", "password_hash": hash, "roles": []string{"client", "server"},
				"register": []string{"*"}, "call": []string{"*"},
			},
			{
				"username": "limited", "password_hash": hash, "roles": []string{"client"},
				"call": []string{TunnelService + "/*", RegistryService + "/*", testService + "/echo"},
			},
		},
	})
	startNode := func(id string) *Router {
		auth, err := ParseAuth(authJSON)
		if err != nil {
			t.Fatal(err)
		}
		cfg := clusterConfig(store, id)
		cfg.Auth = auth
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	a, b, c := startNode("n0"), startNode("n1"), startNode("n2")
	waitLinked(t, a, b, c)
	adminAuth := basicHeader("issuer", "test-only-password")
	limitedAuth := basicHeader("limited", "test-only-password")

	// Register a partial instance on node b: only testService/echo (no download, no otherService).
	hostB := dial(t, b, adminAuth)
	send(t, hostB, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "box-partial", InstanceID: "box-partial", Capabilities: []string{TunnelCapability}})
	if got := receive(t, hostB); got.Kind != "hello.ack" {
		t.Fatalf("hello hostB: %+v", got)
	}
	send(t, hostB, frame{Kind: "server.register", InstanceID: "box-partial", Services: []service{
		{Name: testService, Targeted: true, Methods: []method{
			{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}},
		}},
	}})
	if got := receive(t, hostB); got.Kind != "server.register.ack" {
		t.Fatalf("register hostB: %+v", got)
	}
	framesB := pump(t, hostB)
	eventually(t, func() bool {
		return len(a.Snapshot().Instances[testService]) == 1 && len(c.Snapshot().Instances[testService]) == 1
	})

	// Issuer opens a tunnel on node a (remote target on b) with intersect_scopes: true.
	issuerA := clientConn(t, a, adminAuth)
	offer, openRes := openTunnelVia(t, issuerA, hostB, framesB, `{
		"instance_id":"box-partial","principal":"user:remote","ttl_seconds":60,"intersect_scopes":true,
		"scopes":[
			{"service":"test.v1.Echo","methods":["echo","download"]},
			{"service":"test.v1.Other","methods":["*"]}
		]
	}`, true)
	if openRes.Kind != "call.result" {
		t.Fatalf("cluster intersect open: %+v", openRes.Error)
	}
	var offered struct {
		Scopes []TunnelScope `json:"scopes"`
	}
	var opened openedTunnel
	_ = json.Unmarshal(offer.Payload, &offered)
	_ = json.Unmarshal(openRes.Payload, &opened)
	wantScopes := []TunnelScope{{Service: testService, Methods: []string{"echo"}}}
	if fmt.Sprint(offered.Scopes) != fmt.Sprint(wantScopes) || fmt.Sprint(opened.Scopes) != fmt.Sprint(wantScopes) {
		t.Fatalf("cluster intersect scopes: offer=%+v opened=%+v want=%+v", offered.Scopes, opened.Scopes, wantScopes)
	}

	// Empty intersection against remote target returns non-retryable unavailable/no_matching_scopes.
	emptyRes := call(t, issuerA, "empty-remote", TunnelService, "open", `{
		"instance_id":"box-partial","principal":"user:remote","ttl_seconds":60,"intersect_scopes":true,
		"scopes":[{"service":"test.v1.Other","methods":["*"]}]
	}`, nil)
	if emptyRes.Error == nil || emptyRes.Error.Code != "unavailable" || emptyRes.Error.Retryable || errorReason(emptyRes) != "no_matching_scopes" {
		t.Fatalf("cluster empty intersection: %+v", emptyRes.Error)
	}

	// Restricted issuer requesting unauthorized scope against remote target fails permission_denied.
	limitedA := clientConn(t, a, limitedAuth)
	deniedRes := call(t, limitedA, "perm-remote", TunnelService, "open", `{
		"instance_id":"box-partial","principal":"user:remote","ttl_seconds":60,"intersect_scopes":true,
		"scopes":[{"service":"test.v1.Echo","methods":["echo"]},{"service":"test.v1.Other","methods":["*"]}]
	}`, nil)
	if deniedRes.Error == nil || deniedRes.Error.Code != "permission_denied" {
		t.Fatalf("cluster unauthorized intersect: %+v", deniedRes)
	}

	// Replicated tunnel on node c enforces effectiveScopes and supports filtered list.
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
	hello(t, tunClient, "client", "tun-c")

	openCall(t, tunClient, "c-echo", testService, "echo", `{"n":1}`, nil)
	routed := next(t, framesB)
	send(t, hostB, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"n":1}`)})
	if got := receive(t, tunClient); got.Kind != "call.result" {
		t.Fatalf("cluster intersected tunnel call: %+v", got)
	}
	if denied := call(t, tunClient, "c-dl", testService, "download", `{}`, nil); denied.Error == nil || denied.Error.Code != "permission_denied" || errorReason(denied) != "tunnel_scope" {
		t.Fatalf("cluster intersected tunnel out-of-scope: %+v", denied)
	}

	issuerC := clientConn(t, c, adminAuth)
	listed := call(t, issuerC, "list-f", TunnelService, "list", `{"instance_id":"box-partial","principal":"user:remote"}`, nil)
	if !strings.Contains(string(listed.Payload), opened.TunnelID) {
		t.Fatalf("cluster filtered list match: %s", listed.Payload)
	}
	listedMiss := call(t, issuerC, "list-miss", TunnelService, "list", `{"instance_id":"box-other"}`, nil)
	if string(listedMiss.Payload) != `{"tunnels":[]}` {
		t.Fatalf("cluster filtered list miss: %s", listedMiss.Payload)
	}

	// Registry/describe_instance works across nodes with O(1) lookup and reports home node & capabilities.
	desc := call(t, issuerA, "desc-inst", RegistryService, "describe_instance", `{"instance_id":"box-partial"}`, nil)
	if desc.Error != nil {
		t.Fatalf("cluster describe_instance: %+v", desc.Error)
	}
	var detail RegistryInstanceDetail
	if err := json.Unmarshal(desc.Payload, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ID != "box-partial" || detail.Node != "n1" || len(detail.Capabilities) != 1 || detail.Capabilities[0] != TunnelCapability ||
		len(detail.Services) != 1 || detail.Services[0].Name != testService || len(detail.Services[0].Methods) != 1 || detail.Services[0].Methods[0].Name != "echo" {
		t.Fatalf("cluster describe_instance detail: %+v", detail)
	}
}
