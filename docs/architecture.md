<!-- mc:block id="arch.layers-diagram" -->
# Implementation architecture

**English** | [简体中文](zh-CN/architecture.md)

## Layers

```text
Full-stack service definitions (no networking dependency):
  Python / Pydantic (@service) ----- contract export ----+
  TypeScript / Zod (@service) ------ contract export ----+--> portable contract (.meshcall.json)
  Go (ServiceMeta / NewService) ---- WriteContract ------+       |
                                                                 +--> python     (uv package / module)
                                                                 +--> typescript (Yarn package / single .ts)
                                                                 +--> go         (Go client file)
                                                                 +--> swift      (Swift 6 client file)
                                                                 +--> kotlin     (Kotlin + Java *Async file)
                                                                 +--> arkts      (HarmonyOS ArkTS file)

Seven runtimes over the shared logical-frame protocol (meshcall/1):
  Full-stack:   Python (meshcall-py: InlineLoop default; isolate_handlers=True -> WorkerLoop thread)
                TypeScript Node (meshcall: MeshCallServer / MeshCallClient)
                TypeScript Web  (meshcall/web: WebSocketTransport / HttpTransport + WebMeshCallServer)
                Go              (meshcall-go: goroutine per call)
  Client-only:  Swift           (meshcall-swift: actor ClientCore)
                JVM             (meshcall-jvm: Kotlin coroutines + Java *Async, OkHttp WebSocket)
                ArkTS           (meshcall-arkts: strict ArkTS Stage HAR, @kit.NetworkKit + @kit.CryptoArchitectureKit)
        |
        v
Logical-frame connection, bidirectional item credit, and per-call FIFO fair scheduler
        |
        +---- Direct WebSocket (point-to-point, no Router)
        +---- Router WebSocket (ws(s)://, unix://, pipe://) ---- Go meshcall-router (Registry / Auth / Tunnels / Endpoints)
        +---- Router HTTP v1   (http(s)://) -------------------- POST /v1/{service}/{method} (JSON & NDJSON)
```

- **Contract layer decoupled from networking**: Unary is the default call shape. Decorators and builders declare both shape and semantics — Python `@query` / `@mutates` / `@stream`, TypeScript `@query` / `@mutates` / `@stream`, and Go `ServiceMeta` struct tags (`name:"..."`) with `WithMethodOptions` or `HandleUnary` / `HandleServerStream` / `HandleClientStream` — carrying `read_only`, `idempotent`, `destructive`, `description`, and `deprecated` into the portable `.meshcall.json` contract.
- **Parameters are the request**: Business parameters are packed into one request JSON Schema for validation and transport; a model-typed parameter is simply one field of that schema. A client stream's inbound iterator comes last, after every ordinary business parameter. Service names are normalized to carry exactly one version segment (e.g., `chat` → `chat.v0`).
- **Dependency injection stripped from contracts**: Parameters named `logger` / typed `RpcLogger`, `ctx` / `context` / typed `RpcContext` (Go `*Context`), `@dependency` / `dependency()` / Go `Dependency(...)`, and `meta("key")` / Go `Meta[T]` are resolved per call on the server and omitted from generated clients.
- **Logical frames decoupled from transport**: Runtime cores operate exclusively on logical frames (`meshcall/1`) without knowing whether a connection is Direct or routed through `meshcall-router`. Transport drivers own connection setup, role handshakes, TCP and local endpoints (`unix_path=` / `pipe=` in Python, `unixPath` / `pipe` in TypeScript, `unix:///path` / `pipe://NAME` in Go), HTTP v1 mapping, and server registration.
- **Duplex is a restricted last resort**: Bidirectional streaming must be opted in with an explicit non-empty `reason` — Python `@mutates(reason=…)` with `DuplexChannel[In, Out]`, TypeScript `@mutates({ reason, streamInput, streamOutput })` with `DuplexChannel<In, Out>`, or Go `HandleDuplex` with `*Channel[In, Out]` (or reflected `*DuplexChannel[In, Out]`). The handler iterates input and sends output over the channel, returns no value, and the call is never retried, deduplicated, or reachable over HTTP; see [Duplex calls](protocol.md#duplex-calls).
<!-- /mc:block -->

<!-- mc:block id="arch.four-layer-api" -->
## The 4-layer API and 7-runtime capability matrix

MeshCall organizes every runtime into four layers with strict separation of concerns:

| Layer | Role | Python (`meshcall-py`) | TS Node (`meshcall`) | TS Web (`meshcall/web`) | Go (`meshcall-go`) | Swift (`meshcall-swift`) | JVM (`meshcall-jvm`) | ArkTS (`meshcall-arkts`) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| **Layer 1** | Service & contract definition + low-level wire primitives | `@service`, `@query`, `@mutates`, `@stream`, `@dependency`, `meta` (`RpcServer`, `ClientBase`) | `@service`, `@query`, `@mutates`, `@stream`, `dependency`, `meta` (`MeshCallServer`, `MeshCallClient`) | `@service`, `@query`, `@mutates`, `@stream`, `dependency`, `meta` (`WebMeshCallServer`, `WebSocketTransport`, `HttpTransport`) | `ServiceMeta`, `NewService`, `Handle*`, `Dependency`, `Meta[T]` (`Server`, `Client`) | Client wire core (`ClientCore`, `MeshCallRPC`) | Client wire core (`MeshCallClient`, `MeshCallRpc`) | Client wire core (`ClientCore`, `MeshCallRpc`) |
| **Layer 2** | Endpoint topology & local Router subprocess | `Router`, `LocalRouter` | `Router`, `LocalRouter` | `Router` (no `LocalRouter`) | `NewRouter`, `NewLocalRouter`, `StartLocalRouter` | `Router` (no `LocalRouter`) | `Router` (no `LocalRouter`) | `Router` (no `LocalRouter`) |
| **Layer 3** | Peer runtime (shared connection, built-in services, mounting & lifecycle) | `Mesh` (`mount`, `run`, `serve`, `drain`, `registry`, `auth`, `tunnels`) | `Mesh` (`mount`, `serve`, `startServing`, `drain`, `registry`, `auth`, `tunnels`) | `Mesh` (`mount`, `serve`, `startServing`, `drain`, `registry`, `auth`, `tunnels`) | `Mesh` (`Mount`, `Run`, `Serve`, `StartServing`, `Drain`, `Registry()`, `Auth()`, `Tunnels()`) | `Mesh` (`connect`, `checkConnection`, `close`, `auth`, `tunnels`) | `Mesh` (`connect`, `checkConnection`, `close`, `registry`, `auth`, `tunnels`) | `Mesh` (`connect`, `checkConnection`, `close`, `registry`, `auth`, `tunnels`) |
| **Layer 4** | Generated typed service clients | `<Service>Client(mesh)` | `new <Service>Client(mesh)` | `new <Service>Client(mesh)` | `New<Service>Client(mesh)` | `<Service>Client(mesh)` | `<Service>Client(mesh)` | `new <Service>Client(mesh)` |

### Layer responsibilities

1. **Layer 1 (Services & Wire Primitives)**: Services declare contracts without importing networking or transport state. Low-level wire primitives sit beneath `Mesh` for direct peer-to-peer tests and custom drivers.
2. **Layer 2 (`Router` and `LocalRouter`)**:
   - `Router` is a pure endpoint descriptor performing zero I/O. With no arguments (in Python, TS Node, and Go), it resolves `MESHCALL_ROUTER_URL` (default `ws://127.0.0.1:8765`). It accepts one or more URLs (`ws(s)://`, `http(s)://`, `unix://`, `pipe://`), or OS-local options (`unix_path` / `unixPath` / `WithUnixSocket`, `pipe` / `WithPipe`).
   - `LocalRouter` explicitly manages a local `meshcall-router` OS subprocess (`async with LocalRouter(port=0) as router:` in Python, `await using router = await LocalRouter.start({ port: 0 })` in TS Node, `StartLocalRouter(ctx, WithPort(0))` in Go), exposing `.url`, `.http_url` (`httpUrl` / `HTTPURL()`), `.bound_port` (`boundPort` / `BoundPort()`), `.pid` (`PID()`), and `.is_running` (`isRunning` / `IsRunning()`). Neither `Router` nor `Mesh` ever spawns a background Router implicitly.
3. **Layer 3 (`Mesh`)**:
   - **Automatic transport selection**: `Mesh` inspects the `Router` URL scheme and selects WebSocket (`ws(s)://`, `unix://`, `pipe://`) or HTTP v1 (`http(s)://`) automatically.
   - **Multiplexed clients & built-in Router services**: Any number of generated clients share one `Mesh` connection. Built-in services are exposed on `Mesh`:
     - `.registry`: `list()`, `describe(service)` (`meshcall.router.v1.Registry`; omitted in Swift).
     - `.auth`: all 5 methods of `meshcall.router.v1.AuthService` — `whoami`, `issue_token` / `issueToken` / `IssueToken`, `revoke_token` / `revokeToken` / `RevokeToken`, `renew_token` / `renewToken` / `RenewToken`, and `list_tokens` / `listTokens` / `ListTokens`. **Caveat**: Swift and ArkTS expose `auth.whoami()` only; JVM built-in clients are Kotlin `suspend` functions only (no Java `*Async` wrappers).
     - `.tunnels`: `open`, `revoke`, `list` (`meshcall.router.v1.TunnelService`).
   - **Service mounting & lifecycle**: `mesh.mount(*services, ...)` / `mesh.Mount(...)` attaches services to a WebSocket `Mesh`. `mesh.run()` / `mesh.Run()` blocks until `SIGINT` / `SIGTERM` and drains in-flight calls; `mesh.serve()` / `mesh.startServing()` / `mesh.StartServing(ctx)` starts serving asynchronously and drains on exit; `mesh.drain()` / `mesh.Drain(ctx)` drains explicitly.
4. **Layer 4 (Generated Typed Clients & Constructor-Bound Targeting)**:
   - Generated clients wrap a `Mesh` and expose business parameters cleanly. Per-call control options (`timeout` / `timeoutMs`, `idle_timeout`, `metadata`, `idempotency_key` / `idempotencyKey`, `instance`) stay out of business parameter lists and are attached via `with_options` / `withOptions` / `WithOptions` (or optional trailing options arguments in TypeScript, Go, Swift, and Kotlin).
   - **Constructor-bound targeted clients across all 6 targets**: A `targeted: true` service binds its target instance once in the generated client constructor, so the compiler enforces the target and no per-call option can override it:
     - Python: `ActorClient(mesh, instance="a")`
     - TypeScript: `new ActorClient(mesh, "a")`
     - Go: `NewActorClient(mesh, "a")`
     - Swift: `ActorClient(mesh, instance: "a")`
     - Kotlin: `ActorClient(mesh, "a")`
     - ArkTS: `new ActorClient(mesh, "a")`

### 7-runtime feature matrix

Every cell reflects verified source behavior across all seven runtimes; cross-runtime differences and sharp edges are stated explicitly:

| Capability | Python (`meshcall-py`) | TS Node (`meshcall`) | TS Web (`meshcall/web`) | Go (`meshcall-go`) | Swift (`meshcall-swift`) | JVM (`meshcall-jvm`) | ArkTS (`meshcall-arkts`) |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **Minimum runtime** | Python `>=3.11` | Node `>=20` (ESM; `await using` needs Node `24+`) | Modern browser / Edge (`WebSocket` + `fetch`) | Go `1.26.0` | Swift `6.0` (iOS `16+` / macOS `13+`) | JVM `11` / Android `minSdk 24` / Kotlin `2.1+` | HarmonyOS `5.0.0(12)`+ (Stage ArkTS) |
| **Role** | Client + Server + `LocalRouter` | Client + Server + `LocalRouter` | Client + Server (`WebMeshCallServer`) | Client + Server + `LocalRouter` | Client only | Client only (Kotlin + Java `*Async`) | Client only |
| **Transports & frame cap** | `ws(s)` / `http(s)` / `unix` / `pipe` / Direct (`64 MiB` default) | `ws(s)` / `http(s)` / `unix` / `pipe` / Direct (`64 MiB` default) | `ws(s)` (Client + Server) / `http(s)` (Client) (`64 MiB` default) | `ws(s)` / `http(s)` / `unix` / `pipe` / Direct (`64 MiB` default) | `ws(s)` only (`64 MiB` default) | `ws(s)` only (**outbound cap `16 MiB`** via OkHttp `OKHTTP_MAX_MESSAGE`, despite `64 MiB` default `maxFrameSize`) | `ws(s)` only (`64 MiB` default via `@kit.NetworkKit`) |
| **Cluster `Endpoints/list` discovery** | Client + Server | Client + Server | **`WebMeshCallServer` only** (`WebSocketTransport` client does not discover edges) | Client + Server | Client | Client | Client |
| **Dynamic `CredentialSource`** | WS + HTTP + Server | WS + HTTP + Server | WS + HTTP + Server | WS + HTTP + Server | Static credentials only | Static credentials only | WS client (`CredentialSource`) |
| **Built-in Router clients** | `registry`, `auth` (all 5), `tunnels` | `registry`, `auth` (all 5), `tunnels` | `registry`, `auth` (all 5), `tunnels` | `Registry`, `Auth` (all 5), `Tunnels` | `auth` (**`whoami` only**), `tunnels` (**no `registry`**) | `registry`, `auth` (all 5), `tunnels` (**Kotlin `suspend` only**, no Java `*Async`) | `registry`, `auth` (**`whoami` only**), `tunnels` |
| **Client interceptors** | **WS only** (HTTP silently ignores) | **WS only** (HTTP silently ignores) | **None** (server interceptors on `WebMeshCallServer` only) | **WS only** (HTTP silently ignores) | Supported (`Void` return; `interceptor_skipped_next` guard) | Supported (`ClientInterceptor`) | Supported (`ClientInterceptor`; `interceptor_skipped_next` guard) |
| **OpenTelemetry** | `meshcall[otel]` | `meshcall/otel` | None | None built-in | None | None | None |
| **Dependency injection (DI)** | Full (`@dependency`, `meta`, exit stack) | Full (`dependency`, `meta`, `DependencyScope`) | Full (`dependency`, `meta`, `DependencyScope`) | Full (`WithDependencies`, `Dependency`, `Meta[T]`) | N/A | N/A | N/A |
| **`meta()` key lookup** | Case-insensitive (non-reserved) | **Case-sensitive** (exact match) | **Case-sensitive** (exact match) | Case-insensitive (non-reserved) | N/A | N/A | N/A |
| **Optional non-nullable field given `null`** | **Rejected** (Pydantic) | **Treated as omitted** (`normalizeNullOptionals`) | **Treated as omitted** (`normalizeNullOptionals`) | **Rejected** (schema validator) | N/A | N/A | N/A |
| **Default `drain_timeout`** | `30s` | `30s` | `30s` | **`10s`** (`WithDrainTimeout`) | N/A | N/A | N/A |

See [Optional vs. nullable fields](protocol.md#optional-vs-nullable-fields), [Cluster endpoint discovery](protocol.md#cluster-endpoint-discovery), and [Credential sources](protocol.md#credential-sources) for wire-level rules.
<!-- /mc:block -->

<!-- mc:block id="arch.di-and-binding" -->
## Dependency injection and request binding

### Per-call DI compilation and `DependencyScope`

Dependency injection is compiled once at service definition time (including nested providers and cycle detection) and resolved fresh for each call:

- **Python**: `@service` compiles a `DependencyPlan` per provider, supporting `@dependency` functions, default-argument injection (`user: str = current_user`), and `Annotated[T, dependency(provider)]`. Sync and async generator providers enter through an exit stack so cleanup code after `yield` (or in `finally`) runs when the call ends — on success, error, or cancellation (for example, commit-on-success / rollback-on-failure transactions in [`best-practice/src/best_practice/service.py`](../best-practice/src/best_practice/service.py)).
- **TypeScript (Node & Web)**: `dependency(provider, { inject })` and `meta("key", options)` are validated for cycles at registration time and resolved inside a per-call `DependencyScope`.
- **Go**: `WithDependencies(...)` registers `Dependency(...)` providers and `Meta[T]` extractors keyed by Go type `T` (taking header key and `MetaOption`s). Reflected handler parameters whose types appear in the registry are injected automatically; optional provider cleanup functions run in LIFO order when the call scope closes.

Per-call scope invariants:

1. **At most once per call**: Each provider executes at most once within a call scope and caches its value, so multiple parameters depending on the same provider share one instance.
2. **Metadata-first resolution**: `meta()` / `Meta[T]` headers are resolved **before** any regular dependency provider executes, so missing or malformed headers fail fast before acquiring database connections or transactions:
   - Python and TypeScript fail with `invalid_argument` (`source: "server"`), `reason: "missing_metadata"` or `reason: "invalid_metadata"`, and redacted `details.violations`.
   - Go fails with `invalid_argument` (`source: "server"`), `reason: "metadata"`, and `details.header`.
3. **Case-sensitivity difference**: Python and Go perform case-insensitive lookups for non-reserved metadata keys while requiring exact lowercase matches for reserved `meshcall-*` keys (preventing caller-sent `MESHCALL-*` spoofing). **TypeScript `meta()` performs exact case-sensitive lookups on `context.metadata[key]`** — always match the exact casing callers send (lowercase recommended). See [Dependency-injected metadata errors and cross-runtime lookup](protocol.md#dependency-injected-metadata-errors-and-cross-runtime-lookup).
4. **Contract stripping**: All injected parameters are stripped from the exported request schema so generated clients expose only business parameters.

### Request binding modes and 1:1 generated signatures

Every method contract stores one request JSON Schema. TypeScript method decorators choose among three binding modes, and Python and Go derive the equivalent schema from their handler signatures:

| Binding mode | TypeScript declaration | Handler receives | Equivalent in Python / Go |
| --- | --- | --- | --- |
| `request_object` | Explicit `request: Schema` (default) | One parsed request object | Multi-field request model |
| `positional` | `input: { a: z.string(), b: z.int() }` (or `input: {}`) | `a, b` positionally in declared order | Non-injected parameters in signature order |
| `single_schema` | `input: SomeSchema` | One value of `SomeSchema` without unpacking | Single model-typed parameter stays whole |

In Go reflected services, exported method parameters after `ctx` and after removing registered dependency types form the request schema, with pointers and `omitempty` struct fields marked optional. The code generator (`meshcall generate`) reads the schema's property order and parameter names and mirrors them 1:1 across all six targets (`python`, `typescript`, `go`, `swift`, `kotlin`, `arkts`). Client-stream methods append the inbound stream iterable last; per-call options (`with_options` / trailing options) never pollute business parameter lists.
<!-- /mc:block -->

<!-- mc:block id="arch.execution-loops" -->
## Execution models and access logging

### Execution models across all 7 runtimes

- **Python (`meshcall-py`)**:
  - **Default inline execution (`InlineLoop`)**: `RpcServer` runs handlers on the same event loop that called `await server.start()`, `mesh.serve()`, or `mesh.run()` — the loop that also owns WebSocket frame I/O, call state, deadlines, cancellation, item credit, and terminal-frame arbitration. Handlers can therefore share application async clients, pools, and locks (`asyncpg`, `redis.asyncio`, `httpx`, another `Mesh`) bound to that loop. Never block this loop synchronously; offload blocking work with `asyncio.to_thread`.
  - **Opt-in worker isolation (`WorkerLoop`)**: `RpcServer(isolate_handlers=True)`, `mesh.serve(isolate_handlers=True)`, or `mesh.run(isolate_handlers=True)` runs Pydantic request validation, handlers, response validation, and stream iteration on a persistent worker event loop in a dedicated background thread, bridged via thread-safe futures. A synchronously blocking handler can stall other worker tasks, but it cannot block the RPC loop from enforcing deadlines, keepalive pings, or serving other connections. Trade-off: async resources bound to the application loop must not be used from isolated handlers.
- **TypeScript Node (`meshcall`)**: `MeshCallServer` and `MeshCallClient` run on Node's single-threaded event loop (handlers must stay non-blocking). Direct and Router connections share the same session, credit, fair scheduler, and Ajv/Zod schema validation stack across TCP (`ws(s)://`), local sockets (`unixPath` / `pipe`), and HTTP v1 (`http(s)://`). `mesh.mount()` immediately throws `TypeError` if the `Router` uses `http(s)://` or a tunnel credential.
- **TypeScript Web (`meshcall/web`)**: Browser- and Edge-safe bundle providing `WebSocketTransport` (`ws(s)://` client supporting all 4 call shapes, tunnels, and E2E), `HttpTransport` (`http(s)://` `fetch` client for unary, server-stream, and client-stream), and `WebMeshCallServer` (mounting and serving `@service` classes from a browser tab over `ws(s)://`). Key behavioral differences from Node `meshcall`:
  - `mesh.mount()` records services locally without rejecting `http(s)://`; calling `mesh.startServing()` or `mesh.serve()` on an `http(s)://` or tunnel `Mesh` throws `TypeError`.
  - The `credentials` (username/password) option is forbidden in `meshcall/web` and throws `TypeError` so account passwords stay server-side; pass `{ token }` or `{ tunnel }` instead.
  - No client interceptors (only server interceptors on `WebMeshCallServer`), and `Endpoints/list` cluster discovery runs on `WebMeshCallServer` only.
- **Go (`meshcall-go`)**: Each incoming call runs in its own goroutine with a `*meshcall.Context` embedding a `context.Context` cancelled on timeout, `call.cancel`, or connection drop. Endpoints accept `ws(s)://`, `http(s)://`, `unix:///path`, and `pipe://NAME`.
- **Swift (`meshcall-swift`)**: A Swift 6 `actor ClientCore` serializes connection state, active call tables, item credit, keepalive timers, E2E sessions, and reconnect scheduling under strict `Sendable` isolation over `URLSessionWebSocketTask`.
- **JVM (`meshcall-jvm`)**: Built on Kotlin coroutines structured concurrency over a shared OkHttp WebSocket transport, paired with `CompletableFuture`-returning `*Async` wrappers for Java callers.
- **ArkTS (`meshcall-arkts`)**: Strict-ArkTS single-threaded event-loop `ClientCore` with serial async E2E seal chaining over `@kit.NetworkKit` WebSocket and native `@kit.CryptoArchitectureKit` cryptography.

All seven runtimes connect to the same Go `meshcall-router`; `LocalRouter` launches it as a child process in Python, TypeScript Node, and Go. See [Router architecture and operations](router.md).

### Single-arbitration-point access logging

Access logging is owned by the RPC loop and emitted at the **single terminal-frame arbitration point**, after the final status is committed:

- Every call — including streams where cancellation races with normal completion — produces **exactly one** access log entry carrying `service.method`, `status`, `duration_ms`, and `call_id`.
- Log levels by outcome:
  - `INFO` (or the configured access log level): successful calls.
  - `WARNING`: caller-side failures (`invalid_argument`, `cancelled`, `permission_denied`, `unauthenticated`, `method_not_found`, etc.).
  - `ERROR`: server/protocol faults (`internal`, `protocol_error`).
- Unknown methods and duplicate `call_id` frames are logged at the `call.open` rejection point because no active call object is created.
<!-- /mc:block -->

<!-- mc:block id="arch.flow-and-ownership" -->
## Call ownership, flow control, and lifecycle

### Call ID ownership and routing

- The client generates a globally unique UUID `call_id` for every call.
- A Direct server indexes active calls per connection.
- The Router maintains a global route table pinning each `call_id` to its client connection and one selected service instance. Each route increments that instance's `inflight` counter on open and releases it **exactly once** on a terminal frame (`call.result`, `call.error`, `call.cancel`) or disconnect.
- The Router forwards stream payloads without decoding application bodies; `sticky` load balancing is the only policy that inspects a declared request field.

### Bidirectional item credit and Router enforcement

Client-to-server (`client`) and server-to-client (`server`) directions maintain independent item credit:

1. Each receiving side grants an initial window of **16 items** and sends a `stream.window` (+1 credit) as application code consumes each item.
2. A producer waits when its credit reaches `0`; an input pump may hold at most **1 prefetched item** to detect iterator exhaustion without requesting another credit.
3. **Router saturation protection**: The Router tracks per-call credit as it forwards `stream.window` and `stream.item` frames. If a producer overruns granted credit, the Router fails that call immediately with `protocol_error` (`reason: "flow_control_violation"`) rather than buffering unbounded frames.
4. Because streams are credit-bounded per call, Router per-connection outboxes are bounded by **bytes alone** (`--outbox-size`, default `256 MiB`, charging `512 B` per queued frame overhead) rather than an arbitrary frame count. See [Stream directions and flow control](protocol.md#stream-directions-and-flow-control).

### Per-call FIFO fair round-robin scheduler

Every connection outbox uses a **per-call FIFO queue scheduled round-robin across `call_id`**:

- Priority control frames (`call.cancel`, `stream.window`, `ping` / `pong`) jump ahead of other calls **only when they sit at the head of their own call's queue**.
- A priority frame **never overtakes an earlier queued frame of the same call** (for example, `call.cancel` or `stream.window` never overtakes a queued `call.open` for that call).
- Non-priority data frames rotate round-robin by `call_id`, preventing one high-throughput stream from starving concurrent calls on the same connection. See [Outbox scheduling and write timeout](protocol.md#outbox-scheduling-and-write-timeout).

### Server lifecycle and graceful drain

1. **State transitions (`IDLE` → `STARTING` → `RUNNING`)**: `RpcServer.start()` freezes service registration and acquires a generation-tagged exclusive Driver binding. Any startup failure rolls the server back to `IDLE` and releases the binding.
2. **Generation safety**: `stop()` closes the Driver before releasing the binding so a stale background task from an earlier generation cannot send frames over a newly acquired connection.
3. **Graceful `drain()`**: `mesh.drain()` / `mesh.Drain(ctx)` or `stop(drain=True)` / `close({ drain: true })` sends `server.drain` to the Router (or stops accepting Direct calls), waits up to `drain_timeout` (**`30s`** default in Python, TS Node, and TS Web; **`10s`** default in Go `WithDrainTimeout`) for in-flight calls to finish cleanly without failing them, and then closes the connection.
4. **Signal handling**: `mesh.run()` / `mesh.Run()` wraps serving with `SIGINT` / `SIGTERM` handlers that invoke the same drain path before process exit.
<!-- /mc:block -->

<!-- mc:block id="arch.failure-security-boundaries" -->
## Failure, timeout, and security boundaries

### Structured errors and typed subclasses

- Uncaught handler exceptions become sanitized `internal` errors; full stack traces stay in server logs only.
- Client runtimes map every standard protocol error code to a typed subclass (`InvalidArgumentError`, `MethodNotFoundError`, `UnauthenticatedError`, `PermissionDeniedError`, `DeadlineExceededError`, `CallCancelledError`, `UnavailableError`, `ResourceExhaustedError`, `ProtocolError`, `InternalError`) via `MeshCallError.from_code` / `fromCode` (or `MeshCallException` subclasses in JVM / `MeshCallError` in Swift). Unknown application codes remain the base error type, and `error.source` / `error.reason` read the corresponding `details` keys. See [Errors and close codes](protocol.md#errors-and-close-codes).
- **Frame error attribution & size caps**: A malformed frame carrying a non-empty `call_id` and `kind` from a client fails only that call with `protocol_error`; unattributable or server-side malformed frames close the connection. Oversize frames fail the sending call with `resource_exhausted` (note JVM's `16 MiB` OkHttp outbound limit).

### Bidirectional contract validation across all 6 runtimes

- **Server inbound**: Request or client-stream item validation failure returns `invalid_argument` (`source: "server"`, `details.violations` with field `path`, `code`, `message`, **never echoing the rejected value**).
- **Server outbound**: A response or server-stream item violating the server's own contract returns `internal` (`reason: "invalid_response"` or `reason: "invalid_output_item"`), with violation details logged server-side only.
- **Client inbound**: Clients validate responses and stream items against their own types/schemas and fail locally with `protocol_error` (`source: "client"`, `reason: "invalid_response"` or `reason: "invalid_output_item"`):
  - **Python**: Pydantic model validation.
  - **TypeScript (Node & Web)**: Ajv / Zod-compiled JSON Schema validation (`responseSchema` / `itemSchema` passed by generated clients).
  - **Go**: `json.Unmarshal` and schema/type validation.
  - **Swift**: `Codable` decoding.
  - **JVM**: `kotlinx.serialization` decoding.

### Three-layer deadlines, idle timeout, and keepalive

- **Three-layer relative deadlines**: Deadlines travel as relative `timeout_ms` (requiring no wall-clock sync). Each hop enforces its own monotonic timer in order: Server (`timeout_ms`) → Router (`timeout_ms + 500ms`) → Client (`timeout_ms + max(1s, 10%)`, failing locally with `details.source = "client"`). See [Timeouts](protocol.md#timeouts).
- **Stream idle timeout (`idle_timeout_ms`)**: Enforced by the **consuming side only** — the client cancels with `call.cancel` when server items stall; the server terminates with `call.error` (`deadline_exceeded`, `source: "server"`, `reason: "idle"`) when client items stall (servers never send `call.cancel`, which causes the Router to close with `1008`).
- **Keepalive & mobile foreground probing**: Connecting peers send protocol `ping` every **`15s`** and drop the connection if `pong` is missing after **`10s`**; accepting peers drop connections silent for **`45s`**. Mobile runtimes (Swift and JVM) additionally expose `checkConnection(timeout)` (default **`3s`**, plus Java `checkConnectionAsync`) to probe suspended sockets immediately on app foregrounding. See [Liveness](protocol.md#liveness).

### Capacity, circuit breaking, retry, reconnect, and cluster failover

- **Capacity & circuit breaker**: `max_inflight` caps concurrent calls per instance; the server rejects excess calls with `resource_exhausted` (`reason: "overloaded"`) and the Router routes around full instances. The Router's per-instance circuit breaker trips after `5` consecutive `internal`, `unavailable`, or Router-deadline failures, excluding the instance for `10s` before admitting one half-open probe call.
- **Built-in `RetryPolicy`**: Runs outermost in the client interceptor chain. Defaults: **`3` attempts**, **`100ms` → `2s`** exponential backoff (`2x`, `±20%` jitter), retrying only `unavailable` and `resource_exhausted` when `retryable: true` and either the method is `idempotent` in the contract or the call carries an `idempotency_key`. All attempts share the call's timeout, and the final error reports `details.attempts`. Streams and duplex calls are never retried. See [Idempotency keys and retries](protocol.md#idempotency-keys-and-retries).
- **`ReconnectPolicy`**: Defaults: **`100ms` → `30s`** (`2x`, `±20%` jitter, unlimited attempts). Connection loss immediately fails active local calls (calls are never replayed automatically). Clients reconnect lazily on the next call bounded by that call's timeout; Router-mode servers re-register in the background while remaining `RUNNING` (and keep one registration per configured Router).
- **Cluster `Endpoints/list` failover**: Peers periodically call `meshcall.router.v1.Endpoints/list` (refresh interval clamped to **`>= 1s`**, default `60s`, no upper cap). On failover, candidate URLs are tried in strict order: **other discovered edge URLs first → non-current static configured URLs → current failing URL last**. Runtimes never downgrade a `wss://` deployment to plaintext `ws://` from discovered URLs. (In `meshcall/web`, only `WebMeshCallServer` runs endpoint discovery; `WebSocketTransport` clients do not.)

### `CredentialSource`, tunnels, and E2E encryption

- **`CredentialSource` refresh-once semantics** (Python, TS Node, TS Web, Go; Swift and JVM accept static credentials only):
  - Invoked on every dial, reconnect, and HTTP request.
  - On auth refusal (`4401`, HTTP `401`, or `unauthenticated`), the runtime invokes the source **once more** to obtain a refreshed credential and retries the handshake/request once.
  - Returning the wrong credential kind (e.g., a tunnel token `mtun_` from a token source, or mismatched `mtun_e2e.` vs `e2e_key`) raises a non-retryable `CredentialSourceError`.
  - A transient source exception or empty return raises retryable `unavailable` (`source: "client"`, `reason: "credential_source"`).
- **Tunnels (`meshcall.router.v1.TunnelHost`) & E2E Noise sealing**:
  - Instances opt services into tunnels via `TunnelHost` consent offers and receive Router-verified tunnel identity in `ctx.tunnel` (Go `ctx.Tunnel`).
  - Sealed tunnels run Noise handshakes end-to-end between client and instance so the Router only forwards ciphertext: `Noise_NK_25519_AESGCM_SHA256` (`NK`, pinned server `e2e_key`), `Noise_IK_25519_AESGCM_SHA256` (`IK`, mutual client authentication), and `Noise_IKpsk2_25519_AESGCM_SHA256` (`IKpsk2`, one-time PSK pairing).
  - Sessions enforce a **`1024`-entry** replay window (advanced only after AEAD verification) and expose the authenticated peer in `ctx.e2e` (Go `ctx.E2E`).
  - If an instance restarts and loses session state, it replies `unauthenticated` (`reason: "e2e_session_unknown"`): the client closes only that connection/session, re-handshakes, and performs a **single automatic retry for unary calls** (streaming calls fail immediately).
  - Pairing failures are split explicitly: unknown, spent, or expired `pairing_id` returns `unauthenticated` (`reason: "pairing_unknown"`), distinct from cryptographic or wrong-PSK failure (`reason: "e2e_handshake_failed"`). See [Tunnels](protocol.md#tunnels) and [End-to-end encryption](protocol.md#end-to-end-encryption).
<!-- /mc:block -->

<!-- mc:block id="arch.contract-warnings" -->
## Contract warnings and strict mode

MeshCall separates contract diagnostics into two tiers:

1. **Hard errors (`ContractError` / thrown `Error` at import or definition time)**: invalid service name shape, untyped parameters, declared-vs-inferred shape mismatch, combining `read_only` with `destructive`, or violating duplex rules (must declare a non-empty `reason`, return no value, and set neither `idempotent` nor `read_only`).
2. **Advisory warnings (`W001`, `W002`, `W003`, `W005`, `W006`)**: each finding has a stable code, an actionable `hint`, and an explicit way to silence it. (`W004` is intentionally unassigned and unused.)

| Code | Finding | Fix or explicit silence |
| --- | --- | --- |
| `W001` | Service or method has no description (Python docstring / Go `Describe`/`Doc`) | Add a description, or silence explicitly with `description=""` / `Describe("")` / `Doc("")` |
| `W002` | Mutating-looking method name (`create_*`, `update_*`, `delete_*`, `send_*`, …) with no semantics annotation | Use `@mutates` / `@query`, or set any of `idempotent`, `read_only`, `destructive` |
| `W003` | Contradictory annotation vs. name (`read_only` on a mutating name, or `destructive` on a reading name) | Rename the method or fix the annotation |
| `W005` | `deprecated` set without naming a replacement | Pass replacement text, e.g. `deprecated="use v2"` (or `deprecated="no replacement"`) |
| `W006` | `sticky` load balancing configured on a `targeted` service (ignored by Router) | Remove `sticky` or remove `targeted` |

### Where warnings surface

- **TypeScript (compile time)**: `description` is a required property on `@service`, `@query`, `@mutates`, and `@stream` option types (`""` declares none intentionally), so missing descriptions fail at compile time rather than emitting `W001`.
- **Python (import time)**: `@service` emits `warnings.warn(MeshCallWarning)` for every finding; `pytest` collects them, and `python -W error::meshcall.MeshCallWarning` makes them fatal.
- **All three full-stack runtimes (server start)**: One summarized log line is emitted when starting a server (in Go, inside `NewServer`).
- **Strict mode**: Setting `MESHCALL_STRICT=1` (also `true` / `yes` / `on`) in Python, TypeScript, or Go — or passing `mesh.mount(svc, strict=True)` (Python), `mesh.mount(svc, { strict: true })` (TypeScript), or `mesh.Mount(svc, meshcall.WithStrict(true))` (Go) — turns every non-ignored warning into an error.
- **Project-wide ignore**: Set `MESHCALL_IGNORE_WARNINGS=W001,W002` to suppress specific warning codes.
- **Pure lint APIs (side-effect-free)**: Call `lint_contract(contract)` in Python, `lintService(definition)` in TypeScript, or `meshcall.LintService(service)` in Go to inspect warnings programmatically in tests or custom CI scripts.
<!-- /mc:block -->

<!-- mc:block id="arch.interceptors-otel" -->
## Interceptors and observability

### Onion-model interceptors

Interceptors wrap the **entire call lifecycle** (not individual stream items), with the first interceptor in the list running outermost:

- **Server interceptors**:
  - Registration: `mesh.mount(svc, interceptors=[...])` (Python), `mesh.mount(svc, { interceptors })` (TypeScript Node and `meshcall/web` `WebMeshCallServer`), `mesh.Mount(svc, meshcall.WithServerInterceptors(...))` (Go).
  - Execution: Runs after request validation on the same loop/goroutine as the handler. In Python the signature is `(ctx, request, call_next)` where `call_next()` takes **zero arguments** (`await call_next()`). `call_next()` resolves only after the full call — including every streamed item — completes. Raising/returning a `MeshCallError` short-circuits the call; `ctx.set_trailer()` / `ctx.SetTrailer()` attaches trailers; `ctx.metadata` carries incoming headers. Access logging stays outside the interceptor chain because the authoritative status is finalized when the terminal frame is written.
- **Client interceptors**:
  - Registration: `Mesh(router, interceptors=[...])` (Python), `new Mesh(router, { interceptors })` (TypeScript Node), `meshcall.NewMesh(router, meshcall.WithClientInterceptors(...))` (Go), `Mesh(router, ..., interceptors: [...])` (Swift), `MeshOptions(interceptors = listOf(...))` (JVM).
  - Execution: `RetryPolicy` runs outermost above user interceptors. Each interceptor receives call `info` (service, method, shape, mutable options such as timeouts and metadata) and `call_next` / `next`. For unary and client-stream calls, `info.trailers` is populated after `call_next` returns; server streams and duplex channels expose `.trailers` once iteration finishes.
  - **Swift `Void` interceptor guard**: Swift's `ClientInterceptor` returns `Void` (`@Sendable (ClientCallInfo, ClientCallNext) async throws -> Void`) and mutates `info` around `try await next(info)`. If an interceptor returns normally without invoking `next` and without throwing, Swift fails the call with `internal` (`source: "client"`, `reason: "interceptor_skipped_next"`).
- **HTTP and browser non-interception caveat**:
  - HTTP transports (`http(s)://`) in **Python, TypeScript Node, and Go currently ignore client interceptors silently** — client interceptors execute on WebSocket transports (`ws(s)://`, `unix://`, `pipe://`, Direct) only.
  - **`meshcall/web` has no client interceptors**; it supports server interceptors on `WebMeshCallServer` only.

### OpenTelemetry and Router Prometheus metrics

- **OpenTelemetry (Python & TypeScript Node only)**:
  - Python: install `meshcall[otel]` and attach `meshcall.otel.client_interceptor()` / `meshcall.otel.server_interceptor()`.
  - TypeScript Node: import `otelClientInterceptor()` / `otelServerInterceptor()` from `meshcall/otel` (`@opentelemetry/api` is an optional peer dependency; Node requires an active context manager registered by the OpenTelemetry Node SDK).
  - Trace propagation: W3C `traceparent` and `tracestate` travel in standard call metadata, continuing traces across languages and through the Router (which forwards metadata untouched and carries zero OpenTelemetry dependency).
  - Telemetry schema: Spans are named `service/method` with attributes `rpc.system = "meshcall"`, `rpc.service`, `rpc.method`, and `rpc.meshcall.error_code`; metrics record `meshcall.calls` and `meshcall.call.duration` labeled by service, method, code, and side. A server span spans the full call; a client span covers unary and client-stream calls completely and only the stream-open phase of server streams.
  - **Other runtimes**: Go, `meshcall/web`, Swift, and JVM have **no built-in OpenTelemetry package**; propagate `traceparent` / `tracestate` in a custom interceptor if needed (bearing in mind the HTTP and `meshcall/web` client-interceptor caveats above).
- **Router Prometheus metrics**: The Router exposes Prometheus metrics on a dedicated listener (`--metrics-listen 127.0.0.1:9464`), never on the public RPC port; see [Prometheus metrics](router.md#prometheus-metrics).
<!-- /mc:block -->

<!-- mc:block id="arch.conformance" -->
## Conformance suite and cross-language interop

MeshCall verifies runtime parity through two executable conformance tracks plus cross-language generated-client tests:

1. **Server conformance ([`meshcall-router/conformance/FIXTURE.md`](../meshcall-router/conformance/FIXTURE.md))**:
   - Starts a real in-process Go Router, spawns a runtime's server fixture (`meshcall-py/conformance/fixture.py`, `meshcall-ts/conformance/fixture.ts`, or `meshcall-go/conformance/fixture`), and drives scripted raw-frame scenarios: registration shape, unary round trips, error pass-through, bidirectional item credit (including 1-item prefetch at exhaustion), server-side `timeout_ms` and `idle_timeout_ms`, cancellation propagation, metadata and trailers, keepalive within the Router idle window, re-registration after Router restart, graceful drain, tunnels, and E2E sealing.
   - Run with `meshcall-conformance --fixture "<fixture command>"` over both TCP and OS-local transports (`--transport tcp` and `--transport local`). `scripts/check.sh conformance` runs all three fixtures over both transports (and runs in CI).
2. **Client conformance ([`meshcall-router/conformance/CLIENTS.md`](../meshcall-router/conformance/CLIENTS.md))**:
   - Tests client-only runtimes (`meshcall-swift`, `meshcall-jvm`, `meshcall-arkts`, and any runtime registered in `ClientRuntimes`) against a shared test harness started via `meshcall-conformance env --fixture "<fixture command>"` (using the Go fixture by default, backed by a Router and a controllable TCP proxy supporting stdin commands `restart_router`, `pause_router`, `resume_router`, `restart_fixture`, `stop_fixture`, `start_fixture`, and `stop`).
   - Defines **42 `ClientScenarios`** in `meshcall-router/conformance/clients.go` covering unary, validation, retries, targeted calls, streaming credit, cancellation, deadlines, liveness, reconnects, cluster endpoint discovery, tunnels, and E2E `NK`/`IK`/`IKpsk2` pairing and recovery.
   - Each runtime marks its tests with `// conformance-scenario: <id>`; `TestClientRuntimesCoverEveryScenario` runs in `go test ./conformance` (and CI) and fails whenever any registered runtime misses a scenario or references an unknown ID. See [Adding a client runtime](client-runtimes.md).
3. **Cross-language generated-client interop (`meshcall-py/tests/test_multilang_interop.py`)**:
   - Activated by `MESHCALL_RUN_INTEROP=1` (and `scripts/check.sh`), exercising code-generated Python, TypeScript, and Go clients against live servers and `meshcall-router` across languages.
<!-- /mc:block -->
