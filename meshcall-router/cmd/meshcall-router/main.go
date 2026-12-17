package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/t4wefan/meshcall/meshcall-router/internal/router"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("meshcall-router", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "new-api-key" {
		if len(os.Args) != 3 {
			return fmt.Errorf("usage: meshcall-router new-api-key ID")
		}
		key, keyHash, err := router.NewAPIKey(os.Args[2])
		if err != nil {
			return err
		}
		// The key goes to the caller once; only its digest goes in the auth file.
		entry, _ := json.MarshalIndent(map[string]any{
			"id": os.Args[2], "key_hash": keyHash, "roles": []string{"client"}, "call": []string{},
		}, "", "  ")
		fmt.Fprintln(os.Stderr, "API key (give it to the caller; it is not stored anywhere):")
		fmt.Println(key)
		fmt.Fprintln(os.Stderr, "Add to \"api_keys\" in the auth file, then fill in \"call\":")
		fmt.Fprintln(os.Stderr, string(entry))
		return nil
	}
	if len(os.Args) > 1 && os.Args[1] == "new-jwt-key" {
		if len(os.Args) > 4 {
			return fmt.Errorf("usage: meshcall-router new-jwt-key [KID [ISSUER]]")
		}
		kid := "k1"
		if len(os.Args) >= 3 && os.Args[2] != "" {
			kid = os.Args[2]
		}
		issuer := "app"
		if len(os.Args) >= 4 && os.Args[3] != "" {
			issuer = os.Args[3]
		}
		privSeed, pubKey, err := router.NewJWTKey()
		if err != nil {
			return err
		}
		entry, _ := json.MarshalIndent(map[string]any{
			"issuer":          issuer,
			"audience":        "meshcall",
			"max_ttl_seconds": 3600,
			"roles":           []string{"client", "server"},
			"register":        []string{"*"},
			"call":            []string{"*"},
			"keys": []map[string]string{{
				"kid":        kid,
				"public_key": pubKey,
			}},
		}, "", "  ")
		fmt.Fprintln(os.Stderr, "Ed25519 private key seed (32 bytes, base64url; give it to the JWT issuer; it is not stored anywhere):")
		fmt.Println(privSeed)
		fmt.Fprintln(os.Stderr, "Ed25519 public key (32 bytes, base64url):", pubKey)
		fmt.Fprintln(os.Stderr, "Add to \"jwt_issuers\" in the auth file:")
		fmt.Fprintln(os.Stderr, string(entry))
		return nil
	}
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		password, err := io.ReadAll(io.LimitReader(os.Stdin, 1027))
		if err != nil {
			return err
		}
		hash, err := router.HashPassword(strings.TrimRight(string(password), "\r\n"))
		if err != nil {
			return err
		}
		fmt.Println(hash)
		return nil
	}
	var config router.Config
	var authPath string
	var parentStdin, showVersion bool
	var clusterFlags clusterOptions
	flag.StringVar(&config.Host, "host", "", "TCP host (default 127.0.0.1)")
	flag.IntVar(&config.Port, "port", 0, "TCP port (0 chooses an available port)")
	flag.StringVar(&config.UnixPath, "unix-socket", "", "Unix socket path, exclusive with host/port (not on Windows: use --pipe)")
	flag.StringVar(&config.Pipe, "pipe", "", `named pipe \\.\pipe\NAME, exclusive with host/port (Windows only: elsewhere use --unix-socket)`)
	flag.IntVar(&config.MaxFrameSize, "max-frame-size", router.DefaultMaxFrameSize, "maximum frame bytes (at most 64 MiB)")
	flag.IntVar(&config.OutboxSize, "outbox-size", router.DefaultOutboxSize, "bytes queued for a peer that is not reading before it is disconnected (at least max-frame-size)")
	flag.IntVar(&config.MaxCallsPerConnection, "max-calls-per-connection", router.DefaultMaxCallsPerConnection, "calls one connection may have in flight (0: no limit)")
	flag.DurationVar(&config.ShutdownTimeout, "shutdown-timeout", router.DefaultShutdownTimeout, "on SIGTERM/SIGINT, how long calls in flight may finish before they are ended (0: end them at once)")
	flag.StringVar(&authPath, "auth-file", "", "JSON account and permission configuration")
	flag.DurationVar(&config.DeadlineGrace, "deadline-grace", router.DefaultDeadlineGrace, "added to each call's timeout before the router enforces it")
	flag.DurationVar(&config.IdleTimeout, "idle-timeout", router.DefaultIdleTimeout, "close connections that send nothing for this long")
	flag.IntVar(&config.BreakerThreshold, "breaker-threshold", router.DefaultBreakerThreshold, "consecutive failures that open an instance's circuit")
	flag.DurationVar(&config.BreakerCooldown, "breaker-cooldown", router.DefaultBreakerCooldown, "how long an open circuit excludes an instance before one probe call")
	flag.DurationVar(&config.HTTPDefaultTimeout, "http-default-timeout", router.DefaultHTTPDefaultTimeout, "timeout for HTTP unary and client-stream calls that send none")
	flag.DurationVar(&config.HTTPMaxTimeout, "http-max-timeout", 0, "refuse HTTP calls asking for a longer timeout (0: no maximum)")
	flag.IntVar(&config.HTTPMaxInflight, "http-max-inflight", router.DefaultHTTPMaxInflight, "concurrent HTTP calls; more get 429")
	flag.Func("http-cors-origin", "browser origin allowed to call over HTTP (repeatable or comma-separated; * for any)", func(v string) error {
		for _, origin := range strings.Split(v, ",") {
			if origin = strings.TrimSpace(origin); origin != "" {
				config.HTTPCORSOrigins = append(config.HTTPCORSOrigins, origin)
			}
		}
		return nil
	})
	flag.IntVar(&config.MaxAnonymousConnections, "max-anonymous-connections", router.DefaultMaxAnonymousConnections, "WebSocket connections without credentials, within max-connections")
	flag.IntVar(&config.MaxConnections, "max-connections", router.DefaultMaxConnections, "open WebSocket connections; more are refused with 503 (HTTP calls are not counted)")
	flag.DurationVar(&config.TokenMaxTTL, "token-max-ttl", router.DefaultTokenMaxTTL, "longest ttl issue_token and renew_token accept (expiry bounds new connections only)")
	flag.IntVar(&config.MaxTokens, "max-tokens", router.DefaultMaxTokens, "outstanding temporary tokens, expired ones still holding connections included")
	flag.IntVar(&config.MaxTunnels, "max-tunnels", router.DefaultMaxTunnels, "active tunnels plus in-flight offers; more fail with resource_exhausted")
	flag.IntVar(&config.MaxRoutes, "max-routes", router.DefaultMaxRoutes, "concurrent calls routed on this node; more fail with resource_exhausted")
	flag.StringVar(&config.MetricsListen, "metrics-listen", "", "serve Prometheus /metrics on this TCP address (e.g. 127.0.0.1:9464); off by default, never on the public port")
	flag.StringVar(&clusterFlags.etcdEndpoints, "cluster-etcd", "", "comma-separated etcd endpoints; enables cluster mode (cannot be combined with --unix-socket or --pipe)")
	flag.StringVar(&clusterFlags.name, "cluster-name", "meshcall", "cluster name separating clusters sharing one etcd")
	flag.StringVar(&clusterFlags.nodeID, "node-id", "", "cluster node id (default random)")
	flag.StringVar(&clusterFlags.listen, "cluster-listen", "", "private TCP address for inter-node cluster links")
	flag.StringVar(&clusterFlags.advertise, "cluster-advertise", "", "address other cluster nodes dial (default bound --cluster-listen)")
	flag.StringVar(&clusterFlags.keyFile, "cluster-key-file", "", "path to shared cluster link key (at least 16 bytes; or set MESHCALL_ROUTER_CLUSTER_KEY)")
	flag.StringVar(&clusterFlags.tlsCert, "cluster-tls-cert", "", "TLS certificate for inter-node cluster links")
	flag.StringVar(&clusterFlags.tlsKey, "cluster-tls-key", "", "TLS private key for inter-node cluster links")
	flag.StringVar(&clusterFlags.tlsCA, "cluster-tls-ca", "", "CA certificate for mutual TLS on inter-node cluster links")
	flag.StringVar(&clusterFlags.etcdCA, "cluster-etcd-ca", "", "CA certificate for etcd TLS")
	flag.StringVar(&clusterFlags.etcdCert, "cluster-etcd-cert", "", "client certificate for etcd TLS")
	flag.StringVar(&clusterFlags.etcdKey, "cluster-etcd-key", "", "client private key for etcd TLS")
	flag.DurationVar(&clusterFlags.leaseTTL, "cluster-lease-ttl", router.DefaultClusterLeaseTTL, "cluster membership and instance directory lease TTL")
	flag.DurationVar(&clusterFlags.offlineGrace, "cluster-offline-grace", router.DefaultClusterOfflineGrace, "how long calls to a lost node's instances return instance_offline")
	flag.DurationVar(&clusterFlags.storeGrace, "cluster-store-grace", router.DefaultClusterStoreGrace, "how long cached temporary tokens and tunnels authenticate new connections while the cluster store is unreachable")
	flag.Func("cluster-public-url", "public ws:// or wss:// URL(s) advertised via meshcall.router.v1.Endpoints (repeatable or comma-separated)", func(v string) error {
		config.PublicURLs = append(config.PublicURLs, splitCSV(v)...)
		return nil
	})
	flag.BoolVar(&parentStdin, "shutdown-on-stdin-close", false, "exit when the owning process closes stdin")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintln(out, "usage: meshcall-router [flags]")
		fmt.Fprintln(out, "Every flag can also be set as MESHCALL_ROUTER_<FLAG> (e.g. MESHCALL_ROUTER_IDLE_TIMEOUT=30s);")
		fmt.Fprintln(out, "a flag on the command line wins. MESHCALL_ROUTER_AUTH holds an auth document inline instead of a file.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if err := applyEnvironment(); err != nil {
		return err
	}
	if showVersion {
		fmt.Println("meshcall-router " + version)
		return nil
	}
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	if config.UnixPath != "" || config.Pipe != "" {
		conflict := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "host" || f.Name == "port" {
				conflict = true
			}
		})
		if conflict {
			return fmt.Errorf("a Unix socket or named pipe cannot be combined with host or port")
		}
	}
	// The flags spell "none" as 0; Config reserves 0 for the default.
	if config.MaxCallsPerConnection == 0 {
		config.MaxCallsPerConnection = -1
	}
	if config.ShutdownTimeout == 0 {
		config.ShutdownTimeout = -1
	}
	var err error
	if config.Auth, err = loadAuth(authPath); err != nil {
		return err
	}
	var clusterStore router.ClusterStore
	if config.Cluster, clusterStore, err = loadCluster(clusterFlags, config.UnixPath != "" || config.Pipe != ""); err != nil {
		return err
	}
	if clusterStore != nil {
		defer clusterStore.Close()
	}
	r, err := router.Start(config)
	if err != nil {
		return err
	}
	defer r.Close()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	parentGone := make(chan struct{})
	if parentStdin {
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(parentGone) }()
	}
	// stdout is a versioned machine readiness channel; diagnostics use stderr.
	if err := json.NewEncoder(os.Stdout).Encode(r.Ready()); err != nil {
		return err
	}
	select {
	case <-signals:
		go func() { <-signals; r.Close() }() // a second signal skips the drain
		r.Shutdown()
	case <-parentGone:
	case <-r.Done():
		return fmt.Errorf("router listener stopped unexpectedly")
	}
	return nil
}

const envPrefix = "MESHCALL_ROUTER_"

// envName is the environment variable for a flag: auth-file → MESHCALL_ROUTER_AUTH_FILE.
func envName(flagName string) string {
	return envPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// applyEnvironment fills every flag not given on the command line from its
// environment variable, so containers can be configured without arguments.
func applyEnvironment() error {
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var err error
	flag.VisitAll(func(f *flag.Flag) {
		if err != nil || given[f.Name] || f.Name == "version" {
			return
		}
		value, ok := os.LookupEnv(envName(f.Name))
		if !ok {
			return
		}
		if setErr := flag.Set(f.Name, value); setErr != nil {
			err = fmt.Errorf("%s: %w", envName(f.Name), setErr)
		}
	})
	return err
}

// loadAuth reads accounts from --auth-file / MESHCALL_ROUTER_AUTH_FILE or
// from an inline document in MESHCALL_ROUTER_AUTH; giving both is an error
// so it is never unclear which one is in force.
func loadAuth(path string) (*router.Auth, error) {
	inline, hasInline := os.LookupEnv(envPrefix + "AUTH")
	if hasInline && path != "" {
		return nil, fmt.Errorf("set either %sAUTH or an auth file, not both", envPrefix)
	}
	if hasInline {
		auth, err := router.ParseAuth([]byte(inline))
		if err != nil {
			return nil, fmt.Errorf("%sAUTH: %w", envPrefix, err)
		}
		return auth, nil
	}
	return router.LoadAuth(path)
}

type clusterOptions struct {
	etcdEndpoints string
	name          string
	nodeID        string
	listen        string
	advertise     string
	keyFile       string
	tlsCert       string
	tlsKey        string
	tlsCA         string
	etcdCA        string
	etcdCert      string
	etcdKey       string
	leaseTTL      time.Duration
	offlineGrace  time.Duration
	storeGrace    time.Duration
}

func loadCluster(opts clusterOptions, localTransport bool) (*router.ClusterConfig, router.ClusterStore, error) {
	endpoints := splitCSV(opts.etcdEndpoints)
	if len(endpoints) == 0 {
		return nil, nil, nil
	}
	if localTransport {
		return nil, nil, fmt.Errorf("--cluster-etcd cannot be combined with --unix-socket or --pipe")
	}
	key, err := loadClusterKey(opts.keyFile)
	if err != nil {
		return nil, nil, err
	}
	serverTLS, clientTLS, err := loadLinkTLS(opts.tlsCert, opts.tlsKey, opts.tlsCA)
	if err != nil {
		return nil, nil, err
	}
	etcdTLS, err := loadEtcdTLS(opts.etcdCA, opts.etcdCert, opts.etcdKey)
	if err != nil {
		return nil, nil, err
	}
	store, err := router.NewEtcdStore(router.EtcdConfig{
		Endpoints: endpoints,
		TLS:       etcdTLS,
		Username:  os.Getenv(envPrefix + "CLUSTER_ETCD_USERNAME"),
		Password:  os.Getenv(envPrefix + "CLUSTER_ETCD_PASSWORD"),
	})
	if err != nil {
		return nil, nil, err
	}
	return &router.ClusterConfig{
		Store:        store,
		Name:         opts.name,
		NodeID:       opts.nodeID,
		Listen:       opts.listen,
		Advertise:    opts.advertise,
		Key:          key,
		TLS:          serverTLS,
		ClientTLS:    clientTLS,
		LeaseTTL:     opts.leaseTTL,
		OfflineGrace: opts.offlineGrace,
		StoreGrace:   opts.storeGrace,
	}, store, nil
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func loadClusterKey(path string) ([]byte, error) {
	inline, hasInline := os.LookupEnv(envPrefix + "CLUSTER_KEY")
	if hasInline && path != "" {
		return nil, fmt.Errorf("set either %sCLUSTER_KEY or --cluster-key-file, not both", envPrefix)
	}
	var raw string
	if hasInline {
		raw = inline
	} else if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("cluster key file: %w", err)
		}
		raw = string(data)
	} else {
		return nil, fmt.Errorf("cluster mode needs --cluster-key-file or %sCLUSTER_KEY", envPrefix)
	}
	return []byte(strings.TrimRight(raw, "\r\n")), nil
}

func loadLinkTLS(certFile, keyFile, caFile string) (serverTLS, clientTLS *tls.Config, err error) {
	if certFile == "" && keyFile == "" && caFile == "" {
		return nil, nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, nil, fmt.Errorf("--cluster-tls-cert and --cluster-tls-key must both be set")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("cluster TLS keypair: %w", err)
	}
	pool, err := loadCAPool(caFile)
	if err != nil {
		return nil, nil, fmt.Errorf("cluster TLS CA: %w", err)
	}
	serverTLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	clientTLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	if pool != nil {
		serverTLS.ClientCAs = pool
		serverTLS.ClientAuth = tls.RequireAndVerifyClientCert
		clientTLS.RootCAs = pool
	}
	return serverTLS, clientTLS, nil
}

func loadEtcdTLS(caFile, certFile, keyFile string) (*tls.Config, error) {
	if caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("--cluster-etcd-cert and --cluster-etcd-key must both be set")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("etcd TLS keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	pool, err := loadCAPool(caFile)
	if err != nil {
		return nil, fmt.Errorf("etcd TLS CA: %w", err)
	}
	if pool != nil {
		cfg.RootCAs = pool
	}
	return cfg, nil
}

func loadCAPool(caFile string) (*x509.CertPool, error) {
	if caFile == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("no valid PEM certificates in %s", caFile)
	}
	return pool, nil
}
