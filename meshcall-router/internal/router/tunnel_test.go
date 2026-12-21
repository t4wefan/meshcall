package router

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const otherService = "test.v1.Other"

// tunnelHost registers id with testService (echo, download) and otherService
// (ping), announcing the tunnels capability unless refuse is set.
func tunnelHost(t *testing.T, r *Router, id, authorization string, capable bool) (*websocket.Conn, <-chan frame) {
	t.Helper()
	conn := dial(t, r, authorization)
	var caps []string
	if capable {
		caps = []string{TunnelCapability}
	}
	send(t, conn, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: id, InstanceID: id, Capabilities: caps})
	if got := receive(t, conn); got.Kind != "hello.ack" {
		t.Fatalf("hello: %+v", got)
	}
	send(t, conn, frame{Kind: "server.register", InstanceID: id, Services: []service{
		{Name: testService, Targeted: true, Methods: []method{
			{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}},
			{Name: "download", Stream: "server_stream", Balance: balance{Kind: "round_robin"}},
		}},
		{Name: otherService, Methods: []method{{Name: "ping", Stream: "unary", Balance: balance{Kind: "round_robin"}}}},
	}})
	if got := receive(t, conn); got.Kind != "server.register.ack" {
		t.Fatalf("registration: %+v", got)
	}
	return conn, pump(t, conn)
}

func clientConn(t *testing.T, r *Router, authorization string) *websocket.Conn {
	t.Helper()
	conn := dial(t, r, authorization)
	hello(t, conn, "client", "client")
	return conn
}

func call(t *testing.T, conn *websocket.Conn, id, service, method, payload string, extra map[string]any) frame {
	t.Helper()
	openCall(t, conn, id, service, method, payload, extra)
	return receive(t, conn)
}

// openCall sends a call.open without waiting for its answer.
func openCall(t *testing.T, conn *websocket.Conn, id, service, method, payload string, extra map[string]any) {
	t.Helper()
	open := map[string]any{"kind": "call.open", "call_id": id, "service": service, "method": method, "payload": json.RawMessage(payload)}
	for k, v := range extra {
		open[k] = v
	}
	data, _ := json.Marshal(open)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
}

func errorReason(f frame) string {
	if f.Error == nil {
		return ""
	}
	var d map[string]any
	_ = json.Unmarshal(f.Error.Details, &d)
	reason, _ := d["reason"].(string)
	return reason
}

type openedTunnel struct {
	Credential string `json:"credential"`
	TunnelInfo
}

// openTunnelVia opens a tunnel on issuer for instance and answers the offer
// on the instance's frames with accept.
func openTunnelVia(t *testing.T, issuer *websocket.Conn, host *websocket.Conn, offers <-chan frame, request string, accept bool) (frame, frame) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"kind": "call.open", "call_id": "open-" + fmt.Sprint(time.Now().UnixNano()),
		"service": TunnelService, "method": "open", "payload": json.RawMessage(request)})
	if err := issuer.Write(context.Background(), websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
	offer := next(t, offers)
	if offer.Kind != "call.open" || offer.Service != TunnelHostService || offer.Method != "offer" {
		t.Fatalf("offer: %+v", offer)
	}
	send(t, host, frame{Kind: "call.result", CallID: offer.CallID, Payload: json.RawMessage(fmt.Sprintf(`{"accept":%v}`, accept))})
	return offer, receive(t, issuer)
}

func mustOpen(t *testing.T, issuer, host *websocket.Conn, offers <-chan frame, request string) openedTunnel {
	t.Helper()
	_, result := openTunnelVia(t, issuer, host, offers, request, true)
	if result.Kind != "call.result" {
		t.Fatalf("open: %+v", result.Error)
	}
	var opened openedTunnel
	if err := json.Unmarshal(result.Payload, &opened); err != nil || !strings.HasPrefix(opened.Credential, tunnelPrefix) {
		t.Fatalf("open result: %s", result.Payload)
	}
	return opened
}

func TestTunnelScopesTheConnectionToOneInstance(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	_, _ = tunnelHost(t, r, "box-b", "", true)
	issuer := clientConn(t, r, "")

	offer, _ := openTunnelVia(t, issuer, host, frames, `{"instance_id":"box-a","principal":"user:alice","ttl_seconds":60,
		"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`, false)
	var offered map[string]any
	_ = json.Unmarshal(offer.Payload, &offered)
	if offered["principal"] != "user:alice" || offered["instance_id"] != "box-a" || offered["resumed"] != false {
		t.Fatalf("offer payload: %s", offer.Payload)
	}
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"user:alice","ttl_seconds":60,
		"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)
	if opened.InstanceID != "box-a" || opened.Principal != "user:alice" || !opened.Online {
		t.Fatalf("opened: %+v", opened)
	}

	client := clientConn(t, r, "Bearer "+opened.Credential)
	// No instance named; spoofed tunnel metadata is replaced.
	openCall(t, client, "c1", testService, "echo", `{"x":1}`, map[string]any{
		"metadata": map[string]string{tunnelIDKey: "forged", tunnelPrincipalKey: "user:mallory", "trace": "t1"}})
	routed := next(t, frames)
	var metadata map[string]string
	_ = json.Unmarshal(routed.Metadata, &metadata)
	if routed.InstanceID != "box-a" || metadata[tunnelIDKey] != opened.TunnelID || metadata[tunnelPrincipalKey] != "user:alice" || metadata["trace"] != "t1" {
		t.Fatalf("routed call: %s", routed.raw)
	}
	send(t, host, frame{Kind: "call.result", CallID: "c1", Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, client); got.Kind != "call.result" {
		t.Fatalf("tunnel call result: %+v", got)
	}

	for _, c := range []struct {
		name, service, method string
		extra                 map[string]any
	}{
		{"other instance", testService, "echo", map[string]any{"instance_id": "box-b"}},
		{"method outside the scope", testService, "download", nil},
		{"service outside the scope", otherService, "ping", nil},
		{"nonexistent service", "nope.v1.Nope", "x", nil},
		{"tunnel issuance", TunnelService, "list", nil},
		{"token issuance", AuthService, "issue_token", nil},
	} {
		if got := call(t, client, "deny-"+c.name, c.service, c.method, `{}`, c.extra); got.Error == nil || got.Error.Code != "permission_denied" || errorReason(got) != "tunnel_scope" {
			t.Fatalf("%s: %+v", c.name, got)
		}
	}

	list := call(t, client, "reg", RegistryService, "list", `{}`, nil)
	var listed struct {
		Services []registryService `json:"services"`
	}
	_ = json.Unmarshal(list.Payload, &listed)
	if len(listed.Services) != 1 || listed.Services[0].Name != testService || len(listed.Services[0].Instances) != 1 ||
		listed.Services[0].Instances[0].ID != "box-a" || len(listed.Services[0].Methods) != 1 ||
		listed.Services[0].Methods[0].Name != "echo" || len(listed.Services[0].Methods[0].Instances) != 1 {
		t.Fatalf("registry view: %s", list.Payload)
	}
	if got := call(t, client, "desc", RegistryService, "describe", `{"service":"test.v1.Other"}`, nil); got.Error == nil || got.Error.Code != "method_not_found" {
		t.Fatalf("describe outside the view: %+v", got)
	}
	// "metadata": null, as some runtimes send it, gets the identity too.
	openCall(t, client, "c-null", testService, "echo", `{}`, map[string]any{"metadata": nil})
	if routed := next(t, frames); !strings.Contains(string(routed.Metadata), opened.TunnelID) {
		t.Fatalf("null metadata: %s", routed.raw)
	}
	send(t, host, frame{Kind: "call.result", CallID: "c-null", Payload: json.RawMessage(`{}`)})
	_ = receive(t, client)
	who := call(t, client, "who", AuthService, "whoami", `{}`, nil)
	if !strings.Contains(string(who.Payload), opened.TunnelID) {
		t.Fatalf("whoami: %s", who.Payload)
	}

	// A tunnel credential never registers.
	server := dial(t, r, "Bearer "+opened.Credential)
	send(t, server, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "x", InstanceID: "box-a"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := server.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("tunnel registration: %v", err)
	}

	// Spoofed tunnel metadata from an ordinary connection is stripped too.
	plain := clientConn(t, r, "")
	openCall(t, plain, "p1", testService, "echo", `{}`, map[string]any{"instance_id": "box-a",
		"metadata": map[string]string{tunnelIDKey: opened.TunnelID, "meshcall-tunnel-extra": "x", "keep": "1"}})
	routed = next(t, frames)
	metadata = nil
	_ = json.Unmarshal(routed.Metadata, &metadata)
	if len(metadata) != 1 || metadata["keep"] != "1" {
		t.Fatalf("plain call metadata: %s", routed.raw)
	}
}

func TestTunnelRevokeClosesAndExpiryDoesNot(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	issuer := clientConn(t, r, "")
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"p","ttl_seconds":1,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`)
	live := clientConn(t, r, "Bearer "+opened.Credential)
	time.Sleep(1200 * time.Millisecond)

	// Expired: new connections are refused, the live one keeps working.
	header := http.Header{"Authorization": {"Bearer " + opened.Credential}}
	if _, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", r.Ready().Port), &websocket.DialOptions{HTTPHeader: header}); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("expired credential connected: %v", err)
	}
	openCall(t, live, "c1", testService, "echo", `{}`, nil)
	if routed := next(t, frames); routed.CallID != "c1" {
		t.Fatalf("live connection after expiry: %+v", routed)
	}
	send(t, host, frame{Kind: "call.result", CallID: "c1", Payload: json.RawMessage(`{}`)})
	_ = receive(t, live)

	listed := call(t, issuer, "l", TunnelService, "list", `{}`, nil)
	if !strings.Contains(string(listed.Payload), opened.TunnelID) || strings.Contains(string(listed.Payload), opened.Credential) {
		t.Fatalf("list: %s", listed.Payload)
	}
	revoked := call(t, issuer, "rv", TunnelService, "revoke", `{"tunnel_id":"`+opened.TunnelID+`"}`, nil)
	if string(revoked.Payload) != `{"revoked":true}` {
		t.Fatalf("revoke: %s", revoked.Payload)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		if _, _, err := live.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("revoked connection stayed open")
			}
			var closeErr websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != StatusUnauthenticated || closeErr.Reason != "tunnel_revoked" {
				t.Fatalf("revoked connection closed with %v, want 4401 tunnel_revoked", err)
			}
			break
		}
	}
	closed := next(t, frames)
	if closed.Kind != "call.open" || closed.Method != "closed" || !strings.Contains(string(closed.Payload), `"revoked"`) {
		t.Fatalf("close notice: %+v", closed)
	}
	if len(r.Snapshot().Tunnels) != 0 {
		t.Fatal("revoked tunnel still listed")
	}
}

// An HTTP call has a peer but no socket: revoking its tunnel must end it, not
// crash the Router closing a connection that does not exist.
func TestTunnelRevokeEndsAnHTTPCallInFlight(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	issuer := clientConn(t, r, "")
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`)
	req, _ := http.NewRequest(http.MethodPost, httpURL(r, "/v1/call/"+testService+"/echo"), strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+opened.Credential)
	done := make(chan *http.Response, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- nil
			return
		}
		done <- resp
	}()
	if routed := next(t, frames); routed.Kind != "call.open" {
		t.Fatalf("the HTTP call did not reach the instance: %+v", routed)
	}
	call(t, issuer, "rv", TunnelService, "revoke", `{"tunnel_id":"`+opened.TunnelID+`"}`, nil)
	select {
	case resp := <-done:
		if resp != nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "tunnel_revoked") {
				t.Fatalf("revoked mid-call: %d %s", resp.StatusCode, body)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the HTTP call outlived its revoked tunnel")
	}
}

// A re-offer refused because the instance's key changed tells live clients why.
func TestKeyChangeClosesTheTunnelsClientsWithItsReason(t *testing.T) {
	r := runningRouter(t, nil)
	key := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	host, frames := tunnelHost(t, r, "box-a", "", true)
	issuer := clientConn(t, r, "")
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"e2e_key":"`+key+`","scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`)
	live := clientConn(t, r, "Bearer "+opened.Credential)
	_ = host.CloseNow()
	eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.instances["box-a"] == nil
	})
	newHost, offers := tunnelHost(t, r, "box-a", "", true)
	offer := next(t, offers)
	if offer.Method != "offer" {
		t.Fatalf("expected a re-offer: %+v", offer)
	}
	send(t, newHost, frame{Kind: "call.result", CallID: offer.CallID, Payload: json.RawMessage(`{"accept":false,"reason":"e2e_key_mismatch"}`)})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		if _, _, err := live.Read(ctx); err != nil {
			var closeErr websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != StatusUnauthenticated || closeErr.Reason != "key_changed" {
				t.Fatalf("closed with %v, want 4401 key_changed", err)
			}
			return
		}
	}
}

func TestExpiredTunnelClosesWithItsLastConnection(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	issuer := clientConn(t, r, "")
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"p","ttl_seconds":1,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`)
	unused := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"q","ttl_seconds":1,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`)
	live := clientConn(t, r, "Bearer "+opened.Credential)
	// The unused one closes at expiry; the used one when its connection ends.
	if closed := next(t, frames); !strings.Contains(string(closed.Payload), unused.TunnelID) || !strings.Contains(string(closed.Payload), "expired") {
		t.Fatalf("expiry notice: %s", closed.Payload)
	}
	_ = live.Close(websocket.StatusNormalClosure, "")
	if closed := next(t, frames); !strings.Contains(string(closed.Payload), opened.TunnelID) {
		t.Fatalf("last-connection notice: %s", closed.Payload)
	}
}

func TestTunnelRefusalAndInstanceReconnect(t *testing.T) {
	r := runningRouter(t, nil)
	_, _ = tunnelHost(t, r, "plain", "", false)
	issuer := clientConn(t, r, "")
	request := `{"instance_id":"%s","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`
	if got := call(t, issuer, "o1", TunnelService, "open", fmt.Sprintf(request, "plain"), nil); errorReason(got) != "tunnel_rejected" || got.Error.Code != "permission_denied" {
		t.Fatalf("instance without the capability: %+v", got.Error)
	}
	if got := call(t, issuer, "o2", TunnelService, "open", fmt.Sprintf(request, "ghost"), nil); errorReason(got) != "instance_unknown" || got.Error.Code != "unavailable" {
		t.Fatalf("unknown instance: %+v", got.Error)
	}
	if got := call(t, issuer, "o3", TunnelService, "open", `{"instance_id":"plain","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["nope"]}]}`, nil); got.Error == nil || got.Error.Code != "invalid_argument" {
		t.Fatalf("method the instance does not serve: %+v", got)
	}
	host, frames := tunnelHost(t, r, "box-a", "", true)
	if _, refused := openTunnelVia(t, issuer, host, frames, fmt.Sprintf(request, "box-a"), false); errorReason(refused) != "tunnel_rejected" {
		t.Fatalf("refused offer: %+v", refused.Error)
	}
	opened := mustOpen(t, issuer, host, frames, fmt.Sprintf(request, "box-a"))
	client := clientConn(t, r, "Bearer "+opened.Credential)

	_ = host.Close(websocket.StatusNormalClosure, "")
	eventually(t, func() bool { return !r.Snapshot().Tunnels[0].Online })
	if got := call(t, client, "c1", testService, "echo", `{}`, nil); got.Error == nil || got.Error.Code != "unavailable" || !got.Error.Retryable || errorReason(got) != "instance_offline" {
		t.Fatalf("offline target: %+v", got.Error)
	}
	host, frames = tunnelHost(t, r, "box-a", "", true)
	resumed := next(t, frames)
	if resumed.Method != "offer" || !strings.Contains(string(resumed.Payload), `"resumed":true`) {
		t.Fatalf("re-offer: %+v", resumed)
	}
	send(t, host, frame{Kind: "call.result", CallID: resumed.CallID, Payload: json.RawMessage(`{"accept":true}`)})
	eventually(t, func() bool { return r.Snapshot().Tunnels[0].Online })
	openCall(t, client, "c2", testService, "echo", `{}`, nil)
	if routed := next(t, frames); routed.CallID != "c2" {
		t.Fatalf("resumed call: %+v", routed)
	}

	// A re-offer the instance refuses closes the tunnel and its connections.
	_ = host.Close(websocket.StatusNormalClosure, "")
	eventually(t, func() bool { return !r.Snapshot().Tunnels[0].Online })
	host, frames = tunnelHost(t, r, "box-a", "", true)
	resumed = next(t, frames)
	send(t, host, frame{Kind: "call.result", CallID: resumed.CallID, Payload: json.RawMessage(`{"accept":false}`)})
	eventually(t, func() bool { return len(r.Snapshot().Tunnels) == 0 })
}

func TestIssuerPermissionsAndInstanceBoundRegistration(t *testing.T) {
	auth := authFrom(t, map[string]any{
		"users": []map[string]any{
			{"username": "control", "password_hash": passwordHash(), "roles": []string{"client"},
				"call": []string{TunnelService + "/*", testService + "/echo", AuthService + "/*"}},
			{"username": "daemon", "password_hash": passwordHash(), "roles": []string{"server", "client"},
				"register": []string{testService, otherService}, "instance_ids": []string{"box-a", "box-b"}, "call": []string{AuthService + "/*", testService + "/echo"}},
			{"username": "viewer", "password_hash": passwordHash(), "roles": []string{"client"}, "call": []string{testService + "/*"}},
		},
		"api_keys": []map[string]any{{"id": "plane", "key_hash": strings.Repeat("0", 64), "roles": []string{"client"}, "call": []string{TunnelService + "/open"}}},
	})
	r := runningRouter(t, auth)
	daemon := basicHeader("daemon", "test-only-password")

	// Registration under an id outside instance_ids is refused.
	conn := dial(t, r, daemon)
	send(t, conn, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "x", InstanceID: "box-z"})
	_ = receive(t, conn)
	send(t, conn, frame{Kind: "server.register", InstanceID: "box-z", Services: []service{{Name: testService, Methods: []method{{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}}}}}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("foreign instance id: %v", err)
	}
	host, frames := tunnelHost(t, r, "box-a", daemon, true)

	// Token scopes narrow instance_ids within the issuer's.
	issuerOfTokens := clientConn(t, r, daemon)
	for _, c := range []struct{ scope, code string }{
		{`{"service":"test.v1.Echo","register":true,"instance_ids":["box-z"]}`, "permission_denied"},
		{`{"service":"test.v1.Echo","methods":["echo"],"instance_ids":["box-a"]}`, "invalid_argument"},
	} {
		if got := call(t, issuerOfTokens, "t-"+c.code, AuthService, "issue_token", `{"ttl_seconds":60,"scopes":[`+c.scope+`]}`, nil); got.Error == nil || got.Error.Code != c.code {
			t.Fatalf("token scope %s: %+v", c.scope, got)
		}
	}
	inherited := call(t, issuerOfTokens, "t-inherit", AuthService, "issue_token", `{"ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","register":true}]}`, nil)
	var effective IssueTokenResult
	if err := json.Unmarshal(inherited.Payload, &effective); err != nil || len(effective.Scopes) != 1 ||
		strings.Join(effective.Scopes[0].InstanceIDs, ",") != "box-a,box-b" {
		t.Fatalf("issue_token reports the inherited instance_ids: %s", inherited.Payload)
	}
	issued := call(t, issuerOfTokens, "t-ok", AuthService, "issue_token", `{"ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","register":true,"instance_ids":["box-b"]}]}`, nil)
	var token IssueTokenResult
	_ = json.Unmarshal(issued.Payload, &token)
	both := call(t, issuerOfTokens, "t-both", AuthService, "issue_token", `{"ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"],"register":true,"instance_ids":["box-b"]}]}`, nil)
	var bound IssueTokenResult
	_ = json.Unmarshal(both.Payload, &bound)
	who := clientConn(t, r, "Bearer "+bound.Token)
	if got := call(t, who, "who", AuthService, "whoami", `{}`, nil); !strings.Contains(string(got.Payload), `"instance_ids":["box-b"]`) {
		t.Fatalf("whoami on a token bound by its scope: %s", got.Payload)
	}
	tokenConn := dial(t, r, "Bearer "+token.Token)
	send(t, tokenConn, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "x", InstanceID: "box-a"})
	_ = receive(t, tokenConn)
	send(t, tokenConn, frame{Kind: "server.register", InstanceID: "box-a", Services: []service{{Name: testService, Methods: []method{{Name: "echo", Stream: "unary", Balance: balance{Kind: "round_robin"}}}}}})
	if _, _, err := tokenConn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("token registering a foreign id: %v", err)
	}

	control := clientConn(t, r, basicHeader("control", "test-only-password"))
	if got := call(t, control, "wide", TunnelService, "open", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`, nil); got.Error == nil || got.Error.Code != "permission_denied" {
		t.Fatalf("scope beyond the issuer: %+v", got)
	}
	viewer := clientConn(t, r, basicHeader("viewer", "test-only-password"))
	if got := call(t, viewer, "no-acl", TunnelService, "open", `{}`, nil); got.Error == nil || got.Error.Code != "permission_denied" {
		t.Fatalf("issuer without the ACL: %+v", got)
	}
	opened := mustOpen(t, control, host, frames, `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}],"max_connections":1}`)
	if got := call(t, viewer, "foreign-revoke", TunnelService, "revoke", `{"tunnel_id":"`+opened.TunnelID+`"}`, nil); got.Error == nil {
		t.Fatalf("revoke without the ACL: %+v", got)
	}
	_ = clientConn(t, r, "Bearer "+opened.Credential)
	header := http.Header{"Authorization": {"Bearer " + opened.Credential}}
	if _, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", r.Ready().Port), &websocket.DialOptions{HTTPHeader: header}); err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("max_connections exceeded: %v", err)
	}
}

func TestTunnelOverHTTPAndHelloCredentials(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	_, _ = tunnelHost(t, r, "box-b", "", true)
	issuer := clientConn(t, r, "")
	opened := mustOpen(t, issuer, host, frames, `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)

	request, _ := http.NewRequest(http.MethodPost, httpURL(r, "/v1/call/"+testService+"/echo"), strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+opened.Credential)
	request.Header.Set("MeshCall-Meta-Meshcall-Tunnel-Principal", "forged")
	done := make(chan *http.Response, 1)
	go func() {
		resp, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Error(err)
		}
		done <- resp
	}()
	routed := next(t, frames)
	if !strings.Contains(string(routed.Metadata), `"meshcall-tunnel-principal":"p"`) || routed.InstanceID != "box-a" {
		t.Fatalf("HTTP tunnel call: %s", routed.raw)
	}
	send(t, host, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"ok":1}`)})
	if resp := <-done; resp == nil || resp.StatusCode != 200 {
		t.Fatalf("HTTP status: %v", resp)
	}

	get, _ := http.NewRequest(http.MethodGet, httpURL(r, "/v1/openapi.json"), nil)
	get.Header.Set("Authorization", "Bearer "+opened.Credential)
	resp, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "/v1/call/test.v1.Echo/echo") || strings.Contains(string(body), "download") || strings.Contains(string(body), otherService) {
		t.Fatalf("OpenAPI view: %s", body)
	}

	// Credentials in hello for peers that cannot set the header.
	conn := dial(t, r, "")
	send(t, conn, frame{Kind: "hello", Protocol: Protocol, Role: "client", PeerID: "browser", Authorization: "Bearer " + opened.Credential})
	if got := receive(t, conn); got.Kind != "hello.ack" {
		t.Fatalf("hello credentials: %+v", got)
	}
	who := call(t, conn, "who", AuthService, "whoami", `{}`, nil)
	if !strings.Contains(string(who.Payload), opened.TunnelID) {
		t.Fatalf("whoami via hello credentials: %s", who.Payload)
	}
	bad := dial(t, r, "")
	send(t, bad, frame{Kind: "hello", Protocol: Protocol, Role: "client", PeerID: "browser", Authorization: "Bearer mtun_wrong"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := bad.Read(ctx); websocket.CloseStatus(err) != StatusUnauthenticated {
		t.Fatalf("bad hello credentials: %v", err)
	}
	twice := dial(t, r, "Bearer "+opened.Credential)
	send(t, twice, frame{Kind: "hello", Protocol: Protocol, Role: "client", PeerID: "browser", Authorization: "Bearer " + opened.Credential})
	if _, _, err := twice.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("credentials twice: %v", err)
	}
}

func TestIssuerGivingUpLeavesNoTunnel(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	issuer := clientConn(t, r, "")
	data, _ := json.Marshal(map[string]any{"kind": "call.open", "call_id": "o1", "service": TunnelService, "method": "open",
		"payload": json.RawMessage(`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)})
	_ = issuer.Write(context.Background(), websocket.MessageText, data)
	offer := next(t, frames)
	send(t, issuer, frame{Kind: "call.cancel", CallID: "o1"})
	time.Sleep(50 * time.Millisecond)
	send(t, host, frame{Kind: "call.result", CallID: offer.CallID, Payload: json.RawMessage(`{"accept":true}`)})
	if closed := next(t, frames); closed.Method != "closed" || !strings.Contains(string(closed.Payload), "abandoned") {
		t.Fatalf("abandoned offer: %+v", closed)
	}
	if len(r.Snapshot().Tunnels) != 0 {
		t.Fatal("abandoned tunnel kept")
	}
}

func TestBrowserWebSocketsFollowTheCORSAllowlist(t *testing.T) {
	r, err := Start(Config{HTTPCORSOrigins: []string{"https://app.example"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	for origin, allowed := range map[string]bool{"https://app.example": true, "https://evil.example": false} {
		header := http.Header{"Origin": {origin}}
		conn, resp, err := websocket.Dial(context.Background(), fmt.Sprintf("ws://127.0.0.1:%d", r.Ready().Port), &websocket.DialOptions{HTTPHeader: header})
		if (err == nil) != allowed {
			t.Fatalf("origin %s: allowed=%v, err=%v", origin, allowed, err)
		}
		if conn != nil {
			_ = conn.CloseNow()
		}
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
	}
}

func TestEndToEndTunnelRelaysSealedCallsOnly(t *testing.T) {
	r := runningRouter(t, nil)
	host, frames := tunnelHost(t, r, "box-a", "", true)
	issuer := clientConn(t, r, "")
	const key = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8" // 32 bytes
	if got := call(t, issuer, "bad-key", TunnelService, "open", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,
		"scopes":[{"service":"test.v1.Echo","methods":["echo"]}],"e2e_key":"short"}`, nil); got.Error == nil || got.Error.Code != "invalid_argument" {
		t.Fatalf("a malformed e2e_key: %+v", got)
	}
	offer, result := openTunnelVia(t, issuer, host, frames, `{"instance_id":"box-a","principal":"user:alice","ttl_seconds":60,
		"scopes":[{"service":"test.v1.Echo","methods":["echo"]}],"e2e_key":"`+key+`"}`, true)
	var offered, opened map[string]any
	_ = json.Unmarshal(offer.Payload, &offered)
	_ = json.Unmarshal(result.Payload, &opened)
	if offered["e2e_key"] != key || opened["e2e_key"] != key {
		t.Fatalf("the pinned key travels in the offer and the result: %s / %s", offer.Payload, result.Payload)
	}
	// The credential says it is end to end; the offer binds its digest, never the credential.
	credential := opened["credential"].(string)
	digest := sha256.Sum256([]byte(credential))
	if !strings.HasPrefix(credential, "mtun_e2e.") || offered["credential_digest"] != hex.EncodeToString(digest[:]) || strings.Contains(string(offer.Payload), credential) {
		t.Fatalf("an end-to-end credential and its offer: %s / %s", credential, offer.Payload)
	}
	plainOffer, plainResult := openTunnelVia(t, issuer, host, frames, `{"instance_id":"box-a","principal":"user:p","ttl_seconds":60,
		"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`, true)
	if strings.Contains(string(plainResult.Payload), "mtun_e2e.") || strings.Contains(string(plainResult.Payload), "e2e.") || strings.Contains(string(plainOffer.Payload), "credential_digest") {
		t.Fatalf("a plain tunnel: %s / %s", plainResult.Payload, plainOffer.Payload)
	}
	// The instance's end-to-end reason reaches the issuer.
	data, _ := json.Marshal(map[string]any{"kind": "call.open", "call_id": "open-mismatch", "service": TunnelService, "method": "open",
		"payload": json.RawMessage(`{"instance_id":"box-a","principal":"user:x","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}],"e2e_key":"` + key + `"}`)})
	if err := issuer.Write(context.Background(), websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
	refusedOffer := next(t, frames)
	send(t, host, frame{Kind: "call.result", CallID: refusedOffer.CallID, Payload: json.RawMessage(`{"accept":false,"reason":"e2e_key_mismatch"}`)})
	if refused := receive(t, issuer); refused.Error == nil || refused.Error.Code != "permission_denied" || !strings.Contains(refused.Error.Message, "e2e_key") {
		t.Fatalf("a refusal for a key mismatch: %+v", refused.Error)
	}
	client := clientConn(t, r, "Bearer "+credential)

	// The handshake is routed to the target with the tunnel's identity.
	openCall(t, client, "hs", TunnelHostService, "handshake", `{"message":"m1"}`, nil)
	routed := next(t, frames)
	var metadata map[string]string
	_ = json.Unmarshal(routed.Metadata, &metadata)
	if routed.Service != TunnelHostService || routed.Method != "handshake" || metadata[tunnelIDKey] != opened["tunnel_id"] {
		t.Fatalf("handshake routing: %s", routed.raw)
	}
	send(t, host, frame{Kind: "call.result", CallID: "hs", Payload: json.RawMessage(`{"message":"m2"}`)})
	if got := receive(t, client); got.Kind != "call.result" {
		t.Fatalf("handshake answer: %+v", got)
	}

	// Plain calls are refused; sealed ones pass through untouched, and are
	// never deduplicated.
	if got := call(t, client, "plain", testService, "echo", `{"x":1}`, nil); errorReason(got) != "tunnel_e2e_required" {
		t.Fatalf("a plain call on an E2E tunnel: %+v", got)
	}
	for _, id := range []string{"s1", "s2"} {
		openCall(t, client, id, testService, "echo", `null`, map[string]any{"e2e_session": "abcd", "sealed": "c2VhbGVk", "idempotency_key": "k"})
		routed = next(t, frames)
		var fields map[string]any
		_ = json.Unmarshal(routed.raw, &fields)
		if routed.CallID != id || fields["sealed"] != "c2VhbGVk" || fields["e2e_session"] != "abcd" {
			t.Fatalf("sealed call: %s", routed.raw)
		}
		send(t, host, frame{Kind: "call.result", CallID: id, Payload: json.RawMessage(`null`), Sealed: "cmVzdWx0"})
		if got := receive(t, client); got.Kind != "call.result" || got.Sealed != "cmVzdWx0" {
			t.Fatalf("sealed result: %s", got.raw)
		}
	}
	// Other TunnelHost methods stay out of reach.
	if got := call(t, client, "offer", TunnelHostService, "offer", `{}`, nil); got.Error == nil {
		t.Fatalf("TunnelHost/offer from a tunnel: %+v", got)
	}
	request, _ := http.NewRequest(http.MethodPost, httpURL(r, "/v1/call/"+testService+"/echo"), strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+opened["credential"].(string))
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "tunnel_e2e_required") {
		t.Fatalf("HTTP on an E2E tunnel: %d %s", resp.StatusCode, body)
	}
}

func TestTunnelOpenIntersectScopes(t *testing.T) {
	auth := authFrom(t, map[string]any{
		"users": []map[string]any{
			{"username": "admin", "password_hash": passwordHash(), "roles": []string{"client", "server"},
				"register": []string{"*"}, "call": []string{"*"}},
			{"username": "limited", "password_hash": passwordHash(), "roles": []string{"client"},
				"call": []string{TunnelService + "/*", testService + "/echo", "missing.v1.Allowed/*"}},
		},
	})
	r := runningRouter(t, auth)
	adminHeader := basicHeader("admin", "test-only-password")
	limitedHeader := basicHeader("limited", "test-only-password")

	host, frames := tunnelHost(t, r, "box-a", adminHeader, true)

	// Register a second instance whose single service exposes zero methods.
	emptyHost := dial(t, r, adminHeader)
	send(t, emptyHost, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: "box-empty", InstanceID: "box-empty", Capabilities: []string{TunnelCapability}})
	if got := receive(t, emptyHost); got.Kind != "hello.ack" {
		t.Fatalf("hello emptyHost: %+v", got)
	}
	send(t, emptyHost, frame{Kind: "server.register", InstanceID: "box-empty", Services: []service{{Name: "empty.v1.Zero", Methods: []method{}}}})
	if got := receive(t, emptyHost); got.Kind != "server.register.ack" {
		t.Fatalf("register emptyHost: %+v", got)
	}

	admin := clientConn(t, r, adminHeader)
	limited := clientConn(t, r, limitedHeader)

	// Default (intersect_scopes omitted or false) preserves strict invalid_argument rejection.
	for _, req := range []string{
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["*"]},{"service":"missing.v1.Svc","methods":["*"]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":false,"scopes":[{"service":"test.v1.Echo","methods":["echo","missing"]}]}`,
	} {
		if got := call(t, admin, "strict-"+randomHex(4), TunnelService, "open", req, nil); got.Error == nil || got.Error.Code != "invalid_argument" {
			t.Fatalf("strict open should reject with invalid_argument: %+v", got)
		}
	}

	// Wildcard scopes intersect cleanly: registered services stay ["*"], missing services drop.
	wildOffer, wildRes := openTunnelVia(t, admin, host, frames, `{
		"instance_id":"box-a","principal":"user:wild","ttl_seconds":60,"intersect_scopes":true,
		"scopes":[
			{"service":"test.v1.Echo","methods":["*"]},
			{"service":"missing.v1.Svc","methods":["*"]},
			{"service":"test.v1.Other","methods":["*","nonexistent"]}
		]
	}`, true)
	if wildRes.Kind != "call.result" {
		t.Fatalf("wildcard intersect open: %+v", wildRes.Error)
	}
	var offered struct {
		Scopes []TunnelScope `json:"scopes"`
	}
	var opened openedTunnel
	_ = json.Unmarshal(wildOffer.Payload, &offered)
	_ = json.Unmarshal(wildRes.Payload, &opened)
	wantWild := []TunnelScope{
		{Service: testService, Methods: []string{"*"}},
		{Service: otherService, Methods: []string{"*"}},
	}
	if fmt.Sprint(offered.Scopes) != fmt.Sprint(wantWild) || fmt.Sprint(opened.Scopes) != fmt.Sprint(wantWild) {
		t.Fatalf("wildcard effective scopes mismatch: offer=%+v result=%+v want=%+v", offered.Scopes, opened.Scopes, wantWild)
	}

	// Explicit method allowlist intersects, preserves order, deduplicates, and drops unmatched services.
	explicitOffer, explicitRes := openTunnelVia(t, admin, host, frames, `{
		"instance_id":"box-a","principal":"user:collab","ttl_seconds":60,"intersect_scopes":true,
		"scopes":[
			{"service":"missing.v1.Svc","methods":["read"]},
			{"service":"test.v1.Echo","methods":["echo","nonexistent","echo"]},
			{"service":"test.v1.Other","methods":["not_served"]}
		]
	}`, true)
	if explicitRes.Kind != "call.result" {
		t.Fatalf("explicit intersect open: %+v", explicitRes.Error)
	}
	var offeredExplicit struct {
		Scopes []TunnelScope `json:"scopes"`
	}
	var openedExplicit openedTunnel
	_ = json.Unmarshal(explicitOffer.Payload, &offeredExplicit)
	_ = json.Unmarshal(explicitRes.Payload, &openedExplicit)
	wantExplicit := []TunnelScope{{Service: testService, Methods: []string{"echo"}}}
	if fmt.Sprint(offeredExplicit.Scopes) != fmt.Sprint(wantExplicit) || fmt.Sprint(openedExplicit.Scopes) != fmt.Sprint(wantExplicit) {
		t.Fatalf("explicit effective scopes mismatch: offer=%+v result=%+v want=%+v", offeredExplicit.Scopes, openedExplicit.Scopes, wantExplicit)
	}

	// Tunnel client enforces intersected scopes on calls and Registry view.
	tunClient := clientConn(t, r, "Bearer "+openedExplicit.Credential)
	openCall(t, tunClient, "ok-echo", testService, "echo", `{}`, nil)
	routed := next(t, frames)
	send(t, host, frame{Kind: "call.result", CallID: routed.CallID, Payload: json.RawMessage(`{"ok":true}`)})
	if got := receive(t, tunClient); got.Kind != "call.result" {
		t.Fatalf("allowed echo failed: %+v", got)
	}
	if denied := call(t, tunClient, "deny-dl", testService, "download", `{}`, nil); denied.Error == nil || denied.Error.Code != "permission_denied" || errorReason(denied) != "tunnel_scope" {
		t.Fatalf("unmatched method should be denied: %+v", denied)
	}
	if denied := call(t, tunClient, "deny-other", otherService, "ping", `{}`, nil); denied.Error == nil || denied.Error.Code != "permission_denied" || errorReason(denied) != "tunnel_scope" {
		t.Fatalf("unmatched service should be denied: %+v", denied)
	}

	// Empty intersection returns non-retryable unavailable / no_matching_scopes with instance_id.
	for _, tc := range []struct{ name, req, wantInst string }{
		{"no matching service", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"missing.v1.Svc","methods":["*"]}]}`, "box-a"},
		{"no matching method", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["nope"]}]}`, "box-a"},
		{"zero-method service", `{"instance_id":"box-empty","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"empty.v1.Zero","methods":["*"]}]}`, "box-empty"},
	} {
		got := call(t, admin, "empty-"+randomHex(4), TunnelService, "open", tc.req, nil)
		if got.Error == nil || got.Error.Code != "unavailable" || got.Error.Retryable || errorReason(got) != "no_matching_scopes" {
			t.Fatalf("%s: want non-retryable unavailable/no_matching_scopes, got %+v", tc.name, got.Error)
		}
		var details map[string]any
		_ = json.Unmarshal(got.Error.Details, &details)
		if details["source"] != "router" || details["instance_id"] != tc.wantInst {
			t.Fatalf("%s details: %s", tc.name, got.Error.Details)
		}
	}

	// Syntax validation still rejects malformed scopes with invalid_argument.
	for _, bad := range []string{
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"","methods":["*"]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"*","methods":["*"]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"meshcall.router.v1.Registry","methods":["*"]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["echo"]},{"service":"test.v1.Echo","methods":["download"]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":[]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["bad/method"]}]}`,
		`{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["e*"]}]}`,
	} {
		if got := call(t, admin, "bad-"+randomHex(4), TunnelService, "open", bad, nil); got.Error == nil || got.Error.Code != "invalid_argument" {
			t.Fatalf("malformed scope %s: got %+v", bad, got)
		}
	}

	// Permission red line: unauthorized scopes NEVER get silently dropped and always fail permission_denied.
	for _, tc := range []struct{ name, req string }{
		{"wildcard beyond issuer", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["*"]}]}`},
		{"unpermitted served method", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["echo","download"]}]}`},
		{"unpermitted served service", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["echo"]},{"service":"test.v1.Other","methods":["ping"]}]}`},
		{"unpermitted absent service", `{"instance_id":"box-a","principal":"p","ttl_seconds":60,"intersect_scopes":true,"scopes":[{"service":"test.v1.Echo","methods":["echo"]},{"service":"secret.v1.Nope","methods":["*"]}]}`},
	} {
		if got := call(t, limited, "perm-"+randomHex(4), TunnelService, "open", tc.req, nil); got.Error == nil || got.Error.Code != "permission_denied" {
			t.Fatalf("%s: want permission_denied, got %+v", tc.name, got)
		}
	}

	// Restricted issuer requesting only scopes within its ACL intersects cleanly.
	_, limitedRes := openTunnelVia(t, limited, host, frames, `{
		"instance_id":"box-a","principal":"user:ok","ttl_seconds":60,"intersect_scopes":true,
		"scopes":[
			{"service":"test.v1.Echo","methods":["echo"]},
			{"service":"missing.v1.Allowed","methods":["*"]}
		]
	}`, true)
	if limitedRes.Kind != "call.result" {
		t.Fatalf("limited issuer allowed intersect: %+v", limitedRes.Error)
	}
	var openedLimited openedTunnel
	_ = json.Unmarshal(limitedRes.Payload, &openedLimited)
	if fmt.Sprint(openedLimited.Scopes) != fmt.Sprint(wantExplicit) {
		t.Fatalf("limited issuer scopes: %+v, want %+v", openedLimited.Scopes, wantExplicit)
	}
}

func TestTunnelListFiltering(t *testing.T) {
	r := runningRouter(t, nil)
	hostA, framesA := tunnelHost(t, r, "box-a", "", true)
	hostB, framesB := tunnelHost(t, r, "box-b", "", true)
	issuer := clientConn(t, r, "")

	t1 := mustOpen(t, issuer, hostA, framesA, `{"instance_id":"box-a","principal":"user:alice","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)
	t2 := mustOpen(t, issuer, hostA, framesA, `{"instance_id":"box-a","principal":"user:bob","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)
	t3 := mustOpen(t, issuer, hostB, framesB, `{"instance_id":"box-b","principal":"user:alice","ttl_seconds":60,"scopes":[{"service":"test.v1.Echo","methods":["echo"]}]}`)

	listIDs := func(payload string) []string {
		res := call(t, issuer, "list-"+randomHex(4), TunnelService, "list", payload, nil)
		if res.Error != nil {
			t.Fatalf("list %s: %+v", payload, res.Error)
		}
		var out struct {
			Tunnels []TunnelInfo `json:"tunnels"`
		}
		if err := json.Unmarshal(res.Payload, &out); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(out.Tunnels))
		for _, info := range out.Tunnels {
			ids = append(ids, info.TunnelID)
		}
		return ids
	}

	if got := listIDs(`{}`); len(got) != 3 {
		t.Fatalf("list all: got %v (want 3: %s, %s, %s)", got, t1.TunnelID, t2.TunnelID, t3.TunnelID)
	}
	if got := listIDs(`{"instance_id":"box-a"}`); len(got) != 2 {
		t.Fatalf("list by instance_id: got %v, want 2", got)
	}
	if got := listIDs(`{"principal":"user:alice"}`); len(got) != 2 {
		t.Fatalf("list by principal: got %v, want 2", got)
	}
	if got := listIDs(`{"instance_id":"box-a","principal":"user:alice"}`); len(got) != 1 || got[0] != t1.TunnelID {
		t.Fatalf("list by both: got %v, want [%s]", got, t1.TunnelID)
	}
	if got := listIDs(`{"instance_id":"box-none"}`); len(got) != 0 {
		t.Fatalf("list unmatched: got %v, want []", got)
	}
	if bad := call(t, issuer, "list-bad", TunnelService, "list", `{"unknown":true}`, nil); bad.Error == nil || bad.Error.Code != "invalid_argument" {
		t.Fatalf("list unknown field: %+v", bad)
	}
}
