<!-- mc:block id="pkg.swift.overview" -->
# MeshCall for Swift

**English** | [简体中文](./README.zh-CN.md)

`meshcall-swift` is the Apple-platform client runtime for [MeshCall](../README.md). iOS and macOS apps call Python, TypeScript, or Go services through a MeshCall `Router` over a single multiplexed WebSocket using the `meshcall/1` protocol ([`docs/protocol.md`](../docs/protocol.md)), with the same call shapes, deadlines, credit flow control, reconnect semantics, tunnels, end-to-end encryption, and cluster failover as the full-stack runtimes.

| Dimension | Specification |
| --- | --- |
| **Toolchain & platforms** | Swift `6.0` (`Package.swift`); iOS `16+` and macOS `13+` |
| **Dependencies** | Zero third-party dependencies (`Foundation` and `CryptoKit` only) |
| **Role** | Client-only (no service registration or `LocalRouter`) |
| **Transport** | `ws://` and `wss://` (`URLSessionWebSocketTask`; credentials travel in `hello`) |
| **Security & HA** | Tunnels (`mtun_`), E2E sealing (`Noise_NK_25519_AESGCM_SHA256`, `Noise_IK_25519_AESGCM_SHA256`, `Noise_IKpsk2_25519_AESGCM_SHA256`), automatic cluster `meshcall.router.v1.Endpoints/list` discovery and failover |
| **Codegen** | `meshcall generate --language swift` (`Codable` / `Sendable` / `Hashable` structs + `async` client) |
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.install" -->
## Install

Add `meshcall-swift` via Swift Package Manager from a local checkout or submodule of this repository:

```swift
// Package.swift
dependencies: [
    .package(name: "MeshCall", path: "../meshcall/meshcall-swift"),
],
targets: [
    .target(name: "App", dependencies: [.product(name: "MeshCall", package: "MeshCall")]),
]
```

- **Minimum platforms**: iOS `16+`, macOS `13+`, Swift `6.0` (`swift-tools-version:6.0`).
- **Zero external dependencies**: uses Apple's `Foundation` (`URLSessionWebSocketTask`) and `CryptoKit` (`Curve25519`, `AES.GCM`, `SHA256`, `HMAC`) directly. Linux is not supported.
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.client-codegen" -->
## Codegen and calling services

Generate a typed Swift client from any portable `.meshcall.json` contract or Python `module:Class`:

```bash
meshcall generate service.meshcall.json --language swift --output Sources/App/Generated
uv run meshcall generate my_app.service:Chat --language swift --output Sources/App/Generated
```

Codegen produces one self-contained file (`<Name>Client.swift`, e.g., `ChatClient.swift`) with `Codable`, `Sendable`, `Hashable` payload types and an `async` client struct whose methods mirror the handler's parameters. Never edit generated files by hand; regenerate them when the contract changes.

### All 4 call shapes

```swift
import MeshCall

let mesh = try Mesh(
    Router("wss://router.example"),
    options: MeshOptions(credentials: .bearer("mk_…"))
)
let chat = ChatClient(mesh)

// 1. Unary
let reply = try await chat.send(session: "s1", text: "hello")

// 2. Server stream (AsyncSequence + trailers)
let stream = try await chat.watch(session: "s1")
for try await event in stream {
    render(event)
}
let streamTrailers = await stream.trailers

// 3. Client stream (any AsyncSequence & Sendable)
let total = try await chat.upload(name: "a.txt", items: chunks)

// 4. Duplex (read concurrently with sending to avoid stalling on output credit)
let talk = try await chat.converse(session: "s1")
try await withThrowingTaskGroup(of: Void.self) { group in
    group.addTask {
        for try await line in talk { print(line.text) }
    }
    try await talk.send(Line(text: "hi"))
    try await talk.closeSend()
    try await group.waitForAll()
}
let duplexTrailers = await talk.trailers
```

- **Credit flow control & cancellation**: `ServerStream<Item>` and `DuplexCall<Input, Output>` conform to `AsyncSequence` with an initial server-output credit of `16` items and `+1` credit granted per consumed item. Breaking out of `for try await`, cancelling the calling `Task`, calling `await stream.cancel()`, or releasing the stream/iterator sends `call.cancel`.
- **Per-call & scoped options**: pass trailing `options: CallOptions(...)` (or `DuplexCallOptions(...)` on `duplex` methods, which omits `idempotencyKey` and `idempotent`), or derive a scoped view with `chat.withOptions(CallOptions(timeout: .seconds(5), metadata: ["tenant": "t1"]))` or `mesh.withOptions(...)`.
- **Targeted services**: generated clients for `targeted: true` services bind `instance` in the constructor — `SessionsClient(mesh, instance: "a")` — so the compiler enforces targeting once and `withOptions(...)` preserves the bound instance.

### JSON Schema to Swift mapping

| JSON Schema | Swift generated type |
| --- | --- |
| `integer` / `number` / `string` / `boolean` | `Int` / `Double` / `String` / `Bool` |
| `array`, `object` with `additionalProperties`, free-form `object` | `[T]`, `[String: T]`, `[String: JSONValue]` |
| `object` with properties | `Codable`, `Sendable`, `Hashable` `struct` (inline objects become nested structs, e.g., `Request.Diff`) |
| string `enum` | Open `RawRepresentable` `struct` (`Codable`, `Sendable`, `Hashable`, `ExpressibleByStringLiteral`) with `static let` constants; unknown values from newer servers still decode |
| Optional or nullable field | `T? = nil`; required-but-nullable fields emit explicit `null` via a generated `encode(to:)` |
| Unions / untyped values | `JSONValue` |

### Raw calls and zero-decode JSON forwarding

Without codegen, call `mesh.unary(_:_:_:as:options:)`, `mesh.serverStream(_:_:_:of:options:)`, `mesh.clientStream(_:_:_:items:as:options:)`, or `mesh.duplex(_:_:_:input:output:options:)` with any `Codable & Sendable` types (use `Empty()` for `{}`). To forward events unchanged (for example, to a WebView renderer), stream `JSONValue` directly and serialize with `try event.jsonData()`:

```swift
let raw = try await mesh.serverStream(
    "aa.v3.Sessions", "watch", ["id": "s1"] as JSONValue, of: JSONValue.self
)
for try await event in raw {
    let bytes = try event.jsonData()
    forwardToWebView(bytes)
}
```
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.tunnels-e2e" -->
## Tunnels, end-to-end encryption, and built-in Router clients

### Tunnel grants and key pinning

A tunnel issuer (your control plane) returns the `Router` URL, tunnel credential (`mtun_` or `mtun_e2e.`), instance ID, and — for end-to-end tunnels — the instance's X25519 public key. `TunnelGrant` decodes that snake_case JSON directly:

```swift
let grant = try JSONDecoder().decode(TunnelGrant.self, from: body)
// {router_url, credential, instance_id, tunnel_id, e2e_key}
let mesh = try Mesh(tunnel: grant)
let sessions = SessionsClient(mesh) // instance is implied by the tunnel
```

- **Pre-connect agreement**: `Mesh(tunnel:)` throws `ConfigurationError` if `credential` does not start with `mtun_` (or contains whitespace), if an E2E credential (`mtun_e2e.`) lacks `e2eKey`, or if `e2eKey` is paired with a plain `mtun_` credential.
- **Sealed calls (`Noise_NK_25519_AESGCM_SHA256`)**: with `e2eKey` set, payloads, metadata, and error messages/details are sealed end-to-end towards the pinned key. The client never trusts a key from the `Router` and never falls back to plaintext. Built-in `Router` calls (`meshcall.router.*`) remain unsealed. A content frame arriving in clear on a sealed call fails with `unauthenticated` and `reason` `e2e_frame_rejected`.

### Client authentication (`IK`) and one-time pairing (`IKpsk2`)

By default (`Noise_NK_25519_AESGCM_SHA256`), only the `Router` authenticates the caller. Supplying `E2EIdentity` authenticates the client to the instance with its own X25519 key (`Noise_IK_25519_AESGCM_SHA256`):

```swift
let key = E2EKeyPair.generate() // persist key.privateKey in Keychain
let pub = try E2EKeyPair.publicKey(of: key.privateKey)

let mesh = try Mesh(
    tunnel: grant,
    identity: E2EIdentity(privateKey: key.privateKey, instanceID: grant.instanceID)
)
```

To pair a new client key with an instance out of band (for example, via a QR code shown on the instance's device, never routed through the `Router`), attach `E2EPairing(id:psk:)`:

```swift
var grant = try JSONDecoder().decode(TunnelGrant.self, from: body)
grant.e2eKey = qr.instanceKey // pin the QR code's key, not the issuer's copy

let mesh = try Mesh(
    tunnel: grant,
    identity: E2EIdentity(
        privateKey: key.privateKey,
        instanceID: qr.instanceID,
        pairing: E2EPairing(id: qr.pairingID, psk: qr.psk)
    )
)
try await mesh.connect() // runs Noise_IKpsk2_25519_AESGCM_SHA256 + confirm
```

- **Handshake & confirmation**: the first connection uses `Noise_IKpsk2_25519_AESGCM_SHA256`, followed by a pairing confirmation (`timeout` `120s`, allowing interactive user approval at the instance). Once confirmed, all subsequent handshakes on that `Mesh` (including reconnects) use `Noise_IK_25519_AESGCM_SHA256`. Persist the paired state and omit `pairing` when constructing future `Mesh` instances. The client never falls back from `IK` or `IKpsk2` to `NK`.
- **Pre-connect validation & redaction**: `e2eIdentity` without `e2eKey`, malformed 32-byte base64url keys or PSK, empty `instanceID`, or `pairing.id` outside `1`–`128` UTF-8 bytes throw `ConfigurationError` before any network I/O. Both `E2EIdentity` and `E2EPairing` omit secrets from `description` and `debugDescription`.
- **E2E failure & recovery contract**:

| Error `code` | `details.reason` / `details.stage` | Retryable | Trigger & recovery |
| --- | --- | --- | --- |
| `unauthenticated` | `pairing_unknown` | `false` | Unknown, already spent, or expired `pairing_id` (distinct from `e2e_handshake_failed`). Obtain a new out-of-band pairing. |
| `unauthenticated` | `e2e_handshake_failed` | `false` | Unknown client key (`IK`), wrong PSK (`IKpsk2`), or wrong pinned `e2eKey`. Re-pair or verify pinned keys. |
| `permission_denied` | `e2e_peer_required` | `false` | Service requires client authentication (`require_e2e_peer`), but the tunnel used `NK`. Supply `E2EIdentity`. |
| `unauthenticated` | `e2e_session_unknown` | `false` | Instance restarted and lost its E2E session table. The client resets the connection and automatically re-handshakes and retries `unary` calls **once**; streams fail and must be re-subscribed. |
| Any non-auth error | `details["stage"] == "e2e_handshake"` | Varies | Transport loss, deadline, or `Router` error during handshake or pairing confirmation; `stage` is preserved in `details` for diagnostics. |
| `unauthenticated` | `tunnel_revoked` (close `4401`) | `false` | Tunnel was revoked. Remembered on the `Mesh`; request a new `TunnelGrant` from your issuer. |

### Built-in Router clients (`mesh.tunnels` and `mesh.auth`)

- **`mesh.tunnels`** (`TunnelsClient` → `meshcall.router.v1.TunnelService`):
  - `open(_ request: OpenTunnelRequest, options:)` → `OpenedTunnel` (`ttlSeconds` default `3600`, valid `1`–`86400`; unversioned service scopes normalize to `.v0`; call `opened.grant(routerURL:)` to build a `TunnelGrant`).
  - `revoke(_ tunnelID: String, options:)` → `Bool`.
  - `list(options:)` → `[TunnelInfo]`.
- **`mesh.auth`** (`RouterAuthClient` → `meshcall.router.v1.AuthService`):
  - Exposes **`whoami(options:)` → `RouterIdentity` only**. Temporary token issuance, renewal, listing, and revocation are not exposed on Swift (they stay with server-side issuers).

For wire-level E2E handshake and tunnel rules, see [`docs/protocol.md#tunnels`](../docs/protocol.md#tunnels) and [`docs/protocol.md#end-to-end-encryption`](../docs/protocol.md#end-to-end-encryption).
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.errors-policies" -->
## Errors, options, policies, and interceptors

### Error model (`ConfigurationError` vs. `MeshCallError`)

Failures fall into two distinct Swift error types:

1. **`ConfigurationError`** — thrown synchronously before any I/O for invalid local configuration (empty or non-`ws://`/`wss://` `Router` URL, mismatched `mtun_e2e.`/`e2eKey`, `e2eIdentity` without `e2eKey`, malformed 32-byte base64url keys/PSK, empty `instanceID` or `instance`, `pairing.id` or `idempotencyKey` outside `1`–`128` UTF-8 bytes, non-positive limits/timeouts, negative `deadlineGrace`, invalid `ReconnectPolicy`, or malformed credentials).
2. **`MeshCallError`** — runtime and RPC errors carrying `code: ErrorCode`, `message: String`, `retryable: Bool`, and `details: [String: JSONValue]`, with typed accessors `.source`, `.reason`, `.instanceID`, `.attempts`, and `.violations` (`[Violation]` with `path`, `code`, `message`).

`ErrorCode` defines all 10 standard protocol codes (`.invalidArgument` / `invalid_argument`, `.methodNotFound` / `method_not_found`, `.unauthenticated` / `unauthenticated`, `.permissionDenied` / `permission_denied`, `.deadlineExceeded` / `deadline_exceeded`, `.cancelled` / `cancelled`, `.unavailable` / `unavailable`, `.resourceExhausted` / `resource_exhausted`, `.protocolError` / `protocol_error`, `.internal` / `internal`) and accepts custom application codes via `ErrorCode("app.v1.foo")` or string literal.

```swift
do {
    let reply = try await chat.send(session: "s1", text: "hi")
    print(reply)
} catch let error as ConfigurationError {
    // Fix invalid local configuration before retrying
} catch let error as MeshCallError where error.code == .unavailable && error.retryable {
    // Connection dropped; safe to retry or re-subscribe
} catch let error as MeshCallError where error.reason == "tunnel_revoked" {
    // Fetch a fresh TunnelGrant from your issuer
}
```

- **Local client rejections**:
  - Metadata keys starting with `meshcall-` (case-insensitive) fail locally with `invalid_argument` (`source: "client"`, `reason` `reserved_metadata`); empty metadata keys fail with `invalid_metadata`.
  - Outgoing frames exceeding `maxFrameSize` (`64 MiB` default) fail only that call with `resource_exhausted` (`reason` `frame_too_large`).
  - `Codable` decode mismatches fail with `protocol_error` (`source: "client"`, `reason` `invalid_response` or `invalid_output_item`) plus redacted `.violations`. Swift checks only `Codable` constraints (types, required keys, `null`), not JSON Schema facets such as `minimum` or `pattern`.
- **Close codes & refused credentials**: close `4401` (`unauthenticated`; whitelisted `details.reason`: `tunnel_revoked`, `tunnel_closed`, `key_changed`, `token_revoked`), `1008` (`permission_denied`, `policy_violation`), and `4403` / `4429` / `4503` (mapped like HTTP `403` / `429` / `503`). An `unauthenticated` close is cached on the `Mesh`: later calls fail immediately with the same error instead of reconnecting.

### Options and policy defaults

| Type & property | Default | Bounds & behavior |
| --- | --- | --- |
| `MeshOptions.credentials` | `nil` | `.bearer(String)` or `.basic(username:password:)`; sent in the `hello` frame |
| `MeshOptions.peerID` | `newID()` | Random 32-char lowercase hex ID |
| `MeshOptions.maxFrameSize` | `64 MiB` | `defaultMaxFrameSize`; must be `> 0` |
| `MeshOptions.handshakeTimeout` | `10s` | Must be `> 0`; pairing confirmation uses `120s` |
| `MeshOptions.deadlineGrace` | `nil` → `max(1s, 10%)` | Local wait past `CallOptions.timeout` before sending `call.cancel`; must be `>= 0` |
| `MeshOptions.pingInterval` / `pingTimeout` | `15s` / `10s` | `pingInterval: nil` disables keepalive; when set, both must be `> 0` |
| `MeshOptions.callOptions` | `CallOptions()` | Default `timeout`, `idleTimeout`, `metadata`, `idempotencyKey`, `idempotent`, `instance` |
| `ReconnectPolicy` (`ReconnectPolicy.default`) | `enabled: true`, `100ms` → `30s`, `2x`, `±20%` jitter, `maxAttempts: nil` | Unlimited attempts after initial connect until closed or call `timeout` expires; `initialDelay > 0`, `maxDelay >= initialDelay`, `multiplier >= 1`, `jitter` in `0...1` |
| `RetryPolicy` (`RetryPolicy.default`) | `enabled: true`, `3` attempts, `100ms` → `2s`, `2x`, `±20%` jitter, `[.unavailable, .resourceExhausted]` | Retries **only `unary`** calls with `retryable == true` when `idempotent == true` or `idempotencyKey != nil`; sets `.attempts` when `> 1`; use `RetryPolicy.disabled` to turn off. Streams never retry |

### Client interceptors (`ClientInterceptor`)

`ClientInterceptor` has signature `@Sendable (ClientCallInfo, ClientCallNext) async throws -> Void` (first interceptor outermost, wrapping every retry attempt). Mutate `info.options` before calling `try await next(info)`, and inspect `info.trailers` after `next` returns on `unary` and `client_stream` calls. Because interceptors return `Void`, returning without calling `next` throws `MeshCallError` with code `internal`, `source: "client"`, and `reason: "interceptor_skipped_next"`.

For the full error and retry specification, see [`docs/protocol.md#errors-and-close-codes`](../docs/protocol.md#errors-and-close-codes) and [`docs/protocol.md#idempotency-keys-and-retries`](../docs/protocol.md#idempotency-keys-and-retries).
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.lifecycle-failover" -->
## Connections, cluster failover, and app lifecycle

### Lazy connect, static URLs, and cluster `Endpoints/list` failover

- **Lazy or eager connect**: `Mesh` opens its single multiplexed WebSocket on the first call, or eagerly via `try await mesh.connect()`. Concurrent callers share one connection attempt, each bounded by its own `CallOptions.timeout` (+ `deadlineGrace`).
- **Static failover**: pass multiple `Router` URLs via `try Router(urls: ["wss://a", "wss://b"])`.
- **Automatic cluster endpoint discovery (`meshcall.router.v1.Endpoints/list`)**: after connecting, `Mesh` periodically calls `meshcall.router.v1.Endpoints/list` (`5s` per-request timeout; stops if the `Router` replies `method_not_found`, retries after `5s` on transient errors).
  - Refresh cadence honors `refresh_after_seconds` clamped to `>= 1s` (no upper clamp; defaults to `60s` when omitted or non-positive).
  - Discovered URLs exclude the active URL/answering node and **never downgrade `wss://` to `ws://`**.
  - On reconnect after a loss, candidate order is: **discovered alternate edges first → remaining static configured URLs (from the rotated cursor) → previously active URL last** (deduplicated).
  - Inspect the current or most recently used endpoint via `await mesh.endpoint`.

### `close()` reusability and `CoreLifetime.deinit`

- Calling `await mesh.close()` on the owning `Mesh` drops the socket and fails in-flight calls with `unavailable`, while keeping the `Mesh` **reusable**: the next call connects again (and re-handshakes E2E tunnels).
- Calling `close()` on a `mesh.withOptions(...)` view is a no-op (only the owning `Mesh` closes the connection).
- When the owning `Mesh`, every `withOptions` view, and every open stream are released, `CoreLifetime.deinit` closes the connection automatically so in-progress reconnect loops stop.

### Foreground liveness probe (`checkConnection`)

Keepalive `ping` frames run every `15s` (`pingTimeout: 10s`). When iOS or macOS suspends an app, the socket may die silently; call `checkConnection(timeout:)` on return to the foreground:

```swift
.onChange(of: scenePhase) { _, phase in
    if phase == .active {
        Task { await mesh.checkConnection() } // default timeout: .seconds(3)
    }
}
```

- `checkConnection(timeout:)` defaults to `3s` (capped at `pingTimeout`), returns `@discardableResult Bool`, and **never initiates a new connection** when already disconnected.
- If the active socket does not answer with `pong` in time, it is dropped immediately so in-flight streams fail with retryable `unavailable` and watchers re-subscribe instead of waiting for the next keepalive cycle.

See [`docs/protocol.md#cluster-endpoint-discovery`](../docs/protocol.md#cluster-endpoint-discovery) and [`docs/protocol.md#liveness`](../docs/protocol.md#liveness) for protocol details.
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.differences" -->
## Differences from full-stack runtimes

| Capability | `meshcall-swift` | Full-stack runtimes (`meshcall-py`, `meshcall-ts`, `meshcall-go`) |
| --- | --- | --- |
| **Service hosting & `LocalRouter`** | Client-only; no `mount` / `serve` or `LocalRouter` | Client + Server + `LocalRouter` |
| **Transports** | `ws://` and `wss://` only | `ws(s)://`, `http(s)://`, `unix://`, `pipe://`, Direct server |
| **Dynamic `CredentialSource`** | Not yet supported (`#83`); static `RouterCredentials` only | Supported (refresh on reconnect / auth errors) |
| **Built-in Router clients** | `mesh.tunnels` (`open`, `revoke`, `list`) and `mesh.auth` (`whoami()` only); no `mesh.registry` | Full `registry`, `auth` (all 5 methods), and `tunnels` |
| **OpenTelemetry** | No built-in OpenTelemetry package | `meshcall[otel]` (Python), `meshcall/otel` (TS Node) |
| **Payload validation** | `Codable` validation only (types, required keys, `null`; open enums) | Full JSON Schema validation in TS; Pydantic in Python; schema validation in Go |
| **Platforms** | Apple platforms only (iOS `16+`, macOS `13+`); no Linux | Cross-platform (Linux, macOS, Windows) |

See [`docs/architecture.md#7-runtime-feature-matrix`](../docs/architecture.md#7-runtime-feature-matrix) for the complete 7-runtime comparison.
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.verify-links" -->
## Verification and documentation

Run builds and tests from `meshcall-swift/` (or use `scripts/check.sh swift` from the repository root):

```bash
swift build
DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer swift test
scripts/check.sh swift   # also runs iOS build, generated client type-checks, and demo/ts2swift
```

Tests run against the shared client conformance harness (`meshcall-conformance env`, see [`meshcall-router/conformance/CLIENTS.md`](../meshcall-router/conformance/CLIENTS.md)), covering all client scenarios marked `// conformance-scenario: <id>` as well as the shared Noise `NK` / `IK` / `IKpsk2` cacophony vectors and `conformance/testdata/e2e_handshakes.json`. The Go fixture is built automatically when `MESHCALL_FIXTURE_BINARY` is unset; point `MESHCALL_FIXTURE` at another runtime's fixture from the repository root:

```bash
MESHCALL_FIXTURE="node meshcall-ts/dist/conformance/fixture.js" swift test
MESHCALL_FIXTURE="uv run --project meshcall-py --locked python meshcall-py/conformance/fixture.py" swift test
```

### Related documentation

- [MeshCall overview](../README.md)
- [Protocol specification](../docs/protocol.md)
- [Runtime architecture](../docs/architecture.md)
- [Building a client-only runtime](../docs/client-runtimes.md)
- [Developer guide](../docs/guide.md)
- [Client conformance harness](../meshcall-router/conformance/CLIENTS.md)
<!-- /mc:block -->
