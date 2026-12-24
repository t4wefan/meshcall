<!-- mc:block id="pkg.ts.overview" -->
# meshcall (TypeScript SDK)

**English** | [简体中文](https://github.com/t4wefan/meshcall/blob/main/meshcall-ts/README.zh-CN.md)

Asynchronous, typed streaming RPC for Node.js, browsers, Deno, Bun, and edge runtimes. Services are `@service` classes validated with Zod v4 (`z` is re-exported), register with the standalone Go Router through `Mesh`, and interoperate with Python, Go, Swift, and Kotlin/JVM peers.

| Capability | `meshcall` (TypeScript) |
| --- | --- |
| **Minimum runtime** | Node `>= 20` (ESM, `zod ^4`, TypeScript 5+ TC39 decorators) + modern browsers / Deno / Bun / Edge |
| **Role** | Full-stack Node runtime (Client + Server + `LocalRouter`) + browser `meshcall/web` client & `wss://` server (`WebMeshCallServer`) |
| **Subpath exports** | `meshcall` (`.`), `meshcall/web` (`./web`, zero Node imports), `meshcall/otel` (`./otel`), `meshcall/cordis` (`./cordis`), `meshcall/cordis/web` (`./cordis/web`, zero Node imports) |
| **Transports** | Node: `ws(s)://`, `http(s)://`, `unix://`, `pipe://`, Direct (`MeshCallServer`); Web: `ws(s)://` (Client + Server), `http(s)://` (Client) |
| **Security & HA** | Tunnels, E2E (`Noise_NK_25519_AESGCM_SHA256` / `Noise_IK_25519_AESGCM_SHA256` / `Noise_IKpsk2_25519_AESGCM_SHA256` via WebCrypto), `CredentialSource`, cluster `meshcall.router.v1.Endpoints/list` failover |
| **Code generation** | `meshcall generate --language typescript` (also `python`, `go`, `swift`, `kotlin`) |
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.install" -->
## Install

Requires **Node `>= 20`** and ESM (`"type": "module"`).

```bash
yarn add meshcall zod
# or: npm install meshcall zod

# Optional peer dependency for OpenTelemetry (meshcall/otel):
yarn add @opentelemetry/api

# Optional peer dependency for Cordis v4 integration (meshcall/cordis, meshcall/cordis/web):
yarn add cordis
```

- `meshcall` re-exports `z` from `zod` (`^4`) so schemas share a single Zod instance; `@opentelemetry/api` (`^1.4.0`) is optional and only needed for `meshcall/otel`, and `cordis` (`>=4.0.0-rc.0`) is optional and only needed for `meshcall/cordis` / `meshcall/cordis/web`.
- Decorators are **TC39 standard decorators**: TypeScript 5+ compiles them with no extra flags—do **not** enable `experimentalDecorators`.
- **`await using` runtime caveat**: Explicit Resource Management (`await using`) is supported natively in **Node 24+**. On **Node 20–22**, either clean up with `try` / `finally` (`await mesh.close()`, `await server.close()`) or configure TypeScript to downlevel `using` declarations.
- Installing `meshcall` pulls the matching optional platform package `meshcall-router-<os>-<cpu>` containing prebuilt `meshcall-router` and `meshcall` CLI binaries (no Go toolchain required). If your platform has no optional package, run `npx meshcall router install` once, or override the path with `MESHCALL_ROUTER_BINARY`.

If coding agents work on your repository, install the first-party agent skill once:

```bash
npx meshcall init                  # default: .agents/skills/meshcall/SKILL.md + AGENTS.md
npx meshcall init --agent claude   # targets: claude | cursor | copilot | windsurf | all
```
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.service-di" -->
## Define services, DI, and serve

A service is a `@service` class whose methods are declared with `@query`, `@mutates`, and `@stream`, using Zod schemas for inputs and outputs.

```typescript
import {
  dependency,
  LocalRouter,
  Mesh,
  meta,
  mutates,
  query,
  service,
  stream,
  z,
  type DuplexChannel,
  type RpcContext,
} from "meshcall";

const Message = z.object({ text: z.string() }).meta({ id: "Message" });

const authorization = meta("authorization");
const currentUser = dependency(
  (header: string | undefined) => (header ?? "").replace(/^Bearer\s+/u, ""),
  { inject: [authorization] },
);

@service("chat.v1.Chat", {
  description: "Chat sessions.",
  balance: { kind: "sticky", key: "request.session_id" },
})
class Chat {
  @query({
    description: "Read a session's latest message.",
    input: { session_id: z.string() },
    output: Message,
  })
  async lastMessage(session_id: string) {
    return { text: `last message in ${session_id}` };
  }

  @mutates({
    description: "Append a message and return the reply.",
    idempotent: true,
    input: { session_id: z.string(), text: z.string() },
    output: Message,
    inject: [currentUser],
  })
  async send(session_id: string, text: string, user: string, ctx: RpcContext) {
    ctx.logger.info("session=%s user=%s", session_id, user);
    return { text: `${user}: ${text}` };
  }

  @stream({
    description: "Stream replies as they arrive.",
    input: { session_id: z.string(), limit: z.int().min(1).max(100).default(20) },
    output: Message,
  })
  async *watch(session_id: string, limit: number) {
    for (let i = 0; i < limit; i += 1) {
      yield { text: `${session_id} #${i}` };
    }
  }

  @mutates({
    description: "Store a stream of messages.",
    idempotent: true,
    input: { session_id: z.string() },
    streamInput: Message,
    output: Message,
  })
  async ingest(session_id: string, items: AsyncIterable<{ text: string }>) {
    let count = 0;
    for await (const _ of items) count += 1;
    return { text: `${session_id}: ingested ${count}` };
  }

  @mutates({
    description: "Bidirectional conversation.",
    reason: "Interactive token-by-token echo requires full duplex.",
    input: { session_id: z.string() },
    streamInput: Message,
    streamOutput: Message,
  })
  async converse(session_id: string, channel: DuplexChannel<{ text: string }, { text: string }>) {
    for await (const item of channel) {
      await channel.send({ text: `${session_id}: ${item.text}` });
    }
  }
}
```

### Method shapes, DI, and `normalizeNullOptionals`

- **All 4 call shapes**:
  - `@query` declares a pure read (`readOnly: true`, `idempotent: true`).
  - `@mutates` declares a state-changing unary, client-stream (`streamInput`), or duplex method (defaults to `destructive: true` unless `idempotent: true`).
  - `@stream` declares a server stream (`async *` yielding `output` items).
  - **Duplex** is a restricted last resort: use `@mutates` with **`streamInput`**, **`streamOutput`**, and **`reason`** (there is no `channel` decorator option); the handler receives `DuplexChannel<In, Out>`. Duplex calls are never retried or deduplicated and reject `idempotencyKey`.
- **Strict mode**: set `MESHCALL_STRICT=1` (or `strict: true` on `mesh.mount(...)` / `mesh.serve(...)`) to fail fast on contract warnings (`W001`–`W006`). Call `contractWarnings(service)` or `lintService(service)` programmatically.
- **Dependency injection & case-sensitive `meta()`**:
  - List `meta(key, { required, default, schema })` and `dependency(provider, { inject })` in the decorator's `inject` array; values arrive after business parameters and before `RpcContext`. Generator providers (`function*` / `async function*`) run their `finally` block when the call finishes.
  - **Cross-runtime caveat**: TypeScript `meta(key)` looks up `context.metadata[key]` with **case-sensitive exact matching** (unlike Python and Go, which match user metadata keys case-insensitively). Missing or invalid required headers fail with `InvalidArgumentError` (`reason: "missing_metadata"` or `"invalid_metadata"`).
- **Optional non-nullable inputs (`normalizeNullOptionals`)**: TypeScript servers normalize `null` values on Zod `.optional()` / `.default(...)` (non-nullable) input fields to omitted so Python/Go clients that serialize unset fields as `null` interoperate cleanly, while `.nullable()`, `.nullish()`, and required non-nullable fields preserve exact semantics.

### Mount, serve, and `LocalRouter`

```typescript
const router = await LocalRouter.start({ port: 0 });
const mesh = new Mesh(router);
mesh.mount(new Chat(), { instanceId: "chat-1", maxInflight: 64, strict: true });

const server = await mesh.startServing({ drainTimeoutMs: 30_000 });
try {
  console.log(`serving on ${server.url}`);
  // ...
} finally {
  await mesh.drain();      // drains in-flight calls and unregisters
  await mesh.close();      // closes client transport and owned LocalRouter
  await router.stop();
}
```

- **`mesh.mount(...services, options?)`** mounts `@service` instances locally (zero I/O) and accepts `MountOptions` (`instanceId`, `maxInflight`, `strict`, `interceptors`, `drainTimeoutMs`, `acceptTunnels`, `onTunnelClosed`, `e2ePrivateKey`, `requireE2E`, `requireE2EPeer`, `authorizeE2EPeer`, `e2ePairingPsk`).
- **`await mesh.startServing(options?)`** starts in the background and resolves to a `RunningServer` (`.url`, `.instanceId`, `.close()`); **`await mesh.serve(options?)`** blocks until `SIGINT` / `SIGTERM`, drains, and closes; **`await mesh.drain(timeoutMs?)`** drains explicitly.
- **`LocalRouter.start(options)`** manages a local `meshcall-router` subprocess with `host`, `port`, `unixPath`, `pipe`, `maxFrameSize` (default/max `64 MiB`), `outboxSize` (at least `maxFrameSize`), `maxConnections`, `binaryPath`, `authFile`, `metricsListen`, `httpCorsOrigins`, `httpDefaultTimeoutMs`, `startupTimeoutMs` (`10_000`), and `shutdownTimeoutMs` (`5_000`).
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.client-codegen" -->
## Generate clients and explore with the CLI

Export your TypeScript services to a portable `.meshcall.json` contract first, then run `meshcall generate` for **all 5 target languages** (`typescript`, `python`, `go`, `swift`, `kotlin`):

```typescript
import { writeContract } from "meshcall";
import { Chat } from "./service.js";

await writeContract([Chat], "service.meshcall.json");
```

```bash
# meshcall generate accepts a .meshcall.json contract (or Python module:Class),
# NOT a .ts source file directly.
npx meshcall generate service.meshcall.json --language typescript --output generated/chat-ts
npx meshcall generate service.meshcall.json --language python --output generated/chat-py
npx meshcall generate service.meshcall.json --language go --output internal/chatclient
npx meshcall generate service.meshcall.json --language swift --output Sources/ChatClient
npx meshcall generate service.meshcall.json --language kotlin --output src/main/kotlin/chat
```

### Calling through generated clients

```typescript
import { Mesh, Router } from "meshcall";
import { ActorClient } from "meshcall-actor-v1-actor-client";
import { ChatClient } from "meshcall-chat-v1-chat-client";

const mesh = await Mesh.connect(new Router()); // MESHCALL_ROUTER_URL or ws://127.0.0.1:8765
try {
  const chat = new ChatClient(mesh); // shares the Mesh connection

  // Per-call options via .withOptions(...) or trailing options parameter:
  const reply = await chat
    .withOptions({ timeoutMs: 5_000, metadata: { "x-caller-id": "cli" } })
    .send("s1", "hello", { idempotencyKey: "send-s1-1" });
  console.log(reply.text);

  // Targeted services bind instance in the client constructor:
  const actor = new ActorClient(mesh, "a");
  console.log(await actor.status());
} finally {
  await mesh.close();
}
```

- Generated clients accept any `MeshCallRpc` (`Mesh` from `meshcall` or `meshcall/web`) and validate responses against embedded JSON Schemas.
- For `@service(..., { targeted: true })`, generated clients bind the instance at construction (`new ActorClient(mesh, "a")`); per-call options on targeted methods omit `instance`.

### Live CLI inspection and invocation

```bash
npx meshcall router inspect --router ws://127.0.0.1:8765
npx meshcall call chat.v1.Chat.lastMessage '{"session_id": "s1"}'
```
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.transports-failover" -->
## Transports, browser runtime (`meshcall/web`), and cluster failover

`new Router()` with no arguments reads `MESHCALL_ROUTER_URL` and falls back to `ws://127.0.0.1:8765`. Pass an array of URLs (`new Router(["ws://a:8765", "ws://b:8765"])`) for static failover.

| Transport & entry point | Server mount / serve | Duplex | Cluster `Endpoints/list` failover | Notes & caveats |
| --- | --- | --- | --- | --- |
| **Node `meshcall` — `ws(s)://`** | Yes (`MeshCallServer`) | Yes | Client + Server | Full feature set |
| **Node `meshcall` — `unix://` / `pipe://`** | Yes | Yes | N/A (local listener) | `{ unixPath }` (Linux/macOS/FreeBSD) or `{ pipe }` (Windows) |
| **Node `meshcall` — `http(s)://`** | No (`mesh.mount()` throws `TypeError`) | No (`method_not_found`, `reason: "duplex_over_http"`) | No | Unary retry, server/client streams, built-in Router services; **skips client `interceptors`** |
| **Node `meshcall` — Direct mode** | Yes (`new MeshCallServer({ services, host, port })`) | Yes | N/A | Point-to-point WebSocket without Router; default server `idleTimeoutMs: 45_000` (`45s`) |
| **Browser `meshcall/web` — `ws(s)://`** | Yes (`mesh.mount(...)` + `mesh.startServing()` via `WebMeshCallServer`) | Yes | **Server (`WebMeshCallServer`) only; `WebSocketTransport` client uses static URLs only** | Zero Node imports; credentials sent in `hello.authorization`; supports tunnels & E2E |
| **Browser `meshcall/web` — `http(s)://`** | No (`mesh.startServing()` throws `TypeError`) | No (`method_not_found`, `reason: "duplex_over_http"`) | No | HTTP v1 over `fetch`; cross-origin requires `--http-cors-origin` on Router |

### Browser and edge usage (`meshcall/web`)

`meshcall/web` has zero Node imports and runs in browsers, Deno, Bun, and edge runtimes.

```typescript
import { Mesh, Router, query, service, z } from "meshcall/web";
import { ChatClient } from "meshcall-chat-v1-chat-client";

// 1. Client over wss:// (all 4 call shapes, tunnels, E2E) or https:// (HTTP v1):
const mesh = new Mesh(new Router("wss://router.example"), { token: "mt_…" });
const chat = new ChatClient(mesh);
const reply = await chat.withOptions({ timeoutMs: 5_000 }).lastMessage("s1");

// 2. Browser-hosted @service over wss:// (WebMeshCallServer):
const Status = z.object({ ready: z.boolean() }).meta({ id: "Status" });

@service("browser.v1.Tab", { description: "In-browser worker service." })
class Tab {
  @query({ description: "Report tab readiness.", input: {}, output: Status })
  async ping() {
    return { ready: true };
  }
}

mesh.mount(new Tab(), { instanceId: "tab-1" });
const running = await mesh.startServing(); // WebRunningServer
```

- **No `{ credentials }` in `meshcall/web`**: passing `{ credentials }` throws `TypeError` (accounts stay server-side; pass `{ token }` or `{ tunnel }`).
- **Custom runtimes**: pass `{ WebSocket }` or `{ fetch }` in `MeshWebOptions` to override the global implementations.

### Cluster failover (`Endpoints/list`) semantics

Where enabled (Node `MeshCallClient`, Node `MeshCallServer`, and `meshcall/web` `WebMeshCallServer`), peers periodically query `meshcall.router.v1.Endpoints/list`:

- `refresh_after_seconds` is clamped to `>= 1s` (no upper cap; defaults to `60s`).
- A `wss://` peer **never downgrades** to discovered `ws://` URLs.
- Reconnect attempts follow this exact order: **discovered alternate cluster edges first → other statically configured URLs → current failed endpoint last**.
- `meshcall/web` `WebSocketTransport` clients do **not** call `Endpoints/list`; they fail over across the static URL list passed to `new Router([...])`.

See [Protocol — Cluster endpoint discovery](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md#cluster-endpoint-discovery).
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.auth-tunnels-e2e" -->
## Authentication, built-in services, tunnels, and E2E

### Static credentials and dynamic `CredentialSource`

Pass at most one of `token`, `credentials` (Node only), or `tunnel` to `new Mesh(router, options)`:

- **Static**: `{ token: "mk_..." }`, `{ credentials: RouterCredentials.bearer("mk_...") }`, or `{ credentials: RouterCredentials.basic("admin", password) }`.
- **Dynamic `CredentialSource`**: pass `() => string | Promise<string>` to `token` or `tunnel` (supported in both Node `meshcall` and `meshcall/web`). The runtime calls it before every connection, registration, or HTTP request and queries it again after a Router `401` or `4401` refusal.
  - If the source throws or returns `""`, the attempt fails with a retryable `UnavailableError` (`reason: "credential_source"`).
  - If the source returns the wrong credential kind (for example, an `mtun_` credential from a `token` source, or a plain `mtun_` credential when `e2eKey` is pinned), the runtime throws non-retryable `CredentialSourceError`.

### Built-in Router clients on `Mesh`

Both `meshcall` and `meshcall/web` expose three typed sub-clients:

- **`mesh.registry`** (`meshcall.router.v1.Registry`): `await mesh.registry.list()`, `await mesh.registry.describe(service)`, `await mesh.registry.describeInstance(instanceId)`.
- **`mesh.auth`** (`meshcall.router.v1.AuthService`):
  - `await mesh.auth.whoami()`
  - `await mesh.auth.issueToken(scopes, ttlSeconds = 900, { principal }?)` — when `principal` is set, the Router injects `meshcall-token-principal` and handlers read `ctx.tokenPrincipal`.
  - `await mesh.auth.renewToken(tokenId, ttlSeconds)` — expired, revoked, or unknown tokens reject with `InvalidArgumentError` (`reason: "token_expired"`).
  - `await mesh.auth.listTokens()`
  - `await mesh.auth.revokeToken(tokenId)`
- **`mesh.tunnels`** (`meshcall.router.v1.TunnelService`):
  - `await mesh.tunnels.open({ instance, scopes, principal, ttlSeconds, maxConnections, e2eKey, intersectScopes })`
  - `await mesh.tunnels.revoke(tunnelId)`
  - `await mesh.tunnels.list({ instance?, principal? })`

### Tunnels and end-to-end encryption (WebCrypto)

E2E sealed tunnels use standard WebCrypto (`crypto.subtle` + X25519 + AES-GCM) with zero extra packages, so both Node `meshcall` and browser `meshcall/web` (in secure contexts) share identical E2E support. Keys and PSKs are 32-byte unpadded base64url strings from `await generateE2EKey()` (`E2EKeyPair`), `await e2ePublicKey(privateKey)`, and `generateE2EPsk()`.

```typescript
import {
  generateE2EKey,
  generateE2EPsk,
  Mesh,
  Router,
  type E2EIdentity,
  type E2EPairing,
  type E2EPeer,
} from "meshcall";

// 1. Server instance holds its static X25519 private key and opts in via mount(...)
const serverKeys = await generateE2EKey();
const pairing: E2EPairing = { id: "pair-1", psk: generateE2EPsk() };
const trustedClients = new Set<string>();

serverMesh.mount(new Chat(), {
  instanceId: "worker-1",
  acceptTunnels: true,
  onTunnelClosed: (closed) => console.log("tunnel closed:", closed.tunnelId, closed.reason),
  e2ePrivateKey: serverKeys.privateKey,
  requireE2E: true,
  requireE2EPeer: true,
  authorizeE2EPeer: (peer: E2EPeer) => {
    if (peer.pairingId === pairing.id && peer.peerKey !== undefined) {
      trustedClients.add(peer.peerKey);
      return true;
    }
    return peer.peerKey !== undefined && trustedClients.has(peer.peerKey);
  },
  e2ePairingPsk: (id) => (id === pairing.id ? pairing.psk : undefined),
});

// 2. Issuer opens a tunnel pinning the instance's public key
const opened = await issuerMesh.tunnels.open({
  instance: "worker-1",
  scopes: ["chat.v1.Chat"],
  principal: "alice",
  e2eKey: serverKeys.publicKey,
});

// 3. Client connects with NK (omit e2eIdentity), IK (without pairing), or IKpsk2 (with pairing)
const clientKeys = await generateE2EKey();
const e2eIdentity: E2EIdentity = {
  privateKey: clientKeys.privateKey,
  instanceId: "worker-1",
  pairing,
};
const clientMesh = await Mesh.connect(new Router("wss://router.example"), {
  tunnel: opened.credential,
  e2eKey: serverKeys.publicKey,
  e2eIdentity,
});
```

- **Handler context**: tunnelled calls populate `ctx.tunnel` (`id`, `principal`, `scopes`, `sealed`) and sealed calls populate `ctx.e2e` (`E2EPeer`: `protocol`, `session`, `tunnel`, `peerKey`, `pairingId`).
- **Lifecycle & errors**:
  - Passing an `mtun_e2e.` credential without `e2eKey` (or `e2eKey` on HTTP) throws `TypeError` before sending any frame.
  - Unknown, spent, or expired `pairing_id` rejects with `UnauthenticatedError` (`reason: "pairing_unknown"`), distinct from wrong PSK / wrong key / rejected peer (`reason: "e2e_handshake_failed"`).
  - If the server lost an E2E session, calls reject with `UnauthenticatedError` (`reason: "e2e_session_unknown"`); the client closes and re-handshakes once automatically.
  - Calling a `requireE2EPeer: true` service without an authenticated peer rejects with `PermissionDeniedError` (`reason: "e2e_peer_required"`).

See [Protocol — Tunnels](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md#tunnels) and [End-to-end encryption](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md#end-to-end-encryption).
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.errors-policies" -->
## Errors, defaults, interceptors, and OpenTelemetry

### Error hierarchy

Every RPC error inherits from `MeshCallError`, exposing `.code`, `.message`, `.retryable`, `.details`, `.source` (`"client"` | `"router"` | `"server"`), and `.reason`. Protocol codes are exported on `ErrorCode`.

| Error class | `ErrorCode` / base | Notable properties & notes |
| --- | --- | --- |
| `InvalidArgumentError` | `invalid_argument` | `.violations: Violation[]` (`path`, `code`, `message`; never leaks input values) |
| `MethodNotFoundError` | `method_not_found` | Unknown service/method, or `reason: "duplex_over_http"` |
| `UnauthenticatedError` | `unauthenticated` | Auth failure, close `4401`, `pairing_unknown`, `e2e_handshake_failed`, `e2e_session_unknown` |
| `PermissionDeniedError` | `permission_denied` | ACL / scope denial, close `1008` (`policy_violation`), `tunnel_rejected`, `e2e_peer_required` |
| `DeadlineExceededError` | `deadline_exceeded` | Call timeout or stream idle timeout (`reason: "idle"`) |
| `CallCancelledError` | `cancelled` | RPC cancellation (including aborting `CallOptions.signal`) |
| `UnavailableError` | `unavailable` | Disconnection, no instances, `credential_source`, `instance_offline` (often `retryable: true`) |
| `ResourceExhaustedError` | `resource_exhausted` | `overloaded`, `frame_too_large`, `flow_control_violation`, rate limits |
| `ProtocolError` | `protocol_error` | Malformed frames or client-side response schema validation failure |
| `InternalError` | `internal` | Unhandled server exception or server output breaking its own contract |
| `CredentialSourceError` | `TypeError` | Mismatched credential kind returned by `CredentialSource`; **never retried** |

### `MeshOptions`, `ServeOptions`, and `CallOptions` defaults

| Option / Policy | Default | Notes |
| --- | --- | --- |
| `pingIntervalMs` / `pingTimeoutMs` | `15_000` (`15s`) / `10_000` (`10s`) | Pass `pingIntervalMs: null` to disable keepalive pings |
| `handshakeTimeoutMs` | `10_000` (`10s`) | WebSocket handshake deadline on client and server |
| `deadlineGraceMs` | `max(1000, timeoutMs * 0.1)` (`max(1s, 10%)`) | Client wait past `timeoutMs` for peer's own `deadline_exceeded` |
| `drainTimeoutMs` | `30_000` (`30s`) | Configured on `ServeOptions` / `MountOptions` / `mesh.drain(timeoutMs)` |
| `maxFrameSize` | `64 MiB` (`67108864` bytes) | Also the Router ceiling |
| `reconnect` (`ReconnectPolicy`) | `enabled: true`, `initialDelayMs: 100`, `maxDelayMs: 30_000` (`30s`), `multiplier: 2`, `jitter: 0.2`, `maxAttempts: undefined` | Exponential backoff with jitter; `maxAttempts: undefined` retries indefinitely |
| `retry` (`RetryPolicy \| false`) | `enabled: true`, `maxAttempts: 3`, `initialDelayMs: 100`, `maxDelayMs: 2_000` (`2s`), `multiplier: 2`, `jitter: 0.2`, `retryCodes: ["unavailable", "resource_exhausted"]` | Unary only, when `retryable: true` and method is `idempotent` or carries `idempotencyKey` |
| `CallOptions.signal` | `undefined` | Standard `AbortSignal`; aborting sends `call.cancel` and rejects with `CallCancelledError` |

### Interceptors and `meshcall/otel`

```typescript
import { Mesh, Router, type ClientInterceptor, type ServerInterceptor } from "meshcall";
import { otelClientInterceptor, otelServerInterceptor } from "meshcall/otel";

const addHeader: ClientInterceptor = async (info, next) => {
  info.options = {
    ...info.options,
    metadata: { ...(info.options.metadata ?? {}), "x-app": "demo" },
  };
  return next(info);
};

const auditServer: ServerInterceptor = async (ctx, _request, next) => next();

const clientMesh = new Mesh(new Router("ws://127.0.0.1:8765"), {
  interceptors: [otelClientInterceptor(), addHeader],
});

const serverMesh = new Mesh(new Router("ws://127.0.0.1:8765"));
serverMesh.mount(new Chat(), {
  interceptors: [otelServerInterceptor(), auditServer],
});
```

- `meshcall/otel` requires the optional peer dependency `@opentelemetry/api` (`^1.4.0`), emits `CLIENT`/`SERVER` spans (`service/method`) plus `meshcall.calls` and `meshcall.call.duration` metrics, and propagates W3C trace context matching Python `meshcall.otel`. With no OpenTelemetry SDK configured, both interceptors are no-ops.
- **Interceptor scope caveats**:
  - **HTTP transport (`http://` / `https://`) skips client `interceptors`** on Node `Mesh`.
  - **`meshcall/web` supports server `interceptors` (`WebMeshCallServer`) only**—it does not run client interceptors.
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.verify-links" -->
## Verify

From `meshcall-ts/`:

```bash
yarn run check && yarn test
```

## Documentation

- [Monorepo overview & quickstart](https://github.com/t4wefan/meshcall#readme) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/README.zh-CN.md))
- [User Guide & Cookbook](https://github.com/t4wefan/meshcall/blob/main/docs/guide.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/guide.md))
- [Protocol specification](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/protocol.md))
- [Runtime architecture](https://github.com/t4wefan/meshcall/blob/main/docs/architecture.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/architecture.md))
- [Router operations, auth & CLI](https://github.com/t4wefan/meshcall/blob/main/docs/router.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/router.md))
<!-- /mc:block -->
