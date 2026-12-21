<!-- mc:block id="router.overview" -->
# Router architecture and operations

**English** | [简体中文](zh-CN/router.md)

MeshCall has a single Router implementation: the standalone `meshcall-router` Go binary (built with Go `1.26.0`). Language launchers — Python `LocalRouter`, TypeScript `LocalRouter`, and Go `StartLocalRouter` / `NewLocalRouter` — spawn, supervise, and stop that same executable without duplicating routing tables or using FFI. In production, `meshcall-router` runs standalone or as an etcd-backed multi-node cluster, serving all six runtimes plus plain HTTP clients.

```mermaid
flowchart LR
  PL["Python LocalRouter"] -. "supervises" .-> R["Go Router (meshcall-router)"]
  TL["TypeScript LocalRouter"] -. "supervises" .-> R
  GL["Go LocalRouter"] -. "supervises" .-> R

  PY["Python (Client + Server)"] <-->|"meshcall/1 (ws/unix/pipe/http)"| R
  TSN["TS Node (Client + Server)"] <-->|"meshcall/1 (ws/unix/pipe/http)"| R
  TSW["TS meshcall/web (Client + WebMeshCallServer)"] <-->|"ws(s) / http(s)"| R
  GO["Go (Client + Server)"] <-->|"meshcall/1 (ws/unix/pipe/http)"| R
  SW["Swift (Client only)"] <-->|"ws(s)"| R
  JV["JVM / Android (Client only)"] <-->|"ws(s)"| R
  HC["HTTP clients"] <-->|"/v1/call, /v1/services, /v1/openapi.json"| R

  R --> BI["Built-in: Registry / AuthService / TunnelService / Endpoints"]
  R <-->|"cluster mode: /cluster/v1/link & etcd"| CL["Peer Router nodes + etcd"]
```

### Transports

Clients and service instances always initiate connections to the Router; all transports carry identical `meshcall/1` logical frames:

| Transport | Router flag | Client address | Notes & bounds |
| --- | --- | --- | --- |
| **TCP** | `--host`, `--port` | `ws://`, `wss://`, `http://`, `https://` | Default `127.0.0.1`, port `0` picks an ephemeral port. Same listener serves WebSocket, `/v1/`, `/healthz`, `/readyz`. Router does not terminate client TLS; place behind a TLS reverse proxy for `wss://` / `https://`. Required for cluster mode. |
| **Unix socket** | `--unix-socket PATH` | `unix:///path` | Non-Windows only; exclusive with `--host`/`--port`/`--pipe`. Path is resolved to absolute and must be `<= 103` bytes; startup fails if the path already exists; parent directories created with mode `0750`. Standalone only (never joins a cluster). |
| **Named pipe** | `--pipe NAME` | `pipe://NAME` | Windows only (`\\.\pipe\NAME`); exclusive with `--host`/`--port`/`--unix-socket`. DACL admits only the Router's user, `SYSTEM`, and `Administrators`. Standalone only (never joins a cluster). |

### LocalRouter launchers

Every full-stack runtime bundles or locates `meshcall-router` and exposes a subprocess launcher passing `--shutdown-on-stdin-close`:

| Runtime | Entry point | Supported launcher options |
| --- | --- | --- |
| **Python** | `LocalRouter(...)` | `host` (`"127.0.0.1"`), `port` (`0`), `unix_path`, `pipe`, `max_frame_size`, `outbox_size`, `binary_path`, `auth_file`, `max_connections`, `metrics_listen`, `http_cors_origins`, `http_default_timeout`, `startup_timeout` (`10s`), `shutdown_timeout` (`5s`). |
| **TypeScript** | `LocalRouter.start({...})` / `new LocalRouter({...})` | `host`, `port` (`0`), `unixPath`, `pipe`, `maxFrameSize`, `outboxSize`, `binaryPath`, `authFile`, `maxConnections`, `metricsListen`, `httpCorsOrigins`, `httpDefaultTimeoutMs`, `startupTimeoutMs`, `shutdownTimeoutMs`. |
| **Go** | `StartLocalRouter(ctx, opts...)` / `NewLocalRouter(opts...)` | `WithHost` (`"127.0.0.1"`), `WithPort` (`8765`; pass `0` for ephemeral), `WithUnixSocket`, `WithPipe`, `WithHTTPConfig(defaultTimeout, corsOrigins...)`, `WithMetricsListen`, `WithAuthFile`, `WithRouterLimits(outboxSize, maxConnections)`, `WithRouterBinary`. |

> **Go caveat**: `WithMaxFrameSize` is a `MeshOption`, not a `LocalRouterOption`. To override `--max-frame-size` on a Go-spawned Router, set `MESHCALL_ROUTER_MAX_FRAME_SIZE` in the environment or launch `meshcall-router` directly.

### Machine readiness payload (`router.ready`)

Once listening, `meshcall-router` emits one JSON line on `stdout` (all diagnostic logs go to `stderr`):

- **Always present**: `kind` (`"router.ready"`), `protocol` (`"meshcall/1"`), `pid`.
- **Transport fields** (mutually exclusive): `host` and `port` (TCP), `unix_path` (Unix socket), or `pipe` (Windows named pipe).
- **Optional fields**: `metrics` (bound `--metrics-listen` address), `node` and `cluster_address` (when cluster mode is active).
- `router.ready` does not include a `url` field; `LocalRouter` wrappers derive `url` (`ws://`, `unix://`, `pipe://`) and `http_url` from `host`, `port`, `unix_path`, or `pipe`.

See [building and deploying `meshcall-router`](../meshcall-router/README.md) for container and release-binary instructions.
<!-- /mc:block -->

<!-- mc:block id="router.registration-routing" -->
## Registration and routing

### Handshake and role enforcement

1. **Upgrade authentication**: when auth is configured, the HTTP upgrade validates `Authorization` before accepting the WebSocket (missing header maps to `anonymous`; invalid credentials return HTTP `401`).
2. **Shared `5s` handshake timeout**: a single `5s` deadline covers receiving `hello` (including optional `hello.authorization`) and, for `role: "server"`, receiving and completing `server.register`.
3. **`hello` / `hello.ack`**: the peer declares `protocol: "meshcall/1"`, `role` (`"client"` or `"server"`), non-empty `peer_id`, optional `capabilities` (e.g. `["tunnels"]`), and — for servers — `instance_id`. An unauthorized role closes the socket with `1008`. The Router replies `hello.ack` with a 16-byte random hex `connection_id`.
4. **Role frame allowlist**: after handshake, client peers may send `call.open`, `call.cancel`, `stream.item`/`stream.end` (`direction: "client"`), `stream.window` (`direction: "server"`), `ping`, and `pong`. Server peers may send `server.drain`, `call.result`, `call.error`, `stream.item`/`stream.end` (`direction: "server"`), `stream.window` (`direction: "client"`), `ping`, and `pong`, plus one exception: `call.open` to `meshcall.router.v1.Endpoints/list`. Any other frame closes the connection with `1008`.
5. **Malformed frames**: if a post-handshake `client` frame fails decoding but still contains a non-empty `call_id` and `kind`, the Router replies with non-retryable `call.error` (`protocol_error`) and keeps the connection open. Any other decode error closes the connection.

### Service registration (`server.register`)

A `server` peer must send `server.register` whose `instance_id` matches `hello.instance_id`, declaring its `services`, `methods` (`unary`, `server_stream`, `client_stream`, `duplex`), `balance` policies, `targeted` flag, optional portable `contract`, and `max_inflight` (`0` = unlimited).

- **Validation & compatibility**: the Router rejects invalid or duplicate service names, the reserved `meshcall.router.` prefix, unauthorized services, `instance_ids` violations, invalid sticky keys, and conflicting registrations under the same service name (different `targeted` flag, or same method with a different `stream` shape or `balance` policy). Payload JSON Schemas are not compared at registration; schema validation runs on service instances and applicable client runtimes.
- **Method-superset rolling upgrades**: instances of the same service may register *supersets* of each other's methods. Each pool's method set is the union of its live instances' registrations (rebuilt whenever an instance leaves), and calls balance only over the instances that registered that method. Deploy new methods on new instances first while older instances keep serving existing methods without interruption.
- **Widest contract retained**: the Router keeps the contract from the registration with the highest method count in the pool (`len(methods)`), and `meshcall.router.v1.Registry` lists per-method serving `instances` (`meshcall router inspect` prints `on: ...` when a method runs on a subset).

### Route pinning and the four in-memory tables

1. **Byte-for-byte forwarding**: on `call.open`, after checking ACLs and stripping reserved `meshcall-tunnel-*` / `meshcall-token-*` metadata (injecting Router-owned tunnel/token metadata where applicable), the Router forwards the frame byte-for-byte so unknown extension fields and caller `metadata` reach the instance unchanged.
2. **Route pinning**: the Router records `(client, instance)` under `call_id`. Every subsequent `stream.item`, `stream.window`, `stream.end`, `call.cancel`, `call.result`, and `call.error` follows that pinned route; an active call or stream never switches instances.
3. **Teardown**: a terminal `call.result` or `call.error` removes the route and decrements `inflight` exactly once. A client `call.cancel` forwards cancellation and deletes the route immediately; later frames from the instance for that `call_id` are dropped.

The Router maintains four in-memory tables:

| Table | Key | Contents |
| --- | --- | --- |
| **Peers** (`peers`) | `*peer` | All connected WebSocket clients, servers, and active in-flight HTTP virtual clients. |
| **Instances** (`instances`) | `instance_id` | Local server peers plus remote cluster directory placeholders (`home != nil`). |
| **Service pools** (`services`) | `service` | Non-draining instances (sorted by `instance_id`), method union, `targeted` flag, widest contract, per-method round-robin cursors. |
| **Active routes** (`routes`) | `call_id` | Pinned client/instance (or node link), flow-control credits, deadline heap index, dedup entry (plus `forwarded` map for cluster loopback hops). |

In standalone mode, all four tables are ephemeral in memory. In [cluster mode](#router-cluster-high-availability), membership, the instance directory, temporary tokens, tunnels, and tunnel pins synchronize through etcd while connections, active routes, credits, breakers, and cursors remain node-local.

### Active ping probe takeover on duplicate `instance_id`

When an instance reconnects after a silent network drop (such as laptop sleep or NAT reset), its old half-open TCP socket may still be registered locally.

- **Eligibility**: if a newly connecting server presents an `instance_id` already held by a **local, non-draining** peer authenticated as the **same principal** (matching owner and `token_principal`; not triggered in unauthenticated development mode), the Router probes the old peer before rejecting the registration.
- **Active probe (`2s`)**: the Router sends a protocol `ping` with nonce `probe-<16-hex>` to the existing peer and waits up to `2s` for a matching `pong` (concurrent probes on the same peer join the in-flight probe).
- **Eviction on timeout**: if the old peer does not respond within `2s` (or its context closes), the Router evicts it immediately — removing it from `instances` and pools, marking its tunnels offline, cancelling the old socket, and synchronously removing its etcd directory entry in cluster mode — so the new connection takes over without waiting for `--idle-timeout` (`45s`).
- **Rejection when alive or held elsewhere**: if the old peer answers `pong`, the new registration closes with `1008` (`duplicate instance_id`). If the `instance_id` is draining locally or held on another cluster node, the Router closes with retryable `4503` (`instance_id_held`) so the instance backs off and retries.
<!-- /mc:block -->

<!-- mc:block id="router.balancing-targeting" -->
## Load balancing and targeted calls

### Balancing policies

Untargeted calls filter instances serving the requested method by: reachable node link (in cluster mode) → not avoided from a previous lost attempt (unless it is the only candidate) → below `max_inflight` → circuit breaker admits (`closed`, or `half_open` with no active probe). If no instance is eligible, the Router fails with `resource_exhausted` (`overloaded`) if any was full, else `unavailable` (`circuit_open`) if any had an open breaker, else `unavailable` (`no_instances`).

| Policy (`balance.kind`) | Selection rule | Failure / edge behavior |
| --- | --- | --- |
| `round_robin` | Advances a per-`(service, method)` cursor across candidates sorted by `instance_id`. | Default policy. |
| `least_inflight` | Picks the candidate with the lowest `inflight` count; lowest `instance_id` breaks ties. | `inflight` is tracked per instance across all services it registers. |
| `random` | Picks a uniformly random eligible candidate. | — |
| `sticky` | Extracts the declared `request.<field>` path, serializes it to canonical JSON, and picks the Rendezvous (HRW) winner. | Missing or non-JSON key fails with non-retryable `invalid_argument`. |
| `disabled` | Requires exactly one eligible candidate across the cluster. | `> 1` candidates fail with retryable `unavailable` (`balance_disabled`), allowing safe rolling handovers. |

**Sticky canonical JSON and HRW formula**:
- Sticky key paths must start with `request.` and must not end with `.`.
- The extracted value is serialized to compact canonical JSON: object keys sorted lexicographically, strings ASCII-escaped (`\uXXXX` / UTF-16 surrogate pairs for control and non-ASCII runes), full-precision integers (`-0` normalized to `0`), and floats formatted in fixed notation (appending `.0` to whole numbers) or scientific notation when `0 < |x| < 1e-4` or `|x| >= 1e16`.
- For each candidate, the Router computes `score = uint64_be(sha256(instanceID + "\0" + canonicalKey)[:8])` and selects the maximum score. Adding or removing an instance moves only the keys it wins or previously held.
- Streams balance only at `call.open`; an open stream never migrates.

**Cluster local-first preference vs. cluster-wide consistency**:
- `round_robin`, `least_inflight`, and `random` prefer eligible local instances (`home == nil`) and overflow to remote nodes only when no local instance is eligible (absent, full, or circuit-open).
- `sticky` and `disabled` always consider **all** eligible instances cluster-wide so sticky keys map identically on every edge and `disabled` enforces cluster-wide single-instance exclusivity.

### Targeted calls and `targeted: true`

Any `call.open` carrying `instance_id` bypasses both the load balancer and the per-instance circuit breaker (the caller chose the instance explicitly). The Router checks only existence, method registration, draining state, node-link reachability, and `max_inflight`:

| Condition | Error `code` | `details.reason` | `retryable` |
| --- | --- | --- | --- |
| Instance not registered for `service` (and not in offline grace) | `unavailable` | `instance_unknown` | `false` |
| Instance lost with its cluster node (within `--cluster-offline-grace`) or node link down | `unavailable` | `instance_offline` | `true` |
| Instance does not serve `method` | `method_not_found` | — | `false` |
| Instance has sent `server.drain` | `unavailable` | `instance_draining` | `true` |
| Instance is at `max_inflight` | `resource_exhausted` | `overloaded` | `true` |

Services whose instances hold distinct state declare `targeted: true` (Python `@service(..., targeted=True)`, TypeScript `@service(name, { targeted: true })`, Go `WithTargeted(true)`):
- Every instance of the service must agree on `targeted`.
- Untargeted `call.open` frames are rejected before routing with non-retryable `invalid_argument` (`instance_required`).
- Generated clients across all five codegen targets (`python`, `typescript`, `go`, `swift`, `kotlin`) bind `instance` in the client constructor (for example `ActorClient(mesh, "a")`, `new ActorClient(mesh, "a")`, `NewClient(mesh, "a")`, `ActorClient(mesh: mesh, instance: "a")`) so callers cannot omit or override the target per call.
- `meshcall router inspect` marks these services `[targeted]`, and `meshcall call ... --instance ID` targets one directly.
<!-- /mc:block -->

<!-- mc:block id="router.resilience-limits" -->
## Resilience, limits, and failure boundaries

### Instance drain (`server.drain`)

When a service instance prepares to stop, it sends `server.drain` (idempotent). The Router immediately removes it from every service pool (updating `draining: true` in etcd in cluster mode) and replies `server.drain.ack`. The `instance_id` remains reserved until the socket closes so in-flight calls complete cleanly. Python `await mesh.drain()`, TypeScript `await mesh.drain()`, and Go `mesh.Drain(ctx)` — plus normal exit from `run` / `serve` / `startServing` — invoke this automatically.

### Graceful Router shutdown

On `SIGTERM` or `SIGINT`, the Router enters drain mode (full rules in [protocol: Router shutdown](protocol.md#router-shutdown)):
- `/readyz` immediately answers HTTP `503` (`{"status":"stopping"}`).
- New WebSocket upgrades fail with HTTP `503` and `Retry-After: 1`; new `call.open` frames fail with retryable `unavailable` (`router_draining`).
- Idle connections close immediately with `1001`; busy connections close with `1001` once their final call completes and their outbox flushes.
- After `--shutdown-timeout` (default `10s`; `0` ends in-flight calls immediately), or immediately on a second `SIGTERM`/`SIGINT`, remaining in-flight calls fail with retryable `unavailable` (`router_shutdown`) and instances receive `call.cancel` (`reason: "router_shutdown"`). A `2s` close grace flushes final frames before hard-closing sockets.
- `--shutdown-on-stdin-close` (used by Python, TypeScript, and Go `LocalRouter` launchers) terminates via `Close()` as soon as stdin closes, ending in-flight calls immediately with `router_shutdown`. Embedding Go programs call `r.Shutdown()` to drain or `r.Close()` to stop at once.

### Capacity caps and per-instance circuit breaker

- **`max_inflight`**: declared per instance in `server.register` (`0` = unlimited). The Router routes around full instances and answers retryable `resource_exhausted` (`overloaded`) when all eligible instances are full.
- **Circuit breaker**: maintained per instance in memory. An instance failure is recorded when the Router deadline fires on its call, when it violates flow control, or when it answers `call.error` with code `internal` or `unavailable` (application errors such as `invalid_argument` do not count). After `--breaker-threshold` (default `5`, min `1`) consecutive failures, the breaker opens for `--breaker-cooldown` (default `10s`), then transitions to `half_open` admitting one probe call at a time: success resets failures and closes the breaker; failure reopens it. State is visible in `Snapshot()`, Registry, and Prometheus.

### Unary idempotency deduplication (5-tuple)

Non-sealed `unary` calls carrying `idempotency_key` (`<= 128` bytes) are deduplicated per **5-tuple**:

`(service, method, idempotency_key, instance_id, scope)`

- `instance_id` is `""` for untargeted calls (so targeted duplicates match only on the same instance).
- `scope` isolates callers: `"t:" + tunnel_id` on tunnel connections, `"p:" + token_principal` on temporary tokens with a `principal`, and `""` otherwise.
- **In-flight joining & replay**: concurrent duplicates join the active route (each joined waiter counts toward `--max-calls-per-connection`) and receive the same terminal frame with their own `call_id`. Cancelling a waiter removes only that waiter. Settled terminal frames (`call.result` and application `call.error`) are cached for **`60s`** in a FIFO table capped at **`4096`** entries (in-flight entries are never evicted; the cache resets harmlessly on Router restart).
- **Transport failures vs. settled `call.error`**: transient routing/node failures (`dedupTransportFailure`) fail in-flight waiters without populating the replay cache. Failures with reason `instance_lost`, `node_lost`, `instance_offline`, `instance_draining`, or `overloaded` also leave a `60s` tombstone recording `lastInstance` so the next retry prefers another instance; failures with reason `deadline_exceeded`, `flow_control_violation`, `router_draining`, `router_shutdown`, or `cancelled` clear without avoiding an instance.
- **Exclusions**: `duplex` calls carrying `idempotency_key` fail with non-retryable `invalid_argument` (`idempotency_key_on_duplex`). E2E-sealed calls are never deduplicated.

### Three-layer deadlines, idle timeout, and liveness pings

- **Deadlines** (see [protocol: Timeouts](protocol.md#timeouts)): the Router maintains a single min-heap (`deadlineHeap`) over all routed calls carrying `timeout_ms` and fires at `timeout_ms + --deadline-grace` (default `500ms`; cluster ingress hops add `+1s` or `+2s` slack). On expiry, the client receives `deadline_exceeded` (`details.source = "router"`), the instance receives `call.cancel` (`reason: "deadline_exceeded"`), the instance's breaker records a failure, and the route is freed. The Router does not enforce `idle_timeout_ms`.
- **Idle timeout & pings**: the Router answers peer `ping` frames with `pong` and closes any client or server connection silent for `--idle-timeout` (default `45s`, min `1s`; SDKs ping every `15s` by default). The Router also initiates `ping` actively in two cases: same-principal duplicate `instance_id` probes (`probe-<16-hex>`, `2s` timeout) and inter-node cluster links (`5s` interval, `15s` idle timeout).

### Outbox, flow-control enforcement, and hard limits

Every peer connection (and cluster link) owns a byte-bounded outbox with per-call FIFO ordering and round-robin scheduling across calls:
- Each queued frame is charged `len(encoded_bytes) + 512` bytes (preventing tiny-frame floods while always admitting one max-size frame into an empty outbox).
- Priority control frames (`call.cancel`, `stream.window`, `ping`, `pong`) at a call's head are scheduled ahead of data frames without overtaking that call's queued `call.open`.
- Per-frame WebSocket write timeout is `10s`. If a peer stops reading and its outbox exceeds `--outbox-size`, the Router disconnects it and increments `meshcall_router_outbox_drops_total`.
- **Flow control**: the Router tracks granted `clientCredit` and `serverCredit` per route. Forwarding a `stream.item` with zero remaining credit is rejected immediately: the item is dropped, the call ends with non-retryable `protocol_error` (`flow_control_violation`), the instance receives `call.cancel`, and both connections stay up (recording a breaker failure if the instance violated credit).

| Limit / constant | Default / value | Exceeded behavior |
| --- | --- | --- |
| `--max-frame-size` | `64 MiB` (max `64 MiB`, min `1 B`) | Connection closed / HTTP `400` (`http_body`) |
| `--outbox-size` | `256 MiB` (`>= max-frame-size`, `+512 B`/frame) | Slow peer disconnected; `meshcall_router_outbox_drops_total++` |
| `--max-calls-per-connection` | `1000` (`0` = unlimited; includes dedup joins) | Retryable `resource_exhausted` (`overloaded`), connection stays open |
| `--max-routes` | `65536` (`>= 1`) | Retryable `resource_exhausted` (`overloaded`) |
| `--max-tunnels` | `65536` (`>= 1`, active tunnels + pending offers) | Retryable `resource_exhausted` (`overloaded`) |
| Dedup cache capacity / TTL | `4096` entries / `60s` | Oldest settled entry evicted FIFO |
| WebSocket write timeout | `10s` per frame | Peer disconnected |

When a client disconnects, the Router cancels all of its active service calls (`reason: "client_disconnected"`). When a service instance disconnects, all of its active client calls fail with retryable `unavailable` (`instance_lost`). Restarting a Router drops all active routes without automatic call replay or stream resumption; in standalone mode, registrations, tokens, and tunnels are also lost, whereas in cluster mode tokens and tunnels persist in etcd.
<!-- /mc:block -->

<!-- mc:block id="router.cluster-ha" -->
## Router cluster high availability

Multiple TCP `meshcall-router` nodes form an HA cluster backed by shared **etcd** (`--cluster-etcd`). Every edge sees the cluster-wide instance directory, temporary tokens, and tunnels, and forwards calls to remote instances over persistent, mutually authenticated inter-node WebSocket links. Local Routers (`--unix-socket`, `--pipe`, or `LocalRouter`) always run standalone and cannot join a cluster.

### etcd key schema and lease semantics

All keys live under `/meshcall/<cluster>/` (where `<cluster>` is `--cluster-name`, default `meshcall`; `NodeID` defaults to `node-<12-hex>`, max `128` bytes without `/`):

| Key pattern | Lease | Purpose & bounds |
| --- | --- | --- |
| `/meshcall/<cluster>/nodes/<nodeID>` | **Leased** (`--cluster-lease-ttl`, default `10s`, renewed every `LeaseTTL/3`) | Node membership: `address`, `public_urls`, `started`. Duplicate live `NodeID` fails startup. |
| `/meshcall/<cluster>/instances/<instanceID>` | **Leased** (same node lease) | Instance directory: `node`, `owner`, `peer_id`, `services` (with contracts), `max_inflight`, `capabilities`, `draining`. Hard `1 MiB` JSON cap per entry (below etcd's `1.5 MiB` request limit). |
| `/meshcall/<cluster>/tokens/<tokenID>` | **Unleased** | Shared temporary tokens (SHA-256 digest, issuer, principal, ACLs, expiry, `revoked`). Survives individual edge restarts. |
| `/meshcall/<cluster>/revocations/<sha256>` | **Unleased** | On-demand JWT principal revocations (`issuer`, `principal`, `not_before_unix_s`, `expires_at_unix_ms`), replicated across edges and cleaned up by Leader GC past expiry + `LeaseTTL`. |
| `/meshcall/<cluster>/tunnels/<tunnelID>` | **Unleased** | Shared tunnels (digest, owner, target `instance_id`, principal, scopes, expiry, `max_connections`, `e2e_key`, `host_user`, `host_node`, `host_peer_id`, `online`, `closed_reason`). Survives edge restarts and host failover. |
| `/meshcall/<cluster>/pins/tunnels/<tunnelID>/<nodeID>` | **Leased** (same node lease) | Active tunnel pin held while a node serves live connections within `2 * LeaseTTL` of (or past) tunnel expiry, protecting it from Leader GC. |

Store calls use a `3s` operation timeout; asynchronous store writes buffer in a `4096`-entry queue and reconcile automatically on each lease renewal. Watch reconnects back off from `100ms` to `2s`.

### Inter-node links (`/cluster/v1/link`)

Edges maintain a full mesh of one WebSocket connection per node pair over `--cluster-listen` (dialing `--cluster-advertise` if set; `--cluster-advertise` is mandatory when `--cluster-listen` uses an unspecified IP such as `0.0.0.0`):
- **Deterministic dialer**: the node with the **lexicographically smaller `NodeID`** dials `ws(s)://<addr>/cluster/v1/link` (backoff `50ms` to `2s`).
- **4-frame HMAC-SHA256 mutual challenge (`5s` timeout)**:
  1. Dialer sends `node.hello` (`protocol`, `cluster`, `node_id`, 16-byte random hex `nonce`).
  2. Acceptor replies `node.hello.ack` (`node_id`, `nonce`, acceptor `proof`).
  3. Dialer verifies acceptor `proof` and sends `node.auth` (dialer `proof`).
  4. Acceptor verifies dialer `proof` and replies `node.ready`.
  - Each `proof` is `HMAC-SHA256(key, "meshcall-node-link\0" + role + "\0" + cluster + "\0" + dialer + "\0" + acceptor + "\0" + dialerNonce + "\0" + acceptorNonce + "\0")` using `--cluster-key-file` or `MESHCALL_ROUTER_CLUSTER_KEY` (`>= 16` bytes), preventing replay and reflection.
- **Optional mTLS**: set `--cluster-tls-cert` and `--cluster-tls-key` (TLS 1.2+) to encrypt links, and add `--cluster-tls-ca` to enforce mutual client-certificate verification.
- **Keepalive & frame slack**: links send `ping` every `5s`, close after `15s` idle, and allow `MaxFrameSize + 64 KiB` (`linkFrameSlack`) per frame to accommodate `cluster_scope` / `cluster_target`. A link drop fails in-flight forwarded calls with retryable `unavailable` (`node_lost`) and cancels calls on the home node with `reason: "node_lost"`.

### Cross-node routing, dedup-owner forwarding, and deadline slack

| Call category | Forwarding path | Deadline backstop slack |
| --- | --- | --- |
| **Targeted call / `TunnelHost` call** | Ingress sets `cluster_scope` and forwards to the instance's home node, which performs local deduplication and routing. | `+1s` on ingress |
| **Untargeted call (non-dedup)** | Ingress picks a remote instance, sets `cluster_target = instance_id` (keeping `instance_id` empty), and forwards to its home node. | `+1s` on ingress |
| **Untargeted keyed unary call** | Ingress selects the dedup owner across self + connected nodes via HRW `sha256(nodeID + "\0" + dedupKey)[:8]` and forwards with `cluster_scope`. The owner deduplicates and balances; if the chosen instance resides back on the ingress node (`I -> O -> I` loopback), the owner rewrites the outbound `call_id` to `meshcall-hop-<24-hex>` (tracked in `forwarded`) to prevent `call_id` collisions on the shared link. | `+2s` on ingress; `+1s` on dedup owner when forwarding to a remote home node |

### Fencing, offline grace, and store outage grace

- **Fencing (`4503` `instance_id_held`)**: if a node loses its lease or watch reports another node took an `instance_id`, the stale node fences its local peer by closing with retryable `4503` (`instance_id_held`). Likewise, if an instance reconnects to a new edge before its old node's lease expires, `Store.Create` fails and the new edge closes with retryable `4503` (`instance_id_held`) so SDKs back off and retry.
- **Offline grace (`--cluster-offline-grace`, default `60s`)**: when a remote node disappears or loses its lease, remaining edges store tombstones for its instances for `--cluster-offline-grace` and answer targeted calls with retryable `unavailable` (`instance_offline`) instead of non-retryable `instance_unknown`.
- **Store outage grace (`--cluster-store-grace`, default `5m`)**:
  - While etcd is unreachable, store-mutating operations (new instance registrations, `issue_token`/`renew_token`/`revoke_token`, `TunnelService/open`/`revoke`) fail with retryable `4503` / `unavailable` (`cluster_store_unavailable`).
  - Established connections, in-flight calls, and static Basic / API key auth keep flowing.
  - Cached temporary tokens and tunnels continue admitting new connections until `--cluster-store-grace` expires; afterward, new token/tunnel handshakes fail with HTTP `503` (`cluster_store_unavailable`, or `4503` in `hello`) so revocations cannot be silently bypassed.
  - `/readyz` continues returning HTTP `200` with `{"status":"ready","cluster_store":"unavailable"}` so load balancers do not drop every edge during an etcd outage; the outage is surfaced in `meshcall_router_cluster_store_up` (`0`) and `meshcall router inspect`.

### Tunnel pins, deterministic Leader GC, CAS, and watch-lag fallback

- **Tunnel pins & Leader GC**: the live node with the **lexicographically smallest `NodeID`** acts as the deterministic GC leader, triggered on every lease renewal on a dedicated GC goroutine so lease `KeepAlive` and call routing (`r.mu`) are never stalled. It deletes expired entries in batches of up to `1024` tokens and `1024` tunnels using up to `16` concurrent store deletes, continuing across consecutive batches whenever a backlog of expired tokens remains. An expired token (with `connections == 0`) or expired tunnel (with `connections == 0` and zero entries under `pins/tunnels/<tid>/`) is deleted from etcd once `gcGrace = LeaseTTL` has elapsed past expiry.
- **Graceful `expiredGC`**: if another node still holds live connections when Leader GC deletes an expired token or tunnel from etcd, that node sets `expiredGC = true` instead of disconnecting active peers, letting live connections finish and cleaning up locally when the final connection closes.
- **Tunnel CAS**: host-disconnect updates (`online = false`) use `CompareAndPut` against the last serialized store entry (`rawEntry`) so a stale node cannot overwrite a reconnected host's entry on a new edge.
- **Watch-lag fallback**: if a forwarded tunnel call arrives on the host edge before its watch stream delivers the newly opened tunnel key, the edge executes a single direct `Store.Get` lookup before failing with `instance_offline`.
- **Edge discovery**: edges advertise `--cluster-public-url` through `meshcall.router.v1.Endpoints/list`; Go, Python, TypeScript (Node and `WebMeshCallServer`), Swift, and JVM runtimes refresh edge lists automatically and fail over across healthy edges on reconnect.
<!-- /mc:block -->

<!-- mc:block id="router.auth-acl" -->
## Accounts, API keys, and ACL configuration

Enable authentication with `--auth-file PATH` (`MESHCALL_ROUTER_AUTH_FILE`) or an inline JSON document in `MESHCALL_ROUTER_AUTH` (mutually exclusive — supplying both fails startup). Omitting both enables development mode (no authentication; `AuthService` is disabled; anyone may open tunnels). Auth configuration is loaded once at startup; restart the Router to apply changes.

### JSON schema and validation rules

The JSON decoder enforces `DisallowUnknownFields` and rejects trailing tokens. **A file is valid whenever `len(users) + len(api_keys) + len(jwt_issuers) > 0`** — an auth document containing only `api_keys` or only `jwt_issuers` (and no `users`) is valid (the Router synthesizes an internal dummy hash for constant-time Basic rejection).

```json
{
  "users": [
    {
      "username": "app",
      "password_hash": "pbkdf2-sha256$600000$<32-hex-salt>$<64-hex-key>",
      "roles": ["client"],
      "call": [
        "chat.v1.ChatService/send",
        "chat.v1.ChatService/history",
        "meshcall.router.v1.AuthService/*",
        "meshcall.router.v1.Registry/*"
      ]
    },
    {
      "username": "box-a",
      "password_hash": "pbkdf2-sha256$600000$<32-hex-salt>$<64-hex-key>",
      "roles": ["server"],
      "register": ["dev.v1.Workspace"],
      "instance_ids": ["box-a"]
    },
    {
      "username": "anonymous",
      "roles": ["client"],
      "call": ["status.v1.Health/*"]
    }
  ],
  "api_keys": [
    {
      "id": "ci-bot",
      "key_hash": "<64-hex-sha256-digest>",
      "roles": ["client"],
      "call": ["build.v1.Jobs/*"]
    }
  ],
  "jwt_issuers": [
    {
      "issuer": "aa-control",
      "audience": "meshcall",
      "max_ttl_seconds": 3600,
      "roles": ["client", "server"],
      "register": ["*"],
      "call": ["*"],
      "keys": [
        {
          "kid": "k1",
          "public_key": "<32-byte-ed25519-pubkey-base64url-or-pem>"
        }
      ]
    }
  ]
}
```

| Field | Constraints & semantics |
| --- | --- |
| `users[].username` | Non-empty, unique, must not contain `:`, `\r`, or `\n`. |
| `users[].password_hash` | Generated by `meshcall-router hash-password`: `pbkdf2-sha256$600000$<32-hex-salt>$<64-hex-key>` (PBKDF2-HMAC-SHA256, `600,000` iterations, 16-byte random salt; passwords `1..1024` UTF-8 bytes). |
| `api_keys[].id` | Non-empty, unique, must not contain `_`, `:`, spaces, `\r`, or `\n`. Identity is reported as `api-key:<id>`. |
| `api_keys[].key_hash` | 64-char hex SHA-256 digest of the `mk_<id>_<64-hex>` secret generated by `meshcall-router new-api-key ID`. Checked via single constant-time hash lookup; cannot issue temporary tokens (may open tunnels if permitted in `call`). |
| `jwt_issuers[].issuer` | Non-empty, unique, must not contain `:`, `\r`, or `\n`. Verified JWTs report `username: "jwt:<issuer>"` and carry `sub` as `principal` (`<= 512` B). |
| `jwt_issuers[].audience` | Optional; when non-empty, requires JWT `aud` (string or string array) to contain this value. |
| `jwt_issuers[].max_ttl_seconds` | Optional (`>= 1`, default `3600`); JWT `exp - iat` must not exceed `min(max_ttl_seconds, --token-max-ttl)`. |
| `jwt_issuers[].keys[]` | At least one Ed25519 verification key `{kid, public_key}` (`kid` unique per issuer; `public_key` accepts 32-byte raw base64url, standard base64, or PKIX PEM `PUBLIC KEY`). Only `alg: "EdDSA"` is accepted; verified JWTs consume zero `--max-tokens` slots and use a bounded 4096-entry / `30s` cache with live expiry and revocation checks. |
| `roles` | Non-empty list containing `"client"`, `"server"`, or both. |
| `register` | Exact service names or `"*"` (no partial wildcards or `/`). Omitted grants nothing; independent of `call`. |
| `call` | `"service/method"`, `"service/*"`, or `"*"`. Omitted grants nothing; independent of `register`. |
| `instance_ids` | Optional on `users`, `api_keys`, and `jwt_issuers`. If present, **must be non-empty** and contain exact non-empty IDs (no `*`, `\r`, `\n`); omit to allow any ID. Registering another ID closes with `1008`. Always bind tunnel target instances to prevent offline impersonation. |
| Reserved `anonymous` user | Optional `users` entry with `username: "anonymous"`: must omit `password_hash`, omit `register`, set `roles: ["client"]` only, and cannot issue tokens or tunnels (anything else fails startup). Without it, anonymous callers may connect but every call fails with `permission_denied`. |

Generate credentials with the built-in subcommands:
- `meshcall-router hash-password`: reads password from stdin (stripping trailing `\r\n`, max `1024` UTF-8 bytes) and prints `password_hash` to stdout.
- `meshcall-router new-api-key ID`: prints `mk_<id>_<64-hex>` once to stdout and a ready-to-paste `api_keys` JSON entry to stderr.
- `meshcall-router new-jwt-key [KID [ISSUER]]`: prints a 32-byte Ed25519 private key seed (base64url) to stdout and the matching public key plus `jwt_issuers` JSON snippet to stderr.

### Authentication channels, PBKDF2 limits, and failure codes

- **Header vs. `hello.authorization`**: accounts use `Authorization: Basic ...`; API keys (`mk_`), temporary tokens (`mt_`), and tunnel credentials (`mtun_` / `mtun_e2e.`) use `Authorization: Bearer ...` (never in query strings). Peers that cannot set upgrade headers (such as browsers using `meshcall/web`) connect without `Authorization` and send the same value in `hello.authorization`. Presenting credentials in both places closes with `1008` (`credentials sent twice`).
- **Authenticate at connect, authorize at call**: missing credentials map to `anonymous`; presented invalid credentials fail with HTTP `401` before upgrade (never downgraded to `anonymous`). Over `hello.authorization`, failures close with `4000 + HTTP status`: `4401` (invalid credentials), `4403` (permission denied), `4429` (tunnel `max_connections` reached), or `4503` (auth busy or `cluster_store_unavailable`). Disallowed roles or registrations close with `1008`; unauthorized calls return `permission_denied` (HTTP `403`) whether or not the target exists.
- **PBKDF2 concurrency limiter & Basic cache**: at most **`8`** PBKDF2 password checks run concurrently (overflow returns HTTP `503` / `4503` `authentication busy`). Successful Basic checks are cached in memory for **`1m`** (keyed by SHA-256 of the header, up to **`1024`** entries, cleared on cap; failures are never cached). Frequent HTTP callers should still prefer API keys or temporary tokens.
- **Client redirect & metadata hygiene**:
  - Python requires `websockets 16.1+` so cross-origin redirects strip `Authorization` headers; Node clients do not follow redirects by default.
  - On every `call.open`, the Router strips any caller-supplied `meshcall-tunnel-*` and `meshcall-token-*` metadata keys (case-insensitively) before injecting Router-owned identity metadata.
- **Connection caps**: `--max-connections` (default `10000`, WebSocket upgrades only, enforced before authentication; excess gets HTTP `503` + `Retry-After: 1`) and `--max-anonymous-connections` (default `1000`, carved inside `--max-connections`; excess gets HTTP `503` + `Retry-After: 1`).
- Cross-origin browser WebSockets require their origin in `--http-cors-origin`, which governs both HTTP and WebSocket upgrades (see [protocol: Connection handshake](protocol.md#connection-handshake)).
<!-- /mc:block -->

<!-- mc:block id="router.http-gateway" -->
## HTTP v1 gateway

The Router's main listener serves HTTP endpoints under `/v1/` plus unauthenticated health probes (full wire mapping in [protocol: HTTP calls](protocol.md#http-calls)). Every call runs as a short-lived virtual client peer inside the Router, inheriting identical ACLs, balancing, deadlines, circuit breakers, deduplication, targeting, and tunnel enforcement; closing the HTTP request cancels the underlying call.

### Endpoints

| Method & path | Behavior & auth |
| --- | --- |
| `POST /v1/call/{service}/{method}` | Invokes `unary`, `server_stream`, or `client_stream`. Returns HTTP `405` (`method_not_found`, `duplex_over_http`) for `duplex`; non-`POST` returns HTTP `400` (`http_method`) with `Allow: POST`. |
| `GET /v1/services` | Proxies to `meshcall.router.v1.Registry/list` (filtered by caller ACLs). |
| `GET /v1/services/{service}` | Proxies to `meshcall.router.v1.Registry/describe` (returns `404` / `method_not_found` if absent or unauthorized). |
| `GET /v1/openapi.json` | Live OpenAPI `3.1.0` document for callable services (requires `meshcall.router.v1.Registry/list`). Lifts all `#/$defs/` references into `#/components/schemas/` with unique names, sets `x-meshcall-stream` and `x-meshcall-annotations`, omits `duplex` methods, and emits `bearer`/`basic` `securitySchemes` when auth is enabled. |
| `GET /healthz` | Unauthenticated liveness probe: `200 {"status":"ok"}` (`Cache-Control: no-store`). |
| `GET /readyz` | Unauthenticated readiness probe: `200 {"status":"ready"}` (or `{"status":"ready","cluster_store":"up"|"unavailable"}` in cluster mode); `503 {"status":"stopping"}` while draining. |

### Streaming (NDJSON) and backpressure

- **`server_stream`**: Router sends `Content-Type: application/x-ndjson` and `X-Accel-Buffering: no`, flushing `{"item":...}` per item followed by `{"end":{"trailers":...}}` or `{"error":...,"trailers":...}` (errors occurring before the first item return a standard JSON error response with the mapped HTTP status). The Router grants an initial credit of **`128`** items and replenishes **`64`** every `64` items flushed, translating TCP backpressure directly to the service instance.
- **`client_stream`**: requires `Content-Type: application/x-ndjson` (else HTTP `415` / `http_content_type`). Line 1 is the JSON request payload; subsequent non-blank lines are streamed one-per-credit as the instance grants `stream.window`. Each line is bounded by `--max-frame-size` and the `--idle-timeout` read deadline.
- Behind reverse proxies (such as nginx), disable buffering (`proxy_request_buffering off; proxy_buffering off;`).

### Request/response headers, CORS, and HTTP limits

| Header | Direction | Semantics |
| --- | --- | --- |
| `Authorization` | Request | `Basic ...` or `Bearer ...` on every request; auth failures return JSON error envelopes. |
| `MeshCall-Timeout-Ms` | Request | Positive integer call deadline in milliseconds. |
| `MeshCall-Idle-Timeout-Ms` | Request | Positive integer stream idle timeout in milliseconds. |
| `Idempotency-Key` | Request | Unary idempotency key (`<= 128` bytes). |
| `MeshCall-Instance` | Request | Explicit target `instance_id`. |
| `MeshCall-Meta-<key>` | Request | Forwarded in `metadata` with `<key>` lowercased. |
| `MeshCall-Trailer-<key>` | Response | Returned response trailers on `unary`, `client_stream`, and pre-first-item errors. |

- **CORS (`--http-cors-origin`)**: repeatable or comma-separated exact origin match or `*`. Sets `Access-Control-Allow-Origin: <origin>`, `Vary: Origin`, and `Access-Control-Expose-Headers: *`; answers `OPTIONS` preflight (`GET, POST`, `Access-Control-Allow-Headers: Authorization, *`, `Access-Control-Max-Age: 600`; HTTP `403` for disallowed origins). The same allowlist governs cross-origin WebSocket upgrades.
- **Timeouts and limits**:
  - `--http-default-timeout` (default `30s`) applies **only** to `unary` and `client_stream` requests omitting `MeshCall-Timeout-Ms` (never to `server_stream`), and is automatically clamped to `--http-max-timeout` when `--http-max-timeout` is set lower.
  - `--http-max-timeout` (default `0` = no maximum) rejects longer `MeshCall-Timeout-Ms` values with HTTP `400` (`invalid_argument` / `http_header`).
  - `--http-max-inflight` (default `10000`) caps concurrent HTTP requests; excess returns HTTP `429` with `Retry-After: 1` (`resource_exhausted` / `overloaded`).
  - Hard HTTP server bounds: `ReadHeaderTimeout: 5s`, `MaxHeaderBytes: 16 KiB`, `IdleTimeout: 120s`, request payload `<= --max-frame-size`.

```bash
curl http://127.0.0.1:8765/v1/call/demo.v1.Counter/add -d '{"a": 1, "b": 2}'
curl -N http://127.0.0.1:8765/v1/call/demo.v1.Counter/count -d '{"n": 5}'
curl http://127.0.0.1:8765/v1/openapi.json
printf '{"offset":0}\n{"value":1}\n{"value":2}\n' | \
  curl http://127.0.0.1:8765/v1/call/demo.v1.Sum/sum -H 'Content-Type: application/x-ndjson' --data-binary @-
meshcall call demo.v1.Counter.add '{"a": 1, "b": 2}' --http
```
<!-- /mc:block -->

<!-- mc:block id="router.builtin-services" -->
## Built-in Router services

All built-in services live under the reserved `meshcall.router.` namespace and use standard unary `call.open` / `call.result` / `call.error` framing.

### `meshcall.router.v1.Registry`

Exposes live registered services, instance health, and portable contracts (large response sorting, contract parsing, and JSON marshaling run outside the Router's forwarding lock):
- `list {}`: returns `{services, cluster?}` where each service includes `name`, `version`, `description`, `targeted`, `instances` (`id`, `inflight`, `max_inflight`, `breaker`, `draining`, plus `node` in cluster mode), and `methods` (`name`, `stream`, `balance`, `description`, `annotations`, `deprecated`, `parameters`, `duplex_reason`, `instances`). In cluster mode, `cluster` reports `{node, store: "up"|"unavailable", nodes: [{id, connected}]}` (internal link addresses are omitted), and remote instances' `inflight`/`breaker` reflect this edge's forwarded view.
- `describe {service}`: returns the same service view plus its ACL-filtered `contract` JSON.
- `describe_instance {instance_id}`: O(1) single-instance lookup returning `{id, inflight, max_inflight?, breaker, draining, node?, capabilities?, services: [{name, targeted, methods: [{name, stream, balance}]}]}` filtered by caller permissions (draining instances remain queryable).
- **ACL & anti-enumeration**: open in development mode; with auth enabled requires `meshcall.router.v1.Registry/*` (or per-method) in `call` and filters results to methods the caller may invoke (and on tunnels, only the tunnel's target instance and scoped methods). Describing an unauthorized or absent service returns `method_not_found`; describing an unauthorized, foreign-tunnel, or absent instance returns non-retryable `unavailable` (`instance_unknown`).

### `meshcall.router.v1.AuthService`

Requires auth mode (returns `unauthenticated` in development mode). Only `users` accounts (not temporary tokens, API keys, tunnels, or `anonymous`) may issue, renew, revoke, or list tokens.

| Method | Request | Permission & notes |
| --- | --- | --- |
| `whoami` | `{}` | Any authenticated client identity (no explicit `call` ACL required). Returns `username`, `roles`, `register`, `call`, `expires_at_unix_ms`, plus optional `instance_ids`, `principal`, and `tunnel`. |
| `issue_token` | `ttl_seconds`, `scopes`, `principal?` | Account with `call` ACL. Returns `token` (`mt_...`, returned once), `token_id` (`tok_<24-hex>`, safe to log), `expires_at_unix_ms`, effective `scopes`, `principal?`. |
| `renew_token` | `token_id`, `ttl_seconds` | Account with `call` ACL; own active tokens only. Moves expiry without changing secret or disconnecting; unknown/revoked/expired tokens return `invalid_argument` (`token_expired`). |
| `revoke_token` | `token_id` | Account with `call` ACL; own tokens only. Returns `{revoked}`; immediately closes every connection on the token with `4401` `token_revoked` (including expired tokens still holding connections). |
| `list_tokens` | `{}` | Account with `call` ACL; lists own active tokens (plus expired ones still holding connections), never secrets. |
| `revoke_principal` | `principal`, `ttl_seconds?`, `issuer?` | Account with `call` ACL. Records a lightweight JWT revocation (`not_before = now`, `expires = now + ttl_seconds`; default `max(3600, max JWT TTL)` clamped to `--token-max-ttl`; empty `issuer` matches all issuers), immediately closes matching live JWT connections (`iat <= not_before`) with `4401` `token_revoked`, and returns `{revoked, disconnected, expires_at_unix_ms}`. Replicated via etcd in cluster mode. |

- **Scopes & bounds**: `1..128` unique concrete business services (no wildcards or `meshcall.router.*`). Each scope takes `methods` (`["*"]` or method names), optional `register: true` (Python `RouterScope(register_service=True)`), and optional `instance_ids` (valid on registration scopes only; inherits or narrows the issuer's `instance_ids`). Requested scopes exceeding the issuer fail with `permission_denied`.
- **Principal & limits**: optional `principal` (`<= 512` UTF-8 bytes) is injected by the Router as `meshcall-token-principal` on every WebSocket and HTTP call. `ttl_seconds` must be `1` .. `--token-max-ttl` (default `720h` / 30 days; SDK default `900s`; excess fails with `invalid_argument`, `ttl_too_long`, `details.max_ttl_seconds`). At most `--max-tokens` (default `65536`, including expired tokens still holding connections; excess fails with retryable `resource_exhausted` / `overloaded`).
- **Expiry semantics**: expiry blocks **new** connections only; established connections stay up until closed or revoked.
- **Standalone vs. cluster persistence**: in **standalone mode**, temporary tokens live in process memory only and are lost when the Router restarts. In **cluster mode**, tokens are persisted in etcd as unleased keys (`/meshcall/<cluster>/tokens/<tokenID>`), synchronized across all edges, survive individual node restarts, propagate `revoke_token` cluster-wide, use `PutIfExists` on `renew_token` (never resurrecting revoked tokens), and are removed by Leader GC once expired past `LeaseTTL` with zero active connections (`expiredGC` preserves live peers).

```python
import os
from meshcall import Mesh, Router, RouterCredentials, RouterScope

credentials = RouterCredentials(username="app", password=os.environ["ROUTER_PASSWORD"])
async with Mesh(Router(uri), credentials=credentials) as issuer_mesh:
    issued = await issuer_mesh.auth.issue_token(
        scopes=[RouterScope(service="chat.v1.ChatService", methods=["send", "history"])],
        ttl_seconds=900,
    )
    async with Mesh(Router(uri), token=issued.token) as scoped_mesh:
        # Pass scoped_mesh to a generated client: ChatServiceClient(scoped_mesh)
        pass
    await issuer_mesh.auth.revoke_token(issued.token_id)
```

```typescript
import { Mesh, Router } from "meshcall";

await using issuerMesh = await Mesh.connect(new Router(uri), {
  credentials: { username: "app", password: process.env.ROUTER_PASSWORD! },
});
const issued = await issuerMesh.auth.issueToken(
  [{ service: "chat.v1.ChatService", methods: ["send", "history"] }],
  900,
);
await using scopedMesh = await Mesh.connect(new Router(uri), { token: issued.token });
// Pass scopedMesh to a generated client: new ChatServiceClient(scopedMesh)
await issuerMesh.auth.revokeToken(issued.token_id);
```

### `meshcall.router.v1.TunnelService` and `meshcall.router.v1.TunnelHost`

Issues credentials scoped to a single service instance (full wire details in [protocol: Tunnels](protocol.md#tunnels) and [protocol: End-to-end encryption](protocol.md#end-to-end-encryption)). Issuers must be `users` accounts or `api_keys` (or anyone in dev mode) with `TunnelService/*` and the delegated service methods in their `call` ACL.

- **`open {instance_id, scopes, principal, ttl_seconds, max_connections?, e2e_key?, intersect_scopes?}`**: validates `principal` (`1..512` B), `ttl_seconds` (`1..86400`), `scopes` (`1..128` services; with `intersect_scopes: true`, intersects requested scopes against the target instance's registered services/methods in O(1) while still enforcing issuer `call` permissions strictly on every requested scope, returning non-retryable `unavailable` / `no_matching_scopes` when empty), and `--max-tunnels` (default `65536`). The Router sends `meshcall.router.v1.TunnelHost/offer` (`10s` timeout) with the effective scopes to the target instance, which must opt in (Python `accept_tunnels=True`, TypeScript `{ acceptTunnels: true }`, Go `meshcall.WithAcceptTunnels(decide)`). Once accepted, returns `tunnel_id` (`tun_<24-hex>`), `credential` (`mtun_...`, or `mtun_e2e....` with `e2e_key`), effective `scopes`, and metadata.
- **`revoke {tunnel_id}`** and **`list {instance_id?, principal?}`**: operate on the issuer's own tunnels (`list` accepts optional exact-match `instance_id` and `principal` filters; `{}` lists all). `revoke` closes every connection on the tunnel with `4401` `tunnel_revoked` and notifies the host via `meshcall.router.v1.TunnelHost/closed`.
- **Tunnel connection view**: clients see only the target instance's scoped methods, omit `instance_id` on calls, cannot call outside scope (`permission_denied` / `tunnel_scope`), and receive Router-injected `meshcall-tunnel-id` and `meshcall-tunnel-principal` metadata. On host reconnect, the Router re-offers active tunnels (`resumed: true`) only if the reconnecting peer matches the original `hostUser` and `"tunnels"` capability (otherwise closing with `instance_changed`).
- **End-to-end encryption (`e2e_key`)**: pinning a 32-byte base64url X25519 public key switches the credential to `mtun_e2e.` and adds `credential_digest` (SHA-256 of credential) to the offer. The Router rejects unsealed calls — including all HTTP calls — with `permission_denied` (`tunnel_e2e_required`), answers `AuthService`/`Registry` in clear, routes `meshcall.router.v1.TunnelHost/handshake` to the host, and never deduplicates sealed calls. Refusal with `e2e_key_mismatch` on re-offer closes the tunnel with `4401` `key_changed`. The Router relays client-authentication handshakes (`IK` / `IKpsk2` pairing) opaquely and plays no part in peer admission.
- **Standalone vs. cluster persistence**: in **standalone mode**, tunnels live in memory only and are lost on Router restart. In **cluster mode**, tunnels are persisted as unleased keys in etcd (`/meshcall/<cluster>/tunnels/<tunnelID>`), survive edge restarts and cross-node host failover, stay alive past expiry while pinned via `/meshcall/<cluster>/pins/tunnels/...`, propagate revocations/closes globally (with 3 retries), and are cleaned up by Leader GC once unpinned and past expiry + `LeaseTTL`.

### `meshcall.router.v1.Endpoints`

- **`list {}`**: returns `{endpoints: [{url, node?}], refresh_after_seconds, stale?}`.
- **ACL-free for both roles**: callable without any `call` ACL entry by both `client` and `server` connections (the sole `call.open` permitted on `role: "server"`).
- **Ordering & refresh**: lists this node's `--cluster-public-url` values first, followed by other cluster nodes' advertised URLs ordered per connection by HRW `sha256(nodeID + "\0" + peerID)[:8]` so reconnecting peers spread evenly across edges. `stale` is `true` while the cluster store is unreachable. `refresh_after_seconds` defaults to `60` (configurable via Go `Config.EndpointsRefresh`, clamped `>= 1`).
<!-- /mc:block -->

<!-- mc:block id="router.metrics" -->
## Prometheus metrics

Enable Prometheus exposition with `--metrics-listen ADDR` (`MESHCALL_ROUTER_METRICS_LISTEN`, off by default). Metrics are served at `http://ADDR/metrics` (`text/plain; version=0.0.4; charset=utf-8`, `ReadHeaderTimeout: 5s`; other paths return `404`) on a dedicated listener — never on the public port, because labels expose service, method, and instance names. `router.ready` reports the bound address as `metrics`. All counters and histograms live in memory and reset when the process restarts.

| Metric | Type | Labels | Scope & behavioral nuances |
| --- | --- | --- | --- |
| `meshcall_router_calls_total` | counter | `service`, `method`, `code` | Local node. Incremented when a call ends (`ok` or error code) or is refused at `call.open`. Calls to unregistered services/methods use empty `service=""`, `method=""` to prevent label-cardinality inflation. |
| `meshcall_router_call_duration_seconds` | histogram | `service`, `method` | Local node. Observed for routed calls only (from `call.open` to terminal frame; calls refused before routing are not observed). |
| `meshcall_router_connections` | gauge | `role` (`client`, `server`) | Local node. **`role="client"` includes active in-flight HTTP calls** (virtual client peers) as well as WebSocket clients. |
| `meshcall_router_anonymous_connections` | gauge | — | Local node. Open WebSocket connections authenticated as `anonymous`. |
| `meshcall_router_http_inflight` | gauge | — | Local node. HTTP requests currently executing under `/v1/`. |
| `meshcall_router_routes` | gauge | — | Local node. Active calls currently pinned in the local route table. |
| `meshcall_router_instance_inflight` | gauge | `service`, `instance` | **Local instances only** (`home == nil`); remote cluster instances are reported by their own home node. |
| `meshcall_router_instance_breaker_open` | gauge | `service`, `instance` | **Local instances only**. Value is **`1` for both `open` and `half_open`** states, `0` when `closed`. |
| `meshcall_router_outbox_drops_total` | counter | — | Local node. Total peers (and inter-node links) disconnected because their outbox overflowed `--outbox-size`. |
| `meshcall_router_cluster_store_up` | gauge | — | Cluster mode only. `1` while etcd is reachable and this node holds its lease; `0` otherwise. |
| `meshcall_router_cluster_nodes` | gauge | — | Cluster mode only. Number of **other** cluster nodes known to this node (excludes self). |
| `meshcall_router_cluster_links` | gauge | — | Cluster mode only. Number of inter-node WebSocket links currently connected. |
| `meshcall_router_cluster_forwarded_calls_total` | counter | `direction` (`out`, `in`) | Cluster mode only. Calls forwarded out to another node (`out`) or accepted over a link (`in`). |

**Histogram buckets** (`meshcall_router_call_duration_seconds`, in seconds):
`[0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60]` plus `+Inf`.
<!-- /mc:block -->

<!-- mc:block id="router.cli-flags-ref" -->
## CLI and flags reference

### `meshcall-router` flags (all 42 flags)

Every flag except `--version` maps to an environment variable named `MESHCALL_ROUTER_<FLAG>` (uppercase, `-` replaced with `_`, e.g. `--idle-timeout` → `MESHCALL_ROUTER_IDLE_TIMEOUT`). A flag passed on the command line always overrides its environment variable.

#### Listener and transport

| Flag | Environment variable | Default | Description & bounds |
| --- | --- | --- | --- |
| `--host` | `MESHCALL_ROUTER_HOST` | `127.0.0.1` | TCP bind host (exclusive with `--unix-socket` / `--pipe`). |
| `--port` | `MESHCALL_ROUTER_PORT` | `0` | TCP bind port (`0..65535`; `0` picks an ephemeral port; exclusive with `--unix-socket` / `--pipe`). |
| `--unix-socket` | `MESHCALL_ROUTER_UNIX_SOCKET` | `""` | Unix socket path (non-Windows; `<= 103` B; standalone only). |
| `--pipe` | `MESHCALL_ROUTER_PIPE` | `""` | Windows named pipe `\\.\pipe\NAME` (standalone only). |

#### Framing, limits, deadlines, and lifecycle

| Flag | Environment variable | Default | Description & bounds |
| --- | --- | --- | --- |
| `--max-frame-size` | `MESHCALL_ROUTER_MAX_FRAME_SIZE` | `67108864` (`64 MiB`) | Maximum frame size in bytes (`1..67108864`). |
| `--outbox-size` | `MESHCALL_ROUTER_OUTBOX_SIZE` | `268435456` (`256 MiB`) | Byte budget per peer outbox (`>= --max-frame-size`). |
| `--max-calls-per-connection` | `MESHCALL_ROUTER_MAX_CALLS_PER_CONNECTION` | `1000` | In-flight calls per connection (`0` = no limit). |
| `--max-routes` | `MESHCALL_ROUTER_MAX_ROUTES` | `65536` | Concurrent calls routed on this node (`>= 1`; excess -> `resource_exhausted`). |
| `--max-tunnels` | `MESHCALL_ROUTER_MAX_TUNNELS` | `65536` | Active tunnels plus in-flight offers (`>= 1`; excess -> `resource_exhausted`). |
| `--shutdown-timeout` | `MESHCALL_ROUTER_SHUTDOWN_TIMEOUT` | `10s` | Graceful drain wait on `SIGTERM`/`SIGINT` (`0` = end immediately). |
| `--deadline-grace` | `MESHCALL_ROUTER_DEADLINE_GRACE` | `500ms` | Added to each call's `timeout_ms` before Router enforcement (`>= 0`). |
| `--idle-timeout` | `MESHCALL_ROUTER_IDLE_TIMEOUT` | `45s` | Close connections silent for this long (`>= 1s`). |
| `--breaker-threshold` | `MESHCALL_ROUTER_BREAKER_THRESHOLD` | `5` | Consecutive failures to open an instance's breaker (`>= 1`). |
| `--breaker-cooldown` | `MESHCALL_ROUTER_BREAKER_COOLDOWN` | `10s` | Open-circuit duration before admitting one probe (`> 0`). |
| `--shutdown-on-stdin-close` | `MESHCALL_ROUTER_SHUTDOWN_ON_STDIN_CLOSE` | `false` | Exit immediately (`Close()`) when parent closes stdin. |
| `--version` | *(none — excluded)* | `false` | Print `meshcall-router <version>` and exit. |

#### Authentication and tokens

| Flag | Environment variable | Default | Description & bounds |
| --- | --- | --- | --- |
| `--auth-file` | `MESHCALL_ROUTER_AUTH_FILE` | `""` | Path to auth JSON document (mutually exclusive with `MESHCALL_ROUTER_AUTH`). |
| `--max-connections` | `MESHCALL_ROUTER_MAX_CONNECTIONS` | `10000` | Concurrent WebSocket connections (HTTP calls excluded; excess -> `503`). |
| `--max-anonymous-connections` | `MESHCALL_ROUTER_MAX_ANONYMOUS_CONNECTIONS` | `1000` | Anonymous WebSocket connections within `--max-connections` (excess -> `503`). |
| `--token-max-ttl` | `MESHCALL_ROUTER_TOKEN_MAX_TTL` | `720h` (30d) | Maximum TTL accepted by `issue_token` / `renew_token` (`>= 1s`). |
| `--max-tokens` | `MESHCALL_ROUTER_MAX_TOKENS` | `65536` | Maximum outstanding temporary tokens (`>= 1`). |

#### HTTP v1 gateway and metrics

| Flag | Environment variable | Default | Description & bounds |
| --- | --- | --- | --- |
| `--http-default-timeout` | `MESHCALL_ROUTER_HTTP_DEFAULT_TIMEOUT` | `30s` | Default timeout for HTTP `unary` and `client_stream` calls omitting `MeshCall-Timeout-Ms` (clamped to `--http-max-timeout`). |
| `--http-max-timeout` | `MESHCALL_ROUTER_HTTP_MAX_TIMEOUT` | `0` | Maximum allowed HTTP call timeout (`0` = unlimited). |
| `--http-max-inflight` | `MESHCALL_ROUTER_HTTP_MAX_INFLIGHT` | `10000` | Concurrent HTTP calls (excess -> `429`). |
| `--http-cors-origin` | `MESHCALL_ROUTER_HTTP_CORS_ORIGIN` | `""` | Allowed browser origins (repeatable or CSV; exact match or `*`; governs HTTP and WebSocket). |
| `--metrics-listen` | `MESHCALL_ROUTER_METRICS_LISTEN` | `""` | Separate TCP address serving Prometheus `/metrics` (off by default). |

#### Cluster HA and etcd

| Flag | Environment variable | Default | Description & bounds |
| --- | --- | --- | --- |
| `--cluster-etcd` | `MESHCALL_ROUTER_CLUSTER_ETCD` | `""` | Comma-separated etcd endpoints; enables cluster mode (TCP only). |
| `--cluster-name` | `MESHCALL_ROUTER_CLUSTER_NAME` | `meshcall` | Cluster namespace prefix under `/meshcall/<name>/` (no `/`). |
| `--node-id` | `MESHCALL_ROUTER_NODE_ID` | random (`node-<12-hex>`) | Unique cluster node ID (`<= 128` B, no `/`). |
| `--cluster-listen` | `MESHCALL_ROUTER_CLUSTER_LISTEN` | `""` | Private TCP listen address for `/cluster/v1/link` (required in cluster mode). |
| `--cluster-advertise` | `MESHCALL_ROUTER_CLUSTER_ADVERTISE` | bound `--cluster-listen` | Address peer nodes dial (required if `--cluster-listen` IP is unspecified). |
| `--cluster-key-file` | `MESHCALL_ROUTER_CLUSTER_KEY_FILE` | `""` | Path to shared cluster link key (`>= 16` B; exclusive with `MESHCALL_ROUTER_CLUSTER_KEY`). |
| `--cluster-tls-cert` | `MESHCALL_ROUTER_CLUSTER_TLS_CERT` | `""` | TLS certificate for inter-node links (must pair with `--cluster-tls-key`). |
| `--cluster-tls-key` | `MESHCALL_ROUTER_CLUSTER_TLS_KEY` | `""` | TLS private key for inter-node links. |
| `--cluster-tls-ca` | `MESHCALL_ROUTER_CLUSTER_TLS_CA` | `""` | CA bundle enabling mTLS on inter-node links. |
| `--cluster-etcd-ca` | `MESHCALL_ROUTER_CLUSTER_ETCD_CA` | `""` | CA certificate for etcd TLS. |
| `--cluster-etcd-cert` | `MESHCALL_ROUTER_CLUSTER_ETCD_CERT` | `""` | Client certificate for etcd TLS (must pair with `--cluster-etcd-key`). |
| `--cluster-etcd-key` | `MESHCALL_ROUTER_CLUSTER_ETCD_KEY` | `""` | Client private key for etcd TLS. |
| `--cluster-lease-ttl` | `MESHCALL_ROUTER_CLUSTER_LEASE_TTL` | `10s` | Membership, directory, and tunnel-pin lease TTL (`>= 1s`). |
| `--cluster-offline-grace` | `MESHCALL_ROUTER_CLUSTER_OFFLINE_GRACE` | `60s` | Tombstone duration returning `instance_offline` after node loss (`>= 0`). |
| `--cluster-store-grace` | `MESHCALL_ROUTER_CLUSTER_STORE_GRACE` | `5m` | Grace window honoring cached tokens/tunnels during etcd outage (`>= 0`). |
| `--cluster-public-url` | `MESHCALL_ROUTER_CLUSTER_PUBLIC_URL` | `""` | Public `ws://` / `wss://` URL(s) advertised via `Endpoints/list` (repeatable or CSV). |

#### Environment-only variables, subcommands, and Go-embedded options

- **Environment-only variables**:
  - `MESHCALL_ROUTER_AUTH`: inline auth JSON document (exclusive with `--auth-file` / `MESHCALL_ROUTER_AUTH_FILE`).
  - `MESHCALL_ROUTER_CLUSTER_KEY`: inline shared cluster link secret (`>= 16` B; exclusive with `--cluster-key-file`).
  - `MESHCALL_ROUTER_CLUSTER_ETCD_USERNAME` / `MESHCALL_ROUTER_CLUSTER_ETCD_PASSWORD`: etcd basic credentials.
- **`meshcall-router` subcommands**: `meshcall-router hash-password` (hashes password from stdin) and `meshcall-router new-api-key ID` (generates `mk_<id>_<64-hex>` and its `api_keys` JSON entry).
- **Go-embedded only (`router.Config`)**: `Config.EndpointsRefresh` controls `Endpoints/list`'s `refresh_after_seconds` (default `60s`, clamped `>= 1s`).

---

### `meshcall` CLI reference (all 7 subcommands)

The `meshcall` binary ships alongside `meshcall-router` (also invoked via `uv run meshcall` or `npx meshcall`). Global flags may appear before or after the subcommand:

| Global flag | Default | Description |
| --- | --- | --- |
| `--router URL` | `$MESHCALL_ROUTER_URL` or `ws://127.0.0.1:8765` | Router endpoint (`ws://`, `wss://`, `unix:///path`, `pipe://NAME`; also `http(s)://` with `call --http`). |
| `--auth user:pass` | `""` | HTTP Basic credentials (exclusive with `--token` and `--tunnel`). |
| `--token BEARER` | `""` | API key (`mk_`) or temporary token (`mt_`); refuses `mtun_` credentials. |
| `--tunnel CRED` | `""` | Tunnel credential starting with `mtun_` (exclusive with `--auth` and `--token`). |
| `--timeout DURATION` | `30s` | Call deadline for `call` (control commands use a `10s` RPC timeout). |
| `--json` | `false` | Machine-readable JSON output (errors print `{code, message, retryable?, details?, hint?}` to stderr). |

| Subcommand | Arguments & flags | Behavior |
| --- | --- | --- |
| `router inspect` | `[service]` | Lists registered services, instance health (`inflight`, cap, `node`, `breaker`, `draining`), methods (`on:` subset indicator), plus your `tunnels`, your `tokens` (including expired ones with live connections), and `cluster` status. With `[service]`, includes the full contract. |
| `call` | `svc.method ['{json}']` `--metadata k=v` (repeatable) `--idempotency-key K` `--idle-timeout D` `--instance ID` `--stdin` (alias `--items-from-stdin`) `--http` | Invokes any method (`server_stream` prints one JSON line per item; `--stdin` reads JSON lines for `client_stream` and `duplex`; `--http` uses `/v1/call/` and rejects `duplex`). **E2E tunnels**: `mtun_e2e.` works with `router inspect`, but `call` refuses locally before sending unsealed data (use a runtime with `e2e_key`). |
| `token renew` | `TOKEN_ID --ttl DURATION` | Calls `AuthService/renew_token` (`>= 1s`, rounded up to whole seconds) without rotating the secret or reconnecting. |
| `generate` | `<contract.json\|module:Class> --output PATH` (`-o`) `[--language python\|typescript\|go\|swift\|kotlin]` `[--single-file]` `[--service NAME]` `[--class-name N]` `[--package-name N]` `[--package-version V]` `[--runtime-import M]` `[--runtime-version V]` `[--meshcall-requirement R]` | Generates typed clients (default `--language python`). `go` (`PATH` if `.go` else `PATH/client.go`, default package `<last>client`), `swift` (`PATH` if `.swift` else `PATH/<Client>.swift`), and `kotlin` (`PATH` if `.kt` else `PATH/<Client>.kt`, default package `<last>client`) always write a single file; `python` and `typescript` write full packages unless `--single-file` is passed. `module:Class` exports Python via `MESHCALL_PYTHON` (set by `uv run meshcall`); `.ts` source files are not accepted directly (use `writeContract` / `meshcall.WriteContract`). |
| `export` | `module:Class --output contract.json` (`-o`) | Exports a Python service's portable contract via `MESHCALL_PYTHON`. |
| `init` | `[dir] [--agent universal\|claude\|cursor\|copilot\|windsurf\|all] [--force]` | Installs the first-party MeshCall agent skill and marked instruction block (repeatable or comma-separated `--agent`; aliases: `agents`/`codex`/`antigravity`/`gemini`/`opencode`/`default` → `universal`, `claude-code` → `claude`, `github-copilot` → `copilot`). Idempotent; keeps modified skill files unless `--force`. |
| `version` | — | Prints `meshcall <version>`. |

**`meshcall init --agent` target paths**:

| Target | Skill / rule file | Instruction file |
| --- | --- | --- |
| `universal` (default) | `.agents/skills/meshcall/SKILL.md` | `AGENTS.md` |
| `claude` | `.claude/skills/meshcall/SKILL.md` | `CLAUDE.md` |
| `cursor` | `.cursor/rules/meshcall.mdc` | `AGENTS.md` |
| `copilot` | `.github/skills/meshcall/SKILL.md` | `.github/copilot-instructions.md` |
| `windsurf` | `.windsurf/rules/meshcall.md` | `AGENTS.md` |

**Exit codes**: `0` on success, `1` on RPC / call-level failure (with actionable hints for unknown methods, schema shapes, or `router inspect`), and `2` on CLI usage, argument, or local setup error.
<!-- /mc:block -->

<!-- mc:block id="router.connect-verify" -->
## Connecting services and verification

### Connecting services

**Python**:

```python
from meshcall import LocalRouter, Mesh

async with LocalRouter(host="127.0.0.1", port=8765) as router:  # auth_file=... enables accounts
    mesh = Mesh(router)
    mesh.mount(MyService(), instance_id="python-1")
    async with mesh.serve():
        ...
```

**TypeScript**:

```typescript
import { LocalRouter, Mesh } from "meshcall";

await using router = await LocalRouter.start({ host: "127.0.0.1", port: 8765 }); // authFile enables accounts
const mesh = new Mesh(router);
mesh.mount(new MyService(), { instanceId: "typescript-1" });
await using srv = await mesh.startServing();
```

**Go**:

```go
package main

import (
	"context"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

func run(ctx context.Context, svc *MyService) error {
	router, err := meshcall.StartLocalRouter(ctx, meshcall.WithHost("127.0.0.1"), meshcall.WithPort(8765))
	if err != nil {
		return err
	}
	defer router.Stop()

	mesh := meshcall.NewMesh(router)
	mesh.Mount(svc, meshcall.WithInstanceID("go-1"))
	srv, err := mesh.StartServing(ctx)
	if err != nil {
		return err
	}
	defer srv.Close()
	<-ctx.Done()
	return nil
}
```

For an authenticated Router, pass `token=...` or `credentials=RouterCredentials(...)` to `Mesh` in Python, `{ token }` or `{ credentials: { username, password } }` in TypeScript, or `meshcall.WithToken(...)` / `meshcall.WithAuth(meshcall.BasicAuth(...))` in Go (accepting accounts, API keys, or temporary tokens). Clients in any language connect through `Mesh(Router(...))` over WebSocket, Unix socket, named pipe, or HTTP without knowing individual service instance addresses.

### Interop and conformance verification

Build `meshcall-router` and install TypeScript runtime dependencies first, then run the full checks or individual suites:

```bash
scripts/check.sh                # full CI suite: Go router, Py, TS, Go runtime, demos, drift, docs
scripts/check.sh go conformance # Go Router unit tests + cross-runtime conformance over TCP & local transports
MESHCALL_RUN_INTEROP=1 uv run --directory meshcall-py \
  pytest -q tests/test_multilang_interop.py
```

The interop suite verifies unary, server-stream, and client-stream generated clients across Python, TypeScript, and Go, TCP and local transports, stream pinning, disconnect cleanup, launchers, cross-language token issuance, and cluster/tunnel flows. See [architecture: Conformance suite](architecture.md#conformance-suite-and-cross-language-interop) for the full conformance matrix.
<!-- /mc:block -->
