<!-- mc:block id="clientrt.overview" -->
# Adding a client-only runtime

**English** | [简体中文](zh-CN/client-runtimes.md)

A **client-only runtime** lets applications written in another language *call* services on a MeshCall mesh without implementing service hosting, server registration, or `LocalRouter` management. It is the right shape for mobile, desktop, and embedded clients (iOS, macOS, Android, HarmonyOS, JVM desktop) that connect to an existing `Router` over `ws://` or `wss://`.

MeshCall already ships **three complete client-only reference runtimes** in this repository. Use them alongside [`docs/protocol.md`](protocol.md) and [`meshcall-ts/src/client.ts`](../meshcall-ts/src/client.ts) when building another:

| Dimension | `meshcall-swift/` (Apple platforms) | `meshcall-jvm/` (JVM & Android) | `meshcall-arkts/` (HarmonyOS ArkTS) |
| --- | --- | --- | --- |
| **Target platforms & toolchain** | Swift `6.0`, iOS `16+` / macOS `13+` (`Package.swift`) | JVM `11` bytecode (built on JDK `17`), Kotlin `2.1+`, Java callers (`*Async`), Android `minSdk 24` | HarmonyOS `5.0.0(12)`+ Stage HAR (`ohpm` / `hvigorw`), headless Node + strict TS test harness |
| **WebSocket & concurrency** | `URLSessionWebSocketTask`, single-actor core (`ClientCore.swift`), `async`/`await` + `AsyncSequence` | OkHttp `WebSocket` (shared `OkHttpClient` pool), Kotlin coroutines (`suspend` / `Flow`) + Java `CompletableFuture` / `StreamObserver` | `@kit.NetworkKit` `WebSocket`, single-threaded event-loop `ClientCore.ets` with pull streams (`ServerStream.next()`) |
| **E2E cryptography** | Apple `CryptoKit` (X25519 + AES-256-GCM + SHA-256) | BouncyCastle pure-Java X25519 (Android API 24+ compatible) + JCA AES-256-GCM / SHA-256 / HMAC | Native `@kit.CryptoArchitectureKit` (X25519 + AES-256-GCM + SHA-256 / HMAC + empty-plaintext GHASH fallback) |
| **Codegen target** | `--language swift` (`internal/codegen/swift.go`) | `--language kotlin` (`internal/codegen/kotlin.go`, includes Java `*Async` wrappers) | `--language arkts` (`internal/codegen/arkts.go`, strict-ArkTS `JsonCodec<T>` models) |
| **Conformance registration** | `conformance/clients_swift.go` (`meshcall-swift/Tests`) | `conformance/clients_jvm.go` (`meshcall-jvm/meshcall/src/test`) | `conformance/clients_arkts.go` (`meshcall-arkts/tests`, 42/42 scenarios, 0 skipped) |

Adding a new client-only runtime requires **four deliverables**:

1. **The runtime package**: implements the client half of `meshcall/1` (transport, 4 call shapes, flow control, deadlines, retries, reconnect, cluster endpoint discovery, interceptors, built-in Router clients, tunnels, and E2E Noise handshakes).
2. **A single-file codegen target**: registered in `meshcall-router/internal/codegen/` so `meshcall generate --language <name>` produces typed models and a client class, pinned by golden files.
3. **Client conformance registration and tests**: registered in `meshcall-router/conformance/clients_<runtime>.go`, covering all **42 `ClientScenarios`** against `meshcall-conformance env`.
4. **Repository and CI wiring**: `scripts/check.sh`, `.github/workflows/ci.yml`, `scripts/regenerate.sh`, docs, `skills/meshcall/SKILL.md`, `AGENTS.md`, and `docs/blocks.config.json`.
<!-- /mc:block -->

<!-- mc:block id="clientrt.runtime-contract" -->
## 1. Client runtime contract

Every client-only runtime implements the client half of the [MeshCall logical protocol (`meshcall/1`)](protocol.md). Follow the exact defaults, failure contracts, and recovery semantics below so every language behaves identically on the wire.

### Transport, authentication, and close codes

- **WebSocket framing**: Open one subprotocol-free `ws://` or `wss://` WebSocket per active Router endpoint, carrying UTF-8 JSON text frames (`protocol: "meshcall/1"`, `role: "client"`, random `peer_id`). Client-only runtimes do not need `http(s)://`, `unix://`, or `pipe://`.
- **Credentials (`Bearer` / `Basic`)**: Send `Authorization: Bearer <token>` or `Authorization: Basic <base64>` via `hello.authorization` (see [Credentials in `hello` and refusal codes](protocol.md#credentials-in-hello-and-refusal-codes)). Platforms whose WebSocket API cannot attach custom HTTP upgrade headers (such as `URLSessionWebSocketTask` in `meshcall-swift` and browsers) **must** use `hello.authorization`; transports that support upgrade headers (such as OkHttp in `meshcall-jvm`) may send the HTTP `Authorization` header instead, as the Router accepts either.
- **Close codes and upgrade refusals**: Map WebSocket close codes and HTTP upgrade failures consistently (references: `meshcall-swift/Sources/MeshCall/Errors.swift`, `meshcall-jvm/meshcall/src/main/kotlin/io/github/t4wefan/meshcall/Errors.kt`; SSOT: [WebSocket close codes and reconnect rules](protocol.md#websocket-close-codes-and-reconnect-rules)):

| Close code / HTTP status | Protocol `code` | `details.source` / `details.reason` | `retryable` | Reconnect & caching behavior |
| --- | --- | --- | --- | --- |
| `4401` / HTTP `401` | `unauthenticated` | `source: "router"`; populate `details.reason` **only** if the close reason is in the allowlist `{` `tunnel_revoked`, `tunnel_closed`, `key_changed`, `token_revoked` `}` | `false` | Without a credential source, cache the refusal so later calls fail immediately without reconnecting |
| `4403` / HTTP `403` | `permission_denied` | `source: "router"` | `false` | Do not reconnect |
| `1008` | `permission_denied` | `source: "router"`, `reason: "policy_violation"` | `false` | Do not reconnect |
| `4429` / HTTP `429` | `resource_exhausted` | `source: "router"` | `true` | Back off and reconnect on next call |
| `4503` / HTTP `503` | `unavailable` | `source: "router"` | `true` | Back off and reconnect on next call |
| `1001` or plain socket loss | `unavailable` | — (client-synthesized connection loss) | `true` | Fail in-flight calls; reconnect lazily on next call |

- **Frame size (`max_frame_size`)**: Default is **`64 MiB`** (`67108864` bytes). Check UTF-8 byte length **before** sending: an oversized outbound frame fails only its own call with non-retryable `resource_exhausted` (`source: "client"`, `reason: "frame_too_large"`) and keeps the socket open. An oversized inbound frame closes the socket with WebSocket close code `1009`.
- **Cross-runtime caveat (`meshcall-jvm`)**: OkHttp aborts the WebSocket if its outgoing queue exceeds `16 MiB` (`16777216` bytes), so `meshcall-jvm` caps outbound frames at `min(maxFrameSize, 16 MiB)` and fails larger frames locally with `frame_too_large`.

### Call shapes, flow control, and outbox scheduling

- **Four call shapes**: Support `unary`, `server_stream`, `client_stream`, and `duplex` (see [Stream directions and flow control](protocol.md#stream-directions-and-flow-control)).
- **Item credit (`16`) and sequence numbers**: Open streams with **`16`** initial item credits. Emit `stream.window` only when the *consumer* removes an item — never on socket arrival — so backpressure propagates end to end. Number `stream.item` frames sequentially `0..N` per direction; reject non-positive credits or out-of-order sequences with `protocol_error`.
- **Outbox scheduling**: Send control frames (`ping`, `pong`, `stream.window`, `call.cancel`, `stream.end`) ahead of data frames, and schedule per-call queues round-robin by `call_id` (FIFO within each call) so one large stream cannot starve concurrent calls. A control frame for a call whose `call.open` is still queued **must not** overtake `call.open` (cancelling an unopened call drops both locally). On E2E connections, serialize call frames strictly in queue order (`ordered: true` in `FrameWriter.swift`) so sealed counters never drift past the replay window.
- **Half-close, cancellation, and trailers**: Send `stream.end` to half-close the caller's input direction (`client_stream` / `duplex`), send `call.cancel` on caller cancellation or early stream exit (keeping the connection healthy), and expose response `trailers` carried on terminal `call.result` / `call.error` frames.
- **No idempotency key on `duplex`**: Prevent `idempotency_key` on `duplex` calls either at compile time (as `meshcall-swift` does with `DuplexCallOptions`) or reject it with `invalid_argument` (`idempotency_key_on_duplex`).

### Deadlines, retries, reconnect, and liveness

| Mechanism | Required defaults & bounds | Behavior & recovery |
| --- | --- | --- |
| **Call deadline** | `timeout_ms` optional (positive); `deadline_grace = max(1s, 10%)`; `handshake_timeout = 10s` | Budget covers connecting, handshake, and RPC execution. Wait `timeout + deadline_grace` locally before failing with `deadline_exceeded` (`source: "client"`). See [Timeouts](protocol.md#timeouts). |
| **Stream idle timeout** | `idle_timeout_ms` optional (positive) | Enforced on the caller for output stream items; fires `deadline_exceeded` (`source: "client"`, `reason: "idle"`). |
| **`RetryPolicy`** | `enabled = true`, `max_attempts = 3`, `initial_delay = 100ms`, `max_delay = 2s`, `multiplier = 2x`, `jitter = ±20%`, `retry_codes = {unavailable, resource_exhausted}` | **Unary calls only** (never streams). Retries only when `retryable == true`, code is in `retry_codes`, and the method is `idempotent` or carries `idempotency_key` (`1..128` UTF-8 bytes). Attempts share `timeout_ms`; if `attempts > 1`, attach `details.attempts`. See [Idempotency keys and retries](protocol.md#idempotency-keys-and-retries). |
| **`ReconnectPolicy`** | `enabled = true`, `initial_delay = 100ms`, `max_delay = 30s`, `multiplier = 2x`, `jitter = ±20%`, `max_attempts = nil` (unlimited) | In-flight calls fail with retryable `unavailable`; the next call reconnects lazily. Auth refusals (`unauthenticated`, `permission_denied`) abort reconnect immediately. |
| **Keepalive & foreground check** | `ping_interval = 15s` (nullable to disable), `ping_timeout = 10s`, `checkConnection` default timeout `3s` | Answer peer `ping` with `pong`. Expose an explicit `checkConnection` probe (iOS foreground resume / Android `onResume`) that pings immediately and drops a stalled socket instead of waiting for the next tick. Calling `close()` drops the socket and fails in-flight calls with `unavailable` while leaving `Mesh` reusable on the next call. See [Liveness](protocol.md#liveness). |

### Cluster endpoint discovery and failover (`meshcall.router.v1.Endpoints/list`)

After `hello.ack`, query `meshcall.router.v1.Endpoints/list` in clear (never sealed, even on E2E tunnels) and schedule periodic refreshes (references: `meshcall-swift/Sources/MeshCall/Endpoints.swift`, `meshcall-jvm/meshcall/src/main/kotlin/io/github/t4wefan/meshcall/Endpoints.kt`; SSOT: [Cluster endpoint discovery](protocol.md#cluster-endpoint-discovery)):

- **Refresh interval**: Read `refresh_after_seconds` from the response; clamp valid positive values to **`>= 1s` with no upper cap**, defaulting to **`60s`** when absent or non-positive.
- **Filtering**: Keep only valid `ws://` / `wss://` URLs with non-empty hosts. Exclude the currently active URL and any entry matching the answering node (the first entry's `node`). **Never downgrade `wss://` to `ws://`**: if the active URL is `wss://`, discard discovered `ws://` entries.
- **Failover candidate order**: On reconnect after a loss, deduplicate and try URLs in strict order: **discovered alternate edges first → other statically configured URLs (starting from `cursor`) → the just-failed active URL last**.

### Client interceptors

- **Onion execution order**: The first configured interceptor is outermost; `RetryPolicy` wraps the entire interceptor chain so interceptors observe every individual attempt.
- **Mutable call context**: Pass a `ClientCallInfo` carrying `service`, `method`, call shape, mutable `options` (for injecting metadata or adjusting timeouts before calling `next`), and `trailers` populated after `next` returns for `unary` and `client_stream` calls (streams expose trailers directly).
- **Reference nuances**: `meshcall-swift` uses a `Void`-returning `ClientInterceptor` and throws `internal` (`source: "client"`, `reason: "interceptor_skipped_next"`) if an interceptor returns without invoking `next` or throwing; `meshcall-jvm` provides a Kotlin `suspend` `ClientInterceptor` (Kotlin-only) returning `Any?`.

### Credential sources (`auth.credential_source`)

A credential source is an optional callback invoked before each connect/reconnect attempt to fetch a fresh Bearer token or tunnel credential (SSOT: [Credential sources](protocol.md#credential-sources)):

- **Source failure vs. mismatch**: If the callback fails or returns an empty string, fail that attempt with retryable `unavailable` (`source: "client"`, `reason: "credential_source"`). If it returns the wrong credential kind (for example, a plain `mtun_` credential when `e2e_key` is pinned, or a tunnel credential from a token source), fail immediately with `CredentialSourceError` before sending anything.
- **Single retry on `4401`**: On a `4401` refusal, do **not** cache the refusal; query the source again and retry the connection once. If the refreshed credential is also refused, fail the call with `unauthenticated`, and query the source again on the next call.
- **Cross-runtime caveat**: Both `meshcall-swift` and `meshcall-jvm` currently support **static credentials only** and skip `auth.credential_source` in conformance (tracked in `#83`). New client runtimes should design credential callbacks into their connection options from day one.

### Built-in Router clients

Provide thin typed wrappers over the Router's built-in services, normalizing unversioned service names to `.v0`:

- `mesh.auth` → `meshcall.router.v1.AuthService` (`whoami`, plus `issue_token` / `renew_token` / `revoke_token` / `list_tokens` when applicable)
- `mesh.tunnels` → `meshcall.router.v1.TunnelService` (`open`, `revoke`, `list`)
- `mesh.registry` → `meshcall.router.v1.Registry` (`list`, `describe`)
- **Cross-runtime caveat**: `meshcall-swift` exposes `mesh.auth` (`whoami` only — token issuance stays on server-side issuers) and `mesh.tunnels`, without `mesh.registry`; `meshcall-jvm` exposes all three (`mesh.registry`, `mesh.auth` with all 5 methods, and `mesh.tunnels`), currently as Kotlin `suspend` APIs without Java `*Async` wrappers.

### Tunnels and end-to-end encryption (E2E)

Implement tunnel grants (`TunnelGrant`: `router_url`, `credential`, `instance_id`, `tunnel_id`, `e2e_key`) and all three Noise handshake patterns over unary `meshcall.router.v1.TunnelHost/handshake` (SSOT: [End-to-end encryption](protocol.md#end-to-end-encryption), [Client authentication and pairing](protocol.md#client-authentication-and-pairing)):

- **Pre-connect agreement**: `mtun_e2e.` credentials require a 32-byte base64url (no padding) `e2e_key`, and setting `e2e_key` requires an `mtun_e2e.` credential; reject any mismatch locally before connecting. Never accept `e2e_key` from the Router or instance.
- **Three Noise patterns** (all protocol names are `<= 32` bytes and **zero-padded to 32 bytes** in `InitializeSymmetric`; message 1 uses a `10s` timeout):

| Pattern | Client configuration | Msg 1 / Msg 2 | Prologue | Extra handshake rules |
| --- | --- | --- | --- | --- |
| `Noise_NK_25519_AESGCM_SHA256` | `e2e_key` only | `48 B` / `48 B` | `meshcall-e2e/1\|<sha256 hex of credential>` | Unauthenticated client; Router ACLs govern access |
| `Noise_IK_25519_AESGCM_SHA256` | `e2e_key` + `E2EIdentity` (`privateKey`, `instanceID`) | `96 B` / `48 B` | `meshcall-e2e/1\|<sha256 hex of credential>\|<instance_id>` | Authenticates client static X25519 key; **never** falls back to `NK` |
| `Noise_IKpsk2_25519_AESGCM_SHA256` | `e2e_key` + `E2EIdentity` + `E2EPairing` (`id` `1..128` B, 32-byte `psk`) | `96 B` / `48 B` | `meshcall-e2e/1\|<sha256 hex of credential>\|<instance_id>` | Each `e` token runs `MixHash(e.public)` **and** `MixKey(e.public)`. Follow message 2 with `{session, confirm}` (`120s` timeout, sealing exact `"{}"` at client counter `0`, AAD `meshcall-e2e/1\|confirm\|<session>`). Once confirmed, every later handshake (including reconnects) uses `IK` |

- **Handshake error classification**:
  - Unknown, expired, or spent `pairing_id` returns non-retryable `unauthenticated` (`pairing_unknown`) — distinct from `e2e_handshake_failed`.
  - Wrong pinned key, rejected client key, or wrong PSK returns non-retryable `unauthenticated` (`e2e_handshake_failed`).
  - Any routing or transport failure during the handshake (`instance_offline`, `unavailable`, `deadline_exceeded`, `cancelled`, socket drop) **must** preserve its original `code` and `retryable` flag and attach `details.stage = "e2e_handshake"` so retry and reconnect logic recover when the instance returns.
- **Sealed frames, replay window, and session loss**: Seal `call.open`, `stream.item`, `call.result`, and `call.error` with `counter (8 B big-endian) || AES-256-GCM(key, 0x00000000 || counter, plaintext, aad)` where AAD is `meshcall-e2e/1|<kind>|<call_id>|<service>|<method>|<direction>|<sequence>|<e2e_session>`. Enforce a sliding **`1024`-entry replay window** and authenticate the AEAD tag **before** advancing the window. Pass clear Router `call.error` frames through intact, but reject clear business frames in a sealed call with `unauthenticated` (`e2e_frame_rejected`). On `e2e_session_unknown`, drop only that socket/session, re-handshake, and **retry a unary call once** (surface the error on streams).
- **Deterministic test vectors**: Verify your Noise implementation byte-for-byte against `meshcall-router/conformance/testdata/noise_{nk,ik,ikpsk2}_25519_aesgcm_sha256.json` and `meshcall-router/conformance/testdata/e2e_handshakes.json` before running live tests.

### Errors, decoding, and client-side validation

- **Standard error codes**: Expose all 10 protocol codes (`invalid_argument`, `method_not_found`, `unauthenticated`, `permission_denied`, `deadline_exceeded`, `cancelled`, `unavailable`, `resource_exhausted`, `protocol_error`, `internal`) plus arbitrary application codes, along with `retryable` and `details` (`source`, `reason`, `instance_id`, `attempts`, `violations` as `{path, code, message}`).
- **Forward-compatible decoding**: Ignore unknown fields in decoded responses and stream items. When a received payload fails the client's generated schema, raise `protocol_error` (`source: "client"`, `reason: "invalid_response"` or `"invalid_output_item"`) with redacted `details.violations` (never echoing raw values). See [Validation failures and optional/nullable semantics](protocol.md#validation-failures-and-optionalnullable-semantics).
- **Metadata and configuration checks**: Reject empty metadata keys (`invalid_argument`, `source: "client"`, `reason: "invalid_metadata"`) and case-insensitive `meshcall-` keys (`invalid_argument`, `source: "client"`, `reason: "reserved_metadata"`) before sending. Reject invalid static configuration (bad URL schemes, non-positive limits/timeouts, invalid `idempotency_key` byte length, invalid `RetryPolicy` / `ReconnectPolicy`, or mismatched E2E options) synchronously before any I/O using an idiomatic configuration error (`ConfigurationError` in `meshcall-swift`, `IllegalArgumentException` in `meshcall-jvm`).
<!-- /mc:block -->

<!-- mc:block id="clientrt.codegen-target" -->
## 2. Adding a codegen target

All single-file client generators live in `meshcall-router/internal/codegen/` (one file per target: `golang.go`, `swift.go`, `kotlin.go`). Three shared files do the language-neutral heavy lifting so every target agrees on types, nesting, optionality, and parameter order:

- **`targets.go`**: Call `registerTarget(Target{Language, Extension, Golden, FileName, Render})` in `init()`. Registration automatically wires `--language <name>` into `internal/cli/generate.go` (`LookupTarget`, `Languages()`) and into the golden test loop (`Targets()` in `codegen_test.go`) with zero extra CLI edits. `TargetOptions` forwards `--class-name`, `--package-name`, and `--runtime-import`.
- **Single-file output convention (`TargetPath`)**: When `--output` ends with `Target.Extension` (for example `.swift` or `.kt`), the CLI writes directly to that file path; otherwise it writes `Target.FileName(service, opts)` inside the `--output` directory.
- **`clientmodel.go`**: `BuildClientModel(service, naming, clientName)` lowers a `.meshcall.json` service contract into a `ClientModel`:
  - **`ClientModel.Targeted`**: When `true`, the generated client binds `instance` once in its constructor (`boundInstance`) and applies it last on every call so callers cannot forget it or override it per call.
  - **`Types` (`TypeDecl`)**: `DeclStruct` (with `Nested` inline object structs), `DeclEnum` (an **open** set of strings so unknown values from newer servers still decode), and `DeclAlias` (with `AliasNullable`).
  - **`Field`**: Carries wire `Key`, target `Name`, `TypeExpr`, `Optional`, `RequiredNull`, and `Default` / `HasDefault` — preserving the protocol distinction between optional fields (omitted when unset) and required-nullable fields (always serialized as `null` when unset).
  - **`Methods` (`ClientMethod`)**: Carries `Wire` name, `Name`, `Shape`, flattened `Params` (or `WholeRequest` when no parameter list exists yet required fields exist), `RequestArgs`, `Response` / `Input` / `Output` type names, `Idempotent` (`true` only for idempotent `unary` methods), and `Deprecated`.
- **`naming.go`**: Provides `camelCase(value, fallback, upper, initialisms)` and `serviceBaseName(name)`. Each target supplies a `Naming` struct (`TypeName`, `MemberName`, `ReservedParams`, `ReservedTypes`, `ReservedMembers`) plus keyword escaping; clashing names receive a `"Value"` suffix automatically.

### Comparing the two reference client targets (`swift.go` vs. `kotlin.go`)

| Aspect | `swift.go` (`--language swift`) | `kotlin.go` (`--language kotlin`) |
| --- | --- | --- |
| **Extension & golden** | `.swift` / `client.swift`; default `RuntimeImport: "MeshCall"` | `.kt` / `client.kt`; default `PackageName` from `GoPackageName(service)` |
| **Initialisms & escaping** | `ID`, `URL`, `HTTP`, `JSON`, `API`, `IP`, `URI`, `UUID`; backtick escaping (`swiftKeywords`, call-site `swiftLabel`) | `nil` initialisms (`sessionId`, `HttpUrl`); backtick escaping (`kotlinKeywords`) |
| **Structs & `RequiredNull`** | `public struct ...: Codable, Sendable, Hashable`; emits custom `encode(to:)` using `encode` vs. `encodeIfPresent` when any field is `RequiredNull` | `@Serializable public data class` with `@SerialName`; `MeshCallJson` uses `encodeDefaults = false` + `explicitNulls = true`, so `RequiredNull` omits `= null` while optional fields default to `= null` |
| **Open enums (`DeclEnum`)** | `public struct <Name>: RawRepresentable, Codable, Sendable, Hashable, ExpressibleByStringLiteral` with `static let` constants | `public typealias <Name> = String` plus `public object <Name>Values` with `const val` constants |
| **Targeted client constructor** | `public init(_ rpc: any MeshCallRPC, instance: String)` | `public class <Client>(private val rpc: MeshCallRpc, private val boundInstance: String)` |
| **Call methods & Java interop** | `async throws` unary & client-stream, `ServerStream<Out>`, `DuplexCall<In, Out>` (takes `DuplexCallOptions`) | Kotlin `suspend fun` / `Flow<Out>` / `DuplexCall<In, Out>` **plus** `@JvmOverloads` `<name>Async` Java wrappers (`CompletableFuture<Res>`, `CallHandle` + `StreamObserver<Out>`, `Iterable<In>` client streams, `CompletableFuture<JavaDuplexCall<In, Out>>`; colliding names number `Async2`, …) |

### Pinning and compiling golden files

1. Create empty `meshcall-router/internal/codegen/testdata/<case>/<Golden>` files for every test case you want to pin.
2. Run `go test ./internal/codegen -update` from `meshcall-router/`, review every generated file line by line, and commit the goldens. `TestGeneratorsMatchGolden` in `codegen_test.go` iterates over `Targets()` automatically.
3. **Compile every golden against the runtime in CI** so syntax or API drift breaks immediately:
   - `scripts/check.sh swift` type-checks every `testdata/*/client.swift` with `swiftc -typecheck -swift-version 6`.
   - `meshcall-jvm/meshcall/build.gradle.kts` adds `meshcall-router/internal/codegen/testdata` (excluding duplicate `router/**`) directly to the `test` Kotlin source set so `./gradlew build` compiles every `client.kt`.
<!-- /mc:block -->

<!-- mc:block id="clientrt.conformance" -->
## 3. Client conformance harness and all 42 scenarios

Client-only runtimes are verified through the shared client conformance harness described in [`meshcall-router/conformance/CLIENTS.md`](../meshcall-router/conformance/CLIENTS.md). Unlike server conformance (`FIXTURE.md`), the runtime under test drives its own calls in its native test framework (XCTest, JUnit, etc.) against a controlled live environment.

### `meshcall-conformance env` line protocol

Start the shared environment once per test class or suite:

```bash
meshcall-conformance env --fixture "<command that starts a FIXTURE.md program>"
```

The binary starts a development-mode Router, places a TCP pausing proxy in front of it, starts the fixture (any runtime's: `meshcall-go/bin/conformance-fixture`, `node meshcall-ts/dist/conformance/fixture.js`, or `uv run --project meshcall-py --locked python meshcall-py/conformance/fixture.py`), waits for `conformance.v1.Fixture` (alongside `conformance.v1.Targeted`, `conformance.v1.Vault`, and `conformance.v1.Paired`) to register, and prints one JSON line on stdout:

```json
{"kind":"env.ready","router_url":"ws://127.0.0.1:PORT","instance_id":"fixture-1","e2e_key":"<base64url>","e2e_client_key":"<base64url>","e2e_pairings":[{"id":"pair-1","psk":"<base64url>"}]}
```

- **`env.ready` fields**: `router_url` points to the TCP proxy; `instance_id` is `"fixture-1"`; `e2e_key` is the fixture's X25519 public key; `e2e_client_key` is a client private key the fixture already authorizes for `IK`; `e2e_pairings` supplies **4 one-time pairings** for `IKpsk2` tests (spent pairings remain spent until `restart_fixture`).
- **Stdin/stdout commands**: Write one `{"command":"<name>"}` JSON line to stdin and read one `{"ok":true}` or `{"ok":false,"error":"..."}` line from stdout:

| Command | Effect |
| --- | --- |
| `restart_router` | Cuts all proxied client sockets with no close frame, restarts the Router on the same port (dropping tunnels and tokens), and replies once the fixture re-registers |
| `pause_router` | Stalls all bytes in both directions across the proxy without closing TCP (simulates OS app suspension / blackhole network) |
| `resume_router` | Resumes forwarding bytes across the proxy |
| `restart_fixture` | Kills and restarts the fixture (dropping its E2E sessions and paired-client state), replying once it re-registers |
| `stop_fixture` | Stops the fixture and waits until it unregisters (for testing `instance_offline`) |
| `start_fixture` | Starts the fixture again after `stop_fixture`, replying once it registers |
| `stop` | Terminates the environment and the fixture's entire process group |

- **Environment variables & reference harnesses**: Honour `MESHCALL_CONFORMANCE_BINARY` (building `cmd/meshcall-conformance` when unset) and `MESHCALL_FIXTURE` (or `MESHCALL_FIXTURE_BINARY` for the Go fixture) so your suite runs against Go, TypeScript, and Python fixtures alike. Reference harnesses live in [`meshcall-swift/Tests/MeshCallTests/LiveMesh.swift`](../meshcall-swift/Tests/MeshCallTests/LiveMesh.swift) and [`meshcall-jvm/meshcall/src/test/kotlin/io/github/t4wefan/meshcall/Harness.kt`](../meshcall-jvm/meshcall/src/test/kotlin/io/github/t4wefan/meshcall/Harness.kt).

### Registering a runtime and enforcing test markers

Create `meshcall-router/conformance/clients_<runtime>.go` appending a `ClientRuntime` to `ClientRuntimes`:

- **`clients_swift.go`**: `Name: "swift"`, `Tests: "meshcall-swift/Tests"`, skipping `duplex.no_idempotency_key` (prevented at compile time by `DuplexCallOptions`) and `auth.credential_source` (`#83`).
- **`clients_jvm.go`**: `Name: "jvm"`, `Tests: "meshcall-jvm/meshcall/src/test"` (note the nested Gradle module path), skipping `auth.credential_source` (`#83`).

Tag each implementing test with the comment `// conformance-scenario: <id>` (scanned by regex `conformance-scenario: ([a-z0-9_.]+)`). `TestClientRuntimesCoverEveryScenario` in [`meshcall-router/conformance/clients_test.go`](../meshcall-router/conformance/clients_test.go) runs in `go test ./conformance` on every CI push and fails if any scenario in `ClientScenarios` is missing, unknown, or both marked and skipped.

### All 42 `ClientScenarios` (`conformance/clients.go`)

| Category | Scenario ID | Required client behavior |
| --- | --- | --- |
| **Unary & routing (8)** | `unary.round_trip` | `echo` returns its input; unknown response fields are ignored |
| | `unary.invalid_request` | Server contract failure returns `invalid_argument` (`source: "server"`, `reason: "request"`) with `violations`; connection stays usable |
| | `unary.invalid_response` | `bad_response` surfaces `internal` (`reason: "invalid_response"`) from the server |
| | `unary.undecodable_response` | Response failing client decoding raises `protocol_error` (`source: "client"`, `reason: "invalid_response"`) with `violations` |
| | `unary.application_error` | `fail` passes `code`, `message`, `retryable`, and `details` through; not retried without an idempotency key |
| | `unary.retry` | Retryable error with `idempotency_key` is retried; final error carries `details.attempts` |
| | `targeted.instance` | Targeted service requires `instance_id` (`instance_required`), routes by it, and refuses unknown IDs (`instance_unknown`) |
| | `router.method_not_found` | Unknown method returns `method_not_found` |
| **Streams & duplex (7)** | `stream.server_credit` | Server stream longer than the `16`-item initial credit arrives completely and in order |
| | `stream.concurrent` | Concurrent server streams on one connection maintain independent credit windows |
| | `stream.early_exit` | Leaving a stream early sends `call.cancel`; connection remains usable |
| | `stream.client_stream` | Client stream sends all items, sends `stream.end`, and returns the final response |
| | `duplex.interleaved` | Duplex items flow both ways while input is open; half-closing input ends it |
| | `duplex.server_half_close` | Server output may end while caller input stays open |
| | `duplex.no_idempotency_key` | Duplex call cannot carry an `idempotency_key` (or is prevented at compile time) |
| **Deadlines & cancel (5)** | `deadline.server` | `timeout_ms` enforced by server returns non-retryable `deadline_exceeded` |
| | `deadline.idle` | `idle_timeout_ms` on output enforced locally: `deadline_exceeded` (`source: "client"`, `reason: "idle"`) |
| | `deadline.connect` | Call budget covers connecting; unreachable endpoint returns retryable `unavailable` |
| | `deadline.handshake` | Call budget covers an unanswered handshake: `deadline_exceeded` (`source: "client"`) within `timeout + grace` |
| | `cancel.caller` | Caller cancellation ends the call locally with `cancelled` and delivers `call.cancel` to the handler |
| **Metadata & framing (3)** | `metadata.round_trip` | Request `metadata` reaches the handler and response `trailers` reach the caller |
| | `metadata.reserved` | `meshcall-` metadata keys are refused before sending: `invalid_argument` (`reason: "reserved_metadata"`) |
| | `frame_size.request` | Oversized request fails only its call: `resource_exhausted` (`source: "client"`, `reason: "frame_too_large"`) |
| **Tunnels & E2E (15)** | `tunnel.scope` | Tunnel reaches only its instance's scoped services (`tunnel_scope` otherwise) and carries issuer identity |
| | `tunnel.revoked` | Revoking ends active calls with `unauthenticated` (`tunnel_revoked`); later calls fail identically without reconnecting |
| | `e2e.all_shapes` | E2E tunnel seals all 4 shapes; sealed error messages and details open on the client |
| | `e2e.wrong_key` | Wrong pinned `e2e_key` fails handshake with `unauthenticated` (`e2e_handshake_failed`) |
| | `e2e.handshake_instance_offline` | Offline instance during E2E handshake preserves retryable `unavailable` (`reason: "instance_offline"`, `stage: "e2e_handshake"`) and recovers once back |
| | `e2e.required` | Instance requiring E2E refuses plain tunnel open with `tunnel_rejected` |
| | `e2e.agreement` | `mtun_e2e.` without `e2e_key` (or `e2e_key` without `mtun_e2e.`) is refused before connecting |
| | `e2e.session_lost` | After `restart_fixture`, `e2e_session_unknown` triggers re-handshake and retries a unary call once |
| | `e2e.test_vector` | Noise handshakes match `noise_{nk,ik,ikpsk2}_25519_aesgcm_sha256.json` and `e2e_handshakes.json` |
| | `e2e.ik` | Client with authorized key reaches `conformance.v1.Paired`; peer reports `Noise_IK_25519_AESGCM_SHA256` and client public key |
| | `e2e.ik_unknown_key` | Unauthorized client key fails handshake: non-retryable `unauthenticated` (`e2e_handshake_failed`) |
| | `e2e.peer_required` | Unauthenticated `NK` client is refused by `conformance.v1.Paired` (`permission_denied` / `e2e_peer_required`) while still reaching `Fixture` |
| | `e2e.pairing` | Unspent pairing reaches `Paired` (`Noise_IKpsk2_25519_AESGCM_SHA256` + `pairing_id`); reusing the pairing with another key fails with `pairing_unknown`; new client with paired key and no pairing connects with `IK` |
| | `e2e.pairing_wrong_psk` | Wrong PSK fails with `e2e_handshake_failed` without spending the pairing; the right PSK then pairs |
| | `e2e.pairing_reconnect` | After confirmed pairing, connection loss (`pause_router` → `checkConnection` → `resume_router`) re-handshakes with `IK` and reaches `Paired` |
| **Reconnect & auth (4)** | `reconnect.router_restart` | `restart_router` fails active calls with retryable `unavailable`; next call reconnects |
| | `reconnect.dead_socket` | `pause_router` drops stalled socket, failing active calls retryably; next call reconnects |
| | `reconnect.failover` | Given multiple Router URLs, unreachable endpoints are skipped |
| | `auth.credential_source` | Connects with dynamic source; after tunnel revocation, next call fetches a fresh credential and succeeds; if the fresh credential is also refused, fails with `unauthenticated` |

### Circuit-breaker pitfall when sharing one `env`

Tests that share a single `meshcall-conformance env` instance also share the Router's per-instance circuit breaker (`meshcall-router/internal/router/breaker.go`): **5 consecutive failures** from the fixture instance (`internal`, `unavailable`, or Router-enforced `deadline_exceeded`) open the breaker and exclude `fixture-1` for **`10s`**, causing unrelated subsequent tests to fail with `unavailable` (`circuit_open`).

To avoid cascading breaker trips:

- End intentional-failure tests (such as `unary.retry` or `deadline.server`) with a single successful `echo` call, which resets the failure counter to `0`.
- Keep consecutive intentional failures strictly below `5`, or isolate them with `restart_fixture` / `restart_router` (both reset the breaker).
<!-- /mc:block -->

<!-- mc:block id="clientrt.repo-wiring" -->
## 4. Repository, CI, and documentation wiring

Once the runtime, codegen target, and 42 conformance tests pass locally, wire the new runtime into the repository's verification, regeneration, and documentation pipelines:

| File | What to update | Reference |
| --- | --- | --- |
| [`scripts/check.sh`](../scripts/check.sh) | Add a `<runtime>_checks` function that builds `meshcall-conformance` and the Go fixture, runs the runtime's unit and conformance suites, compiles/type-checks every codegen golden, and runs any demo. Add `<runtime>` to `all`, the `case` dispatcher, and the usage line. | `swift_checks` (`swiftc -typecheck` + iOS simulator build + `ts2swift`), `jvm_checks` (`./gradlew --no-daemon --quiet build`) |
| [`.github/workflows/ci.yml`](../.github/workflows/ci.yml) | Add a dedicated CI job invoking `scripts/check.sh <runtime>` on the appropriate runner and toolchain. | `swift` (`macos-latest`), `jvm` (`ubuntu-latest` + `actions/setup-java@v4` Temurin JDK `17`) |
| [`scripts/regenerate.sh`](../scripts/regenerate.sh) | Add a regeneration target for checked-in demo or conformance clients and include it in the default `TARGETS` list so the `drift` CI job fails on stale generated clients. | `ts2swift` (`demo/ts2swift`), `kotlin` (`FixtureClient.kt`, `TargetedClient.kt`, `ShowcaseServiceClient.kt`) |
| [`docs/router.md`](router.md) & [`docs/zh-CN/router.md`](zh-CN/router.md) | Add the new `--language` value to the `meshcall generate` CLI reference in both locales. | [CLI and flags reference](router.md#cli-and-flags-reference) |
| [`docs/architecture.md`](architecture.md) & [`docs/zh-CN/architecture.md`](zh-CN/architecture.md) | Add the runtime to the capability matrix and runtime overview in both locales. | `docs/architecture.md` |
| [`README.md`](../README.md) & [`README.zh-CN.md`](../README.zh-CN.md) | Add the new package directory, prerequisites, and summary row to the root READMEs. | `meshcall-swift/` & `meshcall-jvm/` entries |
| [`CONTRIBUTING.md`](../CONTRIBUTING.md) & [`CONTRIBUTING.zh-CN.md`](../CONTRIBUTING.zh-CN.md) | Document local prerequisites and `scripts/check.sh <runtime>` usage. | `CONTRIBUTING.md` |
| [`skills/meshcall/SKILL.md`](../skills/meshcall/SKILL.md) | Add the new `--language` value and client capabilities, then run `scripts/regenerate.sh skill` to sync the Go-embedded mirror (`meshcall-router/internal/skill/SKILL.md`). | `scripts/regenerate.sh skill` |
| [`AGENTS.md`](../AGENTS.md) | Add the new runtime directory to "What MeshCall is" and add its branch domain abbreviation (for example `swift`, `jvm`) under "Conventions". | `AGENTS.md` |
| [`docs/blocks.config.json`](blocks.config.json) | Register any new bilingual documentation files/blocks, anchor `sources` to the new runtime's key files, then run `node scripts/docs-blocks.mjs lock` and `scripts/check.sh docs`. | `scripts/docs-blocks.mjs` |
<!-- /mc:block -->
