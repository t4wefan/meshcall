package meshcall

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestFilterDiscoveredEndpoints(t *testing.T) {
	payload := json.RawMessage(`{
		"endpoints":[
			{"url":"wss://edge1.example:8765","node":"n1"},
			{"url":"wss://edge1-alt.example:8765","node":"n1"},
			{"url":"ws://insecure.example:8765","node":"n2"},
			{"url":"unix:///tmp/ignore.sock","node":"n3"},
			{"url":"wss://edge2.example:8765","node":"n2"},
			{"url":"wss://edge2.example:8765","node":"n2"},
			{"url":"wss://edge3.example:8765","node":"n3"}
		],
		"refresh_after_seconds":15
	}`)
	others, refresh, ok := filterDiscoveredEndpoints("wss://edge1.example:8765", payload)
	if !ok || refresh != 15*time.Second {
		t.Fatalf("ok=%v refresh=%v", ok, refresh)
	}
	if len(others) != 2 || others[0].text != "wss://edge2.example:8765" || others[1].text != "wss://edge3.example:8765" {
		t.Fatalf("filtered wss:// others = %+v", others)
	}

	// Non-TLS connection allows ws:// alternates too.
	othersWS, _, ok := filterDiscoveredEndpoints("ws://edge1.example:8765", json.RawMessage(`{
		"endpoints":[
			{"url":"ws://edge1.example:8765","node":"n1"},
			{"url":"ws://edge2.example:8765","node":"n2"},
			{"url":"wss://edge3.example:8765","node":"n3"}
		],
		"refresh_after_seconds":0
	}`))
	if !ok || len(othersWS) != 2 || othersWS[0].text != "ws://edge2.example:8765" || othersWS[1].text != "wss://edge3.example:8765" {
		t.Fatalf("filtered ws:// others = %+v", othersWS)
	}
}

func startFakeEdge(t *testing.T, endpointsFunc func() []discoveredEndpointInfo) (func(), string) {
	t.Helper()
	var mu sync.Mutex
	conns := map[*websocket.Conn]struct{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns[ws] = struct{}{}
		mu.Unlock()
		defer func() {
			mu.Lock()
			delete(conns, ws)
			mu.Unlock()
			_ = ws.CloseNow()
		}()
		var instID string
		for {
			_, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var f map[string]any
			if json.Unmarshal(data, &f) != nil {
				return
			}
			switch f["kind"] {
			case "hello":
				instID, _ = f["instance_id"].(string)
				ack, _ := json.Marshal(map[string]any{"kind": "hello.ack", "protocol": Protocol, "connection_id": "c1"})
				_ = ws.Write(r.Context(), websocket.MessageText, ack)
			case "server.register":
				ack, _ := json.Marshal(map[string]any{"kind": "server.register.ack", "instance_id": instID})
				_ = ws.Write(r.Context(), websocket.MessageText, ack)
			case "ping":
				pong, _ := json.Marshal(map[string]any{"kind": "pong", "nonce": f["nonce"]})
				_ = ws.Write(r.Context(), websocket.MessageText, pong)
			case "call.open":
				if f["service"] == routerEndpointsService && f["method"] == "list" {
					payload, _ := json.Marshal(discoveredEndpointsResponse{
						Endpoints:           endpointsFunc(),
						RefreshAfterSeconds: 60,
					})
					res, _ := json.Marshal(map[string]any{"kind": "call.result", "call_id": f["call_id"], "payload": json.RawMessage(payload)})
					_ = ws.Write(r.Context(), websocket.MessageText, res)
					continue
				}
				res, _ := json.Marshal(map[string]any{"kind": "call.result", "call_id": f["call_id"], "payload": map[string]any{"ok": true}})
				_ = ws.Write(r.Context(), websocket.MessageText, res)
			}
		}
	}))
	stop := func() {
		mu.Lock()
		for c := range conns {
			_ = c.CloseNow()
		}
		mu.Unlock()
		srv.CloseClientConnections()
		srv.Close()
	}
	t.Cleanup(stop)
	return stop, "ws://" + srv.Listener.Addr().String()
}

func TestClientAndServerAutoFailoverToDiscoveredEndpoints(t *testing.T) {
	var urlA, urlB string
	_, urlB = startFakeEdge(t, func() []discoveredEndpointInfo {
		return []discoveredEndpointInfo{{URL: urlB, Node: "nb"}}
	})
	stopA, urlA := startFakeEdge(t, func() []discoveredEndpointInfo {
		return []discoveredEndpointInfo{{URL: urlA, Node: "na"}, {URL: urlB, Node: "nb"}}
	})

	// Client configured ONLY with urlA connects to A, discovers B, then fails over to B when A goes down.
	client, err := NewClient(ClientOptions{
		Reconnect: ReconnectPolicy{InitialDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond},
	}, urlA)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, _, err := client.unaryRaw(ctx, "demo.v1.Echo", "ping", json.RawMessage(`{}`), nil)
	if err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("initial call via A: %s (%v)", out, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.Lock()
		n := len(client.discovered)
		client.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Server configured ONLY with urlA connects to A and discovers B too.
	type pingOut struct {
		OK bool `json:"ok"`
	}
	svc := NewService("demo.v1.Echo")
	HandleUnary(svc, "ping", func(ctx *Context, req struct{}) (pingOut, error) {
		return pingOut{OK: true}, nil
	})
	server, err := NewServer(ServerOptions{
		Services:  []*Service{svc},
		Reconnect: ReconnectPolicy{InitialDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := server.ConnectRouter(ctx, urlA); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		server.mu.Lock()
		n := len(server.links[0].discovered)
		server.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Stop edge A completely: both client and server must automatically reconnect to discovered edge B.
	stopA()
	// Wait until client notices A dropped so the next call triggers failover rather than racing readLoop.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.Lock()
		conn := client.conn
		client.mu.Unlock()
		if conn == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for client failover call to succeed on B.
	out2, _, err := client.unaryRaw(ctx, "demo.v1.Echo", "ping", json.RawMessage(`{}`), nil)
	if err != nil || string(out2) != `{"ok":true}` {
		t.Fatalf("failover call via discovered B: %s (%v)", out2, err)
	}
	client.mu.Lock()
	activeClientURL := client.activeURL
	client.mu.Unlock()
	if activeClientURL != urlB {
		t.Fatalf("client activeURL = %q, want %q", activeClientURL, urlB)
	}

	// Server must fail over its registration to edge B.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		server.mu.Lock()
		ep := server.links[0].endpoint.text
		connected := server.links[0].conn != nil
		server.mu.Unlock()
		if connected && ep == urlB {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("server did not fail over to discovered edge B (%s): %s", urlB, fmt.Sprint(server.links[0].endpoint.text))
}

var _ net.Conn
