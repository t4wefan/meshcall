<!-- mc:block id="pkg.swift.overview" -->
# MeshCall Swift 运行时

[English](./README.md) | **简体中文**

`meshcall-swift` 是 [MeshCall](../README.zh-CN.md) 面向 Apple 平台的纯客户端运行时。iOS 和 macOS 应用通过 MeshCall `Router`，在单条多路复用 WebSocket 连接上使用 MeshCall 逻辑协议（`meshcall/1`，见 [`docs/zh-CN/protocol.md`](../docs/zh-CN/protocol.md)）调用 Python、TypeScript 或 Go 服务，并具备与全栈运行时一致的调用形态、截止时间、流控、重连语义、隧道、端到端加密（E2E）与集群故障转移能力。

| 维度 | 规格说明 |
| --- | --- |
| **工具链与平台** | Swift `6.0`（`Package.swift`）；iOS `16+`、macOS `13+` |
| **依赖** | 零第三方依赖（仅依赖 `Foundation` 与 `CryptoKit`） |
| **角色** | 纯客户端运行时（不支持注册服务与 `LocalRouter`） |
| **传输协议** | `ws://` 与 `wss://`（`URLSessionWebSocketTask`；凭据在 `hello` 帧中发送） |
| **安全与高可用** | 隧道（`mtun_`）、端到端加密封装（`Noise_NK_25519_AESGCM_SHA256`、`Noise_IK_25519_AESGCM_SHA256`、`Noise_IKpsk2_25519_AESGCM_SHA256`）、集群 `meshcall.router.v1.Endpoints/list` 自动发现与故障转移 |
| **代码生成** | `meshcall generate --language swift`（生成 `Codable` / `Sendable` / `Hashable` 结构体与 `async` 客户端） |
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.install" -->
## 安装

通过 Swift Package Manager 从本仓库的本地检出目录或 submodule 引入 `meshcall-swift`：

```swift
// Package.swift
dependencies: [
    .package(name: "MeshCall", path: "../meshcall/meshcall-swift"),
],
targets: [
    .target(name: "App", dependencies: [.product(name: "MeshCall", package: "MeshCall")]),
]
```

- **最低平台要求**：iOS `16+`、macOS `13+`、Swift `6.0`（`swift-tools-version:6.0`）。
- **零外部依赖**：直接使用 Apple 的 `Foundation`（`URLSessionWebSocketTask`）与 `CryptoKit`（`Curve25519`、`AES.GCM`、`SHA256`、`HMAC`）。不支持 Linux。
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.client-codegen" -->
## 代码生成与服务调用

从任意跨语言可移植契约（`.meshcall.json`）或 Python `module:Class` 生成类型化 Swift 客户端：

```bash
meshcall generate service.meshcall.json --language swift --output Sources/App/Generated
uv run meshcall generate my_app.service:Chat --language swift --output Sources/App/Generated
```

代码生成会产出单个自包含文件（`<Name>Client.swift`，如 `ChatClient.swift`），包含所有 `Codable`、`Sendable`、`Hashable` 载荷类型，以及方法参数与服务端处理函数一一对应的 `async` 客户端结构体。不要手动修改生成文件；契约变化后重新生成即可。

### 全部 4 种调用形态

```swift
import MeshCall

let mesh = try Mesh(
    Router("wss://router.example"),
    options: MeshOptions(credentials: .bearer("mk_…"))
)
let chat = ChatClient(mesh)

// 1. 一元调用（unary）
let reply = try await chat.send(session: "s1", text: "hello")

// 2. 服务端流（server_stream：AsyncSequence + trailers）
let stream = try await chat.watch(session: "s1")
for try await event in stream {
    render(event)
}
let streamTrailers = await stream.trailers

// 3. 客户端流（client_stream：任意 AsyncSequence & Sendable）
let total = try await chat.upload(name: "a.txt", items: chunks)

// 4. 双向流调用（duplex：发送与读取须并发执行，避免耗尽输出信用额度而阻塞）
let talk = try await chat.converse(session: "s1")
try await withThrowingTaskGroup(of: Void.self) { group in
    group.addTask {
        for try await line in talk { print(line.text) }
    }
    try await talk.send(Line(text: "hi"))
    try await talk.closeSend()
    try await group.waitForAll()
}
let duplexTrailers = await talk.trailers
```

- **条目信用额度流控与取消**：`ServerStream<Item>` 与 `DuplexCall<Input, Output>` 遵循 `AsyncSequence`，服务端输出初始信用额度为 `16` 个条目，每消费 1 条自动补发 `+1` 额度。提前跳出 `for try await`、取消调用 `Task`、调用 `await stream.cancel()` 或释放流/迭代器，都会发送 `call.cancel`。
- **单次调用与作用域选项**：可通过尾随参数 `options: CallOptions(...)` 传入选项（`duplex` 方法使用 `DuplexCallOptions(...)`，不包含 `idempotencyKey` 与 `idempotent`），或通过 `chat.withOptions(CallOptions(timeout: .seconds(5), metadata: ["tenant": "t1"]))` / `mesh.withOptions(...)` 派生带默认选项的视图。
- **定向服务**：`targeted: true` 服务的生成客户端在**构造期绑定 `instance`**——`SessionsClient(mesh, instance: "a")`——由编译器确保定向不遗漏，且 `withOptions(...)` 会保留已绑定的实例。

### JSON Schema 到 Swift 类型映射

| JSON Schema | 生成的 Swift 类型 |
| --- | --- |
| `integer` / `number` / `string` / `boolean` | `Int` / `Double` / `String` / `Bool` |
| `array`、带 `additionalProperties` 的对象、自由 `object` | `[T]`、`[String: T]`、`[String: JSONValue]` |
| 带属性的 `object` | `Codable`、`Sendable`、`Hashable` `struct`（内联对象生成嵌套结构体，如 `Request.Diff`） |
| 字符串 `enum` | 开放集合 `RawRepresentable` `struct`（`Codable`、`Sendable`、`Hashable`、`ExpressibleByStringLiteral`）加 `static let` 常量；新版本服务端新增取值时仍可正常解码 |
| 可选字段或可空字段 | `T? = nil`；必填但可空的字段通过生成的 `encode(to:)` 显式编码 `null` |
| 联合类型 / 无 Schema 值 | `JSONValue` |

### 原始调用与零解码 JSON 转发

不使用代码生成时，可直接调用 `mesh.unary(_:_:_:as:options:)`、`mesh.serverStream(_:_:_:of:options:)`、`mesh.clientStream(_:_:_:items:as:options:)` 或 `mesh.duplex(_:_:_:input:output:options:)`，支持任意 `Codable & Sendable` 类型（空对象 `{}` 使用 `Empty()`）。若需原样转发事件（例如转发给 WebView 渲染层），可直接按 `JSONValue` 接收流并用 `try event.jsonData()` 序列化：

```swift
let raw = try await mesh.serverStream(
    "aa.v3.Sessions", "watch", ["id": "s1"] as JSONValue, of: JSONValue.self
)
for try await event in raw {
    let bytes = try event.jsonData()
    forwardToWebView(bytes)
}
```
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.tunnels-e2e" -->
## 隧道、端到端加密与内置 Router 客户端

### 隧道授权与公钥固定

隧道签发方（你的控制面服务）会返回 `Router` 地址、隧道凭据（`mtun_` 或 `mtun_e2e.`）、实例 ID，以及端到端隧道对应的实例 X25519 公钥。`TunnelGrant` 可直接解码该 snake_case JSON：

```swift
let grant = try JSONDecoder().decode(TunnelGrant.self, from: body)
// {router_url, credential, instance_id, tunnel_id, e2e_key}
let mesh = try Mesh(tunnel: grant)
let sessions = SessionsClient(mesh) // 实例由隧道隐含指定
```

- **连接前一致性校验**：若 `credential` 不以 `mtun_` 开头（或含空白字符）、端到端凭据（`mtun_e2e.`）未提供 `e2eKey`，或普通 `mtun_` 凭据配了 `e2eKey`，`Mesh(tunnel:)` 会在发起任何网络 I/O 前直接抛出 `ConfigurationError`。
- **加密封装调用（`Noise_NK_25519_AESGCM_SHA256`）**：设置 `e2eKey` 后，所有业务载荷、元数据与错误信息/详情都会向固定的实例公钥端到端加密。客户端从不采信 `Router` 提供的公钥，也绝不退回明文。内置 `Router` 服务调用（`meshcall.router.*`）保持明文；若加密封装调用收到明文内容帧，客户端将以 `unauthenticated`（`reason` 为 `e2e_frame_rejected`）拒绝该调用。

### 客户端认证（`IK`）与一次性配对（`IKpsk2`）

默认模式（`Noise_NK_25519_AESGCM_SHA256`）仅由 `Router` 验证调用方。提供 `E2EIdentity` 后，客户端会使用自己的 X25519 密钥向隧道宿主实例证明身份（`Noise_IK_25519_AESGCM_SHA256`）：

```swift
let key = E2EKeyPair.generate() // 将 key.privateKey 持久化到 Keychain
let pub = try E2EKeyPair.publicKey(of: key.privateKey)

let mesh = try Mesh(
    tunnel: grant,
    identity: E2EIdentity(privateKey: key.privateKey, instanceID: grant.instanceID)
)
```

要将新客户端密钥与实例配对，需通过带外渠道（例如实例设备展示的二维码，绝不经由 `Router` 传递）获取一次性配对信息并附带 `E2EPairing(id:psk:)`：

```swift
var grant = try JSONDecoder().decode(TunnelGrant.self, from: body)
grant.e2eKey = qr.instanceKey // 使用二维码中固定的公钥，不信任签发方副本

let mesh = try Mesh(
    tunnel: grant,
    identity: E2EIdentity(
        privateKey: key.privateKey,
        instanceID: qr.instanceID,
        pairing: E2EPairing(id: qr.pairingID, psk: qr.psk)
    )
)
try await mesh.connect() // 执行 Noise_IKpsk2_25519_AESGCM_SHA256 与配对确认
```

- **握手与配对确认**：首次连接使用 `Noise_IKpsk2_25519_AESGCM_SHA256`，随后执行配对确认（`timeout` 为 `120s`，允许实例端等待人工批准）。确认通过后，同一个 `Mesh` 后续的所有握手（含重连）都会自动切换为 `Noise_IK_25519_AESGCM_SHA256`。应用应记录已配对状态，后续新建 `Mesh` 时不再传入 `pairing`。客户端绝不会从 `IK` 或 `IKpsk2` 降级回 `NK`。
- **连接前校验与脱敏**：`e2eIdentity` 缺少 `e2eKey`、32 字节无填充 base64url 密钥或 PSK 格式错误、`instanceID` 为空、或 `pairing.id` 不在 `1`–`128` 字节（UTF-8）范围内，都会在联网前抛出 `ConfigurationError`。`E2EIdentity` 与 `E2EPairing` 的 `description` 和 `debugDescription` 均不含密钥材料。
- **E2E 失败与恢复契约**：

| 错误 `code` | `details.reason` / `details.stage` | 可重试 | 触发条件与恢复方式 |
| --- | --- | --- | --- |
| `unauthenticated` | `pairing_unknown` | `false` | 未知、已消耗或已过期的 `pairing_id`（与 `e2e_handshake_failed` 明确区分）。需重新获取带外配对信息。 |
| `unauthenticated` | `e2e_handshake_failed` | `false` | 客户端公钥未知（`IK`）、PSK 错误（`IKpsk2`）或固定的 `e2eKey` 不匹配。需重新配对或核对固定公钥。 |
| `permission_denied` | `e2e_peer_required` | `false` | 服务端要求客户端认证（`require_e2e_peer`），但隧道使用 `NK`。需提供 `E2EIdentity`。 |
| `unauthenticated` | `e2e_session_unknown` | `false` | 实例重启导致 E2E 会话表丢失。客户端会重置该连接，并自动为 `unary` 调用重新握手且重试**一次**；流式调用会失败并需调用方重新订阅。 |
| 任意非认证错误 | `details["stage"] == "e2e_handshake"` | 视错误而定 | 握手或配对确认期间发生断链、超时或 `Router` 错误；`details` 中会保留 `stage` 便于排障。 |
| `unauthenticated` | `tunnel_revoked`（关闭码 `4401`） | `false` | 隧道已被吊销。`Mesh` 会记住此拒绝状态；需向签发方申请新的 `TunnelGrant`。 |

### 内置 Router 客户端（`mesh.tunnels` 与 `mesh.auth`）

- **`mesh.tunnels`**（`TunnelsClient` → `meshcall.router.v1.TunnelService`）：
  - `open(_ request: OpenTunnelRequest, options:)` → `OpenedTunnel`（`ttlSeconds` 默认 `3600`，有效范围 `1`–`86400`；未带版本号的服务名范围会自动规范化为 `.v0`；可调用 `opened.grant(routerURL:)` 生成 `TunnelGrant`）。
  - `revoke(_ tunnelID: String, options:)` → `Bool`。
  - `list(options:)` → `[TunnelInfo]`。
- **`mesh.auth`**（`RouterAuthClient` → `meshcall.router.v1.AuthService`）：
  - **仅暴露 `whoami(options:)` → `RouterIdentity`**。临时范围令牌的签发、续期、列举与吊销不在 Swift 端暴露（保留给服务端签发方）。

线级 E2E 握手与隧道规则详见 [`docs/zh-CN/protocol.md#隧道`](../docs/zh-CN/protocol.md#隧道) 与 [`docs/zh-CN/protocol.md#端到端加密`](../docs/zh-CN/protocol.md#端到端加密)。
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.errors-policies" -->
## 错误模型、选项、策略与拦截器

### 错误模型（`ConfigurationError` 与 `MeshCallError`）

错误分为两类独立的 Swift 错误类型：

1. **`ConfigurationError`**——本地配置不合法时在发起任何 I/O 前同步抛出（空或非 `ws://`/`wss://` 的 `Router` 地址、`mtun_e2e.` 与 `e2eKey` 不匹配、`e2eIdentity` 缺少 `e2eKey`、非 32 字节 base64url 密钥/PSK、`instanceID` 或 `instance` 为空、`pairing.id` 或 `idempotencyKey` 不在 `1`–`128` 字节（UTF-8）范围内、非正数的限额/超时、负数 `deadlineGrace`、非法 `ReconnectPolicy` 或非法凭据）。
2. **`MeshCallError`**——运行时与 RPC 错误，携带 `code: ErrorCode`、`message: String`、`retryable: Bool` 与 `details: [String: JSONValue]`，并提供类型化属性 `.source`、`.reason`、`.instanceID`、`.attempts` 以及 `.violations`（`[Violation]`，含 `path`、`code`、`message`）。

`ErrorCode` 定义了全部 10 个标准协议错误码（`.invalidArgument` / `invalid_argument`、`.methodNotFound` / `method_not_found`、`.unauthenticated` / `unauthenticated`、`.permissionDenied` / `permission_denied`、`.deadlineExceeded` / `deadline_exceeded`、`.cancelled` / `cancelled`、`.unavailable` / `unavailable`、`.resourceExhausted` / `resource_exhausted`、`.protocolError` / `protocol_error`、`.internal` / `internal`），也支持通过 `ErrorCode("app.v1.foo")` 或字符串字面量表示应用自定义错误码。

```swift
do {
    let reply = try await chat.send(session: "s1", text: "hi")
    print(reply)
} catch let error as ConfigurationError {
    // 先修复本地配置错误再重试
} catch let error as MeshCallError where error.code == .unavailable && error.retryable {
    // 连接已断开：可安全重试或重新订阅
} catch let error as MeshCallError where error.reason == "tunnel_revoked" {
    // 向签发方重新获取 TunnelGrant
}
```

- **客户端本地拒绝**：
  - 以 `meshcall-` 开头的元数据键（不区分大小写）会在本地直接失败，返回 `invalid_argument`（`source: "client"`，`reason` 为 `reserved_metadata`）；空元数据键返回 `invalid_metadata`。
  - 超过 `maxFrameSize`（默认 `64 MiB`）的出站帧仅使该次调用失败，返回 `resource_exhausted`（`reason` 为 `frame_too_large`）。
  - `Codable` 解码不匹配会返回 `protocol_error`（`source: "client"`，`reason` 为 `invalid_response` 或 `invalid_output_item`）并附脱敏 `.violations`。Swift 仅校验 `Codable` 能检查的约束（类型、必填键、`null`），不校验 `minimum`、`pattern` 等 JSON Schema 约束。
- **关闭码与被拒绝的凭据**：关闭码 `4401` 映射为 `unauthenticated`（白名单 `details.reason`：`tunnel_revoked`、`tunnel_closed`、`key_changed`、`token_revoked`），`1008` 映射为 `permission_denied`（`policy_violation`），`4403` / `4429` / `4503` 分别按 HTTP `403` / `429` / `503` 映射。收到 `unauthenticated` 关闭后，`Mesh` 会缓存该错误：后续调用立即返回同一错误，不再重连。

### 选项与策略默认值

| 类型与属性 | 默认值 | 边界与行为 |
| --- | --- | --- |
| `MeshOptions.credentials` | `nil` | `.bearer(String)` 或 `.basic(username:password:)`；在 `hello` 帧中发送 |
| `MeshOptions.peerID` | `newID()` | 随机 32 位小写十六进制 ID |
| `MeshOptions.maxFrameSize` | `64 MiB` | `defaultMaxFrameSize`；必须 `> 0` |
| `MeshOptions.handshakeTimeout` | `10s` | 必须 `> 0`；配对确认单独使用 `120s` |
| `MeshOptions.deadlineGrace` | `nil` → `max(1s, 10%)` | 超过 `CallOptions.timeout` 后等待对端超时的本地宽限期，超时后发送 `call.cancel`；必须 `>= 0` |
| `MeshOptions.pingInterval` / `pingTimeout` | `15s` / `10s` | `pingInterval: nil` 禁用保活；启用时两者均须 `> 0` |
| `MeshOptions.callOptions` | `CallOptions()` | 默认 `timeout`、`idleTimeout`、`metadata`、`idempotencyKey`、`idempotent`、`instance` |
| `ReconnectPolicy`（`ReconnectPolicy.default`） | `enabled: true`，`100ms` → `30s`，`2x`，`±20%` 抖动，`maxAttempts: nil` | 首次连通后无限次重连，直至关闭或调用 `timeout` 耗尽；要求 `initialDelay > 0`、`maxDelay >= initialDelay`、`multiplier >= 1`、`jitter` 在 `0...1` 内 |
| `RetryPolicy`（`RetryPolicy.default`） | `enabled: true`，`3` 次，`100ms` → `2s`，`2x`，`±20%` 抖动，`[.unavailable, .resourceExhausted]` | **仅重试 `unary` 调用**，且需同时满足 `retryable == true` 以及 `idempotent == true` 或带 `idempotencyKey`；重试次数 `> 1` 时填充 `.attempts`；可用 `RetryPolicy.disabled` 关闭。流式调用从不重试 |

### 客户端拦截器（`ClientInterceptor`）

`ClientInterceptor` 签名为 `@Sendable (ClientCallInfo, ClientCallNext) async throws -> Void`（首位拦截器位于最外层，每次重试尝试都会经过）。可在调用 `try await next(info)` 前修改 `info.options`，并在 `unary` 与 `client_stream` 调用的 `next` 返回后读取 `info.trailers`。由于返回值为 `Void`，若拦截器未调用 `next` 即直接返回，运行时会抛出 `MeshCallError`（错误码 `internal`，`source: "client"`，`reason: "interceptor_skipped_next"`）。

完整错误码与重试规范见 [`docs/zh-CN/protocol.md#错误码与连接关闭码`](../docs/zh-CN/protocol.md#错误码与连接关闭码) 与 [`docs/zh-CN/protocol.md#幂等键与重试策略`](../docs/zh-CN/protocol.md#幂等键与重试策略)。
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.lifecycle-failover" -->
## 连接、集群故障转移与应用生命周期

### 惰性建连、静态多地址与集群 `Endpoints/list` 故障转移

- **惰性或显式建连**：`Mesh` 默认在首次调用时建立单条多路复用 WebSocket，也可通过 `try await mesh.connect()` 提前建连。并发调用方共享同一次建连过程，但各自受自身的 `CallOptions.timeout`（加 `deadlineGrace`）约束。
- **静态故障转移**：通过 `try Router(urls: ["wss://a", "wss://b"])` 传入多个 `Router` 地址。
- **自动集群端点发现（`meshcall.router.v1.Endpoints/list`）**：建连成功后，`Mesh` 会周期性调用 `meshcall.router.v1.Endpoints/list`（单次请求超时 `5s`；若 `Router` 返回 `method_not_found` 则停止轮询，遇到瞬时错误则 `5s` 后重试）。
  - 刷新周期遵循响应中的 `refresh_after_seconds`，仅钳制下限 **`>= 1s`**（无上限；缺失或非正数时默认 `60s`）。
  - 发现结果会排除当前活跃地址/应答节点，且**绝不将 `wss://` 降级为 `ws://`**。
  - 断线重连时，候选地址按以下去重顺序尝试：**已发现的其他边缘节点优先 → 其余静态配置地址（自轮转游标起）→ 刚断开的活跃地址垫底**。
  - 可通过 `await mesh.endpoint` 查看当前（或最近使用的）端点地址。

### `close()` 复用语义与 `CoreLifetime.deinit`

- 在持有者 `Mesh` 上调用 `await mesh.close()` 会断开当前 WebSocket，并让进行中的调用以 `unavailable` 失败，同时 `Mesh` 保持**可复用**：下一次调用会重新建连（端到端隧道会重新握手）。
- 在 `mesh.withOptions(...)` 派生的视图上调用 `close()` 是空操作（仅持有者 `Mesh` 负责关闭连接）。
- 当持有者 `Mesh`、所有 `withOptions` 视图以及所有未结束的流对象都释放后，`CoreLifetime.deinit` 会自动关闭底层连接，避免后台重连循环无限持续。

### 前台探活（`checkConnection`）

协议层心跳保活 `ping` 每 `15s` 发送一次（`pingTimeout: 10s`）。iOS / macOS 挂起应用后底层 socket 可能静默失效；回到前台时调用 `checkConnection(timeout:)`：

```swift
.onChange(of: scenePhase) { _, phase in
    if phase == .active {
        Task { await mesh.checkConnection() } // 默认超时：.seconds(3)
    }
}
```

- `checkConnection(timeout:)` 默认超时 `3s`（上限受 `pingTimeout` 钳制），返回 `@discardableResult Bool`，且在未连接时**绝不主动发起新连接**。
- 若当前活跃连接未在超时内回复 `pong`，运行时会立即断开该连接，使其上的流以可重试的 `unavailable` 失败并触发重新订阅，无需等待下一个保活周期。

协议细则见 [`docs/zh-CN/protocol.md#集群端点发现`](../docs/zh-CN/protocol.md#集群端点发现) 与 [`docs/zh-CN/protocol.md#心跳保活`](../docs/zh-CN/protocol.md#心跳保活)。
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.differences" -->
## 与全栈运行时的差异

| 能力维度 | `meshcall-swift` | 全栈运行时（`meshcall-py`、`meshcall-ts`、`meshcall-go`） |
| --- | --- | --- |
| **服务托管与 `LocalRouter`** | 纯客户端运行时；不支持 `mount` / `serve` 与 `LocalRouter` | 支持 Client + Server + `LocalRouter` |
| **传输协议** | 仅支持 `ws://` 与 `wss://` | 支持 `ws(s)://`、`http(s)://`、`unix://`、`pipe://` 与直连服务端 |
| **动态凭据源（`CredentialSource`）** | 暂不支持（`#83`）；仅支持静态 `RouterCredentials` | 支持（重连与认证失败时动态刷新） |
| **内置 `Router` 客户端** | `mesh.tunnels`（`open`、`revoke`、`list`）与 `mesh.auth`（仅 `whoami()`）；无 `mesh.registry` | 完整提供 `registry`、`auth`（全部 5 个方法）与 `tunnels` |
| **OpenTelemetry** | 无内置 OpenTelemetry 集成包 | `meshcall[otel]`（Python）、`meshcall/otel`（TS Node） |
| **载荷校验** | 仅执行 `Codable` 级校验（类型、必填键、`null`；开放枚举） | TS 支持完整 JSON Schema 校验；Python 使用 Pydantic；Go 执行 Schema 校验 |
| **运行平台** | 仅限 Apple 平台（iOS `16+`、macOS `13+`）；不支持 Linux | 跨平台（Linux、macOS、Windows） |

完整 6 运行时能力对比见 [`docs/zh-CN/architecture.md#6-运行时能力矩阵`](../docs/zh-CN/architecture.md#6-运行时能力矩阵)。
<!-- /mc:block -->

<!-- mc:block id="pkg.swift.verify-links" -->
## 验证与相关文档

在 `meshcall-swift/` 下运行构建与测试（或在仓库根目录运行 `scripts/check.sh swift`）：

```bash
swift build
DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer swift test
scripts/check.sh swift   # 同时执行 iOS 构建、生成客户端类型检查与 demo/ts2swift
```

测试基于共享客户端一致性测试套件环境运行（`meshcall-conformance env`，见 [`meshcall-router/conformance/CLIENTS.md`](../meshcall-router/conformance/CLIENTS.md)），覆盖所有标有 `// conformance-scenario: <id>` 的客户端场景，以及共享的 Noise `NK` / `IK` / `IKpsk2` cacophony 向量与 `conformance/testdata/e2e_handshakes.json`。未设置 `MESHCALL_FIXTURE_BINARY` 时默认自动编译 Go fixture；在仓库根目录可通过 `MESHCALL_FIXTURE` 切换其他运行时的服务端 fixture：

```bash
MESHCALL_FIXTURE="node meshcall-ts/dist/conformance/fixture.js" swift test
MESHCALL_FIXTURE="uv run --project meshcall-py --locked python meshcall-py/conformance/fixture.py" swift test
```

### 相关文档

- [MeshCall 仓库概览](../README.zh-CN.md)
- [协议规范](../docs/zh-CN/protocol.md)
- [运行时架构](../docs/zh-CN/architecture.md)
- [构建纯客户端运行时](../docs/zh-CN/client-runtimes.md)
- [开发者指南](../docs/zh-CN/guide.md)
- [客户端一致性测试环境](../meshcall-router/conformance/CLIENTS.md)
<!-- /mc:block -->
