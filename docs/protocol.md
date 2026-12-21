<!-- mc:block id="proto.transport" -->
# MeshCall Logical Protocol v1

**English** | [简体中文](zh-CN/protocol.md)

MeshCall transports JSON logical frames (`meshcall/1`) over an ordered, reliable connection. WebSocket is the first physical transport, but the state machines, frame rules, and error contracts in this document are transport-independent.

## Transports and connection admission

WebSocket runs over TCP (`ws://host:port`, `wss://host:port`) or over each platform's single local transport:

| Transport | URL form | Platform | Security & lifecycle rules |
| --- | --- | --- | --- |
| TCP / TLS | `ws://host:port`, `wss://host:port` | All | Required for cluster nodes; TLS is recommended outside loopback or private networks |
| Unix domain socket | `unix:///path` | Linux, macOS, FreeBSD | Path must be `<= 103` bytes; parent directory created with mode `0750`; startup fails if the path already exists; clean shutdown unlinks only if the inode still matches (`SameFile`) |
| Named pipe | `pipe://NAME` (`\\.\pipe\NAME`) | Windows only | `NAME` is `1..256` characters with no `\`; SDDL restricts access to the current user, `SYSTEM`, and `Administrators`; `64 KiB` input/output buffers |

Using a local transport on the unsupported OS is refused with a hint directing you to `--unix-socket` or `--pipe`. The WebSocket upgrade, logical frames, and HTTP `/v1/` calls are identical across all transports. A Router on a Unix socket or named pipe is strictly local and cannot join a cluster.

The Router enforces connection admission **before** authentication so connection floods never reach password verification:

- **Total WebSocket cap**: `--max-connections` (default `10000`, counted separately from `--http-max-inflight`). Excess upgrades fail with HTTP `503` and `Retry-After: 1`.
- **Anonymous WebSocket cap**: `--max-anonymous-connections` (default `1000`, counted inside `--max-connections`). Excess unauthenticated upgrades fail with HTTP `503` and `Retry-After: 1`. If an initially anonymous connection later authenticates via `hello.authorization`, its anonymous slot is released immediately.
- **Draining refusal**: While stopping, new upgrades fail with HTTP `503` and `Retry-After: 1`.
- **Origin / CORS check**: Upgrades with no `Origin` header (Node, Python, Go, Swift, JVM) or same-origin browser upgrades are always accepted. Cross-origin WebSocket upgrades are accepted only when `Origin` matches an entry in `--http-cors-origin` (exact origin or `*`).
<!-- /mc:block -->

<!-- mc:block id="proto.handshake" -->
## Connection handshake

Every connection begins with a `hello` frame declaring `protocol: "meshcall/1"`, `role` (`client` or `server`), a non-empty `peer_id`, and optional `instance_id`, `capabilities`, and `authorization`. The accepting peer rejects an unsupported protocol or malformed `hello` before accepting calls, and replies with `hello.ack` (`protocol`, `connection_id` = 16 random bytes hex).

The Router enforces a single **`5s` handshake timeout** covering both `hello` and (for `server` role) `server.register`:

1. **`capabilities` negotiation**: Peers ignore unknown capability names. A service instance that answers tunnel offers lists `tunnels` (see [Tunnels](#tunnels)); binary encodings, compression, and byte-based stream credit are reserved for future minor revisions.
2. **Server registration**: In Router mode, a `server` peer must follow `hello.ack` with one immutable `server.register` frame (`instance_id`, `services[]`, `max_inflight?`). `hello.instance_id` must be non-empty and **must equal** `server.register.instance_id`; any mismatch closes the connection. The Router queues `server.register.ack` (`instance_id`) before exposing the instance to calls.
3. **Method superset and compatibility rules**: Instances of one service need not register identical method sets — the Router routes each method across the instances that registered it (enabling rolling upgrades). A registration is rejected with close `1008` only if a service name is invalid/duplicate/reserved, credentials lack `register` permission or `instance_ids` allowlist, a `sticky` key does not begin with `request.` (or ends with `.`), `targeted` disagrees with an already-registered pool, or an already-registered method differs in `stream` shape or `balance` policy.

### Credentials in `hello` and refusal codes

Peers that cannot set the HTTP `Authorization` header on a WebSocket upgrade (browsers) send the same value (`Basic …`, `Bearer mk_…`, `Bearer mt_…`, `Bearer mtun_…`) in `hello.authorization`. Credentials never go in the URL. Sending **both** the HTTP `Authorization` header and `hello.authorization` closes the connection with `1008` (`credentials sent twice`). Connecting with a `role` not permitted by the identity closes with `1008` (`permission denied for role`).

Refused `hello` credentials close with `4000 + HTTP status` (close reasons truncated to WebSocket's 123-byte limit):

| HTTP upgrade status | `hello` / post-upgrade close code | Client error code | Retryable | Common triggers |
| --- | --- | --- | --- | --- |
| HTTP `401` | `4401` | `unauthenticated` | No | Unknown, expired, or revoked credential |
| HTTP `403` | `4403` | `permission_denied` | No | Reserved for refusals of a valid identity |
| HTTP `429` | `4429` | `resource_exhausted` | Yes | Tunnel at `max_connections` |
| HTTP `503` | `4503` | `unavailable` | Yes | PBKDF2 password check slots (`8` concurrent, `1m` / `1024`-entry cache) full, `cluster_store_unavailable`, or `instance_id_held` |
| — | `1008` | `permission_denied` (`policy_violation`) | No (client) / Yes (server reg.) | Duplicate `Authorization`, unauthorized role, invalid/unauthorized/conflicting registration, or `instance_ids` violation |

### Duplicate `instance_id` active probe and `4503` holds

- **Active takeover of dead duplicates**: When a `server` registers an `instance_id` already held locally by a non-draining instance of the **same authenticated principal** (matching account owner and `token_principal`), the Router sends `ping` with `nonce: "probe-<16-hex>"` to the existing connection and waits **`2s`** for a matching `pong`. If the old peer does not answer (for example, a half-open TCP socket after OS sleep or Wi-Fi drop), the Router evicts it immediately (unclaiming it from the cluster store synchronously in cluster mode) so the new connection takes over without waiting for `--idle-timeout`. If the old peer answers, or belongs to a different principal, the new connection is closed with `1008` (`duplicate instance_id`).
- **Retryable `4503` (`instance_id_held` and `cluster_store_unavailable`)**: The Router closes a `server` connection with `4503` and close reason `instance_id_held` when the `instance_id` is currently held by a **local `draining` instance**, held by **another cluster node**, or when a local instance is **fenced** after another node takes over its `instance_id` in the cluster store. It closes with `4503` and reason `cluster_store_unavailable` when the cluster store cannot be reached to claim the ID.
- **Runtime `closeError` caveat**: In `meshcall-py`, `meshcall-ts`, `meshcall-go`, `meshcall-swift`, and `meshcall-jvm`, a `4503` close maps to retryable `unavailable` (`source: "router"`) with the Router's close reason (`instance_id_held` or `cluster_store_unavailable`) preserved in `message`, **not** in `details.reason`. Only RPC `call.error` frames and the `4401` allowlist populate `details.reason`.
<!-- /mc:block -->

<!-- mc:block id="proto.frames" -->
## Compatibility rule and frames

Within `meshcall/1`, every frame decoder **must ignore unknown fields** and **must reject unknown frame kinds**. Minor revisions may add optional fields to existing frames without bumping the protocol version; adding frame kinds or changing existing field semantics requires a new protocol version. A Router forwards call frames verbatim so fields it does not understand reach the remote peer unchanged.

> **Strict management RPC payloads**: While logical frames ignore unknown fields, the Router's built-in management RPCs (`meshcall.router.v1.Registry`, `meshcall.router.v1.AuthService`, `meshcall.router.v1.TunnelService`, `meshcall.router.v1.Endpoints`) decode their JSON request `payload` with `DisallowUnknownFields` and reject unrecognized request fields with `invalid_argument`.

### Frame catalog

Every frame is a single JSON object with a string `kind`. `call_id` is a globally unique non-empty string chosen by the client (required on all `call.*` and `stream.*` frames). All time values are positive integer milliseconds.

| Kind | Fields | Notes |
| --- | --- | --- |
| `hello` | `protocol`, `role`, `peer_id`, `instance_id?`, `capabilities?`, `authorization?` | First frame from connecting peer |
| `hello.ack` | `protocol`, `connection_id` | Reply from accepting peer |
| `server.register` | `instance_id`, `services[{name, methods[], targeted?, contract?}]`, `max_inflight?` | Router mode only; one per server connection |
| `server.register.ack` | `instance_id` | Router confirms registration |
| `server.drain` | — | Instance → Router: leave all pools, keep serving in-flight calls |
| `server.drain.ack` | `instance_id?` | Router → instance |
| `call.open` | `call_id`, `service`, `method`, `payload`, `timeout_ms?`, `idle_timeout_ms?`, `metadata?`, `idempotency_key?`, `instance_id?`, `e2e_session?`, `sealed?`, `cluster_scope?`, `cluster_target?` | `cluster_scope` and `cluster_target` are inter-node only and are stripped on client ingress |
| `call.result` | `call_id`, `payload?`, `metadata?`, `sealed?` | Terminal frame |
| `call.error` | `call_id`, `error{code, message, retryable?, details?}`, `metadata?`, `sealed?` | Terminal frame |
| `call.cancel` | `call_id`, `reason?` | Request to terminate; not terminal |
| `stream.item` | `call_id`, `direction`, `sequence`, `payload`, `sealed?` | `direction` is `client` or `server`; `sequence >= 0` |
| `stream.end` | `call_id`, `direction` | Half-close of one direction |
| `stream.window` | `call_id`, `direction`, `credit` | `credit > 0` |
| `ping` | `nonce` | String `nonce` required even when empty |
| `pong` | `nonce` | Echoes `ping` nonce |

Each `services[]` entry has `{name, methods[{name, stream, balance{kind, key?}}], targeted?, contract?}`, where `stream` is `unary`, `server_stream`, `client_stream`, or `duplex`, and `balance.kind` is `round_robin`, `least_inflight`, `random`, `sticky`, or `disabled`.

### Role-direction allowlist and decode attribution

After the handshake completes, each peer role may send only the frames below; any other frame closes the connection with `1008` (`frame not allowed for role`):

| Role | Permitted post-handshake frames |
| --- | --- |
| `client` | `call.open`, `call.cancel`, `stream.item` (`direction: "client"`), `stream.end` (`direction: "client"`), `stream.window` (`direction: "server"`), `ping`, `pong` |
| `server` | `server.drain`, `call.result`, `call.error`, `stream.item` (`direction: "server"`), `stream.end` (`direction: "server"`), `stream.window` (`direction: "client"`), `ping`, `pong`, **plus one exception**: `call.open` targeting `meshcall.router.v1.Endpoints` (`list`) |

**Decode-error attribution**: If a post-handshake frame fails decoding, the Router keeps the connection open and replies `call.error` (`protocol_error`, non-retryable) **only** when `role == "client"` and both `call_id` and `kind` were non-empty. Every other decode failure (unparseable JSON, missing `call_id` or `kind`, or any decode failure from a `server` peer) immediately closes the connection.

### Frame size

The default and maximum Router frame size is **`64 MiB`** (`67108864` UTF-8 bytes; `--max-frame-size`, `max_frame_size` / `maxFrameSize` / `MaxFrameSize`, valid range `1..67108864`). Every payload or single stream item must fit in one frame; send larger payloads as a stream.

Senders check the encoded UTF-8 byte length **before** sending and never transmit an oversized frame. Only that call fails with non-retryable `resource_exhausted` (`reason: "frame_too_large"`), and the connection stays open:

- **Client**: fails the call locally (`source: "client"`). If the oversized frame was an input `stream.item`, the call is already open, so the client also sends `call.cancel`.
- **Server**: sends `call.error` (`source: "server"`, no trailers) instead of the oversized response, output item, or error, and stops the handler.
- **Cross-runtime transport cap**: A sender enforces `min(configured limit, transport limit)`. In `meshcall-jvm` (OkHttp), outgoing WebSocket frames are capped at **`16 MiB`** regardless of `maxFrameSize`; incoming frames are still accepted up to `maxFrameSize`.

A peer that receives a frame exceeding its own read limit closes the WebSocket with status `1009`, so communicating peers and the Router should share the same limit.

### Outbox scheduling and write timeout

The Router buffers outbound frames per peer in a byte-bounded outbox (`--outbox-size`, default `256 MiB`, must be `>= --max-frame-size`):

- **Accounting**: Each queued frame accounts for `len(encoded_bytes) + 512` bytes (`512 B` per-frame struct overhead bounds tiny-frame floods; an empty outbox always admits one maximum-size frame). Overflowing the outbox immediately disconnects the slow peer.
- **Fair per-call scheduling**: The outbox keeps a FIFO queue per `call_id` and schedules across calls in round-robin order. Control frames (`ping`, `pong`, `call.cancel`, `stream.window`) at the head of a call's queue take priority over data frames of other calls, **never overtaking an earlier queued frame of the same `call_id`** (such as `call.open`).
- **Write timeout**: Each WebSocket frame write is bounded by a **`10s` per-frame write timeout**; timing out closes the connection.
<!-- /mc:block -->

<!-- mc:block id="proto.metadata" -->
## Metadata and trailers

`metadata` is an optional JSON object mapping non-empty string keys to string values:

- On `call.open`, `metadata` carries caller-supplied request headers (trace context, correlation IDs, tenant IDs).
- On `call.result` and `call.error`, `metadata` carries server-supplied trailers.
- Keys are case-sensitive on the wire. An empty key is rejected locally by clients with non-retryable `invalid_argument` (`source: "client"`, `reason: "invalid_metadata"`).

### Reserved prefixes and Router injection

- **`meshcall-` prefix**: Keys starting with `meshcall-` in **any letter case** are reserved for runtimes and the Router, which emit them in lowercase. Clients reject caller metadata with this prefix using non-retryable `invalid_argument` (`source: "client"`, `reason: "reserved_metadata"`), and servers reject it as a trailer.
- **Router-owned identity keys**: Keys starting with `meshcall-tunnel-` or `meshcall-token-` (in any letter case) are exclusively Router-owned. The Router **strips** all matching keys from every incoming client `call.open` before routing, then injects:
  - `meshcall-tunnel-id` and `meshcall-tunnel-principal` on tunnel connections (see [Tunnels](#tunnels));
  - `meshcall-token-principal` on temporary token connections whose token carries a `principal` (see [Temporary tokens](#temporary-tokens)).

### Dependency-injected metadata errors and cross-runtime lookup

- **DI metadata validation**: When a server handler injects typed metadata via DI, a missing required key fails with `invalid_argument` (`source: "server"`, `reason: "missing_metadata"`, with `violations`), and a value that fails parsing fails with `invalid_argument` (`source: "server"`, `reason: "invalid_metadata"`, with `violations`).
- **Cross-runtime `meta()` lookup caveat**: `meta()` in Python and Go matches user metadata keys **case-insensitively** (while matching reserved `meshcall-` keys in exact lowercase), whereas TypeScript (`meshcall` and `meshcall/web`) performs **exact case-sensitive matching**. Send consistent lowercase keys across mixed-language deployments.
<!-- /mc:block -->

<!-- mc:block id="proto.naming" -->
## Service names, Registry, and identity

### Service name grammar

A service name is a dot-separated sequence containing at least one name segment and **exactly one** version group:

| Segment kind | Grammar (regex) | Rules |
| --- | --- | --- |
| Name segment | `^[A-Za-z][A-Za-z0-9_]*$` | Starts with an ASCII letter; letters, digits, and `_` only |
| Major-only version | `^v(0\|[1-9][0-9]*)$` | No leading zeros (`v01` is rejected) |
| Semver version | `v<major>.<minor>.<patch>[-<prerelease>]` | `<minor>`: `^(0\|[1-9][0-9]*)$`; `<patch>`: `^(0\|[1-9][0-9]*)(-[0-9A-Za-z-]+)?$` (prerelease has **no dots**) |

Omitting a version is equivalent to appending `.v0`; runtimes normalize names before registering or calling (`chat` ≡ `chat.v0`). Examples: `chat.v1`, `demo.v1.Greeting`, `chat.v1.2.0`, `chat.v2.0.0-beta1`. Routing matches the full normalized name verbatim (`chat.v1` and `chat.v1.2.0` are distinct services). The prefix `meshcall.router.` is reserved for built-in Router services and cannot be registered by instances.

### Widest-contract retention and `Registry`

Each `services[].contract` carries the service's portable contract entry (version, description, method schemas, parameters, annotations, and `duplex_reason` for duplex methods). It is opaque to routing (validated as valid JSON). When multiple instances register the same service, the Router retains the contract from the registration with the **most methods** (the widest contract), replacing a narrower contract whenever a superset instance registers.

`meshcall.router.v1.Registry` exposes three unary methods (readable without credentials in development mode; requires a `call` ACL entry when auth is configured; always allowed on tunnel connections within the tunnel's view):

- `list {}` → `{services: [{name, version?, description?, targeted, instances: [{id, inflight, max_inflight?, breaker, draining, node?}], methods: [{name, stream, balance, description?, annotations?, deprecated?, parameters?, duplex_reason?, instances[]}]}], cluster?: {node, store, nodes: [{id, connected}]}}`
  - Results are filtered by the caller's `call` permissions. Draining instances remain listed in `instances` with `draining: true`.
  - In cluster mode, each `instances[]` entry includes `node` (the instance's home node ID; for remote instances, `inflight` and `breaker` reflect this edge's forwarded view), and the response includes `cluster`.
- `describe {service}` → the single service entry plus `contract?` (filtered to methods the caller may call). Describing an unauthorized or nonexistent service returns the identical `method_not_found` so the Registry cannot probe hidden services.
- `describe_instance {instance_id}` → O(1) lookup for a single registered instance: `{id, inflight, max_inflight?, breaker, draining, node?, capabilities?, services: [{name, targeted, methods: [{name, stream, balance}]}]}` (services and methods sorted deterministically and filtered by the caller's `call` permissions; draining instances remain queryable with `draining: true`). On tunnel connections only the tunnel's own target instance is visible. Querying an unregistered instance, a foreign instance on a tunnel, or an instance with zero permitted methods returns the identical non-retryable `unavailable` (`instance_unknown`, `instance_id`) so the Registry cannot probe hidden instances.

### Caller introspection (`AuthService/whoami`)

`meshcall.router.v1.AuthService/whoami` (`{}`) is **ACL-free**: any authenticated WebSocket or HTTP peer (including `anonymous`, API keys, temporary tokens, and tunnel connections) may call it without a `call` permission. In development mode (no auth configured), it returns `unauthenticated`.

Response schema:

```json
{
  "username": "alice",
  "roles": ["client", "server"],
  "register": ["chat.v1"],
  "call": ["chat.v1/*"],
  "instance_ids": ["chat-1"],
  "principal": "user:alice",
  "expires_at_unix_ms": 1760000000000,
  "tunnel": { "...TunnelInfo (tunnel connections only)..." }
}
```

`instance_ids`, `principal`, and `tunnel` are omitted when empty/absent; `expires_at_unix_ms` is `null` for non-expiring identities (accounts, API keys, `anonymous`).
<!-- /mc:block -->

<!-- mc:block id="proto.capacity" -->
## Capacity, health, and load balancing

### Concurrency caps

| Limit | Scope | Default | Behavior when exceeded |
| --- | --- | --- | --- |
| `max_inflight` (`server.register`) | Per service instance across all its services | `0` (unlimited) | Router skips full instances; if every serving instance is full, returns retryable `resource_exhausted` (`overloaded`). Instances also enforce locally (`source: "server"`, `overloaded`) for direct-mode parity |
| `--max-calls-per-connection` | Per client connection (including joined idempotent waiters) | `1000` (`0` = unlimited) | Excess `call.open` fails with retryable `resource_exhausted` (`overloaded`); connection stays open |
| `--max-routes` | Global per Router node | `65536` | Excess `call.open` fails with retryable `resource_exhausted` (`overloaded`) |

### Per-instance circuit breaker

Each Router node maintains an in-memory circuit breaker per instance (reset when the instance reconnects) with three states: `closed`, `open`, and `half_open`:

- **Counted failures**: Router deadline firing, instance `call.error` with `internal` or `unavailable`, or an instance-side `flow_control_violation`. Application errors do not trip the breaker.
- **Transitions**: After `--breaker-threshold` (default `5`) consecutive failures, the circuit enters `open` for `--breaker-cooldown` (default `10s`), excluding the instance from untargeted balancing. After the cooldown, it enters `half_open` and admits **one** probe call: success resets to `closed`; failure reopens for another cooldown.
- **All instances tripped**: When every serving instance is excluded by open circuits (and none were merely at `max_inflight`), the Router returns retryable `unavailable` (`circuit_open`).

### Load balancing policies

Each method declares one `balance.kind` policy:

| Policy | Selection rule | Cluster scope |
| --- | --- | --- |
| `round_robin` | Cycles through eligible instances per `(service, method)` | **Local-first**: balances across local instances when at least one is eligible; otherwise remote cluster instances |
| `least_inflight` | Picks eligible instance with minimum `inflight` | **Local-first** |
| `random` | Uniform random eligible instance | **Local-first** |
| `sticky` | Extracts `balance.key` (`request.<field>[.<nested>]`) from `payload` and picks the instance maximizing `sha256(instanceID + "\0" + canonicalKey)[:8]` (big-endian uint64, Rendezvous / HRW hashing) | **Cluster-wide**: always evaluates all eligible instances so sticky hashes agree on every edge |
| `disabled` | Requires exactly `1` eligible instance; if multiple exist, returns retryable `unavailable` (`balance_disabled`, tolerating rolling handover overlap) | **Cluster-wide**: detects multiplicity across all cluster nodes |

**Sticky key canonicalization**: If `payload` is not valid JSON or the `balance.key` path is missing, the Router fails the call with `invalid_argument`. The extracted JSON value is encoded as compact ASCII JSON with sorted object keys, no whitespace, `\uXXXX` escapes for runes `< 32` or `> 126` (UTF-16 surrogate pairs above `0xffff`), exact integer precision (`-0` normalized to `0`), and floats formatted in fixed notation with `.0` unless `0 < |x| < 1e-4` or `|x| >= 1e16` (scientific notation).
<!-- /mc:block -->

<!-- mc:block id="proto.draining" -->
## Draining and Router shutdown

### Instance draining

A service instance preparing to exit sends `server.drain`:

1. The Router immediately removes the instance from every service pool (no new untargeted calls route to it; in cluster mode, the directory entry updates with `draining: true`) and replies `server.drain.ack` (`instance_id`).
2. Frames for calls already routed to the instance continue flowing in both directions until they complete.
3. The instance waits for its in-flight calls up to its drain timeout (defaults: `30s` in Python and TypeScript, `10s` in Go), then closes the connection. Its `instance_id` stays reserved until close (another registration with the same ID receives `4503` `instance_id_held`).

Sending `server.drain` more than once is idempotent; a `client` sending `server.drain` is closed with `1008`. A direct-mode server drains by closing its listener while keeping existing connections open until in-flight calls finish or its drain timeout expires.

### Router shutdown

When a Router receives `SIGTERM` or `SIGINT` (a second signal skips draining):

1. `/readyz` returns HTTP `503` (`{"status":"stopping"}`). New WebSocket upgrades are refused with HTTP `503` and `Retry-After: 1`, and every new `call.open` on existing connections fails with retryable `unavailable` (`router_draining`). Because these calls never reached an instance, retrying elsewhere is always safe.
2. Any connection with zero in-flight calls (neither client calls nor routed instance calls) and an empty outbox closes immediately with WebSocket status `1001` (`router shutting down`); active connections close with `1001` as soon as their last call ends. Clients and service instances reconnect to surviving Routers.
3. After `--shutdown-timeout` (default `10s`), all remaining in-flight calls are aborted: clients receive retryable `unavailable` (`router_shutdown`), instances receive `call.cancel` (`reason: "router_shutdown"`), and remaining connections close with `1001` (allowing up to `2s` flush grace).

A Router stopped without draining (`--shutdown-on-stdin-close` when stdin closes, or embedded `Close()`) jumps directly to step 3.
<!-- /mc:block -->

<!-- mc:block id="proto.calls" -->
## Call lifecycle and terminal frames

A client generates a globally unique `call_id` and sends `call.open`. If that `call_id` is already active on the Router, it is rejected with `protocol_error`. In Router mode, the Router selects one registered instance when processing `call.open`; that route is immutable for the lifetime of the call, and every subsequent stream, window, result, error, and cancellation frame follows it.

Each method has one of four call shapes:

| Shape (`stream`) | Client items | Server items | Final result payload | Notes |
| --- | --- | --- | --- | --- |
| `unary` | No | No | Yes | Eligible for idempotency dedup and client retries |
| `server_stream` | No | Yes | No (`call.result` closes stream + trailers) | Supported over WebSocket and HTTP NDJSON |
| `client_stream` | Yes | No | Yes | Supported over WebSocket and HTTP NDJSON |
| `duplex` | Yes | Yes | No (`call.result` has no payload) | Restricted shape; see [Duplex calls](#duplex-calls) |

### Terminal frames, cancellation, and connection loss

- **Exactly one terminal frame**: A call ends with either `call.result` or `call.error`. The first terminal frame accepted by a runtime wins; later frames for that `call_id` are ignored.
- **`call.cancel` is not terminal**: It requests termination. When the Router receives `call.cancel` from a client, it forwards the frame to the instance, **immediately frees the route** (decrementing `inflight` and `calls` so a stuck handler cannot pin Router capacity), and discards any later frames for that `call_id` (including the instance's eventual terminal frame). A client may fail the call locally as `cancelled` as soon as it sends `call.cancel`.
- **Connection loss**: Losing a connection terminates every active call on it; the protocol never resumes streams or migrates calls between instances. If a client disconnects mid-call, the Router sends `call.cancel` (`reason: "client_disconnected"`) to the instance. If an instance disconnects mid-call, the Router sends retryable `unavailable` (`instance_lost`, with `details.instance_id`) to the client.
<!-- /mc:block -->

<!-- mc:block id="proto.targeted" -->
## Targeted calls and instance-bound registration

Every service instance has a stable **`instance_id`** — either configured by the operator (`instance_id=` / `instanceId` / `WithInstanceID`) or generated by the SDK at startup — exposed to handlers (`ctx.instance_id`), the Registry, and `meshcall router inspect`. One instance presents the same `instance_id` to every Router it connects to and across reconnects.

### Explicit targeting

A `call.open` carrying `instance_id` bypasses the method's load-balancing policy **and** the instance's circuit breaker (the caller asked for that instance by name):

| Instance state | Router response | Retryable |
| --- | --- | --- |
| Not registered for `service` | `unavailable`, `instance_unknown`, `instance_id` | No |
| Lost cluster node within offline grace window | `unavailable`, `instance_offline`, `instance_id` | Yes |
| Registered for `service`, does not serve `method` | `method_not_found`, `instance_id` | No |
| Draining (`server.drain` sent) | `unavailable`, `instance_draining`, `instance_id` | Yes |
| Remote cluster node link down | `unavailable`, `instance_offline`, `instance_id` | Yes |
| At `max_inflight` | `resource_exhausted`, `overloaded`, `instance_id` | Yes |
| Circuit breaker open | **Routed normally** (bypassed) | — |

### Targeted services and direct-server parity

- **`targeted: true`**: A service registered with `targeted: true` requires every `call.open` to specify `instance_id` (for stateful instances such as sessions, loaded models, or actors). Omitting `instance_id` fails before routing with non-retryable `invalid_argument` (`instance_required`). All instances of one service must agree on `targeted` (conflicts close with `1008`). `sticky` balancing is ignored. After `instance_lost`, a targeted call has no alternate instance to prefer.
- **Direct-server parity**: A direct-mode server enforces the exact same rules against its own `instance_id` with `source: "server"` (`instance_unknown` for a foreign ID, `instance_required` when omitted on a targeted service).

### Instance-bound registration (`instance_ids`)

Accounts, API keys, and temporary token registration scopes may list allowed `instance_ids` (see [router.md](router.md)). Attempting to register under any unlisted `instance_id` closes the connection with `1008` (reported as `permission_denied`, `policy_violation`). Without `instance_ids`, any credential allowed to register a service could impersonate an offline tunnel target.
<!-- /mc:block -->

<!-- mc:block id="proto.tunnels" -->
## Tunnels

A **tunnel** lets a trusted issuer hand a client a credential scoped to **one service instance**. On a tunnel connection, the Router behaves like that instance's dedicated Router: only that instance's scoped services exist, `instance_id` is implied, and nothing outside the scopes is reachable. The instance learns the caller's identity from Router-injected metadata (`meshcall-tunnel-id`, `meshcall-tunnel-principal`), never from caller-supplied metadata.

A tunnel record holds: `tunnel_id` (`tun_<24-hex>`), SHA-256 digest of its credential (`mtun_…` or `mtun_e2e.…`), target `instance_id`, `scopes` (`1..128` unique services served by the target, methods or `"*"`), issuer-chosen `principal` (`1..512` UTF-8 bytes), `expires_at` (`ttl_seconds` `1..86400`), optional `max_connections` (`0` = unlimited), and optional `e2e_key` (32-byte X25519 public key, base64url without padding). A Router holds at most **`--max-tunnels`** (default `65536`) active tunnels plus in-flight offers (`resource_exhausted`, `overloaded` beyond).

- **Standalone mode**: Tunnels live in the Router's memory only; a Router restart loses every tunnel, and clients ask the issuer for a new credential.
- **Cluster mode**: Tunnels are persisted in the cluster store (`etcd`, with no node lease) and replicated to every edge node, so **a single Router node restart does not lose tunnels**. Expired tunnels with zero connections and no cluster tunnel pins are garbage-collected by the cluster leader after `LeaseTTL` grace. During a cluster store outage, `open` and `revoke` fail with retryable `unavailable` (`cluster_store_unavailable`), while cached tunnels continue authenticating new connections for `--cluster-store-grace` (default `5m`).

### Opening, revoking, and listing

Built-in unary service `meshcall.router.v1.TunnelService`:

| Method | Request | Result |
| --- | --- | --- |
| `open` | `instance_id`, `scopes[{service, methods[]}]`, `principal`, `ttl_seconds` (`1..86400`), `max_connections?`, `e2e_key?`, `intersect_scopes?` | `credential` (`mtun_…` / `mtun_e2e.…`, returned once), `tunnel_id`, `instance_id`, `principal`, `scopes`, `expires_at_unix_ms`, `max_connections?`, `e2e_key?`, `connections`, `online` |
| `revoke` | `tunnel_id` | `revoked` |
| `list` | `{instance_id?, principal?}` | `tunnels[]` (same fields as `open` without `credential`) |

Only accounts and API keys (development mode: anyone) with the method in their `call` ACL may call `TunnelService`; temporary tokens, `anonymous`, and tunnel connections cannot open tunnels. By default (`intersect_scopes: false` or omitted), every scope must name a service and methods served by the target within the issuer's own `call` permissions. When `intersect_scopes: true`, the Router validates scope syntax and enforces issuer `call` permissions strictly on **every** requested `(service, method)` first (unauthorized requests always fail `permission_denied` and never silently drop or probe hidden services), then intersects requested scopes with `target`'s registered services and methods in O(1) (identical in standalone and cluster modes): wildcard `["*"]` stays `["*"]` for any matched service with at least one method, explicit method lists are intersected and deduplicated preserving order, and an empty intersection fails with non-retryable `unavailable` (`no_matching_scopes`, with `instance_id`). The resulting effective `scopes` are used in `TunnelHost/offer`, the tunnel's ACL, cluster persistence, and the `open` result. `revoke` and `list` see only the issuer's own tunnels (`list` accepts optional `instance_id` and `principal` exact-match filters; `{}` returns all).

`open` failure contract: unregistered target → `unavailable` / `instance_unknown`; draining target → `unavailable` / `instance_draining`; offline cluster target → `unavailable` / `instance_offline`; invalid scopes/TTL/`e2e_key` → `invalid_argument`; scope beyond issuer → `permission_denied`; empty intersection under `intersect_scopes: true` → non-retryable `unavailable` / `no_matching_scopes`; instance refuses or lacks `tunnels` capability → `permission_denied` / `tunnel_rejected`; capacity reached → `resource_exhausted` / `overloaded`; cluster store unreachable → `unavailable` / `cluster_store_unavailable`.

### Instance consent

Before `open` succeeds, the Router offers the tunnel to the target instance. Only instances advertising `tunnels` in `hello.capabilities` receive offers (others immediately fail `open` with `tunnel_rejected`). The offer is a Router-initiated unary call to `meshcall.router.v1.TunnelHost` (not counted against `max_inflight`, with `timeout_ms: 10000`):

- **`offer`** — `{tunnel_id, instance_id, principal, scopes, expires_at_unix_ms, resumed, e2e_key?, credential_digest?}` (`e2e_key` and `credential_digest` present for E2E tunnels). The instance answers `{"accept": true}` to accept, or `{"accept": false, "reason"?}` (or an error, or no answer within **`10s`**) to refuse. Only after acceptance does the tunnel become active and `open` return. An offer timeout fails `open` with `deadline_exceeded` and cancels the offer.
- **`closed`** — `{tunnel_id, reason}` (fire-and-forget; Router does not await a reply). Reasons: `revoked`, `expired`, `rejected`, `key_changed`, `offer_timeout`, `instance_changed`, `abandoned` (issuer cancelled/disconnected before the instance answered), or `store_unavailable` (cluster store write failed after acceptance).

### Tunnel connections and lifecycle

Clients present the tunnel credential as a Bearer token in HTTP `Authorization` or `hello.authorization`. Expired credentials fail with HTTP `401` / close `4401`; credentials at `max_connections` fail with HTTP `429` / close `4429` (in-flight HTTP requests count as connections). On a tunnel connection:

- `call.open` resolves only to the target instance and only within `scopes` (`instance_id` is implied: omitted or equal to target). Anything outside the view — another instance, another service, an unscoped method, or Router management services — fails with `permission_denied` (`tunnel_scope`, with the tunnel's own `instance_id`), identical whether or not the target exists.
- `meshcall.router.v1.Registry/list`, `meshcall.router.v1.Registry/describe`, `meshcall.router.v1.Registry/describe_instance` (all three always allowed), and `/v1/openapi.json` expose only that scoped view with the target as sole instance (`describe` outside the view returns `method_not_found`; `describe_instance` for any other instance returns `unavailable` / `instance_unknown`).
- Role is strictly `client` (cannot register services or issue tokens/tunnels). `meshcall.router.v1.AuthService/whoami` returns `tunnel` with the tunnel record.
- The Router strips client `meshcall-tunnel-*`, sets `meshcall-tunnel-id`, `meshcall-tunnel-principal`, and `instance_id`, and scopes idempotency deduplication to `t:<tunnel_id>`.

**Lifetime and re-offers**: `expires_at` bounds *new* connections only; established connections stay alive until closed or revoked, and an expired tunnel closes when its last connection ends. Revoking closes live connections immediately with `4401` `tunnel_revoked`; key mismatch closes with `4401` `key_changed`; other closes use `4401` `tunnel_closed`. In-flight calls fail with non-retryable `unauthenticated` (`source: "router"`, `details.reason` = close reason), and clients cache that refusal without reconnecting (unless using a [credential source](#credential-sources)). While the target is disconnected, calls fail with retryable `unavailable` (`instance_offline`). When the target reconnects under the same owner identity with `tunnels` capability, the Router re-offers each unexpired tunnel with `resumed: true`; acceptance resumes it, refusal or timeout closes it, and reconnecting under another identity or without `tunnels` closes it with `instance_changed`.
<!-- /mc:block -->

<!-- mc:block id="proto.e2e" -->
## End-to-end encryption

A tunnel opened with `e2e_key` seals call contents end to end between client and instance. The Router still routes, enforces scopes, deadlines, and flow control — observing service, method, timing, stream structure, frame sizes, and error `code`/`retryable` — but never sees payloads, caller metadata, trailers, or error messages/details.

### Key pinning, credentials, and enforcement

- **X25519 key pinning**: The instance holds a stable static X25519 key pair (32 bytes, base64url without padding). The issuer knows the public key out of band and passes it as `e2e_key` to `TunnelService/open` (malformed keys fail with `invalid_argument`). The instance refuses any offer whose `e2e_key` does not match its own (`{"accept": false, "reason": "e2e_key_mismatch"}`). Clients **never accept the key from the Router or instance**: they initiate the handshake against the pinned key, and handshake failure returns non-retryable `unauthenticated` (`e2e_handshake_failed`) with zero plaintext fallback.
- **Self-identifying credentials**: E2E credentials begin with `mtun_e2e.` (plain credentials begin with `mtun_` and never contain `.`). Runtimes reject mismatched configuration (`mtun_e2e.` without `e2e_key`, or `e2e_key` with plain `mtun_`) before connecting.
- **Requiring E2E**: An instance may set `require_e2e` on a mount (requiring a configured private key), refusing plain offers with `{"accept": false, "reason": "e2e_required"}`. On an E2E tunnel, the Router rejects every non-handshake `call.open` lacking `e2e_session` and `sealed` — and every HTTP `/v1/call` — with `permission_denied` (`tunnel_e2e_required`), and never deduplicates sealed calls by `idempotency_key`.
- **Never-sealed Router services**: Built-in Router services (`meshcall.router.v1.AuthService`, `meshcall.router.v1.Registry`, `meshcall.router.v1.TunnelService`, `meshcall.router.v1.Endpoints`) are answered by the Router itself and are **never sealed**, even on an E2E tunnel connection.

### Noise handshake (`Noise_NK_25519_AESGCM_SHA256`)

Once per client connection, before its first sealed call, the client calls unary `meshcall.router.v1.TunnelHost/handshake` `{message, protocol?, pairing_id?}` → `{message}` (10s timeout on message 1; base64url without padding; empty Noise payloads):

- **Protocol name initialization**: Omitting `protocol` selects `Noise_NK_25519_AESGCM_SHA256` (`<- s` · `-> e, es` · `<- e, ee`; message 1 = **48 bytes**, message 2 = **48 bytes**). Because all three MeshCall Noise names (`Noise_NK_25519_AESGCM_SHA256`, `Noise_IK_25519_AESGCM_SHA256`, `Noise_IKpsk2_25519_AESGCM_SHA256`) are `<= 32` bytes (`HASHLEN`), `InitializeSymmetric` **zero-pads the protocol name to 32 bytes** (never hashing it) to initialize `h` and `ck`.
- **Prologue binding**: The NK prologue is `meshcall-e2e/1|<credential_digest>`, where `<credential_digest>` is the lowercase hex SHA-256 of the tunnel credential's UTF-8 bytes. The client hashes its own credential; the Router sends `credential_digest` (never the credential) in the offer. A handshake made for one tunnel therefore cannot complete through another (`e2e_handshake_failed`).
- **Session derivation and cap**: `session` ID is the first 16 bytes of the final handshake hash `h` (32 lowercase hex characters). Noise `Split()` produces two 32-byte AES-256-GCM keys (client → instance and instance → client). The instance keeps at most **`16` active sessions per tunnel** (evicting the oldest) and drops all sessions when the tunnel closes.
- **Deterministic test vectors**: Canonical byte-exact test vectors for NK, IK, and IKpsk2 live in [e2e_handshakes.json](../meshcall-router/conformance/testdata/e2e_handshakes.json).
- **Routing and error preservation**: The Router routes `TunnelHost/handshake` only on E2E tunnel connections (plain tunnels receive `permission_denied` / `tunnel_scope`; other connections receive `method_not_found` or `permission_denied`). Only cryptographic/key/instance handshake refusals produce `unauthenticated` (`e2e_handshake_failed` or `pairing_unknown`); any transport or routing interruption (`instance_offline`, `unavailable`, `deadline_exceeded`, `cancelled`, connection loss) preserves its original `code` and `retryable` flag with `details.stage = "e2e_handshake"` so retry and reconnect policies keep working.

### Sealed frames, replay window, and session recovery

The optional `sealed` field carries base64url (no padding) of `counter (8-byte big-endian) || AES-256-GCM(key, nonce = 0x00000000 || counter, plaintext = JSON, aad)`:

| Frame | Left in clear | Sealed JSON object | Clear replacement |
| --- | --- | --- | --- |
| `call.open` | All fields except `payload` and client `metadata`, plus `e2e_session` | `{payload, metadata}` | `payload: null` |
| `stream.item` | `kind`, `call_id`, `direction`, `sequence` | `{payload}` | `payload: null` |
| `call.result` | `kind`, `call_id` | `{payload, metadata}` | `payload: null` |
| `call.error` | `kind`, `call_id`, `error.code`, `error.retryable` | `{message, details, metadata}` | `error.message: "sealed"` |

- **Associated data (AAD)**: UTF-8 of `meshcall-e2e/1|<kind>|<call_id>|<service>|<method>|<direction>|<sequence>|<e2e_session>` (empty string for fields the frame lacks; subsequent frames reuse the call's `service`, `method`, and `e2e_session`).
- **Replay window (`1024`)**: Each direction starts at counter `0`. Receivers track a sliding bitmap of the latest **`1024`** counters and **authenticate the AES-GCM tag before advancing or marking the window**, rejecting duplicates and counters older than the window.
- **Clear frames and metadata merge**: Control frames (`stream.window`, `stream.end`, `call.cancel`, `ping`, `pong`) carry no payload and stay clear. Clear `call.error` frames (synthesized by the Router) **pass through intact**, whereas any unsealed business frame (`call.open`, `stream.item`, `call.result`) inside a sealed call is rejected with `unauthenticated` (`e2e_frame_rejected`). When unsealing `call.open`, runtimes strip any `meshcall-` keys from the sealed object and overwrite with the Router's clear `metadata` so `meshcall-tunnel-*` can never be forged.
- **`e2e_session_unknown`**: A call referencing an unknown session fails before any handler runs with `unauthenticated` (`e2e_session_unknown`). On receipt, the client drops **only that session and its socket** (leaving other connections untouched), re-handshakes before the next call, retries a **unary** call once, and surfaces the error on streaming calls.
- **`e2e_frame_rejected`**: A frame of a known session that fails AEAD verification, replay checks, or binding fails only that call with `unauthenticated` (`e2e_frame_rejected`), keeping the session intact.
- **Key rotation**: Configuring a new instance key causes re-offers pinning the old key to fail with `e2e_key_mismatch`, closing those tunnels with `key_changed` (`4401` `key_changed`). Version 1 has no dual-key overlap window.
<!-- /mc:block -->

<!-- mc:block id="proto.e2e-auth" -->
### Client authentication and pairing

A client with its own static X25519 key pair authenticates itself to the instance so the instance can reject unknown clients even when the Router admits them:

| `protocol` | Noise pattern | Msg 1 / Msg 2 | Use case |
| --- | --- | --- | --- |
| `Noise_IK_25519_AESGCM_SHA256` | `<- s` · `-> e, es, s, ss` · `<- e, ee, se` | `96 B` / `48 B` | Client whose static public key the instance already knows |
| `Noise_IKpsk2_25519_AESGCM_SHA256` | `<- s` · `-> e, es, s, ss` · `<- e, ee, se, psk` | `96 B` / `48 B` | First-time pairing proving possession of an out-of-band PSK |

- **Prologue and PSK mixing**: Both handshakes use prologue `meshcall-e2e/1|<credential_digest>|<instance_id>`, binding the session to both the tunnel and the pinned target instance. Per the Noise PSK specification, in `Noise_IKpsk2_25519_AESGCM_SHA256` each `e` token runs **both `MixHash(e.public)` and `MixKey(e.public)`**, and `psk` runs `MixKeyAndHash(psk)`.
- **Known clients (`IK`)**: After decrypting message 1, the instance invokes `authorize_e2e_peer`. Refusal, hook error, or timeout all return the same opaque `unauthenticated` (`e2e_handshake_failed`) so clients cannot probe known keys. An instance without the hook accepts any client key (handlers still see it).
- **Pairing (`IKpsk2`) and confirmation**:
  1. Out of band (never through the Router, e.g. a QR code), the instance owner gives the client `instance_id`, `e2e_key`, a `pairing_id` (`1..128` bytes, sent in clear), and a 32-byte PSK (base64url without padding).
  2. The instance looks up the PSK (`e2e_pairing_psk`). An unknown, expired, or already-used `pairing_id` (or missing/failing hook) returns `unauthenticated` with **`pairing_unknown`** (uniform message, explicitly distinct from `e2e_handshake_failed`).
  3. Because `psk` enters at the end of message 2, message 1 does not prove the client holds the PSK. The instance places the derived session in a **pending** table (capped at **`16` pending sessions per tunnel**, evicting the oldest); business calls naming a pending session fail with `e2e_session_unknown`.
  4. The client proves PSK possession with a second `TunnelHost/handshake` call `{session, confirm}` → `{}`, where `confirm` seals the **exact plaintext `"{}"`** using **client counter `0`** and AAD `meshcall-e2e/1|confirm|<session>`. Clients give confirmation a **`120s` timeout** to allow human approval on the device.
  5. Only when `confirm` opens and decrypts to exact `"{}"` does the instance invoke `authorize_e2e_peer` with both `peer_key` and `pairing_id` (applications record the peer and spend the pairing here, never on message 1). Failure, mismatch, or unknown pending ID drops the pending session and returns `e2e_handshake_failed`.
  6. Once confirmed, the client uses `IK` with the same key for every subsequent handshake; an unconfirmed pairing retries `IKpsk2` until refused.
- **Handler context and enforcement**: Handlers receive `ctx.e2e` (`protocol`, `session`, plus `peer_key` and `pairing_id` for `IK`/`IKpsk2`). Setting `require_e2e_peer` on a mount (implies `require_e2e` and requires `authorize_e2e_peer`) causes the instance to reject every call outside an authenticated `IK`/`IKpsk2` session — plain tunnels, `NK` sessions, targeted account calls, and direct calls — with `permission_denied` (`e2e_peer_required`), regardless of Router ACLs.
- **No downgrade**: A client configured with a static key (or pairing) **never downgrades** from `IK` or `IKpsk2` to `NK`.
<!-- /mc:block -->

<!-- mc:block id="proto.tokens" -->
## Temporary tokens

`meshcall.router.v1.AuthService` lets a Router account delegate a subset of its permissions (optionally bound to `instance_ids`) as a temporary token (`mt_…`). The Router stores only the token's SHA-256 digest and a non-secret `token_id` (`tok_<24-hex>`).

| Method | Request | Result |
| --- | --- | --- |
| `issue_token` | `ttl_seconds`, `scopes[{service, methods?, register?, instance_ids?}]`, `principal?` | `token` (returned once), `token_id`, `expires_at_unix_ms`, `scopes`, `principal?` |
| `renew_token` | `token_id`, `ttl_seconds` | `token_id`, `expires_at_unix_ms` |
| `revoke_token` | `token_id` | `revoked` |
| `list_tokens` | `{}` | `tokens[{token_id, issuer, principal?, instance_ids?, expires_at_unix_ms, expired, connections}]` |
| `revoke_principal` | `principal`, `ttl_seconds?`, `issuer?` | `revoked`, `disconnected`, `expires_at_unix_ms` |

### Limits, scopes, and `principal`

- **Caller restriction**: Only accounts (with the method in their `call` ACL) may call these five methods; `renew_token`, `revoke_token`, and `list_tokens` operate strictly on the caller's own tokens.
- **TTL and capacity**: `ttl_seconds` must be `1` up to `--token-max-ttl` (default `720h` / 30 days; SDK default `900s`). Below `1` fails with `invalid_argument` (`ttl_invalid`); above maximum fails with `invalid_argument` (`ttl_too_long`, including `details.max_ttl_seconds`). At most `--max-tokens` (default `65536`) active tokens (including expired tokens still holding connections) may exist; beyond fails with retryable `resource_exhausted` (`overloaded`).
- **Scopes**: `1..128` unique concrete business service names (no `*`, `/`, or `meshcall.router.*`), each granting `methods` (`*` or concrete method names) and/or `register: true`. `instance_ids` is allowed on registration scopes only and inherits the issuer's `instance_ids` when omitted.
- **Principal**: Optional issuer-chosen string (`<= 512` UTF-8 bytes; longer fails with `invalid_argument`). Reported by `issue_token`, `list_tokens`, and `whoami`; injected by the Router as `meshcall-token-principal` on every WebSocket and HTTP `call.open` after stripping client `meshcall-token-*`; scopes unary idempotency deduplication (`p:<principal>`); exposed on server context (`ctx.token_principal` / `ctx.tokenPrincipal` / `ctx.TokenPrincipal`) on Router connections only.

### Stateless Ed25519 JWTs and `revoke_principal`

Upstream control planes may issue offline, stateless **Ed25519 (`EdDSA`) JWTs** verified locally against `jwt_issuers` configured in the Router auth file — consuming zero `--max-tokens` slots and zero cluster store writes:

- **Detection & header**: Any `Authorization: Bearer <token>` not prefixed with `mk_`, `mt_`, or `mtun_` containing exactly two `.` separators is verified as a compact JWS (`alg: "EdDSA"`, optional `typ: "JWT"`, required `kid`). Any other `alg` is rejected with `401`.
- **Claims & ceilings**: `iss` and `kid` must match a configured issuer and Ed25519 public key; `iat` and `exp` are required (`now < exp`, `exp > iat`, `exp - iat <= min(issuer.max_ttl_seconds, --token-max-ttl)`, `60s` clock-skew tolerance on `iat` and optional `nbf`); `aud` (string or string array) must contain `issuer.audience` when configured; `sub` (`<= 512` B) maps to `principal` (`meshcall-token-principal`, dedup scope `p:<principal>`, `whoami` reports `username: "jwt:<issuer>"`); `scopes` follow the exact same rules and issuer permission ceiling as `issue_token`.
- **On-demand revocation (`revoke_principal`)**: Accounts may call `revoke_principal {principal, ttl_seconds?, issuer?}` (`ttl_seconds` defaults to `max(3600, max configured JWT TTL)` clamped to `--token-max-ttl`; empty `issuer` matches all JWT issuers). The Router records `not_before = now` and `expires = now + ttl_seconds` (replicated to `etcd` under `revocations/` in cluster mode and cleaned up after expiry), immediately closes matching live JWT connections issued at `iat <= not_before` with `4401` `token_revoked`, and rejects subsequent handshakes with `iat <= not_before` until the entry expires. Expiry alone never closes established JWT connections.

### Lifetime, renewal, and cluster persistence

- **Expiry vs. revocation**: `expires_at` gates *new* connections and HTTP requests only (HTTP `401` or close `4401` after expiry). Live connections survive expiry until closed or revoked. `revoke_token` immediately closes every live connection on that token with `4401` `token_revoked` (even past expiry): in-flight WebSocket calls fail with non-retryable `unauthenticated` (`token_revoked`), in-flight HTTP calls answer `401` with the same error, and clients cache the refusal unless using a credential source.
- **Renewal**: `renew_token` moves `expires_at` to `now + ttl_seconds` without changing secret, scopes, or `instance_ids`. Any token that is expired, revoked, unknown, or owned by another issuer returns the same `invalid_argument` (`token_expired`).
- **Standalone vs. cluster persistence**: In standalone mode, tokens live in memory and are lost on Router restart. In cluster mode, tokens are persisted in `etcd` (without a node lease) and replicated to every edge node, surviving single-node restarts. `renew_token` uses `PutIfExists` so a concurrently revoked or GC'd token is never resurrected; expired zero-connection tokens are garbage-collected by the cluster leader after `LeaseTTL` grace while live connections finish cleanly. During a cluster store outage, write methods return retryable `unavailable` (`cluster_store_unavailable`), while cached tokens keep authenticating new connections for `--cluster-store-grace` (default `5m`), after which new token/tunnel connections fail with HTTP `503` / `4503` (`cluster_store_unavailable`).
<!-- /mc:block -->

<!-- mc:block id="proto.credentials" -->
## Credential sources

Credential sources are a runtime convenience with no wire change: the Router sees ordinary connections carrying ordinary credentials.

Instead of a static token or tunnel string, a peer may supply a callable (`token=` / `tunnel=` in Python, `token` / `tunnel` in TypeScript, `WithTokenSource` / `WithTunnelSource` in Go). The runtime invokes it before every connection attempt (initial and reconnects) and before every HTTP request; caching belongs to the source:

- **Source failure**: A source that raises/returns an error or an empty string fails that attempt like an unreachable Router — retryable `unavailable` (`credential_source`).
- **Mismatched credential kind**: A source returning the wrong kind (for example, a tunnel credential from a token source, or a plain `mtun_` credential when `e2e_key` is pinned) fails immediately with `CredentialSourceError` before transmitting anything.
- **Refresh on `401` / `4401`**:
  - **Client**: Does not cache the refusal; queries the source again and retries the connection once. If the refreshed credential is also refused, the attempt fails with `unauthenticated`, and the next call queries the source again. Calls already in flight when a socket closes with `4401` still fail (they may have run); later calls connect with a fresh credential. HTTP calls answered `401` (refused before routing) retry once with a fresh credential, except `client_stream` (whose body cannot be replayed).
  - **Service instance**: Continues reconnecting with standard backoff, querying the source before every attempt, and never permanently gives up on a Router while a source is configured.
- **E2E interaction**: Because the Noise prologue hashes the tunnel credential, a rotated credential triggers a fresh handshake; an already-confirmed pairing remains confirmed and uses `IK`.
- **Cross-runtime caveat**: Client-only runtimes (`meshcall-swift` and `meshcall-jvm`) currently support **static credentials only** (no dynamic credential source callbacks).
<!-- /mc:block -->

<!-- mc:block id="proto.discovery" -->
## Cluster endpoint discovery

Built-in unary service `meshcall.router.v1.Endpoints` (`list {}` → `{endpoints: [{url, node?}], refresh_after_seconds, stale?}`) lets WebSocket clients and service instances discover the public WebSocket URLs (`--cluster-public-url`) of every healthy edge Router:

- **Per-connection HRW ordering**: The answering Router places its own public URL(s) first and orders all remaining live cluster edges by descending 64-bit big-endian Rendezvous score `sha256(nodeID + "\0" + connectionID)[:8]` (tie-broken by `nodeID`), so large fleets fan out evenly when one edge goes down.
- **ACL-free access for both roles**: Any authenticated WebSocket peer — including `client` connections, `server`-role instances (the sole exception allowing `server` peers to send `call.open`), and plain or E2E tunnel connections — may call `Endpoints/list` without a `call` ACL entry. It always travels in clear and is never sealed.
- **Store outage resilience**: When `etcd` is unreachable, edges continue serving their last known peer URLs with `"stale": true`.
- **Runtime refresh and failover order**:
  - Runtimes query `Endpoints/list` after `hello.ack` and refresh every `refresh_after_seconds` (Router default `60s`; runtimes clamp the interval to **`>= 1s` with no upper cap**).
  - On reconnect, runtimes order candidate `ws://` / `wss://` URLs as: **discovered alternate edges first → other statically configured URLs → the just-failed active URL last**.
  - Runtimes **never downgrade** an active `wss://` configuration to a discovered `ws://` URL.
- **Cross-runtime caveat**: In `meshcall/web`, `WebMeshCallServer` performs `Endpoints/list` discovery and failover, whereas the browser `WebSocketTransport` client currently does not.
<!-- /mc:block -->

<!-- mc:block id="proto.timeouts" -->
## Timeouts

`timeout_ms` (positive integer milliseconds) is the call's total time budget, measured independently by each peer on its **monotonic clock** starting when it processes `call.open`. Relative budgets avoid wall-clock synchronization. Absent means unlimited.

Three independent layers enforce `timeout_ms` in ascending order so the most authoritative error normally arrives first:

| Layer | Fires at | Action |
| --- | --- | --- |
| **1. Server** | `timeout_ms` | Cancels the handler and sends `call.error` (`deadline_exceeded`, `source: "server"`) |
| **2. Router** | `timeout_ms + --deadline-grace` (default `+500ms`; cluster ingress adds `+1s` to home node or `+2s` to remote dedup owner) | Sends `call.error` (`deadline_exceeded`, `source: "router"`) to client, sends `call.cancel` (`reason: "deadline_exceeded"`) to instance, records a breaker failure, and frees the route |
| **3. Client** | `timeout_ms + max(1s, 10%)` (covers connect + handshake + call) | Fails the call locally (`deadline_exceeded`, `source: "client"`) and sends best-effort `call.cancel` |

### Stream idle timeout (`idle_timeout_ms`)

`idle_timeout_ms` (positive integer milliseconds) bounds the gap between consecutive `stream.item` frames in one direction (or from `call.open` to the first item). It is ignored for unary calls and is **not** enforced by the Router; each direction's **consuming peer** enforces it independently:

- **Client consuming `direction = "server"`**: fails the call locally with `deadline_exceeded` (`source: "client"`, `idle`) and sends `call.cancel` (`reason: "deadline_exceeded"`).
- **Server consuming `direction = "client"`**: cancels the handler and sends **`call.error` (`deadline_exceeded`, `source: "server"`, `idle`)** — never `call.cancel` (a `server` peer sending `call.cancel` violates the role allowlist and is closed with `1008`).

`deadline_exceeded` is never `retryable`; whether retrying is safe depends on method semantics.
<!-- /mc:block -->

<!-- mc:block id="proto.idempotency" -->
## Idempotency keys and retries

`idempotency_key` (`1..128` UTF-8 bytes; longer fails frame decode) identifies a call's logical intent so retries are safe, and is exposed to server handlers.

### Router deduplication (5-tuple key)

For unsealed **unary** calls, the Router deduplicates on the **5-tuple** `(service, method, idempotency_key, instance_id, scope)`:

- `instance_id` is empty for untargeted calls (the same key sent to two targeted instances is two distinct calls).
- `scope` prevents cross-caller collisions: `"t:" + tunnel_id` for tunnel connections, `"p:" + token_principal` for temporary tokens with a `principal`, or `""` otherwise.

Cache policy: **`60s` TTL** and **`4096`-entry FIFO capacity** (the Router never evicts an in-flight entry). The table is an in-memory cache; a Router restart loses it, costing at most one extra execution against a handler that honors the key.

- **Joining and replay**: A second `call.open` arriving while the first is in flight joins as a waiter (counting toward `--max-calls-per-connection`) and receives the same terminal frame (with its own `call_id`). Once settled, the terminal frame replays for `60s`.
- **Transport failures vs. settled errors (`dedupTransportFailure`)**:
  - Transient routing/transport failures **do not poison the replay cache**; waiters receive the failure and the entry turns into a `60s` tombstone so retries execute again:
    - `instance_lost`, `node_lost`, `instance_offline`, `instance_draining`, `overloaded` → fail waiters and record `lastInstance` so the next untargeted call prefers a different instance.
    - `deadline_exceeded`, `flow_control_violation`, `router_draining`, `router_shutdown`, `cancelled` → fail waiters without avoiding that instance.
  - All other settled `call.error` frames (such as `invalid_argument`, `permission_denied`, or application errors) **are cached and replayed**.
- **Cancellation**: A waiter sending `call.cancel` removes only itself while the primary call continues. If the primary caller cancels or disconnects, the Router forwards `call.cancel` to the instance and fails joined waiters with retryable `cancelled` (`source: "router"`, `cancelled`).
- **Non-deduplicated shapes**: `server_stream` and `client_stream` forward `idempotency_key` to handlers without deduplicating. `duplex` rejects `idempotency_key` before routing (and on direct servers) with non-retryable `invalid_argument` (`idempotency_key_on_duplex`). Sealed E2E calls are never deduplicated (a sealed terminal frame can open only in its own Noise session).

### Built-in client `RetryPolicy` defaults

Client runtimes retry a failed **unary** call only when `retryable` is `true`, `code` is in `retry_codes` (default: `unavailable`, `resource_exhausted`), and either the contract marks the method `idempotent` or the call carries `idempotency_key`. Default backoff across runtimes: **`3` max attempts**, **`100ms` initial delay**, **`2s` max delay**, **`2x` multiplier**, **`±20%` jitter**. All attempts share the call's single `timeout_ms`, and a final error after retries includes `details.attempts`.
<!-- /mc:block -->

<!-- mc:block id="proto.streaming" -->
## Stream directions and flow control

- **Directions and sequencing**: `client` carries items produced by the client and consumed by the server; `server` carries items produced by the server and consumed by the client. Sequences in each direction are independent and strictly sequential starting at `0` (`0, 1, 2, …`).
- **Half-close**: `stream.end` closes only its named direction; it does not close the opposite direction or end the call.
- **Item credit (`stream.window`)**: Producers must not send a `stream.item` without credit. Each `stream.window` grants `credit > 0` additional items in its named direction (standard runtime initial window: **`16` items per direction**; HTTP server streams grant `128` and replenish `64` every `64` items flushed). A producer runtime may prefetch one item while waiting for credit so it can detect iterator exhaustion without an extra grant.
- **Router enforcement**: The Router tracks credit per route and direction, saturating additions at `MaxInt64` to prevent integer overflow. Any `stream.item` sent with zero remaining credit is dropped (never forwarded):
  - The Router fails the call with non-retryable `protocol_error` (`source: "router"`, `flow_control_violation`, plus `instance_id` if the instance violated), sends `call.cancel` (`reason: "flow_control_violation"`) to the instance, and keeps both connections open.
  - **Breaker accounting**: When the **instance** violates flow control, the Router also records a circuit-breaker failure for that instance.
  - Consuming peers enforce credit identically (`protocol_error`).
- **Slow-peer protection**: Because every buffered item was explicitly granted by the consumer, the Router bounds peer queues by bytes (`--outbox-size`), not frame count. A stalled consumer whose granted items overflow `--outbox-size` is disconnected as a slow peer.
<!-- /mc:block -->

<!-- mc:block id="proto.duplex" -->
## Duplex calls

A `duplex` call streams concurrently in both directions using the same `stream.item`, `stream.end`, and `stream.window` frames. Each direction maintains its own sequence, credit, half-close, and consumer-enforced `idle_timeout_ms`. The call ends with `call.result` **without a payload** or `call.error` (trailers ride on the terminal frame as usual).

Duplex is the shape of last resort and requires an explicit `duplex_reason` in the method's contract. A `duplex` method:

- is **never retried** and **never deduplicated**, rejects `idempotency_key` (`invalid_argument`, `idempotency_key_on_duplex`), and cannot be annotated `idempotent` or `read_only`;
- is **not reachable over HTTP** (`405`, `method_not_found`, `duplex_over_http`);
- **pins one instance** for its entire lifetime (balanced once at `call.open`; draining waits for it up to the drain timeout);
- is observed by deadlines, circuit breakers, and interceptors as one call (open and terminal frame, not individual items);
- **can deadlock itself**: if the client sends without reading output, server output credit exhausts, the server blocks instead of reading input, and client input credit exhausts as well. Runtimes do not detect this; always read output concurrently with sending (or alternate one item each way).

Prefer `server_stream` + unary calls, or `client_stream`, whenever both directions do not genuinely interleave.
<!-- /mc:block -->

<!-- mc:block id="proto.liveness" -->
## Liveness

Connections stay alive using protocol-level `ping` / `pong` frames rather than transport-specific keepalives so TCP, Unix sockets, named pipes, and browsers behave identically:

- **Connecting peer** (client, or service instance connected to a Router): sends `ping` after `ping_interval` (default **`15s`**) of idle time and closes the connection if no matching `pong` arrives within `ping_timeout` (default **`10s`**), failing active calls with retryable `unavailable`.
- **Accepting peer** (Router or direct server): closes any connection silent for `idle_timeout` (`--idle-timeout`, default **`45s`**, which must exceed `ping_interval + ping_timeout`).
- **Control priority**: Every peer must answer `ping` with `pong` echoing the exact `nonce` at control priority over data frames. Unmatched `pong` frames are ignored.
- **When the Router actively sends `ping`**: Although the Router relies on idle timeouts for ordinary client keepalives, it actively sends `ping` in two cases:
  1. **Dead-duplicate instance probe**: `ping` with `nonce: "probe-<16-hex>"` (`2s` timeout) when the same authenticated principal reconnects with a duplicate local `instance_id` (see [Connection handshake](#connection-handshake)).
  2. **Cluster node-link keepalive**: both sides of `/cluster/v1/link` send `ping` every **`5s`** and drop the link after **`15s`** of silence (see [Cluster inter-node link](#cluster-inter-node-link)).
- **Mobile foreground health check**: `meshcall-swift` (`checkConnection(timeout:)` default `3s`) and `meshcall-jvm` (`checkConnection(timeoutMs = 3_000)` / `checkConnectionAsync`) expose an explicit on-demand `ping` probe for app foreground resume (`onResume` / `scenePhase`), dropping dead sockets immediately instead of waiting for `ping_interval`.
<!-- /mc:block -->

<!-- mc:block id="proto.errors" -->
## Errors and close codes

Protocol errors use stable machine-readable codes inside `call.error.error = {code, message, retryable?, details?}`. Internal exceptions and tracebacks are never sent by default. Application errors may use namespaced codes in the same envelope.

### Standard error codes

| Code | Meaning | Default `retryable` | Typical origin |
| --- | --- | --- | --- |
| `cancelled` | Caller or peer cancelled the call | No (Yes for joined dedup waiters) | client, server, Router |
| `deadline_exceeded` | `timeout_ms` or `idle_timeout_ms` elapsed | No | server, Router, client |
| `invalid_argument` | Request/input validation failed, invalid metadata, or unroutable call | No | server, Router, client |
| `method_not_found` | Unknown service or method (or HTTP duplex refusal) | No | server, Router |
| `permission_denied` | Identity lacks permission (or instance requires authenticated E2E peer) | No | Router, server |
| `unauthenticated` | Invalid/expired/revoked credentials or failed E2E handshake/frame | No | Router, server, client |
| `resource_exhausted` | Capacity limit (`max_inflight`, rate/connection limit, or `frame_too_large`) | Yes (No for `frame_too_large`) | Router, server, client |
| `unavailable` | No instance, connection lost, circuit open, or cluster store down | Yes (No for `instance_unknown`, `no_matching_scopes`) | Router, client, server |
| `protocol_error` | Frame or schema violated this protocol | No | any |
| `internal` | Unexpected server failure or server output validation bug | No | server |

### Structured `details` and reasons

`details` carries structured keys: `source` (`client` | `router` | `server`), `reason`, `instance_id`, `attempts` (added by client retry policy when `> 1` attempt occurred), `stage` (`e2e_handshake` when a non-crypto error interrupts an E2E handshake), `violations` (`[{path, code, message}]`), and `max_ttl_seconds` (on `ttl_too_long`).

| `details.reason` | Code | Source | Retryable | Trigger & recovery |
| --- | --- | --- | --- | --- |
| `no_instances` | `unavailable` | `router` | Yes | No instance registered for `service`; retry with backoff |
| `instance_lost` | `unavailable` | `router` | Yes | Serving instance disconnected mid-call (`instance_id` set); retry on another instance |
| `overloaded` | `resource_exhausted` | `router` / `server` | Yes | `max_inflight`, `--max-calls-per-connection`, `--max-routes`, `--max-tunnels`, `--max-tokens`, or `--http-max-inflight` reached |
| `circuit_open` | `unavailable` | `router` | Yes | Every serving instance excluded by circuit breaker; retry after cooldown |
| `balance_disabled` | `unavailable` | `router` | Yes | Multiple instances registered for a `balance: disabled` method |
| `cancelled` | `cancelled` | `router` | Yes | Primary caller of a joined idempotent call cancelled or disconnected |
| `instance_unknown` | `unavailable` | `router` / `server` | No | Targeted `instance_id` is not registered for `service` (or hidden/absent on `Registry/describe_instance`) |
| `no_matching_scopes` | `unavailable` | `router` | No | `TunnelService/open` with `intersect_scopes: true` found no requested service/method registered by `instance_id` |
| `instance_draining` | `unavailable` | `router` | Yes | Targeted `instance_id` is draining |
| `instance_required` | `invalid_argument` | `router` / `server` | No | Called a `targeted: true` service without `instance_id` |
| `instance_offline` | `unavailable` | `router` | Yes | Tunnel target disconnected, remote cluster link down, or lost cluster node within `--cluster-offline-grace` |
| `node_lost` | `unavailable` | `router` | Yes | Forwarded call lost its cluster node or `/cluster/v1/link` |
| `instance_id_held` | `unavailable` (close `4503`) | `router` | Yes | `instance_id` held by local draining peer or another cluster node (placed in `message` by `closeError`) |
| `cluster_store_unavailable` | `unavailable` (RPC / `4503` / `503`) | `router` | Yes | Cluster store (`etcd`) unreachable for writes or past `--cluster-store-grace` |
| `router_draining` | `unavailable` | `router` | Yes | Router is draining; call never reached an instance, safe to retry elsewhere |
| `router_shutdown` | `unavailable` | `router` | Yes | Router shut down before in-flight call finished |
| `tunnel_rejected` | `permission_denied` | `router` | No | `TunnelService/open` refused by instance (`e2e_key_mismatch`, `e2e_required`, or app policy) or missing `tunnels` capability |
| `tunnel_scope` | `permission_denied` | `router` | No | Call on a tunnel connection targeted outside its scopes (`instance_id` = tunnel target) |
| `tunnel_e2e_required` | `permission_denied` | `router` | No | Unsealed `call.open` or HTTP `/v1/call` on an E2E tunnel |
| `e2e_peer_required` | `permission_denied` | `server` | No | Service requires `require_e2e_peer` (`IK` / `IKpsk2`), but call arrived via plain/NK/direct/account path |
| `e2e_handshake_failed` | `unauthenticated` | `server` / `client` | No | Bad key, unverifiable Noise message, rejected peer, or failed pairing `confirm` |
| `pairing_unknown` | `unauthenticated` | `server` | No | Unknown, expired, or already-used `pairing_id` during `IKpsk2` handshake |
| `e2e_session_unknown` | `unauthenticated` | `server` | No | Unknown or unconfirmed pending E2E session; client drops that socket, re-handshakes, retries unary once |
| `e2e_frame_rejected` | `unauthenticated` | `server` / `client` | No | Tampered, replayed, out-of-window, moved, or unexpectedly clear content frame |
| `tunnel_revoked` | `unauthenticated` | `router` | No | Router closed tunnel with `4401` `tunnel_revoked`; request new tunnel from issuer |
| `tunnel_closed` | `unauthenticated` | `router` | No | Router closed tunnel with `4401` `tunnel_closed` (instance changed or re-offer refused) |
| `key_changed` | `unauthenticated` | `router` | No | Instance rotated its X25519 key (`4401` `key_changed`); re-pin and request new tunnel |
| `token_revoked` | `unauthenticated` | `router` | No | Router closed connection with `4401` `token_revoked` (or HTTP `401`) |
| `token_expired` | `invalid_argument` | `router` | No | `renew_token` target is expired, revoked, unknown, or another issuer's; issue a new token |
| `ttl_invalid` | `invalid_argument` | `router` | No | `ttl_seconds < 1` on `issue_token` / `renew_token` |
| `ttl_too_long` | `invalid_argument` | `router` | No | `ttl_seconds` exceeds `--token-max-ttl` (`details.max_ttl_seconds` gives the cap) |
| `credential_source` | `unavailable` | `client` | Yes | Credential source callback failed or returned empty |
| `idempotency_key_on_duplex` | `invalid_argument` | `router` / `server` | No | `duplex` call carried `idempotency_key` |
| `flow_control_violation` | `protocol_error` | `router` / peer | No | Producer sent `stream.item` without credit |
| `frame_too_large` | `resource_exhausted` | `client` / `server` | No | Outgoing frame exceeded `max_frame_size` (or `16 MiB` OkHttp cap on JVM) |
| `idle` | `deadline_exceeded` | `client` / `server` | No | Stream consumer's `idle_timeout_ms` elapsed |
| `reserved_metadata` | `invalid_argument` | `client` / `server` | No | Caller metadata or server trailer used reserved `meshcall-` prefix |
| `missing_metadata` | `invalid_argument` | `server` | No | Required DI metadata key absent (`violations` set) |
| `invalid_metadata` | `invalid_argument` | `client` / `server` | No | Empty metadata key or DI metadata value failed parsing |
| `request` / `input_item` | `invalid_argument` | `server` | No | Request payload or client stream item failed contract schema (`violations` set) |
| `invalid_response` / `invalid_output_item` | `internal` (`server`) / `protocol_error` (`client`) | `server` / `client` | No | Response or server stream item failed contract schema (server bug or client version skew) |
| `policy_violation` | `permission_denied` | `router` | No | Connection closed with `1008` (unauthorized role, registration, or frame) |
| `duplex_over_http` | `method_not_found` (`405`) | `router` | No | Attempted a `duplex` method over HTTP `/v1/call` |
| `http_method` | `invalid_argument` (`400`) | `router` | No | Non-`POST` request to `/v1/call/*` (`Allow: POST`) |
| `http_path` | `invalid_argument` (`400`) / `method_not_found` (`404`) | `router` | No | Malformed `/v1/call/{service}/{method}` or unknown `/v1/*` path |
| `http_content_type` | `invalid_argument` (`415`) | `router` | No | HTTP `client_stream` missing `Content-Type: application/x-ndjson` |
| `http_body` | `invalid_argument` (`400`) | `router` | No | Invalid JSON/NDJSON or body/line exceeding `--max-frame-size` |
| `http_header` | `invalid_argument` (`400`) | `router` | No | Invalid `MeshCall-Timeout-Ms`, `MeshCall-Idle-Timeout-Ms`, `Idempotency-Key`, or timeout `> --http-max-timeout` |
| `store_unavailable` | (`TunnelHost/closed`) | `router` | — | Notice sent to instance when cluster store write fails after tunnel offer acceptance |

### WebSocket close codes and reconnect rules

| Close code / HTTP status | Mapped client error | `details.reason` populated? | Reconnect rule |
| --- | --- | --- | --- |
| `4401` / HTTP `401` | `unauthenticated` (non-retryable) | **Only** if close reason is in the `4401` allowlist: `tunnel_revoked`, `tunnel_closed`, `key_changed`, `token_revoked` | Client & instance stop (unless using a [credential source](#credential-sources)) |
| `4403` / HTTP `403` | `permission_denied` (non-retryable) | No (in `message`) | Client stops |
| `4429` / HTTP `429` | `resource_exhausted` (retryable) | No (in `message`) | Reconnects with backoff |
| `4503` / HTTP `503` | `unavailable` (retryable) | No (close reason such as `instance_id_held` or `cluster_store_unavailable` stays in `message`) | Reconnects with backoff |
| `1008` | `permission_denied` (non-retryable) | `policy_violation` (Router reason in `message`) | Client stops; **service instance retries** registration (conflicts may clear) |
| `1001`, `1009`, or network loss | `unavailable` (retryable) | No | Reconnects with backoff |

When every configured Router refuses a service instance's credentials (`401` / `4401`, without a credential source), `run` / `serve` exits with that `unauthenticated` error so a supervisor can restart it with new credentials.
<!-- /mc:block -->

<!-- mc:block id="proto.validation" -->
## Validation failures and optional/nullable semantics

A server validates the request payload, every input stream item, the response payload, and every output stream item against its contract:

- **Request or input item invalid**: Returns `invalid_argument`, `source: "server"`, `reason: "request"` or `"input_item"`, fixed envelope `message` (`"Invalid request"` / `"Invalid input stream item"`), and `details.violations`: a list of `{path, code, message}` where `path` is a dotted path (`"profile.tags.0"`, `""` for root) and `code` is a short validator keyword (`type`, `missing`, `int_parsing`, …).
- **Response or output item invalid**: Returns `internal`, `source: "server"`, `reason: "invalid_response"` or `"invalid_output_item"`. Because this is a server bug, violations are logged locally and never sent over the wire.
- **Client-side validation**: Clients holding the contract (all generated clients and Python Pydantic clients) validate incoming responses and output items. A failure reports local `protocol_error` (`source: "client"`, `reason: "invalid_response"` or `"invalid_output_item"`, with `violations`), indicating contract version skew that retries cannot fix.
- **No-value-leak invariant**: No field of a validation error may echo the rejected input value. Runtimes expose typed error subclasses per code (`InvalidArgumentError`, `DeadlineExceededError`, …) so callers never match raw code strings.

### Optional vs. nullable fields

Across languages, optional fields (absent from JSON Schema `required`) and nullable fields have distinct wire semantics:

| Field category | Wire expectation | Current cross-runtime server behavior |
| --- | --- | --- |
| **Optional non-nullable** (not in `required`, schema forbids `null`) | Clients **must omit** unset keys rather than sending `null` | **Cross-runtime caveat**: TypeScript servers (`meshcall` / `meshcall/web`) strip `null` via `normalizeNullOptionals` (treating it as unset and applying defaults); **Python (Pydantic) and Go (JSON Schema validator) currently reject `null`** with `invalid_argument` |
| **Required nullable** (in `required`, schema allows `null`) | Always sent on the wire (`null` when null) | Preserved as `null` by all server runtimes |
| **Required non-nullable** (in `required`, schema forbids `null`) | Must be present and non-null | Rejected with `invalid_argument` when absent or `null` |

To stay compatible with every server runtime, clients should always omit unset optional non-nullable fields instead of serializing them as `null`.
<!-- /mc:block -->

<!-- mc:block id="proto.http" -->
## HTTP calls

A Router accepts plain HTTP requests on the same listener, translating each request into virtual-client logical frames so permissions, balancing, deadlines, circuit breakers, deduplication, and targeting behave identically to WebSocket callers. HTTP supports **`unary` and `server_stream` fully, `client_stream` with NDJSON backpressure, and no `duplex` calls**.

Routing by path: `/healthz` and `/readyz` serve health checks; paths starting with `/v1/` without `Upgrade: websocket` use the HTTP v1 mapping (stable under `/v1/`); all other paths are WebSocket upgrades. The Router's HTTP server enforces `ReadHeaderTimeout: 5s`, `MaxHeaderBytes: 16 KiB`, and `IdleTimeout: 120s`.

### Requests

`POST /v1/call/{service}/{method}`:

| Header | Mapped frame field / rule |
| --- | --- |
| `Authorization` | `Basic …`, `Bearer mk_…`, `Bearer mt_…`, or `Bearer mtun_…`; omitted means `anonymous` |
| `MeshCall-Timeout-Ms` | `timeout_ms` (positive integer; must not exceed `--http-max-timeout`) |
| `MeshCall-Idle-Timeout-Ms` | `idle_timeout_ms` (positive integer) |
| `Idempotency-Key` | `idempotency_key` (`<= 128` bytes) |
| `MeshCall-Instance` | `instance_id` (targeted call) |
| `MeshCall-Meta-<key>` | One `metadata` entry with `<key>` lower-cased |

When `MeshCall-Timeout-Ms` is omitted, `unary` and `client_stream` calls receive `--http-default-timeout` (default `30s`, capped by `--http-max-timeout`), while `server_stream` calls receive no default timeout so long-lived streams can run indefinitely.

Body format by call shape:

- **`unary` / `server_stream`**: JSON request payload (empty body = `{}`). `Content-Type` is not checked (`curl -d` sends form type).
- **`client_stream`**: Requires `Content-Type: application/x-ndjson` (otherwise `415`, `invalid_argument`, `http_content_type`). Line 1 is the request payload; each subsequent non-empty line is one input item. The Router reads the next line only when the instance grants credit, propagating backpressure over TCP instead of buffering in Router memory; body reads are bounded by `--idle-timeout`.
- **`duplex`**: Refused with `405` (`method_not_found`, `duplex_over_http`).
- **Client disconnect**: Closing the HTTP request sends `call.cancel` to the instance.

HTTP request admission and validation failures return `{"error": {...}}` with `source: "router"`: wrong HTTP verb on `/v1/call/*` → `400` (`Allow: POST`, `http_method`); malformed `/v1/call/*` path → `400` (`http_path`); unknown `/v1/*` path → `404` (`method_not_found`, `http_path`); invalid JSON/NDJSON or body/line exceeding `--max-frame-size` → `400` (`http_body`); invalid header or timeout above `--http-max-timeout` → `400` (`http_header`); Router shutting down → `503` (`unavailable`); concurrent HTTP calls exceeding `--http-max-inflight` (default `10000`) → `429` + `Retry-After: 1` (`resource_exhausted`, `overloaded`).

### Responses

- **`unary` and `client_stream`**: `200`, `Content-Type: application/json`, compact JSON result payload. Every server trailer is emitted as a `MeshCall-Trailer-<key>` response header (**trailers are emitted on error responses as well**).
- **`server_stream`**: `200`, `Content-Type: application/x-ndjson`, `X-Accel-Buffering: no`. The Router grants `128` initial items of server credit and replenishes `64` items every `64` flushed items. Each line is a typed JSON envelope:

```text
{"item": {...}}
{"item": {...}}
{"end": {"trailers": {"key": "value"}}}
```

An error after the first item replaces the `end` line with `{"error": {...}, "trailers": {...}}`. Every complete stream ends with exactly one `end` or `error` line (a body ending without one was truncated). Errors before the first item use the ordinary HTTP status code, JSON error envelope, and `MeshCall-Trailer-<key>` headers:

| Error code | HTTP status |
| --- | --- |
| `invalid_argument` | `400` (`415` for `http_content_type`) |
| `unauthenticated` | `401` |
| `permission_denied` | `403` |
| `method_not_found` | `404` (`405` for `duplex_over_http`) |
| `resource_exhausted` | `429` |
| `cancelled` | `499` |
| `internal`, `protocol_error`, application codes | `500` |
| `unavailable` | `503` |
| `deadline_exceeded` | `504` |

### Discovery and health

- `GET /v1/services` → `meshcall.router.v1.Registry/list`; `GET /v1/services/{service}` → `meshcall.router.v1.Registry/describe`; `GET /v1/openapi.json` → OpenAPI 3.1 document generated from registered contracts. All three require Registry call permission and filter to the caller's permitted view (on a tunnel: the tunnel's view).
- `GET /healthz` (`200`, `{"status":"ok"}`) and `GET /readyz` (`200`, `{"status":"ready"}`, or `503` `{"status":"stopping"}` while draining) require no credentials, reveal no services, and send `Cache-Control: no-store`. In cluster mode, `/readyz` returns `{"status":"ready","cluster_store":"up"|"unavailable"}` with HTTP `200` even during a store outage so load balancers do not sever healthy live connections.

### Browsers and CORS

- Cross-origin HTTP calls and WebSocket upgrades are allowed only for origins listed in `--http-cors-origin` (exact match or `*`). Unlisted preflight `OPTIONS` requests receive `403`; allowed preflights receive `204` with `Access-Control-Allow-Methods: GET, POST`, `Access-Control-Allow-Headers: Authorization, *`, `Access-Control-Max-Age: 600`, `Access-Control-Expose-Headers: *`, and `Vary: Origin`.
- Cookies are never honored; credentials are always explicit (`Authorization` header or `hello.authorization`).
- The TypeScript `meshcall/web` entry has zero Node dependencies and supports:
  - `ws(s)://` clients (all four call shapes, tunnels, and E2E),
  - `http(s)://` clients over `fetch` (unary, server streams, client streams),
  - **`WebMeshCallServer`** for mounting and serving MeshCall services directly inside a browser runtime.

### Deployment

Reverse proxies in front of the Router must disable request buffering for `client_stream` streaming (`proxy_request_buffering off` in nginx) and disable response buffering for `server_stream` streaming (`proxy_buffering off` in nginx, or honor the Router's `X-Accel-Buffering: no` header).
<!-- /mc:block -->

<!-- mc:block id="proto.cluster-link" -->
## Cluster inter-node link

Router cluster nodes discover peers and instance directories through the cluster store (`etcd`) and forward cross-node RPC frames over dedicated WebSocket links at `/cluster/v1/link` on each node's private `--cluster-listen` address (`ws://`, or `wss://` when cluster TLS/mTLS is configured).

### Deterministic dialer and 4-frame HMAC-SHA256 handshake

Each pair of nodes maintains one link: the node with the lexicographically **smaller `NodeID`** actively dials (exponential backoff from `50ms` to `2s`), and the larger node accepts. A newly authenticated link for the same peer replaces any older link (ending in-flight calls on the old link with retryable `unavailable`, `node_lost`).

Within a `5s` handshake timeout, both nodes mutually authenticate using the shared cluster key (`>= 16` bytes):

1. **Dialer → Acceptor**: `node.hello` `{kind, protocol: "meshcall/1", cluster, node_id, nonce}` (`nonce` = 16 random bytes hex).
2. **Acceptor → Dialer**: `node.hello.ack` `{kind, node_id, nonce, proof}`, where `proof` is hex `HMAC-SHA256(key, "meshcall-node-link\0acceptor\0<cluster>\0<dialerID>\0<acceptorID>\0<dialerNonce>\0<acceptorNonce>\0")`.
3. **Dialer → Acceptor**: `node.auth` `{kind, proof}` computed identically with role `"dialer"`.
4. **Acceptor → Dialer**: `node.ready` `{kind}`.

Binding both node IDs, both fresh nonces, the cluster name, and the role prevents replay and reflection attacks. Handshake failures close the link with `1008`.

### Framing, forwarding, and cluster timing windows

- **Frame slack and keepalive**: Link read/write limits are `MaxFrameSize + 64 KiB` (`linkFrameSlack`) so ingress nodes can attach inter-node fields without overflowing `MaxFrameSize`. Both ends send `ping` every **`5s`** and drop the link after **`15s`** of silence.
- **Forwarding fields**: Ingress nodes attach `cluster_scope` (the caller's deduplication scope `t:<tunnel_id>` or `p:<principal>`) and `cluster_target` (for untargeted calls routed to a specific remote instance so `instance_id` remains absent for the service peer). Both fields are stripped on external client ingress and before delivery to local instances.
- **Dedup-owner rendezvous and loopback rewrite**: Untargeted unsealed keyed unary calls are forwarded to the connected cluster node maximizing `sha256(nodeID + "\0" + dedupKey)[:8]`. If that dedup owner `O` routes the call back to an instance hosted on the original ingress node `I` (`I → O → I`, sharing the same link), `O` rewrites the outbound wire `call_id` to `meshcall-hop-<24-hex>` and restores the original `call_id` on replies.
- **Deadline slack**: Ingress adds **`+1s`** (`clusterDeadlineSlack`) to its own backstop timer when forwarding directly to a home node, and **`+2s`** when forwarding to a remote dedup owner, ensuring the home node's deadline fires first and cancels the instance.
- **Cluster timing windows**:
  - **Lease TTL** (`--cluster-lease-ttl`, default `10s`, renewed every `LeaseTTL / 3`): bounds how long a crashed node's `nodes/` and `instances/` directory entries stay live in `etcd`.
  - **Offline grace** (`--cluster-offline-grace`, default `60s`): tombstones instances of a lost node so targeted calls receive retryable `unavailable` (`instance_offline`) instead of `instance_unknown` while instances reconnect to surviving nodes.
  - **Store outage grace** (`--cluster-store-grace`, default `5m`): cached temporary tokens and tunnels continue authenticating new connections while `etcd` is unreachable; past the window, new token/tunnel connections fail with HTTP `503` / `4503` (`cluster_store_unavailable`).
- **Link loss**: Dropping `/cluster/v1/link` immediately aborts every route crossing it — callers receive retryable `unavailable` (`node_lost`, with `instance_id` when known), and instances receive `call.cancel` (`reason: "node_lost"`).
<!-- /mc:block -->
