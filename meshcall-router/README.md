<!-- mc:block id="pkg.router.overview" -->
# meshcall-router

**English** | [简体中文](./README.zh-CN.md)

The standalone Go implementation of the MeshCall Router (`meshcall-router`) and CLI (`meshcall`). Python, TypeScript, and Go SDKs (`LocalRouter` / `StartLocalRouter`) spawn `meshcall-router` as a child process for local routing; language SDKs do not re-implement routing.

| Dimension | Specification |
| --- | --- |
| **Binaries** | `meshcall-router` (Router daemon + `hash-password` / `new-api-key`) and `meshcall` (CLI: `router inspect`, `call`, `token renew`, `generate`, `export`, `init`, `version`) |
| **Build requirement** | Go `1.26.0`+ (source builds only; prebuilt binaries need no Go toolchain) |
| **Prebuilt targets** | 14 OS/arch pairs — Linux (`amd64`, `arm64`, `386`, `armv7`, `riscv64`, `ppc64le`, `s390x`), macOS (`amd64`, `arm64`), Windows (`amd64`, `arm64`, `386`), FreeBSD (`amd64`, `arm64`) with `checksums.txt` |
| **Transports** | `ws://` / `wss://` (via TLS reverse proxy), `http://` / `https://` (`/v1/`), `unix://` (Linux/macOS/FreeBSD), `pipe://` (Windows) |
| **Built-in services** | `meshcall.router.v1.Registry`, `meshcall.router.v1.AuthService`, `meshcall.router.v1.TunnelService`, `meshcall.router.v1.Endpoints` (plus instance-side `meshcall.router.v1.TunnelHost`) |
| **Docker image** | `FROM scratch`, static binary (`CGO_ENABLED=0`), runs as UID/GID `65532`, exposes port `8765` |
<!-- /mc:block -->

<!-- mc:block id="pkg.router.install-ready" -->
## Installation, resolution, and readiness

### Distribution and building from source

Each tagged release publishes 14 prebuilt archives (each containing `meshcall-router` and `meshcall` side by side) with a `checksums.txt`. `scripts/release/bundle.sh` bundles those same binaries into the SDK packages: platform wheels (`meshcall/bin/`) on PyPI and optional `meshcall-router-<os>-<cpu>` dependencies on npm. Installing an SDK installs both binaries automatically.

On platforms without a bundled wheel or npm package, download the matching release into the per-user cache (`~/.cache/meshcall/router/<version>/`, honouring `XDG_CACHE_HOME`) with SHA-256 verification:

```bash
uv run meshcall router install      # Python
npx meshcall router install         # Node
```

`uv run meshcall …` and `npx meshcall …` are thin launchers: they handle only `router install` and `router path` themselves, and exec the Go `meshcall` binary for every other command (installing it on first use if needed).

To build both binaries from a monorepo checkout (Go `1.26.0`+):

```bash
go -C meshcall-router build -trimpath -o bin/meshcall-router ./cmd/meshcall-router
go -C meshcall-router build -trimpath -o bin/meshcall ./cmd/meshcall
./meshcall-router/bin/meshcall-router --host 127.0.0.1 --port 8765
```

### Binary resolution order

SDK launchers and `LocalRouter` resolve `meshcall-router` strictly in this order and **never** search the current working directory, build from source, or fall back to a language-specific Router:

1. Explicit `binary_path` / `binaryPath` (or `WithRouterBinary`), or `MESHCALL_ROUTER_BINARY`.
2. Bundled SDK binary (PyPI wheel `meshcall/bin/` or npm `meshcall-router-<os>-<cpu>`).
3. Per-user cache (`~/.cache/meshcall/router/<version>/`).
4. `meshcall-router/bin/` inside the monorepo checkout containing the SDK.
5. `meshcall-router` on `PATH`.

Run `meshcall router path` to inspect the resolved executable path.

### Startup readiness (`router.ready`)

After binding its listener, `meshcall-router` writes one machine-readable JSON line to **stdout** and sends all diagnostic logs to **stderr**. `LocalRouter` / `StartLocalRouter` wait for this line before returning.

| Field | Presence | Meaning |
| --- | --- | --- |
| `kind` | Always | `"router.ready"` |
| `protocol` | Always | `"meshcall/1"` |
| `pid` | Always | Process ID of the Router |
| `host`, `port` | TCP listener | Bound TCP host and resolved port (when `--port 0`, the OS-assigned port) |
| `unix_path` | `--unix-socket` | Bound Unix domain socket path |
| `pipe` | `--pipe` | Bound Windows named pipe name (`\\.\pipe\<pipe>`) |
| `metrics` | `--metrics-listen` | Bound Prometheus metrics TCP address |
| `node`, `cluster_address` | Cluster mode | Node ID and advertised inter-node link address |
<!-- /mc:block -->

<!-- mc:block id="pkg.router.cli-ref" -->
## CLI and flags reference

### Environment variable mapping

Every `meshcall-router` flag **except `--version`** can be set via `MESHCALL_ROUTER_<FLAG>`: uppercase with `-` replaced by `_` (for example, `--idle-timeout` → `MESHCALL_ROUTER_IDLE_TIMEOUT=30s`, `--auth-file` → `MESHCALL_ROUTER_AUTH_FILE`). A flag passed on the command line overrides its environment variable. An invalid environment value fails startup and names the variable. `LocalRouter` / `StartLocalRouter` subprocesses inherit the parent process environment.

### `meshcall-router` flags

#### Listener and transport

| Flag | Environment variable | Default | Behavior |
| --- | --- | --- | --- |
| `--host` | `MESHCALL_ROUTER_HOST` | `127.0.0.1` | TCP bind host; mutually exclusive with `--unix-socket` and `--pipe` |
| `--port` | `MESHCALL_ROUTER_PORT` | `0` | TCP bind port (`0` selects an ephemeral port); mutually exclusive with `--unix-socket` and `--pipe` |
| `--unix-socket` | `MESHCALL_ROUTER_UNIX_SOCKET` | `""` | Unix domain socket path (Linux, macOS, FreeBSD only; refused on Windows); never overwrites existing paths; removed on exit only if still owned; cannot combine with `--cluster-etcd` |
| `--pipe` | `MESHCALL_ROUTER_PIPE` | `""` | Windows named pipe `\\.\pipe\<NAME>` (Windows only; refused elsewhere; same-user, `SYSTEM`, and `Administrators` ACL); cannot combine with `--cluster-etcd` |

#### Framing, capacity, deadlines, and lifecycle

| Flag | Environment variable | Default | Behavior |
| --- | --- | --- | --- |
| `--max-frame-size` | `MESHCALL_ROUTER_MAX_FRAME_SIZE` | `64 MiB` | Max logical frame bytes (`1..67108864`; `64 MiB` is also the upper bound) |
| `--outbox-size` | `MESHCALL_ROUTER_OUTBOX_SIZE` | `256 MiB` | Per-peer queued bytes before disconnecting a slow reader (`>= --max-frame-size`) |
| `--max-connections` | `MESHCALL_ROUTER_MAX_CONNECTIONS` | `10000` | Max open WebSocket connections; excess upgrades get HTTP `503` + `Retry-After` (HTTP calls not counted) |
| `--max-anonymous-connections` | `MESHCALL_ROUTER_MAX_ANONYMOUS_CONNECTIONS` | `1000` | Cap on unauthenticated (`anonymous`) WebSocket connections within `--max-connections` |
| `--max-calls-per-connection` | `MESHCALL_ROUTER_MAX_CALLS_PER_CONNECTION` | `1000` | Max concurrent in-flight calls per connection (`0` = unlimited); excess fails with retryable `resource_exhausted` (`overloaded`) |
| `--max-routes` | `MESHCALL_ROUTER_MAX_ROUTES` | `65536` | Max concurrent calls routed on this node (`>= 1`); excess fails with retryable `resource_exhausted` (`overloaded`) |
| `--max-tunnels` | `MESHCALL_ROUTER_MAX_TUNNELS` | `65536` | Max active tunnels plus in-flight offers (`>= 1`); excess fails with retryable `resource_exhausted` (`overloaded`) |
| `--deadline-grace` | `MESHCALL_ROUTER_DEADLINE_GRACE` | `500ms` | Added to each call's `timeout_ms` before the Router enforces timeout so the service's `deadline_exceeded` arrives first |
| `--idle-timeout` | `MESHCALL_ROUTER_IDLE_TIMEOUT` | `45s` | Closes connections silent for this long (peers send `ping` every `15s`); also bounds HTTP request body arrival |
| `--breaker-threshold` | `MESHCALL_ROUTER_BREAKER_THRESHOLD` | `5` | Consecutive instance failures (`internal`, `unavailable`, or Router deadline) that open the circuit breaker |
| `--breaker-cooldown` | `MESHCALL_ROUTER_BREAKER_COOLDOWN` | `10s` | Open-circuit exclusion duration before admitting one half-open probe call |
| `--shutdown-timeout` | `MESHCALL_ROUTER_SHUTDOWN_TIMEOUT` | `10s` | Max drain wait on `SIGTERM`/`SIGINT` before ending in-flight calls (`0` ends them immediately) |
| `--shutdown-on-stdin-close` | `MESHCALL_ROUTER_SHUTDOWN_ON_STDIN_CLOSE` | `false` | Exit immediately when parent closes stdin (used by `LocalRouter` to prevent orphans) |
| `--version` | *(none)* | `false` | Print `meshcall-router <version>` and exit; excluded from `MESHCALL_ROUTER_*` mapping |

#### HTTP v1 gateway, metrics, and authentication

The HTTP v1 gateway serves `POST /v1/call/{service}/{method}`, `GET /v1/services`, `GET /v1/openapi.json`, `GET /healthz`, and `GET /readyz`.

| Flag | Environment variable | Default | Behavior |
| --- | --- | --- | --- |
| `--http-default-timeout` | `MESHCALL_ROUTER_HTTP_DEFAULT_TIMEOUT` | `30s` | Default timeout for HTTP unary and client-stream calls without `MeshCall-Timeout-Ms` |
| `--http-max-timeout` | `MESHCALL_ROUTER_HTTP_MAX_TIMEOUT` | `0` | Upper bound on HTTP call timeouts (`0` = no maximum) |
| `--http-max-inflight` | `MESHCALL_ROUTER_HTTP_MAX_INFLIGHT` | `10000` | Max concurrent HTTP calls; excess requests receive HTTP `429` |
| `--http-cors-origin` | `MESHCALL_ROUTER_HTTP_CORS_ORIGIN` | `""` | Allowed browser origins (repeatable or comma-separated; `*` allows any); applies to HTTP v1 and cross-origin WebSocket upgrades |
| `--metrics-listen` | `MESHCALL_ROUTER_METRICS_LISTEN` | `""` | Separate TCP address serving Prometheus `/metrics` (off by default; never on the public port) |
| `--auth-file` | `MESHCALL_ROUTER_AUTH_FILE` | `""` | Path to JSON account/ACL document; mutually exclusive with inline `MESHCALL_ROUTER_AUTH` |
| `--token-max-ttl` | `MESHCALL_ROUTER_TOKEN_MAX_TTL` | `720h` (`30d`) | Maximum TTL accepted by `issue_token` and `renew_token` (`>= 1s`; expiry gates new connections only) |
| `--max-tokens` | `MESHCALL_ROUTER_MAX_TOKENS` | `65536` | Max outstanding temporary tokens (`>= 1`), including expired tokens still holding live connections |

#### Cluster mode (all 16 flags)

Setting `--cluster-etcd` enables multi-node Router cluster mode backed by etcd and inter-node links (`/cluster/v1/link`). **`--cluster-etcd` cannot be combined with `--unix-socket` or `--pipe`.**

| Flag | Environment variable | Default | Behavior |
| --- | --- | --- | --- |
| `--cluster-etcd` | `MESHCALL_ROUTER_CLUSTER_ETCD` | `""` | Comma-separated etcd endpoints; enables cluster mode |
| `--cluster-name` | `MESHCALL_ROUTER_CLUSTER_NAME` | `"meshcall"` | Key-prefix namespace separating clusters sharing one etcd |
| `--node-id` | `MESHCALL_ROUTER_NODE_ID` | random | Unique cluster node ID (two live nodes cannot share an ID) |
| `--cluster-listen` | `MESHCALL_ROUTER_CLUSTER_LISTEN` | `""` | Private TCP address accepting `/cluster/v1/link` inter-node links |
| `--cluster-advertise` | `MESHCALL_ROUTER_CLUSTER_ADVERTISE` | bound `--cluster-listen` | Address other cluster nodes dial |
| `--cluster-key-file` | `MESHCALL_ROUTER_CLUSTER_KEY_FILE` | `""` | Path to shared cluster HMAC key (`>= 16` bytes); mutually exclusive with `MESHCALL_ROUTER_CLUSTER_KEY` |
| `--cluster-tls-cert` | `MESHCALL_ROUTER_CLUSTER_TLS_CERT` | `""` | TLS certificate for inter-node cluster links (requires `--cluster-tls-key`) |
| `--cluster-tls-key` | `MESHCALL_ROUTER_CLUSTER_TLS_KEY` | `""` | TLS private key for inter-node cluster links (requires `--cluster-tls-cert`) |
| `--cluster-tls-ca` | `MESHCALL_ROUTER_CLUSTER_TLS_CA` | `""` | CA bundle enabling mutual TLS (`mTLS`) on inter-node links |
| `--cluster-etcd-ca` | `MESHCALL_ROUTER_CLUSTER_ETCD_CA` | `""` | CA certificate for etcd TLS |
| `--cluster-etcd-cert` | `MESHCALL_ROUTER_CLUSTER_ETCD_CERT` | `""` | Client certificate for etcd mTLS (requires `--cluster-etcd-key`) |
| `--cluster-etcd-key` | `MESHCALL_ROUTER_CLUSTER_ETCD_KEY` | `""` | Client private key for etcd mTLS (requires `--cluster-etcd-cert`) |
| `--cluster-lease-ttl` | `MESHCALL_ROUTER_CLUSTER_LEASE_TTL` | `10s` | etcd lease TTL for node membership and instance directory entries |
| `--cluster-offline-grace` | `MESHCALL_ROUTER_CLUSTER_OFFLINE_GRACE` | `60s` | Window after a node loss during which calls return retryable `instance_offline` |
| `--cluster-store-grace` | `MESHCALL_ROUTER_CLUSTER_STORE_GRACE` | `5m` | Window during an etcd outage in which cached temporary tokens and tunnels still authenticate new connections |
| `--cluster-public-url` | `MESHCALL_ROUTER_CLUSTER_PUBLIC_URL` | `""` | Public `ws://` or `wss://` URL(s) advertised via `meshcall.router.v1.Endpoints/list` (repeatable or comma-separated) |

**Environment-only variables** (no CLI flag): `MESHCALL_ROUTER_AUTH` (inline auth JSON), `MESHCALL_ROUTER_CLUSTER_KEY` (inline cluster link key), `MESHCALL_ROUTER_CLUSTER_ETCD_USERNAME`, and `MESHCALL_ROUTER_CLUSTER_ETCD_PASSWORD`.

### `meshcall` CLI reference (all 7 subcommands)

Global flags (accepted before or after the subcommand): `--router URL` (default `MESHCALL_ROUTER_URL` or `ws://127.0.0.1:8765`), `--auth user:pass` (Basic), `--token T` (API key `mk_` or temporary token; rejects `mtun_`), `--tunnel C` (tunnel credential `mtun_`; mutually exclusive with `--auth` and `--token`), `--json` (machine-readable output), and `--timeout D` (default `30s`).

| Subcommand | Purpose and key flags |
| --- | --- |
| `router inspect [service]` | List services, instances, breaker/drain health, methods, your tunnels, your tokens, and cluster topology (or one service's contract) |
| `call svc.method ['{json}']` | Invoke unary, stream, or duplex methods (`--metadata k=v`, `--idempotency-key K`, `--idle-timeout D`, `--instance ID`, `--stdin`, `--http`). **Refuses `mtun_e2e.` tunnel credentials** before sending any unsealed payload (`router inspect` still works) |
| `token renew TOKEN_ID --ttl D` | Extend a temporary token's expiry (for example `720h`) without rotating its secret or disconnecting active sessions |
| `generate <contract.json\|module:Class> --output PATH` | Generate typed clients for all 5 targets: `--language python\|typescript\|go\|swift\|kotlin` (plus `--single-file`, `--service`, `--class-name`, `--package-name`, `--package-version`, `--runtime-import`, `--runtime-version`, `--meshcall-requirement`) |
| `export module:Class --output contract.json` | Export a Python service's portable `.meshcall.json` contract |
| `init [dir]` | Install the embedded MeshCall coding-agent skill (`--agent universal\|claude\|cursor\|copilot\|windsurf\|all`, `--force`) |
| `version` | Print `meshcall <version>` and exit |

**Exit codes**: `0` on success; `1` on RPC or runtime failure (structured JSON written to stderr when `--json` is set); `2` on usage, flag, or argument errors.

For exhaustive Router operations, Prometheus metric names, cluster HA internals, and full flag details, see [Router architecture and operations](../docs/router.md#cli-and-flags-reference).
<!-- /mc:block -->

<!-- mc:block id="pkg.router.auth-tunnels-builtin" -->
## Authentication, close codes, and built-in services

### Account and ACL configuration

Enable authentication with `--auth-file /path/to/router-auth.json`, `MESHCALL_ROUTER_AUTH_FILE`, or inline `MESHCALL_ROUTER_AUTH` (setting both a file and `MESHCALL_ROUTER_AUTH` fails startup). Without an auth config, the Router runs in development mode and `AuthService` cannot issue tokens.

An auth document defines `users`, `api_keys`, `jwt_issuers`, or any combination — **at least one entry across `users` + `api_keys` + `jwt_issuers` is required** (an `api_keys`-only or `jwt_issuers`-only document is valid). Unauthenticated connections map to the reserved `anonymous` user (`roles: ["client"]` only, no `password_hash`, no `register`, zero call permissions unless configured), capped by `--max-anonymous-connections`.

Generate credentials with the Router's helper subcommands:

```bash
# Salted PBKDF2-HMAC-SHA256 password hash (reads password from stdin)
python3 -c 'import getpass,sys; sys.stdout.write(getpass.getpass("Password: "))' \
  | ./meshcall-router/bin/meshcall-router hash-password

# Prints the mk_ API key once to stdout and its SHA-256 api_keys entry to stderr
./meshcall-router/bin/meshcall-router new-api-key billing-worker

# Prints a 32-byte Ed25519 private key seed (base64url) to stdout and a jwt_issuers entry to stderr
./meshcall-router/bin/meshcall-router new-jwt-key k1 aa-control
```

Send credentials only in the HTTP `Authorization` header (or in the `hello` frame for browser WebSockets), never in URL query strings or CLI arguments. `meshcall-router` itself serves plain WebSocket and HTTP; terminate TLS (`wss://` / `https://`) at a reverse proxy for network deployments and disable proxy response buffering for streaming calls.

### WebSocket close codes

| Close code | Trigger | Notes |
| --- | --- | --- |
| `4401` | Invalid, expired, or revoked credentials | Carries structured reason `tunnel_revoked`, `tunnel_closed`, `key_changed`, or `token_revoked` when applicable |
| `4403` | Permission denied at handshake (for example disallowed role) | Non-retryable |
| `4429` | Temporary connection or auth rate limit reached | Retryable |
| `4503` | Temporary auth/store outage, or `instance_id_held` (draining or cluster-fenced instance) | Retryable |
| `1008` | Protocol or policy violation (`policy_violation`, malformed/disallowed frame, registration conflict) | Non-retryable |
| `1001` | Graceful Router shutdown (`going away`) | Clients reconnect / fail over |

### Built-in Router services

| Service | Methods | Purpose |
| --- | --- | --- |
| `meshcall.router.v1.Registry` | `list`, `describe`, `describe_instance` | Inspect registered services, single-instance view (`describe_instance`), live instances, breaker/drain status, and widest retained JSON contract |
| `meshcall.router.v1.AuthService` | `whoami`, `issue_token`, `renew_token`, `list_tokens`, `revoke_token`, `revoke_principal` | Caller introspection, scoped temporary token lifecycle (`principal` injection), and on-demand JWT principal revocation |
| `meshcall.router.v1.TunnelService` | `open`, `revoke`, `list` | Open (with optional `intersect_scopes`), revoke, and list (optionally filtered by `instance_id` / `principal`) instance-scoped tunnels (pairs with `meshcall.router.v1.TunnelHost`) |
| `meshcall.router.v1.Endpoints` | `list` | Advertise cluster edge URLs (`--cluster-public-url`) for automatic client/server failover |

See [Accounts, API keys, and ACL configuration](../docs/router.md#accounts-api-keys-and-acl-configuration) and [Errors and close codes](../docs/protocol.md#errors-and-close-codes) for full schemas and rules.
<!-- /mc:block -->

<!-- mc:block id="pkg.router.docker-prod" -->
## Docker and production lifecycle

### Running in Docker

The `Dockerfile` produces a minimal `FROM scratch` image containing only the static `meshcall-router` executable (`CGO_ENABLED=0`), running as non-root UID/GID `65532` with default `CMD ["--host", "0.0.0.0", "--port", "8765"]` and port `8765` exposed. Ensure any mounted auth, TLS, or cluster key files are readable by UID/GID `65532`.

Bind-mount configuration:

```bash
docker build -t meshcall-router ./meshcall-router
docker run --rm -p 127.0.0.1:8765:8765 \
  --mount type=bind,src=/absolute/path/router-auth.json,dst=/config/auth.json,readonly \
  meshcall-router --host 0.0.0.0 --port 8765 --auth-file /config/auth.json
```

Environment-only configuration (no mounted files):

```bash
docker run --rm -p 127.0.0.1:8765:8765 \
  -e MESHCALL_ROUTER_HOST=0.0.0.0 \
  -e MESHCALL_ROUTER_PORT=8765 \
  -e MESHCALL_ROUTER_AUTH="$(cat router-auth.json)" \
  meshcall-router
```

### Health probes (`/healthz` and `/readyz`)

Neither probe requires credentials and neither reveals registered services.

| Endpoint | Normal response | Draining / degraded response |
| --- | --- | --- |
| `GET /healthz` | `200` `{"status":"ok"}` | `200` while process is alive |
| `GET /readyz` | `200` `{"status":"ready"}` (standalone) or `{"status":"ready","cluster_store":"up"}` (cluster) | `503` `{"status":"stopping"}` during drain; during an etcd outage in cluster mode returns `200` with `{"status":"ready","cluster_store":"unavailable"}` so load balancers do not drop established connections |

### Graceful `SIGTERM` / `SIGINT` drain

On `SIGTERM` or `SIGINT`, `meshcall-router` drains before exiting:

1. `/readyz` immediately returns `503` (`{"status":"stopping"}`).
2. New WebSocket upgrades and HTTP calls receive HTTP `503`.
3. New `call.open` frames on existing connections fail with retryable `unavailable` (`router_draining`).
4. Idle connections close immediately with WebSocket `1001`; busy connections close once their last in-flight call finishes.
5. Calls still in flight after `--shutdown-timeout` (default `10s`; `0` skips waiting) fail with retryable `unavailable` (`router_shutdown`) and their instances receive `call.cancel`.
6. A second signal skips the remaining wait and exits immediately. Subprocess Routers started with `--shutdown-on-stdin-close` terminate immediately when stdin closes.

See [Router shutdown](../docs/protocol.md#router-shutdown), [Prometheus metrics](../docs/router.md#prometheus-metrics), and [Router cluster high availability](../docs/router.md#router-cluster-high-availability).
<!-- /mc:block -->

<!-- mc:block id="pkg.router.verify-links" -->
## Verification and related documentation

Run static checks and the race-enabled Go test suite from the monorepo root:

```bash
go -C meshcall-router vet ./...
go -C meshcall-router test -race ./...
```

The Go tests cover call ownership, route cleanup, authentication, scope delegation, token expiry/revocation, tunnels, cluster HA/fencing, fair outbox scheduling, sticky canonicalization, HTTP v1, and socket cleanup. Python, TypeScript, Go, Swift, and JVM suites run against this same executable; CI builds it once and distributes the artifact across jobs.

- [MeshCall overview](../README.md)
- [Router architecture and operations](../docs/router.md)
- [Protocol specification](../docs/protocol.md)
- [Runtime architecture](../docs/architecture.md)
- [Developer guide](../docs/guide.md)
<!-- /mc:block -->
