<!-- mc:block id="readme.hero" -->
<p align="center">
  <img src="docs/assets/wordmark.svg" alt="MeshCall — Typed Streaming RPC" width="300">
</p>

<p align="center">
  <a href="README.md">English</a> | <strong>简体中文</strong>
</p>

# MeshCall

**代码即契约的跨语言流式 RPC 框架，配套独立 Go `Router` 与端到端加密隧道。**

MeshCall 通过单一逻辑协议（`meshcall/1`）连接 **Python**、**TypeScript**（Node.js 与浏览器/边缘运行时）、**Go**、**Swift**（iOS / macOS）与 **JVM**（Kotlin、Java、Android）的服务与客户端，无需 `.proto` 编译链或手写 WebSocket 胶水代码：

- **代码即类型化契约**：直接用方法参数声明输入、用类型化模型声明输出；一条命令生成 Python、TypeScript、Go、Swift 或 Kotlin 客户端，兼顾静态类型检查与运行期双向 Schema 校验。
- **四种调用形态与背压流控**：支持 `unary`、`server_stream`、`client_stream` 与 `duplex`（仅 WebSocket），由按调用的条目信用额度（Credit）驱动流控（服务端 `yield`，客户端 `async for`）。
- **`Router` 优先路由与集群高可用**：各节点统一接入 `meshcall-router`，获得负载均衡、定向实例路由、实例熔断，以及基于 etcd 的多节点集群与 `meshcall.router.v1.Endpoints/list` 自动故障转移。
- **细粒度鉴权、隧道与端到端加密**：支持短期临时范围令牌、需实例显式同意的单实例 `mtun_` 隧道，以及基于 Noise（`NK`、`IK` 与 `IKpsk2` 配对）的端到端加密封装调用，`Router` 无法读取业务载荷。
- **HTTP v1 网关与完整浏览器运行时**：同一 `Router` 端口直接提供普通 HTTP 调用（`/v1/call/...`、`/v1/openapi.json`），浏览器与边缘运行时可通过 `meshcall/web` 同时使用 `https://` HTTP 调用以及 `wss://` WebSocket 客户端与浏览器端托管服务（`WebMeshCallServer`）。
- **对人类与 AI 同样自描述**：在线服务会将契约上报至 `meshcall.router.v1.Registry`；在项目根目录执行一次 `meshcall init`，AI 编程助手即可在终端查看接口定义并发起实时调试调用。
<!-- /mc:block -->

<!-- mc:block id="readme.runtime-matrix" -->
## 7 运行时能力矩阵

| 运行时 | 最低版本 | 角色 | 传输协议 | 隧道与 E2E | 集群 `meshcall.router.v1.Endpoints/list` 故障转移 | 代码生成目标 |
| --- | --- | --- | --- | --- | --- | --- |
| Python（`meshcall-py`） | Python `>=3.11` | Client + Server + `LocalRouter` | `ws(s)`、`http(s)`、`unix`、`pipe`、Direct | 支持（`meshcall[e2e]`） | Client + Server | `--language python` |
| TypeScript Node（`meshcall`） | Node `>=20` | Client + Server + `LocalRouter` | `ws(s)`、`http(s)`、`unix`、`pipe`、Direct | 支持（内置） | Client + Server | `--language typescript` |
| TypeScript Web（`meshcall/web`） | 现代浏览器 / Edge（`WebSocket` + `fetch`） | Client + Server（`WebMeshCallServer`） | `ws(s)`（Client + Server）、`http(s)`（Client） | 支持（仅 `ws(s)`） | 仅服务端支持（`WebMeshCallServer`；`WebSocketTransport` 客户端不自动故障转移） | `--language typescript` |
| Go（`meshcall-go`） | Go `1.26+`（`1.26.0`） | Client + Server + `LocalRouter` | `ws(s)`、`http(s)`、`unix`、`pipe`、Direct | 支持（内置） | Client + Server | `--language go` |
| Swift（`meshcall-swift`） | Swift `6.0`（iOS `16+` / macOS `13+`） | 纯客户端 | `ws(s)` | 支持（CryptoKit） | Client | `--language swift` |
| JVM（`meshcall-jvm`） | JVM `11` / Kotlin `2.1+` / Android `minSdk 24` | 纯客户端（Kotlin + Java `*Async`） | `ws(s)`（出站帧上限 `16 MiB`） | 支持（BouncyCastle X25519） | Client | `--language kotlin` |
| ArkTS（`meshcall-arkts`） | HarmonyOS `5.0.0(12)`+（Stage ArkTS） | 纯客户端 | `ws(s)`（`@kit.NetworkKit`） | 支持（`@kit.CryptoArchitectureKit`） | Client | `--language arkts` |

完整能力对比与跨运行时差异（含 `CredentialSource`、拦截器作用范围、OpenTelemetry 集成包、`meta()` 键名大小写、可选字段 `null` 语义及默认排空超时）见 [运行时架构设计 — 7 运行时能力矩阵](docs/zh-CN/architecture.md#7-运行时能力矩阵)。
<!-- /mc:block -->

<!-- mc:block id="readme.install-ai" -->
## 安装

```bash
# Python（>=3.11）；如需 Noise E2E 隧道可加 [e2e]，如需 OpenTelemetry 可加 [otel]
uv add meshcall
# 或：pip install meshcall

# TypeScript / Node.js（>=20）与浏览器/边缘运行时（meshcall/web）
yarn add meshcall
# 或：npm install meshcall

# Go（1.26+）
go get github.com/t4wefan/meshcall/meshcall-go
```

```swift
// Swift 6.0（iOS 16+ / macOS 13+）— Package.swift
dependencies: [.package(name: "MeshCall", path: "../meshcall/meshcall-swift")]
targets: [.target(name: "App", dependencies: [.product(name: "MeshCall", package: "MeshCall")])]
```

```kotlin
// JVM 11 / Kotlin 2.1+ / Android minSdk 24 — Gradle（发布至 Maven Central 前以 included build 方式引入）
// settings.gradle.kts
includeBuild("path/to/meshcall/meshcall-jvm")
// build.gradle.kts
plugins { kotlin("plugin.serialization") }
dependencies { implementation("io.github.t4wefan:meshcall:0.5.1") }
```

```json5
// HarmonyOS 5.0.0(12)+（ArkTS Stage HAR）— oh-package.json5
{
  "dependencies": {
    "meshcall": "file:../meshcall/meshcall-arkts/meshcall"
  }
}
```

Python 与 TypeScript 安装包均内置对应平台的 `meshcall-router` 与 `meshcall` CLI 二进制，`LocalRouter` 与命令行工具开箱即用，无需额外下载。

### 配置 AI 编程助手（`meshcall init`）

在项目根目录执行一次 `meshcall init`：

```bash
uv run meshcall init      # 或：npx meshcall init / meshcall init
```

该命令会写入 `.agents/skills/meshcall/SKILL.md` 并更新 `AGENTS.md`，使 AI 编程助手掌握严格模式服务编写、客户端生成、`Router` 与 `Mesh` 组装，以及如何通过 `meshcall router inspect` 和 `meshcall call` 探索与调试在线服务。传入 `--agent claude|cursor|copilot|windsurf|all` 可生成对应工具的规则文件。
<!-- /mc:block -->

<!-- mc:block id="readme.quickstart" -->
## 快速开始

下面用 Python 走完 4 个步骤：从定义契约到通过生成的类型化客户端完成调用。

### 1. 定义服务与方法

保存为 `service.py`。返回 Pydantic 模型并补充文档字符串，即可直接通过严格模式（`MESHCALL_STRICT=1`）检查：

```python
from pydantic import BaseModel
from meshcall import query, service


class Reply(BaseModel):
    message: str


@service("demo.v1.Greeter")
class Greeter:
    """问候服务。"""

    @query
    async def greet(self, name: str) -> Reply:
        """向指定名字返回问候语。"""
        return Reply(message=f"hello, {name}")
```

- `@service("demo.v1.Greeter")` 注册带版本号的服务名，作为路由与代码生成的基本单元。
- `@query` 声明只读且幂等的一元方法（`@mutates` 声明状态变更调用，`@stream` 声明服务端流）。
- 参数（`name: str`）与返回模型（`Reply`）共同构成服务契约，两端在运行期自动校验。

### 2. 生成类型化客户端

从 `Greeter` 生成单文件 Python 客户端：

```bash
uv run meshcall generate service:Greeter --single-file --output greeter_client.py
```

### 3. 启动 `LocalRouter` 并用 `Mesh` 提供服务

`LocalRouter(port=0)` 在随机空闲端口拉起托管的本地 `meshcall-router` 子进程。`Mesh(local_router)` 负责接入，`mesh.mount(Greeter())` 挂载服务，`async with server_mesh.serve():` 启动监听并在退出时排空在途调用。

### 4. 通过生成的客户端发起调用

将步骤 3 与步骤 4 保存为 `app.py` 并运行 `uv run python app.py`：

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

            # 单次调用选项不进入业务方法签名：
            again = await client.with_options(timeout=5.0).greet("Bob")
            print(again.message)  # hello, Bob


if __name__ == "__main__":
    asyncio.run(main())
```

如需在默认端口（`ws://127.0.0.1:8765`，可通过 `MESHCALL_ROUTER_URL` 覆盖）常驻运行服务端，调用 `Mesh(LocalRouter(port=8765)).mount(Greeter()).run()`（或改用 `Router()` 连接独立部署的 `meshcall-router`）。多个生成客户端可共享同一个 `Mesh`，同时还可直接使用 `mesh.registry`、`mesh.auth` 与 `mesh.tunnels`。
<!-- /mc:block -->

<!-- mc:block id="readme.streaming-crosslang" -->
## 流式通信与跨语言调用

### 服务端流（`@stream`）

将 `return` 替换为 `yield` 即可按条目流式返回，并自动启用基于条目信用额度的背压流控。客户端流将 `AsyncIterator` 作为 `@mutates` 方法的最后一个参数，在生成客户端中同样保持 1:1 业务签名。

在 `service.py` 中添加 `countdown`：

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
    """问候与倒计时服务。"""

    @query
    async def greet(self, name: str) -> Reply:
        """向指定名字返回问候语。"""
        return Reply(message=f"hello, {name}")

    @stream
    async def countdown(self, start: int) -> AsyncIterator[Tick]:
        """从 start 倒数至 1。"""
        for n in range(start, 0, -1):
            yield Tick(step=n)
```

重新生成 `greeter_client.py` 后，即可用 `async for` 消费流：

```python
async for tick in client.countdown(3):
    print(tick.step)  # 3, 2, 1
```

### 从 TypeScript 调用 Python 服务

直接从 `service:Greeter`（或任意跨语言可移植契约 `.meshcall.json`）生成类型化 TypeScript 客户端包：

```bash
uv run meshcall generate service:Greeter --language typescript --output ./greeter-ts
yarn --cwd ./greeter-ts install && yarn --cwd ./greeter-ts build
yarn add file:./greeter-ts
```

保持 Python 服务监听在 `ws://127.0.0.1:8765`，在 TypeScript 中调用：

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

单次调用选项通过 `client.withOptions({ timeoutMs: 5000, metadata: { tenant: "t1" } })` 传入。在不支持 `await using` 的 Node `<24` 环境中，请在 `finally` 块中调用 `await mesh.close()`。

### Go、Swift 与 JVM（Kotlin / Java / Android）

- **Go**（[`meshcall-go`](meshcall-go/README.zh-CN.md)）：包含客户端、服务端与 `LocalRouter` 的完整运行时。使用 `--language go --output internal/greeterclient` 生成 Go 客户端，使用 `meshcall.WriteContract` 导出 Go 服务契约。
- **Swift**（[`meshcall-swift`](meshcall-swift/README.zh-CN.md)）：面向 iOS `16+` / macOS `13+` 的纯客户端运行时，提供 `Codable` 模型、`async` 流、`TunnelGrant` 与 Noise E2E。使用 `--language swift --output Sources/App/Generated` 生成客户端。
- **Kotlin、Java 与 Android**（[`meshcall-jvm`](meshcall-jvm/README.zh-CN.md)）：面向 JVM `11` / Android `minSdk 24` 的纯客户端运行时，提供 Kotlin 协程/`Flow` 与 Java `CompletableFuture`（`*Async`）接口。使用 `--language kotlin --package-name com.example.greeter --output app/src/main/kotlin/greeter` 生成客户端。
- **HarmonyOS（ArkTS）**（[`meshcall-arkts`](meshcall-arkts/README.zh-CN.md)）：面向 HarmonyOS `5.0.0(12)`+ 的 Stage HAR 纯客户端运行时，基于原生 `@kit.CryptoArchitectureKit` 与 `@kit.NetworkKit`，支持动态 `CredentialSource` 与严格 ArkTS 强类型模型。使用 `--language arkts --output entry/src/main/ets/generated` 生成客户端。
<!-- /mc:block -->

<!-- mc:block id="readme.cli-http-web" -->
## 终端 CLI、普通 HTTP 与 `meshcall/web`

### 在终端中探查与调用在线服务

每个服务注册时都会向 `Router` 上报契约，你可以直接在终端查看在线接口并发起调用（默认连接 `ws://127.0.0.1:8765`）：

```bash
# 查看已注册服务、在线实例、在途并发数与方法签名
uv run meshcall router inspect

# 直接用 JSON 调用一元方法或流式方法
uv run meshcall call demo.v1.Greeter.greet '{"name": "Alice"}'
uv run meshcall call demo.v1.Greeter.countdown '{"start": 3}'
```

若传入的字段名或类型有误，`meshcall call` 会对照在线契约输出精确到字段路径的修复提示。

### 普通 HTTP v1 与 OpenAPI 3.1

`Router` 在与 WebSocket 相同的端口上提供 HTTP 调用入口：

```bash
# 一元调用：JSON 请求，JSON 响应
curl http://127.0.0.1:8765/v1/call/demo.v1.Greeter/greet -d '{"name": "Alice"}'

# 服务端流：逐行 NDJSON {"item": ...}，以 {"end": ...} 结束
curl -N http://127.0.0.1:8765/v1/call/demo.v1.Greeter/countdown -d '{"start": 3}'

# 在线注册表 JSON 与 OpenAPI 3.1 文档
curl http://127.0.0.1:8765/v1/services
curl http://127.0.0.1:8765/v1/openapi.json
```

给 `Router` 传入 `http://` 或 `https://` 地址即可让 Python、TypeScript 与 Go 客户端自动切换至 HTTP v1 传输，生成客户端代码无需改动。HTTP 完整支持一元调用、服务端流与 NDJSON 客户端流；`duplex` 双向流仅支持 WebSocket（`duplex_over_http`）。浏览器跨域访问需在 `Router` 启动时配置 `--http-cors-origin`。详见 [协议规范 — HTTP 调用](docs/zh-CN/protocol.md#http-调用)。

### 浏览器与边缘运行时（`meshcall/web`）

`meshcall/web` 不依赖任何 Node.js 内置模块，并根据 `Router` URL 协议头自动选择传输层：

- **`wss://` / `ws://`（WebSocket 客户端 + 浏览器服务端）**：支持全部 4 种调用形态（含 `duplex`）、`mtun_` 隧道、Noise E2E（`e2eKey` / `e2eIdentity`），以及通过 `mesh.mount(...)` 与 `await mesh.startServing()` 在浏览器或 Worker 中直接托管 `@service` 实例（`WebMeshCallServer`）。凭据通过 `hello` 帧发送，不会出现在 URL 中。
- **`https://` / `http://`（HTTP `fetch` 客户端）**：基于无状态 `fetch` 发起一元调用、服务端流与客户端流，并支持 `mesh.registry`、`mesh.auth` 与 `mesh.tunnels`（不支持 `duplex`、E2E 与托管服务）。

```typescript
import { Mesh, Router } from "meshcall/web";
import { GreeterClient } from "meshcall-demo-v1-greeter-client";

// 浏览器/边缘运行时 WebSocket：全 4 种调用形态、隧道、E2E 以及浏览器端托管服务
const wsMesh = await Mesh.connect(new Router("wss://router.example"), { token: "mk_…" });
const greeter = new GreeterClient(wsMesh);
// 在浏览器端托管服务：wsMesh.mount(new MyService()); await wsMesh.startServing();

// 或基于 fetch 的 HTTP 客户端（支持一元、服务端流、客户端流；跨域需配置 --http-cors-origin）
const httpMesh = new Mesh(new Router("https://router.example"), { token: "mk_…" });
```

账号密码凭据（`credentials`）仅限服务端使用：`meshcall/web` 只接受 `{ token }` 或 `{ tunnel }`（以及动态 `CredentialSource` 函数）。详见 [TypeScript SDK 指南](meshcall-ts/README.zh-CN.md) 与 [运行时架构设计 — 7 运行时能力矩阵](docs/zh-CN/architecture.md#7-运行时能力矩阵)。
<!-- /mc:block -->

<!-- mc:block id="readme.production-index" -->
## 生产级能力导航

每项能力在 `docs/` 中均维护唯一事实源规范：

- **依赖注入与 `meta()`**：按调用解析服务端依赖（`yield` 提供者在调用结束时自动提交或回滚），并注入调用元数据而不污染公开契约——见 [运行时架构 — 依赖注入与请求绑定](docs/zh-CN/architecture.md#依赖注入与请求绑定) 与 [实战指南 — 依赖注入与 `meta()`](docs/zh-CN/guide.md#依赖注入di与-meta)。
- **负载均衡与定向服务**：支持 `round_robin`、`least_inflight`、`random`、`sticky`（最高随机权重哈希 Rendezvous / HRW）与 `disabled`，或将有状态服务声明为 `targeted` 使生成客户端在构造期绑定 `instance`——见 [Router — 负载均衡与定向调用](docs/zh-CN/router.md#负载均衡与定向调用) 与 [协议规范 — 定向调用与实例绑定注册](docs/zh-CN/protocol.md#定向调用与实例绑定注册)。
- **超时、重试、幂等去重与优雅排空**：三层相对截止时间、流空闲超时 `idle_timeout_ms`、一元调用 `RetryPolicy` 与 `Router` 5 元组去重、按实例熔断器及零丢包 `server.drain`——见 [协议规范 — 超时控制](docs/zh-CN/protocol.md#超时控制)、[幂等键与重试策略](docs/zh-CN/protocol.md#幂等键与重试策略) 与 [Router — 容错机制、上限与故障边界](docs/zh-CN/router.md#容错机制上限与故障边界)。
- **鉴权、临时范围令牌、隧道与 Noise E2E**：JSON ACL（`users`、`api_keys`）、带 `principal` 的可续期临时范围令牌、动态 `CredentialSource`、需实例同意的单实例 `mtun_` 隧道，以及 Noise `NK` / `IK` / `IKpsk2` 加密封装帧——见 [Router — 账号、API Key 与 ACL 权限配置](docs/zh-CN/router.md#账号api-key-与-acl-权限配置)、[协议规范 — 隧道](docs/zh-CN/protocol.md#隧道) 与 [协议规范 — 端到端加密](docs/zh-CN/protocol.md#端到端加密)。
- **多 `Router` etcd 集群与故障转移**：基于 etcd 运行双活/多活 `Router` 集群，提供 `/cluster/v1/link` 跨节点转发、隔离驱逐（`4503` / `instance_id_held`）、带租约的隧道固定标记、确定性 Leader GC，以及基于 `meshcall.router.v1.Endpoints/list` 的客户端与服务端自动故障转移——见 [Router — Router 集群高可用](docs/zh-CN/router.md#router-集群高可用) 与 [协议规范 — 集群端点发现](docs/zh-CN/protocol.md#集群端点发现)。
- **拦截器与 OpenTelemetry**：使用洋葱模型拦截器包裹客户端与服务端调用，跨语言传播 W3C trace context（Python `meshcall[otel]`、TypeScript `meshcall/otel`），并采集 `Router` 的 Prometheus 指标——见 [运行时架构 — 拦截器与可观测性](docs/zh-CN/architecture.md#拦截器与可观测性) 与 [Router — Prometheus 指标](docs/zh-CN/router.md#prometheus-指标)。
<!-- /mc:block -->

<!-- mc:block id="readme.examples-docs" -->
## 运行仓库示例

克隆本仓库后，可直接运行 `demo/` 与 `best-practice/` 下的独立示例项目：

```bash
git clone https://github.com/t4wefan/meshcall.git
cd meshcall

uv run --project demo/quickstart demo   # 最小服务、LocalRouter 与类型化客户端
uv run --project demo/showcase demo     # @query / @mutates / @stream、元数据、注册表
uv run --project demo/router demo       # 独立 Router 进程与注册表
uv run --project demo/py2ts demo        # Python 服务 -> TypeScript 客户端
uv run --project demo/ts2py demo        # TypeScript 服务 -> Python 客户端
(cd demo/ts2swift && swift run)         # TypeScript 服务 -> Swift 客户端（macOS）
uv run --project best-practice demo     # 依赖注入、TypeScript CLI 与 Go 客户端
```

## 文档导航

| 文档 | 内容范围 | English |
| --- | --- | --- |
| **[快速上手与实战指南](docs/zh-CN/guide.md)** | 流式调用、依赖注入、负载均衡、重试、鉴权、隧道与 E2E 的任务式配方 | [User Guide & Cookbook](docs/guide.md) |
| **[协议规范（`meshcall/1`）](docs/zh-CN/protocol.md)** | 帧结构、错误码、关闭码、超时、E2E、HTTP v1 与集群链路的权威 SSOT | [Protocol Specification (`meshcall/1`)](docs/protocol.md) |
| **[Router 架构与运维参考](docs/zh-CN/router.md)** | 全部 42 项 Router 标志、7 个 CLI 子命令、etcd 集群 HA、ACL 与指标的权威 SSOT | [Router Architecture & Operations](docs/router.md) |
| **[运行时架构设计](docs/zh-CN/architecture.md)** | 四层 API、6 运行时能力矩阵、依赖注入、执行模型、契约告警与一致性套件 | [Runtime Architecture](docs/architecture.md) |
| **[新增纯客户端运行时](docs/zh-CN/client-runtimes.md)** | 纯客户端运行时契约、代码生成目标与全部 42 项客户端一致性场景 | [Adding a Client Runtime](docs/client-runtimes.md) |
| **[Router 与 CLI 指南](meshcall-router/README.zh-CN.md)** | 安装与运维独立的 `meshcall-router` 二进制与 `meshcall` CLI | [Router & CLI Package](meshcall-router/README.md) |
| **[Python SDK 指南](meshcall-py/README.zh-CN.md)** | Python 运行时安装、导出 API、选项默认值与错误类型 | [Python SDK](meshcall-py/README.md) |
| **[TypeScript SDK 指南](meshcall-ts/README.zh-CN.md)** | Node.js（`meshcall`）与浏览器/边缘运行时（`meshcall/web`）API | [TypeScript SDK](meshcall-ts/README.md) |
| **[Go SDK 指南](meshcall-go/README.zh-CN.md)** | Go 服务端、客户端、依赖注入与契约导出 | [Go SDK](meshcall-go/README.md) |
| **[Swift SDK 指南](meshcall-swift/README.zh-CN.md)** | iOS 与 macOS 客户端运行时与 Swift 代码生成 | [Swift SDK](meshcall-swift/README.md) |
| **[JVM SDK 指南](meshcall-jvm/README.zh-CN.md)** | Kotlin、Java 与 Android 客户端运行时与 Kotlin 代码生成 | [JVM SDK](meshcall-jvm/README.md) |
| **[HarmonyOS ArkTS SDK 指南](meshcall-arkts/README.zh-CN.md)** | HarmonyOS Stage ArkTS 客户端运行时与 ArkTS 代码生成 | [HarmonyOS ArkTS SDK](meshcall-arkts/README.md) |
| **[贡献指南](CONTRIBUTING.zh-CN.md)** | 本地验证、协议优先流程、一致性测试、文档块校对与发布清单 | [Contributing](CONTRIBUTING.md) |

## 设计哲学

**Focus on your procedure.**
<!-- /mc:block -->
