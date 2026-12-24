# Changelog

All notable changes to MeshCall are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/). The packages (`meshcall` on
PyPI, `meshcall` on npm, the `meshcall-router` binary and the Go module
`github.com/t4wefan/meshcall/meshcall-go`) share one version and are
released together from a `vX.Y.Z` tag; the Go module is versioned by the
matching `meshcall-go/vX.Y.Z` tag.

## [Unreleased]

## [0.5.4] - 2026-12-24

### Added

- **Cordis v4 integration (`meshcall/cordis` & `meshcall/cordis/web`)**:
  - Added optional Cordis v4 (`cordis >=4.0.0-rc.0`, optional peer dependency) subpath exports to the TypeScript SDK:
    - `meshcall/cordis`: `MeshCallClientService`, `MeshCallHostService` (scoped multi-mount server exposure with fail-closed `authorize` via `bailAsync` and onion `invoke` middleware via `cascade`), `MeshCallRpcService`, `defineRpcClientService` (wraps any generated TypeScript client into a typed Cordis `Service<RpcCallInterceptOptions>` with `ctx.intercept` metadata merging and automatic Fiber cancellation of unary, `server_stream`, `client_stream`, and `duplex` calls), `createFiberScopedRpc`, `ensureCordisNamespace`, `isolateServices`, and `renderCordisGlueModule` thin contract-to-Cordis glue generation.
    - `meshcall/cordis/web`: zero-Node-import browser/edge variant (`MeshCallWebClientService` backed by `meshcall/web` plus all client-side Cordis primitives).

## [0.5.3] - 2026-12-22

### Added

- **Router-native tunnel scope intersection (`intersect_scopes`)**:
  - Added optional `intersect_scopes` boolean to `meshcall.router.v1.TunnelService/open`
    (default `false`, preserving strict validation for existing callers) and
    pass-through options in Python (`intersect_scopes=True`), TypeScript /
    `meshcall/web` (`intersectScopes: true`), and Go (`IntersectScopes: true`),
    omitted on the wire when `false` for backward compatibility with older Routers.
  - When enabled, the Router validates scope syntax and enforces issuer `call`
    permissions strictly on every requested `(service, method)` before O(1)
    intersection against the target instance's registered services and methods
    (identical in standalone and cluster modes), returning effective `scopes`
    in `TunnelHost/offer`, cluster persistence, and `open` results, or
    non-retryable `unavailable` (`no_matching_scopes`, with `instance_id`) when
    the intersection is empty — eliminating full `Registry/list` pre-queries.
- **Single-instance Registry lookup & filtered tunnel listing**:
  - Added `meshcall.router.v1.Registry/describe_instance` (`{instance_id}`) for
    O(1) ACL- and tunnel-scoped single-instance inspection (with symmetric
    `unavailable` / `instance_unknown` for absent or hidden instances) across
    Router, Python (`mesh.registry.describe_instance`), TypeScript / `meshcall/web`
    (`mesh.registry.describeInstance`), and Go (`mesh.Registry().DescribeInstance`).
  - Added optional `instance_id` and `principal` exact-match filters to
    `meshcall.router.v1.TunnelService/list` (backward compatible with `{}`) and
    SDK clients (`mesh.tunnels.list(instance=..., principal=...)`,
    `mesh.tunnels.list({ instance, principal })`, `mesh.Tunnels().ListFiltered`).

### Changed

- **Off-lock management response encoding**:
  - Moved response sorting, contract JSON parsing/enrichment, `json.Marshal`,
    and outbox frame serialization for built-in Router management RPCs
    (`Registry/list`, `Registry/describe`, `Registry/describe_instance`,
    `TunnelService/list`, `AuthService/*`, `Endpoints/list`) outside `Router.mu`
    so large management queries no longer stall the Router's forwarding lock.

## [0.5.2] - 2026-12-18

### Added

- **Stateless Ed25519 JWT authentication and on-demand principal revocation**:
  - Added optional `jwt_issuers` configuration to the Router auth document
    (`--auth-file` / `MESHCALL_ROUTER_AUTH`), supporting `EdDSA` (Ed25519)
    offline-signed compact JWTs with multiple `kid` keys (raw base64url,
    standard base64, or PKIX PEM `PUBLIC KEY`), optional `audience`,
    per-issuer `max_ttl_seconds` (default `3600`), and full `roles` / `call` /
    `register` / `instance_ids` permission ceilings without consuming
    `--max-tokens` slots or writing to etcd.
  - Verified JWTs map `sub` to `meshcall-token-principal` (`username:
    "jwt:<issuer>"` in `whoami`), use a bounded verification cache (`4096`
    entries / `30s`) with live expiry and revocation checks, and preserve
    established WebSocket connections past expiry.
  - Added `meshcall.router.v1.AuthService/revoke_principal` (`{principal,
    ttl_seconds?, issuer?}`) for accounts to record lightweight revocations
    (replicated via etcd `revocations/` and Leader-GC'd in cluster mode),
    immediately closing matching live JWT peers with `4401 token_revoked` and
    blocking handshakes with `iat <= not_before`.
  - Added `meshcall-router new-jwt-key [KID [ISSUER]]` helper subcommand to
    generate Ed25519 key pairs and `jwt_issuers` config snippets.

### Changed

- **High-scale Router token capacity, O(1) issuance, and configurable limits**:
  - Replaced O(N) full-table token scans on every `issue_token` call with min-heap
    expiry indexing, O(1) active-token capacity tracking, on-demand eviction at
    capacity, and bounded-batch background reaping while preserving exact expiry
    and live-connection semantics.
  - Moved cluster leader expired-token/tunnel GC onto a dedicated goroutine with
    concurrent batched deletions (`1024` per batch, up to `16` concurrent deletes)
    and no `r.mu` hold during token collection so large backlogs drain rapidly
    without stalling lease `KeepAlive` or call routing.
  - Raised default `--max-tokens` (`DefaultMaxTokens`) from `4096` to `65536`.
  - Added `--max-tunnels` / `MESHCALL_ROUTER_MAX_TUNNELS` (`Config.MaxTunnels`,
    default `65536`) and `--max-routes` / `MESHCALL_ROUTER_MAX_ROUTES`
    (`Config.MaxRoutes`, default `65536`) so previously hardcoded global ceilings
    can be tuned for high-concurrency deployments.

## [0.5.1] - 2026-12-09

### Fixed

- **Router cluster GC, CAS updates, active duplicate takeover, and leak fixes**
  (#104).
  - **Cluster GC & leased tunnel pins**: Deterministic cluster leader now
    periodically garbage-collects expired idle temporary tokens and expired
    unpinned tunnels from the cluster store, while leased
    `pins/tunnels/<tid>/<nodeID>` entries keep active cross-node tunnels alive
    until clients disconnect.
  - **CAS updates & watch-lag resilience**: `renew_token` uses `PutIfExists` so
    it can never resurrect revoked tokens; `revoke_token` writes a revoked
    tombstone before deleting so watchers disconnect live peers;
    `tunnelPeerGone` and tunnel self-heal use `CompareAndPut` against the
    previous serialized entry so stale offline writes never clobber a failover
    host; `closeTunnel` retries store propagation; cross-node tunnel opens
    fetch through on watch lag before returning `instance_offline`.
  - **Active duplicate `instance_id` takeover**: Reconnecting with the same
    authenticated principal now probes the existing local peer with a `ping`
    (2s timeout) and immediately evicts unresponsive half-open TCP ghosts (and
    unclaims in cluster mode) instead of blocking until `IdleTimeout`; live
    peers still reject with `1008` and draining peers return retryable
    `4503 instance_id_held`.
  - **Cross-service pool isolation & resource leak fixes**:
    `pool.rebuildMethods()` now filters strictly by `s.Name == p.name` so
    multi-service disconnects never contaminate sibling service pools;
    half-open circuit-breaker `probing` flags are unconditionally cleared when
    a probe route ends; disconnecting clients fail owned dedup entries and
    prune waiters; HTTP `clientStream` cleanly releases interrupted body reader
    goroutines without disturbing HTTP/1.1 keep-alive connections, and the HTTP
    server sets a `120s` `IdleTimeout`.

## [0.5.0] - 2026-12-01

### Added

- **Credential sources** (#83, item 3). `token` and `tunnel` accept a
  function instead of a fixed value (`Mesh(router, token=fetch)` in Python,
  `new Mesh(router, { tunnel: () => openTunnel() })` in TypeScript and
  `meshcall/web`, `WithTokenSource` / `WithTunnelSource` in Go). The runtime
  asks it before every connection, registration and HTTP request. When the
  Router refuses the old credential (expired at reconnect, revoked), a client
  asks again and retries once, without keeping the refusal for later calls;
  a served instance keeps reconnecting, asking each time, instead of giving
  up on that Router; an HTTP request answered 401 is resent once (not a
  client stream). End-to-end clients handshake anew with each credential and
  keep a confirmed pairing. A failing source fails the attempt as
  `unavailable` / `credential_source`; a credential of the wrong kind raises
  `CredentialSourceError`. Swift and the JVM do not have it yet. See
  docs/protocol.md → Credential sources.
- **Router cluster and automatic edge failover** (Closes #88). Multiple
  `meshcall-router` nodes can form a cluster backed by etcd (`--cluster-etcd`,
  `--cluster-node-id`, `--cluster-peer-url`, `--cluster-public-url`), sharing
  instance directory membership, temporary tokens, revocations, and tunnels
  across all edge Routers with targeted cross-node forwarding, untargeted
  load-balancing, and consistent-hash idempotency deduplication owners. A new
  built-in `meshcall.router.v1.Endpoints/list` service lets Python, TypeScript
  (Node & `meshcall/web`), Go, Swift, and JVM clients and servers discover
  live edge URLs from a single bootstrap address and fail over automatically
  without downgrading `wss://` to `ws://`.
- **Distinct `pairing_unknown` reason on invalid E2E pairings** (Part of #83).
  When `e2e_pairing_psk` returns no usable PSK for an IKpsk2 `pairing_id`
  (unknown, expired, or already spent), instances now refuse with
  `unauthenticated` and `details.reason = "pairing_unknown"` (keeping a
  uniform message) instead of generic `e2e_handshake_failed`, and all client
  runtimes preserve it without retrying.
- **Browser serving in `meshcall/web`** (Closes #83). `meshcall/web` now
  re-exports `@service` / `@method` / `zod` and adds `mesh.mount(...)` and
  `mesh.startServing()` (`WebMeshCallServer`) over `ws://` / `wss://` with zero
  Node imports, so browsers and edge runtimes can register as Router instances
  and serve unary, streaming, duplex, tunnel, and E2E calls.

### Changed

- **Generated clients of targeted services are bound to one instance**
  (breaking). The instance is passed once, when the client is constructed,
  instead of on every call, in every generated language:
  `ActorClient(mesh, instance="a")` (Python), `new ActorClient(mesh, "a")`
  (TypeScript), `NewActorClient(mesh, "a")` (Go),
  `ActorClient(rpc, instance: "a")` (Swift), `ActorClient(rpc, "a")`
  (Kotlin). Methods no longer take `instance`, per-call options cannot
  override it, and `with_options` / `withOptions` keep it. On a tunnel,
  construct the client with the tunnel's instance id. To call another
  instance, make another client; it shares the Mesh. Raw calls
  (`mesh.call_unary(..., instance=...)`, `mesh.unary(..., { instance })`) are
  unchanged.
- **Generated TypeScript clients take any `MeshCallRpc`.** A service with a
  duplex method used to require `MeshCallClient`; every generated client now
  accepts `MeshCallClient`, `meshcall/web`'s `HttpTransport`, a `Mesh` or an
  application's own wrapper, and a duplex method throws a `TypeError` when the
  client it was given has no duplex calls.
- **Python handlers run on the server's own event loop.** `RpcServer`,
  `mesh.serve()` and `mesh.run()` now run handlers, validation and stream
  iteration on the loop that started the server instead of a dedicated
  worker thread, so handlers can use the application's async clients, pools
  and locks (asyncpg, redis.asyncio, httpx, another `Mesh`) without bridging
  back to that loop. Handlers must not block the loop synchronously; move
  blocking work to `asyncio.to_thread`. `isolate_handlers=True` restores the
  previous worker-thread behaviour.

### Fixed

- **Nested objects in TypeScript contracts get named types.** zod inlines
  every nested object, so generated TypeScript typed them as
  `Record<string, unknown>`. The generator now emits an interface for each,
  named by its path (`ListResponse` → `ListResponseSessionsItem`), while the
  client still validates received payloads against the original schema.
- **Generated TypeScript for targeted services compiles** (#73). Optional
  request fields that come before a required parameter (a later required
  field, a targeted method's `options`, a client stream's `items`) are now
  `name: T | undefined` instead of `name?: T`, which TypeScript rejected
  (TS1016). Optional fields of client-stream methods are no longer typed as
  required.
- **Unified optional and nullable field semantics** (Part of #83). Generated
  Python clients now omit `None` optional fields on the wire via
  `model_validate` (and accept `None` before later required parameters without
  syntax errors), while TypeScript servers normalize `null` on `.optional()` and
  `.default(...)` input fields as omitted while keeping `.nullable()`,
  `.nullish()`, and required fields strict.
- **Request parameters that clash with generated names.** A TypeScript client
  method whose request has a field named `options`, `items` or a word strict
  mode reserves (`default`, `delete`, `this`, …) no longer produces a
  duplicate or invalid parameter; the parameter gets a `Value` suffix and the
  request still sends the field under its own name. Similarly, a Python
  `client_stream` method whose request has a field named `items` (or `self` or
  a Python keyword) renames the parameter with a `_value` suffix instead of
  colliding with `items: AsyncIterable[...]` (Part of #83).
- TypeScript: a unary or client-stream call whose signal aborted or whose
  local deadline passed while its `call.open` frame was still being written
  (a busy socket) left an unhandled promise rejection, which takes down
  processes that exit on those. The caller still receives the same error.
- TypeScript: an `e2e_session_unknown` retry now drops only the stale
  socket that received the error instead of closing a newer connection
  opened concurrently by another call (#77).
- E2E handshakes: transient failures during `TunnelHost/handshake`
  (`instance_offline`, `unavailable`, `deadline_exceeded`, `cancelled`,
  connection loss) now preserve their original `code`, `retryable` flag, and
  `details` with `details.stage = "e2e_handshake"` across all five client
  runtimes instead of collapsing into non-retryable `e2e_handshake_failed`
  (#76).

## [0.4.0] - 2026-11-21

### Added

- **Temporary token `principal` propagation**: `AuthService/issue_token` now
  accepts an optional issuer-chosen `principal` (at most 512 UTF-8 bytes),
  reported by `issue_token`, `list_tokens` and `whoami`. For every call routed
  from that token (WebSocket and HTTP alike), the Router strips any
  caller-supplied `meshcall-token-*` metadata (case-insensitively), injects
  `meshcall-token-principal`, and scopes idempotent unary deduplication by
  token principal. Server runtimes expose it on the call context on Router
  connections only (`ctx.token_principal` in Python, `ctx.tokenPrincipal` in
  TypeScript, `ctx.TokenPrincipal` in Go). In Go, `AuthClient.IssueToken` now
  takes `IssueTokenRequest{Scopes, TTLSeconds, Principal}` (matching
  `TunnelsClient.Open`).

- **Swift client runtime** (`meshcall-swift/`, a Swift package for iOS 16 and
  macOS 13). `Mesh(Router(…))` or `Mesh(tunnel: grant)` calls services through
  the Router in every shape: `unary`, `serverStream` (an `AsyncSequence` whose
  credit follows consumption), `clientStream` and `duplex`, with timeouts,
  cancellation, metadata, retries, interceptors, reconnects and end-to-end
  sealed tunnels (`TunnelGrant` with `e2e_key`). `checkConnection(timeout:)`
  drops a connection the system cut while the app was suspended. Client only.
- **`meshcall generate --language swift`**: one file of `Codable` types and an
  async client. The single-file generators now share a target registry and a
  language-neutral client model (`internal/codegen`), so the next language
  (Kotlin) adds one file.
- **Client conformance** (`meshcall-conformance env`,
  `meshcall-router/conformance/CLIENTS.md`): a Router, a proxy that can stall
  or cut connections, and any runtime's fixture, driven over stdin, plus 34
  client scenarios each client runtime must cover or skip with a reason.
- `demo/ts2swift`: a TypeScript service called through a generated Swift client.
- **JVM client runtime** (`meshcall-jvm/`, Kotlin, callable from Java; Android
  API 24+ and any JVM, Java 11 bytecode). `Mesh(Router(…))` calls services in
  every shape: `suspend` unary and client-stream calls, cold `Flow` server
  streams whose credit follows collection, and `DuplexCall`, with the same
  timeouts, cancellation, metadata, retries, interceptors, reconnects,
  `checkConnection()` for apps returning to the foreground, and end-to-end
  sealed tunnels. Java callers get `CompletableFuture`s and `StreamObserver`s.
  Apps need Kotlin 2.1 or later; no R8 rules are needed. Client only.
- **`meshcall generate --language kotlin`**: one file of kotlinx.serialization
  classes and a client with suspend / `Flow` methods plus `…Async` variants for
  Java. The client conformance suite covers the JVM runtime (34 of 34).

- **Tunnels: instance-scoped connections through the Router** (#63). A trusted
  issuer (an account or API key with `meshcall.router.v1.TunnelService/*`)
  opens a tunnel for one instance with `mesh.tunnels.open(instance=…,
  scopes=…, principal=…, ttl_seconds=…)` (TypeScript `mesh.tunnels.open({…})`,
  Go `mesh.Tunnels().Open(ctx, …)`); `revoke` and `list` complete the API.
  The Router offers the tunnel to the instance, which opts in at mount
  (`accept_tunnels=True` or a hook, `on_tunnel_closed=`; TypeScript
  `acceptTunnels` / `onTunnelClosed`; Go `WithAcceptTunnels` /
  `WithTunnelClosed`), and returns the `mtun_…` credential only once it
  accepts. A client connecting with it (`Mesh(router, tunnel=cred)`,
  `{ tunnel }`, `WithTunnel(cred)`) sees only that instance's scoped methods —
  Registry and `/v1/openapi.json` included — without naming the instance,
  and cannot register or issue. The Router sets `meshcall-tunnel-id` /
  `meshcall-tunnel-principal` on every call and strips those keys from every
  other client; services read them as `ctx.tunnel` (Go `ctx.Tunnel`). The TTL
  bounds new connections only, `revoke` closes connections at once, and a
  reconnecting instance is offered its tunnels again. New error reasons:
  `tunnel_rejected`, `tunnel_scope`, `instance_offline`.
- **End-to-end sealed tunnels** (#63). `tunnels.open(..., e2e_key=…)` pins
  the instance's X25519 public key, which the issuer knows from provisioning
  it; the instance holds the private key (`mount(..., e2e_private_key=…)`,
  TypeScript `{ e2ePrivateKey }`, Go `WithE2EPrivateKey`; keys from
  `generate_e2e_key()` / `generateE2EKey()` / `GenerateE2EKey()`) and refuses
  offers pinning another key. A client given the same key
  (`Mesh(router, tunnel=…, e2e_key=…)`, `{ tunnel, e2eKey }` in Node and
  `meshcall/web`, Go `WithE2EKey`) runs a `Noise_NK_25519_AESGCM_SHA256`
  handshake with the instance through `meshcall.router.v1.TunnelHost/handshake`
  and then seals every payload, metadata entry and error message in a new
  `sealed` frame field; the Router routes on the clear header, cannot read
  the content and refuses plain and HTTP calls on such a tunnel. A key the
  client never got from the Router means no man in the middle and no
  plaintext fallback. Each handshake is bound to the tunnel whose credential
  the client holds (the prologue carries the credential's SHA-256, which the
  Router passes to the instance as `credential_digest`), so a relay holding
  another credential cannot move a client's session to another tunnel. E2E
  credentials start with `mtun_e2e.`: a Mesh given one without the key, or a
  key with a plain credential, refuses before connecting. `require_e2e=True`
  at mount (`requireE2E`, `WithRequireE2E()`) refuses plain tunnels for those
  services; the issuer's `tunnel_rejected` says why. Calls to the Router's own
  services stay clear on E2E connections. Services see `ctx.tunnel.sealed`.
  New error reasons: `tunnel_e2e_required`, `e2e_handshake_failed`,
  `e2e_session_unknown` (the client handshakes again for any call shape),
  `e2e_frame_rejected` (a frame altered on the way; the session stays).
  Python needs the new `meshcall[e2e]` extra (`cryptography`); TypeScript
  uses WebCrypto; Go the standard library. The conformance suite checks it
  against every runtime with its own Noise implementation.
- **Clients that authenticate themselves on end-to-end tunnels**, so an
  instance can refuse every client it does not know even when the Router lets
  it through. A client with a key of its own (`E2EIdentity`:
  `Mesh(..., e2e_identity=…)`, `{ e2eIdentity }`, Go `WithE2EIdentity`, and
  in Swift and the JVM next to the tunnel grant) handshakes with
  `Noise_IK_25519_AESGCM_SHA256`; the instance asks `authorize_e2e_peer`
  (`authorizeE2EPeer`, `WithAuthorizeE2EPeer`) whether it knows the key. A new
  client pairs once with `Noise_IKpsk2_25519_AESGCM_SHA256` and a one-time
  pairing id and PSK the device's owner shows out of band
  (`generate_e2e_psk()`, looked up with `e2e_pairing_psk`): the session waits
  until the client proves the PSK, and only then is the hook asked with the
  `pairing_id`, so seeing the pairing on the wire is not enough to pair or
  to spend it; later handshakes, reconnects included, use IK. The prologue of
  both also binds the instance id. Handlers see `ctx.e2e` (`protocol`,
  `session`, `peer_key`, `pairing_id`). `require_e2e_peer=True` at mount
  (`requireE2EPeer`, `WithRequireE2EPeer()`) serves those services only to
  authenticated clients and refuses everything else, tunnelled or not, with
  the new reason `e2e_peer_required`. A client may pin the instance's key
  itself instead of taking the issuer's copy. Every refused handshake reads
  the same (`e2e_handshake_failed`). NK stays as it was for clients without
  a key. New test vectors (`noise_ik…`, `noise_ikpsk2…`, `e2e_handshakes.json`)
  and conformance scenarios cover every runtime.
- **Instance-bound registration credentials**: `instance_ids` on accounts, API
  keys and token scopes (`RouterScope(instance_ids=[…])`) restricts the ids a
  credential may register under.
- **Browser WebSocket transport in `meshcall/web`**: a `ws://` / `wss://`
  Router now uses the platform `WebSocket`, with every call shape including
  duplex; credentials travel in the new `hello.authorization` field (failures
  close with 4401). `--http-cors-origin` also governs cross-origin WebSocket
  upgrades.
- CLI: `meshcall --tunnel mtun_… call …`; `meshcall router inspect` lists the
  caller's tunnels (never their credentials); a `tunnel_scope` error hints at
  the tunnel's instance.
- Conformance: six tunnel scenarios (consent, scoping across every shape and
  over HTTP, unforgeable identity, revoke vs. expiry, instance reconnect,
  instance-bound registration); fixtures gain `tunnel_info` and
  `closed_tunnels`. `Router.DropInstance` lets tests drop an instance's
  connection.

- **Renewable, long-lived temporary tokens** (#67). `AuthService/renew_token`
  moves a token's expiry forward without a new secret or a reconnect
  (`mesh.auth.renew_token(id, ttl_seconds=…)`, TypeScript `renewToken`, Go
  `RenewToken`, CLI `meshcall token renew TOKEN_ID --ttl DURATION`); only the
  issuer may renew, and an expired, revoked or unknown token answers
  `invalid_argument` / `token_expired`. `AuthService/list_tokens`
  (`list_tokens()`, `listTokens()`, `ListTokens`) and `meshcall router
  inspect` show the caller's tokens with expiry and live connection count,
  never secrets. New Router flags `--token-max-ttl` (default 30 days; longer
  requests answer `invalid_argument` / `ttl_too_long` with `max_ttl_seconds`,
  and a TTL below 1 answers `ttl_invalid`)
  and `--max-tokens` (default 4096).

### Changed

- **`token_id` is now a random `tok_…` id**, independent of the secret; it used
  to be the secret's SHA-256 digest. Treat ids as opaque: tokens do not survive
  a Router restart, so no stored id changes shape under a running token.
- A service instance stops re-registering with a Router that refuses its
  credentials (`unauthenticated`), and logs why, instead of retrying with
  backoff. When every Router has refused it, `mesh.run()` / `serve()` /
  `Serve()` ends with that error so a supervisor can restart it with new
  credentials (`RpcServer.wait_refused()`, `MeshCallServer.refused`,
  `Server.Refused()`).
- `revoke_token` closes connections with 4401 `token_revoked`, so calls fail
  with `unauthenticated` / `token_revoked` rather than a retryable lost
  connection, and clients do not reconnect. A tunnel closed because the
  instance's key changed closes its connections with 4401 `key_changed`
  (was `tunnel_closed`).
- `meshcall/web`'s `Mesh` refuses unknown options with a `TypeError`, including
  `credentials`, which used to leave the Mesh quietly anonymous. A malformed
  end-to-end key is a `TypeError` in TypeScript (was `RangeError`), like the
  other configuration errors.
- `whoami` reports `instance_ids` for a token bound through its scopes.
- Temporary-token expiry bounds new connections only, as for tunnel
  credentials: a connection authenticated before expiry keeps its calls and
  registrations until it closes or the token is revoked (it was closed at
  expiry). `revoke_token` still closes every connection at once, past expiry
  too. `issue_token` accepts TTLs up to `--token-max-ttl` (was 3600 s); the
  runtime default stays 900 s.
- `meshcall/web`'s `Mesh` picks its transport from the Router URL like the
  Node `Mesh`: `ws://` / `wss://` now connects over WebSocket instead of HTTP.
  Use an `http://` / `https://` URL for the fetch-based HTTP transport.
- `MeshCallRpc.duplex` and generated TypeScript clients return the
  `RpcDuplex` interface instead of the Node-only `MeshCallDuplexCall` class,
  so generated duplex methods work on a browser `Mesh`.
- `token=` / `{ token }` / `WithToken` refuse a tunnel credential with a hint
  to pass it as `tunnel`.

- Request metadata keys starting with `meshcall-` are refused in any letter
  case, with `invalid_argument` / `reserved_metadata` in every runtime (was
  `ValueError` in Python and `RangeError` in TypeScript; Go did not check).
  `meta()` / `Meta[T]` match reserved keys exactly.
- Clients report how the Router ended a connection, alike in Python,
  TypeScript and Go: an upgrade refused with HTTP 401 / 403 / 429 is
  `unauthenticated` / `permission_denied` / `resource_exhausted` (Python no
  longer raises websockets' `InvalidStatus`); a close with 4401 is
  `unauthenticated`, a close with 1008 `permission_denied` /
  `policy_violation` carrying the Router's reason (a refused registration now
  says why, e.g. an `instance_id` outside `instance_ids`). Clients stop
  reconnecting after either. Credentials in `hello` are refused with close
  status 4000 + the HTTP status the header path gets (4401, 4403, 4429,
  4503), so a browser sees a tunnel at its `max_connections` as retryable
  `resource_exhausted`, not an authentication failure. After a 4401 a client
  fails later calls with the same error, reason included, without
  reconnecting. `TunnelService` errors carry `details.source: "router"`.
- `TunnelService/open` is checked by the Router only: a TTL out of range is
  `invalid_argument` in every runtime (was pydantic's `ValidationError` in
  Python and `RangeError` in TypeScript).
- `issue_token` returns the effective scopes, including `instance_ids`
  inherited from the issuer.

### Fixed

- Revoking a tunnel while an HTTP call was in flight on it crashed the Router
  (a nil connection); the call now answers 401 with the reason.
- Python: a stream consumer could hang forever when its connection closed while
  a credit frame was being sent.
- `scripts/check.sh py` installs the TypeScript dependencies its interop tests
  need, so it works on a fresh clone.
- A tunnel call with `"metadata": null` no longer drops the connection.
- The Router strips `meshcall-tunnel-*` metadata in any letter case, so a
  mixed-case key cannot reach a handler that reads metadata case-insensitively.
- Revoking a tunnel closes its connections with 4401 `tunnel_revoked`, so calls
  in flight fail with `unauthenticated` / `tunnel_revoked` instead of a bare
  "Connection was lost".
- `meshcall --tunnel … call` reports the Router's `tunnel_scope` for a method
  outside the tunnel instead of its own `method_not_found`.

## [0.3.0] - 2026-10-18

### Added

- **Four-layer peer architecture (`Service & Contract`, `Router` & `LocalRouter`, `Mesh`, `GeneratedClient`)**:
  - `Router` is a pure endpoint descriptor (`ws://`, `wss://`, `http://`, `https://`, `unix://`, `pipe://`, or a failover list of URLs).
  - `LocalRouter` manages a local `meshcall-router` subprocess (`LocalRouter(port=...)` in Python, `LocalRouter.start(...)` / `new LocalRouter(...)` in TypeScript, `meshcall.StartLocalRouter(...)` / `meshcall.NewLocalRouter(...)` in Go). Passing an unstarted `LocalRouter` to `Mesh` automatically starts the subprocess when `Mesh` serves or connects and stops it when `Mesh` closes.
  - `Mesh` is the peer runtime that mounts services (`mesh.mount(svc)`), serves them (`mesh.run()`, `mesh.serve()`, `mesh.startServing()`, `mesh.Serve()`), multiplexes a single client connection across generated clients (`ChatClient(mesh)` / `new ChatClient(mesh)` / `NewChatClient(mesh)`), and exposes the Router's built-in services on `mesh.registry` (`list`, `describe`) and `mesh.auth` (`whoami`, `issue_token`, `revoke_token`).
- **Semantic method decorators and dependency injection** (#53). `@query`, `@mutates`
  and `@stream` (Python/TypeScript) and `Query`, `Mutates`, `StreamServer`,
  `StreamClient`, `Duplex` (Go) declare all call shapes (`DuplexChannel[In, Out]` / `DuplexChannel<In, Out>` for restricted duplex methods with `@mutates(reason=...)`).
  Dependencies (`@dependency` / `dependency()` / `Provide`) and metadata
  parameters (`meta("key")` / `FromMeta`) are resolved per call, cached within
  the call, cleaned up through `yield`, and stripped from contracts and
  generated clients; a provider that yields runs its cleanup when the call
  ends (commit on success, rollback on error or cancellation).
- **1:1 generated signatures**: generated clients take the same business
  parameters as the server handler, in the same order (client streams put the
  stream last); per-call options move to `.with_options(...)` /
  `.withOptions(...)` / `.WithOptions(...)`. TypeScript services can declare
  parameters inline (`input: { session_id: z.string() }`) and Go services can
  be defined by struct reflection.
- `best-practice/` shows a transactional session-store dependency, a
  TypeScript CLI and a Go client over one Router.
- **HTTP client transport in every runtime**. Passing an `http://` or `https://`
  `Router` to `Mesh` (including browser-safe `Mesh` and `Router` in `meshcall/web`)
  speaks the Router's HTTP v1 API. Unary calls (with idempotent retry),
  server and client streams, and the built-in `mesh.registry` / `mesh.auth`
  calls work identically to WebSocket; duplex is WebSocket-only and raises
  `method_not_found` with `reason: "duplex_over_http"`.

### Changed

- **Generated clients take options only through `with_options`** (#55).
  Python generated methods no longer end with `timeout` / `idle_timeout` /
  `metadata` / `idempotency_key` keywords (a targeted service's client still
  requires `instance`, so naming an instance stays a compile-time rule).
- **TypeScript services are classes with zod schemas** (#49), like Python's
  `@service` classes with Pydantic models. `defineService`, `defineType` and
  the `unaryMethod` / `serverStreamMethod` / `clientStreamMethod` /
  `duplexMethod` builders are replaced by `@service`, `@query`, `@mutates`,
  and `@stream`. `z` is re-exported from `meshcall`.
- **Removed experimental subscriptions (`cursor` / `resume` and `Topic`)**:
  resumable stream cursor conventions are application-level parameters on
  `@stream` methods rather than a separate protocol/contract primitive.
- **Removed legacy `ClientBase` underscore aliases** in Python (`_unary`,
  `_server_stream`, `_client_stream`, `_duplex`); callers use `call_unary`,
  `call_server_stream`, `call_client_stream`, and `call_duplex`.

## [0.2.1] - 2026-10-16

### Fixed

- **A frame over the size limit fails only its call** in every runtime,
  with non-retryable `resource_exhausted` (`reason: "frame_too_large"`,
  `source` the side that refused to send it), and the connection stays
  open. Before, a Python server whose response was too large sent nothing,
  so the caller waited for its deadline; a TypeScript server closed the
  connection; and the Go runtime sent the frame, so the receiving peer (the
  Router, for an instance) closed the whole connection and failed every call
  on it. An oversized input stream item also cancels the call at the peer.
  See [docs/protocol.md](docs/protocol.md#frame-size).

## [0.2.0] - 2026-10-15

### Security

- The Registry (`router inspect`, `GET /v1/services`) shows only services and
  methods the caller may call, with contract entries filtered the same way;
  describing a forbidden service is indistinguishable from describing a
  missing one. Previously any identity allowed on the Registry saw every
  registered service.

### Changed

- **Frames may be up to 64 MiB by default** (was 1 MiB), which is also the
  ceiling; `--max-frame-size` / `max_frame_size` / `maxFrameSize` /
  `MaxFrameSize` still lower it. The Router's per-peer queue is configurable
  with `--outbox-size` (Python `outbox_size`, TypeScript `outboxSize`),
  default 256 MiB and at least the maximum frame size; it replaces the fixed
  "8 MiB or twice the frame size". The limits are documented in
  [docs/protocol.md](docs/protocol.md#frame-size).
- The Router no longer caps a peer's queue at 256 frames, which dropped
  well-behaved clients with many concurrent streams: it counts each call's
  stream credit and fails an item beyond it with `protocol_error`
  (`reason: "flow_control_violation"`) and a `call.cancel` to the instance,
  without closing a connection; an overrunning instance counts as a breaker
  failure.
- Generated TypeScript clients declare server streams as `RpcStream<T>`
  (implemented by `MeshCallServerStream`) and import runtime types with
  `import type`.
- Sticky balancing uses rendezvous hashing: an instance joining or leaving
  moves only its own keys instead of remapping every key.
- **Duplex is a supported, restricted shape** (#26). It must be declared
  with a reason (`@method.duplex(reason=…)` / `duplexMethod({ reason })`),
  which goes into the contract as `duplex_reason` and shows in `router
  inspect`. The handler iterates an `RpcDuplex` / `DuplexChannel`, sends
  output on it and returns nothing: the optional result value and
  `RpcDuplexClient.result()` are gone, and the client's output iteration
  ends with the call. Duplex methods cannot be `idempotent` or `read_only`,
  take no idempotency key (`invalid_argument`, `reason:
  idempotency_key_on_duplex`, from the Router and from servers) and are
  never retried. A `RpcDuplex` parameter on a plain `@method()` is now an
  error instead of an inferred duplex.
- **Authenticate at connect, authorise at call.** With accounts configured,
  a connection or HTTP request without credentials is the reserved user
  `anonymous` instead of being refused; it may call only what its auth-file
  entry grants (nothing by default). Invalid credentials are still refused
  at connect. Every forbidden call is `permission_denied`, whether or not
  the target exists. Temporary tokens now start with `mt_`.
- `meshcall init` installs the skill at `.agents/skills/meshcall/SKILL.md`
  with a marked section in `AGENTS.md` by default (was
  `.claude/skills/…`); `--agent claude|cursor|copilot|windsurf|all` writes
  agent-specific files instead.

### Added

- **Graceful Router shutdown** (#8). On SIGTERM/SIGINT the Router drains:
  `/readyz` answers 503, new connections get HTTP 503 and new calls
  retryable `unavailable` (`reason: "router_draining"`), idle connections
  close with WebSocket 1001 at once and busy ones after their last call, and
  after `--shutdown-timeout` (default 10 s) the calls still in flight end
  with retryable `unavailable` (`reason: "router_shutdown"`) and a
  `call.cancel` to the instance. A second signal skips the wait. `Close()`
  (and a launcher closing the Router's stdin) now ends calls the same way
  instead of dropping connections. Go embedders get `Router.Shutdown()`.
- `--max-calls-per-connection` (default 1000, `0` for no limit): a further
  `call.open` on that connection fails with retryable `resource_exhausted`
  (`reason: "overloaded"`).
- Go runtime (#19): `github.com/t4wefan/meshcall/meshcall-go` — services
  (`HandleUnary`, `HandleServerStream`, `HandleClientStream`,
  `HandleSubscription`, `HandleDuplex`) with contracts and JSON Schema from
  struct tags, validation, contract warnings and strict mode, interceptors,
  trailers, deadlines, idle timeouts, max in-flight, targeted services,
  Router mode with reconnect and drain, and direct mode over TCP, Unix
  sockets and Windows named pipes; clients with typed calls, retry,
  reconnect, failover, subscriptions with resume and local validation. It
  passes the conformance suite, interoperates with Python and TypeScript
  both ways, and `meshcall generate --language go` writes typed Go clients.
- Web client (#12): `meshcall/web` exports `MeshCallHttpClient`, a client
  over HTTP v1 with `fetch` and no Node imports (browsers, Deno, Bun, edge
  runtimes, Node 18+), with the same options, errors, local validation,
  unary retry and subscription resume as `MeshCallClient`. Generated
  TypeScript clients take the `MeshCallRpc` interface both clients
  implement (services with duplex methods still take `MeshCallClient`) and
  import only types from `meshcall`, so they bundle for browsers; CI
  bundles both for the browser platform.
- Observability (#7): opt-in OpenTelemetry interceptors —
  `meshcall.otel.client_interceptor()` / `server_interceptor()`
  (`meshcall[otel]`) and `otelClientInterceptor()` /
  `otelServerInterceptor()` from `meshcall/otel` — with a span per call,
  `meshcall.calls` / `meshcall.call.duration` metrics, and W3C trace context
  carried in call metadata, so one trace spans Python, TypeScript and the
  Router. The Router serves Prometheus metrics (calls by code, durations,
  connections, routes, per-instance in-flight and breaker state, outbox
  drops) on a separate opt-in listener, `--metrics-listen`.
- Subscriptions (#14): `@method.subscription(cursor=, resume=)` /
  `subscriptionMethod({ cursor, resume })` declare a server stream that
  clients resubscribe to after a retryable failure or dropped connection,
  resuming after the last item's cursor, with no default timeouts
  (`call_subscription` / `MeshCallClient.subscribe`, generated clients
  included). The contract gains `subscription`; `router inspect` tags it.
  `Topic[T]` / `Topic<T>` fan out events in process, with a bounded queue
  per subscriber (`slow_subscriber`) and optional replay history
  (`cursor_expired` when a cursor is older than it); Python's `publish` is
  safe from any thread or loop.
- Windows named pipes (#29), Windows' local transport in place of Unix
  sockets: `meshcall-router --pipe NAME` (`MESHCALL_ROUTER_PIPE`), `pipe=` /
  `pipe:` on the Python and TypeScript Router launchers, clients and
  servers, and `--router pipe://NAME` (and `unix:///path`) in the CLI. A
  pipe admits only the Router's user, SYSTEM and Administrators. Each
  platform refuses the other's local transport with a hint. CI runs the Go,
  Python and TypeScript suites, interop and conformance on Windows, over a
  pipe and TCP; conformance also runs over the local transport elsewhere
  (`meshcall-conformance --transport local`).
- Duplex in TypeScript: `duplexMethod`, `MeshCallClient.duplex()` returning
  `MeshCallDuplexCall` (`send`, `closeSend`, async iteration, `cancel`),
  generated TypeScript clients for duplex methods, and `meshcall call
  … --stdin` for duplex calls (each line is sent as it is read). Python's
  `RpcServerStream` declares `async with` (cancel on exit), so type
  checkers accept it on every stream.
- API keys: `api_keys` in the auth file (SHA-256 digests, generated by
  `meshcall-router new-api-key ID`), sent as `Authorization: Bearer mk_…`;
  one hash lookup per check, kept across restarts.
- Successful Basic checks are cached for a minute; failures are not.
- `--max-anonymous-connections` (default 1000) caps anonymous WebSocket
  connections within `--max-connections`.
- Router configuration from the environment: every flag has a
  `MESHCALL_ROUTER_<FLAG>` variable (the command line wins), and
  `MESHCALL_ROUTER_AUTH` carries the auth document inline as an alternative
  to an auth file.
- `--max-connections` (default 10000; launchers: `max_connections` /
  `maxConnections`) caps open WebSocket connections, refusing more with
  `503` and `Retry-After`; HTTP calls are not counted. HTTP request bodies
  that stop arriving for `--idle-timeout` are cut off.
- HTTP calls through the Router (#31; `POST /v1/call/{service}/{method}` on
  the same listener), stable under `/v1`: unary calls; server streams as
  NDJSON envelopes (`{"item"}` per item, then `{"end": {"trailers"}}` or
  `{"error"}`); client streams from an NDJSON body read only as fast as the
  instance grants credit; duplex refused with `405`. Same accounts/tokens,
  permissions, deadlines, balancing, dedup and targeting as WebSocket
  calls; headers carry timeouts, idempotency keys, instance and metadata;
  errors map to HTTP statuses; closing the request cancels the call.
  `--http-default-timeout` (30 s for unary and client-stream calls without
  a timeout) and `--http-max-timeout`; `--http-max-inflight` (429 beyond,
  separate from WebSocket connections); CORS allowlist
  `--http-cors-origin`; `GET /v1/services` mirrors the Registry and
  `GET /v1/openapi.json` is OpenAPI 3.1 generated from the contracts the
  caller may call; `/healthz` and `/readyz`. `meshcall call --http`.
  Conformance scenarios drive the Python, TypeScript and Go fixtures over
  HTTP.
- Generated Python unary methods take `idempotency_key=` (TypeScript
  methods already accept `idempotencyKey` in their options), so retry-safe
  mutating calls no longer need `ClientBase.call_*`.

### Fixed

- A method with balance kind `disabled` and several live instances failed
  with reason `no_instances`; it now reports `balance_disabled`, as
  documented (still retryable: instances overlap during a handover).
- TypeScript: a draining server no longer drops a result that is still
  being sent (the caller saw `instance_lost`).
- TypeScript: one reconnect loop per Router link; two could run at once,
  registering twice and losing the drain.
- Generated TypeScript client modules import nested model types, so the
  generated package compiles.

## [0.1.0] - 2026-10-14

First public release of the `meshcall/1` protocol, the Python and TypeScript
runtimes, the standalone Go Router, and the unified `meshcall` CLI.

### Added

- **Runtimes & Transport**:
  - Python runtime (`meshcall` on PyPI): Pydantic service contracts (`@service`,
    `@method`, `@server_stream`, `@client_stream`, `@duplex`), `RpcServer`,
    generated typed clients, WebSocket Direct and Router drivers over TCP or
    Unix sockets.
  - TypeScript runtime (`meshcall` on npm): JSON Schema service contracts
    (`defineService`, `unary`, `serverStream`, `clientStream`, `duplex`),
    `MeshCallServer`, `MeshCallClient`, WebSocket Direct and Router drivers.
  - Unary, server-streaming and client-streaming calls with item credit flow
    control, cancellation and half-close; duplex as an experimental shape.
  - Relative call timeouts (`timeout_ms`) enforced by server, Router and client;
    stream idle timeouts; call metadata and response trailers; protocol-level
    keepalive; unknown-field tolerance for forward compatibility.
  - Client and server interceptor chains.
- **Standalone Go Router**:
  - Account authentication and scoped temporary tokens (`issueToken`,
    `revokeToken`), plus `meshcall.router.v1.Management` (`snapshot`, `drain`).
  - Load balancing (`round_robin`, `least_inflight`, `random`, `sticky`,
    `disabled`) with per-method routing so instances of one service may
    register supersets of each other's methods during rolling upgrades (#9).
  - Targeted calls (`instance_id` on server drivers and `call.open`,
    `@service(targeted=True)` / `defineService({ targeted: true })`,
    `meshcall call --instance ID`).
  - Multiple Router endpoints: clients fail over between Routers; Router-mode
    servers hold one registration per Router without Router-side coordination.
  - Reliability without Router state: `max_inflight` per instance enforced
    locally and announced to the Router; per-instance circuit breaker with
    half-open probing; idempotency keys on `call.open` with duplicate unary
    call join/replay; built-in client `RetryPolicy`; graceful drain
    (`server.drain` / `server.drain.ack`).
- **Contracts, Validation & Strict Mode**:
  - Service names normalised to carry a version segment (`chat` → `chat.v0`;
    `chat.v1`, `demo.v1.Greeting`).
  - Service and method `description` (from docstrings / JSDoc or explicit
    options), method `annotations` (`idempotent`, `read_only`, `destructive`)
    and `deprecated`.
  - Advisory contract warnings (`W001`–`W006`) with actionable hints, fatal
    under `MESHCALL_STRICT=1`.
  - Typed error subclasses per protocol code in Python and TypeScript with
    `source`, `reason`, and `details.violations`; both Python and TypeScript
    generated clients validate responses and stream items against contract
    schemas.
- **Unified Go CLI & Bundled Binaries**:
  - Single Go `meshcall` CLI (`generate`, `export`, `router inspect`,
    `router install`, `call`, `init`), launched transparently via
    `uv run meshcall` and `npx meshcall`.
  - `meshcall router inspect` and `meshcall call` query live contracts from
    `meshcall.router.v1.Registry` (`list`, `describe`) with contract-aware
    error hints.
  - `meshcall init` installs the first-party agent skill
    (`.claude/skills/meshcall/SKILL.md`) and `AGENTS.md` section.
  - Platform-specific `meshcall-router` and `meshcall` binaries ship inside
    PyPI platform wheels and npm `meshcall-router-<os>-<cpu>` optional
    dependencies across 14 OS/architecture targets (Linux, macOS, Windows,
    FreeBSD), falling back to a checksummed GitHub release download only on
    unbundled platforms.
- **Conformance Suite**:
  - `meshcall-conformance` runner in Go with reference fixtures for Python and
    TypeScript.

[Unreleased]: https://github.com/t4wefan/meshcall/compare/v0.5.4...HEAD
[0.5.4]: https://github.com/t4wefan/meshcall/compare/v0.5.3...v0.5.4
[0.5.3]: https://github.com/t4wefan/meshcall/compare/v0.5.2...v0.5.3
[0.5.2]: https://github.com/t4wefan/meshcall/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/t4wefan/meshcall/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/t4wefan/meshcall/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/t4wefan/meshcall/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/t4wefan/meshcall/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/t4wefan/meshcall/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/t4wefan/meshcall/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/t4wefan/meshcall/releases/tag/v0.1.0
