<!-- mc:block id="arch.layers-diagram" -->
# 运行时架构设计

[English](../architecture.md) | **简体中文**

## 分层架构概览

```text
全栈服务定义（无网络传输依赖）：
  Python / Pydantic (@service) ----- 契约导出 ----------+
  TypeScript / Zod (@service) ------ 契约导出 ----------+--> 跨语言可移植契约 (.meshcall.json)
  Go (ServiceMeta / NewService) ---- WriteContract -----+       |
                                                                +--> python     (uv 包 / 模块)
                                                                +--> typescript (Yarn 包 / 单文件 .ts)
                                                                +--> go         (Go 客户端文件)
                                                                +--> swift      (Swift 6 客户端文件)
                                                                +--> kotlin     (Kotlin + Java *Async 文件)
                                                                +--> arkts      (HarmonyOS ArkTS 文件)

共享逻辑帧协议（meshcall/1）之上的 7 套运行时：
  全栈运行时：   Python (meshcall-py：默认 InlineLoop；isolate_handlers=True 时桥接至 WorkerLoop 工作线程)
                TypeScript Node (meshcall：MeshCallServer / MeshCallClient)
                TypeScript Web  (meshcall/web：WebSocketTransport / HttpTransport + WebMeshCallServer)
                Go              (meshcall-go：每次调用独立 goroutine)
  纯客户端运行时：Swift           (meshcall-swift：actor ClientCore)
                JVM             (meshcall-jvm：Kotlin 协程 + Java *Async，OkHttp WebSocket)
                ArkTS           (meshcall-arkts：严格 ArkTS Stage HAR，@kit.NetworkKit + @kit.CryptoArchitectureKit)
        |
        v
逻辑帧连接、双向条目信用额度（Credit）与按调用 FIFO 公平调度器（Fair Scheduler）
        |
        +---- Direct 直连 WebSocket（点对点，不经 Router）
        +---- Router 路由 WebSocket（ws(s)://、unix://、pipe://）---- Go meshcall-router（Registry / Auth / Tunnels / Endpoints）
        +---- Router HTTP v1 网关（http(s)://）---------------------- POST /v1/{service}/{method}（JSON 与 NDJSON）
```

- **契约层与网络传输解耦**：默认调用形态为一元调用（`unary`）。装饰器与构建器同时声明调用形态与语义——Python 的 `@query` / `@mutates` / `@stream`、TypeScript 的 `@query` / `@mutates` / `@stream`，以及 Go 的 `ServiceMeta` 结构体标签（`name:"..."`）配合 `WithMethodOptions` 或 `HandleUnary` / `HandleServerStream` / `HandleClientStream`——并将 `read_only`、`idempotent`、`destructive`、`description` 与 `deprecated` 写入跨语言可移植契约（`.meshcall.json`）。
- **参数即请求体**：业务参数打包为单个请求 JSON Schema 用于校验与传输，模型类型的参数只是该 Schema 中的一个字段。客户端流的入站迭代器排在所有普通业务参数之后。服务名自动规范化为包含且仅包含一个版本段（例如 `chat` → `chat.v0`）。
- **依赖注入参数自动剥离**：命名为 `logger` / 类型为 `RpcLogger`、命名为 `ctx` / `context` / 类型为 `RpcContext`（Go 为 `*Context`）、`@dependency` / `dependency()` / Go `Dependency(...)` 以及 `meta("key")` / Go `Meta[T]` 均在服务端按调用解析，不会出现在生成客户端的参数列表中。
- **逻辑帧与底层传输解耦**：运行时核心仅处理逻辑帧（`meshcall/1`），无需关心底层是 Direct 直连还是经由 `meshcall-router` 路由转发。连接建立、角色握手、TCP 与本地端点绑定（Python `unix_path=` / `pipe=`、TypeScript `unixPath` / `pipe`、Go `unix:///path` / `pipe://NAME`）、HTTP v1 映射以及服务注册全部封装在传输驱动层内。
- **双向流调用（`duplex`）是受限的最后手段**：必须显式启用并提供非空 `reason`——Python 使用 `@mutates(reason=…)` 与 `DuplexChannel[In, Out]`，TypeScript 使用 `@mutates({ reason, streamInput, streamOutput })` 与 `DuplexChannel<In, Out>`，Go 使用 `HandleDuplex` 与 `*Channel[In, Out]`（或反射方法的 `*DuplexChannel[In, Out]`）。Handler 通过通道迭代输入并发送输出，不返回结果值；该调用从不重试、不去重，也无法通过 HTTP 调用。详见[双向流调用](protocol.md#双向流调用)。
<!-- /mc:block -->

<!-- mc:block id="arch.four-layer-api" -->
## 四层公开 API 与 7 运行时能力矩阵

MeshCall 将每套运行时按严格职责边界划分为四层：

| 层级 | 职责 | Python（`meshcall-py`） | TS Node（`meshcall`） | TS Web（`meshcall/web`） | Go（`meshcall-go`） | Swift（`meshcall-swift`） | JVM（`meshcall-jvm`） | ArkTS（`meshcall-arkts`） |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| **第 1 层** | 服务与契约定义 + 底层线级原语 | `@service`、`@query`、`@mutates`、`@stream`、`@dependency`、`meta`（`RpcServer`、`ClientBase`） | `@service`、`@query`、`@mutates`、`@stream`、`dependency`、`meta`（`MeshCallServer`、`MeshCallClient`） | `@service`、`@query`、`@mutates`、`@stream`、`dependency`、`meta`（`WebMeshCallServer`、`WebSocketTransport`、`HttpTransport`） | `ServiceMeta`、`NewService`、`Handle*`、`Dependency`、`Meta[T]`（`Server`、`Client`） | 客户端线级核心（`ClientCore`、`MeshCallRPC`） | 客户端线级核心（`MeshCallClient`、`MeshCallRpc`） | 客户端线级核心（`ClientCore`、`MeshCallRpc`） |
| **第 2 层** | 端点拓扑与本地子进程 Router | `Router`、`LocalRouter` | `Router`、`LocalRouter` | `Router`（无 `LocalRouter`） | `NewRouter`、`NewLocalRouter`、`StartLocalRouter` | `Router`（无 `LocalRouter`） | `Router`（无 `LocalRouter`） | `Router`（无 `LocalRouter`） |
| **第 3 层** | 网格运行时（复用连接、内置服务、挂载与生命周期） | `Mesh`（`mount`、`run`、`serve`、`drain`、`registry`、`auth`、`tunnels`） | `Mesh`（`mount`、`serve`、`startServing`、`drain`、`registry`、`auth`、`tunnels`） | `Mesh`（`mount`、`serve`、`startServing`、`drain`、`registry`、`auth`、`tunnels`） | `Mesh`（`Mount`、`Run`、`Serve`、`StartServing`、`Drain`、`Registry()`、`Auth()`、`Tunnels()`） | `Mesh`（`connect`、`checkConnection`、`close`、`auth`、`tunnels`） | `Mesh`（`connect`、`checkConnection`、`close`、`registry`、`auth`、`tunnels`） | `Mesh`（`connect`、`checkConnection`、`close`、`registry`、`auth`、`tunnels`） |
| **第 4 层** | 生成的强类型服务客户端 | `<Service>Client(mesh)` | `new <Service>Client(mesh)` | `new <Service>Client(mesh)` | `New<Service>Client(mesh)` | `<Service>Client(mesh)` | `<Service>Client(mesh)` | `new <Service>Client(mesh)` |

### 各层职责说明

1. **第 1 层（服务定义与线级原语）**：服务定义只声明业务契约，不引入网络地址或传输状态。底层线级原语位于 `Mesh` 之下，供点对点直连测试与自定义驱动使用。
2. **第 2 层（`Router` 与 `LocalRouter`）**：
   - `Router` 是纯端点描述对象，执行零 I/O。无参构造时（Python、TS Node、Go），自动读取 `MESHCALL_ROUTER_URL`（默认 `ws://127.0.0.1:8765`）。支持传入单个或多个 URL（`ws(s)://`、`http(s)://`、`unix://`、`pipe://`），或系统本地端点参数（`unix_path` / `unixPath` / `WithUnixSocket`、`pipe` / `WithPipe`）。
   - `LocalRouter` 显式管理本机 `meshcall-router` OS 子进程生命周期（Python `async with LocalRouter(port=0) as router:`、TS Node `await using router = await LocalRouter.start({ port: 0 })`、Go `StartLocalRouter(ctx, WithPort(0))`），并暴露 `.url`、`.http_url`（`httpUrl` / `HTTPURL()`）、`.bound_port`（`boundPort` / `BoundPort()`）、`.pid`（`PID()`）与 `.is_running`（`isRunning` / `IsRunning()`）。`Router` 与 `Mesh` 绝不会隐式拉起后台子进程。
3. **第 3 层（`Mesh`）**：
   - **自动传输选择**：`Mesh` 根据 `Router` 的 URL Scheme 自动选择 WebSocket（`ws(s)://`、`unix://`、`pipe://`）或 HTTP v1（`http(s)://`）。
   - **连接复用与内置 Router 服务**：任意数量的生成客户端共享同一 `Mesh` 的底层连接。内置 Router 服务以子命名空间挂在 `Mesh` 上：
     - `.registry`：`list()`、`describe(service)`（`meshcall.router.v1.Registry`；Swift 未提供）。
     - `.auth`：`meshcall.router.v1.AuthService` 的全部 5 个方法——`whoami`、`issue_token` / `issueToken` / `IssueToken`、`revoke_token` / `revokeToken` / `RevokeToken`、`renew_token` / `renewToken` / `RenewToken` 以及 `list_tokens` / `listTokens` / `ListTokens`。**注意**：Swift 与 ArkTS 仅提供 `auth.whoami()`；JVM 的内置客户端仅提供 Kotlin `suspend` 方法（无 Java `*Async` 包装）。
     - `.tunnels`：`open`、`revoke`、`list`（`meshcall.router.v1.TunnelService`）。
   - **服务挂载与生命周期**：`mesh.mount(*services, ...)` / `mesh.Mount(...)` 将本地服务挂载到 WebSocket `Mesh`。`mesh.run()` / `mesh.Run()` 阻塞运行直到收到 `SIGINT` / `SIGTERM` 并优雅排空进行中的调用；`mesh.serve()` / `mesh.startServing()` / `mesh.StartServing(ctx)` 异步启动并在退出时排空；`mesh.drain()` / `mesh.Drain(ctx)` 显式触发排空。
4. **第 4 层（生成客户端与构造期绑定定向实例）**：
   - 生成客户端包装一个 `Mesh`，方法签名只包含业务参数。单次调用控制选项（`timeout` / `timeoutMs`、`idle_timeout`、`metadata`、`idempotency_key` / `idempotencyKey`、`instance`）不进入业务参数列表，而是通过 `with_options` / `withOptions` / `WithOptions`（或 TypeScript、Go、Swift、Kotlin 生成方法末尾的可选 options 参数）附加。
   - **全部 6 个代码生成目标统一采用构造期绑定定向实例**：标记了 `targeted: true` 的定向服务在构造客户端时绑定唯一目标实例，由编译器一次强制校验，单次调用选项不能改写目标实例：
     - Python：`ActorClient(mesh, instance="a")`
     - TypeScript：`new ActorClient(mesh, "a")`
     - Go：`NewActorClient(mesh, "a")`
     - Swift：`ActorClient(mesh, instance: "a")`
     - Kotlin：`ActorClient(mesh, "a")`
     - ArkTS：`new ActorClient(mesh, "a")`

### 7 运行时能力矩阵

下表每一项均按当前 7 套运行时源码核实，并显式标出跨运行时边界差异：

| 能力维度 | Python（`meshcall-py`） | TS Node（`meshcall`） | TS Web（`meshcall/web`） | Go（`meshcall-go`） | Swift（`meshcall-swift`） | JVM（`meshcall-jvm`） | ArkTS（`meshcall-arkts`） |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **最低运行时** | Python `>=3.11` | Node `>=20`（ESM；`await using` 需 Node `24+`） | 现代浏览器 / Edge（`WebSocket` + `fetch`） | Go `1.26.0` | Swift `6.0`（iOS `16+` / macOS `13+`） | JVM `11` / Android `minSdk 24` / Kotlin `2.1+` | HarmonyOS `5.0.0(12)`+（Stage ArkTS） |
| **角色** | Client + Server + `LocalRouter` | Client + Server + `LocalRouter` | Client + Server（`WebMeshCallServer`） | Client + Server + `LocalRouter` | 纯客户端 | 纯客户端（Kotlin + Java `*Async`） | 纯客户端 |
| **传输协议与帧上限** | `ws(s)` / `http(s)` / `unix` / `pipe` / Direct（默认 `64 MiB`） | `ws(s)` / `http(s)` / `unix` / `pipe` / Direct（默认 `64 MiB`） | `ws(s)`（Client + Server）/ `http(s)`（Client）（默认 `64 MiB`） | `ws(s)` / `http(s)` / `unix` / `pipe` / Direct（默认 `64 MiB`） | 仅 `ws(s)`（默认 `64 MiB`） | 仅 `ws(s)`（**出站帧上限 `16 MiB`**，受 OkHttp `OKHTTP_MAX_MESSAGE` 限制，尽管默认 `maxFrameSize` 为 `64 MiB`） | 仅 `ws(s)`（默认 `64 MiB`，基于 `@kit.NetworkKit`） |
| **集群 `Endpoints/list` 发现** | Client + Server | Client + Server | **仅 `WebMeshCallServer` 支持**（`WebSocketTransport` 客户端不做边缘发现） | Client + Server | Client | Client | Client |
| **动态凭据源（`CredentialSource`）** | WS + HTTP + Server | WS + HTTP + Server | WS + HTTP + Server | WS + HTTP + Server | 仅静态凭据 | 仅静态凭据 | WS 客户端（`CredentialSource`） |
| **内置 Router 客户端** | `registry`、`auth`（全 5 个）、`tunnels` | `registry`、`auth`（全 5 个）、`tunnels` | `registry`、`auth`（全 5 个）、`tunnels` | `Registry`、`Auth`（全 5 个）、`Tunnels` | `auth`（**仅 `whoami`**）、`tunnels`（**无 `registry`**） | `registry`、`auth`（全 5 个）、`tunnels`（**仅 Kotlin `suspend`**，无 Java `*Async`） | `registry`、`auth`（**仅 `whoami`**）、`tunnels` |
| **客户端拦截器** | **仅 WS**（HTTP 静默忽略） | **仅 WS**（HTTP 静默忽略） | **无**（仅 `WebMeshCallServer` 支持服务端拦截器） | **仅 WS**（HTTP 静默忽略） | 支持（返回 `Void`；含 `interceptor_skipped_next` 保护） | 支持（`ClientInterceptor`） | 支持（`ClientInterceptor`；含 `interceptor_skipped_next` 保护） |
| **OpenTelemetry** | `meshcall[otel]` | `meshcall/otel` | 无 | 无内置包 | 无 | 无 | 无 |
| **依赖注入（DI）** | 完整（`@dependency`、`meta`、退出栈） | 完整（`dependency`、`meta`、`DependencyScope`） | 完整（`dependency`、`meta`、`DependencyScope`） | 完整（`WithDependencies`、`Dependency`、`Meta[T]`） | 不适用 | 不适用 | 不适用 |
| **`meta()` 键名查找** | 不区分大小写（非保留键） | **区分大小写**（精确匹配） | **区分大小写**（精确匹配） | 不区分大小写（非保留键） | 不适用 | 不适用 | 不适用 |
| **可选非空字段传入 `null`** | **拒绝**（Pydantic 校验） | **视同未传**（`normalizeNullOptionals`） | **视同未传**（`normalizeNullOptionals`） | **拒绝**（Schema 校验） | 不适用 | 不适用 | 不适用 |
| **默认排空超时 `drain_timeout`** | `30s` | `30s` | `30s` | **`10s`**（`WithDrainTimeout`） | 不适用 | 不适用 | 不适用 |

线级规则见[可选字段 vs. 可空字段](protocol.md#可选字段-vs-可空字段)、[集群端点发现](protocol.md#集群端点发现)与[凭据源](protocol.md#凭据源)。
<!-- /mc:block -->

<!-- mc:block id="arch.di-and-binding" -->
## 依赖注入与请求绑定

### 按调用编译的 DI 与 `DependencyScope`

依赖注入在服务定义阶段完成编译（包含嵌套提供者与循环依赖检测），并在每次调用进入时创建全新作用域：

- **Python**：`@service` 为每个提供者构建 `DependencyPlan`，支持 `@dependency` 装饰的函数、默认参数写法（`user: str = current_user`）以及 `Annotated[T, dependency(provider)]`。同步与异步生成器提供者通过退出栈进入，确保 `yield` 之后（或 `finally` 块内）的清理代码在调用结束时必定执行——无论成功、异常还是取消（例如 [`best-practice/src/best_practice/service.py`](../../best-practice/src/best_practice/service.py) 中“成功提交、失败回滚”的事务依赖）。
- **TypeScript（Node 与 Web）**：`dependency(provider, { inject })` 与 `meta("key", options)` 在注册阶段校验循环依赖，并在每次调用时通过独立的 `DependencyScope` 解析。
- **Go**：`WithDependencies(...)` 按 Go 类型 `T` 注册 `Dependency(...)` 提供者与 `Meta[T]` 提取器（接收元数据键名与 `MetaOption`）。反射 Handler 中命中注册表的参数类型会自动注入；提供者返回的可选清理函数会在调用作用域关闭时按 LIFO 顺序执行。

按调用作用域的不变量：

1. **每次调用最多执行一次**：同一调用作用域内每个提供者最多执行一次并缓存结果，依赖同一提供者的多个参数共享同一个实例。
2. **元数据优先解析**：`meta()` / `Meta[T]` 在任何普通依赖提供者执行**之前**解析，缺失或非法元数据会快速失败，避免白白获取数据库连接或开启事务：
   - Python 与 TypeScript 返回 `invalid_argument`（`source: "server"`），附带 `reason: "missing_metadata"` 或 `reason: "invalid_metadata"` 以及脱敏的 `details.violations`。
   - Go 返回 `invalid_argument`（`source: "server"`），附带 `reason: "metadata"` 与 `details.header`。
3. **键名大小写差异**：Python 与 Go 对非保留元数据键执行大小写不敏感查找，同时对保留的 `meshcall-*` 键坚持精确小写匹配（防止调用方伪造 `MESHCALL-*`）。**TypeScript `meta()` 对 `context.metadata[key]` 执行精确的区分大小写查找**——务必与调用方发送的键名大小写保持一致（推荐统一小写）。详见[依赖注入元数据错误与跨运行时查找差异](protocol.md#依赖注入元数据错误与跨运行时查找差异)。
4. **从契约中剥离**：所有注入参数都会在导出请求 Schema 时被剔除，生成客户端只暴露业务参数。

### 三种请求绑定模式与 1:1 生成签名

每个方法契约保存一份请求 JSON Schema。TypeScript 方法装饰器支持三种绑定模式，Python 与 Go 则从 Handler 签名推导出等价 Schema：

| 绑定模式 | TypeScript 声明方式 | Handler 接收形态 | Python / Go 等价形态 |
| --- | --- | --- | --- |
| `request_object` | 显式 `request: Schema`（默认） | 单个解析后的请求对象 | 多字段请求模型 |
| `positional` | `input: { a: z.string(), b: z.int() }`（无参时 `input: {}`） | 按声明顺序接收位置参数 `a, b` | 按签名顺序提取的非注入参数 |
| `single_schema` | `input: SomeSchema` | 作为单个 `SomeSchema` 值接收，不拆包 | 单个模型类型参数保持完整 |

Go 反射服务使用 `ctx` 之后、剔除已注册依赖类型后的导出方法参数构建请求 Schema，指针与 `omitempty` 字段视为可选。代码生成器（`meshcall generate`）读取 Schema 的属性顺序与参数名，并在全部 6 个目标语言（`python`、`typescript`、`go`、`swift`、`kotlin`、`arkts`）中 1:1 镜像。客户端流方法将入站流迭代器追加在最后；单次调用控制选项（`with_options` / 尾部 options）绝不混入业务参数列表。
<!-- /mc:block -->

<!-- mc:block id="arch.execution-loops" -->
## 执行模型与访问日志仲裁

### 7 运行时执行模型

- **Python（`meshcall-py`）**：
  - **默认内联执行（`InlineLoop`）**：`RpcServer` 在调用 `await server.start()`、`mesh.serve()` 或 `mesh.run()` 的同一事件循环上运行 Handler——该循环同时负责 WebSocket 帧收发、调用状态机、截止时间、取消传播、条目信用额度以及终止帧仲裁。因此 Handler 可以直接使用绑定在该循环上的应用级异步客户端、连接池和锁（`asyncpg`、`redis.asyncio`、`httpx`、另一个 `Mesh`）。切勿同步阻塞该循环，阻塞操作请使用 `asyncio.to_thread` 移出。
  - **按需工作线程隔离（`WorkerLoop`）**：传入 `RpcServer(isolate_handlers=True)`、`mesh.serve(isolate_handlers=True)` 或 `mesh.run(isolate_handlers=True)` 后，Pydantic 请求校验、Handler、响应校验与流迭代都会在独立后台线程的常驻工作事件循环上运行，两个循环通过线程安全 Future 桥接。某个 Handler 同步阻塞时只会拖慢工作线程任务，不会阻塞 RPC 循环执行截止时间、心跳保活或处理其他连接；代价是绑定在应用主循环上的异步资源不能在隔离 Handler 内使用。
- **TypeScript Node（`meshcall`）**：`MeshCallServer` 与 `MeshCallClient` 运行在 Node.js 单线程事件循环上（Handler 必须保持非阻塞）。Direct 直连与 Router 路由共用同一套会话、信用窗口、公平调度器与 Ajv/Zod Schema 校验栈，覆盖 TCP（`ws(s)://`）、本地传输（`unixPath` / `pipe`）与 HTTP v1（`http(s)://`）。若 `Router` 为 `http(s)://` 或隧道凭据，`mesh.mount()` 会立即抛出 `TypeError`。
- **TypeScript Web（`meshcall/web`）**：浏览器与 Edge 兼容包，提供 `WebSocketTransport`（`ws(s)://` 客户端，支持全 4 种调用形态、隧道与 E2E）、`HttpTransport`（基于 `fetch` 的 `http(s)://` 客户端，支持一元、服务端流与客户端流）以及 `WebMeshCallServer`（允许在浏览器标签页内通过 `ws(s)://` 挂载并暴露 `@service` 服务）。与 Node `meshcall` 的精确差异：
  - `mesh.mount()` 仅在本地记录服务，不会立即拒绝 `http(s)://`；在 `http(s)://` 或隧道 `Mesh` 上调用 `mesh.startServing()` 或 `mesh.serve()` 时才会抛出 `TypeError`。
  - 禁止传入 `credentials`（账号密码）选项并会直接抛出 `TypeError`，确保账号密码留在服务端；请改传 `{ token }` 或 `{ tunnel }`。
  - 不提供客户端拦截器（仅 `WebMeshCallServer` 支持服务端拦截器），且集群 `Endpoints/list` 发现仅在 `WebMeshCallServer` 上运行。
- **Go（`meshcall-go`）**：每次调用在独立的 goroutine 中执行，Handler 接收内嵌 `context.Context` 的 `*meshcall.Context`，在超时、`call.cancel` 或断链时自动取消。端点支持 `ws(s)://`、`http(s)://`、`unix:///path` 与 `pipe://NAME`。
- **Swift（`meshcall-swift`）**：基于 Swift 6 `actor ClientCore`，在严格的 `Sendable` 并发隔离下串行管理连接状态、活跃调用表、流控信用、心跳定时器、E2E 会话与重连调度，底层使用 `URLSessionWebSocketTask`。
- **JVM（`meshcall-jvm`）**：基于 Kotlin 协程结构化并发与共享 OkHttp WebSocket 传输，同时为 Java 调用方生成返回 `CompletableFuture` 的 `*Async` 包装方法。
- **ArkTS（`meshcall-arkts`）**：严格 ArkTS 单线程事件循环 `ClientCore`，通过串行异步加密链（`sealChain`）保证 E2E 帧序，底层使用 `@kit.NetworkKit` WebSocket 与原生 `@kit.CryptoArchitectureKit` 密码学库。

7 套运行时共用同一个 Go `meshcall-router`；`LocalRouter` 在 Python、TypeScript Node 与 Go 中将其作为本地子进程拉起。详见 [Router 架构与运维参考](router.md)。

### 单一仲裁点访问日志（Access Log）

访问日志由 RPC 循环在**唯一的终止帧仲裁点**输出，确保在最终状态落定之后记录：

- 每次调用——即使流式调用的正常结束与取消信号发生竞态——都保证**且仅输出一条**访问日志，包含 `service.method`、`status`、`duration_ms` 与 `call_id`。
- 日志级别映射：
  - `INFO`（或配置的访问日志级别）：调用成功。
  - `WARNING`：调用方原因导致的失败（`invalid_argument`、`cancelled`、`permission_denied`、`unauthenticated`、`method_not_found` 等）。
  - `ERROR`：服务端内部错误或协议故障（`internal`、`protocol_error`）。
- 未知方法与重复 `call_id` 帧由于不会创建调用对象，直接在 `call.open` 拒绝点记录。
<!-- /mc:block -->

<!-- mc:block id="arch.flow-and-ownership" -->
## 调用所有权、流控调度与生命周期

### 调用 ID 所有权与路由

- 客户端为每次调用生成全局唯一的 UUID `call_id`。
- Direct 服务端按连接维护活跃调用表。
- Router 维护全局路由表，将每个 `call_id` 固定绑定到其客户端连接与选定的单个服务实例。路由创建时递增该实例的 `inflight` 并发计数，并在收到终止帧（`call.result`、`call.error`、`call.cancel`）或任意一侧断链时**精确回收一次**。
- Router 转发流数据时不解码业务载荷；`sticky` 粘性负载均衡是唯一读取声明请求字段的策略。

### 双向独立条目信用额度与 Router 流控执行

客户端到服务端（`client`）与服务端到客户端（`server`）两个方向维护各自独立的条目信用额度（Item Credit）：

1. 接收端初始授予 **16 个条目**的窗口额度，业务代码每消费 1 个条目便自动发送 `stream.window` 补充 1 个信用额度。
2. 生产端在额度归 `0` 时暂停发送；输入泵最多允许预取 **1 个条目**，以便无需额外授信即可提前感知迭代器耗尽。
3. **Router 过载防护**：Router 在转发 `stream.window` 与 `stream.item` 时实时核算每个调用的信用额度。若生产端超出已授信用，Router 立即以 `protocol_error`（`reason: "flow_control_violation"`）终止该调用，绝不无限缓冲超发帧。
4. 由于流条目已由接收端信用按调用约束，Router 的每连接发送队列（Outbox）只需按**字节数**设上限（`--outbox-size`，默认 `256 MiB`，每条排队帧计 `512 B` 开销），无需按固定帧数截断。详见[流方向与流量控制](protocol.md#流方向与流量控制)。

### 按调用 FIFO 公平轮转调度器

每条连接的发送队列采用**按 `call_id` 维护 FIFO、跨调用 Round-Robin 轮转的公平调度器**：

- 优先控制帧（`call.cancel`、`stream.window`、`ping` / `pong`）**仅当位于所属调用队列队首时**获得优先发送权。
- 优先帧**绝不会超越同一调用此前排队的帧**（例如 `call.cancel` 或 `stream.window` 绝不会抢在同一调用已入队的 `call.open` 之前发出）。
- 普通数据帧按 `call_id` 公平轮转发送，防止单个高吞吐流饿死同一连接上的其他并发调用。详见[发送队列调度与写超时](protocol.md#发送队列调度与写超时)。

### 服务端生命周期与优雅排空

1. **状态机（`IDLE` → `STARTING` → `RUNNING`）**：`RpcServer.start()` 冻结服务注册并获取带代数标记（generation-tagged）的独占 Driver 绑定；启动阶段任何失败都会回滚到 `IDLE` 并释放绑定。
2. **代数安全**：`stop()` 先关闭 Driver 再释放绑定，防止旧代数残留任务向新一轮建立的连接写帧。
3. **优雅排空（`drain()`）**：`mesh.drain()` / `mesh.Drain(ctx)` 或 `stop(drain=True)` / `close({ drain: true })` 先向 Router 发送 `server.drain`（或停止接收 Direct 新调用），在 `drain_timeout`（Python、TS Node、TS Web 默认 **`30s`**；Go `WithDrainTimeout` 默认 **`10s`**）内等待进行中的调用正常结束而不使其失败，随后断开连接。
4. **信号接管**：`mesh.run()` / `mesh.Run()` 将 `SIGINT` / `SIGTERM` 绑定到同一条优雅排空路径后再退出进程。
<!-- /mc:block -->

<!-- mc:block id="arch.failure-security-boundaries" -->
## 故障、超时与安全边界

### 脱敏结构化错误与类型化子类

- 未捕获的业务异常统一转换为脱敏的 `internal` 错误，完整堆栈仅写入服务端本地日志。
- 客户端将所有标准协议错误码通过 `MeshCallError.from_code` / `fromCode`（JVM 为 `MeshCallException` 子类，Swift 为 `MeshCallError`）映射为类型化子类（`InvalidArgumentError`、`MethodNotFoundError`、`UnauthenticatedError`、`PermissionDeniedError`、`DeadlineExceededError`、`CallCancelledError`、`UnavailableError`、`ResourceExhaustedError`、`ProtocolError`、`InternalError`）。未知业务错误码保留为基类错误，并通过 `error.source` 与 `error.reason` 读取对应 `details` 字段。详见[错误码与连接关闭码](protocol.md#错误码与连接关闭码)。
- **帧错误归属与帧大小上限**：来自客户端、且携带非空 `call_id` 与 `kind` 的畸形帧仅使该调用以 `protocol_error` 失败；无法归属或来自服务端的畸形帧会直接关闭连接。超长帧使发送方调用以 `resource_exhausted` 失败（注意 JVM 受 OkHttp 限制，出站上限为 `16 MiB`）。

### 6 运行时双向契约校验机制

- **服务端入站**：请求或客户端流条目校验失败时返回 `invalid_argument`（`source: "server"`，附带含 `path`、`code`、`message` 的 `details.violations`，**绝不回显被拒绝的原始输入值**）。
- **服务端出站**：返回值或服务端流条目违反自身契约时返回 `internal`（`reason: "invalid_response"` 或 `reason: "invalid_output_item"`），详细违规仅记入服务端日志。
- **客户端入站**：客户端按本地类型或 Schema 校验响应与流条目，不匹配时立即在本地抛出 `protocol_error`（`source: "client"`，`reason: "invalid_response"` 或 `reason: "invalid_output_item"`）：
  - **Python**：Pydantic 模型校验。
  - **TypeScript（Node 与 Web）**：Ajv / Zod 编译的 JSON Schema 校验（生成客户端传入 `responseSchema` / `itemSchema`）。
  - **Go**：`json.Unmarshal` 与 Schema/类型校验。
  - **Swift**：`Codable` 解码校验。
  - **JVM**：`kotlinx.serialization` 解码校验。

### 三层相对截止时间、空闲超时与心跳保活

- **三层相对截止时间**：超时以相对毫秒数 `timeout_ms` 传输（无需跨机时钟同步），各层按各自单调时钟依次兜底：服务端（`timeout_ms`）→ Router（`timeout_ms + 500ms`）→ 客户端（`timeout_ms + max(1s, 10%)`，本地失败时标注 `details.source = "client"`）。详见[超时控制](protocol.md#超时控制)。
- **流空闲超时（`idle_timeout_ms`）**：仅由**消费方**执行——服务端流停顿时客户端发 `call.cancel`；客户端流停顿时服务端返回 `call.error`（`deadline_exceeded`，`source: "server"`，`reason: "idle"`；服务端禁止发 `call.cancel`，否则 Router 会以 `1008` 关闭连接）。
- **心跳保活与移动端前台探活**：发起连接的一侧每 **`15s`** 发送协议 `ping`，若 **`10s`** 未收到 `pong` 则断链；接受连接的一侧在连接静默 **`45s`** 后断开。移动端运行时（Swift 与 JVM）额外提供 `checkConnection(timeout)`（默认 **`3s`**，Java 为 `checkConnectionAsync`），用于在应用切回前台时立即探测休眠连接。详见[心跳保活](protocol.md#心跳保活)。

### 容量限制、熔断、重试、重连与集群故障转移

- **并发上限与熔断器**：`max_inflight` 限制单实例并发数，服务端超限时返回 `resource_exhausted`（`reason: "overloaded"`），Router 会主动绕开满载实例。Router 的实例级熔断器在连续 `5` 次 `internal`、`unavailable` 或 Router 侧超时失败后熔断 `10s`，随后放行 1 次半开探测调用。
- **内置 `RetryPolicy`**：位于客户端拦截器链最外层。默认值：**`3` 次尝试**、**`100ms` → `2s`** 指数退避（`2x`，`±20%` 抖动），仅在 `retryable: true` 且错误码为 `unavailable` 或 `resource_exhausted`，同时方法契约标记 `idempotent` 或调用携带 `idempotency_key` 时重试一元调用。各次尝试共享调用超时，最终错误记录 `details.attempts`。流式与双向流调用从不重试。详见[幂等键与重试策略](protocol.md#幂等键与重试策略)。
- **`ReconnectPolicy`**：默认值：**`100ms` → `30s`**（`2x`，`±20%` 抖动，无限次尝试）。连接断开会立即失败本地所有活跃调用（绝不自动重放调用）。客户端在下次调用时按退避懒重连，最多等待该调用的超时；Router 模式服务端保持 `RUNNING` 并在后台持续重连重新注册（且在每个配置的 Router 上各保持一份注册）。
- **集群 `Endpoints/list` 故障转移**：节点定期调用 `meshcall.router.v1.Endpoints/list`（刷新间隔仅钳制为 **`>= 1s`**，默认 `60s`，无上限）。故障转移时严格按顺序尝试候选端点：**发现的其他边缘节点优先 → 非当前静态配置 URL → 当前失败节点垫底**，且绝不将 `wss://` 降级为明文 `ws://`。（在 `meshcall/web` 中仅 `WebMeshCallServer` 运行端点发现，`WebSocketTransport` 客户端不运行。）

### `CredentialSource`、隧道与端到端加密

- **`CredentialSource` 刷新一次语义**（Python、TS Node、TS Web、Go 支持；Swift 与 JVM 仅支持静态凭据）：
  - 在每次建连、重连与 HTTP 请求前调用。
  - 遇到鉴权拒绝（`4401`、HTTP `401` 或 `unauthenticated`）时，运行时会**再调用一次**凭据源获取新凭据并重试握手或请求一次。
  - 若凭据源返回了错误类型的凭据（例如令牌源返回隧道凭据 `mtun_`，或 `mtun_e2e.` 与 `e2e_key` 不一致），立即抛出不可重试的 `CredentialSourceError`。
  - 若凭据源自身抛出瞬时异常或返回空值，运行时抛出可重试的 `unavailable`（`source: "client"`，`reason: "credential_source"`）。
- **隧道（`meshcall.router.v1.TunnelHost`）与 E2E Noise 加密封装**：
  - 服务实例通过 `TunnelHost` 同意要约将服务接入隧道，并在 Handler 的 `ctx.tunnel`（Go 为 `ctx.Tunnel`）中读取 Router 验证过的隧道身份。
  - 加密隧道在客户端与实例之间直接完成 Noise 握手，Router 仅转发密文：支持 `Noise_NK_25519_AESGCM_SHA256`（`NK`，公钥固定 `e2e_key`）、`Noise_IK_25519_AESGCM_SHA256`（`IK`，双向客户端认证）以及 `Noise_IKpsk2_25519_AESGCM_SHA256`（`IKpsk2`，一次性 PSK 客户端配对）。
  - 会话维护 **`1024` 槽位**的重放窗口（仅在 AEAD 验签通过后推进），并通过 `ctx.e2e`（Go 为 `ctx.E2E`）向 Handler 暴露已认证对端身份。
  - 若实例重启丢失会话状态并返回 `unauthenticated`（`reason: "e2e_session_unknown"`），客户端仅关闭收到该错误的连接/会话、重新握手，并**对一元调用自动重试一次**（流式调用直接失败）。
  - 配对失败明确区分：未知、已消耗或过期的 `pairing_id` 返回 `unauthenticated`（`reason: "pairing_unknown"`），与密码学校验失败或错误 PSK（`reason: "e2e_handshake_failed"`）严格分离。详见[隧道](protocol.md#隧道)与[端到端加密](protocol.md#端到端加密)。
<!-- /mc:block -->

<!-- mc:block id="arch.contract-warnings" -->
## 契约告警与严格模式

MeshCall 将契约静态检查分为两级：

1. **硬性错误（导入或定义期直接抛出 `ContractError` / `Error`）**：服务名格式非法、参数缺少类型标注、声明形态与推导形态冲突、同时标注 `read_only` 与 `destructive`，以及违反双向流规则（必须显式提供非空 `reason`、无返回值、不能标注 `idempotent` 或 `read_only`）。
2. **质量告警（`W001`、`W002`、`W003`、`W005`、`W006`）**：每条告警均带稳定编号、可执行修复建议（`hint`）与显式静默方式。（`W004` 有意留空，未被使用。）

| 编号 | 检查项 | 修复或显式静默方式 |
| --- | --- | --- |
| `W001` | 服务或方法缺少描述（Python docstring / Go `Describe`/`Doc`） | 补充描述，或显式传 `description=""` / `Describe("")` / `Doc("")` |
| `W002` | 方法名看似写操作（`create_*`、`update_*`、`delete_*`、`send_*` 等）但无读写语义注解 | 使用 `@mutates` / `@query`，或声明 `idempotent`、`read_only`、`destructive` 之一 |
| `W003` | 注解与方法名语义矛盾（写方法标 `read_only`，或读方法标 `destructive`） | 修正方法名或修正注解 |
| `W005` | 标注了 `deprecated` 但未指明替代方案 | 填写替代说明，例如 `deprecated="use v2"`（或 `deprecated="no replacement"`） |
| `W006` | 在 `targeted` 定向服务上配置了 `sticky` 负载均衡（Router 会忽略） | 移除 `sticky` 或移除 `targeted` |

### 告警触发时机与控制方式

- **TypeScript（编译期）**：`@service`、`@query`、`@mutates` 与 `@stream` 的类型定义将 `description` 设为必填字段（传 `""` 表示有意留空），缺失描述直接在编译期报错而不走 `W001`。
- **Python（导入期）**：`@service` 对每条发现触发 `warnings.warn(MeshCallWarning)`；`pytest` 会收集它们，`python -W error::meshcall.MeshCallWarning` 可直接将其升级为错误。
- **三套全栈运行时（服务启动时）**：服务启动时输出一行汇总日志（Go 在 `NewServer` 内输出）。
- **严格模式**：设置 `MESHCALL_STRICT=1`（亦接受 `true` / `yes` / `on`），或传入 `mesh.mount(svc, strict=True)`（Python）、`mesh.mount(svc, { strict: true })`（TypeScript）、`mesh.Mount(svc, meshcall.WithStrict(true))`（Go），都会将所有未忽略的告警升级为致命错误。
- **全局按编号忽略**：通过 `MESHCALL_IGNORE_WARNINGS=W001,W002` 忽略指定编号。
- **无副作用纯检查 API**：可在测试或自定义 CI 脚本中直接调用 Python `lint_contract(contract)`、TypeScript `lintService(definition)` 或 Go `meshcall.LintService(service)` 获取告警列表。
<!-- /mc:block -->

<!-- mc:block id="arch.interceptors-otel" -->
## 拦截器与可观测性

### 洋葱模型拦截器

拦截器包裹**整个调用生命周期**（不介入单个流条目），列表中第一个拦截器位于最外层：

- **服务端拦截器**：
  - 挂载方式：`mesh.mount(svc, interceptors=[...])`（Python）、`mesh.mount(svc, { interceptors })`（TypeScript Node 与 `meshcall/web` `WebMeshCallServer`）、`mesh.Mount(svc, meshcall.WithServerInterceptors(...))`（Go）。
  - 执行时机：在请求校验通过后、与 Handler 在同一事件循环/goroutine 上执行。Python 签名为 `(ctx, request, call_next)`，其中 `call_next()` 为**零参调用**（`await call_next()`）。`call_next()` 直到整个调用（含所有流条目）完成后才返回。抛出/返回 `MeshCallError` 可短路调用；`ctx.set_trailer()` / `ctx.SetTrailer()` 附加尾部元数据；`ctx.metadata` 携带请求元数据。访问日志位于拦截器链之外，因为最终权威状态只有在写入终止帧时才确定。
- **客户端拦截器**：
  - 挂载方式：`Mesh(router, interceptors=[...])`（Python）、`new Mesh(router, { interceptors })`（TypeScript Node）、`meshcall.NewMesh(router, meshcall.WithClientInterceptors(...))`（Go）、`Mesh(router, ..., interceptors: [...])`（Swift）、`MeshOptions(interceptors = listOf(...))`（JVM）。
  - 执行时机：`RetryPolicy` 始终位于用户拦截器最外层。每个拦截器接收调用 `info`（服务名、方法名、调用形态及可修改的超时/元数据选项）与 `call_next` / `next`。一元与客户端流调用在 `call_next` 返回后填充 `info.trailers`；服务端流与双向流在迭代完成后通过 `.trailers` 读取。
  - **Swift `Void` 返回拦截器保护**：Swift 的 `ClientInterceptor` 返回 `Void`（`@Sendable (ClientCallInfo, ClientCallNext) async throws -> Void`），在 `try await next(info)` 前后修改 `info`。若拦截器既未调用 `next` 也未抛出错误就直接返回，Swift 会以 `internal`（`source: "client"`，`reason: "interceptor_skipped_next"`）使该调用失败。
- **HTTP 与浏览器端不走客户端拦截器说明**：
  - **Python、TypeScript Node 与 Go 的 HTTP 传输（`http(s)://`）目前会静默忽略客户端拦截器**——客户端拦截器仅在 WebSocket 传输（`ws(s)://`、`unix://`、`pipe://`、Direct）上生效。
  - **`meshcall/web` 不提供客户端拦截器**，仅在 `WebMeshCallServer` 上支持服务端拦截器。

### OpenTelemetry 与 Router Prometheus 指标

- **OpenTelemetry（仅 Python 与 TypeScript Node 内置）**：
  - Python：安装 `meshcall[otel]`，使用 `meshcall.otel.client_interceptor()` 与 `meshcall.otel.server_interceptor()`。
  - TypeScript Node：从 `meshcall/otel` 导入 `otelClientInterceptor()` 与 `otelServerInterceptor()`（`@opentelemetry/api` 为可选 peer dependency；Node 需由 OpenTelemetry Node SDK 注册上下文管理器）。
  - 链路传播：W3C `traceparent` 与 `tracestate` 随标准调用元数据透传，链路可跨语言、穿透 Router 延续——Router 原样转发元数据且自身零 OpenTelemetry 依赖。
  - 指标与 Span 规范：Span 名为 `service/method`，属性包含 `rpc.system = "meshcall"`、`rpc.service`、`rpc.method` 与 `rpc.meshcall.error_code`；指标按服务、方法、错误码与调用侧统计 `meshcall.calls` 与 `meshcall.call.duration`。服务端 Span 覆盖完整调用；客户端 Span 覆盖完整的一元/客户端流调用，对服务端流仅覆盖打开阶段。
  - **其他运行时**：Go、`meshcall/web`、Swift 与 JVM **均无内置 OpenTelemetry 包**；如有需要可在自定义拦截器中读写 `traceparent` / `tracestate` 元数据（注意上述 HTTP 与 `meshcall/web` 客户端拦截器限制）。
- **Router Prometheus 指标**：Router 在独立监听地址上暴露 Prometheus 指标（`--metrics-listen 127.0.0.1:9464`），绝不暴露在公开 RPC 端口上；详见 [Prometheus 指标](router.md#prometheus-指标)。
<!-- /mc:block -->

<!-- mc:block id="arch.conformance" -->
## 一致性测试套件与跨语言互操作

MeshCall 通过两条可执行一致性测试轨道外加跨语言生成客户端测试验证各运行时行为一致：

1. **服务端一致性测试（[`meshcall-router/conformance/FIXTURE.md`](../../meshcall-router/conformance/FIXTURE.md)）**：
   - 在进程内启动真实的 Go Router，拉起被测语言的服务端 Fixture（`meshcall-py/conformance/fixture.py`、`meshcall-ts/conformance/fixture.ts` 或 `meshcall-go/conformance/fixture`），以脚本化原始协议帧验证：注册格式、一元往返、错误透传、双向条目信用窗口（含耗尽时 1 条目预取）、服务端 `timeout_ms` 与 `idle_timeout_ms`、取消传播、元数据与尾部元数据、心跳保活、Router 重启后自动重注册、优雅排空、隧道与 E2E 加密。
   - 通过 `meshcall-conformance --fixture "<fixture 命令>"` 在 TCP 与本地传输（`--transport tcp` 与 `--transport local`）上分别运行。`scripts/check.sh conformance` 会在两种传输上运行全部三个 Fixture（CI 同样执行）。
2. **客户端一致性测试（[`meshcall-router/conformance/CLIENTS.md`](../../meshcall-router/conformance/CLIENTS.md)）**：
   - 面向纯客户端运行时（`meshcall-swift`、`meshcall-jvm`、`meshcall-arkts` 及所有注册在 `ClientRuntimes` 中的运行时），通过 `meshcall-conformance env --fixture "<fixture 命令>"` 启动共享测试环境（默认使用 Go Fixture，前置可编程 TCP 代理，支持通过 stdin 发送 `restart_router`、`pause_router`、`resume_router`、`restart_fixture`、`stop_fixture`、`start_fixture` 与 `stop` 命令制造网络与进程故障）。
   - `meshcall-router/conformance/clients.go` 定义了全部 **42 项 `ClientScenarios`**，覆盖一元调用、契约校验、重试、定向调用、流控信用、取消、截止时间、心跳探活、重连、集群端点发现、隧道以及 E2E `NK`/`IK`/`IKpsk2` 配对与恢复。
   - 各运行时在对应测试上标注 `// conformance-scenario: <id>`；`go test ./conformance`（及 CI）中的 `TestClientRuntimesCoverEveryScenario` 会校验每个已注册运行时均已覆盖或显式说明跳过原因，且不允许出现未知场景 ID。详见[新增一个客户端运行时](client-runtimes.md)。
3. **跨语言生成客户端互操作（`meshcall-py/tests/test_multilang_interop.py`）**：
   - 通过 `MESHCALL_RUN_INTEROP=1`（以及 `scripts/check.sh`）触发，使用代码生成的 Python、TypeScript 与 Go 客户端跨语言调用真实服务端与 `meshcall-router`。
<!-- /mc:block -->
