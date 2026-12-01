package meshcall_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

func TestEndToEndSealedTunnel(t *testing.T) {
	if os.Getenv("MESHCALL_ROUTER_BINARY") == "" {
		t.Skip("set MESHCALL_ROUTER_BINARY to run Router tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	router, err := meshcall.StartLocalRouter(ctx, meshcall.WithPort(0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = router.Stop() }()
	private, public, err := meshcall.GenerateE2EKey()
	if err != nil {
		t.Fatal(err)
	}
	if derived, _ := meshcall.E2EPublicKey(private); derived != public {
		t.Fatalf("E2EPublicKey: %s != %s", derived, public)
	}
	serve := func() *meshcall.RunningServer {
		box := meshcall.NewMesh(router).Mount(fixture(new(atomic.Int32)), meshcall.WithAcceptTunnels(nil), meshcall.WithRequireE2E())
		running, err := box.StartServing(ctx, meshcall.WithInstanceID("box-a"), meshcall.WithE2EPrivateKey(private))
		if err != nil {
			t.Fatal(err)
		}
		return running
	}
	running := serve()
	issuer := meshcall.NewMesh(router)
	defer func() { _ = issuer.Close() }()
	scopes := []meshcall.TunnelScope{{Service: "test.v1.Go"}}
	opened, err := issuer.Tunnels().Open(ctx, meshcall.OpenTunnelRequest{Instance: "box-a", Scopes: scopes, Principal: "user:alice", E2EKey: public})
	if err != nil || opened.E2EKey != public || !strings.HasPrefix(opened.Credential, "mtun_e2e.") {
		t.Fatalf("open: %v %+v", err, opened)
	}
	// The instance requires end-to-end tunnels for this mount: a plain offer is refused.
	_, err = issuer.Tunnels().Open(ctx, meshcall.OpenTunnelRequest{Instance: "box-a", Scopes: scopes, Principal: "user:plain"})
	if e, _ := meshcall.AsError(err); e == nil || e.Reason() != "tunnel_rejected" || !strings.Contains(e.Message, "end-to-end") {
		t.Fatalf("a plain offer to an instance requiring E2E: %v", err)
	}
	// A credential and a key must agree, before anything is sent.
	for name, opts := range map[string][]meshcall.MeshOption{
		"an E2E credential without a key": {meshcall.WithTunnel(opened.Credential)},
		"a key with a plain credential":   {meshcall.WithTunnel("mtun_plain"), meshcall.WithE2EKey(public)},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s was accepted", name)
				}
			}()
			meshcall.NewMesh(meshcall.NewRouter(router.URL()), opts...)
		}()
	}
	// An offer pinning a key the instance does not hold is refused.
	_, otherKey, _ := meshcall.GenerateE2EKey()
	_, err = issuer.Tunnels().Open(ctx, meshcall.OpenTunnelRequest{Instance: "box-a", Scopes: scopes, Principal: "p", E2EKey: otherKey})
	if e, _ := meshcall.AsError(err); e == nil || e.Reason() != "tunnel_rejected" {
		t.Fatalf("an offer pinning another key: %v", err)
	}

	client := meshcall.NewMesh(meshcall.NewRouter(router.URL()), meshcall.WithTunnel(opened.Credential), meshcall.WithE2EKey(public))
	defer func() { _ = client.Close() }()
	doubled, err := meshcall.Unary[Num, Num](ctx, client, "test.v1.Go", "double", Num{Value: 21})
	if err != nil || doubled.Value != 42 {
		t.Fatalf("sealed unary: %v %+v", err, doubled)
	}
	stream, err := meshcall.ServerStream[Num, Num](ctx, client, "test.v1.Go", "count", Num{Value: 5})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for item, err := range stream.All() {
		if err != nil || item.Value != n {
			t.Fatalf("sealed server stream item %d: %v %+v", n, err, item)
		}
		n++
	}
	if n != 5 {
		t.Fatalf("sealed server stream: %d items", n)
	}
	sum, err := meshcall.ClientStream[Num, Num, Num](ctx, client, "test.v1.Go", "sum", Num{Value: 1}, func(yield func(Num) bool) {
		for i := 1; i <= 3 && yield(Num{Value: i}); i++ {
		}
	})
	if err != nil || sum.Value != 7 {
		t.Fatalf("sealed client stream: %v %+v", err, sum)
	}
	chat, err := meshcall.Duplex[Text, Text, Text](ctx, client, "test.v1.Go", "echo", Text{Text: "> "})
	if err != nil {
		t.Fatal(err)
	}
	if err := chat.Send(Text{Text: "ls"}); err != nil {
		t.Fatal(err)
	}
	if got, err := chat.Recv(); err != nil || got.Text != "> ls" {
		t.Fatalf("sealed duplex: %v %+v", err, got)
	}
	_ = chat.CloseSend()
	// Application errors keep their code; the message travels sealed.
	_, err = meshcall.Unary[Num, Num](ctx, client, "test.v1.Go", "fail", Num{Value: 3})
	if e, _ := meshcall.AsError(err); e == nil || e.Code != "app.nope" || e.Message != "no" || e.Details["value"] != float64(3) {
		t.Fatalf("sealed error: %v", err)
	}

	// The Router's own services answer on an end-to-end connection: never sealed.
	if who, err := client.Auth().Whoami(ctx); err != nil || who.Tunnel == nil || who.Tunnel.E2EKey != public {
		t.Fatalf("whoami on an E2E connection: %v %+v", err, who)
	}
	if services, err := client.Registry().List(ctx); err != nil || len(services) != 1 {
		t.Fatalf("Registry on an E2E connection: %v %+v", err, services)
	}
	// A client pinning the wrong key cannot complete the handshake.
	wrong := meshcall.NewMesh(meshcall.NewRouter(router.URL()), meshcall.WithTunnel(opened.Credential), meshcall.WithE2EKey(otherKey))
	defer func() { _ = wrong.Close() }()
	_, err = meshcall.Unary[Num, Num](ctx, wrong, "test.v1.Go", "double", Num{Value: 1})
	if e, _ := meshcall.AsError(err); e == nil || e.Code != meshcall.CodeUnauthenticated || e.Reason() != "e2e_handshake_failed" {
		t.Fatalf("a wrong pinned key: %v", err)
	}

	// The instance restarts with the same key: it loses its sessions, the
	// Router re-offers the tunnel. A stream-only client is told once, then
	// handshakes again on its next call.
	_ = running.Close()
	running = serve()
	defer func() { _ = running.Close() }()
	deadline := time.Now().Add(10 * time.Second)
	sawUnknown := false
	for streamed := false; !streamed; {
		s, err := meshcall.ServerStream[Num, Num](ctx, client, "test.v1.Go", "count", Num{Value: 2})
		if err == nil {
			n, err = 0, nil
			for _, err = range s.All() {
				if err != nil {
					break
				}
				n++
			}
			streamed = err == nil && n == 2
		}
		if e, _ := meshcall.AsError(err); e != nil && e.Reason() == "e2e_session_unknown" {
			if sawUnknown {
				t.Fatalf("a stream after e2e_session_unknown still uses the stale session: %v", err)
			}
			sawUnknown = true
		}
		if !streamed && time.Now().After(deadline) {
			t.Fatalf("streams after the instance restarted: %v", err)
		}
		if !streamed {
			time.Sleep(100 * time.Millisecond)
		}
	}
	for {
		doubled, err = meshcall.Unary[Num, Num](ctx, client, "test.v1.Go", "double", Num{Value: 2})
		if err == nil {
			break
		}
		if e, _ := meshcall.AsError(err); time.Now().After(deadline) || (e != nil && e.Reason() == "e2e_session_unknown") {
			t.Fatalf("after the instance restarted: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if doubled.Value != 4 {
		t.Fatalf("after the restart: %+v", doubled)
	}
}

func TestE2EHandshakePreservesRetryableAndDeadlineErrors(t *testing.T) {
	if os.Getenv("MESHCALL_ROUTER_BINARY") == "" {
		t.Skip("set MESHCALL_ROUTER_BINARY to run Router tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	router, err := meshcall.StartLocalRouter(ctx, meshcall.WithPort(0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = router.Stop() }()

	private, public, err := meshcall.GenerateE2EKey()
	if err != nil {
		t.Fatal(err)
	}

	serveBox := func() *meshcall.RunningServer {
		box := meshcall.NewMesh(router).Mount(fixture(new(atomic.Int32)), meshcall.WithAcceptTunnels(nil))
		running, err := box.StartServing(ctx, meshcall.WithInstanceID("box-off"), meshcall.WithE2EPrivateKey(private))
		if err != nil {
			t.Fatal(err)
		}
		return running
	}

	running := serveBox()
	issuer := meshcall.NewMesh(router)
	defer func() { _ = issuer.Close() }()

	opened, err := issuer.Tunnels().Open(ctx, meshcall.OpenTunnelRequest{
		Instance:   "box-off",
		Principal:  "off-check",
		TTLSeconds: 60,
		E2EKey:     public,
		Scopes:     []meshcall.TunnelScope{{Service: "test.v1.Go"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Instance goes offline before handshake: retryable unavailable + stage=e2e_handshake.
	_ = running.Close()
	deadline := time.Now().Add(5 * time.Second)
	client := meshcall.NewMesh(meshcall.NewRouter(router.URL()), meshcall.WithTunnel(opened.Credential), meshcall.WithE2EKey(public))
	defer func() { _ = client.Close() }()

	for {
		_, err = meshcall.Unary[Num, Num](ctx, client, "test.v1.Go", "double", Num{Value: 1})
		e, ok := meshcall.AsError(err)
		if ok && e.Code == meshcall.CodeUnavailable && e.Retryable && e.Reason() == "instance_offline" && e.Details["stage"] == "e2e_handshake" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected retryable unavailable/instance_offline with stage=e2e_handshake, got %#v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Instance comes back: next call succeeds.
	running2 := serveBox()
	defer func() { _ = running2.Close() }()
	got, err := meshcall.Unary[Num, Num](ctx, client, "test.v1.Go", "double", Num{Value: 3})
	if err != nil || got.Value != 6 {
		t.Fatalf("recovery after offline handshake failed: got=%+v err=%v", got, err)
	}

	// Handshake timeout preserves deadline_exceeded with stage=e2e_handshake.
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var f map[string]any
			if json.Unmarshal(data, &f) == nil && f["kind"] == "hello" {
				ack, _ := json.Marshal(map[string]any{"kind": "hello.ack", "protocol": "meshcall/1", "connection_id": "silent"})
				_ = c.Write(r.Context(), websocket.MessageText, ack)
			}
		}
	}))
	defer silent.Close()
	silentURL := "ws" + strings.TrimPrefix(silent.URL, "http")
	timeoutClient := meshcall.NewMesh(
		meshcall.NewRouter(silentURL),
		meshcall.WithTunnel(opened.Credential),
		meshcall.WithE2EKey(public),
		meshcall.WithHandshakeTimeout(80*time.Millisecond),
	)
	defer func() { _ = timeoutClient.Close() }()
	_, err = meshcall.Unary[Num, Num](ctx, timeoutClient, "test.v1.Go", "double", Num{Value: 1})
	te, ok := meshcall.AsError(err)
	if !ok || te.Code != meshcall.CodeDeadlineExceeded || te.Details["stage"] != "e2e_handshake" {
		t.Fatalf("expected deadline_exceeded with stage=e2e_handshake, got %#v", err)
	}
}
