<!-- mc:block id="readme.hero" -->
<p align="center">
  <img src="docs/assets/wordmark.svg" alt="MeshCall — Typed Streaming RPC" width="300">
</p>

<p align="center">
  <strong>English</strong> | <a href="README.zh-CN.md">简体中文</a>
</p>

# MeshCall

**Typed, streaming cross-language RPC with code-first contracts, a standalone Go Router, and end-to-end encrypted tunnels.**

MeshCall connects services and clients across **Python**, **TypeScript** (Node.js and browser/edge), **Go**, **Swift** (iOS/macOS), and **JVM** (Kotlin, Java, Android) over a single logical protocol (`meshcall/1`) without `.proto` build chains or hand-rolled WebSocket glue:

- **Code-first typed contracts**: declare inputs with method parameters and outputs with typed models; generate clients for Python, TypeScript, Go, Swift, or Kotlin in one command, with static type checking and bidirectional runtime schema validation.
- **Four call shapes with backpressure**: `unary`, `server_stream`, `client_stream`, and `duplex` (WebSocket-only), paced by per-call item-credit flow control (`yield` on the server, `async for` on the client).
- **Router-first routing and cluster HA**: peers connect to `meshcall-router` for load balancing, targeted instance routing, circuit breaking, and multi-node etcd clustering with automatic failover via `meshcall.router.v1.Endpoints/list`.
- **Scoped access, tunnels, and E2E encryption**: issue short-lived scoped tokens, open single-instance `mtun_` tunnels with explicit instance consent, and seal calls end to end with Noise (`NK`, `IK`, and `IKpsk2` pairing) so the Router cannot read payloads.
- **HTTP v1 gateway and full browser runtime**: call services over plain HTTP (`/v1/call/...`, `/v1/openapi.json`) on the same Router port, or use `meshcall/web` in browsers and edge runtimes for both `https://` HTTP calls and `wss://` WebSocket clients and browser-hosted services (`WebMeshCallServer`).
- **Self-describing for humans and AI tools**: running services publish their contracts to `meshcall.router.v1.Registry`; run `meshcall init` once so coding assistants can inspect schemas and run live calls from the terminal.
<!-- /mc:block -->

<!-- mc:block id="readme.runtime-matrix" -->
## 7-Runtime Capability Matrix

| Runtime | Min version | Role | Transports | Tunnels & E2E | Cluster `meshcall.router.v1.Endpoints/list` failover | Codegen target |
| --- | --- | --- | --- | --- | --- | --- |
| Python (`meshcall-py`) | Python `>=3.11` | Client + Server + `LocalRouter` | `ws(s)`, `http(s)`, `unix`, `pipe`, Direct | Yes (`meshcall[e2e]`) | Client + Server | `--language python` |
| TypeScript Node (`meshcall`) | Node `>=20` | Client + Server + `LocalRouter` | `ws(s)`, `http(s)`, `unix`, `pipe`, Direct | Yes (built-in) | Client + Server | `--language typescript` |
| TypeScript Web (`meshcall/web`) | Modern browser / Edge (`WebSocket` + `fetch`) | Client + Server (`WebMeshCallServer`) | `ws(s)` (Client + Server), `http(s)` (Client) | Yes (`ws(s)` only) | Server only (`WebMeshCallServer`; `WebSocketTransport` client does not auto-failover) | `--language typescript` |
| Go (`meshcall-go`) | Go `1.26+` (`1.26.0`) | Client + Server + `LocalRouter` | `ws(s)`, `http(s)`, `unix`, `pipe`, Direct | Yes (built-in) | Client + Server | `--language go` |
| Swift (`meshcall-swift`) | Swift `6.0` (iOS `16+` / macOS `13+`) | Client only | `ws(s)` | Yes (CryptoKit) | Client | `--language swift` |
| JVM (`meshcall-jvm`) | JVM `11` / Kotlin `2.1+` / Android `minSdk 24` | Client only (Kotlin + Java `*Async`) | `ws(s)` (`16 MiB` outbound frame cap) | Yes (BouncyCastle X25519) | Client | `--language kotlin` |
| ArkTS (`meshcall-arkts`) | HarmonyOS `5.0.0(12)`+ (Stage ArkTS) | Client only | `ws(s)` (`@kit.NetworkKit`) | Yes (`@kit.CryptoArchitectureKit`) | Client | `--language arkts` |

See [Runtime Architecture — 7-runtime feature matrix](docs/architecture.md#7-runtime-feature-matrix) for the full comparison, including `CredentialSource`, interceptor scope, OpenTelemetry packages, `meta()` key casing, optional `null` handling, and default drain timeouts.
<!-- /mc:block -->

<!-- mc:block id="readme.install-ai" -->
## Install

```bash
# Python (>=3.11); add [e2e] for Noise E2E tunnels or [otel] for OpenTelemetry
uv add meshcall
# or: pip install meshcall

# TypeScript / Node.js (>=20) & browser/edge (meshcall/web)
yarn add meshcall
# or: npm install meshcall

# Go (1.26+)
go get github.com/t4wefan/meshcall/meshcall-go
```

```swift
// Swift 6.0 (iOS 16+ / macOS 13+) — Package.swift
dependencies: [.package(name: "MeshCall", path: "../meshcall/meshcall-swift")]
targets: [.target(name: "App", dependencies: [.product(name: "MeshCall", package: "MeshCall")])]
```

```kotlin
// JVM 11 / Kotlin 2.1+ / Android minSdk 24 — Gradle (included build until published to Maven Central)
// settings.gradle.kts
includeBuild("path/to/meshcall/meshcall-jvm")
// build.gradle.kts
plugins { kotlin("plugin.serialization") }
dependencies { implementation("io.github.t4wefan:meshcall:0.5.1") }
```

```json5
// HarmonyOS 5.0.0(12)+ (ArkTS Stage HAR) — oh-package.json5
{
  "dependencies": {
    "meshcall": "file:../meshcall/meshcall-arkts/meshcall"
  }
}
```

The Python and TypeScript packages bundle platform `meshcall-router` and `meshcall` CLI binaries so `LocalRouter` and `meshcall` commands work immediately without separate downloads.

### AI Coding Assistant Setup (`meshcall init`)

Run `meshcall init` once in your project root:

```bash
uv run meshcall init      # or: npx meshcall init / meshcall init
```

This writes `.agents/skills/meshcall/SKILL.md` and updates `AGENTS.md` so your coding assistant knows how to write strict-mode services, generate clients, wire `Router` and `Mesh`, and explore live services with `meshcall router inspect` and `meshcall call`. Pass `--agent claude|cursor|copilot|windsurf|all` to generate assistant-specific rule files.
<!-- /mc:block -->

<!-- mc:block id="readme.quickstart" -->
## Quick Start

Walk through all 4 steps in Python—from defining a contract to calling it through a generated typed client.

### 1. Define a Service and Method

Save this as `service.py`. Returning a Pydantic model and adding docstrings keeps the service clean under strict mode (`MESHCALL_STRICT=1`):

```python
from pydantic import BaseModel
from meshcall import query, service


class Reply(BaseModel):
    message: str


@service("demo.v1.Greeter")
class Greeter:
    """Greeting service."""

    @query
    async def greet(self, name: str) -> Reply:
        """Return a greeting for name."""
        return Reply(message=f"hello, {name}")
```

- `@service("demo.v1.Greeter")` registers a versioned service name as the unit of routing and codegen.
- `@query` marks a read-only, idempotent unary method (`@mutates` marks state-changing calls; `@stream` marks server streams).
- Parameters (`name: str`) and the return model (`Reply`) form the service contract, validated at runtime on both sides.

### 2. Generate a Typed Client

Generate a single-file Python client from `Greeter`:

```bash
uv run meshcall generate service:Greeter --single-file --output greeter_client.py
```

### 3. Start `LocalRouter` and Serve with `Mesh`

`LocalRouter(port=0)` launches a managed local `meshcall-router` on an ephemeral port. `Mesh(local_router)` connects to it, `mesh.mount(Greeter())` mounts the service, and `async with server_mesh.serve():` serves calls and drains in-flight work on exit.

### 4. Call the Service Through the Generated Client

Save steps 3 and 4 together as `app.py` and run `uv run python app.py`:

```python
import asyncio
from meshcall import LocalRouter, Mesh, Router
from greeter_client import GreeterClient
from service import Greeter


async def main() -> None:
    async with LocalRouter(port=0) as local_router:
        server_mesh = Mesh(local_router).mount(Greeter())
        async with (
            server_mesh.serve(),
            Mesh(Router(local_router.url)) as mesh,
        ):
            client = GreeterClient(mesh)
            reply = await client.greet("Alice")
            print(reply.message)  # hello, Alice

            # Per-call options stay out of business method signatures:
            again = await client.with_options(timeout=5.0).greet("Bob")
            print(again.message)  # hello, Bob


if __name__ == "__main__":
    asyncio.run(main())
```

To run a long-lived server on the default port (`ws://127.0.0.1:8765`, overridden by `MESHCALL_ROUTER_URL`), call `Mesh(LocalRouter(port=8765)).mount(Greeter()).run()` (or pass `Router()` to connect to an external `meshcall-router`). Multiple generated clients share one `Mesh`, alongside `mesh.registry`, `mesh.auth`, and `mesh.tunnels`.
<!-- /mc:block -->

<!-- mc:block id="readme.streaming-crosslang" -->
## Streaming and Cross-Language Calls

### Server Streams (`@stream`)

Replace `return` with `yield` to stream items with automatic item-credit backpressure. Client streams take an `AsyncIterator` as the final parameter under `@mutates`, preserving the 1:1 business signature in generated clients.

Add `countdown` to `service.py`:

```python
from collections.abc import AsyncIterator
from pydantic import BaseModel
from meshcall import query, service, stream


class Reply(BaseModel):
    message: str


class Tick(BaseModel):
    step: int


@service("demo.v1.Greeter")
class Greeter:
    """Greeting and countdown service."""

    @query
    async def greet(self, name: str) -> Reply:
        """Return a greeting for name."""
        return Reply(message=f"hello, {name}")

    @stream
    async def countdown(self, start: int) -> AsyncIterator[Tick]:
        """Count down from start to 1."""
        for n in range(start, 0, -1):
            yield Tick(step=n)
```

Regenerate `greeter_client.py` and iterate with `async for`:

```python
async for tick in client.countdown(3):
    print(tick.step)  # 3, 2, 1
```

### Call Python from TypeScript

Generate a typed TypeScript package directly from `service:Greeter` (or from any portable `.meshcall.json` contract):

```bash
uv run meshcall generate service:Greeter --language typescript --output ./greeter-ts
yarn --cwd ./greeter-ts install && yarn --cwd ./greeter-ts build
yarn add file:./greeter-ts
```

With the Python service running on `ws://127.0.0.1:8765`, call it from TypeScript:

```typescript
import { Mesh, Router } from "meshcall";
import { GreeterClient } from "meshcall-demo-v1-greeter-client";

await using mesh = await Mesh.connect(new Router("ws://127.0.0.1:8765"));
const client = new GreeterClient(mesh);

const reply = await client.greet("Alice");
console.log(reply.message); // hello, Alice

for await (const tick of client.countdown(3)) {
  console.log(tick.step); // 3, 2, 1
}
```

Per-call options use `client.withOptions({ timeoutMs: 5000, metadata: { tenant: "t1" } })`. On Node `<24` without `await using`, call `await mesh.close()` in a `finally` block.

### Go, Swift, and JVM (Kotlin / Java / Android)

- **Go** ([`meshcall-go`](meshcall-go/README.md)): full client + server runtime with `LocalRouter`. Generate Go clients with `--language go --output internal/greeterclient`, and export Go service contracts with `meshcall.WriteContract`.
- **Swift** ([`meshcall-swift`](meshcall-swift/README.md)): iOS `16+` / macOS `13+` client runtime with `Codable` models, `async` streams, `TunnelGrant`, and Noise E2E. Generate with `--language swift --output Sources/App/Generated`.
- **Kotlin, Java & Android** ([`meshcall-jvm`](meshcall-jvm/README.md)): JVM `11` / Android `minSdk 24` client runtime with Kotlin coroutines/`Flow` and Java `CompletableFuture` (`*Async`) wrappers. Generate with `--language kotlin --package-name com.example.greeter --output app/src/main/kotlin/greeter`.
- **HarmonyOS (ArkTS)** ([`meshcall-arkts`](meshcall-arkts/README.md)): HarmonyOS `5.0.0(12)`+ Stage HAR client runtime using native `@kit.CryptoArchitectureKit` and `@kit.NetworkKit`, with dynamic `CredentialSource` and strict-ArkTS models. Generate with `--language arkts --output entry/src/main/ets/generated`.
<!-- /mc:block -->

<!-- mc:block id="readme.cli-http-web" -->
## Terminal CLI, Plain HTTP, and `meshcall/web`

### Inspect and Call from the Terminal

Every registered service uploads its contract to the Router, so you can inspect live endpoints and invoke them directly (connecting to `ws://127.0.0.1:8765` by default):

```bash
# List registered services, online instances, inflight counts, and method signatures
uv run meshcall router inspect

# Invoke unary or streaming methods directly with JSON
uv run meshcall call demo.v1.Greeter.greet '{"name": "Alice"}'
uv run meshcall call demo.v1.Greeter.countdown '{"start": 3}'
```

When a field name or type is wrong, `meshcall call` checks the live contract and prints field-level hints.

### Plain HTTP v1 and OpenAPI 3.1

The Router serves HTTP calls on the same port as WebSocket:

```bash
# Unary: JSON in, JSON out
curl http://127.0.0.1:8765/v1/call/demo.v1.Greeter/greet -d '{"name": "Alice"}'

# Server stream: NDJSON lines {"item": ...}, ending with {"end": ...}
curl -N http://127.0.0.1:8765/v1/call/demo.v1.Greeter/countdown -d '{"start": 3}'

# Live Registry JSON and OpenAPI 3.1 document
curl http://127.0.0.1:8765/v1/services
curl http://127.0.0.1:8765/v1/openapi.json
```

Passing an `http://` or `https://` URL to `Router` switches Python, TypeScript, and Go clients to the HTTP v1 transport without changing generated client calls. Unary, server-stream, and NDJSON client-stream calls work over HTTP; `duplex` calls stay WebSocket-only (`duplex_over_http`). Pass `--http-cors-origin` on the Router for cross-origin browser access. See [Protocol Specification — HTTP calls](docs/protocol.md#http-calls).

### Browser and Edge Runtime (`meshcall/web`)

`meshcall/web` has zero Node.js built-in imports and chooses its transport from the `Router` URL scheme:

- **`wss://` / `ws://` (WebSocket client + browser server)**: supports all 4 call shapes including `duplex`, `mtun_` tunnels, Noise E2E (`e2eKey` / `e2eIdentity`), and hosting `@service` instances directly in a browser or worker via `mesh.mount(...)` and `await mesh.startServing()` (`WebMeshCallServer`). Credentials travel in the `hello` frame, never in the URL.
- **`https://` / `http://` (HTTP `fetch` client)**: stateless `fetch` transport for unary, server-stream, and client-stream calls, plus `mesh.registry`, `mesh.auth`, and `mesh.tunnels` (no `duplex`, no E2E, and no service hosting).

```typescript
import { Mesh, Router } from "meshcall/web";
import { GreeterClient } from "meshcall-demo-v1-greeter-client";

// WebSocket in browser/edge: all 4 call shapes, tunnels, E2E, and browser-hosted services
const wsMesh = await Mesh.connect(new Router("wss://router.example"), { token: "mk_…" });
const greeter = new GreeterClient(wsMesh);
// To host a service in the browser: wsMesh.mount(new MyService()); await wsMesh.startServing();

// Or HTTP over fetch (unary, server stream, client stream; requires --http-cors-origin cross-origin)
const httpMesh = new Mesh(new Router("https://router.example"), { token: "mk_…" });
```

Accounts (`credentials`) stay server-side: `meshcall/web` accepts only `{ token }` or `{ tunnel }` (or a `CredentialSource` function). See [TypeScript SDK](meshcall-ts/README.md) and [Runtime Architecture — 7-runtime feature matrix](docs/architecture.md#7-runtime-feature-matrix).
<!-- /mc:block -->

<!-- mc:block id="readme.production-index" -->
## Production Capabilities

Each capability has one authoritative specification in `docs/`:

- **Dependency injection and `meta()`**: resolve per-call server dependencies (with `yield` commit/rollback cleanup) and inject call metadata without polluting the public contract — see [Architecture — Dependency injection and request binding](docs/architecture.md#dependency-injection-and-request-binding) and [User Guide — Dependency injection and `meta()`](docs/guide.md#dependency-injection-and-meta).
- **Load balancing and targeted services**: pick `round_robin`, `least_inflight`, `random`, `sticky` (Rendezvous/HRW hashing), or `disabled`, or mark stateful services `targeted` so generated clients bind an `instance` at construction — see [Router — Load balancing and targeted calls](docs/router.md#load-balancing-and-targeted-calls) and [Protocol — Targeted calls](docs/protocol.md#targeted-calls-and-instance-bound-registration).
- **Deadlines, retries, idempotency, and graceful drain**: relative three-layer deadlines, stream `idle_timeout_ms`, unary `RetryPolicy` + 5-tuple Router deduplication, per-instance circuit breakers, and zero-drop `server.drain` — see [Protocol — Timeouts](docs/protocol.md#timeouts), [Idempotency keys and retries](docs/protocol.md#idempotency-keys-and-retries), and [Router — Resilience, limits, and failure boundaries](docs/router.md#resilience-limits-and-failure-boundaries).
- **Auth, scoped tokens, tunnels, and Noise E2E**: JSON ACLs (`users`, `api_keys`), renewable temporary tokens with `principal`, dynamic `CredentialSource`, single-instance `mtun_` tunnels with instance consent, and Noise `NK` / `IK` / `IKpsk2` sealed frames — see [Router — Accounts, API keys, and ACL configuration](docs/router.md#accounts-api-keys-and-acl-configuration), [Protocol — Tunnels](docs/protocol.md#tunnels), and [Protocol — End-to-end encryption](docs/protocol.md#end-to-end-encryption).
- **Multi-Router etcd clustering and failover**: run active-active Router nodes backed by etcd with `/cluster/v1/link` forwarding, instance fencing (`4503` / `instance_id_held`), leased tunnel pins, deterministic Leader GC, and automatic client/server failover via `meshcall.router.v1.Endpoints/list` — see [Router — Router cluster high availability](docs/router.md#router-cluster-high-availability) and [Protocol — Cluster endpoint discovery](docs/protocol.md#cluster-endpoint-discovery).
- **Interceptors and OpenTelemetry**: wrap client and server calls with onion-model interceptors, propagate W3C trace context (`meshcall[otel]` in Python, `meshcall/otel` in TypeScript), and scrape Router Prometheus metrics — see [Architecture — Interceptors and observability](docs/architecture.md#interceptors-and-observability) and [Router — Prometheus metrics](docs/router.md#prometheus-metrics).
<!-- /mc:block -->

<!-- mc:block id="readme.examples-docs" -->
## Repository Examples

Clone this repository to run self-contained examples under `demo/` and `best-practice/`:

```bash
git clone https://github.com/t4wefan/meshcall.git
cd meshcall

uv run --project demo/quickstart demo   # Minimal service, LocalRouter, and typed client
uv run --project demo/showcase demo     # @query / @mutates / @stream, metadata, Registry
uv run --project demo/router demo       # Standalone Router process and Registry
uv run --project demo/py2ts demo        # Python service -> TypeScript client
uv run --project demo/ts2py demo        # TypeScript service -> Python client
(cd demo/ts2swift && swift run)         # TypeScript service -> Swift client (macOS)
uv run --project best-practice demo     # DI, TypeScript CLI, and Go client
```

## Documentation

| Document | Scope | 简体中文 |
| --- | --- | --- |
| **[User Guide & Cookbook](docs/guide.md)** | Task-oriented recipes for streaming, DI, balancing, retries, auth, tunnels, and E2E | [快速上手与实战指南](docs/zh-CN/guide.md) |
| **[Protocol Specification (`meshcall/1`)](docs/protocol.md)** | Normative SSOT for frames, error codes, close codes, timeouts, E2E, HTTP v1, and cluster links | [协议规范（`meshcall/1`）](docs/zh-CN/protocol.md) |
| **[Router Architecture & Operations](docs/router.md)** | Normative SSOT for all 42 Router flags, 7 CLI subcommands, etcd cluster HA, ACLs, and metrics | [Router 架构与运维参考](docs/zh-CN/router.md) |
| **[Runtime Architecture](docs/architecture.md)** | 4-layer API, 6-runtime capability matrix, DI, execution loops, contract warnings, and conformance | [运行时架构设计](docs/zh-CN/architecture.md) |
| **[Adding a Client Runtime](docs/client-runtimes.md)** | Client-only runtime contract, codegen targets, and all 42 client conformance scenarios | [新增纯客户端运行时](docs/zh-CN/client-runtimes.md) |
| **[Router & CLI Package](meshcall-router/README.md)** | Installing and operating the standalone `meshcall-router` binary and `meshcall` CLI | [Router 与 CLI 指南](meshcall-router/README.zh-CN.md) |
| **[Python SDK](meshcall-py/README.md)** | Python runtime installation, exports, options, and errors | [Python SDK 指南](meshcall-py/README.zh-CN.md) |
| **[TypeScript SDK](meshcall-ts/README.md)** | Node.js (`meshcall`) and browser/edge (`meshcall/web`) APIs | [TypeScript SDK 指南](meshcall-ts/README.zh-CN.md) |
| **[Go SDK](meshcall-go/README.md)** | Go services, clients, DI, and contract export | [Go SDK 指南](meshcall-go/README.zh-CN.md) |
| **[Swift SDK](meshcall-swift/README.md)** | iOS and macOS client runtime and Swift codegen | [Swift SDK 指南](meshcall-swift/README.zh-CN.md) |
| **[JVM SDK](meshcall-jvm/README.md)** | Kotlin, Java, and Android client runtime and Kotlin codegen | [JVM SDK 指南](meshcall-jvm/README.zh-CN.md) |
| **[HarmonyOS ArkTS SDK](meshcall-arkts/README.md)** | HarmonyOS Stage ArkTS client runtime and ArkTS codegen | [HarmonyOS ArkTS SDK 指南](meshcall-arkts/README.zh-CN.md) |
| **[Contributing](CONTRIBUTING.md)** | Local checks, protocol-first workflow, conformance, docs blocks, and releases | [贡献指南](CONTRIBUTING.zh-CN.md) |

## Design Philosophy

**Focus on your procedure.**
<!-- /mc:block -->
