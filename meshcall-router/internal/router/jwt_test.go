package router

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func signTestJWT(t *testing.T, priv ed25519.PrivateKey, header map[string]any, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	hEnc := base64.RawURLEncoding.EncodeToString(hb)
	pEnc := base64.RawURLEncoding.EncodeToString(pb)
	input := hEnc + "." + pEnc
	sig := ed25519.Sign(priv, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func testJWTSetup(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, ed25519.PublicKey, ed25519.PrivateKey, *Auth, string) {
	t.Helper()
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := HashPassword("test-only-password")
	if err != nil {
		t.Fatal(err)
	}
	_, apiKeyHash, err := NewAPIKey("machine")
	if err != nil {
		t.Fatal(err)
	}
	authDoc, _ := json.Marshal(map[string]any{
		"users": []map[string]any{{
			"username":      "issuer",
			"password_hash": hash,
			"roles":         []string{"client", "server"},
			"register":      []string{"*"},
			"call":          []string{"*"},
		}},
		"api_keys": []map[string]any{{
			"id":       "machine",
			"key_hash": apiKeyHash,
			"roles":    []string{"client"},
			"call":     []string{"*"},
		}},
		"jwt_issuers": []map[string]any{
			{
				"issuer":          "aa-control",
				"audience":        "meshcall",
				"max_ttl_seconds": 600,
				"roles":           []string{"client", "server"},
				"register":        []string{testService},
				"call":            []string{testService + "/*"},
				"keys": []map[string]string{
					{"kid": "k1", "public_key": base64.RawURLEncoding.EncodeToString(pub1)},
					{"kid": "k2", "public_key": base64.StdEncoding.EncodeToString(pub2)},
				},
			},
			{
				"issuer":          "other-issuer",
				"max_ttl_seconds": 600,
				"roles":           []string{"client"},
				"call":            []string{testService + "/echo"},
				"keys": []map[string]string{
					{"kid": "o1", "public_key": base64.RawURLEncoding.EncodeToString(pub1)},
				},
			},
		},
	})
	auth, err := ParseAuth(authDoc)
	if err != nil {
		t.Fatalf("ParseAuth: %v", err)
	}
	return pub1, priv1, pub2, priv2, auth, basicHeader("issuer", "test-only-password")
}

func TestParseAuthJWTIssuersValidation(t *testing.T) {
	privSeed, pubB64, err := NewJWTKey()
	if err != nil {
		t.Fatal(err)
	}
	seedBytes, err := base64.RawURLEncoding.DecodeString(privSeed)
	if err != nil || len(seedBytes) != ed25519.SeedSize {
		t.Fatalf("invalid seed: %v len=%d", err, len(seedBytes))
	}
	priv := ed25519.NewKeyFromSeed(seedBytes)
	pub := priv.Public().(ed25519.PublicKey)
	if base64.RawURLEncoding.EncodeToString(pub) != pubB64 {
		t.Fatal("NewJWTKey public key mismatch")
	}

	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	// Pure jwt_issuers-only auth document with base64url, std base64, and PEM keys must parse.
	validDoc, _ := json.Marshal(map[string]any{
		"jwt_issuers": []map[string]any{{
			"issuer":   "aa-control",
			"audience": "meshcall",
			"roles":    []string{"client", "server"},
			"register": []string{"*"},
			"call":     []string{"*"},
			"keys": []map[string]string{
				{"kid": "raw-url", "public_key": pubB64},
				{"kid": "std-b64", "public_key": base64.StdEncoding.EncodeToString(pub)},
				{"kid": "pem", "public_key": pemKey},
			},
		}},
	})
	auth, err := ParseAuth(validDoc)
	if err != nil {
		t.Fatalf("valid pure jwt_issuers failed: %v", err)
	}
	if auth.jwtIssuers["aa-control"].maxTTL != 3600*time.Second {
		t.Fatalf("default maxTTL = %v, want 3600s", auth.jwtIssuers["aa-control"].maxTTL)
	}

	badCases := []struct {
		name string
		doc  any
	}{
		{"empty_all", map[string]any{}},
		{"empty_issuer", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}}}}},
		{"colon_issuer", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "a:b", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}}}}},
		{"dup_issuer", map[string]any{"jwt_issuers": []map[string]any{
			{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}},
			{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k2", "public_key": pubB64}}},
		}}},
		{"no_keys", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{}}}}},
		{"empty_kid", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "", "public_key": pubB64}}}}}},
		{"dup_kid", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{
			{"kid": "k1", "public_key": pubB64},
			{"kid": "k1", "public_key": pubB64},
		}}}}},
		{"bad_key_len", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": "YWJj"}}}}}},
		{"bad_pem", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": "-----BEGIN PUBLIC KEY-----\nnot-valid\n-----END PUBLIC KEY-----"}}}}}},
		{"zero_max_ttl", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "max_ttl_seconds": 0, "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}}}}},
		{"neg_max_ttl", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "max_ttl_seconds": -10, "roles": []string{"client"}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}}}}},
		{"bad_roles", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"admin"}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}}}}},
		{"bad_instance_ids", map[string]any{"jwt_issuers": []map[string]any{{"issuer": "aa", "roles": []string{"server"}, "instance_ids": []string{}, "keys": []map[string]string{{"kid": "k1", "public_key": pubB64}}}}}},
	}
	for _, tc := range badCases {
		raw, _ := json.Marshal(tc.doc)
		if _, err := ParseAuth(raw); err == nil {
			t.Fatalf("case %s: expected ParseAuth error, got nil", tc.name)
		}
	}
}

func TestJWTAuthEndToEndWhoamiKeyRotationAndZeroTokenSlots(t *testing.T) {
	_, priv1, _, priv2, auth, adminHeader := testJWTSetup(t)
	// Start Router with MaxTokens: 1 to prove JWTs consume ZERO --max-tokens slots.
	r, err := Start(Config{Auth: auth, MaxTokens: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	now := time.Now().Unix()

	// 1. Server JWT (signed with k1) registers dev_123.
	srvJWT := signTestJWT(t, priv1,
		map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"},
		map[string]any{
			"iss": "aa-control",
			"sub": "device:dev_123",
			"aud": "meshcall",
			"jti": "jwt_srv_1",
			"iat": now,
			"nbf": now,
			"exp": now + 300,
			"scopes": []Scope{
				{Service: testService, Register: true, InstanceIDs: []string{"dev_123"}},
			},
		},
	)
	worker := dial(t, r, "Bearer "+srvJWT)
	hello(t, worker, "server", "dev_123")
	send(t, worker, frame{Kind: "server.register", InstanceID: "dev_123", Services: []service{{
		Name:    testService,
		Methods: []method{{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}}},
	}}})
	if got := receive(t, worker); got.Kind != "server.register.ack" {
		t.Fatalf("jwt server register: %+v", got)
	}

	// Attempting to register another instance_id must fail with 1008.
	impostor := dial(t, r, "Bearer "+srvJWT)
	hello(t, impostor, "server", "dev_other")
	send(t, impostor, frame{Kind: "server.register", InstanceID: "dev_other", Services: []service{{
		Name:    testService,
		Methods: []method{{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}}},
	}}})
	if code, _ := closeStatus(t, impostor); code != websocket.StatusPolicyViolation {
		t.Fatalf("out-of-scope instance_id closed with %d, want 1008", code)
	}

	// 2. Client JWT (signed with rotated key k2, aud as array) calls echo, whoami, and HTTP.
	cliJWT := signTestJWT(t, priv2,
		map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k2"},
		map[string]any{
			"iss": "aa-control",
			"sub": "user:alice",
			"aud": []string{"other", "meshcall"},
			"jti": "jwt_cli_1",
			"iat": now,
			"exp": now + 300,
			"scopes": []Scope{
				{Service: testService, Methods: []string{"echo"}},
			},
		},
	)
	cli := clientConn(t, r, "Bearer "+cliJWT)

	// whoami reports jwt:<issuer>, principal, scopes, and expires_at_unix_ms.
	who := authRPC(t, cli, "who-1", "whoami", map[string]any{})
	if who.Error != nil {
		t.Fatalf("whoami: %+v", who.Error)
	}
	var whoami struct {
		Username  string   `json:"username"`
		Roles     []string `json:"roles"`
		Call      []string `json:"call"`
		Principal string   `json:"principal"`
		Expires   *int64   `json:"expires_at_unix_ms"`
	}
	if err := json.Unmarshal(who.Payload, &whoami); err != nil {
		t.Fatal(err)
	}
	if whoami.Username != "jwt:aa-control" || whoami.Principal != "user:alice" || whoami.Expires == nil || *whoami.Expires != (now+300)*1000 {
		t.Fatalf("unexpected whoami: %+v raw=%s", whoami, who.Payload)
	}

	// Routed call stamps meshcall-token-principal and strips forged meshcall-token-* metadata.
	openCall(t, cli, "c-jwt-1", testService, "echo", `{"hi":1}`, map[string]any{
		"metadata": map[string]string{"meshcall-token-principal": "forged", "keep": "yes"},
	})
	routed := receive(t, worker)
	var meta map[string]string
	_ = json.Unmarshal(routed.Metadata, &meta)
	if meta[tokenPrincipalKey] != "user:alice" || meta["keep"] != "yes" || len(meta) != 2 {
		t.Fatalf("jwt routed metadata = %+v", meta)
	}
	send(t, worker, frame{Kind: "call.result", CallID: "c-jwt-1", Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, cli); got.Kind != "call.result" {
		t.Fatalf("jwt call result: %+v", got)
	}

	// JWT cannot call management methods (issue_token, revoke_principal, TunnelService/open).
	for _, m := range []string{"issue_token", "revoke_token", "revoke_principal"} {
		if denied := authRPC(t, cli, "deny-"+m, m, map[string]any{}); denied.Error == nil || denied.Error.Code != "permission_denied" {
			t.Fatalf("jwt %s should be denied: %+v", m, denied)
		}
	}

	// HTTP call with JWT succeeds.
	req, _ := http.NewRequest(http.MethodPost, httpURL(r, "/v1/call/"+testService+"/echo"), strings.NewReader(`{"via":"http"}`))
	req.Header.Set("Authorization", "Bearer "+cliJWT)
	httpDone := make(chan *http.Response, 1)
	go func() {
		resp, _ := http.DefaultClient.Do(req)
		httpDone <- resp
	}()
	httpRouted := receive(t, worker)
	send(t, worker, frame{Kind: "call.result", CallID: httpRouted.CallID, Payload: json.RawMessage(`{"http":true}`)})
	resp := <-httpDone
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("jwt http status: %+v", resp)
	}
	resp.Body.Close()

	// 3. Zero --max-tokens slot consumption: verify 1,000 distinct JWTs while MaxTokens=1.
	for i := range 1000 {
		tok := signTestJWT(t, priv1,
			map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"},
			map[string]any{
				"iss":    "aa-control",
				"sub":    fmt.Sprintf("user:%d", i),
				"aud":    "meshcall",
				"jti":    fmt.Sprintf("jti_%d", i),
				"iat":    now,
				"exp":    now + 300,
				"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
			},
		)
		u, failure := auth.checkHeader("Bearer " + tok)
		if failure != nil || u == nil || u.principal != fmt.Sprintf("user:%d", i) {
			t.Fatalf("jwt %d failed: u=%v fail=%+v", i, u, failure)
		}
	}
	auth.mu.Lock()
	tokenCount := len(auth.tokens)
	auth.mu.Unlock()
	if tokenCount != 0 {
		t.Fatalf("JWT verification polluted a.tokens: got %d, want 0", tokenCount)
	}
	// MaxTokens=1 slot is still completely free for a regular mt_ temporary token!
	issuer := clientConn(t, r, adminHeader)
	if res := authRPC(t, issuer, "mt-1", "issue_token", IssueTokenRequest{
		TTLSeconds: 60, Scopes: []Scope{{Service: testService, Methods: []string{"echo"}}},
	}); res.Error != nil {
		t.Fatalf("mt_ issue_token failed despite JWTs using 0 slots: %+v", res.Error)
	}
}

func TestJWTValidationRejections(t *testing.T) {
	_, priv1, _, priv2, auth, _ := testJWTSetup(t)
	auth.setTokenLimits(300*time.Second, DefaultMaxTokens)
	now := time.Now().Unix()

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":    "aa-control",
			"sub":    "user:test",
			"aud":    "meshcall",
			"iat":    now,
			"exp":    now + 120,
			"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
		}
	}

	check := func(name, tok string) {
		t.Helper()
		if u, failure := auth.checkHeader("Bearer " + tok); failure == nil || u != nil {
			t.Fatalf("case %s: expected 401 rejection, got user=%+v", name, u)
		}
	}

	// Wrong alg values.
	for _, alg := range []string{"none", "HS256", "RS256", ""} {
		tok := signTestJWT(t, priv1, map[string]any{"alg": alg, "typ": "JWT", "kid": "k1"}, baseClaims())
		check("alg_"+alg, tok)
	}
	// Wrong typ.
	check("bad_typ", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "at+jwt", "kid": "k1"}, baseClaims()))
	// Missing/unknown kid.
	check("no_kid", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT"}, baseClaims()))
	check("unknown_kid", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k999"}, baseClaims()))
	// Signed with wrong private key for k1.
	check("wrong_key", signTestJWT(t, priv2, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, baseClaims()))
	// Tampered payload after signing.
	valid := signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, baseClaims())
	parts := strings.Split(valid, ".")
	parts[1] = base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"aa-control","sub":"evil","aud":"meshcall","iat":1,"exp":9999999999,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`))
	check("tampered_payload", strings.Join(parts, "."))

	// Unknown issuer.
	c := baseClaims()
	c["iss"] = "unknown"
	check("unknown_iss", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Audience mismatch.
	c = baseClaims()
	c["aud"] = "wrong-aud"
	check("wrong_aud", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))
	delete(c, "aud")
	check("missing_aud", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Expired.
	c = baseClaims()
	c["iat"] = now - 60
	c["exp"] = now - 1
	check("expired", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Missing iat / exp.
	c = baseClaims()
	delete(c, "exp")
	check("missing_exp", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))
	c = baseClaims()
	delete(c, "iat")
	check("missing_iat", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// exp <= iat.
	c = baseClaims()
	c["exp"] = now
	check("exp_le_iat", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Exceeds --token-max-ttl (300s) even though issuer max_ttl_seconds is 600s.
	c = baseClaims()
	c["exp"] = now + 400
	check("exceeds_router_max_ttl", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Exceeds issuer max_ttl_seconds (600s) when router max_ttl is larger.
	auth.setTokenLimits(DefaultTokenMaxTTL, DefaultMaxTokens)
	c = baseClaims()
	c["exp"] = now + 700
	check("exceeds_issuer_max_ttl", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// iat too far in future (> 60s skew).
	c = baseClaims()
	c["iat"] = now + 120
	c["exp"] = now + 240
	check("future_iat", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// nbf too far in future (> 60s skew).
	c = baseClaims()
	c["nbf"] = now + 120
	check("future_nbf", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Principal > 512 bytes.
	c = baseClaims()
	c["sub"] = strings.Repeat("a", 513)
	check("long_sub", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Management service scope forbidden.
	c = baseClaims()
	c["scopes"] = []Scope{{Service: AuthService, Methods: []string{"issue_token"}}}
	check("mgmt_service_scope", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Exceeding issuer service ceiling (otherService not in aa-control's call/register).
	c = baseClaims()
	c["scopes"] = []Scope{{Service: otherService, Methods: []string{"echo"}}}
	check("exceed_call_ceiling", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))

	// Exceeding issuer role ceiling (other-issuer has client role only, no server role).
	c = baseClaims()
	c["iss"] = "other-issuer"
	c["scopes"] = []Scope{{Service: testService, Register: true}}
	check("exceed_role_ceiling", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "o1"}, c))

	// Empty scopes.
	c = baseClaims()
	c["scopes"] = []Scope{}
	check("empty_scopes", signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, c))
}

func TestJWTExpiryKeepsLiveConnectionAlive(t *testing.T) {
	_, priv1, _, _, auth, adminHeader := testJWTSetup(t)
	r := runningRouter(t, auth)

	worker := dial(t, r, adminHeader)
	registerPeer(t, worker, "w-jwt-exp")

	now := time.Now().Unix()
	shortJWT := signTestJWT(t, priv1,
		map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"},
		map[string]any{
			"iss":    "aa-control",
			"sub":    "user:short",
			"aud":    "meshcall",
			"iat":    now,
			"exp":    now + 2,
			"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
		},
	)
	conn := clientConn(t, r, "Bearer "+shortJWT)
	time.Sleep(2200 * time.Millisecond)

	// Established connection keeps calling past expiry.
	openCall(t, conn, "after-jwt-exp", testService, "echo", `{}`, nil)
	routed := receive(t, worker)
	send(t, worker, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, conn); got.Kind != "call.result" {
		t.Fatalf("live jwt conn failed after expiry: %+v", got)
	}

	// New handshake with expired JWT is rejected with 401.
	waitHTTPStatus(t, httpURL(r, "/v1/call/"+testService+"/echo"), "Bearer "+shortJWT, http.StatusUnauthorized)
}

func TestRevokePrincipalStandalone(t *testing.T) {
	_, priv1, _, _, auth, adminHeader := testJWTSetup(t)
	r := runningRouter(t, auth)

	worker := dial(t, r, adminHeader)
	registerPeer(t, worker, "w-rev")
	issuer := clientConn(t, r, adminHeader)

	now := time.Now().Unix()
	makeJWT := func(iss, kid, sub string, iat int64) string {
		claims := map[string]any{
			"iss":    iss,
			"sub":    sub,
			"iat":    iat,
			"exp":    iat + 300,
			"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
		}
		if iss == "aa-control" {
			claims["aud"] = "meshcall"
		}
		return signTestJWT(t, priv1, map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": kid}, claims)
	}

	jwtDev1AA := makeJWT("aa-control", "k1", "device:dev_1", now)
	jwtDev1Other := makeJWT("other-issuer", "o1", "device:dev_1", now)
	jwtDev2AA := makeJWT("aa-control", "k1", "device:dev_2", now)

	c1 := clientConn(t, r, "Bearer "+jwtDev1AA)
	c2 := clientConn(t, r, "Bearer "+jwtDev1Other)
	c3 := clientConn(t, r, "Bearer "+jwtDev2AA)

	// Validation: empty principal / ttl 0 fail with invalid_argument.
	if bad := authRPC(t, issuer, "bad-1", "revoke_principal", map[string]any{"principal": ""}); bad.Error == nil || bad.Error.Code != "invalid_argument" {
		t.Fatalf("empty principal: %+v", bad)
	}
	if bad := authRPC(t, issuer, "bad-2", "revoke_principal", map[string]any{"principal": "x", "ttl_seconds": 0}); bad.Error == nil || errorReason(bad) != "ttl_invalid" {
		t.Fatalf("ttl 0: %+v", bad)
	}

	// Revoke only (aa-control, device:dev_1) for 2s.
	rev := authRPC(t, issuer, "rev-1", "revoke_principal", map[string]any{
		"principal":   "device:dev_1",
		"issuer":      "aa-control",
		"ttl_seconds": 2,
	})
	if rev.Error != nil {
		t.Fatalf("revoke_principal: %+v", rev.Error)
	}
	var revRes struct {
		Revoked       bool  `json:"revoked"`
		Disconnected  int   `json:"disconnected"`
		ExpiresUnixMS int64 `json:"expires_at_unix_ms"`
	}
	if err := json.Unmarshal(rev.Payload, &revRes); err != nil || !revRes.Revoked || revRes.Disconnected != 1 || revRes.ExpiresUnixMS <= time.Now().UnixMilli() {
		t.Fatalf("revoke_principal payload: %s", rev.Payload)
	}

	// c1 (aa-control, dev_1) must close immediately with 4401 token_revoked.
	if code, reason := closeStatus(t, c1); code != StatusUnauthenticated || reason != "token_revoked" {
		t.Fatalf("revoked jwt peer closed with %d %q, want 4401 token_revoked", code, reason)
	}

	// c2 (other-issuer, dev_1) and c3 (aa-control, dev_2) stay alive.
	for i, c := range []*websocket.Conn{c2, c3} {
		cid := fmt.Sprintf("stay-%d", i)
		openCall(t, c, cid, testService, "echo", `{}`, nil)
		routed := receive(t, worker)
		send(t, worker, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"ok":true}`)})
		if got := receive(t, c); got.Kind != "call.result" {
			t.Fatalf("unrelated peer %d disrupted: %+v", i, got)
		}
	}

	// Re-authenticating with revoked jwtDev1AA (iat <= not_before) fails with 401 (even if cached!).
	waitHTTPStatus(t, httpURL(r, "/v1/call/"+testService+"/echo"), "Bearer "+jwtDev1AA, http.StatusUnauthorized)

	// A freshly minted JWT with iat > not_before is accepted immediately!
	freshJWT := makeJWT("aa-control", "k1", "device:dev_1", time.Now().Unix()+2)
	freshConn := clientConn(t, r, "Bearer "+freshJWT)
	_ = freshConn.CloseNow()

	// Global revoke (issuer == "") kicks c2 (other-issuer, device:dev_1) as well.
	revGlobal := authRPC(t, issuer, "rev-global", "revoke_principal", map[string]any{
		"principal":   "device:dev_1",
		"ttl_seconds": 2,
	})
	if revGlobal.Error != nil {
		t.Fatalf("global revoke_principal: %+v", revGlobal.Error)
	}
	if code, reason := closeStatus(t, c2); code != StatusUnauthenticated || reason != "token_revoked" {
		t.Fatalf("global revoked jwt peer closed with %d %q, want 4401 token_revoked", code, reason)
	}

	// Once the 2s revocation TTL expires, the old unexpired JWT is accepted again and reaper cleans it.
	time.Sleep(2200 * time.Millisecond)
	reaccepted := clientConn(t, r, "Bearer "+jwtDev1AA)
	_ = reaccepted.CloseNow()
	auth.reapExpiredRevocations(time.Now())
	auth.mu.Lock()
	remaining := len(auth.revocations)
	auth.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expired revocations not reaped: %d remaining", remaining)
	}
}

func TestRevokePrincipalClusterReplicationAndGC(t *testing.T) {
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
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
		"jwt_issuers": []map[string]any{{
			"issuer":          "aa-control",
			"audience":        "meshcall",
			"max_ttl_seconds": 600,
			"roles":           []string{"client"},
			"call":            []string{testService + "/*"},
			"keys": []map[string]string{
				{"kid": "k1", "public_key": base64.RawURLEncoding.EncodeToString(pub1)},
			},
		}},
	})
	adminHeader := basicHeader("issuer", "test-only-password")

	store := NewMemoryStore()
	nodes := make([]*Router, 2)
	for i := range 2 {
		auth, err := ParseAuth(authJSON)
		if err != nil {
			t.Fatal(err)
		}
		cfg := clusterConfig(store, fmt.Sprintf("j%d", i))
		cfg.Auth = auth
		r, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		nodes[i] = r
	}
	waitLinked(t, nodes...)
	a, b := nodes[0], nodes[1]

	now := time.Now().Unix()
	tok := signTestJWT(t, priv1,
		map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"},
		map[string]any{
			"iss":    "aa-control",
			"sub":    "device:dev_cluster/sub",
			"aud":    "meshcall",
			"iat":    now,
			"exp":    now + 300,
			"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
		},
	)

	// Connect live JWT client to node B.
	liveB := clientConn(t, b, "Bearer "+tok)

	// Revoke on node A with 1s TTL -> replicates via etcd and disconnects liveB on node B!
	issuerA := clientConn(t, a, adminHeader)
	rev := authRPC(t, issuerA, "rev-c1", "revoke_principal", map[string]any{
		"principal":   "device:dev_cluster/sub",
		"issuer":      "aa-control",
		"ttl_seconds": 1,
	})
	if rev.Error != nil {
		t.Fatalf("cluster revoke_principal: %+v", rev.Error)
	}
	if code, reason := closeStatus(t, liveB); code != StatusUnauthenticated || reason != "token_revoked" {
		t.Fatalf("cluster revoked peer on B closed with %d %q, want 4401 token_revoked", code, reason)
	}
	// Both nodes reject immediate reconnects with 401.
	waitHTTPStatus(t, httpURL(a, "/v1/call/"+testService+"/echo"), "Bearer "+tok, http.StatusUnauthorized)
	waitHTTPStatus(t, httpURL(b, "/v1/call/"+testService+"/echo"), "Bearer "+tok, http.StatusUnauthorized)

	// After 1s TTL + 1s LeaseTTL gcGrace + leader GC tick, revocation key is purged from etcd and RAM.
	revKey := a.cluster.revocationKey(revocationHash("aa-control", "device:dev_cluster/sub"))
	eventuallyFor(t, 6*time.Second, func() bool {
		_, found, err := store.Get(context.Background(), revKey)
		if err != nil || found {
			return false
		}
		a.config.Auth.mu.Lock()
		aLen := len(a.config.Auth.revocations)
		a.config.Auth.mu.Unlock()
		b.config.Auth.mu.Lock()
		bLen := len(b.config.Auth.revocations)
		b.config.Auth.mu.Unlock()
		return aLen == 0 && bLen == 0
	})
}

func BenchmarkCheckJWTUncached(b *testing.B) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	authDoc, _ := json.Marshal(map[string]any{
		"jwt_issuers": []map[string]any{{
			"issuer":          "aa-control",
			"audience":        "meshcall",
			"max_ttl_seconds": 3600,
			"roles":           []string{"client"},
			"call":            []string{"*"},
			"keys": []map[string]string{
				{"kid": "k1", "public_key": base64.RawURLEncoding.EncodeToString(pub)},
			},
		}},
	})
	auth, err := ParseAuth(authDoc)
	if err != nil {
		b.Fatal(err)
	}
	auth.setTokenLimits(DefaultTokenMaxTTL, DefaultMaxTokens)
	now := time.Now().Unix()
	const pool = 1024
	headers := make([]string, pool)
	for i := range pool {
		hb, _ := json.Marshal(map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"})
		pb, _ := json.Marshal(map[string]any{
			"iss": "aa-control", "sub": fmt.Sprintf("user:%d", i), "aud": "meshcall",
			"iat": now, "exp": now + 600,
			"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
		})
		in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
		sig := ed25519.Sign(priv, []byte(in))
		headers[i] = "Bearer " + in + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	b.ResetTimer()
	for i := range b.N {
		// Clear cache every pool iterations to benchmark true Ed25519 verification path.
		if i%pool == 0 {
			auth.mu.Lock()
			clear(auth.verifiedJWT)
			auth.mu.Unlock()
		}
		if _, fail := auth.checkHeader(headers[i%pool]); fail != nil {
			b.Fatalf("checkHeader failed: %+v", fail)
		}
	}
}

func BenchmarkCheckJWTCached(b *testing.B) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	authDoc, _ := json.Marshal(map[string]any{
		"jwt_issuers": []map[string]any{{
			"issuer":          "aa-control",
			"audience":        "meshcall",
			"max_ttl_seconds": 3600,
			"roles":           []string{"client"},
			"call":            []string{"*"},
			"keys": []map[string]string{
				{"kid": "k1", "public_key": base64.RawURLEncoding.EncodeToString(pub)},
			},
		}},
	})
	auth, err := ParseAuth(authDoc)
	if err != nil {
		b.Fatal(err)
	}
	auth.setTokenLimits(DefaultTokenMaxTTL, DefaultMaxTokens)
	now := time.Now().Unix()
	hb, _ := json.Marshal(map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": "k1"})
	pb, _ := json.Marshal(map[string]any{
		"iss": "aa-control", "sub": "user:cached", "aud": "meshcall",
		"iat": now, "exp": now + 600,
		"scopes": []Scope{{Service: testService, Methods: []string{"echo"}}},
	})
	in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
	sig := ed25519.Sign(priv, []byte(in))
	header := "Bearer " + in + "." + base64.RawURLEncoding.EncodeToString(sig)
	if _, fail := auth.checkHeader(header); fail != nil {
		b.Fatalf("warmup failed: %+v", fail)
	}
	b.ResetTimer()
	for range b.N {
		if _, fail := auth.checkHeader(header); fail != nil {
			b.Fatalf("cached checkHeader failed: %+v", fail)
		}
	}
}
