<!-- mc:block id="guide.four-layer-toc" -->
# MeshCall User Guide & Cookbook

**English** | [简体中文](zh-CN/guide.md)

This guide serves both **human engineers** and **AI coding agents**. Each section states **when and why** to use a MeshCall capability, notes task-critical defaults and cross-runtime caveats, and gives copy-pasteable recipes in **Python**, **TypeScript**, and **Go** (`meshcall-go`), plus links to the client-only **Swift** (`meshcall-swift`) and **JVM** (`meshcall-jvm`) SDKs.

MeshCall organizes its full-stack runtimes around a **4-layer API**:

| Layer | Responsibility | Python | TypeScript | Go |
| --- | --- | --- | --- | --- |
| **Layer 1: Service & Contract** | Pure business logic, schemas, and DI (`@service`, `@query`, `@mutates`, `@stream`, `@dependency`, `meta`) | `@service`, `@query`, `@mutates`, `@stream` | `@service`, `@query`, `@mutates`, `@stream` | `meshcall.ServiceMeta` + doc comments / `WithMethodOptions` (or `NewService` + `Handle*`) |
| **Layer 2: Router (`Router` / `LocalRouter`)** | Remote routing endpoint (`Router`), or an explicitly managed local `meshcall-router` child process (`LocalRouter`) | `Router(url=…)`, `LocalRouter(port=…)` | `new Router(…)`, `LocalRouter.start(…)` | `NewRouter(…)`, `StartLocalRouter(ctx, …)` |
| **Layer 3: Mesh (`Mesh`)** | Multiplexed connection, service mounting (`mount`), lifecycle (`run`, `serve`, `drain`), and built-in `.registry` / `.auth` / `.tunnels` | `Mesh(router)`, `mesh.mount(svc)`, `mesh.run()`, `mesh.serve()` | `new Mesh(router)`, `mesh.mount(svc)`, `mesh.serve()`, `mesh.startServing()` | `NewMesh(router)`, `mesh.Mount(svc)`, `mesh.Run()`, `mesh.Serve(ctx)`, `mesh.StartServing(ctx)` |
| **Layer 4: Generated Client (`<Service>Client`)** | Typed RPC client bound to a `Mesh`, with per-call control options via `with_options` | `MyClient(mesh)`, `client.with_options(…)` | `new MyClient(mesh)`, `client.withOptions(…)` | `NewMyClient(mesh)`, `client.WithOptions(…)` |

---

## Table of Contents

1. [Router-first architecture and the 4-layer runtime](#1-router-first-architecture-and-the-4-layer-runtime)
   - [Layers 2 and 3: `Router`, `LocalRouter`, and `Mesh`](#layers-2-and-3-router-localrouter-and-mesh)
   - [Mounting and serving services: `mesh.mount`, `mesh.run`, and `mesh.serve`](#mounting-and-serving-services-meshmount-meshrun-and-meshserve)
   - [Python execution loop: inline vs. `isolate_handlers=True`](#python-execution-loop-inline-vs-isolatehandlerstrue)
   - [Local transports: Unix sockets and named pipes](#local-transports-unix-sockets-and-named-pipes)
2. [Service contracts, strict mode (`MESHCALL_STRICT=1`), and DI](#2-service-contracts-strict-mode-meshcallstrict1-and-di)
   - [Declaring methods: `@query`, `@mutates`, `@stream`](#declaring-methods-query-mutates-stream)
   - [Optional vs. nullable field wire semantics](#optional-vs-nullable-field-wire-semantics)
   - [Dependency injection and `meta()`](#dependency-injection-and-meta)
3. [Call shapes: unary, server stream, client stream, and duplex](#3-call-shapes-unary-server-stream-client-stream-and-duplex)
   - [Python service and client](#python-service-and-client)
   - [TypeScript service and client](#typescript-service-and-client)
   - [Go service and client](#go-service-and-client)
   - [Duplex: the shape of last resort](#duplex-the-shape-of-last-resort)
4. [Generating and using typed clients](#4-generating-and-using-typed-clients)
   - [Per-call options with `with_options`](#per-call-options-with-withoptions)
   - [Calling and serving from browsers, edge runtimes, or `curl` (`meshcall/web`)](#calling-and-serving-from-browsers-edge-runtimes-or-curl-meshcallweb)
5. [Exploring, calling, and managing live services from the CLI](#5-exploring-calling-and-managing-live-services-from-the-cli)
6. [Load balancing vs. targeted stateful instances](#6-load-balancing-vs-targeted-stateful-instances)
   - [Stateless load balancing policies](#stateless-load-balancing-policies)
   - [Stateful instance-targeted services (`targeted=True`)](#stateful-instance-targeted-services-targetedtrue)
7. [Production reliability: deadlines, retries, HA, and drain](#7-production-reliability-deadlines-retries-ha-and-drain)
   - [Three-layer relative deadlines](#three-layer-relative-deadlines)
   - [Automatic retries (`RetryPolicy`) and idempotency keys](#automatic-retries-retrypolicy-and-idempotency-keys)
   - [Backpressure (`max_inflight`) and circuit breaking](#backpressure-maxinflight-and-circuit-breaking)
   - [Multi-Router HA and cluster edge failover](#multi-router-ha-and-cluster-edge-failover)
   - [Zero-downtime rolling restarts (`drain`)](#zero-downtime-rolling-restarts-drain)
   - [Router shutdown, limits, and metrics](#router-shutdown-limits-and-metrics)
8. [Authentication, scoped tokens, credential sources, tunnels, and E2E](#8-authentication-scoped-tokens-credential-sources-tunnels-and-e2e)
   - [Accounts, API keys, and `router-auth.json`](#accounts-api-keys-and-router-authjson)
   - [Temporary scoped tokens and `principal`](#temporary-scoped-tokens-and-principal)
   - [Dynamic credential sources (`CredentialSource`)](#dynamic-credential-sources-credentialsource)
   - [Plain tunnels: one instance for one caller](#plain-tunnels-one-instance-for-one-caller)
   - [End-to-end sealed tunnels and client authentication / pairing](#end-to-end-sealed-tunnels-and-client-authentication--pairing)
9. [Interceptors, OpenTelemetry, and structured errors](#9-interceptors-opentelemetry-and-structured-errors)
   - [Client and server interceptors](#client-and-server-interceptors)
   - [OpenTelemetry tracing](#opentelemetry-tracing)
   - [Handling typed errors](#handling-typed-errors)
10. [AI coding assistant integration (`meshcall init`)](#10-ai-coding-assistant-integration-meshcall-init)
<!-- /mc:block -->

<!-- mc:block id="guide.mesh-lifecycle" -->
---

## 1. Router-first architecture and the 4-layer runtime

Always run MeshCall through the Go Router (`meshcall-router` or `LocalRouter`), whether developing on one laptop or deploying across a cluster. The prebuilt Router binary is bundled with the Python and TypeScript SDKs, so local setup requires no separate installation.

Why route through `meshcall-router` by default:

1. **Every node is both server and client**: Each Python, TypeScript, or Go process opens outbound connections to one routing endpoint (`ws://127.0.0.1:8765`), mounts its `@service` objects, and calls other services over the same `Mesh` without allocating inbound ports.
2. **Instant CLI and AI visibility**: `meshcall router inspect` and `meshcall call` can discover contracts and invoke any live service at any time.
3. **Horizontal scaling and resilience**: Starting a second worker instance immediately enables load balancing, relative deadlines, circuit breaking, and rolling drains without changing business code.

### Layers 2 and 3: `Router`, `LocalRouter`, and `Mesh`

MeshCall decouples **where the Router lives** (Layer 2) from **your connection and runtime plane** (Layer 3):

- **`Router` (Layer 2)**: Pure endpoint descriptor (`Router("ws://127.0.0.1:8765")` or `MESHCALL_ROUTER_URL` fallback). Performs no I/O and never spawns subprocesses.
- **`LocalRouter` (Layer 2)**: Explicitly spawns and owns a local `meshcall-router` child process (e.g., `port=0` for an ephemeral port in tests or demos).
- **`Mesh` (Layer 3)**: Holds your multiplexed connection, credentials, retry/reconnect policies, and client interceptors. Exposes typed built-in clients for `mesh.registry` (`list`, `describe`), `mesh.auth` (`whoami`, `issue_token`, `renew_token`, `revoke_token`, `list_tokens`), and `mesh.tunnels` (`open`, `revoke`, `list`) — Go uses `mesh.Registry()`, `mesh.Auth()`, `mesh.Tunnels()`.

```python
from meshcall import Mesh, Router, RouterScope

router = Router("ws://127.0.0.1:8765")
async with Mesh(router) as mesh:
    services = await mesh.registry.list()
    info = await mesh.registry.describe("chat.v1.Chat")
    me = await mesh.auth.whoami()
    issued = await mesh.auth.issue_token(
        scopes=[RouterScope(service="chat.v1.Chat", methods=["send"])],
        ttl_seconds=900,
    )
    await mesh.auth.revoke_token(issued.token_id)
```

```typescript
import { Mesh, Router } from "meshcall";

await using mesh = await Mesh.connect(new Router("ws://127.0.0.1:8765"));
const services = await mesh.registry.list();
const info = await mesh.registry.describe("chat.v1.Chat");
const me = await mesh.auth.whoami();
const issued = await mesh.auth.issueToken(
  [{ service: "chat.v1.Chat", methods: ["send"] }],
  900,
);
await mesh.auth.revokeToken(issued.token_id);
```

```go
router := meshcall.NewRouter("ws://127.0.0.1:8765")
mesh, err := meshcall.ConnectMesh(ctx, router)
if err != nil {
	return err
}
defer func() { _ = mesh.Close() }()

services, err := mesh.Registry().List(ctx)
if err != nil {
	return err
}
info, err := mesh.Registry().Describe(ctx, "chat.v1.Chat")
if err != nil {
	return err
}
me, err := mesh.Auth().Whoami(ctx)
if err != nil {
	return err
}
issued, err := mesh.Auth().IssueToken(ctx, meshcall.IssueTokenRequest{
	Scopes:     []meshcall.RouterScope{{Service: "chat.v1.Chat", Methods: []string{"send"}}},
	TTLSeconds: 900,
})
if err != nil {
	return err
}
revoked, err := mesh.Auth().RevokeToken(ctx, issued.TokenID)
if err != nil {
	return err
}
_, _, _, _, _ = services, info, me, issued, revoked
```

### Mounting and serving services: `mesh.mount`, `mesh.run`, and `mesh.serve`

Attach one or more services with `mesh.mount(...)`, then choose blocking production serving (`run`) or background async serving (`serve` / `startServing`):

- **Option placement**: In Python, `instance_id`, `max_inflight`, `strict`, `interceptors`, and tunnel/E2E hooks belong on **`mesh.mount(...)`** (never on `Mesh(...)` or `mesh.serve(...)`, which raises `TypeError`). `mesh.serve()` / `mesh.run()` accept lifecycle options (`drain_timeout`, `access_log`, `log_level`, `isolate_handlers`).
- **Go `Mount` return type**: `mesh.Mount(...)` returns `*Mesh` for chaining (and panics on invalid arguments); it does **not** return an `error`.
- **Blocking vs. non-blocking**: `mesh.run()` (TS `await mesh.serve()`, Go `mesh.Run()`) blocks until `SIGINT` / `SIGTERM` and drains automatically; Python `async with mesh.serve()` (TS `await mesh.startServing()`, Go `mesh.StartServing(ctx)`) runs in the background for tests and multi-service processes.

```python
from meshcall import LocalRouter, Mesh, Router
from my_app.service import MyService

# Production blocking entry point (drains on SIGINT / SIGTERM)
if __name__ == "__main__":
    mesh = Mesh(Router())
    mesh.mount(MyService(), instance_id="worker-py-1", max_inflight=64)
    mesh.run()
```

```python
# Embedded LocalRouter for tests or single-machine scripts
async with LocalRouter(port=0) as router:
    mesh = Mesh(router)
    mesh.mount(MyService(), instance_id="worker-py-test")
    async with mesh.serve() as server:
        print(router.url)  # ws://127.0.0.1:<bound port>
        ...
# Exiting drains in-flight calls and stops LocalRouter
```

```typescript
import { LocalRouter, Mesh, Router } from "meshcall";

// Production blocking entry point
const mesh = new Mesh(new Router());
mesh.mount(new MyService(), { instanceId: "worker-ts-1", maxInflight: 64 });
await mesh.serve();

// Non-blocking with embedded LocalRouter (requires Node 24+ for `await using`,
// or call `router.stop()` / `server.close()` in a `try`/`finally` on Node 20–22)
await using router = await LocalRouter.start({ port: 0 });
const testMesh = new Mesh(router);
testMesh.mount(new MyService());
await using server = await testMesh.startServing();
console.log(router.url);
```

```go
// Production blocking entry point: drains on SIGINT / SIGTERM
mesh := meshcall.NewMesh(meshcall.NewRouter())
mesh.Mount(NewMyService(), meshcall.WithInstanceID("worker-go-1"), meshcall.WithMaxInflight(64))
if err := mesh.Run(); err != nil {
	log.Fatal(err)
}

// Non-blocking with embedded LocalRouter
router, err := meshcall.StartLocalRouter(ctx, meshcall.WithPort(0))
if err != nil {
	return err
}
defer func() { _ = router.Stop() }()

mesh = meshcall.NewMesh(router)
mesh.Mount(NewMyService())
srv, err := mesh.StartServing(ctx)
if err != nil {
	return err
}
defer func() { _ = srv.Close() }() // Close drains first
```

### Python execution loop: inline vs. `isolate_handlers=True`

By default, Python `mesh.serve()` and `mesh.run()` run handlers **inline on the caller's asyncio event loop** (the same loop that owns WebSocket I/O, deadlines, and keepalive pings):

- **Default inline mode (`isolate_handlers=False`)**: Handlers can directly share application-scoped async clients and pools (`asyncpg`, `redis.asyncio`, `httpx`, another `Mesh`) bound to that loop. Offload CPU-heavy or blocking sync I/O with `asyncio.to_thread`.
- **Opt-in worker isolation (`isolate_handlers=True`)**: Pass `mesh.serve(isolate_handlers=True)` or `mesh.run(isolate_handlers=True)` to run Pydantic validation, handlers, and stream iteration on a dedicated background thread and event loop. A synchronously blocking handler can stall other handlers, but it cannot block frame I/O, deadlines, or pings. **Trade-off**: do not share loop-bound async resources created on the application loop with isolated handlers.

### Local transports: Unix sockets and named pipes

When every node runs on one host, skip TCP with a Unix socket (Linux, macOS, FreeBSD; `0600` owner-only) or a named pipe (Windows; current user, SYSTEM, and Administrators only). Wire frames and semantics are identical:

```bash
meshcall-router --unix-socket /tmp/mesh.sock               # Windows: --pipe mesh
meshcall --router unix:///tmp/mesh.sock router inspect     # Windows: pipe://mesh
```

- **Python**: `Router(unix_path="/tmp/mesh.sock")` or `Router(pipe="mesh")` (and `LocalRouter(unix_path=...)` / `LocalRouter(pipe=...)`).
- **TypeScript**: `new Router({ unixPath: "/tmp/mesh.sock" })` or `new Router({ pipe: "mesh" })` (and `LocalRouter.start({ unixPath: ... })`).
- **Go**: `meshcall.NewRouter("unix:///tmp/mesh.sock")` / `meshcall.NewRouter("pipe://mesh")`, or `meshcall.NewRouter(meshcall.WithUnixSocket(path))` / `meshcall.WithPipe(name)`.

See [The 4-layer API and 7-runtime capability matrix](architecture.md#the-4-layer-api-and-7-runtime-capability-matrix) and [Router transports](router.md#transports) for full details.
<!-- /mc:block -->

<!-- mc:block id="guide.contracts-strict-di" -->
---

## 2. Service contracts, strict mode (`MESHCALL_STRICT=1`), and DI

MeshCall contracts carry **semantic annotations** (`read_only`, `idempotent`, `destructive`, `deprecated`, `description`) alongside JSON Schemas. `RetryPolicy` uses `read_only` / `idempotent` to decide safe retries, and AI agents use `description` and annotations to call methods safely.

Core contract rules:

1. **Include a version in service names**: Use `<namespace>.v<major>.<Service>` (e.g., `billing.v1.Invoices`). Bare names like `chat` normalize to `chat.v0`.
2. **Parameters are the request**: Declare ordinary business parameters (`invoice_id: str, title: str`); MeshCall synthesizes the request schema automatically instead of forcing wrapper `Request` classes.
3. **Always return a structured model**: Return a Pydantic `BaseModel` (Python), Zod object schema (TypeScript), or struct (Go) — never a bare scalar — so response fields can evolve safely.
4. **Enable `MESHCALL_STRICT=1` in dev and CI**: Turns advisory contract warnings into immediate startup errors with an actionable `hint`. Silence specific codes project-wide with `MESHCALL_IGNORE_WARNINGS=W001,W002`.

| Warning code | Meaning | Fix or explicit silence |
| --- | --- | --- |
| `W001` | Service or method has no description | Add a docstring / `description` / `Doc("...")`, or pass `""` explicitly |
| `W002` | Mutating-looking method name (`create_*`, `delete_*`, `send_*`, …) has no semantic annotation | Use `@mutates` / `@query`, or set `idempotent`, `read_only`, or `destructive` |
| `W003` | Contradictory annotation vs. name (`read_only` on a mutating name, or `destructive` on a reading name) | Rename the method or fix the annotation |
| `W005` | `deprecated` set without naming a replacement | Provide a replacement string, e.g., `deprecated="use_v2"` |
| `W006` | `sticky` load balancing declared on a `targeted` service (ignored by the Router) | Remove `sticky` or remove `targeted` |

*(Note: there is intentionally no `W004` warning code.)*

### Declaring methods: `@query`, `@mutates`, `@stream`

Declare semantics once on the method; validation, retries, `meshcall router inspect`, and generated clients all derive from that contract.

| Declaration | Semantics | Auto-retried by `RetryPolicy`? |
| --- | --- | --- |
| `@query` | Pure read (`read_only=True, idempotent=True`) | Yes (unary) |
| `@mutates(idempotent=True)` | State change safe to repeat with identical inputs | Yes (unary) |
| `@mutates(destructive=True)` or bare `@mutates` | Non-idempotent mutation | Only when caller supplies `idempotency_key` |
| `@stream` | Server stream (read-only/idempotent by default unless overridden or mutating name) | Never (streams are not retried) |
| `deprecated="use_v2"` | Emits `@deprecated` notices in generated clients | Depends on method semantics |

```python
from collections.abc import AsyncIterator
from pydantic import BaseModel
from meshcall import mutates, query, service, stream


class Invoice(BaseModel):
    id: str
    title: str


class Deleted(BaseModel):
    deleted: bool


class Row(BaseModel):
    line: str


@service("billing.v1.Invoices")
class Invoices:
    """Invoice operations."""

    @query
    async def get(self, invoice_id: str) -> Invoice:
        """Read one invoice (read-only and idempotent)."""
        ...

    @mutates(idempotent=True)
    async def rename(self, invoice_id: str, title: str) -> Invoice:
        """Change the title; repeating the same call is safe."""
        ...

    @mutates(destructive=True)
    async def delete(self, invoice_id: str) -> Deleted:
        """Delete an invoice (never retried without an idempotency key)."""
        ...

    @stream
    async def export(self, account_id: str) -> AsyncIterator[Row]:
        """Stream export rows."""
        ...
```

```typescript
import { mutates, query, service, stream, z } from "meshcall";

const Invoice = z.object({ id: z.string(), title: z.string() }).meta({ id: "Invoice" });
const Row = z.object({ line: z.string() }).meta({ id: "Row" });

@service("billing.v1.Invoices", { description: "Invoice operations." })
class Invoices {
  @query({ description: "Read one invoice.", input: { invoice_id: z.string() }, output: Invoice })
  async get(invoice_id: string) {
    return { id: invoice_id, title: "Draft" };
  }

  @mutates({
    description: "Delete an invoice.",
    input: { invoice_id: z.string() },
    output: Invoice,
    destructive: true,
  })
  async delete(invoice_id: string) {
    return { id: invoice_id, title: "Deleted" };
  }

  @stream({ description: "Stream export rows.", input: { account_id: z.string() }, output: Row })
  async *export(account_id: string) {
    yield { line: account_id };
  }
}
```

In **Go**, define services either by embedding `meshcall.ServiceMeta` (with struct tag `name:"..."`, doc comments such as `@readonly` / `@idempotent` / `@destructive`, or `meshcall.WithMethodOptions`) or explicitly via `meshcall.NewService` + `HandleUnary` / `HandleServerStream` / `HandleClientStream` / `HandleDuplex`:

```go
// Option A: Reflected struct embedding meshcall.ServiceMeta (use `name:"..."`, never `service:"..."`)
type Invoices struct {
	meshcall.ServiceMeta `name:"billing.v1.Invoices" description:"Invoice operations."`
}

// Get reads one invoice.
// @readonly
func (s *Invoices) Get(ctx *meshcall.Context, invoiceID string) (Invoice, error) {
	return Invoice{ID: invoiceID, Title: "Draft"}, nil
}

// Option B: Explicit registration with HandleUnary
chat := meshcall.NewService("chat.v1.Chat", meshcall.Describe("Chat sessions."))
meshcall.HandleUnary(chat, "send", func(ctx *meshcall.Context, req SendRequest) (Message, error) {
	return Message{Text: "echo " + req.Text}, nil
}, meshcall.Doc("Append a message and return the reply."), meshcall.Idempotent())
```

### Optional vs. nullable field wire semantics

Across languages, **optional** fields (omitted from JSON Schema `required`) and **nullable** fields (`null` permitted) have distinct wire rules:

| Field category | Client wire rule | Current server behavior across runtimes |
| --- | --- | --- |
| **Optional non-nullable** (not in `required`, `null` forbidden) | **Omit** unset keys instead of serializing `null` | **Cross-runtime caveat**: TypeScript servers (`meshcall` / `meshcall/web`) strip `null` via `normalizeNullOptionals` and apply defaults; **Python (Pydantic) and Go (JSON Schema validator) reject `null`** with `invalid_argument` |
| **Required nullable** (in `required`, `null` allowed) | Always send key (`null` when null) | Preserved as `null` in all server runtimes |
| **Required non-nullable** (in `required`, `null` forbidden) | Must be present and non-null | Rejected with `invalid_argument` when missing or `null` |

To stay portable across all server runtimes, always omit unset optional non-nullable fields on the wire. See [Optional vs. nullable fields](protocol.md#optional-vs-nullable-fields).

### Dependency injection and `meta()`

Handlers can request server-only values without adding them to the exported contract. A dependency provider runs **at most once per call** and is cached for that call; generator/async-generator providers run cleanup after `yield` when the call finishes (success, error, or cancellation). Injected parameters (`@dependency`, `meta()`, `ctx: RpcContext`, `logger: RpcLogger`) are stripped from contracts and generated clients.

```python
from collections.abc import AsyncIterator
from typing import Annotated
from meshcall import dependency, meta, mutates


@dependency
async def transaction() -> AsyncIterator[SessionUnit]:
    """One unit of work per call; commit on success, roll back on error or cancel."""
    unit = SessionUnit(store)
    try:
        yield unit
    except BaseException:
        await unit.rollback()
        raise
    else:
        await unit.commit()


@dependency
async def current_user(authorization: Annotated[str, meta("authorization")]) -> str:
    return authorization.removeprefix("Bearer ")


Tx = Annotated[SessionUnit, transaction]
CallerId = Annotated[str | None, meta("x-caller-id")]


@mutates(idempotent=True)
async def send(
    self,
    session_id: str,
    text: str,
    *,
    tx: Tx,
    caller: CallerId,
) -> Message:
    """`tx` and `caller` are injected on the server only."""
    ...
```

```typescript
import { dependency, meta, mutates, z } from "meshcall";

const CurrentUser = dependency(
  async function* (authorization: string | undefined) {
    yield authorization?.replace(/^Bearer\s+/, "") ?? "";
  },
  { inject: [meta("authorization")] },
);

@mutates({
  description: "Append a message.",
  input: { session_id: z.string(), text: z.string() },
  output: Message,
  inject: [CurrentUser],
})
async send(session_id: string, text: string, user: string) {
  return { text: `${user}: ${text}` };
}
```

```go
type CallerID string

type Workspace struct {
	meshcall.ServiceMeta `name:"workspace.v1.Workspace" description:"Remote workspace."`
}

func (w *Workspace) WriteFile(ctx *meshcall.Context, path, content string, caller CallerID) (FileStat, error) {
	return FileStat{Path: path, Bytes: len(content), Caller: string(caller)}, nil
}

mesh := meshcall.NewMesh(meshcall.NewRouter())
mesh.Mount(&Workspace{}, meshcall.WithDependencies(
	meshcall.Meta[CallerID]("x-caller-id", meshcall.WithMetaDefault(CallerID("anonymous"))),
))
if err := mesh.Run(); err != nil {
	log.Fatal(err)
}
```

- **Cross-runtime `meta()` lookup caveat**: Python and Go look up non-reserved metadata keys **case-insensitively** (and match reserved `meshcall-*` keys exact-lowercase). **TypeScript `meta()` is case-sensitive** (`context.metadata[key]`) — always match the exact casing callers send (lowercase recommended).
- Missing or invalid `meta()` headers fail fast before regular dependency providers run (`invalid_argument` with `missing_metadata` / `invalid_metadata` in Python and TypeScript; `reason: "metadata"` in Go).

See [Dependency injection and request binding](architecture.md#dependency-injection-and-request-binding) and [Dependency-injected metadata errors and cross-runtime lookup](protocol.md#dependency-injected-metadata-errors-and-cross-runtime-lookup).
<!-- /mc:block -->

<!-- mc:block id="guide.call-shapes" -->
---

## 3. Call shapes: unary, server stream, client stream, and duplex

Stream directions maintain independent per-call **item credit** (initial window: **`16` items** per direction). A slow consumer throttles its producer without unbounded buffering, while a per-call fair scheduler keeps other calls on the same connection responsive.

Signature rule across all runtimes: **ordinary business parameters come first; any inbound client stream or duplex channel comes last.** Generated clients mirror this order 1:1.

### Python service and client

```python
from collections.abc import AsyncIterator
from pydantic import BaseModel
from meshcall import RpcContext, RpcInputStream, RpcLogger, mutates, query, service, stream


class Chunk(BaseModel):
    text: str


class Summary(BaseModel):
    count: int
    combined: str


@service("text.v1.TextProcessor")
class TextProcessor:
    """Process text via unary, server-stream, and client-stream RPCs."""

    # 1. Unary: parameters -> Model
    @query
    async def echo(self, text: str, ctx: RpcContext) -> Chunk:
        """Echo the input text and attach a response trailer."""
        ctx.set_trailer("length", str(len(text)))
        return Chunk(text=text)

    # 2. Server stream: parameters -> AsyncIterator[Model]
    @stream
    async def tokenize(self, sentence: str, logger: RpcLogger) -> AsyncIterator[Chunk]:
        """Yield each word in sentence as a separate stream item."""
        logger.info("tokenizing sentence")
        for word in sentence.split():
            yield Chunk(text=word)

    # 3. Client stream: business parameters first, inbound stream last
    @mutates(idempotent=True)
    async def join_chunks(
        self,
        separator: str,
        items: RpcInputStream[Chunk],
    ) -> Summary:
        """Consume a stream of Chunk items and join them with separator."""
        parts: list[str] = []
        async for chunk in items:
            parts.append(chunk.text)
        return Summary(count=len(parts), combined=separator.join(parts))
```

```python
from collections.abc import AsyncIterator
from meshcall import Mesh, Router
from text_client import Chunk, TextProcessorClient

async with Mesh(Router("ws://127.0.0.1:8765")) as mesh:
    client = TextProcessorClient(mesh)

    # 1. Unary
    chunk = await client.echo("hello")

    # 2. Server stream (`async with` cancels cleanly if you break early)
    async with client.with_options(timeout=10.0, idle_timeout=3.0).tokenize("one two three") as items:
        async for item in items:
            print(item.text)

    # 3. Client stream
    async def chunks() -> AsyncIterator[Chunk]:
        yield Chunk(text="a")
        yield Chunk(text="b")

    summary = await client.with_options(timeout=10.0).join_chunks("-", chunks())
    print(summary.combined)  # "a-b"
```

### TypeScript service and client

```typescript
import { Mesh, mutates, query, Router, service, stream, z } from "meshcall";

const Chunk = z.object({ text: z.string() }).meta({ id: "Chunk" });
const Summary = z.object({ count: z.int(), combined: z.string() }).meta({ id: "Summary" });

@service("text.v1.TextProcessor", {
  description: "Process text via unary, server-stream, and client-stream RPCs.",
})
class TextProcessor {
  @query({ description: "Echo the input text.", input: { text: z.string() }, output: Chunk })
  async echo(text: string) {
    return { text };
  }

  @stream({ description: "Yield each word in sentence.", input: { sentence: z.string() }, output: Chunk })
  async *tokenize(sentence: string) {
    for (const word of sentence.split(" ")) yield { text: word };
  }

  @mutates({
    description: "Join a stream of chunks.",
    input: { separator: z.string().default(" ") },
    streamInput: Chunk,
    output: Summary,
    idempotent: true,
  })
  async join_chunks(separator: string, items: AsyncIterable<{ text: string }>) {
    const parts: string[] = [];
    for await (const chunk of items) parts.push(chunk.text);
    return { count: parts.length, combined: parts.join(separator) };
  }
}

const mesh = new Mesh(new Router("ws://127.0.0.1:8765"));
mesh.mount(new TextProcessor());
await mesh.serve();
```

```typescript
import { Mesh, Router } from "meshcall";
import { TextProcessorClient } from "./generated/text-ts/src/index.js";

await using mesh = await Mesh.connect(new Router("ws://127.0.0.1:8765"));
const client = new TextProcessorClient(mesh);

const chunk = await client.echo("hello");
for await (const item of client.withOptions({ timeoutMs: 10_000, idleTimeoutMs: 3_000 }).tokenize("one two three")) {
  console.log(item.text);
}
async function* chunks() {
  yield { text: "a" };
  yield { text: "b" };
}
const summary = await client.join_chunks("-", chunks());
console.log(summary.combined); // "a-b"
```

### Go service and client

```go
type Chunk struct {
	Text string `json:"text"`
}
type Summary struct {
	Count    int    `json:"count"`
	Combined string `json:"combined"`
}
type EchoReq struct {
	Text string `json:"text"`
}
type TokenizeReq struct {
	Sentence string `json:"sentence"`
}
type JoinReq struct {
	Separator string `json:"separator"`
}

svc := meshcall.NewService("text.v1.TextProcessor", meshcall.Describe("Process text via unary, server-stream, and client-stream RPCs."))

meshcall.HandleUnary(svc, "echo", func(ctx *meshcall.Context, req EchoReq) (Chunk, error) {
	ctx.SetTrailer("length", strconv.Itoa(len(req.Text)))
	return Chunk{Text: req.Text}, nil
}, meshcall.Doc("Echo the input text."), meshcall.ReadOnly())

meshcall.HandleServerStream(svc, "tokenize", func(ctx *meshcall.Context, req TokenizeReq, send func(Chunk) error) error {
	for _, word := range strings.Fields(req.Sentence) {
		if err := send(Chunk{Text: word}); err != nil {
			return err
		}
	}
	return nil
}, meshcall.Doc("Yield each word in sentence."), meshcall.ReadOnly())

meshcall.HandleClientStream(svc, "join_chunks", func(ctx *meshcall.Context, req JoinReq, items *meshcall.Input[Chunk]) (Summary, error) {
	var parts []string
	for chunk, err := range items.All() {
		if err != nil {
			return Summary{}, err
		}
		parts = append(parts, chunk.Text)
	}
	return Summary{Count: len(parts), Combined: strings.Join(parts, req.Separator)}, nil
}, meshcall.Doc("Join a stream of chunks."), meshcall.Idempotent())
```

### Duplex: the shape of last resort

A `duplex` call streams input and output concurrently inside one RPC. Use it **only** when output must interleave with ongoing input (such as a live voice turn); prefer a server stream plus unary calls, or a client stream, whenever possible.

Hard constraints on `duplex`:

- Requires a non-empty `reason` explaining why simpler shapes will not work (recorded in the contract).
- Never retried or deduplicated; passing `idempotency_key` fails with `invalid_argument` (`idempotency_key_on_duplex`); cannot be `idempotent` or `read_only`.
- Unreachable over HTTP (`405` / `method_not_found` / `duplex_over_http`), and pins one instance for its entire lifetime.
- **Read concurrently while sending**: a peer that only sends will deadlock once the peer's item credit runs out.

Per-runtime server declarations:

- **Python**: `@mutates(reason="…")` with a trailing `channel: DuplexChannel[In, Out]` parameter; handler returns `None`.
- **TypeScript**: `@mutates({ description, reason, input, streamInput: InSchema, streamOutput: OutSchema })`; handler takes `channel: DuplexChannel<In, Out>` and returns `void | Promise<void>`.
- **Go**:
  - Explicit registration: `meshcall.HandleDuplex(svc, name, reason, handler)` — handler takes `*meshcall.Channel[In, Out]`.
  - Reflected `ServiceMeta` method: takes a trailing `*meshcall.DuplexChannel[In, Out]` parameter.

See [Duplex calls](protocol.md#duplex-calls) for wire semantics.
<!-- /mc:block -->

<!-- mc:block id="guide.codegen-clients-web" -->
---

## 4. Generating and using typed clients

One Go CLI (`meshcall generate`) generates typed clients for all **five target languages** (`python`, `typescript`, `go`, `swift`, `kotlin`). Generated clients validate both requests **and** responses against the contract schema and mirror the server's business parameter list 1:1.

**Accepted inputs**: `meshcall generate` accepts either a portable **`.meshcall.json`** contract file or a Python **`module:Class`** reference. It does **not** parse `.ts:Class` or `.go` source files directly — export TypeScript or Go contracts to `.meshcall.json` first using `writeContract` (TS) or `meshcall.WriteContract(path, svc)` (Go).

```bash
# 1. Python uv package (from Python service)
uv run meshcall generate my_app.service:TextProcessor --output generated/text-py

# 2. Single-file Python client (ideal for scripts and demos)
uv run meshcall generate my_app.service:TextProcessor \
  --single-file \
  --output src/my_app/text_client.py

# 3. TypeScript package (from Python service or .meshcall.json)
uv run meshcall generate my_app.service:TextProcessor \
  --language typescript \
  --output generated/text-ts

# 4. Go client: <output>/client.go (or the .go file path you pass)
meshcall generate contract.meshcall.json \
  --language go \
  --package-name textclient \
  --output internal/textclient

# 5. Swift client for meshcall-swift (iOS 16+ / macOS 13+): <output>/<Client>.swift
meshcall generate contract.meshcall.json \
  --language swift \
  --output Sources/App/Generated

# 6. Kotlin client (with Java *Async methods) for meshcall-jvm (Android / JVM)
meshcall generate contract.meshcall.json \
  --language kotlin \
  --package-name com.example.text \
  --output app/src/main/kotlin/com/example/text
```

Generated clients wrap a `Mesh` (`TextProcessorClient(mesh)` in Python, Swift, Kotlin, and Java; `new TextProcessorClient(mesh)` in TypeScript; `textclient.NewTextProcessorClient(mesh)` in Go). Multiple clients constructed with the same `Mesh` share its single multiplexed connection.

```python
from meshcall import Mesh, Router
from text_client import TextProcessorClient

async with Mesh(Router("ws://127.0.0.1:8765")) as mesh:
    text = TextProcessorClient(mesh)
    chunk = await text.echo("hello")
```

```typescript
import { Mesh, Router } from "meshcall";
import { TextProcessorClient } from "./generated/text-ts/src/index.js";

await using mesh = await Mesh.connect(new Router("ws://127.0.0.1:8765"));
const client = new TextProcessorClient(mesh);
const chunk = await client.echo("hello");
```

```go
mesh := meshcall.NewMesh(meshcall.NewRouter()) // reads MESHCALL_ROUTER_URL
defer func() { _ = mesh.Close() }()
client := textclient.NewTextProcessorClient(mesh)
chunk, err := client.Echo(ctx, "hello")
_, _ = chunk, err
```

For language-specific install steps, option defaults, and mobile lifecycle hooks, see:

- Go SDK: [`meshcall-go/README.md`](../meshcall-go/README.md)
- Swift SDK (iOS / macOS): [`meshcall-swift/README.md`](../meshcall-swift/README.md)
- JVM SDK (Kotlin / Java / Android): [`meshcall-jvm/README.md`](../meshcall-jvm/README.md)

### Per-call options with `with_options`

Control options never pollute business parameter lists. Apply them via `.with_options(...)` / `.withOptions(...)` / `.WithOptions(...)` (TypeScript and Go generated methods also accept an optional trailing options argument):

```python
client = TextProcessorClient(mesh).with_options(
    timeout=5.0,                 # whole-call budget in seconds
    idle_timeout=2.0,            # max gap between stream items
    metadata={"trace-id": "abc"},
    idempotency_key="op-1",      # makes a mutating unary call retry-safe
)
chunk = await client.echo("hello")
```

```typescript
const client = new TextProcessorClient(mesh).withOptions({
  timeoutMs: 5_000,
  idleTimeoutMs: 2_000,
  metadata: { "trace-id": "abc" },
  idempotencyKey: "op-1",
});
const chunk = await client.echo("hello");
```

```go
client := textclient.NewTextProcessorClient(mesh).WithOptions(meshcall.CallOptions{
	Timeout:        5 * time.Second,
	IdleTimeout:    2 * time.Second,
	Metadata:       map[string]string{"trace-id": "abc"},
	IdempotencyKey: "op-1",
})
chunk, err := client.Echo(ctx, "hello")
_, _ = chunk, err
```

Generated clients for `targeted` services bind `instance` in their constructor instead (see [Stateful instance-targeted services (`targeted=True`)](#stateful-instance-targeted-services-targetedtrue)); raw calls still pass `instance` per call.

### Calling and serving from browsers, edge runtimes, or `curl` (`meshcall/web`)

Generated TypeScript clients accept a `Mesh` imported from `meshcall/web` (zero Node dependencies). The Router URL scheme selects the transport:

- **`wss://` / `ws://` (browser `WebSocket`)**: Supports all 4 call shapes (including `duplex`), tunnels, E2E encryption, **and serving `@service` classes from a browser via `WebMeshCallServer` (`mesh.mount(...)` + `await mesh.startServing()`)**. Because browser WebSockets cannot set `Authorization` headers, credentials travel in the initial `hello` frame (never in the URL).
- **`https://` / `http://` (`fetch` HTTP v1 under `/v1/`)**: Supports `unary`, `server_stream`, and `client_stream` (NDJSON); no `duplex` and no service mounting.

**Important `meshcall/web` caveats**:

- **No `credentials` option**: Account passwords stay server-side; passing `{ credentials }` throws `TypeError`. Use `{ token }` (`mt_…` or `mk_…`) or `{ tunnel }` (`mtun_…`) instead.
- **No client interceptors**: `meshcall/web` supports server interceptors on `WebMeshCallServer` only, not client-side interceptors.
- **Cluster discovery**: `Endpoints/list` automatic failover runs on `WebMeshCallServer`, but not yet on browser `WebSocketTransport` clients.
- **CORS**: Start `meshcall-router` with `--http-cors-origin https://app.example` for cross-origin pages (this governs both HTTP requests and WebSocket upgrades).

```typescript
import { Mesh, Router } from "meshcall/web";
import { TextProcessorClient } from "./generated/text-ts/src/index.js";

const mesh = new Mesh(new Router("wss://router.example"), { token }); // or "https://…"
const client = new TextProcessorClient(mesh);
const chunk = await client.withOptions({ timeoutMs: 5_000 }).echo("hello");
```

Any plain HTTP client (`curl`, edge workers, webhooks) speaks the same `/v1/` gateway:

```bash
curl http://127.0.0.1:8765/v1/call/text.v1.TextProcessor/echo -d '{"text": "hi"}'
curl -N http://127.0.0.1:8765/v1/call/text.v1.TextProcessor/tokenize -d '{"sentence": "a b"}'
curl http://127.0.0.1:8765/v1/openapi.json   # OpenAPI 3.1 for methods your identity may call
```

See [HTTP calls](protocol.md#http-calls) for full header and NDJSON mappings.
<!-- /mc:block -->

<!-- mc:block id="guide.cli-workflow" -->
---

## 5. Exploring, calling, and managing live services from the CLI

Because every service registers its portable contract with the Router, neither humans nor AI agents need throwaway scripts to explore or test a live mesh:

```bash
# 1. Inspect all services, instances, health, in-flight load, methods,
#    plus your tunnels, temporary tokens, and cluster topology (when clustered)
meshcall router inspect --router ws://127.0.0.1:8765

# 2. Dump the full portable JSON contract of one live service
meshcall router inspect text.v1.TextProcessor --json

# 3. Call unary or server-stream methods with timeout, metadata, idle timeout, and idempotency key
meshcall call text.v1.TextProcessor.tokenize '{"sentence": "hello mesh"}' \
  --timeout 5s \
  --idle-timeout 2s \
  --metadata trace-id=req-123

# 4. Call a client-stream or duplex method by piping JSON lines via --stdin
printf '{"text":"alpha"}\n{"text":"beta"}\n' | \
  meshcall call text.v1.TextProcessor.join_chunks '{"separator": ":"}' --stdin

# 5. Route over HTTP v1 (--http), target an instance (--instance), or call through a plain tunnel (--tunnel)
meshcall call gpu.v1.ModelRunner.infer '{"prompt": "hi"}' --instance gpu-worker-1 --idempotency-key op-1
meshcall call text.v1.TextProcessor.echo '{"text": "hi"}' --http --json
meshcall --tunnel mtun_... call dev.v1.Workspace.whoami '{}'

# 6. Renew a temporary token before expiry (keeps secret and live connections intact)
meshcall --auth backend-app:secret token renew tok_0123456789abcdef01234567 --ttl 720h

# 7. Export a Python service's portable contract to .meshcall.json for cross-language codegen
uv run meshcall export my_app.service:TextProcessor --output text.meshcall.json
```

Key CLI behaviors:

- **Contract-aware hints**: On `invalid_argument`, `meshcall call` automatically queries the Router's `Registry` and prints field `violations` alongside the expected schema.
- **E2E tunnels**: The CLI does not seal calls; passing an `mtun_e2e.` credential to `meshcall call` fails locally before sending any data (`router inspect` still works).
- **Exit codes**: `0` success, `1` RPC/call failure (JSON on stderr with `--json`), `2` CLI usage or flag error.

See [`meshcall` CLI reference](router.md#meshcall-cli-reference-all-7-subcommands) for all 7 subcommands and flags.
<!-- /mc:block -->

<!-- mc:block id="guide.routing-targeted" -->
---

## 6. Load balancing vs. targeted stateful instances

Stateless services scale horizontally with per-method load balancing, while stateful services (GPU workers holding loaded models, game rooms, actors) address instances directly by `instance_id`.

### Stateless load balancing policies

Configure balancing per method (or as a service default); `round_robin` is the default:

| Policy | Routing rule |
| --- | --- |
| `round_robin` | Cycles evenly across healthy, non-saturated instances (default) |
| `least_inflight` | Picks the instance with the fewest active calls (ties broken round-robin) |
| `random` | Uniform random selection across eligible instances |
| `sticky` | Rendezvous (HRW) hash on a request field so matching values prefer the same instance |
| `disabled` | Refuses untargeted calls (`unavailable` / `balance_disabled`); callers must pass `instance_id` |

```python
from meshcall import Balance, mutates, query, service


@service("compute.v1.Worker")
class Worker:
    """Stateless and session-affine compute methods."""

    @query(balance=Balance.least_inflight())
    async def heavy_compute(self, payload: str) -> Result:
        """Run CPU/GPU-intensive task on the least busy worker."""
        ...

    # Python (and TypeScript) require the "request." prefix on sticky keys
    @mutates(idempotent=True, balance=Balance.sticky("request.session_id"))
    async def step_session(self, session_id: str, prompt: str) -> Result:
        """Run a session step with soft cache affinity."""
        ...
```

- **Cross-runtime `sticky` key caveat**: Python `Balance.sticky("request.session_id")` (and TypeScript `{ kind: "sticky", key: "request.session_id" }`) **require the `"request."` prefix** — omitting it raises `ContractError` at import time in Python. Go `meshcall.Sticky("session_id")` automatically prepends `"request."`.

### Stateful instance-targeted services (`targeted=True`)

When every instance holds distinct state (e.g., `gpu-worker-0` holds Model A and `gpu-worker-1` holds Model B), mark the service `targeted=True`:

- The Router rejects any call omitting `instance_id` with `invalid_argument` (`instance_required`).
- Configuring `sticky` balancing on a `targeted` service triggers contract warning `W006` because the Router ignores the sticky key.
- **Compile-time enforcement across all 5 targets**: Generated clients require the target `instance` in their constructor, so forgetting it is caught at compile/typecheck time. Creating another client for a different instance is cheap and shares the same `Mesh`.

```python
from meshcall import RpcContext, query, service


@service("gpu.v1.ModelRunner", targeted=True)
class ModelRunner:
    """Stateful GPU worker holding a specific loaded model."""

    @query
    async def infer(self, prompt: str, ctx: RpcContext) -> Output:
        """Run inference on this specific GPU instance."""
        return Output(text=f"Processed by {ctx.instance_id}: {prompt}")
```

Constructing a targeted generated client across all 5 targets:

| Language | Constructor |
| --- | --- |
| **Python** | `worker = ModelRunnerClient(mesh, instance="gpu-worker-1")` |
| **TypeScript** | `const worker = new ModelRunnerClient(mesh, "gpu-worker-1");` |
| **Go** | `worker := gpuclient.NewModelRunnerClient(mesh, "gpu-worker-1")` |
| **Swift** | `let worker = ModelRunnerClient(mesh, instance: "gpu-worker-1")` |
| **Kotlin / Java** | `val worker = ModelRunnerClient(mesh, "gpu-worker-1")` |

```python
worker = ModelRunnerClient(mesh, instance="gpu-worker-1")
res = await worker.with_options(timeout=10.0).infer("Hello!")
```

```typescript
const worker = new ModelRunnerClient(mesh, "gpu-worker-1");
const res = await worker.infer("Hello!", { timeoutMs: 10_000 });
```

```go
worker := gpuclient.NewModelRunnerClient(mesh, "gpu-worker-1")
res, err := worker.Infer(ctx, "Hello!")
_, _ = res, err
```

```bash
meshcall call gpu.v1.ModelRunner.infer '{"prompt": "Hello!"}' --instance gpu-worker-1
```

See [Targeted calls and instance-bound registration](protocol.md#targeted-calls-and-instance-bound-registration).
<!-- /mc:block -->

<!-- mc:block id="guide.reliability-ha" -->
---

## 7. Production reliability: deadlines, retries, HA, and drain

MeshCall enforces deadlines, retries, duplicate suppression, circuit breaking, cluster failover, and rolling drains cleanly across all runtimes.

### Three-layer relative deadlines

Always set a timeout via `with_options(timeout=…)` / `withOptions({ timeoutMs })` / `WithOptions(CallOptions{Timeout: …})`. Deadlines travel as relative `timeout_ms` on monotonic clocks (no wall-clock sync needed):

1. **Server (`T`)**: Cancels the handler and returns `deadline_exceeded` (`source: "server"`).
2. **Router (`T + 500ms`)**: Cancels a hung instance, trips breaker accounting, and returns `deadline_exceeded` (`source: "router"`).
3. **Client (`T + max(1s, 10%)`)**: Fails locally (`deadline_exceeded`, `source: "client"`) if the network or Router stalls.

Inside a handler, inspect remaining time before expensive sub-operations via `ctx.remaining()` (Python, seconds), `ctx.remainingMs()` (TypeScript, ms), or `ctx.Remaining()` (Go, `(time.Duration, bool)`). For streams, `idle_timeout_ms` bounds gaps between consecutive items and is enforced by the consuming peer (`idle`). See [Timeouts](protocol.md#timeouts).

### Automatic retries (`RetryPolicy`) and idempotency keys

Configure `RetryPolicy` on `Mesh` (defaults across runtimes: **`3` attempts**, **`100ms` → `2s`** backoff, `2x` multiplier, `±20%` jitter, retrying `unavailable` and `resource_exhausted`). A failed **unary** call is retried only when `retryable` is `true` **and** either:

1. The contract marks the method `read_only` or `idempotent`, **or**
2. The caller supplies an `idempotency_key` (`1..128` UTF-8 bytes).

For unsealed unary calls with `idempotency_key`, the Router deduplicates concurrent callers and replays the settled terminal frame for **`60s`** (up to `4096` entries) keyed on the **5-tuple `(service, method, idempotency_key, instance_id, scope)`**, where `scope` isolates tunnels (`t:<tunnel_id>`) and token principals (`p:<token_principal>`). Streams and duplex calls are never retried. See [Idempotency keys and retries](protocol.md#idempotency-keys-and-retries).

```python
from meshcall import Mesh, RetryPolicy, Router

mesh = Mesh(
    Router("ws://127.0.0.1:8765"),
    retry=RetryPolicy(max_attempts=3, initial_delay=0.05, max_delay=1.0),
)
client = CounterServiceClient(mesh)
```

```typescript
import { Mesh, Router } from "meshcall";

const mesh = new Mesh(new Router("ws://127.0.0.1:8765"), {
  retry: { maxAttempts: 3, initialDelayMs: 50, maxDelayMs: 1000 },
});
const client = new CounterServiceClient(mesh);
```

```go
router := meshcall.NewRouter("ws://127.0.0.1:8765")
mesh := meshcall.NewMesh(router, meshcall.WithRetry(meshcall.RetryPolicy{
	MaxAttempts:  3,
	InitialDelay: 50 * time.Millisecond,
	MaxDelay:     time.Second,
	Multiplier:   2,
	Jitter:       0.2,
}))
client := counterclient.NewCounterServiceClient(mesh)
_ = client
```

### Backpressure (`max_inflight`) and circuit breaking

Set `max_inflight` when mounting services so the Router routes around saturated workers instead of queueing unbounded work:

```python
mesh.mount(Worker(), max_inflight=32)
async with mesh.serve() as server:
    ...
```

```typescript
mesh.mount(new Worker(), { maxInflight: 32 });
await using server = await mesh.startServing();
```

```go
mesh.Mount(NewWorker(), meshcall.WithMaxInflight(32))
srv, err := mesh.StartServing(ctx)
if err != nil {
	return err
}
defer func() { _ = srv.Close() }()
```

When an instance hits **`5` consecutive** `internal`, `unavailable`, or Router-deadline failures, the Router's per-instance circuit breaker opens for **`10s`** and then admits one half-open probe call before restoring traffic.

### Multi-Router HA and cluster edge failover

You can achieve Router high availability in two ways:

1. **Multiple independent Routers (static list)**: Pass multiple endpoints to `Router`. Mounted services register with **all** listed Routers simultaneously, and clients fail over automatically when one Router goes down:

```python
router = Router(["ws://router-1.internal:8765", "ws://router-2.internal:8765"])
mesh = Mesh(router)
```

```typescript
const router = new Router(["ws://router-1.internal:8765", "ws://router-2.internal:8765"]);
const mesh = new Mesh(router);
```

```go
router := meshcall.NewRouter(
	"ws://router-1.internal:8765",
	"ws://router-2.internal:8765",
)
mesh := meshcall.NewMesh(router)
```

2. **Clustered Routers with automatic edge discovery (`--cluster-etcd`, `--cluster-public-url`)**: Run `meshcall-router` nodes backed by shared `etcd` and advertise each edge's public WebSocket URL via `--cluster-public-url`. Connected peers automatically poll `meshcall.router.v1.Endpoints/list` (default `60s`, clamped `>= 1s` with no upper cap):
   - **Failover order**: On reconnect, runtimes try **discovered alternate edge URLs first → other statically configured URLs → the just-failed active URL last**.
   - **No TLS downgrade**: Runtimes **never downgrade** an active `wss://` configuration to a discovered `ws://` URL.
   - **Shared state**: Temporary tokens and tunnels persist in `etcd` across single-node restarts, and calls transparently forward across nodes over `/cluster/v1/link`.
   - **Caveat**: In `meshcall/web`, `WebMeshCallServer` performs `Endpoints/list` discovery and failover, whereas browser `WebSocketTransport` clients do not.

See [Router cluster high availability](router.md#router-cluster-high-availability) and [Cluster endpoint discovery](protocol.md#cluster-endpoint-discovery).

### Zero-downtime rolling restarts (`drain`)

`mesh.run()` / `mesh.Run()` drains automatically on `SIGINT` / `SIGTERM`. With background serving, drain via `mesh.drain()` or close the server handle (defaults: **`30s`** in Python and TypeScript; **`10s`** in Go `WithDrainTimeout`):

```python
await mesh.drain()
await server.stop(drain=True, drain_timeout=30.0)
```

```typescript
await mesh.drain();
await server.close({ drain: true, drainTimeoutMs: 30_000 });
```

```go
// srv.Close() drains automatically; to drain explicitly before closing, call:
if err := mesh.Drain(ctx); err != nil { // or srv.Server.Drain(ctx) — RunningServer has no Drain method
	return err
}
_ = srv.Close()
```

### Router shutdown, limits, and metrics

Sending `SIGTERM` (or `SIGINT`) to `meshcall-router` triggers graceful drain: `/readyz` returns `503`, new calls fail with retryable `unavailable` (`router_draining`), idle connections close with `1001` so peers move to another edge, and calls still active after `--shutdown-timeout` (default `10s`) fail with retryable `unavailable` (`router_shutdown`). A second signal exits immediately.

| Flag | Default | Effect |
| --- | --- | --- |
| `--max-calls-per-connection` | `1000` (`0`: unlimited) | Excess calls fail with retryable `resource_exhausted` (`overloaded`); connection stays open |
| `--max-frame-size` | `64 MiB` (hard max) | One payload or stream item must fit in a frame; stream larger data |
| `--outbox-size` | `256 MiB` | Max bytes queued for a stalled peer before disconnecting it |
| `--metrics-listen` | off | Exposes Prometheus metrics at `http://ADDR/metrics` (e.g., `127.0.0.1:9464`) |

Every flag maps to a `MESHCALL_ROUTER_<FLAG>` environment variable. See [Resilience, limits, and failure boundaries](router.md#resilience-limits-and-failure-boundaries) and [Prometheus metrics](router.md#prometheus-metrics).
<!-- /mc:block -->

<!-- mc:block id="guide.auth-tokens-tunnels-e2e" -->
---

## 8. Authentication, scoped tokens, credential sources, tunnels, and E2E

Lock down production Routers with account/API-key ACLs (`router-auth.json`), mint least-privilege temporary tokens with `principal`, rotate credentials via `CredentialSource`, isolate single-instance access with tunnels, and optionally seal payloads end-to-end with Noise.

### Accounts, API keys, and `router-auth.json`

Hash account passwords using the Router binary, then configure `users` and/or `api_keys` (an auth file is valid as long as it defines at least one entry across `users` + `api_keys` — pure `api_keys` files are valid):

```bash
python3 -c 'import getpass,sys; sys.stdout.write(getpass.getpass("Password: "))' \
  | uv run meshcall-router hash-password

meshcall-router new-api-key ci-bot   # prints the mk_… key once and its JSON entry
```

```json
{
  "users": [
    {
      "username": "backend-app",
      "password_hash": "<PBKDF2_HASH>",
      "roles": ["client"],
      "call": [
        "chat.v1.Chat/*",
        "meshcall.router.v1.AuthService/issue_token",
        "meshcall.router.v1.AuthService/renew_token",
        "meshcall.router.v1.AuthService/revoke_token",
        "meshcall.router.v1.AuthService/list_tokens",
        "meshcall.router.v1.Registry/*"
      ]
    },
    {
      "username": "chat-worker",
      "password_hash": "<PBKDF2_HASH>",
      "roles": ["server"],
      "register": ["chat.v1.Chat"],
      "instance_ids": ["worker-*"]
    },
    {
      "username": "anonymous",
      "roles": ["client"],
      "call": ["status.v1.Health/*"]
    }
  ]
}
```

- Start the Router with `--auth-file router-auth.json` (or `LocalRouter(port=8765, auth_file="router-auth.json")`).
- **`anonymous`**: Unauthenticated callers authenticate as `anonymous` and receive `permission_denied` on every call unless granted explicit `call` rules in `router-auth.json`.
- **API keys (`mk_…`)**: Authenticate machine callers via `Authorization: Bearer mk_…` (`Mesh(router, token="mk_…")` / `new Mesh(router, { token: "mk_…" })` / `meshcall.NewMesh(router, meshcall.WithToken("mk_…"))`). Verified with one hash lookup.
- **Instance binding (`instance_ids`)**: Restricts which `instance_id` values an account, API key, or token may register under so offline instances cannot be impersonated.

See [Accounts, API keys, and ACL configuration](router.md#accounts-api-keys-and-acl-configuration).

### Temporary scoped tokens and `principal`

Accounts with `meshcall.router.v1.AuthService/*` permissions can issue, renew, list, and revoke short-lived scoped Bearer tokens (`mt_…`):

```python
from meshcall import Mesh, Router, RouterCredentials, RouterScope

admin = RouterCredentials(username="backend-app", password="...")
async with Mesh(Router("ws://127.0.0.1:8765"), credentials=admin) as mesh:
    issued = await mesh.auth.issue_token(
        scopes=[RouterScope(service="chat.v1.Chat", methods=["send"])],
        ttl_seconds=900,
        principal="user:alice",  # optional unforgeable caller identity (<= 512 UTF-8 bytes)
    )
    # Extend expiry without changing the secret or dropping live connections:
    await mesh.auth.renew_token(issued.token_id, ttl_seconds=86400)
    active = await mesh.auth.list_tokens()
    # Revoke immediately and close all live connections using this token:
    await mesh.auth.revoke_token(issued.token_id)
```

Key token rules:

- **`principal` propagation**: Passing `principal` causes the Router to inject `meshcall-token-principal` (stripping any client-supplied `meshcall-token-*`), scope unary dedup to `p:<principal>`, and expose the value to handlers as **`ctx.token_principal` (Python) / `ctx.tokenPrincipal` (TypeScript) / `ctx.TokenPrincipal` (Go)**.
- **Expiry vs. revocation**: `ttl_seconds` (max `--token-max-ttl`, default `720h` / 30 days) gates *new* connections only; live connections survive expiry until closed or revoked (`revoke_token` closes them immediately with `4401` `token_revoked`).
- **Renewal**: Renew before expiry via `mesh.auth.renew_token(...)` (TS `renewToken`, Go `RenewToken`) or `meshcall token renew TOKEN_ID --ttl 720h` — expired/revoked/unknown tokens fail with `invalid_argument` (`token_expired`).
- **Persistence**: Standalone Routers keep tokens in memory; clustered Routers persist them in `etcd` across single-node restarts.

See [Temporary tokens](protocol.md#temporary-tokens).

### Dynamic credential sources (`CredentialSource`)

When tokens or tunnel credentials rotate, pass a callable instead of a static string. The runtime calls it before every connection, registration, and HTTP request (caching belongs to your callback):

```python
mesh = Mesh(router, token=issuer.current_token)  # sync or async callable
box = Mesh(router, tunnel=lambda: api.open_tunnel("box-a"), e2e_key=pinned)
```

```typescript
const mesh = new Mesh(router, { token: () => issuer.currentToken() });
const box = new Mesh(router, { tunnel: () => api.openTunnel("box-a"), e2eKey: pinned });
```

```go
mesh := meshcall.NewMesh(router, meshcall.WithTokenSource(issuer.CurrentToken))
box := meshcall.NewMesh(router, meshcall.WithTunnelSource(api.OpenTunnel), meshcall.WithE2EKey(pinned))
```

- **Refresh once on refusal**: On `4401` / HTTP `401`, clients query the source once more and retry (except HTTP `client_stream`, whose body cannot be replayed). Serving instances keep retrying with backoff, querying the source on each attempt.
- **Errors**: Callback failure or empty return raises retryable `unavailable` (`credential_source`). Returning the wrong credential kind (e.g., an `mtun_` tunnel from a token source, or mismatched `mtun_e2e.` vs `e2e_key`) raises `CredentialSourceError`.
- **Cross-runtime caveat**: `meshcall-swift` and `meshcall-jvm` support **static credentials only** (no dynamic `CredentialSource` callbacks).

See [Credential sources](protocol.md#credential-sources).

### Plain tunnels: one instance for one caller

A tunnel (`mtun_…`) gives a browser, mobile app, or caller scoped access to **one specific service instance** without placing your control plane in the data path. The instance explicitly opts in and receives the Router-verified caller `principal` in `ctx.tunnel`:

```python
from pydantic import BaseModel
from meshcall import Mesh, Router, RpcContext, TunnelOffer, query, service


class WhoamiResult(BaseModel):
    principal: str


@service("dev.v1.Workspace", targeted=True)
class Workspace:
    """Per-user development workspace."""

    @query
    async def whoami(self, ctx: RpcContext) -> WhoamiResult:
        """Return the Router-verified caller principal."""
        return WhoamiResult(principal=ctx.tunnel.principal if ctx.tunnel else "local")


async def allow(offer: TunnelOffer) -> bool:
    return offer.principal.startswith("user:")


mesh = Mesh(Router(url), token=box_token)  # token bound to instance_ids=["box-a"]
mesh.mount(Workspace(), instance_id="box-a", accept_tunnels=allow, on_tunnel_closed=cleanup)
```

The control plane (an account or API key with `meshcall.router.v1.TunnelService/*` in its `call` ACL) opens and manages tunnels; the client connects with only the tunnel credential:

```python
opened = await control.tunnels.open(
    instance="box-a",
    scopes=["dev.v1.Workspace"],
    principal="user:alice/device:phone",
    ttl_seconds=600,
)
# Deliver opened.credential (mtun_…) and opened.instance_id to the client.
# Later: await control.tunnels.revoke(opened.tunnel_id) or await control.tunnels.list()
```

```typescript
import { Mesh, Router } from "meshcall/web";
import { WorkspaceClient } from "./generated/workspace-ts/src/index.js";

const mesh = new Mesh(new Router("wss://relay.example"), { tunnel: credential });
const box = new WorkspaceClient(mesh, instanceId); // targeted client binds tunnel's instance_id
const me = await box.whoami();
```

- **Isolation**: On a tunnel connection, only that instance's scoped methods exist in `Registry` and `/v1/openapi.json`; targeting another instance fails with `permission_denied` (`tunnel_scope`).
- **Lifecycle**: `ttl_seconds` gates new connections; `revoke` ends active connections immediately (`4401` `tunnel_revoked`). While the instance reconnects, calls fail with retryable `unavailable` (`instance_offline`) and resume after re-offer consent. Standalone Routers store tunnels in memory; clustered Routers persist them in `etcd`.

See [Tunnels](protocol.md#tunnels).

### End-to-end sealed tunnels and client authentication / pairing

Open a tunnel with `e2e_key` when the Router must never read payloads, caller metadata, trailers, or error details. MeshCall supports three Noise handshake modes over `mtun_e2e.` credentials:

| Mode | Noise protocol | What it proves | When to use |
| --- | --- | --- | --- |
| **Server-pinned (`NK`)** | `Noise_NK_25519_AESGCM_SHA256` | Instance holds the pinned X25519 key; Router decides caller access | Untrusted relay, control plane already authorizes callers |
| **Mutual auth (`IK`)** | `Noise_IK_25519_AESGCM_SHA256` | Both instance and client prove static X25519 keys | Device only serves previously paired clients, even against a hostile Router |
| **First-time pairing (`IKpsk2`)** | `Noise_IKpsk2_25519_AESGCM_SHA256` | Client proves its static key plus an out-of-band 32-byte PSK (e.g., QR code) | Onboarding a new client; subsequent reconnects switch automatically to `IK` |

Key operational and error rules:

- **No plaintext or protocol downgrade**: `mtun_e2e.` without `e2e_key` (or vice versa) is rejected before connecting; Router refuses plaintext/HTTP calls on E2E tunnels (`permission_denied` / `tunnel_e2e_required`); `require_e2e_peer` (implies `require_e2e`) rejects any non-`IK`/`IKpsk2` call (`permission_denied` / `e2e_peer_required`).
- **Distinct pairing vs. handshake errors**: An unknown, expired, or already-used `pairing_id` returns `unauthenticated` (**`pairing_unknown`**); cryptographic failure, wrong PSK, or rejected peer returns `unauthenticated` (**`e2e_handshake_failed`**).
- **Session recovery**: If an instance restarts and loses session state, it returns `unauthenticated` (`e2e_session_unknown`). The client drops only that connection, re-handshakes, retries a unary call once, and surfaces the error on streams. Tampered frames fail only that call (`e2e_frame_rejected`).
- **Pairing lifecycle**: Show `instance_id`, `e2e_key`, `pairing_id`, and `generate_e2e_psk()` out of band (never through the Router). Confirm waits up to `120s` for human approval; spend the pairing inside `authorize_e2e_peer` when `peer.pairing_id` is set, then omit `pairing` on future app launches.

Cross-language E2E API reference:

| SDK | Keygen / PSK | Server mount options | Client options | Handler context & crypto dep |
| --- | --- | --- | --- | --- |
| **Python** | `generate_e2e_key()`, `generate_e2e_psk()` | `e2e_private_key`, `require_e2e`, `require_e2e_peer`, `authorize_e2e_peer`, `e2e_pairing_psk` | `tunnel=`, `e2e_key=`, `e2e_identity=E2EIdentity(...)` | `ctx.tunnel.sealed`, `ctx.e2e.peer_key`; needs `meshcall[e2e]` |
| **TypeScript** | `generateE2EKey()`, `generateE2EPsk()` | `e2ePrivateKey`, `requireE2E`, `requireE2EPeer`, `authorizeE2EPeer`, `e2ePairingPsk` | `{ tunnel, e2eKey, e2eIdentity }` | `ctx.tunnel.sealed`, `ctx.e2e.peerKey`; WebCrypto (secure context) |
| **Go** | `GenerateE2EKey()`, `GenerateE2EPSK()` | `WithE2EPrivateKey`, `WithRequireE2E`, `WithRequireE2EPeer`, `WithAuthorizeE2EPeer`, `WithE2EPairingPSK` | `WithTunnel`, `WithE2EKey`, `WithE2EIdentity` | `ctx.Tunnel.Sealed`, `ctx.E2E.PeerKey`; stdlib only |
| **Swift** | `E2EKeyPair.generate()` | Client-only | `Mesh(tunnel: grant, identity: E2EIdentity(...))` | Client-only; CryptoKit |
| **JVM** | `E2EKeyPair.generate()` | Client-only | `MeshOptions(tunnel=..., e2eKey=..., e2eIdentity=...)` | Client-only; BouncyCastle X25519 |

```python
from meshcall import (
    E2EIdentity, E2EPairing, E2EPeer, Mesh, Router,
    generate_e2e_key, generate_e2e_psk,
)

# Instance: enforce mutually authenticated paired clients
device_key = generate_e2e_key()  # persist device_key.private_key on the device
paired: set[str] = load_paired_keys()
pairings: dict[str, str] = {"pair-1": generate_e2e_psk()}  # shown out of band (QR)


async def authorize(peer: E2EPeer) -> bool:
    if peer.pairing_id is not None:  # client already proved possession of PSK
        if pairings.pop(peer.pairing_id, None) is None:
            return False
        paired.add(peer.peer_key)
        return True
    return peer.peer_key in paired


server_mesh.mount(
    Device(),
    instance_id="laptop-1",
    accept_tunnels=allow,
    e2e_private_key=device_key.private_key,
    require_e2e_peer=True,
    authorize_e2e_peer=authorize,
    e2e_pairing_psk=pairings.get,
)

# Client: first-time pairing (omit `pairing` on subsequent launches once paired)
me = load_or_generate_client_key()  # generate_e2e_key() once per install
client_mesh = Mesh(
    Router("wss://relay.example"),
    tunnel=credential,          # mtun_e2e.… opened with e2e_key=device_key.public_key
    e2e_key=qr.public_key,      # pinned from QR code, never from the Router
    e2e_identity=E2EIdentity(
        me.private_key,
        qr.instance_id,
        pairing=E2EPairing(qr.pairing_id, qr.psk),
    ),
)
```

See [End-to-end encryption](protocol.md#end-to-end-encryption) and [Client authentication and pairing](protocol.md#client-authentication-and-pairing).
<!-- /mc:block -->

<!-- mc:block id="guide.interceptors-otel-errors" -->
---

## 9. Interceptors, OpenTelemetry, and structured errors

Use interceptors to attach tracing/auth metadata or audit trailers uniformly across every call, and catch typed error subclasses instead of parsing error strings.

### Client and server interceptors

Interceptors wrap calls in onion order (first registered is outermost). In Python:

- Mutate outgoing call options with **`info.options = info.options.replace(...)`** (immutable `CallOptions` dataclass).
- Server `call_next` (`ServerCallNext`) takes **zero arguments**: call **`await call_next()`**.

```python
from meshcall import ClientCallInfo, ClientCallNext, Mesh, Router, RpcContext, ServerCallNext


async def trace_client_interceptor(info: ClientCallInfo, call_next: ClientCallNext):
    metadata = dict(info.options.metadata or {})
    metadata.setdefault("trace-id", "trace-abc-123")
    info.options = info.options.replace(metadata=metadata)
    return await call_next(info)


async def audit_server_interceptor(
    ctx: RpcContext,
    request: object,
    call_next: ServerCallNext,
):
    trace_id = ctx.metadata.get("trace-id", "none")
    ctx.set_trailer("echo-trace-id", trace_id)
    return await call_next()


router = Router("ws://127.0.0.1:8765")
mesh = Mesh(router, interceptors=[trace_client_interceptor])
client = TextProcessorClient(mesh)

mesh.mount(TextProcessor(), interceptors=[audit_server_interceptor])
async with mesh.serve() as server:
    ...
```

- **Cross-runtime HTTP caveat**: Client interceptors currently run on **WebSocket transports only** — HTTP (`http(s)://`) transports in Python, TypeScript, and Go silently skip client interceptors. `meshcall/web` has no client interceptors (only server interceptors on `WebMeshCallServer`).

### OpenTelemetry tracing

Attach the built-in OpenTelemetry interceptors on both sides. Trace context propagates via W3C `traceparent` / `tracestate` call metadata across languages and Routers, recording `service/method` spans and `meshcall.calls` / `meshcall.call.duration` metrics (no-op when no OTel SDK is configured):

```python
# pip install "meshcall[otel]"
from meshcall import Mesh, Router
from meshcall.otel import client_interceptor, server_interceptor

router = Router("ws://127.0.0.1:8765")
mesh = Mesh(router, interceptors=[client_interceptor()])
mesh.mount(TextProcessor(), interceptors=[server_interceptor()])
async with mesh.serve() as server:
    ...
```

```typescript
// requires optional peer dependency @opentelemetry/api
import { Mesh, Router } from "meshcall";
import { otelClientInterceptor, otelServerInterceptor } from "meshcall/otel";

const mesh = new Mesh(new Router(url), { interceptors: [otelClientInterceptor()] });
mesh.mount(new TextProcessor(), { interceptors: [otelServerInterceptor()] });
await using server = await mesh.startServing();
```

Go has no built-in OpenTelemetry package; write a `ClientInterceptor` / `ServerInterceptor` to propagate `traceparent` in metadata. See [Interceptors and observability](architecture.md#interceptors-and-observability).

### Handling typed errors

Every standard protocol error code maps to a dedicated subclass (all 10 codes), plus `CredentialSourceError` for misconfigured credential sources and `ContractError` for contract definition errors:

| Error code | Python / TypeScript class | Common triggers |
| --- | --- | --- |
| `invalid_argument` | `InvalidArgumentError` | Request validation (`violations`), `instance_required`, `token_expired`, `idempotency_key_on_duplex` |
| `method_not_found` | `MethodNotFoundError` | Unknown service/method, `duplex_over_http` |
| `unauthenticated` | `UnauthenticatedError` | Bad credentials, `token_revoked`, `tunnel_revoked`, `pairing_unknown`, `e2e_handshake_failed`, `e2e_session_unknown` |
| `permission_denied` | `PermissionDeniedError` | ACL refusal, `tunnel_scope`, `tunnel_rejected`, `tunnel_e2e_required`, `e2e_peer_required` |
| `deadline_exceeded` | `DeadlineExceededError` | Server/Router/client timeout or stream `idle` timeout |
| `cancelled` | `CallCancelledError` | Caller cancelled or primary dedup caller disconnected |
| `unavailable` | `UnavailableError` | `no_instances`, `instance_offline`, `circuit_open`, `router_draining`, `credential_source` |
| `resource_exhausted` | `ResourceExhaustedError` | `overloaded`, `frame_too_large` |
| `protocol_error` | `ProtocolError` | `flow_control_violation`, client `invalid_response` / `invalid_output_item` |
| `internal` | `InternalError` | Uncaught handler exception or server response contract bug |

```python
from meshcall import (
    CredentialSourceError,
    DeadlineExceededError,
    InvalidArgumentError,
    UnauthenticatedError,
    UnavailableError,
)

try:
    await client.with_options(timeout=2.0).add(10, 20)
except InvalidArgumentError as err:
    # Field-level validation failures (never echoes sensitive input values)
    for v in err.violations:
        print(f"Field '{v.path}' failed '{v.code}': {v.message}")
except UnauthenticatedError as err:
    print(f"Auth/E2E failure (reason={err.reason})")
except DeadlineExceededError as err:
    print(f"Timed out (source={err.source}, reason={err.reason})")
except UnavailableError as err:
    print(f"Unavailable (reason={err.reason}, retryable={err.retryable})")
except CredentialSourceError as err:
    print(f"Misconfigured credential source: {err}")
```

For the exhaustive `details.reason` and WebSocket close-code tables, see [Errors and close codes](protocol.md#errors-and-close-codes) and [Structured `details` and reasons](protocol.md#structured-details-and-reasons).
<!-- /mc:block -->

<!-- mc:block id="guide.ai-init" -->
---

## 10. AI coding assistant integration (`meshcall init`)

Install MeshCall's standalone skill into your repository so AI coding assistants know how to author strict contracts, generate clients, and inspect or invoke live services from the CLI:

```bash
# Default (universal): writes .agents/skills/meshcall/SKILL.md and updates AGENTS.md
# Works with OpenAI Codex, Google Antigravity, OpenCode, Amp, and AGENTS.md-aware tools
meshcall init

# Target specific assistants (repeatable, or comma-separated):
meshcall init --agent universal  # .agents/skills/meshcall/SKILL.md + AGENTS.md
meshcall init --agent claude     # .claude/skills/meshcall/SKILL.md + CLAUDE.md
meshcall init --agent cursor     # .cursor/rules/meshcall.mdc + AGENTS.md
meshcall init --agent copilot    # .github/skills/meshcall/SKILL.md + .github/copilot-instructions.md
meshcall init --agent windsurf   # .windsurf/rules/meshcall.md + AGENTS.md
meshcall init --agent all        # every target above (including universal)
```

When `--agent` is specified, only the listed targets are written (include `universal` if you also want `.agents/`). Re-running `meshcall init` is idempotent, and locally edited skill files are preserved unless you pass `--force`.
<!-- /mc:block -->
