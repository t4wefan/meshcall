package router

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/coder/websocket"
)

func TestRegistryShowsOnlyWhatTheCallerMayCall(t *testing.T) {
	config := map[string]any{"users": []map[string]any{
		{"username": "worker", "password_hash": passwordHash(), "roles": []string{"server"}, "register": []string{"*"}},
		{"username": "viewer", "password_hash": passwordHash(), "roles": []string{"client"},
			"call": []string{RegistryService + "/*", "public.v1.Docs/read"}},
	}}
	data, _ := json.Marshal(config)
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := LoadAuth(path)
	if err != nil {
		t.Fatal(err)
	}
	r := runningRouter(t, auth)
	contractOf := func(name string, methods ...string) json.RawMessage {
		entries := make([]map[string]any, 0, len(methods))
		for _, m := range methods {
			entries = append(entries, map[string]any{"name": m, "description": m + " does things"})
		}
		raw, _ := json.Marshal(map[string]any{"name": name, "version": "1", "methods": entries})
		return raw
	}
	register := func(id, name string, methods ...string) {
		conn := dial(t, r, basicHeader("worker", "test-only-password"))
		hello(t, conn, "server", id)
		ms := make([]method, 0, len(methods))
		for _, m := range methods {
			ms = append(ms, method{Name: m, Stream: "unary", Balance: balance{Kind: "round_robin"}})
		}
		send(t, conn, frame{Kind: "server.register", InstanceID: id, Services: []service{{Name: name, Methods: ms, Contract: contractOf(name, methods...)}}})
		if got := receive(t, conn); got.Kind != "server.register.ack" {
			t.Fatalf("register %s: %+v", name, got)
		}
	}
	register("docs", "public.v1.Docs", "read", "write")
	register("billing", "billing.v1.Invoices", "list")

	viewer := dial(t, r, basicHeader("viewer", "test-only-password"))
	hello(t, viewer, "client", "viewer")
	call := func(id, method, payload string) frame {
		send(t, viewer, frame{Kind: "call.open", CallID: id, Service: RegistryService, Method: method, Payload: json.RawMessage(payload)})
		return receive(t, viewer)
	}

	var listed struct {
		Services []struct {
			Name    string `json:"name"`
			Methods []struct {
				Name string `json:"name"`
			} `json:"methods"`
		} `json:"services"`
	}
	if err := json.Unmarshal(call("l", "list", `{}`).Payload, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Services) != 1 || listed.Services[0].Name != "public.v1.Docs" ||
		len(listed.Services[0].Methods) != 1 || listed.Services[0].Methods[0].Name != "read" {
		t.Fatalf("list leaked services or methods: %+v", listed)
	}

	described := call("d", "describe", `{"service":"public.v1.Docs"}`)
	var withContract struct {
		Contract struct {
			Methods []struct {
				Name string `json:"name"`
			} `json:"methods"`
		} `json:"contract"`
	}
	_ = json.Unmarshal(described.Payload, &withContract)
	if len(withContract.Contract.Methods) != 1 || withContract.Contract.Methods[0].Name != "read" {
		t.Fatalf("describe leaked contract entries: %s", described.Payload)
	}

	// A forbidden service and a missing one are indistinguishable.
	forbidden := call("f", "describe", `{"service":"billing.v1.Invoices"}`)
	missing := call("m", "describe", `{"service":"nothing.v1.Here"}`)
	normalise := func(f frame, name string) []byte {
		f.CallID, f.raw = "", nil
		return bytes.ReplaceAll(f.bytes(), []byte(name), []byte("SERVICE"))
	}
	if forbidden.Error == nil || !bytes.Equal(normalise(forbidden, "billing.v1.Invoices"), normalise(missing, "nothing.v1.Here")) {
		t.Fatalf("forbidden and missing differ:\n%s\n%s", forbidden.bytes(), missing.bytes())
	}

	// Calls stay symmetric too: permission is checked before existence.
	send(t, viewer, frame{Kind: "call.open", CallID: "c1", Service: "billing.v1.Invoices", Method: "list", Payload: json.RawMessage(`{}`)})
	a := receive(t, viewer)
	send(t, viewer, frame{Kind: "call.open", CallID: "c2", Service: "nothing.v1.Here", Method: "list", Payload: json.RawMessage(`{}`)})
	b := receive(t, viewer)
	if a.Error == nil || b.Error == nil || a.Error.Code != "permission_denied" || a.Error.Code != b.Error.Code || a.Error.Message != b.Error.Message {
		t.Fatalf("calls differ: %+v / %+v", a.Error, b.Error)
	}
	var _ *websocket.Conn
}

func TestRegistryDescribeInstance(t *testing.T) {
	auth := authFrom(t, map[string]any{"users": []map[string]any{
		{"username": "admin", "password_hash": passwordHash(), "roles": []string{"server", "client"},
			"register": []string{"*"}, "call": []string{"*"}},
		{"username": "viewer", "password_hash": passwordHash(), "roles": []string{"client"},
			"call": []string{RegistryService + "/*", "public.v1.Docs/read"}},
	}})
	r := runningRouter(t, auth)
	adminHeader := basicHeader("admin", "test-only-password")
	viewerHeader := basicHeader("viewer", "test-only-password")

	register := func(id string, caps []string, svcs ...service) *websocket.Conn {
		conn := dial(t, r, adminHeader)
		send(t, conn, frame{Kind: "hello", Protocol: Protocol, Role: "server", PeerID: id, InstanceID: id, Capabilities: caps})
		if got := receive(t, conn); got.Kind != "hello.ack" {
			t.Fatalf("hello %s: %+v", id, got)
		}
		send(t, conn, frame{Kind: "server.register", InstanceID: id, Services: svcs})
		if got := receive(t, conn); got.Kind != "server.register.ack" {
			t.Fatalf("register %s: %+v", id, got)
		}
		return conn
	}
	docsConn := register("docs-1", []string{TunnelCapability},
		service{Name: "public.v1.Docs", Targeted: true, Methods: []method{
			{Name: "write", Stream: "unary", Balance: balance{Kind: "round_robin"}},
			{Name: "read", Stream: "unary", Balance: balance{Kind: "round_robin"}},
		}},
		service{Name: "billing.v1.Invoices", Methods: []method{
			{Name: "list", Stream: "unary", Balance: balance{Kind: "round_robin"}},
		}},
	)
	_ = register("billing-1", nil, service{Name: "billing.v1.Invoices", Methods: []method{
		{Name: "list", Stream: "unary", Balance: balance{Kind: "round_robin"}},
	}})

	admin := clientConn(t, r, adminHeader)
	viewer := clientConn(t, r, viewerHeader)

	// Admin sees all services and methods (deterministically sorted) plus capabilities.
	full := call(t, admin, "a1", RegistryService, "describe_instance", `{"instance_id":"docs-1"}`, nil)
	if full.Error != nil {
		t.Fatalf("admin describe_instance: %+v", full.Error)
	}
	var detail RegistryInstanceDetail
	if err := json.Unmarshal(full.Payload, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ID != "docs-1" || detail.Draining || len(detail.Capabilities) != 1 || detail.Capabilities[0] != TunnelCapability ||
		len(detail.Services) != 2 || detail.Services[0].Name != "billing.v1.Invoices" || detail.Services[1].Name != "public.v1.Docs" ||
		len(detail.Services[1].Methods) != 2 || detail.Services[1].Methods[0].Name != "read" || detail.Services[1].Methods[1].Name != "write" {
		t.Fatalf("admin detail: %+v", detail)
	}

	// Viewer sees only permitted methods on docs-1.
	partial := call(t, viewer, "v1", RegistryService, "describe_instance", `{"instance_id":"docs-1"}`, nil)
	if partial.Error != nil {
		t.Fatalf("viewer describe_instance: %+v", partial.Error)
	}
	var vDetail RegistryInstanceDetail
	_ = json.Unmarshal(partial.Payload, &vDetail)
	if len(vDetail.Services) != 1 || vDetail.Services[0].Name != "public.v1.Docs" ||
		len(vDetail.Services[0].Methods) != 1 || vDetail.Services[0].Methods[0].Name != "read" {
		t.Fatalf("viewer leaked services or methods: %+v", vDetail)
	}

	// Forbidden instance and nonexistent instance return indistinguishable unavailable/instance_unknown errors.
	forbidden := call(t, viewer, "v-forbid", RegistryService, "describe_instance", `{"instance_id":"billing-1"}`, nil)
	missing := call(t, viewer, "v-miss", RegistryService, "describe_instance", `{"instance_id":"ghost-1"}`, nil)
	normalise := func(f frame, id string) []byte {
		f.CallID, f.raw = "", nil
		return bytes.ReplaceAll(f.bytes(), []byte(id), []byte("INST"))
	}
	if forbidden.Error == nil || forbidden.Error.Code != "unavailable" || forbidden.Error.Retryable || errorReason(forbidden) != "instance_unknown" ||
		!bytes.Equal(normalise(forbidden, "billing-1"), normalise(missing, "ghost-1")) {
		t.Fatalf("forbidden and missing differ:\n%s\n%s", forbidden.bytes(), missing.bytes())
	}

	// Tunnel connection sees only its own instance (scoped) and cannot probe another instance.
	frames := pump(t, docsConn)
	opened := mustOpen(t, admin, docsConn, frames, `{"instance_id":"docs-1","principal":"u","ttl_seconds":60,"scopes":[{"service":"public.v1.Docs","methods":["read"]}]}`)
	tun := clientConn(t, r, "Bearer "+opened.Credential)
	own := call(t, tun, "t-own", RegistryService, "describe_instance", `{"instance_id":"docs-1"}`, nil)
	if own.Error != nil {
		t.Fatalf("tunnel describe_instance own: %+v", own.Error)
	}
	var tDetail RegistryInstanceDetail
	_ = json.Unmarshal(own.Payload, &tDetail)
	if len(tDetail.Services) != 1 || len(tDetail.Services[0].Methods) != 1 || tDetail.Services[0].Methods[0].Name != "read" {
		t.Fatalf("tunnel describe_instance leaked: %+v", tDetail)
	}
	other := call(t, tun, "t-other", RegistryService, "describe_instance", `{"instance_id":"billing-1"}`, nil)
	if other.Error == nil || other.Error.Code != "unavailable" || errorReason(other) != "instance_unknown" {
		t.Fatalf("tunnel describe_instance foreign: %+v", other)
	}

	// Draining instance remains queryable with draining: true.
	send(t, docsConn, frame{Kind: "server.drain"})
	_ = next(t, frames) // server.drain.ack
	drained := call(t, admin, "a-drain", RegistryService, "describe_instance", `{"instance_id":"docs-1"}`, nil)
	var dDetail RegistryInstanceDetail
	_ = json.Unmarshal(drained.Payload, &dDetail)
	if !dDetail.Draining {
		t.Fatalf("draining instance not reported as draining: %+v", dDetail)
	}

	// Invalid requests return invalid_argument.
	for _, bad := range []string{`{}`, `{"instance_id":""}`, `{"instance_id":"docs-1","extra":1}`} {
		if got := call(t, admin, "bad-"+randomHex(4), RegistryService, "describe_instance", bad, nil); got.Error == nil || got.Error.Code != "invalid_argument" {
			t.Fatalf("bad describe_instance %s: %+v", bad, got)
		}
	}
}
