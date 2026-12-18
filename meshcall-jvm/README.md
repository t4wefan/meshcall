<!-- mc:block id="pkg.jvm.overview" -->
# MeshCall for the JVM (Kotlin, Java, Android)

**English** | [简体中文](./README.zh-CN.md)

`meshcall-jvm` is the JVM and Android client runtime for [MeshCall](../README.md). Kotlin, Java, and Android apps call Python, TypeScript, or Go services through a MeshCall `Router` over a single multiplexed WebSocket using the `meshcall/1` protocol ([`docs/protocol.md`](../docs/protocol.md)), with identical frames, error codes, `details` keys, deadlines, credit flow control, tunnels, end-to-end encryption, and cluster failover.

| Dimension | Specification |
| --- | --- |
| **Targets & bytecode** | JVM `11` bytecode (built and tested on JDK `17`); Android `minSdk 24` |
| **Languages** | Kotlin `2.1+` (coroutines & `Flow`) + Java (`*Async` methods via `CompletableFuture` & `StreamObserver`) |
| **Role** | Client-only (no service registration or `LocalRouter`) |
| **Transport** | `ws://` and `wss://` (OkHttp; `16 MiB` effective single-message outbound cap; credentials in `Authorization` header) |
| **Security & HA** | Tunnels (`mtun_`), E2E sealing (`Noise_NK_25519_AESGCM_SHA256`, `Noise_IK_25519_AESGCM_SHA256`, `Noise_IKpsk2_25519_AESGCM_SHA256`), built-in `registry` / `auth` / `tunnels`, automatic cluster `meshcall.router.v1.Endpoints/list` discovery and failover |
| **Codegen** | `meshcall generate --language kotlin` (`kotlinx.serialization` models + `suspend`/`Flow` + Java `*Async` methods) |
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.install" -->
## Install

The Gradle artifact is `io.github.t4wefan:meshcall:0.5.1`. Until it is published to Maven Central, include `meshcall-jvm` as a Gradle included build from a checkout or submodule of this repository:

```kotlin
// settings.gradle.kts
includeBuild("path/to/meshcall/meshcall-jvm")

// build.gradle.kts
plugins {
    kotlin("plugin.serialization") // generated clients use kotlinx.serialization
}
dependencies {
    implementation("io.github.t4wefan:meshcall:0.5.1")
}
```

### Dependencies and compatibility

- **Kotlin & Gradle**: requires Kotlin `2.1+` with the matching `kotlin("plugin.serialization")` plugin. The runtime's Kotlin metadata is pinned to Kotlin `2.2` (readable by Kotlin `2.1`+ compilers) and compiles to Java `11` bytecode using a JDK `17` toolchain.
- **Runtime libraries**: exposes `kotlinx-coroutines-core` (`1.10.2+`), `kotlinx-serialization-json` (`1.8.1+`), and `com.squareup.okhttp3:okhttp` (`5.5.1`) as `api` dependencies, plus `org.bouncycastle:bcprov-jdk18on` (`1.87`, `implementation`) strictly for pure-Java RFC 7748 X25519.
- **Android `minSdk 24` & R8 / ProGuard**: no extra keep rules are needed beyond what `kotlinx.serialization`, coroutines, and OkHttp ship — the runtime uses zero reflection. R8 strips all unused BouncyCastle classes, leaving only its multi-release resources (~`100 KiB`), which you can exclude in your Android build:

```kotlin
android {
    packaging {
        resources.excludes += "META-INF/versions/*/org/bouncycastle/**"
    }
}
```
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.client-codegen" -->
## Codegen and calling services

Generate a typed Kotlin/Java client from any Python `module:Class` or portable `.meshcall.json` contract:

```bash
uv run meshcall generate my_app.service:Chat --language kotlin \
  --package-name com.example.chat --output app/src/main/kotlin/com/example/chat
meshcall generate chat.meshcall.json --language kotlin \
  --package-name com.example.chat --output Chat.kt
```

Codegen produces one self-contained file (`<Name>Client.kt`, e.g., `demo.v1.Chat` → `ChatClient.kt`) containing `@Serializable` payload models, Kotlin `suspend`/`Flow` methods, and Java `*Async` overloads. Never edit generated files by hand; regenerate them when the contract changes.

### All 4 call shapes in Kotlin

```kotlin
import io.github.t4wefan.meshcall.*
import kotlinx.coroutines.launch

val mesh = Mesh(Router("wss://router.example.com"), MeshOptions(token = "mk_…"))
val chat = ChatClient(mesh).withOptions(CallOptions.DEFAULT.withTimeoutMs(10_000))

// 1. Unary (suspend)
val reply = chat.send(text = "hi")

// 2. Server stream (cold Flow; collectWithTrailers returns server trailers)
val trailers = chat.watch(room = "general").collectWithTrailers { event ->
    println(event)
}

// 3. Client stream (Flow in, suspend result)
val total = chat.upload(name = "a.txt", items = chunks)

// 4. Duplex (collect output concurrently with sending to avoid credit stall)
chat.talk().use { call ->
    launch { call.output.collect { println(it) } }
    call.send(Line("hello"))
    call.closeSend()
    call.await()
    println(call.trailers)
}
mesh.close()
```

### All 4 call shapes in Java (`*Async`)

Every generated method also has an `*Async` variant using JDK `8+` / Android API `24+` primitives (no reactive library required):

- `unary` / `client_stream`: returns `CompletableFuture<T>` (cancelling the future cancels the call; client-stream input accepts `Iterable<Item>`, pumped via `javaItems` on `Dispatchers.IO`).
- `server_stream`: delivers items to `StreamObserver<Item>` and returns a `CallHandle` (`handle.cancel()` sends `call.cancel`). Item credit (`16` initial, `+1` per item) is granted only after `onNext` returns, so a slow observer applies backpressure to the server.
- `duplex`: returns `CompletableFuture<JavaDuplexCall<In, Out>>` whose `send(item)` and `closeSend()` execute strictly in call order and return `CompletableFuture<Void?>`.

```java
try (Mesh mesh = new Mesh(new Router("wss://router.example.com"), MeshOptions.DEFAULT.withToken("mk_…"))) {
    ChatClient chat = new ChatClient(mesh);
    Reply reply = chat.sendAsync("hi").get();

    CallHandle handle = chat.watchAsync("general", new StreamObserver<Event>() {
        @Override public void onNext(Event event) { /* handle item */ }
        @Override public void onCompleted(Map<String, String> trailers) { /* done */ }
        @Override public void onError(Throwable error) { /* handle error */ }
    });

    Total total = chat.uploadAsync("a.txt", items).get();

    JavaDuplexCall<Line, Line> talk = chat.talkAsync(lineObserver).get();
    talk.send(new Line("hello"));
    talk.closeSend().get();
}
```

### Targeted services, options, schema mapping, and raw calls

- **Targeted services**: generated clients for `targeted: true` services bind `instance` in the **constructor** — `SessionsClient(mesh, "a")` in Kotlin or `new SessionsClient(mesh, "a")` in Java — not as a per-call first parameter. `withOptions(...)` preserves the bound instance.
- **Scoped and per-call options**: chain `.withOptions(CallOptions.DEFAULT.withTimeoutMs(5_000))` on `Mesh` or any generated client, or pass trailing `options: CallOptions`. Methods annotated idempotent set `idempotent = true` automatically.
- **JSON Schema to Kotlin mapping** (serialized via `MeshCallJson`, configured with `ignoreUnknownKeys = true`, `encodeDefaults = false`, `explicitNulls = true`):

| JSON Schema | Kotlin generated type |
| --- | --- |
| `integer` / `number` / `string` / `boolean` | `Long` / `Double` / `String` / `Boolean` |
| `array`, `object` with `additionalProperties` | `List<T>`, `Map<String, T>` |
| `object` with properties | `@Serializable data class` (inline objects become nested classes, e.g., `Request.Diff`) |
| string `enum` | `typealias` of `String` plus a `*Values` object of known constants (open set; unknown values from newer servers still decode) |
| Optional or nullable field | `T? = null`; omitted defaults are not encoded (`encodeDefaults = false`) so the server's default applies; schema defaults become Kotlin parameter defaults |
| Unions of multiple types | `JsonElement` |

- **Raw calls**: without codegen, `Mesh` (`MeshCallRpc`) exposes `unary`, `serverStream`, `clientStream`, and `duplex` taking and returning `JsonElement`. Typed extension functions in `io.github.t4wefan.meshcall` accept `SerializationStrategy` / `DeserializationStrategy` using `MeshCallJson`.
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.tunnels-e2e" -->
## Tunnels, end-to-end encryption, and built-in Router clients

### Tunnel credentials and key pinning

A tunnel credential (`mtun_` or `mtun_e2e.`) scopes a `Mesh` to a single target instance (`instance_id` is supplied by the `Router`). With `e2eKey` set, every call's payloads, metadata, and error messages/details are sealed end-to-end (`Noise_NK_25519_AESGCM_SHA256` by default):

```kotlin
val mesh = Mesh(
    Router("wss://router.example.com"),
    MeshOptions(tunnel = credential, e2eKey = instancePublicKey), // both from your issuer
)
val sessions = SessionsClient(mesh)
```

- **Pre-connect agreement**: `Mesh` throws `IllegalArgumentException` synchronously if more than one of `token`/`credentials`/`tunnel` is set, if `mtun_` is passed via `token`/`credentials`, if `mtun_e2e.` lacks `e2eKey`, or if `e2eKey` is set without an `mtun_e2e.` tunnel credential.
- **No downgrade**: the client always handshakes towards the pinned `e2eKey` (never a key offered by the `Router`) and never falls back to plaintext. Calls to `meshcall.router.*` stay unsealed; clear content frames arriving on a sealed call fail with `UnauthenticatedException` (`reason` `e2e_frame_rejected`).

### Client authentication (`IK`) and one-time pairing (`IKpsk2`)

To authenticate the client to the instance with its own X25519 key (`Noise_IK_25519_AESGCM_SHA256`), generate a key pair once and pass `E2EIdentity`:

```kotlin
val key = E2EKeyPair.generate() // store key.privateKey securely
val pub = E2EKeyPair.publicKey(key.privateKey)

val mesh = Mesh(
    Router("wss://router.example.com"),
    MeshOptions(
        tunnel = credential,
        e2eKey = instancePublicKey,
        e2eIdentity = E2EIdentity(key.privateKey, instanceId),
    ),
)
```

For first-time out-of-band pairing (e.g., from a QR code on the instance's device, never through the `Router`), attach `E2EPairing(id, psk)`:

```kotlin
val identity = E2EIdentity(key.privateKey, qr.instanceId, E2EPairing(qr.pairingId, qr.psk))
val mesh = Mesh(
    Router("wss://router.example.com"),
    MeshOptions(tunnel = credential, e2eKey = qr.instanceKey, e2eIdentity = identity),
)
mesh.connect() // runs Noise_IKpsk2_25519_AESGCM_SHA256 + confirmation
```

Java builders: `new E2EIdentity(privateKey, instanceId).withPairing(new E2EPairing(id, psk))` and `MeshOptions.DEFAULT.withTunnel(…).withE2eKey(…).withE2eIdentity(identity)`.

- **Handshake & confirmation**: the first connection uses `Noise_IKpsk2_25519_AESGCM_SHA256` and confirms pairing before any call (`120s` confirmation timeout plus client deadline grace, allowing interactive human approval). After confirmation, all subsequent handshakes on that `Mesh` (including reconnects) automatically switch to `Noise_IK_25519_AESGCM_SHA256`. Persist the paired state and omit `pairing` for new `Mesh` instances. The client never falls back from `IK` or `IKpsk2` to `NK`.
- **Pre-connect validation & redaction**: `e2eIdentity` without `e2eKey`, non-32-byte base64url keys/PSK, empty `instanceId`, or `pairing.id` outside `1`–`128` UTF-8 bytes throw `IllegalArgumentException` at construction. `E2EKeyPair`, `E2EIdentity`, and `E2EPairing` mask secrets in `toString()`.
- **E2E failure & recovery contract**:

| Exception (`code`) | `reason` / `details.stage` | Retryable | Trigger & recovery |
| --- | --- | --- | --- |
| `UnauthenticatedException` (`unauthenticated`) | `pairing_unknown` | `false` | Unknown, already spent, or expired `pairing_id` (distinct from `e2e_handshake_failed`). Obtain a new out-of-band pairing. |
| `UnauthenticatedException` (`unauthenticated`) | `e2e_handshake_failed` | `false` | Unknown client key (`IK`), wrong PSK (`IKpsk2`), or wrong pinned `e2eKey`. Re-pair or verify pinned keys. |
| `PermissionDeniedException` (`permission_denied`) | `e2e_peer_required` | `false` | Service requires client authentication (`require_e2e_peer`), but the tunnel used `NK`. Supply `e2eIdentity`. |
| `UnauthenticatedException` (`unauthenticated`) | `e2e_session_unknown` | `false` | Instance restarted and lost its E2E session table. The client drops only that connection, re-handshakes on a new connection, and automatically retries `unary` calls **once**; streams fail and must be re-collected. |
| Any non-auth `MeshCallException` | `details["stage"] == "e2e_handshake"` | Varies | Transport loss, deadline, or `Router` error during handshake or confirmation; `stage` is preserved in `details`. |
| `UnauthenticatedException` (`unauthenticated`) | `tunnel_revoked` (close `4401`) | `false` | Tunnel was revoked. Cached on the `Mesh`; request a new tunnel credential from your issuer. |

### Built-in Router clients (`mesh.registry`, `mesh.auth`, `mesh.tunnels`)

> [!NOTE]
> All three built-in Router clients expose **Kotlin `suspend` methods only** — there are **no Java `*Async` wrappers**.

| Property | Built-in Router service | Methods (Kotlin `suspend`) |
| --- | --- | --- |
| `mesh.registry` (`RegistryClient`) | `meshcall.router.v1.Registry` | `list(options)` → `List<RegistryService>`; `describe(service, options)` → `RegistryService` |
| `mesh.auth` (`AuthClient`) | `meshcall.router.v1.AuthService` | `whoami(options)` → `RouterIdentity`; `issueToken(scopes, ttlSeconds = 900, principal = null, options)` → `IssuedToken`; `renewToken(tokenId, ttlSeconds, options)` → `RenewedToken`; `listTokens(options)` → `List<TokenInfo>`; `revokeToken(tokenId, options)` → `Boolean` |
| `mesh.tunnels` (`TunnelsClient`) | `meshcall.router.v1.TunnelService` | `open(instance, scopes, principal, ttlSeconds = 3600, maxConnections = null, e2eKey = null, options)` → `OpenedTunnel`; `revoke(tunnelId, options)` → `Boolean`; `list(options)` → `List<TunnelInfo>` |

See [`docs/protocol.md#tunnels`](../docs/protocol.md#tunnels), [`docs/protocol.md#end-to-end-encryption`](../docs/protocol.md#end-to-end-encryption), and [`docs/router.md#built-in-router-services`](../docs/router.md#built-in-router-services) for wire and Router rules.
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.errors-policies" -->
## Errors, options, policies, and interceptors

### Exception hierarchy

- **Synchronous configuration errors** throw `IllegalArgumentException` before any I/O (empty/non-`ws(s)://` `Router` URL, conflicting `token`/`credentials`/`tunnel`, invalid E2E/pairing keys or agreement, non-positive limits, invalid `CallOptions`, or invalid policies).
- **RPC and runtime errors** inherit from `MeshCallException` (`code: String`, `message`, `retryable: Boolean`, `details: JsonObject?`, plus `.source`, `.reason`, `.instanceId`, `.attempts`). `MeshCallException.fromCode` maps all 10 standard protocol codes (`ErrorCode.*`) to dedicated subclasses; custom application codes stay plain `MeshCallException`:

| Exception subclass | `ErrorCode` constant (wire `code`) | Extra fields / notes |
| --- | --- | --- |
| `InvalidArgumentException` | `ErrorCode.INVALID_ARGUMENT` (`invalid_argument`) | `.violations: List<Violation>` (`path`, `code`, `message`); local `meshcall-*` metadata keys fail with `reserved_metadata` (empty key → `invalid_metadata`) |
| `MethodNotFoundException` | `ErrorCode.METHOD_NOT_FOUND` (`method_not_found`) | — |
| `UnauthenticatedException` | `ErrorCode.UNAUTHENTICATED` (`unauthenticated`) | Close `4401` (`tunnel_revoked`, `tunnel_closed`, `key_changed`, `token_revoked`) is cached so later calls fail immediately |
| `PermissionDeniedException` | `ErrorCode.PERMISSION_DENIED` (`permission_denied`) | Close `1008` maps to `policy_violation`; close `4403` maps like HTTP `403` |
| `DeadlineExceededException` | `ErrorCode.DEADLINE_EXCEEDED` (`deadline_exceeded`) | Local timeout sets `source = "client"`; stream idle timeout sets `reason` `idle` |
| `CallCancelledException` | `ErrorCode.CANCELLED` (`cancelled`) | **Not** a coroutine `CancellationException` so callers can catch peer cancellations as regular errors |
| `UnavailableException` | `ErrorCode.UNAVAILABLE` (`unavailable`) | Connection drops set `retryable = true`; close `4503` maps like HTTP `503` |
| `ResourceExhaustedException` | `ErrorCode.RESOURCE_EXHAUSTED` (`resource_exhausted`) | Oversized frames fail only that call with `frame_too_large`; close `4429` maps like HTTP `429` |
| `ProtocolErrorException` | `ErrorCode.PROTOCOL_ERROR` (`protocol_error`) | `.violations: List<Violation>`; deserialization mismatches set `invalid_response` or `invalid_output_item` |
| `InternalException` | `ErrorCode.INTERNAL` (`internal`) | — |

### Options and policy defaults

From Java, start from `MeshOptions.DEFAULT` and chain `.withToken(...)`, `.withCredentials(...)`, `.withTunnel(...)`, `.withE2eKey(...)`, `.withE2eIdentity(...)`, `.withPeerId(...)`, `.withPingIntervalMs(...)`, `.withPingTimeoutMs(...)`, `.withDeadlineGraceMs(...)`, `.withHandshakeTimeoutMs(...)`, `.withMaxFrameSize(...)`, `.withHttpClient(...)`, `.withInterceptors(...)`, `.withReconnect(...)`, `.withRetry(...)`.

| Type & property | Default | Bounds & behavior |
| --- | --- | --- |
| `MeshOptions.token` / `credentials` / `tunnel` | `null` | Set at most one (`RouterCredentials.bearer(...)` or `.basic(...)`); sent in the WebSocket `Authorization` upgrade header |
| `MeshOptions.peerId` | `null` → random UUID hex | 32-char lowercase hex ID when omitted |
| `MeshOptions.pingIntervalMs` / `pingTimeoutMs` | `15_000L` (`15s`) / `10_000L` (`10s`) | `pingIntervalMs = null` or `0` disables keepalive; `pingTimeoutMs > 0` |
| `MeshOptions.deadlineGraceMs` | `null` → `max(1s, 10%)` | Local wait past `CallOptions.timeoutMs` before sending `call.cancel`; must be `>= 0` |
| `MeshOptions.handshakeTimeoutMs` | `10_000L` (`10s`) | Must be `> 0`; pairing confirmation uses `120s` (+ client grace) |
| `MeshOptions.maxFrameSize` | `64 MiB` (`DEFAULT_MAX_FRAME_SIZE`) | Must be `> 0`; **OkHttp caps any single outgoing message at `16 MiB`** (stream larger payloads) |
| `MeshOptions.httpClient` | `null` → lazy shared `OkHttpClient` | **On Android, pass your app's shared `OkHttpClient`** so MeshCall reuses its dispatcher and connection pool instead of spinning up a second pool |
| `MeshOptions.interceptors` | `emptyList()` | Kotlin `suspend` `ClientInterceptor` only (outermost first; wraps each retry attempt; mutates `info.options` and reads `info.trailers` after `next`) |
| `CallOptions` (`CallOptions.DEFAULT`) | All `null` / `idempotent = false` | Immutable `.withTimeoutMs`, `.withIdleTimeoutMs`, `.withMetadata`, `.withMetadataEntry`, `.withIdempotencyKey` (`1`–`128` bytes), `.withIdempotent`, `.withInstance` |
| `ReconnectPolicy` (`ReconnectPolicy.DEFAULT`) | `enabled = true`, `100ms` → `30s`, `2.0x`, `±20%` jitter, `maxAttempts = null` | Unlimited attempts after initial connect until closed or call `timeoutMs`; `initialDelayMs > 0`, `maxDelayMs >= initialDelayMs`, `multiplier >= 1`, `jitter` in `0.0..1.0` |
| `RetryPolicy` (`RetryPolicy.DEFAULT`) | `enabled = true`, `3` attempts, `100ms` → `2s`, `2.0x`, `±20%` jitter, `{unavailable, resource_exhausted}` | Retries **only `unary`** calls with `retryable == true` when `idempotent == true` or `idempotencyKey != null`; sets `.attempts` when `> 1`; use `RetryPolicy.DISABLED` to turn off. Streams never retry |

See [`docs/protocol.md#errors-and-close-codes`](../docs/protocol.md#errors-and-close-codes) and [`docs/protocol.md#idempotency-keys-and-retries`](../docs/protocol.md#idempotency-keys-and-retries) for protocol rules.
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.lifecycle-failover" -->
## Connections, cluster failover, and Android lifecycle

### Lazy connect, static URLs, and cluster `Endpoints/list` failover

- **Lazy or eager connect**: `Mesh` opens its single multiplexed WebSocket on the first call, or eagerly via `mesh.connect()` / `Mesh.connect(router, options)` (Java: `mesh.connectAsync()`). Calling `Router()` with no arguments reads `MESHCALL_ROUTER_URL` or defaults to `ws://127.0.0.1:8765`.
- **Static failover**: pass multiple `Router` URLs via `Router(listOf("wss://a", "wss://b"))`.
- **Automatic cluster endpoint discovery (`meshcall.router.v1.Endpoints/list`)**: after connecting, `Mesh` polls `meshcall.router.v1.Endpoints/list` (`5s` per-request timeout; stops on `method_not_found`, retries after `5s` on transient errors).
  - Refresh cadence honors `refresh_after_seconds` clamped to `>= 1s` (`1_000L` ms, no upper clamp; defaults to `60s` / `60_000L` ms).
  - Excludes the active URL/answering node and **never downgrades `wss://` to `ws://`**.
  - On reconnect after a loss, candidate order is: **discovered alternate edges first → remaining static configured URLs (from the rotated cursor) → previously active URL last** (deduplicated).
  - Inspect the current or most recently used endpoint via `mesh.endpoint`.

### `close()` reusability and Android background/foreground lifecycle

`mesh.close()` (implements `AutoCloseable`) drops the socket on the owning `Mesh` (no-op on `withOptions` views) and fails in-flight calls with `unavailable`, while keeping the `Mesh` **reusable**: the next call reconnects (and re-handshakes E2E tunnels). Because server streams are cold `Flow`s, re-collecting opens a fresh stream:

```kotlin
class SessionsViewModel(private val mesh: Mesh, private val sessions: SessionsClient) : ViewModel() {
    private var watching: Job? = null

    fun onForeground() { // ProcessLifecycleOwner ON_START
        watching = viewModelScope.launch {
            sessions.watch(id)
                .retryWhen { e, _ -> e is UnavailableException && e.retryable }
                .collect { event -> cache.apply(event) }
        }
    }

    fun onBackground() { // ON_STOP
        watching?.cancel() // sends call.cancel
        mesh.close()       // releases socket; Mesh remains reusable
    }
}
```

### Foreground liveness probe (`checkConnection`)

If your app keeps streams open across brief background intervals instead of calling `close()`, call `mesh.checkConnection(timeoutMs = 3_000L)` (Java: `mesh.checkConnectionAsync(3_000L)`) in `onResume`:

```kotlin
override fun onResume() {
    super.onResume()
    lifecycleScope.launch { mesh.checkConnection() } // default timeoutMs: 3_000L
}
```

- Sends an immediate `ping` and waits up to `min(timeoutMs, pingTimeoutMs)` (default `3s`).
- Returns `Boolean` indicating whether a live connection answered, and **never initiates a new connection** when disconnected.
- Drops a frozen/dead socket immediately so active streams fail with retryable `unavailable` and `retryWhen` re-subscribes without waiting for the `15s + 10s` keepalive window.

See [`docs/protocol.md#cluster-endpoint-discovery`](../docs/protocol.md#cluster-endpoint-discovery) and [`docs/protocol.md#liveness`](../docs/protocol.md#liveness) for protocol details.
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.differences" -->
## Differences from full-stack runtimes

| Capability | `meshcall-jvm` | Full-stack runtimes (`meshcall-py`, `meshcall-ts`, `meshcall-go`) |
| --- | --- | --- |
| **Service hosting & `LocalRouter`** | Client-only; no `mount` / `serve` or `LocalRouter` | Client + Server + `LocalRouter` |
| **Transports & outbound frame cap** | `ws://` and `wss://` only (`http(s)://`, `unix://`, `pipe://` rejected with a hint); OkHttp caps a single outgoing WebSocket message at `16 MiB` (even though `DEFAULT_MAX_FRAME_SIZE` is `64 MiB`) | `ws(s)://`, `http(s)://`, `unix://`, `pipe://`, Direct server; full `64 MiB` ceiling |
| **Dynamic `CredentialSource`** | Not yet supported (`#83`); static `token` / `credentials` / `tunnel` only | Supported (refresh on reconnect / auth errors) |
| **Java interop scope** | Generated clients have `*Async` wrappers, but built-in `mesh.registry`, `mesh.auth`, `mesh.tunnels`, and `ClientInterceptor` are **Kotlin `suspend`-only** (no Java `*Async`) | N/A |
| **OpenTelemetry** | No built-in OpenTelemetry package | `meshcall[otel]` (Python), `meshcall/otel` (TS Node) |
| **X25519 on Android API 24–32** | Calls BouncyCastle's pure-Java RFC 7748 `X25519` directly without registering a JCA Provider (avoiding clashes with Android's built-in provider; JCA `XDH` requires Android API 33+). AES-256-GCM, SHA-256, and HMAC use JCA on all API 24+ levels | Platform/stdlib crypto |
| **Payload validation** | Validates by decoding through `kotlinx.serialization` (`MeshCallJson`), throwing `ProtocolErrorException` (`invalid_response` / `invalid_output_item`), not full JSON Schema keyword validation | Full JSON Schema validation in TS; Pydantic in Python; schema validation in Go |

See [`docs/architecture.md#7-runtime-feature-matrix`](../docs/architecture.md#7-runtime-feature-matrix) for the complete 7-runtime comparison.
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.verify-links" -->
## Verification and documentation

Run Gradle verification from `meshcall-jvm/` (or `scripts/check.sh jvm` from the repository root):

```bash
cd meshcall-jvm
./gradlew build          # compile, unit tests, conformance integration tests, Kotlin codegen goldens
./gradlew :examples:run  # showcase demo's Kotlin client (uses MESHCALL_ROUTER_URL)
```

From the repository root:

```bash
scripts/check.sh jvm
scripts/regenerate.sh kotlin
```

Integration tests run against the shared client conformance harness (`meshcall-conformance env`, see [`meshcall-router/conformance/CLIENTS.md`](../meshcall-router/conformance/CLIENTS.md)): Gradle builds `meshcall-conformance` and the Go fixture with `go build` (skipped if Go is unavailable), verifies all client scenarios marked `// conformance-scenario: <id>`, compiles every Kotlin golden under `meshcall-router/internal/codegen/testdata`, and checks Noise `NK` / `IK` / `IKpsk2` handshakes against the shared test vectors and `e2e_handshakes.json`. Set `MESHCALL_FIXTURE` to test against another runtime's fixture, or `MESHCALL_CONFORMANCE_BINARY` to use a prebuilt harness binary.

### Related documentation

- [MeshCall overview](../README.md)
- [Protocol specification](../docs/protocol.md)
- [Runtime architecture](../docs/architecture.md)
- [Building a client-only runtime](../docs/client-runtimes.md)
- [Developer guide](../docs/guide.md)
- [Client conformance harness](../meshcall-router/conformance/CLIENTS.md)
<!-- /mc:block -->
