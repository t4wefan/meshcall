package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/t4wefan/meshcall/meshcall-router/internal/router"
)

const authDoc = `{"users":[{"username":"app","password_hash":"pbkdf2-sha256$600000$00112233445566778899aabbccddeeff$` +
	`00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff","roles":["client"]}]}`

func withFlags(t *testing.T, args ...string) *time.Duration {
	t.Helper()
	old := flag.CommandLine
	t.Cleanup(func() { flag.CommandLine = old })
	flag.CommandLine = flag.NewFlagSet("meshcall-router", flag.ContinueOnError)
	idle := flag.Duration("idle-timeout", 45*time.Second, "")
	flag.Int("max-connections", 10000, "")
	flag.Int("max-tokens", router.DefaultMaxTokens, "")
	flag.Int("max-tunnels", router.DefaultMaxTunnels, "")
	flag.Int("max-routes", router.DefaultMaxRoutes, "")
	flag.String("auth-file", "", "")
	if err := flag.CommandLine.Parse(args); err != nil {
		t.Fatal(err)
	}
	return idle
}

func TestEnvironmentFillsFlagsTheCommandLineDidNotSet(t *testing.T) {
	t.Setenv("MESHCALL_ROUTER_IDLE_TIMEOUT", "30s")
	idle := withFlags(t)
	if err := applyEnvironment(); err != nil || *idle != 30*time.Second {
		t.Fatalf("env not applied: %v %v", err, *idle)
	}
	// The command line wins.
	idle = withFlags(t, "--idle-timeout", "10s")
	if err := applyEnvironment(); err != nil || *idle != 10*time.Second {
		t.Fatalf("flag should win over env: %v %v", err, *idle)
	}
	// Capacity flags map to MESHCALL_ROUTER_MAX_* environment variables.
	t.Setenv("MESHCALL_ROUTER_MAX_TOKENS", "131072")
	t.Setenv("MESHCALL_ROUTER_MAX_TUNNELS", "100000")
	t.Setenv("MESHCALL_ROUTER_MAX_ROUTES", "200000")
	withFlags(t)
	if err := applyEnvironment(); err != nil {
		t.Fatalf("capacity env: %v", err)
	}
	for name, want := range map[string]string{
		"max-tokens":  "131072",
		"max-tunnels": "100000",
		"max-routes":  "200000",
	} {
		if got := flag.CommandLine.Lookup(name).Value.String(); got != want {
			t.Fatalf("--%s = %s, want %s", name, got, want)
		}
	}
	// A bad value names the variable.
	t.Setenv("MESHCALL_ROUTER_MAX_CONNECTIONS", "lots")
	withFlags(t)
	if err := applyEnvironment(); err == nil || !strings.Contains(err.Error(), "MESHCALL_ROUTER_MAX_CONNECTIONS") {
		t.Fatalf("expected an error naming the variable, got %v", err)
	}
}

func TestAuthFromAFileOrInlineButNotBoth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(authDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	if auth, err := loadAuth(path); err != nil || auth == nil {
		t.Fatalf("file: %v", err)
	}
	t.Setenv("MESHCALL_ROUTER_AUTH", authDoc)
	if auth, err := loadAuth(""); err != nil || auth == nil {
		t.Fatalf("inline: %v", err)
	}
	if _, err := loadAuth(path); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected a conflict error, got %v", err)
	}
	t.Setenv("MESHCALL_ROUTER_AUTH", `{"users": []}`)
	if _, err := loadAuth(""); err == nil || !strings.Contains(err.Error(), "MESHCALL_ROUTER_AUTH") {
		t.Fatalf("expected an error naming the variable, got %v", err)
	}
	var _ *router.Auth
}

func TestLoadClusterValidation(t *testing.T) {
	if cfg, store, err := loadCluster(clusterOptions{}, false); err != nil || cfg != nil || store != nil {
		t.Fatalf("disabled: cfg=%v store=%v err=%v", cfg, store, err)
	}
	if _, _, err := loadCluster(clusterOptions{etcdEndpoints: "127.0.0.1:2379"}, true); err == nil || !strings.Contains(err.Error(), "unix-socket") {
		t.Fatalf("expected local transport conflict, got %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "cluster.key")
	if err := os.WriteFile(keyPath, []byte("0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadCluster(clusterOptions{etcdEndpoints: "127.0.0.1:2379"}, false); err == nil || !strings.Contains(err.Error(), "cluster-key-file") {
		t.Fatalf("expected missing key error, got %v", err)
	}
	t.Setenv("MESHCALL_ROUTER_CLUSTER_KEY", "0123456789abcdef")
	if _, _, err := loadCluster(clusterOptions{etcdEndpoints: "127.0.0.1:2379", keyFile: keyPath}, false); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected conflict error, got %v", err)
	}
	cfg, store, err := loadCluster(clusterOptions{
		etcdEndpoints: "127.0.0.1:2379, 127.0.0.1:2380",
		name:          "aa",
		nodeID:        "edge-1",
		listen:        "127.0.0.1:9000",
	}, false)
	if err != nil {
		t.Fatalf("inline key: %v", err)
	}
	defer store.Close()
	if cfg.Name != "aa" || cfg.NodeID != "edge-1" || string(cfg.Key) != "0123456789abcdef" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if _, _, err := loadCluster(clusterOptions{
		etcdEndpoints: "127.0.0.1:2379",
		tlsCert:       filepath.Join(t.TempDir(), "missing.crt"),
	}, false); err == nil {
		t.Fatalf("expected incomplete TLS error")
	}
	t.Setenv("MESHCALL_ROUTER_CLUSTER_KEY", "")
	// Ensure key file path works when inline env is unset.
	os.Unsetenv("MESHCALL_ROUTER_CLUSTER_KEY")
	cfg2, store2, err := loadCluster(clusterOptions{
		etcdEndpoints: "127.0.0.1:2379",
		keyFile:       keyPath,
		listen:        "127.0.0.1:9001",
		storeGrace:    2 * time.Minute,
	}, false)
	if err != nil {
		t.Fatalf("key file: %v", err)
	}
	defer store2.Close()
	if string(cfg2.Key) != "0123456789abcdef" {
		t.Fatalf("key file trim failed: %q", cfg2.Key)
	}
	if cfg2.StoreGrace != 2*time.Minute {
		t.Fatalf("store grace = %v, want 2m", cfg2.StoreGrace)
	}
	if got := splitCSV("wss://a.example:8765, ws://b.example:8765 "); len(got) != 2 || got[0] != "wss://a.example:8765" || got[1] != "ws://b.example:8765" {
		t.Fatalf("splitCSV: %v", got)
	}
}
