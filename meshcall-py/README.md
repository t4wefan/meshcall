<!-- mc:block id="pkg.py.overview" -->
# meshcall (Python SDK)

**English** | [简体中文](https://github.com/t4wefan/meshcall/blob/main/meshcall-py/README.zh-CN.md)

Asynchronous, typed streaming RPC for Python over WebSocket, HTTP, Unix domain sockets, and Windows named pipes. Services declare contracts with Pydantic v2 models, register with the standalone Go Router through `Mesh`, and interoperate with TypeScript, Go, Swift, and Kotlin/JVM peers.

| Capability | `meshcall` (Python) |
| --- | --- |
| **Minimum runtime** | Python `>=3.11` (`pydantic>=2.11`, `websockets>=16.1`, `httpx>=0.28`) |
| **Role** | Full-stack runtime: Client + Server + `LocalRouter` |
| **Transports** | `ws://`, `wss://`, `unix://`, `pipe://`, `http://`, `https://`, Direct (`RpcServer` + `WebSocketDirectServerDriver`) |
| **Security & HA** | Tunnels, E2E (`Noise_NK_25519_AESGCM_SHA256` / `Noise_IK_25519_AESGCM_SHA256` / `Noise_IKpsk2_25519_AESGCM_SHA256`), `CredentialSource`, cluster `meshcall.router.v1.Endpoints/list` failover |
| **Code generation** | `meshcall generate --language python` (also `typescript`, `go`, `swift`, `kotlin`) |
| **Optional extras** | `meshcall[otel]` (`opentelemetry-api>=1.27`), `meshcall[e2e]` (`cryptography>=44`) |
<!-- /mc:block -->

<!-- mc:block id="pkg.py.install" -->
## Install

Requires **Python `>= 3.11`**.

```bash
uv add meshcall
# or: pip install meshcall

# Optional extras:
uv add "meshcall[otel]"          # OpenTelemetry spans & metrics (opentelemetry-api>=1.27)
uv add "meshcall[e2e]"           # End-to-end sealed tunnels (cryptography>=44)
```

Prebuilt `meshcall-router` and `meshcall` CLI binaries ship inside platform wheels for Linux (`manylinux` and `musllinux`), macOS, and Windows—no Go toolchain is required. On platforms that fall back to the pure-Python wheel, download and verify the matching release binaries into your per-user cache once:

```bash
uv run meshcall router install
```

Set `MESHCALL_ROUTER_BINARY` to override the bundled or cached Router binary path.

If coding agents work on your repository, install the first-party agent skill once:

```bash
uv run meshcall init                  # default: .agents/skills/meshcall/SKILL.md + AGENTS.md
uv run meshcall init --agent claude   # targets: claude | cursor | copilot | windsurf | all
```
<!-- /mc:block -->

<!-- mc:block id="pkg.py.service-di" -->
## Define services, DI, and serve

A service is a `@service` class with Pydantic v2 models for structured inputs and outputs.

```python
from collections.abc import AsyncIterator
from typing import Annotated

from pydantic import BaseModel

from meshcall import (
    Balance,
    DuplexChannel,
    LocalRouter,
    Mesh,
    RpcContext,
    RpcLogger,
    dependency,
    meta,
    mutates,
    query,
    service,
    stream,
)


class Message(BaseModel):
    text: str


@dependency
async def current_user(authorization: Annotated[str, meta("authorization")]) -> str:
    return authorization.removeprefix("Bearer ")


CallerId = Annotated[str | None, meta("x-caller-id")]


@service("chat.v1.Chat", balance=Balance.sticky("request.session_id"))
class Chat:
    """Chat sessions."""

    @query
    async def last_message(self, session_id: str) -> Message:
        """Read a session's latest message (read-only and idempotent)."""
        return Message(text=f"last message in {session_id}")

    @mutates(idempotent=True)
    async def send(
        self,
        session_id: str,
        text: str,
        logger: RpcLogger,
        user: str = current_user,
        caller: CallerId = None,
    ) -> Message:
        """Append a message and return the reply (retry-safe write)."""
        logger.info("session={} user={} caller={}", session_id, user, caller)  # noqa: PLE1205
        return Message(text=f"{user}: {text}")

    @stream
    async def watch(self, session_id: str) -> AsyncIterator[Message]:
        """Stream replies as they arrive (server stream)."""
        yield Message(text=f"watching {session_id}")

    @mutates(idempotent=True)
    async def ingest(self, session_id: str, items: AsyncIterator[Message]) -> Message:
        """Store a stream of messages (client stream)."""
        count = 0
        async for _ in items:
            count += 1
        return Message(text=f"ingested {count}")

    @mutates(reason="Interactive token-by-token echo requires full duplex.")
    async def converse(
        self, session_id: str, channel: DuplexChannel[Message, Message]
    ) -> None:
        """Bidirectional conversation (restricted last-resort duplex)."""
        async for item in channel:
            await channel.send(Message(text=f"{session_id}: {item.text}"))
```

### Method shapes, routing, and strict mode

- **Decorators**:
  - `@query` declares a pure read (`read_only=True`, `idempotent=True`).
  - `@mutates(...)` declares a state-changing unary, client-stream, or duplex method. Bare `@mutates` defaults to `destructive=True`; pass `idempotent=True` for retry-safe writes.
  - `@stream` declares a server stream (`AsyncIterator[Out]`). Bare `@stream` is read-only unless the method name looks mutating; pass `read_only=False, idempotent=False` for side-effecting streams.
  - **Duplex** is a restricted last resort: decorate with `@mutates(reason="...")`, accept `DuplexChannel[In, Out]`, and return `None`. Duplex calls are never retried or deduplicated, reject `idempotency_key`, and are unavailable over HTTP.
- **Routing & sticky keys**: pass `targeted=True` on `@service(...)` for stateful instances addressed by `instance_id`, or `balance=Balance.sticky("request.<field>")` for sticky hashing. Python **requires the `request.` prefix** on `Balance.sticky(...)`; omitting it raises `ContractError` at import time.
- **Strict mode**: set `MESHCALL_STRICT=1` in development and CI (or `strict=True` on `mesh.mount(...)`) so contract warnings (`W001`–`W006`, such as missing docstrings or unannotated mutations) fail fast with a fix hint.
- **Dependency injection & metadata**:
  - Handlers can inject `ctx: RpcContext`, `logger: RpcLogger`, `@dependency` providers (or `Annotated[T, dependency(provider)]`), and `Annotated[T, meta("key")]`. Injected parameters are stripped from contracts and generated clients.
  - `@dependency` providers may be sync, async, or sync/async generators (generator cleanup runs after the call finishes, on success, error, or cancellation).
  - `meta("key")` is **case-insensitive** for caller metadata keys in Python (reserved `meshcall-*` keys match lowercase only). Missing required metadata raises `InvalidArgumentError` (`reason: "missing_metadata"`).

### Mount, serve, and `LocalRouter`

Service registration and policy options belong on **`mesh.mount(...)`**—**not** on `mesh.serve(...)` or `mesh.run(...)`. Passing `instance_id`, `max_inflight`, `strict`, `interceptors`, or tunnel/E2E hooks to `serve()` or `run()` raises `TypeError`.

```python
import asyncio

from meshcall import LocalRouter, Mesh
from meshcall.otel import server_interceptor


async def main() -> None:
    async with LocalRouter(port=0) as router:
        mesh = Mesh(router)
        mesh.mount(
            Chat(),
            instance_id="chat-1",
            max_inflight=64,
            strict=True,
            interceptors=[server_interceptor()],
        )
        async with mesh.serve(drain_timeout=30.0, isolate_handlers=False) as server:
            print(f"serving on {server.url}")
            await asyncio.Event().wait()


asyncio.run(main())
```

- **`mesh.mount(*services, ...)`** accepts `instance_id`, `max_inflight`, `strict`, `interceptors`, `accept_tunnels`, `on_tunnel_closed`, `e2e_private_key`, `require_e2e`, `require_e2e_peer`, `authorize_e2e_peer`, and `e2e_pairing_psk`.
- **`mesh.serve(...)` / `mesh.run(...)`** accept only process/loop runtime options: `drain_timeout=30.0`, `access_log=True`, `log_level="INFO"`, `colorize=False`, `logger=None`, and `isolate_handlers=False`.
  - `async with mesh.serve() as server:` runs in the background (`RunningServer`: `.url`, `.instance_id`, `await server.stop()`, `await server.wait_closed()`, `await server.wait_refused()`); `await mesh.serve()` and blocking `mesh.run()` serve until `SIGINT` / `SIGTERM` and then drain. Call `await mesh.drain(timeout=...)` to drain explicitly.
  - **`isolate_handlers=False` (default)** runs handlers inline on the caller's asyncio event loop so they can share application async pools. **`isolate_handlers=True`** moves handlers to a dedicated worker thread and event loop so synchronous blocking cannot stall frame I/O; handlers must then not use objects bound to the caller's event loop.
- **`LocalRouter(...)`** manages a local `meshcall-router` subprocess (`host`, `port`, `unix_path`, `pipe`, `max_frame_size`, `outbox_size`, `max_connections`, `binary_path`, `auth_file`, `metrics_listen`, `http_cors_origins`, `http_default_timeout`, `startup_timeout=10`, `shutdown_timeout=5`). It exposes `.url`, `.http_url`, `.bound_port`, `.pid`, `.is_running`, and `await router.wait_closed()`.
<!-- /mc:block -->

<!-- mc:block id="pkg.py.client-codegen" -->
## Generate clients and explore with the CLI

Generate typed clients from a Python `module:Class` or a portable `.meshcall.json` contract for **all 5 target languages** (`python`, `typescript`, `go`, `swift`, `kotlin`):

```bash
# Python package (add --single-file for a standalone .py file)
uv run meshcall generate my_app.service:Chat --language python --output generated/chat-py

# Cross-language clients from the same service
uv run meshcall generate my_app.service:Chat --language typescript --output generated/chat-ts
uv run meshcall generate my_app.service:Chat --language go --output internal/chatclient
uv run meshcall generate my_app.service:Chat --language swift --output Sources/ChatClient
uv run meshcall generate my_app.service:Chat --language kotlin --output src/main/kotlin/chat
```

Programmatic contract helpers are exported from `meshcall`: `get_service_contract(Chat)`, `render_contract([...])`, `write_contract([...], "chat.meshcall.json")`, `load_contract("chat.meshcall.json")`, and `lint_contract(contract)`.

### Calling through generated clients

```python
from meshcall import Mesh, Router
from meshcall_actor_v1_actor_client import ActorClient
from meshcall_chat_v1_chat_client import ChatClient


async def main() -> None:
    async with Mesh(Router("ws://127.0.0.1:8765")) as mesh:
        chat = ChatClient(mesh)  # shares the Mesh's single connection
        reply = await chat.with_options(
            timeout=5.0,
            idempotency_key="send-s1-1",
            metadata={"x-caller-id": "cli"},
        ).send("s1", "hello")
        print(reply.text)

        # Targeted services bind instance in the client constructor:
        actor = ActorClient(mesh, instance="a")
        status = await actor.status()
```

- Generated methods take only business parameters (followed by the inbound `AsyncIterable` for client streams).
- Per-call options live on `.with_options(timeout=..., idle_timeout=..., metadata=..., idempotency_key=..., instance=...)`, returning a lightweight view sharing the same connection.
- For `@service(..., targeted=True)`, generated clients bind the target at construction (`ActorClient(mesh, instance="a")`) rather than on every method call.

### Live CLI inspection and invocation

```bash
uv run meshcall router inspect --router ws://127.0.0.1:8765
uv run meshcall call chat.v1.Chat.send '{"session_id": "s1", "text": "hello"}'
```
<!-- /mc:block -->

<!-- mc:block id="pkg.py.transports-failover" -->
## Transports and cluster failover

`Router()` with no arguments reads `MESHCALL_ROUTER_URL` (comma-separated for multiple URLs) and falls back to `ws://127.0.0.1:8765`.

| Transport | Configuration | Server mount | Duplex | Notes & caveats |
| --- | --- | --- | --- | --- |
| **WebSocket** | `Router("ws://...")`, `Router("wss://...")`, or `Router(["ws://a:8765", "ws://b:8765"])` | Yes | Yes | Full feature set; automatic cluster `meshcall.router.v1.Endpoints/list` failover |
| **Unix socket** | `Router(unix_path="/tmp/mc.sock")` or `Router("unix:///tmp/mc.sock")` | Yes | Yes | Linux, macOS, FreeBSD; portable path ceiling `103` UTF-8 bytes |
| **Named pipe** | `Router(pipe="meshcall")` or `Router("pipe://meshcall")` | Yes | Yes | Windows local transport (`\\.\pipe\NAME`) |
| **HTTP v1** | `Router("http://...")` or `Router("https://...")` (`httpx`) | No (`ContractError`) | No (`method_not_found`, `reason: "duplex_over_http"`) | Unary retry, server/client streams, and built-in Router services work; **HTTP transport currently does not run client `interceptors`** |
| **Direct mode** | `RpcServer(services=[...], driver=WebSocketDirectServerDriver(...))` + `ClientBase(WebSocketClientDriver(...))` | Yes (accepts clients) | Yes | Point-to-point WebSocket without a Router; default server `idle_timeout=45.0` (`45s`) |

### Automatic cluster failover (`Endpoints/list`)

Over `ws://` and `wss://`, both `Mesh` clients and mounted servers periodically query `meshcall.router.v1.Endpoints/list` on the active Router:

- `refresh_after_seconds` is clamped to `>= 1s` (no upper cap; defaults to `60s` when omitted).
- A `wss://` peer **never downgrades** to discovered `ws://` URLs.
- On disconnect, reconnect attempts follow this exact order: **discovered alternate cluster edges first → other statically configured URLs → current failed endpoint last**.

See [Protocol — Cluster endpoint discovery](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md#cluster-endpoint-discovery) for wire details.
<!-- /mc:block -->

<!-- mc:block id="pkg.py.auth-tunnels-e2e" -->
## Authentication, built-in services, tunnels, and E2E

### Static credentials and dynamic `CredentialSource`

Pass exactly one of `token=`, `credentials=`, or `tunnel=` to `Mesh(router, ...)`:

- **Static**: `token="mk_..."`, `credentials=RouterCredentials.bearer("mk_...")`, or `credentials=RouterCredentials.basic("admin", password)`.
- **Dynamic `CredentialSource`**: pass a sync or async callable `() -> str | Awaitable[str]` to `token=` or `tunnel=`. The runtime calls it before every WebSocket connection, server registration, or HTTP request, and asks it again after a Router `401` or `4401` refusal.
  - If the source throws or returns an empty string, the attempt fails with a retryable `UnavailableError` (`reason: "credential_source"`).
  - If the source returns the wrong credential kind (for example, an `mtun_` tunnel credential from a `token=` source, or a plain `mtun_` credential when `e2e_key` is pinned), the runtime raises non-retryable `CredentialSourceError`.

### Built-in Router clients on `Mesh`

Every `Mesh` exposes three typed Router sub-clients:

- **`mesh.registry`** (`meshcall.router.v1.Registry`): `await mesh.registry.list()`, `await mesh.registry.describe(service)`, `await mesh.registry.describe_instance(instance_id)`.
- **`mesh.auth`** (`meshcall.router.v1.AuthService`):
  - `await mesh.auth.whoami()`
  - `await mesh.auth.issue_token(scopes, ttl_seconds=900, *, principal=None)` — scope with `RouterScope(service=..., methods=[...], register_service=..., instance_ids=...)`. When `principal` is set, the Router injects `meshcall-token-principal` and handlers read `ctx.token_principal`.
  - `await mesh.auth.renew_token(token_id, *, ttl_seconds=...)` — expired, revoked, or unknown tokens raise `InvalidArgumentError` (`reason: "token_expired"`).
  - `await mesh.auth.list_tokens()`
  - `await mesh.auth.revoke_token(token_id)`
- **`mesh.tunnels`** (`meshcall.router.v1.TunnelService`):
  - `await mesh.tunnels.open(instance=..., scopes=..., principal=..., ttl_seconds=3600, max_connections=..., e2e_key=..., intersect_scopes=False)`
  - `await mesh.tunnels.revoke(tunnel_id)`
  - `await mesh.tunnels.list(instance=None, principal=None)`

### Tunnels and end-to-end encryption (`meshcall[e2e]`)

End-to-end sealed tunnels require `meshcall[e2e]` (`cryptography>=44`) and a `ws://` / `wss://` Router. Keys and PSKs are 32-byte unpadded base64url strings created with `generate_e2e_key() -> E2EKeyPair`, `e2e_public_key(private_key)`, and `generate_e2e_psk()`.

```python
from meshcall import (
    E2EIdentity,
    E2EPairing,
    E2EPeer,
    Mesh,
    Router,
    TunnelOffer,
    generate_e2e_key,
    generate_e2e_psk,
)

# 1. Server instance holds its static X25519 private key and opts in via mount(...)
server_keys = generate_e2e_key()
pairing_id, psk = "pair-1", generate_e2e_psk()
trusted_clients: set[str] = set()


async def authorize_peer(peer: E2EPeer) -> bool:
    if peer.pairing_id == pairing_id and peer.peer_key:
        trusted_clients.add(peer.peer_key)
        return True
    return peer.peer_key in trusted_clients


server_mesh.mount(
    Chat(),
    instance_id="worker-1",
    accept_tunnels=lambda offer: isinstance(offer, TunnelOffer),
    e2e_private_key=server_keys.private_key,
    require_e2e=True,
    require_e2e_peer=True,
    authorize_e2e_peer=authorize_peer,
    e2e_pairing_psk=lambda pid: psk if pid == pairing_id else None,
)

# 2. Issuer opens a tunnel pinning the instance's public key
opened = await issuer_mesh.tunnels.open(
    instance="worker-1",
    scopes=["chat.v1.Chat"],
    principal="alice",
    e2e_key=server_keys.public_key,
)

# 3. Client connects with NK (omit e2e_identity), IK (e2e_identity without pairing),
#    or IKpsk2 (first-time pairing with E2EPairing, then IK on subsequent sessions)
client_keys = generate_e2e_key()
async with Mesh(
    Router("wss://router.example"),
    tunnel=opened.credential,
    e2e_key=server_keys.public_key,
    e2e_identity=E2EIdentity(
        private_key=client_keys.private_key,
        instance_id="worker-1",
        pairing=E2EPairing(id=pairing_id, psk=psk),
    ),
) as client_mesh:
    ...
```

- **Handler context**: calls arriving over a tunnel expose `ctx.tunnel` (`id`, `principal`, `scopes`, `sealed`) and, for sealed calls, `ctx.e2e` (`E2EPeer`: `protocol`, `session`, `tunnel`, `peer_key`, `pairing_id`).
- **Lifecycle & errors**:
  - Passing an `mtun_e2e.` credential without `e2e_key=` (or passing `e2e_key=` over HTTP) raises `ValueError` before sending any frame.
  - Unknown, spent, or expired `pairing_id` fails with `UnauthenticatedError` (`reason: "pairing_unknown"`), distinct from wrong PSK / wrong key / rejected peer (`reason: "e2e_handshake_failed"`).
  - If the server lost an E2E session (for example after restart), calls fail with `UnauthenticatedError` (`reason: "e2e_session_unknown"`); the Python client drops the connection and re-handshakes once automatically.
  - Calling a `require_e2e_peer=True` service without an authenticated E2E peer fails with `PermissionDeniedError` (`reason: "e2e_peer_required"`).

See [Protocol — Tunnels](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md#tunnels) and [End-to-end encryption](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md#end-to-end-encryption) for full wire rules.
<!-- /mc:block -->

<!-- mc:block id="pkg.py.errors-policies" -->
## Errors, defaults, interceptors, and OpenTelemetry

### Error hierarchy

Every RPC error inherits from `MeshCallError`, exposing `.code`, `.message`, `.retryable`, `.details`, `.source` (`"client"` | `"router"` | `"server"`), and `.reason`. Protocol error codes are enumerated on `ErrorCode`.

| Exception class | `ErrorCode` / base | Notable attributes & notes |
| --- | --- | --- |
| `InvalidArgumentError` | `invalid_argument` | `.violations: list[Violation]` (`path`, `code`, `message`; never leaks input values) |
| `MethodNotFoundError` | `method_not_found` | Unknown service/method, or `reason: "duplex_over_http"` |
| `UnauthenticatedError` | `unauthenticated` | Auth failure, close `4401`, `pairing_unknown`, `e2e_handshake_failed`, `e2e_session_unknown` |
| `PermissionDeniedError` | `permission_denied` | ACL / scope denial, close `1008` (`policy_violation`), `tunnel_rejected`, `e2e_peer_required` |
| `DeadlineExceededError` | `deadline_exceeded` | Call timeout or stream idle timeout (`reason: "idle"`) |
| `CallCancelledError` | `cancelled` | RPC cancellation (**distinct from `asyncio.CancelledError`**) |
| `UnavailableError` | `unavailable` | Disconnection, no instances, `credential_source`, `instance_offline` (often `retryable=True`) |
| `ResourceExhaustedError` | `resource_exhausted` | `overloaded`, `frame_too_large`, `flow_control_violation`, rate limits |
| `ProtocolError` | `protocol_error` | `.call_id` when attributable to one call; malformed frames or client-side response validation failure |
| `InternalError` | `internal` | Unhandled server exception or server output breaking its own contract |
| `CredentialSourceError` | `ValueError` | Mismatched credential kind returned by `CredentialSource`; **never retried** |
| `ContractError` | `MeshCallError` (`invalid_argument`) | Local service definition / strict-mode violation, or mounting on HTTP / tunnel `Mesh` |
| `DriverStateError` | `MeshCallError` (`internal`) | Invalid local driver/process lifecycle state (e.g. `LocalRouter` not running, `Mesh` already serving) |

### `Mesh` and policy defaults

| Parameter / Policy | Default | Notes |
| --- | --- | --- |
| `ping_interval` / `ping_timeout` | `15.0` (`15s`) / `10.0` (`10s`) | Pass `ping_interval=None` to disable keepalive pings |
| `ReconnectPolicy` | `enabled=True`, `initial_delay=0.1` (`100ms`), `max_delay=30.0` (`30s`), `multiplier=2.0`, `jitter=0.2`, `max_attempts=None` | Exponential backoff with jitter; `max_attempts=None` retries indefinitely |
| `RetryPolicy` | `enabled=True`, `max_attempts=3`, `initial_delay=0.1` (`100ms`), `max_delay=2.0` (`2s`), `multiplier=2.0`, `jitter=0.2`, `retry_codes={"unavailable", "resource_exhausted"}` | Unary only, when `retryable=True` and method is `idempotent` or carries `idempotency_key` |
| `deadline_grace` | `None` → `max(1.0, timeout * 0.1)` (`max(1s, 10%)`) | Client wait past `timeout` for peer's own `deadline_exceeded` |
| `max_frame_size` | `64 MiB` (`67108864` bytes) | Also the Router ceiling |
| `drain_timeout` | `30.0` (`30s`) | Configured on `mesh.serve(...)` / `mesh.run(...)` |

### Interceptors and `meshcall.otel`

Client interceptors receive `(info, call_next)` and update `info.options` with **`.replace(...)`**. Server interceptors receive `(ctx, request, call_next)` where `call_next` takes **zero arguments (`await call_next()`)**, and are registered via **`mesh.mount(..., interceptors=[...])`**:

```python
from meshcall import ClientCallInfo, ClientCallNext, Mesh, Router, RpcContext, ServerCallNext
from meshcall.otel import client_interceptor, server_interceptor


async def add_trace_header(info: ClientCallInfo, call_next: ClientCallNext):
    meta = {**(info.options.metadata or {}), "x-app": "demo"}
    info.options = info.options.replace(metadata=meta)
    return await call_next(info)


async def audit_server(ctx: RpcContext, request: object, call_next: ServerCallNext):
    return await call_next()


client_mesh = Mesh(
    Router("ws://127.0.0.1:8765"),
    interceptors=[client_interceptor(), add_trace_header],
)

server_mesh = Mesh(Router("ws://127.0.0.1:8765"))
server_mesh.mount(Chat(), interceptors=[server_interceptor(), audit_server])
```

- `meshcall.otel` (`meshcall[otel]`) emits `CLIENT`/`SERVER` spans (`service/method`) plus `meshcall.calls` and `meshcall.call.duration` metrics, propagating W3C trace context through call metadata across languages (`meshcall/otel` in TypeScript). With no OpenTelemetry SDK configured, both interceptors are no-ops.
- **Caveat (optional non-nullable fields)**: Python Pydantic validation rejects `null` for optional non-nullable fields (for example `limit: int = 20`), whereas TypeScript servers normalize `null` to omitted for `.optional()` / `.default(...)` inputs. Declare `int | None = None` explicitly in Python if callers may send `null`.
<!-- /mc:block -->

<!-- mc:block id="pkg.py.verify-links" -->
## Verify

From `meshcall-py/`:

```bash
uv run ruff check src tests
uv run pyright
uv run pytest -q
```

## Documentation

- [Monorepo overview & quickstart](https://github.com/t4wefan/meshcall#readme) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/README.zh-CN.md))
- [User Guide & Cookbook](https://github.com/t4wefan/meshcall/blob/main/docs/guide.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/guide.md))
- [Protocol specification](https://github.com/t4wefan/meshcall/blob/main/docs/protocol.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/protocol.md))
- [Runtime architecture](https://github.com/t4wefan/meshcall/blob/main/docs/architecture.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/architecture.md))
- [Router operations, auth & CLI](https://github.com/t4wefan/meshcall/blob/main/docs/router.md) ([简体中文](https://github.com/t4wefan/meshcall/blob/main/docs/zh-CN/router.md))
<!-- /mc:block -->
