<!-- mc:block id="pkg.go.overview" -->
# MeshCall Go SDK

[English](./README.md) | **简体中文**

`github.com/t4wefan/meshcall/meshcall-go` 是 [MeshCall](../README.zh-CN.md) 的全栈 Go 运行时：提供强类型服务、客户端与托管本地 Router，使用 `meshcall/1` 与 Python、TypeScript、Swift 及 JVM 运行时互操作，并通过共享一致性测试套件（`meshcall-router/conformance`）。

| 维度 | 能力说明 |
| --- | --- |
| **Go 版本** | Go `1.26.0`+（`go.mod` 要求 `go 1.26.0`） |
| **角色** | 全栈运行时：Client、Server 与托管 `LocalRouter` 子进程 |
| **外部依赖** | `github.com/coder/websocket`、`github.com/Microsoft/go-winio`、`golang.org/x/sys` |
| **传输协议** | `ws://`、`wss://`、`http://`、`https://`、`unix://`、`pipe://` 与 Direct 直连 WebSocket 服务端/客户端 |
| **安全、隧道与高可用** | 静态凭据、动态 `CredentialSource`、隧道、Noise 端到端加密（`Noise_NK_25519_AESGCM_SHA256`、`Noise_IK_25519_AESGCM_SHA256`、`Noise_IKpsk2_25519_AESGCM_SHA256`）及集群 `meshcall.router.v1.Endpoints/list` 自动故障转移 |
| **代码生成与可观测性** | `meshcall generate --language go`（单文件 `client.go`）；内置 `slog` 结构化日志与拦截器（无内置 OpenTelemetry 包） |
<!-- /mc:block -->

<!-- mc:block id="pkg.go.install" -->
## 安装

要求 Go `1.26` 或更高版本：

```bash
go get github.com/t4wefan/meshcall/meshcall-go
```

由于 `meshcall-go` 位于 Monorepo 子目录，Go 模块版本标签带目录前缀（`meshcall-go/vX.Y.Z`）。锁定版本时使用：

```bash
go get github.com/t4wefan/meshcall/meshcall-go@vX.Y.Z
```

如需在项目中安装 MeshCall 编码助手 Skill，请运行 `meshcall init`（参见 [meshcall-router](../meshcall-router/README.zh-CN.md)）。
<!-- /mc:block -->

<!-- mc:block id="pkg.go.service-di" -->
## 服务定义、依赖注入与 `LocalRouter`

### 结构体 Schema 与 `ServiceMeta`

请求、响应与流条目类型均为 Go 结构体。JSON Schema 自动从结构体字段推导：`json` 标签决定属性名，`"-"` 跳过字段，除指针或标注 `omitempty` 外字段默认为必填；`doc:"…"`、`enum:"a,b"` 与 `default:"<json>"` 用于声明说明、枚举与默认值。服务端在调用处理器前校验请求，客户端对收到的响应执行校验。

推荐通过嵌入 `meshcall.ServiceMeta` 声明服务，无需手写注册样板代码。使用 `name:"..."` 结构体标签指定服务名（缺少版本段时自动补 `.v0`）；`ServiceMeta` 同时支持 `description:"..."`、`targeted:"true"`、`balance:"round_robin|least_inflight|random|disabled|sticky:<field>"` 与 `module:"..."`。

```go
package main

import (
	"context"
	"iter"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

type Database struct{}

func (db *Database) Save(path, content string) int { return len(content) }

type CallerID string

var (
	dbDep = meshcall.Dependency(func(ctx context.Context) (*Database, func(), error) {
		return &Database{}, func() {}, nil
	})
	callerDep = meshcall.Meta[CallerID]("x-user-id", meshcall.WithMetaRequired())
)

type FileStat struct {
	Path string `json:"path" doc:"Saved file path."`
	Size int    `json:"size" doc:"Byte length written."`
}

type LogLine struct {
	Line string `json:"line"`
}

type Workspace struct {
	meshcall.ServiceMeta `name:"workspace.v1" description:"Remote workspace."`
}

// Write a file and return its updated stat.
// @idempotent
func (w *Workspace) WriteFile(ctx context.Context, path, content string, db *Database, caller CallerID) (FileStat, error) {
	return FileStat{Path: path, Size: db.Save(path, content)}, nil
}

// Stream lines from a file.
// @readonly
func (w *Workspace) TailFile(ctx context.Context, path string, lines int) iter.Seq2[LogLine, error] {
	return func(yield func(LogLine, error) bool) {
		yield(LogLine{Line: path}, nil)
	}
}
```

反射方法约定：

- 接收者后的第一个参数必须是 `context.Context` 或 `*meshcall.Context`。
- 导出的 Go 方法名自动转换为 `snake_case` 线级方法名；普通参数按声明顺序映射为请求属性（指针参数为可选）。
- 文档注释作为方法描述；注释行中的 `@readonly`、`@idempotent` 或 `@destructive` 设置语义注解（也可通过 `WithMethodOptions` 以代码方式附加）。
- 契约告警（`W001`–`W006`）默认在启动时记录日志；启用 `WithStrict(true)`、`ServerOptions.Strict: true` 或 `MESHCALL_STRICT=1` 时启动直接失败。

### 全部四种调用形态（反射式 vs. 编程式）

也可以通过 `NewService(name, opts...)`（`Describe`、`Targeted`、`DefaultBalance`、`SourceModule`、`WithMethodOptions`）动态构建服务。注意 `Sticky("session_id")` 会自动补全 `"request."` 前缀。

| 调用形态 | 反射式（`ServiceMeta`）签名 | 编程式（`NewService`）注册函数 |
| --- | --- | --- |
| 一元调用（`unary`） | `(ctx, args...) (Resp, error)` 或 `Resp` | `HandleUnary[Req, Resp]` |
| 服务端流（`server_stream`） | `(ctx, args...) iter.Seq2[Item, error]` | `HandleServerStream[Req, Item]`（`send func(Item) error`） |
| 客户端流（`client_stream`） | `(ctx, args..., in iter.Seq2[Item, error]) (Resp, error)` | `HandleClientStream[Req, Item, Resp]`（`*Input[Item]`） |
| 双向流（`duplex`，受限的最后手段） | `(ctx, args..., ch *DuplexChannel[In, Out]) error` | `HandleDuplex[Req, In, Out]`（`reason string`、`*Channel[In, Out]`） |

`HandleDuplex` 必须传入非空 `reason` 说明为何单向流或一元调用无法满足需求；反射方法使用 `*DuplexChannel[In, Out]`，而 `HandleDuplex` 回调接收 `*Channel[In, Out]`。

### 依赖注入（`WithDependencies`、`Dependency`、`Meta[T]`）

凡是通过 `WithDependencies(...)` 注册的参数类型均在每次调用时自动注入，并从导出契约中剥离：

- `Dependency(fn)` 支持 `func([ctx], ...deps)` 返回 `T`、`(T, error)`、`(T, func(), error)` 或 `(T, func() error, error)`。同一类型在单次调用内只构建一次，清理函数在调用结束时逆序执行；循环依赖在注册期报错。
- `Meta[T]("header", opts...)` 按独立 Go 类型（如 `type CallerID string`）提取请求元数据。**非保留请求头查找不区分大小写**（`meshcall-*` 保留键须精确小写匹配）。缺失 `WithMetaRequired()` 头会在获取其他依赖前以 `invalid_argument` 快速失败；`WithMetaDefault(v)` 提供回退值。

### 挂载、启动、排空与 `LocalRouter`

`mesh.Mount(...)` 接受 `*Service`、`[]*Service`、嵌入 `ServiceMeta` 的结构体（或指针）、`ServeOption` 与 `MountOption`。它**返回 `*Mesh` 以便链式调用（不返回 `error`）**；若在 HTTP(S) `Mesh`、隧道 `Mesh`、已运行的服务端上调用或传入非法参数会直接 **panic**。如需将结构体转为 `*Service` 传给 `NewServer` 或 `WriteContract`，使用 `ReflectService` / `MustReflectService`。

```go
mesh := meshcall.NewMesh(meshcall.NewRouter("ws://127.0.0.1:8765"))
mesh.Mount(&Workspace{}, meshcall.WithDependencies(dbDep, callerDep))

// 方式 A：阻塞至收到 SIGINT/SIGTERM，随后排空并关闭
err := mesh.Run(meshcall.WithInstanceID("workspace-1"), meshcall.WithStrict(true))

// 方式 B：阻塞至 ctx 取消（或所有 Router 拒绝凭据）
err = mesh.Serve(ctx, meshcall.WithInstanceID("workspace-1"))

// 方式 C：后台运行句柄；Close() 先排空再关闭
running, err := mesh.StartServing(ctx, meshcall.WithInstanceID("workspace-1"))
defer running.Close()
_ = mesh.Drain(ctx) // 或 running.Server.Drain(ctx)；RunningServer 自身没有 Drain 方法
```

在测试或自包含进程中，使用 `StartLocalRouter(ctx, opts...)`（或 `NewLocalRouter(opts...)` + `Start(ctx)`）托管本地 `meshcall-router` 子进程：

```go
router, err := meshcall.StartLocalRouter(ctx, meshcall.WithPort(0))
defer router.Stop()

mesh := meshcall.NewMesh(router)
mesh.Mount(&Workspace{}, meshcall.WithDependencies(dbDep, callerDep))
```

完整的 `LocalRouterOption` 列表：`WithHost`、`WithPort`、`WithUnixSocket`、`WithPipe`、`WithHTTPConfig`、`WithMetricsListen`、`WithAuthFile`、`WithRouterLimits` 与 `WithRouterBinary`。（`WithMaxFrameSize` 属于 `MeshOption`，**不是** `LocalRouterOption`。）
<!-- /mc:block -->

<!-- mc:block id="pkg.go.client-codegen" -->
## 代码生成与客户端

### 导出契约与生成强类型客户端

使用 `WriteContract` 将 Go `*Service` 导出为跨语言可移植契约 `.meshcall.json`，再用 `meshcall generate` 为全部 5 种目标语言（`python`、`typescript`、`go`、`swift`、`kotlin`）生成客户端：

```go
if err := meshcall.WriteContract("workspace.meshcall.json", meshcall.MustReflectService(&Workspace{})); err != nil {
	return err
}
```

```bash
meshcall generate workspace.meshcall.json \
  --language go \
  --package-name workspaceclient \
  --output internal/workspaceclient
```

针对 Go 目标，`meshcall generate` 输出单个 `client.go`，包含全部载荷结构体与强类型客户端；方法参数与业务参数 1:1 对齐（注入依赖与元数据头不会出现），末尾附带 `opts ...meshcall.CallOption`。

### 使用生成客户端发起调用

生成客户端可由 `*meshcall.Mesh` 或 `*meshcall.Client`（均实现 `meshcall.Caller`）构造。`WithOptions` 返回携带默认调用选项的副本；`targeted: true` 定向服务的生成客户端在构造期绑定实例 ID：

```go
mesh, err := meshcall.ConnectMesh(ctx,
	meshcall.NewRouter("ws://127.0.0.1:8765"),
	meshcall.WithToken("mk_…"),
)
defer mesh.Close()

workspace := workspaceclient.NewWorkspaceClient(mesh).WithOptions(meshcall.CallOptions{
	Metadata: map[string]string{"x-user-id": "u_42"},
	Timeout:  5 * time.Second,
})
stat, err := workspace.WriteFile(ctx, "/notes.txt", "hello")

// 定向服务客户端：构造期绑定实例 ID
actor := actorclient.NewActorClient(mesh, "a")
```

### 无代码生成的类型化调用辅助函数

也可直接经由 `meshcall.Caller` 调用 `meshcall.Unary`、`ServerStream`、`ClientStream` 与 `Duplex`（以及迭代器辅助函数 `ServerStreamSeq`、`ClientStreamSeq`、`SliceSeq` 与 `SliceItems`）。单次调用选项包括 `WithTimeout`、`WithIdleTimeout`、`WithMetadata`、`WithIdempotencyKey`、`WithInstance` 与 `IdempotentCall`。读取流可使用 `Recv()`（结束返回 `io.EOF`）或 `for item, err := range stream.All()`。
<!-- /mc:block -->

<!-- mc:block id="pkg.go.transports-failover" -->
## 传输协议、直连模式与集群故障转移

### 配置 `Router` 端点

`NewRouter` 接受 URL 字符串、`[]string` 或 `RouterOption`（`WithRouterURLs`、`WithUnixSocket`、`WithPipe`）。无参调用 `NewRouter()` 时读取 `MESHCALL_ROUTER_URL`（支持逗号分隔），未设置则回退到 `ws://127.0.0.1:8765`。混用 `http(s)://` 与 `ws(s)://`/`unix://`/`pipe://` 会 panic。

```go
wsRouter := meshcall.NewRouter(meshcall.WithRouterURLs("wss://edge-1.example", "wss://edge-2.example"))
unixRouter := meshcall.NewRouter(meshcall.WithUnixSocket("/tmp/meshcall.sock"))
pipeRouter := meshcall.NewRouter(meshcall.WithPipe("meshcall"))
httpRouter := meshcall.NewRouter("https://router.example")
```

| 传输方式 | 客户端 | 服务端 | 关键边界 |
| --- | --- | --- | --- |
| `ws://` / `wss://` | 完整支持 | 完整支持 | 全 4 种调用形态、隧道、E2E、客户端拦截器、集群 `Endpoints/list` 自动发现 |
| `http://` / `https://` | 一元、服务端/客户端流、内置服务 | **不支持**（`mesh.Mount` panic） | 由 `NewMesh` 自动选用（`net/http`）；双向流返回 `method_not_found`（`duplex_over_http`）；**HTTP 会跳过客户端拦截器**；E2E 隧道不支持 HTTP（`NewMesh` panic） |
| `unix://` | 完整支持 | 完整支持 | Linux、macOS、FreeBSD 本地传输（`WithUnixSocket`） |
| `pipe://` | 完整支持 | 完整支持 | Windows 本地传输（`WithPipe`，`\\.\pipe\<NAME>`） |
| Direct 直连 WebSocket | 完整支持 | 完整支持 | 不经 Router 点对点直连，通过 `WithDirectListen("127.0.0.1:9000")` 或 `Server.Listen(addr)` 监听 |

### 集群自动故障转移（`meshcall.router.v1.Endpoints/list`）

`Client` 与 `Server` 均会在后台定期拉取 `meshcall.router.v1.Endpoints/list`（`refresh_after_seconds` 钳制为 `>= 1s`，默认 `60s`）。断链重连时严格按以下候选顺序尝试：

1. 动态发现的其他集群边缘节点（排除当前故障节点/URL）。
2. 其他静态配置的 Router URL。
3. 当前失败端点垫底重试。

在 `wss://` 连接下，发现的 `ws://` 地址会被过滤，绝不从 TLS 降级。详见 [集群端点发现](../docs/zh-CN/protocol.md#集群端点发现)。
<!-- /mc:block -->

<!-- mc:block id="pkg.go.auth-tunnels-e2e" -->
## 鉴权、内置服务、隧道与端到端加密

### 静态凭据与动态 `CredentialSource`

向 `NewMesh` / `ConnectMesh` 最多传入一种凭据选项（传入多个会 panic）：

- 静态凭据：`WithToken("mk_…")`、`WithAuth(BearerToken("…"))`、`WithAuth(BasicAuth("user", "pass"))` 或 `WithTunnel("mtun_…")`。（手动构造 `ClientOptions` / `ServerOptions` 时设置 `Authorization` 或 `AuthSource`。）
- 动态凭据源（`type CredentialSource func(ctx context.Context) (string, error)`）：`WithTokenSource(fn)` 或 `WithTunnelSource(fn)`。运行时在每次建连、注册与 HTTP 请求前调用凭据源，收到 Router `401`/`4401` 拒绝后会再次拉取新凭据。若凭据类型与配置冲突（例如 `WithTokenSource` 返回 `mtun_` 隧道凭据，或固定 `WithE2EKey` 时返回普通隧道凭据），返回 `*CredentialSourceError`（不重试）；其他错误以可重试的 `unavailable`（`credential_source`）失败。

### `*Mesh` 上的内置 Router 客户端

| 访问器 | 服务名 | 方法 |
| --- | --- | --- |
| `mesh.Registry()` | `meshcall.router.v1.Registry` | `List(ctx)`、`Describe(ctx, service)`、`DescribeInstance(ctx, instanceID)` |
| `mesh.Auth()` | `meshcall.router.v1.AuthService` | `Whoami(ctx)`、`IssueToken(ctx, req)`、`RenewToken(ctx, tokenID, ttlSeconds)`、`ListTokens(ctx)`、`RevokeToken(ctx, tokenID)` |
| `mesh.Tunnels()` | `meshcall.router.v1.TunnelService` | `Open(ctx, req)`（支持 `IntersectScopes`）、`Revoke(ctx, tunnelID)`、`List(ctx)`、`ListFiltered(ctx, filter)` |

服务端侧，经由携带 `principal` 的临时范围令牌发起的调用会在 `ctx.TokenPrincipal` 中可见（由 Router 通过 `meshcall-token-principal` 注入，调用方无法伪造）。

### 隧道与端到端加密（`NK`、`IK`、`IKpsk2`）

隧道将单个调用方限定到单个目标实例，不暴露网格中的其他服务：

- **实例侧**：在同一 `mesh.Mount(...)` 调用中传入 `WithAcceptTunnels(decide)`（`nil` 表示接受全部要约）与可选 `WithTunnelClosed(fn)`。处理器可通过 `ctx.Tunnel`（`*Tunnel`，含 `ID`、`Principal`、`Scopes`、`Sealed`）读取隧道信息。
- **E2E 密钥与 PSK 工具**：`GenerateE2EKey() (privateKey, publicKey, err)`、`E2EPublicKey(privateKey)` 与 `GenerateE2EPSK()`。
- **E2E 实例选项**：在 `StartServing` / `Serve` / `Run` 中配置 `WithE2EPrivateKey(priv)`、`WithAuthorizeE2EPeer(func(ctx, peer E2EPeer) bool)` 与 `WithE2EPairingPSK(func(ctx, pairingID) (psk, ok))`；在 `Mount` 上使用 `WithRequireE2E()`（拒绝明文隧道要约）或 `WithRequireE2EPeer()`（隐含 `WithRequireE2E`，要求同时配置 `WithAcceptTunnels`、`WithE2EPrivateKey` 与 `WithAuthorizeE2EPeer`；未通过客户端认证的调用在进入处理器前以 `permission_denied`、原因 `e2e_peer_required` 拒绝）。
- **E2E 客户端选项**：`WithTunnel("mtun_e2e.…")`（或 `WithTunnelSource`）+ `WithE2EKey(pub)` 走 `Noise_NK_25519_AESGCM_SHA256`（匿名客户端）。叠加 `WithE2EIdentity(E2EIdentity{PrivateKey, InstanceID, Pairing})` 后走 `Noise_IK_25519_AESGCM_SHA256` 认证客户端；若设置了 `Pairing: &E2EPairing{ID, PSK}`，首次握手走 `Noise_IKpsk2_25519_AESGCM_SHA256` 配对（确认后同一 `Mesh` 的后续重连自动切换为 `IK`）。处理器可通过 `ctx.E2E`（`*E2EPeer`：`Protocol`、`Session`、`PeerKey`、`PairingID`、`Tunnel`）读取会话身份。
- **握手错误区分**：未知、已消耗或过期的配对返回 `unauthenticated` 且原因为 `pairing_unknown`，与密码学校验或授权失败（`e2e_handshake_failed`）明确分离。

```go
// 宿主实例：仅允许经过双向认证的 E2E 客户端（IK / IKpsk2）
priv, pub, _ := meshcall.GenerateE2EKey()
host := meshcall.NewMesh(router).Mount(
	&Workspace{},
	meshcall.WithAcceptTunnels(nil),
	meshcall.WithTunnelClosed(func(ctx context.Context, ev meshcall.TunnelClosed) {}),
	meshcall.WithRequireE2EPeer(),
)
running, err := host.StartServing(ctx,
	meshcall.WithInstanceID("dev-a"),
	meshcall.WithE2EPrivateKey(priv),
	meshcall.WithAuthorizeE2EPeer(authorizePeer),
	meshcall.WithE2EPairingPSK(lookupPSK),
)
defer running.Close()

// 签发方开启固定实例公钥的加密隧道
opened, err := issuer.Tunnels().Open(ctx, meshcall.OpenTunnelRequest{
	Instance:  "dev-a",
	Scopes:    []meshcall.TunnelScope{{Service: "workspace.v1"}},
	Principal: "user:alice",
	E2EKey:    pub,
})

// 客户端首次通过 IKpsk2 配对，后续重连自动使用 IK
clientPriv, _, _ := meshcall.GenerateE2EKey()
clientMesh := meshcall.NewMesh(router,
	meshcall.WithTunnel(opened.Credential),
	meshcall.WithE2EKey(pub),
	meshcall.WithE2EIdentity(meshcall.E2EIdentity{
		PrivateKey: clientPriv,
		InstanceID: "dev-a",
		Pairing:    &meshcall.E2EPairing{ID: pairingID, PSK: psk},
	}),
)
defer clientMesh.Close()
```

详见 [端到端加密](../docs/zh-CN/protocol.md#端到端加密)。
<!-- /mc:block -->

<!-- mc:block id="pkg.go.errors-policies" -->
## 错误、选项默认值与注意事项

### 错误常量与辅助函数

处理器返回 `*meshcall.Error`（包含 `Code`、`Message`、`Retryable`、`Details`）即可透出结构化错误；其他普通错误会脱敏为 `internal`，panic 会被捕获并记录日志。使用 `AsError(err)`、`IsCode(err, code)`、`Errorf(code, format, args...)` 与 `(*Error).Reason()` 检查与构造错误。服务端上，当所有 Router 均以 `4401` 拒绝实例凭据时，`Server.Refused()` 通道关闭，`Server.RefusalError()` 返回对应的 `*Error`（`mesh.Serve` / `mesh.Run` 会直接返回该错误）。

| Go 常量 | 线级错误码 | 常见触发场景 |
| --- | --- | --- |
| `CodeInvalidArgument` | `invalid_argument` | Schema 校验失败、缺少 `WithMetaRequired()` 元数据头、使用保留元数据前缀 |
| `CodeMethodNotFound` | `method_not_found` | 服务或方法不存在，或经 HTTP 发起双向流调用（`duplex_over_http`） |
| `CodeUnauthenticated` | `unauthenticated` | 凭据无效/过期/已吊销（`token_revoked`、`tunnel_revoked`）、`pairing_unknown`、`e2e_handshake_failed` |
| `CodePermissionDenied` | `permission_denied` | ACL 拒绝、`tunnel_rejected`、`e2e_peer_required`、`policy_violation` |
| `CodeDeadlineExceeded` | `deadline_exceeded` | 调用超时或流空闲超时（`idle`） |
| `CodeCancelled` | `cancelled` | 调用方取消 `ctx` 或发送 `call.cancel` |
| `CodeUnavailable` | `unavailable` | 连接中断、`no_instances`、`instance_offline`、`circuit_open`、`router_draining`、`router_shutdown`、`credential_source` |
| `CodeResourceExhausted` | `resource_exhausted` | `overloaded`（超出 `max_inflight` 或单连接调用上限）或 `frame_too_large` |
| `CodeProtocolError` | `protocol_error` | 线级帧格式错误或流控违规（`flow_control_violation`） |
| `CodeInternal` | `internal` | 未捕获的服务端错误、恢复的 panic 或非法服务端输出 |

### 选项与精确默认值

| 选项 | 默认值 | 说明 |
| --- | --- | --- |
| `WithReconnect`（`DefaultReconnect`） | `100ms` → `30s`、`2x`、`±20%` 抖动、`MaxAttempts: 0`（无限重试） | 断链指数退避重连策略 |
| `WithRetry`（`DefaultRetry`） | `3` 次、`100ms` → `2s`、`2x`、`±20%` 抖动、`[unavailable, resource_exhausted]` | 仅对幂等一元调用或携带 `WithIdempotencyKey` 的调用生效 |
| `WithPing`（`DefaultPingInterval` / `DefaultPingTimeout`） | `15s` 心跳间隔 / `10s` pong 超时 | 直连模式服务端 `DefaultIdleTimeout` 为 `45s` |
| `WithDeadlineGrace` | `max(1s, 10%)`（基于调用超时） | 超出 `timeout_ms` 后等待对端超时错误回传的宽限期 |
| `WithHandshakeTimeout` | `10s` | 限制 WebSocket 升级 + `hello` / E2E 握手耗时 |
| `WithMaxFrameSize`（`DefaultMaxFrameSize`） | `64 MiB` | 单条入站/出站逻辑帧上限（属 `MeshOption`，非 `LocalRouterOption`） |
| `WithDrainTimeout` | **`10s`** | **跨运行时差异**：Python 与 TypeScript 默认为 `30s` |
| `WithHeaders`、`WithHTTPTimeout`、`WithHTTPClient` | `nil`、`0`、`http.DefaultClient` | HTTP(S) 传输自定义选项 |
| `WithPeerID` | 随机 ID | 握手 `hello` 帧中发送的客户端 Peer ID |
| `WithInstanceID`、`WithMaxInflight`、`WithAccessLog`、`WithStrict` | 随机 ID、`0`（不限）、`false`、`false` | 服务端配置选项（`ServeOption`） |

### 拦截器、可选字段 `null` 差异与生命周期

- **拦截器与可观测性**：通过 `NewMesh` 的 `WithClientInterceptors(...)` 与 `Mount`/`Serve`/`StartServing`/`Run` 的 `WithServerInterceptors(...)` 挂载洋葱模型拦截器（首个在最外层；`CallInfo` 提供 `Service`、`Method`、`Stream`、`Options`、`Trailers`）。**HTTP 传输会跳过客户端拦截器**，且 `meshcall-go` **无内置 OpenTelemetry 包**——请通过拦截器透传 `traceparent`，并使用 `WithMeshLogger` / `WithServerLogger` 配置日志。
- **可选字段 vs. 可空字段差异**：Go Schema 校验对非指针 `omitempty` 字段**会拒绝显式传入的 `null`**（不同于 TypeScript 的 `normalizeNullOptionals`）。若线级允许 `null`，请将字段声明为指针类型（`*T`）；详见 [可选字段 vs. 可空字段](../docs/zh-CN/protocol.md#可选字段-vs-可空字段)。
- **生命周期**：`NewMesh` 延迟建连（首次调用或 `StartServing` 前无网络 I/O）；`ConnectMesh` / `mesh.Connect(ctx)` 立即建连。`mesh.Close()` 会排空并关闭活跃服务端、关闭客户端连接，并停止由该 `Mesh` 自动拉起的 `LocalRouter`。
<!-- /mc:block -->

<!-- mc:block id="pkg.go.verify-links" -->
## 验证与文档

在仓库根目录执行格式检查、静态检查与竞态测试（设置 `MESHCALL_ROUTER_BINARY` 以运行基于 Router 的集成测试）：

```bash
gofmt -l meshcall-go
go -C meshcall-go vet ./...
MESHCALL_ROUTER_BINARY="$PWD/meshcall-router/bin/meshcall-router" go -C meshcall-go test -race ./...
```

- [MeshCall 概览](../README.zh-CN.md)
- [开发者指南](../docs/zh-CN/guide.md)
- [协议规范](../docs/zh-CN/protocol.md)
- [Router 架构与运维参考](../docs/zh-CN/router.md)
- [运行时架构设计](../docs/zh-CN/architecture.md)
- [meshcall-router](../meshcall-router/README.zh-CN.md)
<!-- /mc:block -->
