package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func assertTokenHeapInvariants(t *testing.T, a *Auth) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.tokens) != len(a.tokenDigests) {
		t.Fatalf("tokens (%d) != tokenDigests (%d)", len(a.tokens), len(a.tokenDigests))
	}
	for i, u := range a.expiryHeap {
		if u.expiryPos != i+1 {
			t.Fatalf("expiryHeap[%d] has expiryPos=%d", i, u.expiryPos)
		}
		if a.tokens[u.tokenID] != u {
			t.Fatalf("expiryHeap[%d] (%s) not in tokens map", i, u.tokenID)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if u.expires.Before(a.expiryHeap[parent].expires) {
				t.Fatalf("expiryHeap order violated at %d", i)
			}
		}
	}
	for i, u := range a.clusterGCHeap {
		if u.gcPos != i+1 {
			t.Fatalf("clusterGCHeap[%d] has gcPos=%d", i, u.gcPos)
		}
		if a.tokens[u.tokenID] != u {
			t.Fatalf("clusterGCHeap[%d] (%s) not in tokens map", i, u.tokenID)
		}
		if !u.expiredIdle {
			t.Fatalf("clusterGCHeap[%d] (%s) has expiredIdle=false", i, u.tokenID)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if u.expires.Before(a.clusterGCHeap[parent].expires) {
				t.Fatalf("clusterGCHeap order violated at %d", i)
			}
		}
	}
	idleCount := 0
	for id, u := range a.tokens {
		if a.tokenDigests[u.tokenDigest] != id {
			t.Fatalf("tokenDigest mismatch for %s", id)
		}
		if u.expiryPos > 0 && (u.expiryPos > len(a.expiryHeap) || a.expiryHeap[u.expiryPos-1] != u) {
			t.Fatalf("token %s has stale expiryPos=%d", id, u.expiryPos)
		}
		if u.gcPos > 0 && (u.gcPos > len(a.clusterGCHeap) || a.clusterGCHeap[u.gcPos-1] != u) {
			t.Fatalf("token %s has stale gcPos=%d", id, u.gcPos)
		}
		if u.expiredIdle {
			idleCount++
		}
	}
	if idleCount != a.expiredIdle {
		t.Fatalf("expiredIdle counter = %d, actual = %d", a.expiredIdle, idleCount)
	}
}

func seedDummyToken(a *Auth, id string, expires time.Time, connections int) *User {
	digest := sha256.Sum256([]byte("secret-" + id))
	u := &User{
		Username:    "issuer",
		Roles:       []string{"client"},
		Call:        []string{testService + "/echo"},
		tokenID:     id,
		tokenDigest: digest,
		expires:     expires,
		connections: connections,
		kind:        identityToken,
	}
	a.upsertToken(u)
	return u
}

func TestStandaloneTokenCapacityAndExpirySemantics(t *testing.T) {
	auth, adminHeader := clusterAuth(t)
	r, err := Start(Config{Auth: auth, MaxTokens: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	worker := dial(t, r, adminHeader)
	registerPeer(t, worker, "w-cap")
	issuer := clientConn(t, r, adminHeader)

	scope := []Scope{{Service: testService, Methods: []string{"echo"}}}
	issue := func(callID string, ttl int) (IssueTokenResult, frame) {
		res := authRPC(t, issuer, callID, "issue_token", IssueTokenRequest{TTLSeconds: ttl, Scopes: scope})
		var tok IssueTokenResult
		if res.Error == nil {
			_ = json.Unmarshal(res.Payload, &tok)
		}
		return tok, res
	}

	// Fill capacity with two 1s tokens: tLive gets a live connection, tIdle stays idle.
	tLive, res1 := issue("i1", 1)
	if res1.Error != nil {
		t.Fatalf("i1: %+v", res1.Error)
	}
	tIdle, res2 := issue("i2", 1)
	if res2.Error != nil {
		t.Fatalf("i2: %+v", res2.Error)
	}
	// Capacity is now full (2/2).
	if _, full := issue("i-full-1", 60); full.Error == nil || full.Error.Code != "resource_exhausted" || errorReason(full) != "overloaded" {
		t.Fatalf("expected resource_exhausted at cap, got %+v", full)
	}

	liveConn := clientConn(t, r, "Bearer "+tLive.Token)
	t.Cleanup(func() { _ = liveConn.CloseNow() })

	// Wait for both tokens to expire.
	time.Sleep(1150 * time.Millisecond)

	// Expired tLive must keep routing calls on its established connection,
	// while rejecting new connections.
	openCall(t, liveConn, "c-after-exp", testService, "echo", `{}`, nil)
	routed := receive(t, worker)
	send(t, worker, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, liveConn); got.Kind != "call.result" {
		t.Fatalf("live connection failed after expiry: %+v", got)
	}
	waitHTTPStatus(t, httpURL(r, "/v1/call/"+testService+"/echo"), "Bearer "+tLive.Token, http.StatusUnauthorized)

	// tIdle is expired with connections == 0, so it MUST NOT block issuing t3.
	t3, res3 := issue("i3", 60)
	if res3.Error != nil {
		t.Fatalf("expected tIdle to be evicted on demand, got %+v", res3.Error)
	}
	// Capacity is now 2/2 again (expired tLive with connections == 1 + active t3).
	if _, full := issue("i-full-2", 60); full.Error == nil || full.Error.Code != "resource_exhausted" {
		t.Fatalf("expired token with live connection must still count toward cap, got %+v", full)
	}
	assertTokenHeapInvariants(t, auth)

	// Revoking expired tLive closes liveConn with 4401 token_revoked and frees its slot.
	rev := authRPC(t, issuer, "rev-live", "revoke_token", map[string]any{"token_id": tLive.TokenID})
	if rev.Error != nil || !strings.Contains(string(rev.Payload), `"revoked":true`) {
		t.Fatalf("revoke expired live token: %+v", rev)
	}
	if code, reason := closeStatus(t, liveConn); code != StatusUnauthenticated || reason != "token_revoked" {
		t.Fatalf("revoked live conn closed with %d %q, want 4401 token_revoked", code, reason)
	}
	if _, res4 := issue("i4", 60); res4.Error != nil {
		t.Fatalf("slot should be free after revoking tLive: %+v", res4.Error)
	}
	_ = tIdle
	_ = t3
	assertTokenHeapInvariants(t, auth)
}

func TestStandaloneExpiredTokenFreedImmediatelyOnDisconnect(t *testing.T) {
	auth, adminHeader := clusterAuth(t)
	r, err := Start(Config{Auth: auth, MaxTokens: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	issuer := clientConn(t, r, adminHeader)
	scope := []Scope{{Service: testService, Methods: []string{"echo"}}}

	res := authRPC(t, issuer, "i1", "issue_token", IssueTokenRequest{TTLSeconds: 1, Scopes: scope})
	if res.Error != nil {
		t.Fatalf("i1: %+v", res.Error)
	}
	var tok IssueTokenResult
	_ = json.Unmarshal(res.Payload, &tok)

	conn := clientConn(t, r, "Bearer "+tok.Token)
	time.Sleep(1150 * time.Millisecond)

	// Still occupied while connected.
	if full := authRPC(t, issuer, "i-full", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope}); full.Error == nil || full.Error.Code != "resource_exhausted" {
		t.Fatalf("expected full while expired token connected: %+v", full)
	}

	// Disconnect -> countConnection drops to 0 and immediately forgets the expired token.
	_ = conn.Close(websocket.StatusNormalClosure, "bye")
	eventually(t, func() bool {
		auth.mu.Lock()
		defer auth.mu.Unlock()
		return len(auth.tokens) == 0
	})

	if ok := authRPC(t, issuer, "i2", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope}); ok.Error != nil {
		t.Fatalf("expected slot free after disconnect: %+v", ok.Error)
	}
	assertTokenHeapInvariants(t, auth)
}

func TestTokenRenewUpdatesExpiryHeapPosition(t *testing.T) {
	auth, adminHeader := clusterAuth(t)
	r, err := Start(Config{Auth: auth, MaxTokens: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	issuer := clientConn(t, r, adminHeader)
	scope := []Scope{{Service: testService, Methods: []string{"echo"}}}

	res1 := authRPC(t, issuer, "i1", "issue_token", IssueTokenRequest{TTLSeconds: 1, Scopes: scope})
	res2 := authRPC(t, issuer, "i2", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope})
	if res1.Error != nil || res2.Error != nil {
		t.Fatalf("issue: %+v %+v", res1.Error, res2.Error)
	}
	var tok1 IssueTokenResult
	_ = json.Unmarshal(res1.Payload, &tok1)

	// Renew tok1 past tok2's expiry; heap order must update so tok1 is NOT evicted after 1s.
	ren := authRPC(t, issuer, "r1", "renew_token", map[string]any{"token_id": tok1.TokenID, "ttl_seconds": 120})
	if ren.Error != nil {
		t.Fatalf("renew: %+v", ren.Error)
	}
	assertTokenHeapInvariants(t, auth)

	time.Sleep(1150 * time.Millisecond)

	// Both tokens are still unexpired -> 3rd issue must fail with resource_exhausted.
	if full := authRPC(t, issuer, "i3", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope}); full.Error == nil || full.Error.Code != "resource_exhausted" {
		t.Fatalf("renewed token should not be evicted, got %+v", full)
	}
	// tok1 still admits new connections.
	c := clientConn(t, r, "Bearer "+tok1.Token)
	_ = c.CloseNow()
	assertTokenHeapInvariants(t, auth)
}

func TestReapExpiredBatchedDrainsWithoutDroppingLiveTokens(t *testing.T) {
	auth, _ := clusterAuth(t)
	auth.setTokenLimits(DefaultTokenMaxTTL, 10000)

	now := time.Now()
	past := now.Add(-time.Second)
	future := now.Add(time.Hour)

	var backdate []*User
	for i := range 3000 {
		u := seedDummyToken(auth, fmt.Sprintf("tok_exp_%d", i), future, 0)
		backdate = append(backdate, u)
	}
	for i := range 200 {
		seedDummyToken(auth, fmt.Sprintf("tok_live_%d", i), future, 0)
	}
	for i := range 10 {
		u := seedDummyToken(auth, fmt.Sprintf("tok_conn_%d", i), future, 1)
		backdate = append(backdate, u)
	}
	// Simulate passage of time past backdated tokens' expiry.
	auth.mu.Lock()
	for i, u := range backdate {
		u.expires = past.Add(-time.Duration(i) * time.Microsecond)
		auth.reindexTokenLocked(u, past.Add(-time.Hour)) // keep in expiryHeap, ordered earliest-first
	}
	auth.mu.Unlock()
	assertTokenHeapInvariants(t, auth)

	batches := 0
	for auth.reapExpired(now, 512) {
		batches++
		assertTokenHeapInvariants(t, auth)
	}
	if batches < 5 {
		t.Fatalf("expected batched reaping across multiple chunks, got %d full batches", batches)
	}
	assertTokenHeapInvariants(t, auth)

	auth.mu.Lock()
	gotTokens := len(auth.tokens)
	gotHeap := len(auth.expiryHeap)
	auth.mu.Unlock()
	if gotTokens != 210 || gotHeap != 200 {
		t.Fatalf("after reap: tokens=%d (want 210), expiryHeap=%d (want 200)", gotTokens, gotHeap)
	}
}

func TestClusterTokenCapacityExcludesExpiredIdleBeforeGC(t *testing.T) {
	store := NewMemoryStore()
	nodes := make([]*Router, 2)
	var adminHeader string
	for i := range 2 {
		auth, h := clusterAuth(t)
		adminHeader = h
		cfg := clusterConfig(store, fmt.Sprintf("c%d", i))
		cfg.Auth = auth
		cfg.MaxTokens = 2
		// Long LeaseTTL so gcGrace (10s) prevents cluster GC during this test.
		cfg.Cluster.LeaseTTL = 10 * time.Second
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		nodes[i] = r
	}
	waitLinked(t, nodes...)
	a, b := nodes[0], nodes[1]

	issuerA := clientConn(t, a, adminHeader)
	issuerB := clientConn(t, b, adminHeader)
	scope := []Scope{{Service: testService, Methods: []string{"echo"}}}

	// Fill cap (2/2) with 1s tokens on node A.
	r1 := authRPC(t, issuerA, "t1", "issue_token", IssueTokenRequest{TTLSeconds: 1, Scopes: scope})
	r2 := authRPC(t, issuerA, "t2", "issue_token", IssueTokenRequest{TTLSeconds: 1, Scopes: scope})
	if r1.Error != nil || r2.Error != nil {
		t.Fatalf("initial issues: %+v %+v", r1.Error, r2.Error)
	}
	var tok1, tok2 IssueTokenResult
	_ = json.Unmarshal(r1.Payload, &tok1)
	_ = json.Unmarshal(r2.Payload, &tok2)
	waitTokenListed(t, b, adminHeader, tok1.TokenID, true)
	waitTokenListed(t, b, adminHeader, tok2.TokenID, true)

	// At capacity while unexpired.
	if full := authRPC(t, issuerB, "t-full", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope}); full.Error == nil || full.Error.Code != "resource_exhausted" {
		t.Fatalf("expected resource_exhausted at cap on node B, got %+v", full)
	}

	// Wait past 1s expiry, still well before 10s gcGrace.
	time.Sleep(1150 * time.Millisecond)

	// Expired idle tokens still live in etcd awaiting GC, but MUST NOT block new issues!
	r3 := authRPC(t, issuerA, "t3", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope})
	r4 := authRPC(t, issuerB, "t4", "issue_token", IssueTokenRequest{TTLSeconds: 60, Scopes: scope})
	if r3.Error != nil || r4.Error != nil {
		t.Fatalf("expired idle cluster tokens should not block new issues: r3=%+v r4=%+v", r3.Error, r4.Error)
	}
	assertTokenHeapInvariants(t, a.config.Auth)
	assertTokenHeapInvariants(t, b.config.Auth)
}

func TestClusterGCDrainsLargeExpiredTokenBacklogAndRequeuesOnFailure(t *testing.T) {
	store := NewMemoryStore()
	nodes, _ := startAuthNodes(t, store, 2, time.Minute)
	a, b := nodes[0], nodes[1]

	// Seed 1,500 expired tokens (past LeaseTTL=1s gcGrace) and 30 active tokens directly into store.
	const expiredCount = 1500
	const activeCount = 30
	expiredAt := time.Now().Add(-10 * time.Second).UnixMilli()
	activeAt := time.Now().Add(time.Hour).UnixMilli()

	for i := range expiredCount {
		id := fmt.Sprintf("tok_gc_exp_%04d", i)
		digest := sha256.Sum256([]byte("secret-" + id))
		data, _ := json.Marshal(tokenEntry{
			TokenID:       id,
			Digest:        fmt.Sprintf("%x", digest),
			Issuer:        "issuer",
			Roles:         []string{"client"},
			Call:          []string{testService + "/echo"},
			ExpiresUnixMS: expiredAt - int64(i),
		})
		if err := store.Put(context.Background(), a.cluster.tokenKey(id), data); err != nil {
			t.Fatal(err)
		}
	}
	for i := range activeCount {
		id := fmt.Sprintf("tok_gc_act_%04d", i)
		digest := sha256.Sum256([]byte("secret-" + id))
		data, _ := json.Marshal(tokenEntry{
			TokenID:       id,
			Digest:        fmt.Sprintf("%x", digest),
			Issuer:        "issuer",
			Roles:         []string{"client"},
			Call:          []string{testService + "/echo"},
			ExpiresUnixMS: activeAt,
		})
		if err := store.Put(context.Background(), a.cluster.tokenKey(id), data); err != nil {
			t.Fatal(err)
		}
	}

	// Leader (n0) should drain all 1,500 expired tokens across multiple batches quickly,
	// leaving exactly the 30 active tokens in the store and in RAM on both nodes.
	eventuallyFor(t, 8*time.Second, func() bool {
		kvs, _, err := store.List(context.Background(), a.cluster.prefix+"tokens/")
		if err != nil || len(kvs) != activeCount {
			return false
		}
		a.config.Auth.mu.Lock()
		aCount := len(a.config.Auth.tokens)
		a.config.Auth.mu.Unlock()
		b.config.Auth.mu.Lock()
		bCount := len(b.config.Auth.tokens)
		b.config.Auth.mu.Unlock()
		return aCount == activeCount && bCount == activeCount
	})
	assertTokenHeapInvariants(t, a.config.Auth)
	assertTokenHeapInvariants(t, b.config.Auth)

	// Verify requeueClusterGCTokens preserves entries when DeleteKey fails during an outage.
	id := "tok_gc_outage_1"
	digest := sha256.Sum256([]byte("secret-" + id))
	data, _ := json.Marshal(tokenEntry{
		TokenID:       id,
		Digest:        fmt.Sprintf("%x", digest),
		Issuer:        "issuer",
		Roles:         []string{"client"},
		Call:          []string{testService + "/echo"},
		ExpiresUnixMS: time.Now().Add(-10 * time.Second).UnixMilli(),
	})
	if err := store.Put(context.Background(), a.cluster.tokenKey(id), data); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		a.config.Auth.mu.Lock()
		defer a.config.Auth.mu.Unlock()
		return a.config.Auth.tokens[id] != nil
	})
	store.SetAvailable(false)
	ids, _ := a.config.Auth.collectClusterGCTokens(time.Now(), a.cluster.config.LeaseTTL, 16)
	if len(ids) == 0 {
		t.Fatal("expected outage test token to be collected for GC")
	}
	if ok := a.cluster.deleteExpiredTokens(ids, time.Now()); ok {
		t.Fatal("deleteExpiredTokens unexpectedly succeeded while store unavailable")
	}
	assertTokenHeapInvariants(t, a.config.Auth)
	a.config.Auth.mu.Lock()
	requeued := a.config.Auth.tokens[id] != nil && a.config.Auth.tokens[id].gcPos > 0
	a.config.Auth.mu.Unlock()
	if !requeued {
		t.Fatal("failed GC token was not requeued into clusterGCHeap")
	}
	store.SetAvailable(true)
	eventuallyFor(t, 6*time.Second, func() bool {
		_, found, err := store.Get(context.Background(), a.cluster.tokenKey(id))
		return err == nil && !found
	})
}

func TestConfigurableMaxTunnelsAndMaxRoutes(t *testing.T) {
	if DefaultMaxTokens != 65536 || DefaultMaxTunnels != 65536 || DefaultMaxRoutes != 65536 {
		t.Fatalf("unexpected defaults: tokens=%d tunnels=%d routes=%d", DefaultMaxTokens, DefaultMaxTunnels, DefaultMaxRoutes)
	}
	if _, err := Start(Config{MaxTunnels: -1}); err == nil {
		t.Fatal("expected negative MaxTunnels to fail Start")
	}
	if _, err := Start(Config{MaxRoutes: -1}); err == nil {
		t.Fatal("expected negative MaxRoutes to fail Start")
	}

	r, err := Start(Config{MaxTunnels: 2, MaxRoutes: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	host, frames := tunnelHost(t, r, "box-lim", "", true)
	issuer := clientConn(t, r, "")

	// Open 2 tunnels (at MaxTunnels=2); 3rd fails with resource_exhausted (overloaded).
	req := `{"instance_id":"box-lim","principal":"u1","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`
	t1 := mustOpen(t, issuer, host, frames, req)
	_ = mustOpen(t, issuer, host, frames, req)
	third := call(t, issuer, "tun-3", TunnelService, "open", req, nil)
	if third.Error == nil || third.Error.Code != "resource_exhausted" || errorReason(third) != "overloaded" {
		t.Fatalf("3rd tunnel at MaxTunnels=2: %+v", third)
	}
	// Revoking one frees capacity.
	rev := call(t, issuer, "rev-1", TunnelService, "revoke", `{"tunnel_id":"`+t1.TunnelID+`"}`, nil)
	if rev.Error != nil {
		t.Fatalf("revoke: %+v", rev.Error)
	}
	_ = next(t, frames) // drain TunnelHost/closed
	_ = mustOpen(t, issuer, host, frames, req)

	// Open 2 concurrent in-flight routes (at MaxRoutes=2); 3rd fails with resource_exhausted (overloaded).
	c1 := clientConn(t, r, "")
	c2 := clientConn(t, r, "")
	target := map[string]any{"instance_id": "box-lim"}
	openCall(t, c1, "rt-1", testService, "echo", `{}`, target)
	_ = next(t, frames)
	openCall(t, c2, "rt-2", testService, "echo", `{}`, target)
	_ = next(t, frames)

	c3 := clientConn(t, r, "")
	over := call(t, c3, "rt-3", testService, "echo", `{}`, target)
	if over.Error == nil || over.Error.Code != "resource_exhausted" || errorReason(over) != "overloaded" {
		t.Fatalf("3rd concurrent route at MaxRoutes=2: %+v", over)
	}
	// Finishing one route frees capacity.
	send(t, host, frame{Kind: "call.result", CallID: "rt-1", Payload: json.RawMessage(`{}`)})
	_ = receive(t, c1)
	openCall(t, c3, "rt-4", testService, "echo", `{}`, target)
	routed := next(t, frames)
	if routed.CallID != "rt-4" {
		t.Fatalf("expected rt-4 after freeing route, got %+v", routed)
	}
	send(t, host, frame{Kind: "call.result", CallID: "rt-2", Payload: json.RawMessage(`{}`)})
	send(t, host, frame{Kind: "call.result", CallID: "rt-4", Payload: json.RawMessage(`{}`)})
	_ = receive(t, c2)
	_ = receive(t, c3)
}

func benchmarkAuth(b *testing.B, maxTokens int, cluster bool) (*Auth, *User) {
	b.Helper()
	hash, err := HashPassword("bench-password")
	if err != nil {
		b.Fatal(err)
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
		b.Fatal(err)
	}
	auth.setTokenLimits(DefaultTokenMaxTTL, maxTokens)
	auth.setClusterManaged(cluster)
	return auth, auth.users["issuer"]
}

func BenchmarkIssueToken100kActive(b *testing.B) {
	const prefill = 100_000
	auth, issuer := benchmarkAuth(b, prefill+b.N+1000, false)
	future := time.Now().Add(time.Hour)
	for i := range prefill {
		seedDummyToken(auth, fmt.Sprintf("tok_pre_%d", i), future.Add(time.Duration(i)*time.Microsecond), 0)
	}
	req := IssueTokenRequest{
		TTLSeconds: 600,
		Principal:  "user:bench",
		Scopes:     []Scope{{Service: testService, Methods: []string{"echo"}}},
	}
	b.ResetTimer()
	for range b.N {
		if _, err := auth.issue(issuer, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPrepareIssueCluster100kActive(b *testing.B) {
	const prefill = 100_000
	auth, issuer := benchmarkAuth(b, prefill+b.N+1000, true)
	future := time.Now().Add(time.Hour)
	for i := range prefill {
		seedDummyToken(auth, fmt.Sprintf("tok_cpre_%d", i), future.Add(time.Duration(i)*time.Microsecond), 0)
	}
	req := IssueTokenRequest{
		TTLSeconds: 600,
		Principal:  "user:bench",
		Scopes:     []Scope{{Service: testService, Methods: []string{"echo"}}},
	}
	b.ResetTimer()
	for range b.N {
		u, _, err := auth.prepareIssue(issuer, req)
		if err != nil {
			b.Fatal(err)
		}
		auth.upsertToken(u)
	}
}

func BenchmarkIssueTokenAt100kCapWithExpiredChurn(b *testing.B) {
	const capSize = 100_000
	auth, issuer := benchmarkAuth(b, capSize, false)
	now := time.Now()
	// Pre-populate 100k tokens: half already expired, half active, keeping heap valid.
	future := now.Add(time.Hour)
	expired := make([]*User, 0, capSize)
	for i := range capSize {
		u := seedDummyToken(auth, fmt.Sprintf("tok_churn_%d", i), future, 0)
		expired = append(expired, u)
	}
	auth.mu.Lock()
	past := now.Add(-time.Second)
	for i, u := range expired {
		u.expires = past.Add(-time.Duration(i) * time.Microsecond)
		auth.reindexTokenLocked(u, past.Add(-time.Hour))
	}
	auth.mu.Unlock()

	req := IssueTokenRequest{
		TTLSeconds: 600,
		Principal:  "user:bench",
		Scopes:     []Scope{{Service: testService, Methods: []string{"echo"}}},
	}
	b.ResetTimer()
	for i := range b.N {
		if _, err := auth.issue(issuer, req); err != nil {
			// If b.N exceeds capSize, reset oldest token to expired so steady churn continues.
			auth.mu.Lock()
			if len(auth.expiryHeap) > 0 {
				oldest := auth.expiryHeap[0]
				oldest.expires = time.Now().Add(-time.Second)
				auth.reindexTokenLocked(oldest, oldest.expires.Add(-time.Second))
			}
			auth.mu.Unlock()
			if _, err2 := auth.issue(issuer, req); err2 != nil {
				b.Fatalf("iter %d: %v", i, err2)
			}
		}
	}
}
