<!-- mc:block id="guide.four-layer-toc" -->
# MeshCall 开发者指南与实战手册

[English](../guide.md) | **简体中文**

本指南同时面向**人类工程师**与 **AI 编程助手**。每一节先说明某项 MeshCall 能力的**适用场景与收益**，指出关键默认值与跨运行时差异，再提供可直接复制运行的 **Python**、**TypeScript** 与 **Go**（`meshcall-go`）代码范例，并附带纯客户端运行时 **Swift**（`meshcall-swift`）与 **JVM**（`meshcall-jvm`）的 SDK 入口。

MeshCall 在全栈运行时中围绕清晰的**四层 API（4-Layer API）**组织：

| 层级 | 职责 | Python | TypeScript | Go |
| --- | --- | --- | --- | --- |
| **第 1 层：服务与契约（Service & Contract）** | 纯业务逻辑、Schema 与依赖注入（`@service`、`@query`、`@mutates`、`@stream`、`@dependency`、`meta`） | `@service`、`@query`、`@mutates`、`@stream` | `@service`、`@query`、`@mutates`、`@stream` | `meshcall.ServiceMeta` + 文档注释 / `WithMethodOptions`（或 `NewService` + `Handle*`） |
| **第 2 层：Router（`Router` / `LocalRouter`）** | 远端路由端点（`Router`），或显式管理的本地 `meshcall-router` 子进程（`LocalRouter`） | `Router(url=…)`、`LocalRouter(port=…)` | `new Router(…)`、`LocalRouter.start(…)` | `NewRouter(…)`、`StartLocalRouter(ctx, …)` |
| **第 3 层：Mesh（`Mesh`）** | 多路复用连接、服务挂载（`mount`）、生命周期（`run`、`serve`、`drain`）以及内置 `.registry` / `.auth` / `.tunnels` | `Mesh(router)`、`mesh.mount(svc)`、`mesh.run()`、`mesh.serve()` | `new Mesh(router)`、`mesh.mount(svc)`、`mesh.serve()`、`mesh.startServing()` | `NewMesh(router)`、`mesh.Mount(svc)`、`mesh.Run()`、`mesh.Serve(ctx)`、`mesh.StartServing(ctx)` |
| **第 4 层：生成客户端（`<Service>Client`）** | 绑定到 `Mesh` 的强类型 RPC 客户端，通过 `with_options` 设置单次调用控制选项 | `MyClient(mesh)`、`client.with_options(…)` | `new MyClient(mesh)`、`client.withOptions(…)` | `NewMyClient(mesh)`、`client.WithOptions(…)` |

---

## 目录

1. [Router 优先架构与四层运行时](#1-router-优先架构与四层运行时)
   - [第 2 层与第 3 层：`Router`、`LocalRouter` 与 `Mesh`](#第-2-层与第-3-层routerlocalrouter-与-mesh)
   - [挂载与启动服务：`mesh.mount`、`mesh.run` 与 `mesh.serve`](#挂载与启动服务meshmountmeshrun-与-meshserve)
   - [Python 执行循环：默认内联 vs. `isolate_handlers=True`](#python-执行循环默认内联-vs-isolatehandlerstrue)
   - [本地传输：Unix 套接字与命名管道](#本地传输unix-套接字与命名管道)
2. [服务契约、严格模式（`MESHCALL_STRICT=1`）与依赖注入](#2-服务契约严格模式meshcallstrict1与依赖注入)
   - [方法声明：`@query`、`@mutates`、`@stream`](#方法声明querymutatesstream)
   - [可选字段 vs. 可空字段的线级语义](#可选字段-vs-可空字段的线级语义)
   - [依赖注入（DI）与 `meta()`](#依赖注入di与-meta)
3. [调用形态：一元调用、服务端流、客户端流与双向流](#3-调用形态一元调用服务端流客户端流与双向流)
   - [Python 服务端与客户端](#python-服务端与客户端)
   - [TypeScript 服务端与客户端](#typescript-服务端与客户端)
   - [Go 服务端与客户端](#go-服务端与客户端)
   - [双向流调用（`duplex`）：受限的最后手段](#双向流调用duplex受限的最后手段)
4. [生成与使用跨语言强类型客户端](#4-生成与使用跨语言强类型客户端)
   - [单次调用选项 `with_options`](#单次调用选项-withoptions)
   - [从浏览器、边缘运行时或 `curl` 调用与提供服务（`meshcall/web`）](#从浏览器边缘运行时或-curl-调用与提供服务meshcallweb)
5. [使用 CLI 探测、调用与管理在线服务](#5-使用-cli-探测调用与管理在线服务)
6. [无状态负载均衡 vs. 有状态定向实例](#6-无状态负载均衡-vs-有状态定向实例)
   - [无状态负载均衡策略](#无状态负载均衡策略)
   - [有状态定向服务（`targeted=True`）](#有状态定向服务targetedtrue)
7. [生产环境可靠性：截止时间、重试、高可用与优雅排空](#7-生产环境可靠性截止时间重试高可用与优雅排空)
   - [三层相对截止时间](#三层相对截止时间)
   - [自动重试（`RetryPolicy`）与幂等键](#自动重试retrypolicy与幂等键)
   - [并发背压（`max_inflight`）与熔断器](#并发背压maxinflight与熔断器)
   - [多 Router 高可用与集群边缘故障转移](#多-router-高可用与集群边缘故障转移)
   - [零中断滚动重启（`drain`）](#零中断滚动重启drain)
   - [Router 停机、容量上限与指标](#router-停机容量上限与指标)
8. [鉴权、临时范围令牌、凭据源、隧道与端到端加密](#8-鉴权临时范围令牌凭据源隧道与端到端加密)
   - [账号、API Key 与 `router-auth.json`](#账号api-key-与-router-authjson)
   - [临时范围令牌与 `principal`](#临时范围令牌与-principal)
   - [动态凭据源（`CredentialSource`）](#动态凭据源credentialsource)
   - [普通隧道：一个实例只给一个调用方](#普通隧道一个实例只给一个调用方)
   - [端到端加密隧道与客户端认证 / 配对](#端到端加密隧道与客户端认证--配对)
9. [拦截器、OpenTelemetry 与结构化错误](#9-拦截器opentelemetry-与结构化错误)
   - [客户端与服务端拦截器](#客户端与服务端拦截器)
   - [OpenTelemetry 链路追踪](#opentelemetry-链路追踪)
   - [捕获类型化错误](#捕获类型化错误)
10. [AI 编程助手集成（`meshcall init`）](#10-ai-编程助手集成meshcall-init)
<!-- /mc:block -->

<!-- mc:block id="guide.mesh-lifecycle" -->
---

## 1. Router 优先架构与四层运行时

无论是在单机开发还是在集群生产环境部署，都推荐始终通过 Go `Router`（`meshcall-router` 或 `LocalRouter`）运行 MeshCall。预编译的 Router 二进制已随 Python 与 TypeScript SDK 一同打包，本地启动无需额外安装。

默认经过 `meshcall-router` 的三个核心原因：

1. **每个节点同时是服务端与客户端**：任何 Python、TypeScript 或 Go 进程只需向单一路由入口（`ws://127.0.0.1:8765`）发起出站连接，挂载自身的 `@service` 实例，即可在同一 `Mesh` 上调用其他服务，无需为每个服务分配入站端口。
2. **开箱即用的 CLI 与 AI 可观测性**：`meshcall router inspect` 与 `meshcall call` 随时可以发现全网契约并直接调用在线服务。
3. **无感水平扩展与容错**：拉起第二个实例即可自动获得负载均衡、相对截止时间、熔断保护与滚动排空，无需修改业务代码。

### 第 2 层与第 3 层：`Router`、`LocalRouter` 与 `Mesh`

MeshCall 将**路由平面所在位置**（第 2 层）与**你的连接和运行时平面**（第 3 层）明确解耦：

- **`Router`（第 2 层）**：纯端点描述符（`Router("ws://127.0.0.1:8765")` 或回退读取 `MESHCALL_ROUTER_URL`）。不执行网络 I/O，也绝不会隐式拉起子进程。
- **`LocalRouter`（第 2 层）**：显式拉起并持有一个本地 `meshcall-router` 子进程（例如 `port=0` 绑定临时端口，适合测试或单机演示）。
- **`Mesh`（第 3 层）**：持有你的多路复用连接、凭据、重试/重连策略与客户端拦截器，并提供对内置服务的强类型访问：`mesh.registry`（`list`、`describe`）、`mesh.auth`（`whoami`、`issue_token`、`renew_token`、`revoke_token`、`list_tokens`）与 `mesh.tunnels`（`open`、`revoke`、`list`）——Go 中为 `mesh.Registry()`、`mesh.Auth()`、`mesh.Tunnels()`。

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

### 挂载与启动服务：`mesh.mount`、`mesh.run` 与 `mesh.serve`

使用 `mesh.mount(...)` 挂载一个或多个服务，然后按需选择阻塞式生产入口（`run`）或后台异步启动（`serve` / `startServing`）：

- **选项归属**：在 Python 中，`instance_id`、`max_inflight`、`strict`、`interceptors` 以及隧道/E2E 钩子均属于 **`mesh.mount(...)`**（切勿传给 `Mesh(...)` 或 `mesh.serve(...)`，否则会报 `TypeError`）。`mesh.serve()` / `mesh.run()` 接收生命周期选项（`drain_timeout`、`access_log`、`log_level`、`isolate_handlers`）。
- **Go `Mount` 返回值**：`mesh.Mount(...)` 返回 `*Mesh` 以便链式调用（遇到非法参数时 panic），**不返回 `error`**。
- **阻塞 vs. 后台运行**：`mesh.run()`（TS `await mesh.serve()`，Go `mesh.Run()`）会阻塞直到收到 `SIGINT` / `SIGTERM` 并自动排空；Python `async with mesh.serve()`（TS `await mesh.startServing()`，Go `mesh.StartServing(ctx)`）在后台运行，适合测试与多服务进程。

```python
from meshcall import LocalRouter, Mesh, Router
from my_app.service import MyService

# 生产阻塞式入口（收到 SIGINT / SIGTERM 时自动排空）
if __name__ == "__main__":
    mesh = Mesh(Router())
    mesh.mount(MyService(), instance_id="worker-py-1", max_inflight=64)
    mesh.run()
```

```python
# 测试或单机脚本中内嵌 LocalRouter
async with LocalRouter(port=0) as router:
    mesh = Mesh(router)
    mesh.mount(MyService(), instance_id="worker-py-test")
    async with mesh.serve() as server:
        print(router.url)  # ws://127.0.0.1:<绑定端口>
        ...
# 退出上下文时自动排空进行中的调用并停止 LocalRouter
```

```typescript
import { LocalRouter, Mesh, Router } from "meshcall";

// 生产阻塞式入口
const mesh = new Mesh(new Router());
mesh.mount(new MyService(), { instanceId: "worker-ts-1", maxInflight: 64 });
await mesh.serve();

// 配合内嵌 LocalRouter 的非阻塞用法（`await using` 需 Node 24+；
// Node 20–22 请在 `try`/`finally` 中显式调用 `router.stop()` 与 `server.close()`）
await using router = await LocalRouter.start({ port: 0 });
const testMesh = new Mesh(router);
testMesh.mount(new MyService());
await using server = await testMesh.startServing();
console.log(router.url);
```

```go
// 生产阻塞式入口：收到 SIGINT / SIGTERM 后先排空再退出
mesh := meshcall.NewMesh(meshcall.NewRouter())
mesh.Mount(NewMyService(), meshcall.WithInstanceID("worker-go-1"), meshcall.WithMaxInflight(64))
if err := mesh.Run(); err != nil {
	log.Fatal(err)
}

// 配合内嵌 LocalRouter 的非阻塞用法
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
defer func() { _ = srv.Close() }() // Close 会先执行排空
```

### Python 执行循环：默认内联 vs. `isolate_handlers=True`

默认情况下，Python 的 `mesh.serve()` 与 `mesh.run()` 在**调用方的 asyncio 事件循环上内联执行** Handler（与 WebSocket 帧 I/O、截止时间及心跳保活共享同一循环）：

- **默认内联模式（`isolate_handlers=False`）**：Handler 可以直接共享绑定在应用事件循环上的异步客户端与连接池（`asyncpg`、`redis.asyncio`、`httpx`、另一个 `Mesh`）。CPU 密集或同步阻塞 I/O 请用 `asyncio.to_thread` 卸载。
- **可选工作线程隔离（`isolate_handlers=True`）**：传入 `mesh.serve(isolate_handlers=True)` 或 `mesh.run(isolate_handlers=True)` 后，Pydantic 校验、Handler 与流迭代都在独立后台线程的事件循环中执行。同步阻塞代码最多卡住其他 Handler，不会阻塞 RPC 帧 I/O、截止时间判定或心跳。**权衡**：隔离模式下切勿在 Handler 中使用绑定到应用主循环的异步资源。

### 本地传输：Unix 套接字与命名管道

当所有节点运行在同一台主机上时，可跳过 TCP，改用 Unix 套接字（Linux、macOS、FreeBSD；`0600` 仅属主可访问）或命名管道（Windows；仅当前用户、SYSTEM 与 Administrators 可访问）。逻辑帧与行为完全一致：

```bash
meshcall-router --unix-socket /tmp/mesh.sock               # Windows：--pipe mesh
meshcall --router unix:///tmp/mesh.sock router inspect     # Windows：pipe://mesh
```

- **Python**：`Router(unix_path="/tmp/mesh.sock")` 或 `Router(pipe="mesh")`（以及 `LocalRouter(unix_path=...)` / `LocalRouter(pipe=...)`）。
- **TypeScript**：`new Router({ unixPath: "/tmp/mesh.sock" })` 或 `new Router({ pipe: "mesh" })`（以及 `LocalRouter.start({ unixPath: ... })`）。
- **Go**：`meshcall.NewRouter("unix:///tmp/mesh.sock")` / `meshcall.NewRouter("pipe://mesh")`，或 `meshcall.NewRouter(meshcall.WithUnixSocket(path))` / `meshcall.WithPipe(name)`。

完整能力边界见[四层公开 API 与 6 运行时能力矩阵](architecture.md#四层公开-api-与-6-运行时能力矩阵)与[Router 传输协议](router.md#传输协议)。
<!-- /mc:block -->

<!-- mc:block id="guide.contracts-strict-di" -->
---

## 2. 服务契约、严格模式（`MESHCALL_STRICT=1`）与依赖注入

MeshCall 契约不仅包含 JSON Schema，还携带**语义注解**（`read_only`、`idempotent`、`destructive`、`deprecated`、`description`）。`RetryPolicy` 依据 `read_only` / `idempotent` 自动判断安全重试，AI 助手依据 `description` 与语义注解安全调用工具。

核心契约规则：

1. **服务名必须带版本段**：采用 `<namespace>.v<major>.<Service>`（例如 `billing.v1.Invoices`）。不含版本的名称（如 `chat`）会自动规范化为 `chat.v0`。
2. **方法参数即请求体**：直接声明普通业务参数（`invoice_id: str, title: str`），MeshCall 会自动合成请求 Schema，无需手动包一层 `Request` 类。
3. **始终返回结构化模型**：返回 Pydantic `BaseModel`（Python）、Zod 对象 Schema（TypeScript）或 struct（Go），绝不返回裸标量，以便响应字段平滑演进。
4. **开发与 CI 开启 `MESHCALL_STRICT=1`**：将契约告警立即转为启动期错误并附带可执行的 `hint`。如需在项目级屏蔽特定告警，可设置 `MESHCALL_IGNORE_WARNINGS=W001,W002`。

| 告警码 | 含义 | 修复或显式静默方式 |
| --- | --- | --- |
| `W001` | 服务或方法缺少描述 | 添加 docstring / `description` / `Doc("...")`，或显式传入 `""` |
| `W002` | 名称暗示写操作（`create_*`、`delete_*`、`send_*` 等）却未加语义注解 | 使用 `@mutates` / `@query`，或显式指定 `idempotent`、`read_only`、`destructive` 之一 |
| `W003` | 名称与注解矛盾（写方法标为 `read_only`，或读方法标为 `destructive`） | 重命名方法或修正注解 |
| `W005` | 标注了 `deprecated` 却未写替代说明 | 传入替代文本，例如 `deprecated="use_v2"` |
| `W006` | 在 `targeted` 服务上配置了 `sticky` 负载均衡（会被 `Router` 忽略） | 移除 `sticky` 或移除 `targeted` |

*（注：协议故意未分配 `W004` 告警码。）*

### 方法声明：`@query`、`@mutates`、`@stream`

在方法上一次性声明语义；校验、自动重试、`meshcall router inspect` 与生成客户端都由同一份契约驱动。

| 声明方式 | 语义 | `RetryPolicy` 是否自动重试？ |
| --- | --- | --- |
| `@query` | 纯读取（隐含 `read_only=True, idempotent=True`） | 是（一元调用） |
| `@mutates(idempotent=True)` | 修改状态，但以相同参数重复执行结果一致 | 是（一元调用） |
| `@mutates(destructive=True)` 或裸 `@mutates` | 非幂等写操作 | 仅当调用方传入 `idempotency_key` 时 |
| `@stream` | 服务端流（默认只读/幂等，除非显式覆盖或名称暗示写操作） | 否（流从不自动重试） |
| `deprecated="use_v2"` | 在生成客户端中发出 `@deprecated` 提示 | 取决于方法读写语义 |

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
    """发票操作服务。"""

    @query
    async def get(self, invoice_id: str) -> Invoice:
        """读取单张发票（只读且幂等）。"""
        ...

    @mutates(idempotent=True)
    async def rename(self, invoice_id: str, title: str) -> Invoice:
        """修改标题；重复执行同一调用是安全的。"""
        ...

    @mutates(destructive=True)
    async def delete(self, invoice_id: str) -> Deleted:
        """删除发票（无幂等键时绝不自动重试）。"""
        ...

    @stream
    async def export(self, account_id: str) -> AsyncIterator[Row]:
        """流式导出明细行。"""
        ...
```

```typescript
import { mutates, query, service, stream, z } from "meshcall";

const Invoice = z.object({ id: z.string(), title: z.string() }).meta({ id: "Invoice" });
const Row = z.object({ line: z.string() }).meta({ id: "Row" });

@service("billing.v1.Invoices", { description: "发票操作服务。" })
class Invoices {
  @query({ description: "读取单张发票。", input: { invoice_id: z.string() }, output: Invoice })
  async get(invoice_id: string) {
    return { id: invoice_id, title: "Draft" };
  }

  @mutates({
    description: "删除发票。",
    input: { invoice_id: z.string() },
    output: Invoice,
    destructive: true,
  })
  async delete(invoice_id: string) {
    return { id: invoice_id, title: "Deleted" };
  }

  @stream({ description: "流式导出明细行。", input: { account_id: z.string() }, output: Row })
  async *export(account_id: string) {
    yield { line: account_id };
  }
}
```

在 **Go** 中，既可以通过嵌入 `meshcall.ServiceMeta`（使用结构体标签 `name:"..."`、文档注释 `@readonly` / `@idempotent` / `@destructive` 或 `meshcall.WithMethodOptions`）定义服务，也可以通过 `meshcall.NewService` + `HandleUnary` / `HandleServerStream` / `HandleClientStream` / `HandleDuplex` 显式注册：

```go
// 方式 A：嵌入 meshcall.ServiceMeta 的反射结构体（标签必须用 `name:"..."`，不要写 `service:"..."`）
type Invoices struct {
	meshcall.ServiceMeta `name:"billing.v1.Invoices" description:"Invoice operations."`
}

// Get reads one invoice.
// @readonly
func (s *Invoices) Get(ctx *meshcall.Context, invoiceID string) (Invoice, error) {
	return Invoice{ID: invoiceID, Title: "Draft"}, nil
}

// 方式 B：使用 HandleUnary 显式注册
chat := meshcall.NewService("chat.v1.Chat", meshcall.Describe("Chat sessions."))
meshcall.HandleUnary(chat, "send", func(ctx *meshcall.Context, req SendRequest) (Message, error) {
	return Message{Text: "echo " + req.Text}, nil
}, meshcall.Doc("Append a message and return the reply."), meshcall.Idempotent())
```

### 可选字段 vs. 可空字段的线级语义

跨语言通信中，**可选字段**（不在 JSON Schema `required` 中）与**可空字段**（允许 `null`）具有不同的线级语义：

| 字段类别 | 客户端线级规则 | 当前各服务端运行时行为 |
| --- | --- | --- |
| **可选非空**（不在 `required` 中，禁止 `null`） | 未设置时**必须省略该键**，不要发送 `null` | **跨运行时差异**：TypeScript 服务端（`meshcall` / `meshcall/web`）会经由 `normalizeNullOptionals` 剥离 `null` 并套用默认值；**Python（Pydantic）与 Go（JSON Schema 校验器）会以 `invalid_argument` 拒绝 `null`** |
| **必填可空**（在 `required` 中，允许 `null`） | 始终发送键名（为空时传 `null`） | 所有服务端运行时均保留为 `null` |
| **必填非空**（在 `required` 中，禁止 `null`） | 必须存在且不为 `null` | 缺失或为 `null` 时返回 `invalid_argument` |

为保证兼容全部服务端运行时，客户端序列化时应始终省略未设置的可选非空字段。详见[可选字段 vs. 可空字段](protocol.md#可选字段-vs-可空字段)。

### 依赖注入（DI）与 `meta()`

Handler 可以声明仅限服务端使用的依赖参数，而无需将其暴露进契约。每个依赖提供者在**单次调用中最多执行一次**并在调用内缓存；生成器/异步生成器提供者会在调用结束（成功、异常或取消）时执行 `yield` 后的清理逻辑。所有被注入的参数（`@dependency`、`meta()`、`ctx: RpcContext`、`logger: RpcLogger`）都会从契约与生成客户端中自动剔除。

```python
from collections.abc import AsyncIterator
from typing import Annotated
from meshcall import dependency, meta, mutates


@dependency
async def transaction() -> AsyncIterator[SessionUnit]:
    """每次调用一个工作单元：成功提交，出错或取消则回滚。"""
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
    """`tx` 与 `caller` 仅在服务端注入。"""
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
  description: "追加一条消息。",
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

- **跨运行时 `meta()` 大小写差异**：Python 与 Go 查找非保留元数据键时**大小写不敏感**（对保留前缀 `meshcall-*` 则严格匹配小写）。**TypeScript 的 `meta()` 严格区分大小写**（`context.metadata[key]`）——请与调用方发送的键名大小写保持完全一致（推荐统一使用小写）。
- 缺失或非法的 `meta()` 会在常规依赖提供者运行前快速失败（Python 与 TypeScript 返回 `invalid_argument` + `missing_metadata` / `invalid_metadata`；Go 返回 `reason: "metadata"`）。

详见[依赖注入与请求绑定](architecture.md#依赖注入与请求绑定)以及[依赖注入元数据错误与跨运行时查找差异](protocol.md#依赖注入元数据错误与跨运行时查找差异)。
<!-- /mc:block -->

<!-- mc:block id="guide.call-shapes" -->
---

## 3. 调用形态：一元调用、服务端流、客户端流与双向流

流式调用按方向独立维护**条目信用额度（Credit）**（初始窗口为每方向 **`16` 个条目**）。消费端变慢时会自然反压生产端，避免内存无限堆积；同时按 `call_id` 轮转的公平调度器保证同一连接上的其他调用不会被饿死。

所有运行时的通用签名规则：**普通业务参数在前，入站客户端流或双向流通道在最后。** 生成客户端按 1:1 镜像该参数顺序。

### Python 服务端与客户端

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
    """提供文本一元处理、服务端流分词与客户端流聚合。"""

    # 1. 一元调用：业务参数 -> 模型
    @query
    async def echo(self, text: str, ctx: RpcContext) -> Chunk:
        """原样返回输入文本，并附带尾部元数据。"""
        ctx.set_trailer("length", str(len(text)))
        return Chunk(text=text)

    # 2. 服务端流：业务参数 -> AsyncIterator[模型]
    @stream
    async def tokenize(self, sentence: str, logger: RpcLogger) -> AsyncIterator[Chunk]:
        """按空格切分句子并逐词推送。"""
        logger.info("tokenizing sentence")
        for word in sentence.split():
            yield Chunk(text=word)

    # 3. 客户端流：普通参数在前，入站流在最后
    @mutates(idempotent=True)
    async def join_chunks(
        self,
        separator: str,
        items: RpcInputStream[Chunk],
    ) -> Summary:
        """消费 Chunk 流并按 separator 拼接。"""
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

    # 1. 一元调用
    chunk = await client.echo("hello")

    # 2. 服务端流（提前 break 时使用 `async with` 可及时发送取消）
    async with client.with_options(timeout=10.0, idle_timeout=3.0).tokenize("one two three") as items:
        async for item in items:
            print(item.text)

    # 3. 客户端流
    async def chunks() -> AsyncIterator[Chunk]:
        yield Chunk(text="a")
        yield Chunk(text="b")

    summary = await client.with_options(timeout=10.0).join_chunks("-", chunks())
    print(summary.combined)  # "a-b"
```

### TypeScript 服务端与客户端

```typescript
import { Mesh, mutates, query, Router, service, stream, z } from "meshcall";

const Chunk = z.object({ text: z.string() }).meta({ id: "Chunk" });
const Summary = z.object({ count: z.int(), combined: z.string() }).meta({ id: "Summary" });

@service("text.v1.TextProcessor", {
  description: "提供文本一元处理、服务端流分词与客户端流聚合。",
})
class TextProcessor {
  @query({ description: "原样返回输入文本。", input: { text: z.string() }, output: Chunk })
  async echo(text: string) {
    return { text };
  }

  @stream({ description: "按空格切分句子并逐词推送。", input: { sentence: z.string() }, output: Chunk })
  async *tokenize(sentence: string) {
    for (const word of sentence.split(" ")) yield { text: word };
  }

  @mutates({
    description: "消费文本块流并拼接。",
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

### Go 服务端与客户端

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

### 双向流调用（`duplex`）：受限的最后手段

`duplex` 在单次 RPC 内同时进行双向流式传输。**仅当**输出必须与持续到达的输入实时交错时使用（例如实时语音对话）；凡是能用「服务端流 + 一元调用」或「客户端流」表达的场景，都应优先选择更简单的形态。

`duplex` 的硬性约束：

- 必须声明非空 `reason` 说明为何无法使用更简单的调用形态（写入契约）。
- 永不重试、永不去重；传入 `idempotency_key` 会返回 `invalid_argument`（`idempotency_key_on_duplex`）；不能标注 `idempotent` 或 `read_only`。
- 不可通过 HTTP 调用（`405` / `method_not_found` / `duplex_over_http`），且整个调用生命周期绑定在单个实例上。
- **发送的同时必须并发读取**：只发送不读取的一方在对端信用耗尽后会死锁。

各运行时服务端声明方式：

- **Python**：`@mutates(reason="…")` 配合尾部参数 `channel: DuplexChannel[In, Out]`；Handler 返回 `None`。
- **TypeScript**：`@mutates({ description, reason, input, streamInput: InSchema, streamOutput: OutSchema })`；Handler 接收 `channel: DuplexChannel<In, Out>` 且返回 `void | Promise<void>`。
- **Go**：
  - 显式注册：`meshcall.HandleDuplex(svc, name, reason, handler)` —— Handler 接收 `*meshcall.Channel[In, Out]`。
  - 反射 `ServiceMeta` 方法：尾部参数接收 `*meshcall.DuplexChannel[In, Out]`。

线级语义详见[双向流调用](protocol.md#双向流调用)。
<!-- /mc:block -->

<!-- mc:block id="guide.codegen-clients-web" -->
---

## 4. 生成与使用跨语言强类型客户端

统一的 Go CLI（`meshcall generate`）可为全部**五种目标语言**（`python`、`typescript`、`go`、`swift`、`kotlin`）生成强类型客户端。生成客户端会自动校验请求**与**响应 Schema，并与服务端业务参数列表 1:1 对齐。

**支持的输入格式**：`meshcall generate` 只接受跨语言可移植契约 **`.meshcall.json`** 或 Python **`module:Class`**，**不直接解析** `.ts:Class` 或 `.go` 源文件——TypeScript 与 Go 服务请先通过 `writeContract`（TS）或 `meshcall.WriteContract(path, svc)`（Go）导出为 `.meshcall.json`。

```bash
# 1. Python uv 客户端包（从 Python 服务生成）
uv run meshcall generate my_app.service:TextProcessor --output generated/text-py

# 2. 单文件 Python 客户端（适合脚本与演示）
uv run meshcall generate my_app.service:TextProcessor \
  --single-file \
  --output src/my_app/text_client.py

# 3. TypeScript 客户端包（从 Python 服务或 .meshcall.json 生成）
uv run meshcall generate my_app.service:TextProcessor \
  --language typescript \
  --output generated/text-ts

# 4. Go 客户端：<output>/client.go（或你指定的 .go 路径）
meshcall generate contract.meshcall.json \
  --language go \
  --package-name textclient \
  --output internal/textclient

# 5. 面向 meshcall-swift（iOS 16+ / macOS 13+）的 Swift 客户端：<output>/<Client>.swift
meshcall generate contract.meshcall.json \
  --language swift \
  --output Sources/App/Generated

# 6. 面向 meshcall-jvm（Android / JVM）的 Kotlin 客户端（附带 Java *Async 方法）
meshcall generate contract.meshcall.json \
  --language kotlin \
  --package-name com.example.text \
  --output app/src/main/kotlin/com/example/text
```

生成客户端包装一个 `Mesh`（Python、Swift、Kotlin 与 Java 为 `TextProcessorClient(mesh)`；TypeScript 为 `new TextProcessorClient(mesh)`；Go 为 `textclient.NewTextProcessorClient(mesh)`）。传入同一个 `Mesh` 的多个客户端共享同一条多路复用连接。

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
mesh := meshcall.NewMesh(meshcall.NewRouter()) // 读取 MESHCALL_ROUTER_URL
defer func() { _ = mesh.Close() }()
client := textclient.NewTextProcessorClient(mesh)
chunk, err := client.Echo(ctx, "hello")
_, _ = chunk, err
```

各语言 SDK 的安装说明、默认选项与移动端生命周期钩子详见：

- Go SDK：[`meshcall-go/README.zh-CN.md`](../../meshcall-go/README.zh-CN.md)
- Swift SDK（iOS / macOS）：[`meshcall-swift/README.zh-CN.md`](../../meshcall-swift/README.zh-CN.md)
- JVM SDK（Kotlin / Java / Android）：[`meshcall-jvm/README.zh-CN.md`](../../meshcall-jvm/README.zh-CN.md)

### 单次调用选项 `with_options`

控制选项从不侵入业务方法签名。通过 `.with_options(...)` / `.withOptions(...)` / `.WithOptions(...)` 链式附加（生成的 TypeScript 与 Go 方法也额外接受可选的尾部选项参数）：

```python
client = TextProcessorClient(mesh).with_options(
    timeout=5.0,                 # 整个调用的时间预算（秒）
    idle_timeout=2.0,            # 流条目间的最大空闲间隔
    metadata={"trace-id": "abc"},
    idempotency_key="op-1",      # 让写操作一元调用可安全重试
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

`targeted` 服务的生成客户端改为在构造时绑定 `instance`（见[有状态定向服务（`targeted=True`）](#有状态定向服务targetedtrue)）；原始调用仍按次指定 `instance`。

### 从浏览器、边缘运行时或 `curl` 调用与提供服务（`meshcall/web`）

生成的 TypeScript 客户端可直接接收来自 `meshcall/web`（零 Node 依赖）的 `Mesh`。`Router` URL 协议决定底层传输：

- **`wss://` / `ws://`（浏览器 `WebSocket`）**：支持全部 4 种调用形态（含 `duplex`）、隧道与端到端加密，并**支持通过 `WebMeshCallServer`（`mesh.mount(...)` + `await mesh.startServing()`）在浏览器端直接向 `Router` 挂载并提供 `@service` 服务**。由于浏览器 WebSocket 无法设置 `Authorization` 请求头，凭据通过首个 `hello` 帧传递（绝不放进 URL）。
- **`https://` / `http://`（基于 `fetch` 的 `/v1/` HTTP 网关）**：支持 `unary`、`server_stream` 与 `client_stream`（NDJSON）；不支持 `duplex` 与服务挂载。

**`meshcall/web` 关键限制**：

- **禁用 `credentials` 选项**：账号密码必须留在服务端；传入 `{ credentials }` 会抛出 `TypeError`，请改传 `{ token }`（`mt_…` 或 `mk_…`）或 `{ tunnel }`（`mtun_…`）。
- **不支持客户端拦截器**：`meshcall/web` 仅在 `WebMeshCallServer` 上支持服务端拦截器，不支持客户端拦截器。
- **集群端点发现**：`Endpoints/list` 自动故障转移仅在 `WebMeshCallServer` 中启用，浏览器 `WebSocketTransport` 客户端暂不支持。
- **跨域（CORS）**：跨源页面需在启动 `meshcall-router` 时配置 `--http-cors-origin https://app.example`（同时约束 HTTP 请求与 WebSocket 升级）。

```typescript
import { Mesh, Router } from "meshcall/web";
import { TextProcessorClient } from "./generated/text-ts/src/index.js";

const mesh = new Mesh(new Router("wss://router.example"), { token }); // 或 "https://…"
const client = new TextProcessorClient(mesh);
const chunk = await client.withOptions({ timeoutMs: 5_000 }).echo("hello");
```

任意普通 HTTP 客户端（`curl`、边缘函数、Webhook）均可直接访问同一 `/v1/` 网关：

```bash
curl http://127.0.0.1:8765/v1/call/text.v1.TextProcessor/echo -d '{"text": "hi"}'
curl -N http://127.0.0.1:8765/v1/call/text.v1.TextProcessor/tokenize -d '{"sentence": "a b"}'
curl http://127.0.0.1:8765/v1/openapi.json   # 当前身份有权调用方法的 OpenAPI 3.1 文档
```

完整请求头与 NDJSON 映射见[HTTP 调用](protocol.md#http-调用)。
<!-- /mc:block -->

<!-- mc:block id="guide.cli-workflow" -->
---

## 5. 使用 CLI 探测、调用与管理在线服务

由于每个服务实例注册时都会上报跨语言可移植契约，无论人类开发者还是 AI 助手，都不必编写临时脚本即可探测与调试在线网格：

```bash
# 1. 查看全网服务、在线实例、健康度、当前并发数与方法签名，
#    同时列出你的隧道、临时令牌与集群拓扑（集群模式下）
meshcall router inspect --router ws://127.0.0.1:8765

# 2. 导出单个在线服务的完整 JSON 契约
meshcall router inspect text.v1.TextProcessor --json

# 3. 调用一元或服务端流方法（指定超时、流空闲超时与元数据）
meshcall call text.v1.TextProcessor.tokenize '{"sentence": "hello mesh"}' \
  --timeout 5s \
  --idle-timeout 2s \
  --metadata trace-id=req-123

# 4. 通过 --stdin 管道向客户端流或双向流传入多行 JSON 条目
printf '{"text":"alpha"}\n{"text":"beta"}\n' | \
  meshcall call text.v1.TextProcessor.join_chunks '{"separator": ":"}' --stdin

# 5. 走 HTTP v1 网关（--http）、定向指定实例（--instance）或经由普通隧道调用（--tunnel）
meshcall call gpu.v1.ModelRunner.infer '{"prompt": "hi"}' --instance gpu-worker-1 --idempotency-key op-1
meshcall call text.v1.TextProcessor.echo '{"text": "hi"}' --http --json
meshcall --tunnel mtun_... call dev.v1.Workspace.whoami '{}'

# 6. 在过期前续期临时范围令牌（保留原密钥且不断开已有连接）
meshcall --auth backend-app:secret token renew tok_0123456789abcdef01234567 --ttl 720h

# 7. 将 Python 服务的跨语言可移植契约导出为 .meshcall.json
uv run meshcall export my_app.service:TextProcessor --output text.meshcall.json
```

关键 CLI 行为：

- **契约感知提示**：遇到 `invalid_argument` 时，`meshcall call` 会自动查询 `Router` 的 `Registry`，打印字段 `violations` 与预期 Schema。
- **端到端加密隧道**：CLI 不支持加密封装调用；将 `mtun_e2e.` 凭据传给 `meshcall call` 会在发送任何数据前于本地拒绝（`router inspect` 仍可用）。
- **退出码**：`0` 成功、`1` RPC 调用失败（带 `--json` 时向 stderr 输出 JSON）、`2` CLI 用法或参数错误。

全部 7 个子命令与参数详见[`meshcall` CLI 参考](router.md#meshcall-cli-参考全部-7-个子命令)。
<!-- /mc:block -->

<!-- mc:block id="guide.routing-targeted" -->
---

## 6. 无状态负载均衡 vs. 有状态定向实例

无状态服务按方法粒度水平扩展并自动负载均衡；有状态服务（加载了特定模型的 GPU 节点、内存游戏房间、Actor 实例）则按 `instance_id` 直接寻址。

### 无状态负载均衡策略

可为每个方法单独配置策略（或设置服务默认值）；默认为 `round_robin`：

| 策略 | 路由规则 |
| --- | --- |
| `round_robin` | 在健康且未满载的实例间均匀轮询（默认） |
| `least_inflight` | 优先选择当前在途并发数最少的实例（相同时轮询打破平局） |
| `random` | 在可用实例间均匀随机选择 |
| `sticky` | 对指定请求字段做最高随机权重哈希（Rendezvous / HRW），使同键值优先落到同一实例 |
| `disabled` | 拒绝未定向调用（`unavailable` / `balance_disabled`），调用方必须指定 `instance_id` |

```python
from meshcall import Balance, mutates, query, service


@service("compute.v1.Worker")
class Worker:
    """无状态计算与会话亲和计算服务。"""

    @query(balance=Balance.least_inflight())
    async def heavy_compute(self, payload: str) -> Result:
        """将高负载计算调度到最空闲的实例。"""
        ...

    # Python（与 TypeScript）的 sticky 键必须以 "request." 开头
    @mutates(idempotent=True, balance=Balance.sticky("request.session_id"))
    async def step_session(self, session_id: str, prompt: str) -> Result:
        """按 session_id 做软缓存亲和调度。"""
        ...
```

- **跨运行时 `sticky` 键名差异**：Python 的 `Balance.sticky("request.session_id")`（以及 TypeScript 的 `{ kind: "sticky", key: "request.session_id" }`）**强制要求 `"request."` 前缀**——省略时 Python 在导入期即抛 `ContractError`。Go 的 `meshcall.Sticky("session_id")` 会自动补全 `"request."` 前缀。

### 有状态定向服务（`targeted=True`）

当每个实例持有不同状态时（例如 `gpu-worker-0` 加载模型 A、`gpu-worker-1` 加载模型 B），将服务标记为 `targeted=True`：

- `Router` 会拒绝所有未传 `instance_id` 的调用并返回 `invalid_argument`（`instance_required`）。
- 在 `targeted` 服务上配置 `sticky` 负载均衡会触发契约告警 `W006`（因为 `Router` 会忽略 sticky 键）。
- **5 种目标语言全量编译期约束**：生成客户端在构造时绑定 `instance`，漏传会在编译或类型检查阶段报错。为另一个实例新建客户端几乎零开销，且共享同一个 `Mesh`。

```python
from meshcall import RpcContext, query, service


@service("gpu.v1.ModelRunner", targeted=True)
class ModelRunner:
    """持有特定已加载模型的有状态 GPU 推理实例。"""

    @query
    async def infer(self, prompt: str, ctx: RpcContext) -> Output:
        """在当前指定的 GPU 实例上执行推理。"""
        return Output(text=f"Processed by {ctx.instance_id}: {prompt}")
```

全部 5 种目标语言的定向客户端构造写法：

| 语言 | 构造方式 |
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

详见[定向调用与实例绑定注册](protocol.md#定向调用与实例绑定注册)。
<!-- /mc:block -->

<!-- mc:block id="guide.reliability-ha" -->
---

## 7. 生产环境可靠性：截止时间、重试、高可用与优雅排空

MeshCall 在各运行时之间提供一致的截止时间、自动重试、幂等去重、熔断隔离、集群故障转移与滚动排空能力。

### 三层相对截止时间

始终通过 `with_options(timeout=…)` / `withOptions({ timeoutMs })` / `WithOptions(CallOptions{Timeout: …})` 传入超时预算。截止时间以相对 `timeout_ms` 传递并在单调时钟上计时（无需跨机时钟同步）：

1. **服务端（`T`）**：取消 Handler 并返回 `deadline_exceeded`（`source: "server"`）。
2. **Router（`T + 500ms`）**：取消卡死实例、计入熔断统计并返回 `deadline_exceeded`（`source: "router"`）。
3. **客户端（`T + max(1s, 10%)`）**：若网络或 `Router` 停滞则在本地失败（`deadline_exceeded`、`source: "client"`）。

在 Handler 内部启动昂贵子操作前，可用 `ctx.remaining()`（Python，秒）、`ctx.remainingMs()`（TypeScript，毫秒）或 `ctx.Remaining()`（Go，`(time.Duration, bool)`）检查剩余预算。流式调用还可用 `idle_timeout_ms` 限定相邻条目的最大间隔，由消费端强制执行（`idle`）。详见[超时控制](protocol.md#超时控制)。

### 自动重试（`RetryPolicy`）与幂等键

在 `Mesh` 上配置 `RetryPolicy`（各运行时默认值：**`3` 次**尝试、**`100ms` → `2s`** 退避、`2x` 倍率、`±20%` 抖动，仅重试 `unavailable` 与 `resource_exhausted`）。失败的**一元调用**仅在 `retryable` 为 `true` **且**满足以下任一条件时重试：

1. 契约将方法标注为 `read_only` 或 `idempotent`；**或**
2. 调用方传入了 `idempotency_key`（`1..128` 字节 UTF-8）。

对携带 `idempotency_key` 的明文一元调用，`Router` 按 **5 元组 `(service, method, idempotency_key, instance_id, scope)`** 合并并发重复请求，并将终止帧缓存 **`60s`**（最多 `4096` 条）用于重放，其中 `scope` 隔离不同隧道（`t:<tunnel_id>`）与令牌身份主体（`p:<token_principal>`）。流式与双向流调用从不重试。详见[幂等键与重试策略](protocol.md#幂等键与重试策略)。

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

### 并发背压（`max_inflight`）与熔断器

挂载服务时设置 `max_inflight`，当实例满载时 `Router` 会自动绕行其他可用实例，避免请求无限排队：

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

当某个实例连续出现 **`5` 次** `internal`、`unavailable` 或 `Router` 截止时间超时失败时，实例级熔断器会打开 **`10s`**，随后放行 1 个半开探测请求决定是否恢复流量。

### 多 Router 高可用与集群边缘故障转移

`Router` 高可用支持两种部署模式：

1. **多台独立 Router（静态地址列表）**：向 `Router` 传入多个端点。挂载的服务会同时向**所有**列出的 `Router` 注册，客户端在一台 `Router` 不可用时自动切换：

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

2. **集群模式与边缘节点自动发现（`--cluster-etcd`、`--cluster-public-url`）**：多台 `meshcall-router` 共享 `etcd` 并通过 `--cluster-public-url` 广播各边缘节点的公开 WebSocket URL。已连接的对端会自动轮询 `meshcall.router.v1.Endpoints/list`（默认 `60s`，钳制为 `>= 1s` 且无上限）：
   - **故障转移顺序**：重连时运行时按严格顺序尝试候选地址——**发现的其他边缘节点优先 → 其他静态配置地址 → 刚刚失败的当前地址垫底**。
   - **绝不降级 TLS**：运行时**绝不会将**活跃的 `wss://` 配置降级到发现列表中的明文 `ws://` URL。
   - **共享状态与跨节点转发**：临时范围令牌与隧道持久化在 `etcd` 中，单节点重启不丢失；跨节点调用经由 `/cluster/v1/link` 透明转发。
   - **限制**：在 `meshcall/web` 中，仅 `WebMeshCallServer` 执行 `Endpoints/list` 发现与故障转移，浏览器 `WebSocketTransport` 客户端暂不支持。

详见[Router 集群高可用](router.md#router-集群高可用)与[集群端点发现](protocol.md#集群端点发现)。

### 零中断滚动重启（`drain`）

`mesh.run()` / `mesh.Run()` 在收到 `SIGINT` / `SIGTERM` 时自动排空。后台启动时可通过 `mesh.drain()` 或关闭服务句柄触发排空（默认超时：Python 与 TypeScript 为 **`30s`**，Go `WithDrainTimeout` 为 **`10s`**）：

```python
await mesh.drain()
await server.stop(drain=True, drain_timeout=30.0)
```

```typescript
await mesh.drain();
await server.close({ drain: true, drainTimeoutMs: 30_000 });
```

```go
// srv.Close() 会先自动排空；如需在关闭前显式排空，请调用：
if err := mesh.Drain(ctx); err != nil { // 或 srv.Server.Drain(ctx) —— RunningServer 无 Drain 方法
	return err
}
_ = srv.Close()
```

### Router 停机、容量上限与指标

向 `meshcall-router` 发送 `SIGTERM`（或 `SIGINT`）会触发优雅排空：`/readyz` 返回 `503`，新调用收到可重试的 `unavailable`（`router_draining`），空闲连接以 `1001` 关闭以便对端切到其他边缘节点；超过 `--shutdown-timeout`（默认 `10s`）仍在进行的调用以可重试的 `unavailable`（`router_shutdown`）终止。第二次信号立即退出。

| 标志 | 默认值 | 作用 |
| --- | --- | --- |
| `--max-calls-per-connection` | `1000`（`0` 不限） | 单连接超出上限的调用返回可重试的 `resource_exhausted`（`overloaded`），连接保持打开 |
| `--max-frame-size` | `64 MiB`（硬性上限） | 单个载荷或流条目必须装进一帧；更大的数据请改用流式传输 |
| `--outbox-size` | `256 MiB` | 对停止读取的对端最多可积压的发送队列字节数，超出即断链 |
| `--metrics-listen` | 关闭 | 在独立地址（如 `127.0.0.1:9464`）的 `http://ADDR/metrics` 暴露 Prometheus 指标 |

每个标志均对应 `MESHCALL_ROUTER_<FLAG>` 环境变量。详见[容错机制、上限与故障边界](router.md#容错机制上限与故障边界)与[Prometheus 指标](router.md#prometheus-指标)。
<!-- /mc:block -->

<!-- mc:block id="guide.auth-tokens-tunnels-e2e" -->
---

## 8. 鉴权、临时范围令牌、凭据源、隧道与端到端加密

生产环境可通过 `router-auth.json` 为账号与 API Key 配置最小权限 ACL，借助带 `principal` 的临时范围令牌委派权限，用 `CredentialSource` 自动轮换过期凭据，通过隧道隔离单实例访问，并按需启用 Noise 端到端加密。

### 账号、API Key 与 `router-auth.json`

使用 `Router` 二进制生成密码哈希或 API Key，再配置 `users` 和/或 `api_keys`（只要 `users` 与 `api_keys` 合计至少有 1 条记录即合法，纯 `api_keys` 文件完全有效）：

```bash
python3 -c 'import getpass,sys; sys.stdout.write(getpass.getpass("Password: "))' \
  | uv run meshcall-router hash-password

meshcall-router new-api-key ci-bot   # 仅打印一次 mk_… 密钥与对应 JSON 条目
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

- 启动 `Router` 时传入 `--auth-file router-auth.json`（或 `LocalRouter(port=8765, auth_file="router-auth.json")`）。
- **`anonymous`**：未携带鉴权头的调用方视为 `anonymous`，除非 `router-auth.json` 显式授予 `call` 规则，否则所有调用均返回 `permission_denied`。
- **API Key（`mk_…`）**：面向机器调用方，通过 `Authorization: Bearer mk_…` 认证（`Mesh(router, token="mk_…")` / `new Mesh(router, { token: "mk_…" })` / `meshcall.NewMesh(router, meshcall.WithToken("mk_…"))`），单次哈希查找完成校验。
- **实例绑定（`instance_ids`）**：限定账号、API Key 或令牌允许注册的 `instance_id`，防止其他凭据冒充离线实例。

详见[账号、API Key 与 ACL 权限配置](router.md#账号api-key-与-acl-权限配置)。

### 临时范围令牌与 `principal`

拥有 `meshcall.router.v1.AuthService/*` 调用权限的账号可签发、续期、列出并吊销短期受限的 Bearer 令牌（`mt_…`）：

```python
from meshcall import Mesh, Router, RouterCredentials, RouterScope

admin = RouterCredentials(username="backend-app", password="...")
async with Mesh(Router("ws://127.0.0.1:8765"), credentials=admin) as mesh:
    issued = await mesh.auth.issue_token(
        scopes=[RouterScope(service="chat.v1.Chat", methods=["send"])],
        ttl_seconds=900,
        principal="user:alice",  # 可选的不可伪造身份主体（<= 512 字节 UTF-8）
    )
    # 续期且不改变密钥、不断开已有连接：
    await mesh.auth.renew_token(issued.token_id, ttl_seconds=86400)
    active = await mesh.auth.list_tokens()
    # 立即吊销并关闭所有使用该令牌的连接：
    await mesh.auth.revoke_token(issued.token_id)
```

令牌核心规则：

- **`principal` 透传**：签发时传入 `principal` 后，`Router` 会清除客户端自带的 `meshcall-token-*` 并注入 `meshcall-token-principal`，将一元去重范围隔离至 `p:<principal>`，并在 Handler 上下文中暴露为 **`ctx.token_principal`（Python）/ `ctx.tokenPrincipal`（TypeScript）/ `ctx.TokenPrincipal`（Go）**。
- **过期 vs. 吊销**：`ttl_seconds`（上限 `--token-max-ttl`，默认 `720h` / 30 天）仅限制*新*连接；过期前建立的连接继续有效，直到关闭或被 `revoke_token` 立即踢下线（`4401` `token_revoked`）。
- **续期**：在过期前调用 `mesh.auth.renew_token(...)`（TS `renewToken`，Go `RenewToken`）或 `meshcall token renew TOKEN_ID --ttl 720h`；已过期、已吊销或未知的令牌会返回 `invalid_argument`（`token_expired`）。
- **持久化**：单机 `Router` 将令牌保存在内存中；集群 `Router` 将其持久化在 `etcd` 中，单节点重启不丢失。

详见[临时范围令牌](protocol.md#临时范围令牌)。

### 动态凭据源（`CredentialSource`）

当令牌或隧道凭据会定期轮换时，可直接传入回调函数代替静态字符串。运行时会在每次连接、注册与 HTTP 请求前调用它（缓存策略由你的回调自行控制）：

```python
mesh = Mesh(router, token=issuer.current_token)  # 同步或异步函数均可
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

- **拒绝时刷新一次**：收到 `4401` / HTTP `401` 时，客户端会再询问一次凭据源并重试（HTTP `client_stream` 除外，其请求体不可重放）。提供服务的实例则按退避策略持续重连，每次都重新拉取凭据。
- **错误语义**：回调抛错或返回空值时，该次尝试返回可重试的 `unavailable`（`credential_source`）。若返回错误类型（例如令牌源返回 `mtun_` 隧道凭据，或 `mtun_e2e.` 与 `e2e_key` 不匹配），则立即抛出 `CredentialSourceError`。
- **跨运行时差异**：`meshcall-swift` 与 `meshcall-jvm` 目前仅支持**静态凭据**（不支持动态 `CredentialSource` 回调）。

详见[凭据源](protocol.md#凭据源)。

### 普通隧道：一个实例只给一个调用方

隧道（`mtun_…`）可为浏览器、移动端或外部调用方发放**仅通向单个服务实例**的受限凭据，使控制面退出数据路径。宿主实例在挂载时显式同意，并在 `ctx.tunnel` 中读取由 `Router` 验证的不可伪造 `principal`：

```python
from pydantic import BaseModel
from meshcall import Mesh, Router, RpcContext, TunnelOffer, query, service


class WhoamiResult(BaseModel):
    principal: str


@service("dev.v1.Workspace", targeted=True)
class Workspace:
    """按用户隔离的远程开发工作区。"""

    @query
    async def whoami(self, ctx: RpcContext) -> WhoamiResult:
        """返回由 Router 校验的调用方身份主体。"""
        return WhoamiResult(principal=ctx.tunnel.principal if ctx.tunnel else "local")


async def allow(offer: TunnelOffer) -> bool:
    return offer.principal.startswith("user:")


mesh = Mesh(Router(url), token=box_token)  # 绑定了 instance_ids=["box-a"] 的令牌
mesh.mount(Workspace(), instance_id="box-a", accept_tunnels=allow, on_tunnel_closed=cleanup)
```

控制面（`call` ACL 包含 `meshcall.router.v1.TunnelService/*` 的账号或 API Key）负责开启与撤销隧道；客户端仅凭隧道凭据即可连接：

```python
opened = await control.tunnels.open(
    instance="box-a",
    scopes=["dev.v1.Workspace"],
    principal="user:alice/device:phone",
    ttl_seconds=600,
)
# 将 opened.credential（mtun_…）与 opened.instance_id 交给客户端。
# 后续管理：await control.tunnels.revoke(opened.tunnel_id) 或 await control.tunnels.list()
```

```typescript
import { Mesh, Router } from "meshcall/web";
import { WorkspaceClient } from "./generated/workspace-ts/src/index.js";

const mesh = new Mesh(new Router("wss://relay.example"), { tunnel: credential });
const box = new WorkspaceClient(mesh, instanceId); // 定向客户端绑定隧道的 instance_id
const me = await box.whoami();
```

- **严格隔离**：隧道连接上只能看到该实例授权范围内的服务与方法（含 `Registry` 与 `/v1/openapi.json`）；访问其他实例会返回 `permission_denied`（`tunnel_scope`）。
- **生命周期**：`ttl_seconds` 仅约束新连接；`revoke` 会立即关闭活跃连接（`4401` `tunnel_revoked`）。实例重连期间调用返回可重试的 `unavailable`（`instance_offline`），实例同意重新下发的要约后即恢复。单机 `Router` 将隧道存于内存，集群 `Router` 将其持久化于 `etcd`。

详见[隧道](protocol.md#隧道)。

### 端到端加密隧道与客户端认证 / 配对

当 `Router` 不得读取载荷、调用方元数据、尾部元数据或错误详情时，在开启隧道时传入 `e2e_key`。MeshCall 在 `mtun_e2e.` 凭据上支持三种 Noise 握手模式：

| 模式 | Noise 协议 | 证明内容 | 适用场景 |
| --- | --- | --- | --- |
| **服务端公钥固定（`NK`）** | `Noise_NK_25519_AESGCM_SHA256` | 实例持有固定的 X25519 私钥；由 `Router` 决定调用方准入 | 不可信中继，但控制面已负责调用方鉴权 |
| **双向认证（`IK`）** | `Noise_IK_25519_AESGCM_SHA256` | 实例与客户端双方各自证明静态 X25519 密钥 | 设备只为已配对的客户端服务，即使 `Router` 失陷也安全 |
| **首次配对（`IKpsk2`）** | `Noise_IKpsk2_25519_AESGCM_SHA256` | 客户端证明自身静态密钥及带外 32 字节 PSK（如二维码） | 新客户端首次配对；后续重连自动切换为 `IK` |

关键运行与错误规则：

- **禁止明文与协议降级**：`mtun_e2e.` 缺少 `e2e_key`（或反之）会在连接前即被拒绝；`Router` 在 E2E 隧道上拒绝明文与 HTTP 调用（`permission_denied` / `tunnel_e2e_required`）；`require_e2e_peer`（隐含 `require_e2e`）拒绝一切非 `IK`/`IKpsk2` 调用（`permission_denied` / `e2e_peer_required`）。
- **区分未知配对与握手失败**：未知、过期或已消耗的 `pairing_id` 返回 `unauthenticated`（**`pairing_unknown`**）；密码学失败、错误 PSK 或钩子拒绝则返回 `unauthenticated`（**`e2e_handshake_failed`**）。
- **会话恢复**：实例重启丢失会话后返回 `unauthenticated`（`e2e_session_unknown`），客户端仅断开该条连接、重新握手、对一元调用自动重试一次，并对流式调用上抛错误。途中被篡改的帧仅失败当前调用（`e2e_frame_rejected`）。
- **配对流程**：通过带外渠道（不经过 `Router`，例如二维码）展示 `instance_id`、`e2e_key`、`pairing_id` 与 `generate_e2e_psk()`。确认步骤等待最长 `120s` 以便人工确认；在 `authorize_e2e_peer` 中看到 `peer.pairing_id` 时记录客户端并作废配对，之后重启应用时不再传入 `pairing`。

跨语言 E2E API 对照表：

| SDK | 密钥 / PSK 生成 | 服务端挂载选项 | 客户端选项 | Handler 上下文与加密依赖 |
| --- | --- | --- | --- | --- |
| **Python** | `generate_e2e_key()`、`generate_e2e_psk()` | `e2e_private_key`、`require_e2e`、`require_e2e_peer`、`authorize_e2e_peer`、`e2e_pairing_psk` | `tunnel=`、`e2e_key=`、`e2e_identity=E2EIdentity(...)` | `ctx.tunnel.sealed`、`ctx.e2e.peer_key`；需 `meshcall[e2e]` |
| **TypeScript** | `generateE2EKey()`、`generateE2EPsk()` | `e2ePrivateKey`、`requireE2E`、`requireE2EPeer`、`authorizeE2EPeer`、`e2ePairingPsk` | `{ tunnel, e2eKey, e2eIdentity }` | `ctx.tunnel.sealed`、`ctx.e2e.peerKey`；WebCrypto（安全上下文） |
| **Go** | `GenerateE2EKey()`、`GenerateE2EPSK()` | `WithE2EPrivateKey`、`WithRequireE2E`、`WithRequireE2EPeer`、`WithAuthorizeE2EPeer`、`WithE2EPairingPSK` | `WithTunnel`、`WithE2EKey`、`WithE2EIdentity` | `ctx.Tunnel.Sealed`、`ctx.E2E.PeerKey`；仅标准库 |
| **Swift** | `E2EKeyPair.generate()` | 纯客户端 | `Mesh(tunnel: grant, identity: E2EIdentity(...))` | 纯客户端；CryptoKit |
| **JVM** | `E2EKeyPair.generate()` | 纯客户端 | `MeshOptions(tunnel=..., e2eKey=..., e2eIdentity=...)` | 纯客户端；BouncyCastle X25519 |

```python
from meshcall import (
    E2EIdentity, E2EPairing, E2EPeer, Mesh, Router,
    generate_e2e_key, generate_e2e_psk,
)

# 宿主实例：仅向已双向认证并配对的客户端提供服务
device_key = generate_e2e_key()  # 将 device_key.private_key 持久化在设备本机
paired: set[str] = load_paired_keys()
pairings: dict[str, str] = {"pair-1": generate_e2e_psk()}  # 通过带外二维码展示


async def authorize(peer: E2EPeer) -> bool:
    if peer.pairing_id is not None:  # 客户端已证明持有该配对的 PSK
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

# 客户端：首次配对（配对成功后下次启动省略 `pairing` 即可自动走 IK）
me = load_or_generate_client_key()  # 每次安装调用一次 generate_e2e_key()
client_mesh = Mesh(
    Router("wss://relay.example"),
    tunnel=credential,          # 以 e2e_key=device_key.public_key 开启的 mtun_e2e.…
    e2e_key=qr.public_key,      # 来自二维码固定公钥，绝不取自 Router
    e2e_identity=E2EIdentity(
        me.private_key,
        qr.instance_id,
        pairing=E2EPairing(qr.pairing_id, qr.psk),
    ),
)
```

详见[端到端加密](protocol.md#端到端加密)与[客户端认证与配对](protocol.md#客户端认证与配对)。
<!-- /mc:block -->

<!-- mc:block id="guide.interceptors-otel-errors" -->
---

## 9. 拦截器、OpenTelemetry 与结构化错误

使用拦截器统一注入链路追踪/鉴权元数据或审计尾部元数据，并通过强类型错误子类精准处理失败，告别脆弱的错误字符串匹配。

### 客户端与服务端拦截器

拦截器按洋葱模型顺序嵌套执行（先注册者在最外层）。在 Python 中：

- 修改出站调用选项必须使用 **`info.options = info.options.replace(...)`**（`CallOptions` 为不可变 dataclass）。
- 服务端 `call_next`（`ServerCallNext`）为**零参可调用对象**：直接调用 **`await call_next()`**。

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

- **跨运行时 HTTP 限制**：客户端拦截器目前**仅在 WebSocket 传输上执行**——Python、TypeScript 与 Go 的 HTTP（`http(s)://`）传输都会静默跳过客户端拦截器；`meshcall/web` 不支持客户端拦截器（仅在 `WebMeshCallServer` 上支持服务端拦截器）。

### OpenTelemetry 链路追踪

在两端挂载内置 OpenTelemetry 拦截器即可。Trace 上下文通过 W3C `traceparent` / `tracestate` 元数据跨语言、跨 `Router` 透传，并记录 `service/method` span 与 `meshcall.calls` / `meshcall.call.duration` 指标（未配置 OTel SDK 时为空操作）：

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
// 需要可选 peer dependency @opentelemetry/api
import { Mesh, Router } from "meshcall";
import { otelClientInterceptor, otelServerInterceptor } from "meshcall/otel";

const mesh = new Mesh(new Router(url), { interceptors: [otelClientInterceptor()] });
mesh.mount(new TextProcessor(), { interceptors: [otelServerInterceptor()] });
await using server = await mesh.startServing();
```

Go 没有内置 OpenTelemetry 包，可通过自定义 `ClientInterceptor` / `ServerInterceptor` 读写 `traceparent` 元数据键。详见[拦截器与可观测性](architecture.md#拦截器与可观测性)。

### 捕获类型化错误

全部 10 个标准协议错误码均映射为专用异常子类，另附用于凭据源配置错误的 `CredentialSourceError` 与契约定义错误的 `ContractError`：

| 错误码 | Python / TypeScript 异常类 | 常见触发场景 |
| --- | --- | --- |
| `invalid_argument` | `InvalidArgumentError` | 请求校验失败（`violations`）、`instance_required`、`token_expired`、`idempotency_key_on_duplex` |
| `method_not_found` | `MethodNotFoundError` | 未知服务/方法、`duplex_over_http` |
| `unauthenticated` | `UnauthenticatedError` | 凭据无效、`token_revoked`、`tunnel_revoked`、`pairing_unknown`、`e2e_handshake_failed`、`e2e_session_unknown` |
| `permission_denied` | `PermissionDeniedError` | ACL 拒绝、`tunnel_scope`、`tunnel_rejected`、`tunnel_e2e_required`、`e2e_peer_required` |
| `deadline_exceeded` | `DeadlineExceededError` | 服务端 / `Router` / 客户端超时或流 `idle` 超时 |
| `cancelled` | `CallCancelledError` | 调用方取消或去重主调用方断链 |
| `unavailable` | `UnavailableError` | `no_instances`、`instance_offline`、`circuit_open`、`router_draining`、`credential_source` |
| `resource_exhausted` | `ResourceExhaustedError` | `overloaded`、`frame_too_large` |
| `protocol_error` | `ProtocolError` | `flow_control_violation`、客户端 `invalid_response` / `invalid_output_item` |
| `internal` | `InternalError` | Handler 未捕获异常或服务端响应违反自身契约 |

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
    # 字段级校验失败详情（协议保证绝不回显敏感原始输入值）
    for v in err.violations:
        print(f"字段 '{v.path}' 校验失败（{v.code}）：{v.message}")
except UnauthenticatedError as err:
    print(f"鉴权或 E2E 失败（reason={err.reason}）")
except DeadlineExceededError as err:
    print(f"调用超时（source={err.source}，reason={err.reason}）")
except UnavailableError as err:
    print(f"服务不可用（reason={err.reason}，retryable={err.retryable}）")
except CredentialSourceError as err:
    print(f"凭据源配置错误：{err}")
```

完整的 `details.reason` 与 WebSocket 关闭码全表见[错误码与连接关闭码](protocol.md#错误码与连接关闭码)和[结构化 `details` 与 `reason` 全表](protocol.md#结构化-details-与-reason-全表)。
<!-- /mc:block -->

<!-- mc:block id="guide.ai-init" -->
---

## 10. AI 编程助手集成（`meshcall init`）

将 MeshCall 的自包含技能手册安装到你的仓库中，使 AI 编程助手熟悉严格契约编写、跨语言客户端生成及 CLI 探测调用：

```bash
# 默认（universal）：写入 .agents/skills/meshcall/SKILL.md 并更新 AGENTS.md
# 适用于 OpenAI Codex、Google Antigravity、OpenCode、Amp 及支持 AGENTS.md 的工具
meshcall init

# 指定特定助手（可重复传入，或用逗号分隔）：
meshcall init --agent universal  # .agents/skills/meshcall/SKILL.md + AGENTS.md
meshcall init --agent claude     # .claude/skills/meshcall/SKILL.md + CLAUDE.md
meshcall init --agent cursor     # .cursor/rules/meshcall.mdc + AGENTS.md
meshcall init --agent copilot    # .github/skills/meshcall/SKILL.md + .github/copilot-instructions.md
meshcall init --agent windsurf   # .windsurf/rules/meshcall.md + AGENTS.md
meshcall init --agent all        # 以上全部目标（包含 universal）
```

传入 `--agent` 时仅写入所列目标（如需保留 `.agents/`，请一并加上 `universal`）。重复执行 `meshcall init` 是幂等的，已被本地编辑的技能文件会被保留，除非传入 `--force`。
<!-- /mc:block -->
