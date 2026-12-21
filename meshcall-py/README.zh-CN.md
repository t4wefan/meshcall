<!-- mc:block id="pkg.py.overview" -->
# meshcall (Python SDK)

[English](./README.md) | **简体中文**

面向 Python 的异步强类型流式 RPC 框架，支持 WebSocket、HTTP、Unix 域套接字与 Windows 命名管道。服务使用 Pydantic v2 模型定义契约，通过 `Mesh` 注册到独立 Go `Router`，并与 TypeScript、Go、Swift 与 Kotlin/JVM 对端无缝互操作。

| 能力维度 | `meshcall`（Python） |
| --- | --- |
| **最低运行时** | Python `>=3.11`（`pydantic>=2.11`、`websockets>=16.1`、`httpx>=0.28`） |
| **角色** | 全栈运行时：Client + Server + `LocalRouter` |
| **传输协议** | `ws://`、`wss://`、`unix://`、`pipe://`、`http://`、`https://`、Direct 直连模式（`RpcServer` + `WebSocketDirectServerDriver`） |
| **安全与高可用** | 隧道、端到端加密（`Noise_NK_25519_AESGCM_SHA256` / `Noise_IK_25519_AESGCM_SHA256` / `Noise_IKpsk2_25519_AESGCM_SHA256`）、`CredentialSource`、集群 `meshcall.router.v1.Endpoints/list` 故障转移 |
| **代码生成** | `meshcall generate --language python`（同时支持 `typescript`、`go`、`swift`、`kotlin`） |
| **可选扩展** | `meshcall[otel]`（`opentelemetry-api>=1.27`）、`meshcall[e2e]`（`cryptography>=44`） |
<!-- /mc:block -->

<!-- mc:block id="pkg.py.install" -->
## 安装

要求 **Python `>= 3.11`**。

```bash
uv add meshcall
# 或：pip install meshcall

# 可选扩展：
uv add "meshcall[otel]"          # OpenTelemetry span 与指标（opentelemetry-api>=1.27）
uv add "meshcall[e2e]"           # 端到端加密隧道（cryptography>=44）
```

Linux（`manylinux` 与 `musllinux`）、macOS 与 Windows 的平台 wheel 包已内置预编译的 `meshcall-router` 与 `meshcall` CLI 二进制，无需安装 Go 工具链。在回退到纯 Python wheel 的平台上，运行一次以下命令即可将对应版本的发行二进制下载并校验至用户级缓存：

```bash
uv run meshcall router install
```

如需覆盖内置或缓存的 `Router` 二进制路径，可设置环境变量 `MESHCALL_ROUTER_BINARY`。

如果项目中使用 AI 编程助手，只需安装一次官方 Agent 技能：

```bash
uv run meshcall init                  # 默认生成：.agents/skills/meshcall/SKILL.md + AGENTS.md
uv run meshcall init --agent claude   # 可选目标：claude | cursor | copilot | windsurf | all
```
<!-- /mc:block -->

<!-- mc:block id="pkg.py.service-di" -->
## 定义服务、依赖注入与托管运行

服务就是一个 `@service` 类，使用 Pydantic v2 模型描述结构化输入与输出。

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
    """聊天会话服务。"""

    @query
    async def last_message(self, session_id: str) -> Message:
        """读取会话最新消息（只读且幂等）。"""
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
        """追加一条消息并返回回复（可安全重试的写入）。"""
        logger.info("session={} user={} caller={}", session_id, user, caller)  # noqa: PLE1205
        return Message(text=f"{user}: {text}")

    @stream
    async def watch(self, session_id: str) -> AsyncIterator[Message]:
        """持续推送会话回复（服务端流）。"""
        yield Message(text=f"watching {session_id}")

    @mutates(idempotent=True)
    async def ingest(self, session_id: str, items: AsyncIterator[Message]) -> Message:
        """写入一批消息流（客户端流）。"""
        count = 0
        async for _ in items:
            count += 1
        return Message(text=f"ingested {count}")

    @mutates(reason="Interactive token-by-token echo requires full duplex.")
    async def converse(
        self, session_id: str, channel: DuplexChannel[Message, Message]
    ) -> None:
        """双向会话（受限的最后手段双向流）。"""
        async for item in channel:
            await channel.send(Message(text=f"{session_id}: {item.text}"))
```

### 调用形态、路由与严格模式

- **装饰器**：
  - `@query` 声明纯读取（`read_only=True`、`idempotent=True`）。
  - `@mutates(...)` 声明修改状态的一元调用、客户端流或双向流方法。裸 `@mutates` 默认为 `destructive=True`；可安全重试的写入请传 `idempotent=True`。
  - `@stream` 声明服务端流（`AsyncIterator[Out]`）。裸 `@stream` 默认按只读处理（除非方法名看起来像变更操作）；有副作用的服务端流请显式传 `read_only=False, idempotent=False`。
  - **双向流（`duplex`）** 是受限的最后手段：使用 `@mutates(reason="...")` 声明，接收 `DuplexChannel[In, Out]` 参数并返回 `None`。双向流不重试、不去重、拒绝 `idempotency_key`，且不支持 HTTP 传输。
- **路由与粘性键**：有状态实例在 `@service(...)` 上声明 `targeted=True` 并按 `instance_id` 定向调用；粘性哈希使用 `balance=Balance.sticky("request.<field>")`。Python 中 `Balance.sticky(...)` **必须带 `request.` 前缀**，省略会在导入期抛出 `ContractError`。
- **严格模式**：开发与 CI 中设置 `MESHCALL_STRICT=1`（或在 `mesh.mount(...)` 传 `strict=True`），遇到契约告警（`W001`–`W006`，如缺少文档字符串或未标注副作用的变更方法）会在导入或挂载阶段立即失败并给出修复提示。
- **依赖注入与元数据**：
  - 处理函数可注入 `ctx: RpcContext`、`logger: RpcLogger`、`@dependency` provider（或 `Annotated[T, dependency(provider)]`）以及 `Annotated[T, meta("key")]`。所有注入参数都会从契约与生成客户端中剥离。
  - `@dependency` provider 可以是同步函数、异步函数或同步/异步生成器（生成器的清理逻辑在调用结束时运行，无论成功、异常还是取消）。
  - Python 中 `meta("key")` 对调用方元数据键**大小写不敏感**（保留键 `meshcall-*` 仅精确匹配小写）。缺失必填元数据时抛出 `InvalidArgumentError`（`reason: "missing_metadata"`）。

### 挂载、托管与 `LocalRouter`

服务注册与策略选项均属于 **`mesh.mount(...)`**，**不属于** `mesh.serve(...)` 或 `mesh.run(...)`。把 `instance_id`、`max_inflight`、`strict`、`interceptors` 或隧道/E2E 钩子传给 `serve()` / `run()` 会在运行期抛出 `TypeError`。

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

- **`mesh.mount(*services, ...)`** 接受 `instance_id`、`max_inflight`、`strict`、`interceptors`、`accept_tunnels`、`on_tunnel_closed`、`e2e_private_key`、`require_e2e`、`require_e2e_peer`、`authorize_e2e_peer` 与 `e2e_pairing_psk`。
- **`mesh.serve(...)` / `mesh.run(...)`** 仅接受进程与事件循环运行选项：`drain_timeout=30.0`、`access_log=True`、`log_level="INFO"`、`colorize=False`、`logger=None` 与 `isolate_handlers=False`。
  - `async with mesh.serve() as server:` 在后台托管并返回 `RunningServer`（`.url`、`.instance_id`、`await server.stop()`、`await server.wait_closed()`、`await server.wait_refused()`）；`await mesh.serve()` 与阻塞式 `mesh.run()` 会持续运行直到收到 `SIGINT` / `SIGTERM`，随后排空在途调用。也可以显式调用 `await mesh.drain(timeout=...)`。
  - **`isolate_handlers=False`（默认）** 在调用方所在的 asyncio 事件循环上直接执行处理函数，可直接复用应用的异步连接池。**`isolate_handlers=True`** 将处理函数移至独立工作线程与事件循环，防止同步阻塞拖垮逻辑帧 I/O，但此时处理函数不得访问绑定到调用方事件循环的对象。
- **`LocalRouter(...)`** 管理本地 `meshcall-router` 子进程，支持 `host`、`port`、`unix_path`、`pipe`、`max_frame_size`、`outbox_size`、`max_connections`、`binary_path`、`auth_file`、`metrics_listen`、`http_cors_origins`、`http_default_timeout`、`startup_timeout=10` 与 `shutdown_timeout=5`，并暴露 `.url`、`.http_url`、`.bound_port`、`.pid`、`.is_running` 及 `await router.wait_closed()`。
<!-- /mc:block -->

<!-- mc:block id="pkg.py.client-codegen" -->
## 生成强类型客户端与 CLI 探测

可从 Python `module:Class` 或跨语言可移植契约 `.meshcall.json` 为**全部 5 种目标语言**（`python`、`typescript`、`go`、`swift`、`kotlin`）生成强类型客户端：

```bash
# 生成 Python 客户端包（添加 --single-file 可输出单个 .py 文件）
uv run meshcall generate my_app.service:Chat --language python --output generated/chat-py

# 从同一个服务生成跨语言客户端
uv run meshcall generate my_app.service:Chat --language typescript --output generated/chat-ts
uv run meshcall generate my_app.service:Chat --language go --output internal/chatclient
uv run meshcall generate my_app.service:Chat --language swift --output Sources/ChatClient
uv run meshcall generate my_app.service:Chat --language kotlin --output src/main/kotlin/chat
```

`meshcall` 同时导出契约读写与检查工具函数：`get_service_contract(Chat)`、`render_contract([...])`、`write_contract([...], "chat.meshcall.json")`、`load_contract("chat.meshcall.json")` 与 `lint_contract(contract)`。

### 通过生成客户端发起调用

```python
from meshcall import Mesh, Router
from meshcall_actor_v1_actor_client import ActorClient
from meshcall_chat_v1_chat_client import ChatClient


async def main() -> None:
    async with Mesh(Router("ws://127.0.0.1:8765")) as mesh:
        chat = ChatClient(mesh)  # 复用 Mesh 的单条连接
        reply = await chat.with_options(
            timeout=5.0,
            idempotency_key="send-s1-1",
            metadata={"x-caller-id": "cli"},
        ).send("s1", "hello")
        print(reply.text)

        # 定向服务在客户端构造期绑定实例 ID：
        actor = ActorClient(mesh, instance="a")
        status = await actor.status()
```

- 生成的方法只接收业务参数（客户端流方法最后附加入站 `AsyncIterable`）。
- 单次调用选项通过 `.with_options(timeout=..., idle_timeout=..., metadata=..., idempotency_key=..., instance=...)` 设置，返回共享同一连接的轻量视图。
- 对于 `@service(..., targeted=True)` 的定向服务，生成客户端在构造期绑定实例（`ActorClient(mesh, instance="a")`），无需在每次方法调用时传 `instance=`。

### 命令行在线探测与调用

```bash
uv run meshcall router inspect --router ws://127.0.0.1:8765
uv run meshcall call chat.v1.Chat.send '{"session_id": "s1", "text": "hello"}'
```
<!-- /mc:block -->

<!-- mc:block id="pkg.py.transports-failover" -->
## 传输协议与集群故障转移

无参 `Router()` 会读取 `MESHCALL_ROUTER_URL`（多个地址用逗号分隔），未设置时回退到 `ws://127.0.0.1:8765`。

| 传输协议 | 配置方式 | 服务端挂载 | 双向流 | 说明与边界 |
| --- | --- | --- | --- | --- |
| **WebSocket** | `Router("ws://...")`、`Router("wss://...")` 或 `Router(["ws://a:8765", "ws://b:8765"])` | 支持 | 支持 | 完整能力；支持集群 `meshcall.router.v1.Endpoints/list` 自动故障转移 |
| **Unix 域套接字** | `Router(unix_path="/tmp/mc.sock")` 或 `Router("unix:///tmp/mc.sock")` | 支持 | 支持 | Linux、macOS、FreeBSD；跨平台路径上限 `103` UTF-8 字节 |
| **Windows 命名管道** | `Router(pipe="meshcall")` 或 `Router("pipe://meshcall")` | 支持 | 支持 | Windows 本地传输（`\\.\pipe\NAME`） |
| **HTTP v1** | `Router("http://...")` 或 `Router("https://...")`（`httpx`） | 不支持（`ContractError`） | 不支持（`method_not_found`，`reason: "duplex_over_http"`） | 支持一元重试、服务端/客户端流与内置 `Router` 服务；**HTTP 传输当前不执行客户端 `interceptors`** |
| **Direct 直连模式** | `RpcServer(services=[...], driver=WebSocketDirectServerDriver(...))` + `ClientBase(WebSocketClientDriver(...))` | 支持（直接监听） | 支持 | 不经 `Router` 的点对点 WebSocket；服务端默认空闲超时 `idle_timeout=45.0`（`45s`） |

### 集群自动故障转移（`Endpoints/list`）

在 `ws://` 与 `wss://` 上，`Mesh` 客户端与已挂载服务端都会周期性向当前 `Router` 查询 `meshcall.router.v1.Endpoints/list`：

- `refresh_after_seconds` 仅做下限钳制 `>= 1s`（无上限；缺失时默认 `60s`）。
- `wss://` 对端**绝不降级**到发现列表中的 `ws://` 地址。
- 断线重连严格按以下顺序尝试：**发现的其他集群边缘节点优先 → 其他静态配置地址 → 当前失败端点垫底**。

线级规则见[协议规范 — 集群端点发现](../docs/zh-CN/protocol.md#集群端点发现)。
<!-- /mc:block -->

<!-- mc:block id="pkg.py.auth-tunnels-e2e" -->
## 鉴权、内置服务、隧道与端到端加密

### 静态凭据与动态凭据源（`CredentialSource`）

向 `Mesh(router, ...)` 传入 `token=`、`credentials=` 或 `tunnel=` 三者之一：

- **静态凭据**：`token="mk_..."`、`credentials=RouterCredentials.bearer("mk_...")` 或 `credentials=RouterCredentials.basic("admin", password)`。
- **动态凭据源（`CredentialSource`）**：向 `token=` 或 `tunnel=` 传入同步或异步可调用对象 `() -> str | Awaitable[str]`。运行时会在每次建立 WebSocket 连接、服务注册或发送 HTTP 请求前调用它，并在收到 `Router` 的 `401` 或 `4401` 拒绝后重新获取。
  - 若凭据源抛出普通异常或返回空字符串，本次尝试以可重试的 `UnavailableError`（`reason: "credential_source"`）失败。
  - 若凭据源返回与配置不匹配的凭据类型（例如 `token=` 凭据源返回了 `mtun_` 隧道凭据，或固定 `e2e_key` 时返回了明文 `mtun_` 凭据），运行时抛出不可重试的 `CredentialSourceError`。

### `Mesh` 内置 `Router` 客户端

每个 `Mesh` 都内置三个强类型 `Router` 子客户端：

- **`mesh.registry`**（`meshcall.router.v1.Registry`）：`await mesh.registry.list()`、`await mesh.registry.describe(service)`、`await mesh.registry.describe_instance(instance_id)`。
- **`mesh.auth`**（`meshcall.router.v1.AuthService`）：
  - `await mesh.auth.whoami()`
  - `await mesh.auth.issue_token(scopes, ttl_seconds=900, *, principal=None)` —— 使用 `RouterScope(service=..., methods=[...], register_service=..., instance_ids=...)` 限定权限范围。指定 `principal` 时，`Router` 会注入 `meshcall-token-principal`，服务端处理函数通过 `ctx.token_principal` 读取。
  - `await mesh.auth.renew_token(token_id, *, ttl_seconds=...)` —— 已过期、已吊销或未知的令牌会抛出 `InvalidArgumentError`（`reason: "token_expired"`）。
  - `await mesh.auth.list_tokens()`
  - `await mesh.auth.revoke_token(token_id)`
- **`mesh.tunnels`**（`meshcall.router.v1.TunnelService`）：
  - `await mesh.tunnels.open(instance=..., scopes=..., principal=..., ttl_seconds=3600, max_connections=..., e2e_key=..., intersect_scopes=False)`
  - `await mesh.tunnels.revoke(tunnel_id)`
  - `await mesh.tunnels.list(instance=None, principal=None)`

### 隧道与端到端加密（`meshcall[e2e]`）

端到端加密隧道需要安装 `meshcall[e2e]`（`cryptography>=44`）并使用 `ws://` / `wss://` `Router`。密钥与 PSK 均为 32 字节无填充 base64url 字符串，通过 `generate_e2e_key() -> E2EKeyPair`、`e2e_public_key(private_key)` 与 `generate_e2e_psk()` 生成。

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

# 1. 服务端实例持有静态 X25519 私钥，并在 mount(...) 中启用隧道与 E2E 策略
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

# 2. 签发方打开隧道并固定实例公钥
opened = await issuer_mesh.tunnels.open(
    instance="worker-1",
    scopes=["chat.v1.Chat"],
    principal="alice",
    e2e_key=server_keys.public_key,
)

# 3. 客户端连接：省略 e2e_identity 走 NK；不带 pairing 走 IK；
#    首次配对带 E2EPairing 走 IKpsk2，后续重连改走 IK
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

- **处理函数上下文**：经隧道到达的调用会填充 `ctx.tunnel`（`id`、`principal`、`scopes`、`sealed`）；加密封装调用同时填充 `ctx.e2e`（`E2EPeer`：`protocol`、`session`、`tunnel`、`peer_key`、`pairing_id`）。
- **生命周期与错误契约**：
  - 传入 `mtun_e2e.` 凭据却未传 `e2e_key=`，或在 HTTP `Router` 上传入 `e2e_key=`，都会在发送任何帧前抛出 `ValueError`。
  - 未知、已消耗或过期的 `pairing_id` 返回 `UnauthenticatedError`（`reason: "pairing_unknown"`），与 PSK 错误、密钥不匹配或客户端被拒（`reason: "e2e_handshake_failed"`）明确区分。
  - 若服务端丢失了 E2E 会话（例如实例重启），调用返回 `UnauthenticatedError`（`reason: "e2e_session_unknown"`）；Python 客户端会自动断链并重新握手一次。
  - 调用开启 `require_e2e_peer=True` 的服务但未通过客户端认证时，返回 `PermissionDeniedError`（`reason: "e2e_peer_required"`）。

完整线级规则见[协议规范 — 隧道](../docs/zh-CN/protocol.md#隧道)与[端到端加密](../docs/zh-CN/protocol.md#端到端加密)。
<!-- /mc:block -->

<!-- mc:block id="pkg.py.errors-policies" -->
## 错误层级、策略默认值、拦截器与 OpenTelemetry

### 错误层级

所有 RPC 错误继承自 `MeshCallError`，提供 `.code`、`.message`、`.retryable`、`.details`、`.source`（`"client"` | `"router"` | `"server"`）与 `.reason`。协议错误码定义在 `ErrorCode` 枚举中。

| 异常类 | `ErrorCode` / 基类 | 关键属性与说明 |
| --- | --- | --- |
| `InvalidArgumentError` | `invalid_argument` | `.violations: list[Violation]`（含 `path`、`code`、`message`，不回显输入值） |
| `MethodNotFoundError` | `method_not_found` | 服务/方法不存在，或 `reason: "duplex_over_http"` |
| `UnauthenticatedError` | `unauthenticated` | 鉴权失败、关闭码 `4401`、`pairing_unknown`、`e2e_handshake_failed`、`e2e_session_unknown` |
| `PermissionDeniedError` | `permission_denied` | ACL / 范围拒绝、关闭码 `1008`（`policy_violation`）、`tunnel_rejected`、`e2e_peer_required` |
| `DeadlineExceededError` | `deadline_exceeded` | 调用超时或流空闲超时（`reason: "idle"`） |
| `CallCancelledError` | `cancelled` | RPC 取消（**与 `asyncio.CancelledError` 严格区分**） |
| `UnavailableError` | `unavailable` | 断链、无可用实例、`credential_source`、`instance_offline`（通常 `retryable=True`） |
| `ResourceExhaustedError` | `resource_exhausted` | `overloaded`、`frame_too_large`、`flow_control_violation`、限流 |
| `ProtocolError` | `protocol_error` | 可归属到单次调用时设置 `.call_id`；非法帧或客户端响应契约校验失败 |
| `InternalError` | `internal` | 服务端未捕获异常，或服务端输出违反自身契约 |
| `CredentialSourceError` | `ValueError` | `CredentialSource` 返回了不匹配的凭据类型；**绝不重试** |
| `ContractError` | `MeshCallError`（`invalid_argument`） | 本地服务定义或严格模式违例，或在 HTTP / 隧道 `Mesh` 上挂载服务 |
| `DriverStateError` | `MeshCallError`（`internal`） | 本地驱动或进程生命周期状态非法（如 `LocalRouter` 未启动、`Mesh` 已在托管中） |

### `Mesh` 与策略默认值

| 参数 / 策略 | 默认值 | 说明 |
| --- | --- | --- |
| `ping_interval` / `ping_timeout` | `15.0`（`15s`）/ `10.0`（`10s`） | 传 `ping_interval=None` 可关闭心跳保活 |
| `ReconnectPolicy` | `enabled=True`、`initial_delay=0.1`（`100ms`）、`max_delay=30.0`（`30s`）、`multiplier=2.0`、`jitter=0.2`、`max_attempts=None` | 带抖动指数退避；`max_attempts=None` 表示持续重连 |
| `RetryPolicy` | `enabled=True`、`max_attempts=3`、`initial_delay=0.1`（`100ms`）、`max_delay=2.0`（`2s`）、`multiplier=2.0`、`jitter=0.2`、`retry_codes={"unavailable", "resource_exhausted"}` | 仅限一元调用，且须 `retryable=True` 并满足方法 `idempotent` 或携带 `idempotency_key` |
| `deadline_grace` | `None` → `max(1.0, timeout * 0.1)`（`max(1s, 10%)`） | 客户端超过 `timeout` 后等待对端返回 `deadline_exceeded` 的宽限时间 |
| `max_frame_size` | `64 MiB`（`67108864` 字节） | 同时为 `Router` 上限 |
| `drain_timeout` | `30.0`（`30s`） | 在 `mesh.serve(...)` / `mesh.run(...)` 上配置 |

### 拦截器与 `meshcall.otel`

客户端拦截器签名为 `(info, call_next)`，使用 **`.replace(...)`** 更新 `info.options`；服务端拦截器签名为 `(ctx, request, call_next)`，其中 `call_next` 为**零参可调用对象（`await call_next()`）**，通过 **`mesh.mount(..., interceptors=[...])`** 挂载：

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

- `meshcall.otel`（需安装 `meshcall[otel]`）为每次调用生成 `CLIENT` / `SERVER` span（`service/method`）与 `meshcall.calls` / `meshcall.call.duration` 指标，并通过调用元数据跨语言传递 W3C trace context（TypeScript 对应 `meshcall/otel`）。未配置 OpenTelemetry SDK 时两者为空操作。
- **跨运行时差异（可选非空字段接收 `null`）**：Python Pydantic 校验会**拒绝**向可选非空字段（如 `limit: int = 20`）传入 `null`，而 TypeScript 服务端会自动将 `.optional()` / `.default(...)` 输入中的 `null` 视同未传。若调用方可能显式发送 `null`，请在 Python 模型中声明 `int | None = None`。
<!-- /mc:block -->

<!-- mc:block id="pkg.py.verify-links" -->
## 验证

在 `meshcall-py/` 目录下运行：

```bash
uv run ruff check src tests
uv run pyright
uv run pytest -q
```

## 相关文档

- [仓库总览与快速上手](../README.zh-CN.md)
- [使用指南与场景速查手册](../docs/zh-CN/guide.md)
- [协议规范](../docs/zh-CN/protocol.md)
- [运行时架构](../docs/zh-CN/architecture.md)
- [Router 运维、鉴权与 CLI](../docs/zh-CN/router.md)
<!-- /mc:block -->
