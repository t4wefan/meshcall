<!-- mc:block id="clientrt.overview" -->
# 新增纯客户端运行时

[English](../client-runtimes.md) | **简体中文**

**纯客户端运行时**让另一种语言编写的应用能够*调用* MeshCall 网格上的服务，而无需实现服务端托管、服务注册或 `LocalRouter` 生命周期管理。它适用于通过 `ws://` 或 `wss://` 接入现有 `Router` 的移动端、桌面端或嵌入式客户端（iOS、macOS、Android、HarmonyOS、JVM 桌面应用）。

MeshCall 仓库目前已内置**三套完整的纯客户端参考运行时**。在实现新的纯客户端运行时之前，请结合 [`docs/zh-CN/protocol.md`](protocol.md) 与 [`meshcall-ts/src/client.ts`](../../meshcall-ts/src/client.ts) 一并对照阅读：

| 对比维度 | `meshcall-swift/`（Apple 平台） | `meshcall-jvm/`（JVM 与 Android） | `meshcall-arkts/`（HarmonyOS ArkTS） |
| --- | --- | --- | --- |
| **目标平台与工具链** | Swift `6.0`，iOS `16+` / macOS `13+`（`Package.swift`） | JVM `11` 字节码（JDK `17` 构建），Kotlin `2.1+`，Java 调用方（`*Async`），Android `minSdk 24` | HarmonyOS `5.0.0(12)`+ Stage HAR（`ohpm` / `hvigorw`），无头 Node + 严格 TS 测试套件 |
| **WebSocket 与并发模型** | `URLSessionWebSocketTask`，单 actor 核心（`ClientCore.swift`），`async`/`await` + `AsyncSequence` | OkHttp `WebSocket`（共享 `OkHttpClient` 连接池），Kotlin 协程（`suspend` / `Flow`）+ Java `CompletableFuture` / `StreamObserver` | `@kit.NetworkKit` `WebSocket`，单线程事件循环 `ClientCore.ets` 与拉取式流（`ServerStream.next()`） |
| **端到端加密实现** | Apple `CryptoKit`（X25519 + AES-256-GCM + SHA-256） | BouncyCastle 纯 Java X25519（兼容 Android API 24+）+ JCA AES-256-GCM / SHA-256 / HMAC | 原生 `@kit.CryptoArchitectureKit`（X25519 + AES-256-GCM + SHA-256 / HMAC，含空明文 GHASH 兼容层） |
| **代码生成目标** | `--language swift`（`internal/codegen/swift.go`） | `--language kotlin`（`internal/codegen/kotlin.go`，含 Java `*Async` 包装） | `--language arkts`（`internal/codegen/arkts.go`，严格 ArkTS `JsonCodec<T>` 模型） |
| **一致性测试注册** | `conformance/clients_swift.go`（`meshcall-swift/Tests`） | `conformance/clients_jvm.go`（`meshcall-jvm/meshcall/src/test`） | `conformance/clients_arkts.go`（`meshcall-arkts/tests`，42/42 全覆盖，0 跳过） |

新增一套纯客户端运行时需要交付**四个组成部分**：

1. **运行时包**：实现 `meshcall/1` 的客户端半边（传输层、4 种调用形态、流控、截止时间、重试、重连、集群端点发现、拦截器、内置 `Router` 客户端、隧道与 E2E Noise 握手）。
2. **单文件代码生成目标**：在 `meshcall-router/internal/codegen/` 注册目标，使 `meshcall generate --language <name>` 生成强类型模型与客户端类，并用 golden 文件逐字节锁定。
3. **客户端一致性注册与测试套件**：在 `meshcall-router/conformance/clients_<runtime>.go` 注册，并针对 `meshcall-conformance env` 覆盖全部 **42 项 `ClientScenarios`**。
4. **仓库与 CI 接线**：接入 `scripts/check.sh`、`.github/workflows/ci.yml`、`scripts/regenerate.sh`、双语文档、`skills/meshcall/SKILL.md`、`AGENTS.md` 与 `docs/blocks.config.json`。
<!-- /mc:block -->

<!-- mc:block id="clientrt.runtime-contract" -->
## 1. 客户端运行时契约

每个纯客户端运行时都必须实现 [MeshCall 逻辑协议（`meshcall/1`）](protocol.md) 的客户端半边。请严格遵循下列默认值、错误契约与恢复语义，确保各语言在网络线级行为一致。

### 传输层、认证与关闭码

- **WebSocket 帧格式**：每个活跃的 `Router` 端点保持一条无子协议的 `ws://` 或 `wss://` WebSocket 连接，收发 UTF-8 JSON 文本帧（`protocol: "meshcall/1"`，`role: "client"`，随机 `peer_id`）。纯客户端运行时无需实现 `http(s)://`、`unix://` 或 `pipe://`。
- **凭据传递（`Bearer` / `Basic`）**：通过 `hello.authorization` 发送 `Bearer <token>` 或 `Basic <base64>`（见 [`hello` 中的凭据与拒绝码](protocol.md#hello-中的凭据与拒绝码)）。当平台 WebSocket API 无法自定义 HTTP 升级请求头时（例如 `meshcall-swift` 的 `URLSessionWebSocketTask` 与浏览器），**必须**使用 `hello.authorization`；支持自定义升级头的传输库（例如 `meshcall-jvm` 的 OkHttp）也可以通过 HTTP `Authorization` 头发送，`Router` 两者均接受。
- **关闭码与升级拒绝映射**：按如下规则映射 WebSocket 关闭码与 HTTP 升级错误（参考：`meshcall-swift/Sources/MeshCall/Errors.swift`、`meshcall-jvm/meshcall/src/main/kotlin/io/github/t4wefan/meshcall/Errors.kt`；唯一事实源见 [WebSocket 关闭码与重连规则](protocol.md#websocket-关闭码与重连规则)）：

| 关闭码 / HTTP 状态 | 协议 `code` | `details.source` / `details.reason` | `retryable` | 重连与缓存语义 |
| --- | --- | --- | --- | --- |
| `4401` / HTTP `401` | `unauthenticated` | `source: "router"`；**仅当**关闭原因位于白名单 `{` `tunnel_revoked`, `tunnel_closed`, `key_changed`, `token_revoked` `}` 内时填充 `details.reason` | `false` | 未配置凭据源时缓存该拒绝结果，后续调用直接失败且不再重连 |
| `4403` / HTTP `403` | `permission_denied` | `source: "router"` | `false` | 不重连 |
| `1008` | `permission_denied` | `source: "router"`，`reason: "policy_violation"` | `false` | 不重连 |
| `4429` / HTTP `429` | `resource_exhausted` | `source: "router"` | `true` | 退避后在下次调用时重连 |
| `4503` / HTTP `503` | `unavailable` | `source: "router"` | `true` | 退避后在下次调用时重连 |
| `1001` 或普通断链 | `unavailable` | —（客户端合成的连接丢失错误） | `true` | 终止在途调用；下次调用时按需重连 |

- **帧大小上限（`max_frame_size`）**：默认为 **`64 MiB`**（`67108864` 字节）。发送**前**校验 UTF-8 字节长度：超限的出站帧仅令对应调用失败，返回不可重试的 `resource_exhausted`（`source: "client"`，`reason: "frame_too_large"`），连接保持打开；超限的入站帧应以 WebSocket 关闭码 `1009` 断开连接。
- **跨运行时差异（`meshcall-jvm`）**：OkHttp 会在出站队列超过 `16 MiB`（`16777216` 字节）时强制关闭连接，因此 `meshcall-jvm` 将出站帧上限钳制为 `min(maxFrameSize, 16 MiB)`，超过该值的帧在本地即以 `frame_too_large` 失败。

### 调用形态、流控与发送队列调度

- **四种调用形态**：支持 `unary`、`server_stream`、`client_stream` 与 `duplex`（见 [流方向与流量控制](protocol.md#流方向与流量控制)）。
- **条目信用额度（`16`）与序号**：流开启时初始额度为 **`16`** 个条目。仅在*消费方*取走条目时补发 `stream.window`，绝不在帧到达 socket 时补发，从而将背压端到端传导。每个方向的 `stream.item` 使用 `0..N` 连续递增序号；收到非正额度或乱序序号时以 `protocol_error` 报错。
- **发送队列（Outbox）调度**：控制帧（`ping`、`pong`、`stream.window`、`call.cancel`、`stream.end`）优先于数据帧，各调用队列按 `call_id` 轮转调度（同一调用内部严格 FIFO），避免单条大流饿死其他并发调用。若某调用的 `call.open` 仍在队列中未发出，该调用的控制帧**不得**越过 `call.open`（取消尚未发出的调用时应在本地同时丢弃二者）。在 E2E 连接上，应严格按入队顺序串行发送调用帧（参考 `FrameWriter.swift` 的 `ordered: true`），避免加密封装帧计数器乱序超出重放窗口。
- **半关闭、取消与尾部元数据**：调用方使用 `stream.end` 半关闭输入流（`client_stream` / `duplex`），在取消或提前退出流消费时发送 `call.cancel`（保持连接可用），并向调用方暴露随终止帧 `call.result` / `call.error` 返回的 `trailers`。
- **禁止对 `duplex` 携带幂等键**：在编译期禁止（如 `meshcall-swift` 的 `DuplexCallOptions` 不含幂等键字段），或在发送/路由阶段以 `invalid_argument`（`idempotency_key_on_duplex`）拒绝。

### 截止时间、重试、重连与心跳保活

| 机制 | 必需默认值与边界 | 行为与恢复语义 |
| --- | --- | --- |
| **调用截止时间** | `timeout_ms` 可选（正整数）；`deadline_grace = max(1s, 10%)`；`handshake_timeout = 10s` | 总预算涵盖建连、握手与 RPC 执行。客户端在本地额外等待 `timeout + deadline_grace` 后才触发 `deadline_exceeded`（`source: "client"`）。见 [超时控制](protocol.md#超时控制)。 |
| **流空闲超时** | `idle_timeout_ms` 可选（正整数） | 由调用方对输出流条目间隔本地执行；超时返回 `deadline_exceeded`（`source: "client"`，`reason: "idle"`）。 |
| **`RetryPolicy`** | `enabled = true`，`max_attempts = 3`，`initial_delay = 100ms`，`max_delay = 2s`，`multiplier = 2x`，`jitter = ±20%`，`retry_codes = {unavailable, resource_exhausted}` | **仅适用于一元调用**（绝不重试流）。仅当 `retryable == true`、错误码在 `retry_codes` 中，且方法声明为 `idempotent` 或调用携带 `idempotency_key`（`1..128` UTF-8 字节）时重试。所有重试共享同一 `timeout_ms`；若 `attempts > 1`，最终错误须附带 `details.attempts`。见 [幂等键与重试策略](protocol.md#幂等键与重试策略)。 |
| **`ReconnectPolicy`** | `enabled = true`，`initial_delay = 100ms`，`max_delay = 30s`，`multiplier = 2x`，`jitter = ±20%`，`max_attempts = nil`（无限次） | 断链时在途调用以可重试 `unavailable` 失败，下次调用时按需退避重连。鉴权拒绝（`unauthenticated`、`permission_denied`）立即中止重连。 |
| **心跳保活与前台探活** | `ping_interval = 15s`（置空可禁用），`ping_timeout = 10s`，`checkConnection` 默认超时 `3s` | 收到对端 `ping` 立即回复 `pong`。提供显式 `checkConnection` 探活方法（供 iOS 回到前台或 Android `onResume` 调用），立即发 `ping` 并迅速丢弃僵死连接，无需苦等下一次心跳超时。调用 `close()` 会断开 socket 并使在途调用以 `unavailable` 失败，但 `Mesh` 实例仍可复用，下次调用时自动重连。见 [心跳保活](protocol.md#心跳保活)。 |

### 集群端点发现与故障转移（`meshcall.router.v1.Endpoints/list`）

收到 `hello.ack` 后，以明文调用 `meshcall.router.v1.Endpoints/list`（即便在 E2E 隧道上也绝不加密封装）并定时刷新（参考：`meshcall-swift/Sources/MeshCall/Endpoints.swift`、`meshcall-jvm/meshcall/src/main/kotlin/io/github/t4wefan/meshcall/Endpoints.kt`；唯一事实源见 [集群端点发现](protocol.md#集群端点发现)）：

- **刷新周期**：读取响应中的 `refresh_after_seconds`，将有效正值钳制为 **`>= 1s`（无上限）**；缺失或非正值时默认 **`60s`**。
- **候选过滤**：仅保留带有非空主机的合法 `ws://` / `wss://` URL；排除当前活跃 URL 以及与应答节点（首条记录的 `node`）相同的条目；**严禁将 `wss://` 降级为 `ws://`**——若当前活跃 URL 为 `wss://`，必须丢弃发现到的 `ws://` 条目。
- **故障转移顺序**：断链重连时去重并严格按以下顺序尝试：**发现的其他边缘节点优先 → 其他静态配置 URL（从 `cursor` 起轮转）→ 刚刚失败的活跃 URL 垫底**。

### 客户端拦截器

- **洋葱执行模型**：配置列表中的第一个拦截器位于最外层；内置 `RetryPolicy` 包裹整条拦截器链，使拦截器能够观察到每一次单独的重试尝试。
- **可变调用上下文**：向拦截器传入 `ClientCallInfo`，包含 `service`、`method`、调用形态、可在调用 `next` 前修改的 `options`（用于注入元数据或调整超时），以及 `next` 返回后填充的 `trailers`（针对 `unary` 与 `client_stream`；流式调用直接由流对象暴露 `trailers`）。
- **参考实现细节**：`meshcall-swift` 使用返回 `Void` 的 `ClientInterceptor`，若拦截器未调用 `next` 且未抛错即返回，会抛出 `internal`（`source: "client"`，`reason: "interceptor_skipped_next"`）；`meshcall-jvm` 提供 Kotlin `suspend` 版 `ClientInterceptor`（仅限 Kotlin），返回 `Any?`。

### 凭据源（`auth.credential_source`）

凭据源是一个可选回调，在每次建连/重连前被调用以获取最新的 Bearer 令牌或隧道凭据（唯一事实源见 [凭据源](protocol.md#凭据源)）：

- **源故障与凭据类型不匹配**：若回调抛错或返回空字符串，当次尝试以可重试的 `unavailable`（`source: "client"`，`reason: "credential_source"`）失败；若返回错误的凭据类型（例如固定了 `e2e_key` 却返回普通 `mtun_` 凭据，或令牌源返回了隧道凭据），应在发送任何数据前立即抛出 `CredentialSourceError`。
- **收到 `4401` 时单次刷新重试**：配置了凭据源时，收到 `4401` 拒绝**不得**缓存拒绝状态，而应再次查询凭据源并重试连接一次；若刷新后的凭据仍被拒绝，则本次调用以 `unauthenticated` 失败，且下一次调用仍会重新查询凭据源。
- **跨运行时现状**：`meshcall-swift` 与 `meshcall-jvm` 目前均**仅支持静态凭据**，并在一致性测试中跳过 `auth.credential_source`（追踪于 `#83`）。新建纯客户端运行时建议从一开始就将动态凭据回调纳入连接选项设计。

### 内置 `Router` 客户端

为 `Router` 内置服务提供轻量的强类型封装，并将未带版本号的服务名规范化补全 `.v0`：

- `mesh.auth` → `meshcall.router.v1.AuthService`（`whoami`，按需提供 `issue_token` / `renew_token` / `revoke_token` / `list_tokens`）
- `mesh.tunnels` → `meshcall.router.v1.TunnelService`（`open`、`revoke`、`list`）
- `mesh.registry` → `meshcall.router.v1.Registry`（`list`、`describe`）
- **跨运行时差异**：`meshcall-swift` 暴露 `mesh.auth`（仅 `whoami`，令牌签发保留在服务端签发方）与 `mesh.tunnels`，未暴露 `mesh.registry`；`meshcall-jvm` 完整暴露全部三者（`mesh.registry`、含全部 5 个方法的 `mesh.auth` 以及 `mesh.tunnels`），但目前仅提供 Kotlin `suspend` API，不含 Java `*Async` 包装。

### 隧道与端到端加密（E2E）

实现隧道凭证（`TunnelGrant`：`router_url`、`credential`、`instance_id`、`tunnel_id`、`e2e_key`）以及基于一元调用 `meshcall.router.v1.TunnelHost/handshake` 的全部三种 Noise 握手模式（唯一事实源见 [端到端加密](protocol.md#端到端加密)、[客户端认证与配对](protocol.md#客户端认证与配对)）：

- **建连前一致性校验**：`mtun_e2e.` 凭据必须搭配 32 字节 base64url（无填充）的 `e2e_key`，反之配置 `e2e_key` 也必须使用 `mtun_e2e.` 凭据；不匹配时在任何网络 I/O 前本地拒绝。绝不从 `Router` 或服务实例处接受 `e2e_key`。
- **三种 Noise 模式**（三个协议名均 `<= 32` 字节，在 `InitializeSymmetric` 中**零填充至 32 字节**而不做哈希；消息 1 超时 `10s`）：

| 协议模式 | 客户端配置 | 消息 1 / 消息 2 | Prologue | 额外握手规则 |
| --- | --- | --- | --- | --- |
| `Noise_NK_25519_AESGCM_SHA256` | 仅 `e2e_key` | `48 B` / `48 B` | `meshcall-e2e/1\|<凭据的 sha256 十六进制>` | 客户端匿名；访问控制完全由 `Router` ACL 决定 |
| `Noise_IK_25519_AESGCM_SHA256` | `e2e_key` + `E2EIdentity`（`privateKey`、`instanceID`） | `96 B` / `48 B` | `meshcall-e2e/1\|<凭据的 sha256 十六进制>\|<instance_id>` | 向实例认证客户端静态 X25519 公钥；**绝不**降级回 `NK` |
| `Noise_IKpsk2_25519_AESGCM_SHA256` | `e2e_key` + `E2EIdentity` + `E2EPairing`（`id` `1..128` B，32 字节 `psk`） | `96 B` / `48 B` | `meshcall-e2e/1\|<凭据的 sha256 十六进制>\|<instance_id>` | 每个 `e` token 须同时执行 `MixHash(e.public)` **与** `MixKey(e.public)`。消息 2 后追加 `{session, confirm}` 确认调用（`120s` 超时，使用客户端计数器 `0` 与 AAD `meshcall-e2e/1\|confirm\|<session>` 加密严格明文 `"{}"`）。配对确认后，后续所有握手（含重连）均改用 `IK` |

- **握手错误分类**：
  - 未知、过期或已消耗的 `pairing_id` 返回不可重试的 `unauthenticated`（`pairing_unknown`），与 `e2e_handshake_failed` 明确区分。
  - 固定公钥不匹配、未知客户端公钥或错误 PSK 返回不可重试的 `unauthenticated`（`e2e_handshake_failed`）。
  - 握手期间发生的路由或传输中断（如 `instance_offline`、`unavailable`、`deadline_exceeded`、`cancelled`、断链）**必须**保留原有 `code` 与 `retryable` 标志，并附加 `details.stage = "e2e_handshake"`，使重试与重连策略在实例恢复后能正常恢复。
- **加密封装帧、重放窗口与会话恢复**：对 `call.open`、`stream.item`、`call.result`、`call.error` 使用 `counter (8 字节大端) || AES-256-GCM(key, 0x00000000 || counter, plaintext, aad)` 加密封装，AAD 为 `meshcall-e2e/1|<kind>|<call_id>|<service>|<method>|<direction>|<sequence>|<e2e_session>`。维护大小 **`1024`** 的滑动**重放窗口**，且必须在 AEAD 认证标签校验通过**之后**才推进窗口。透传 `Router` 合成的明文 `call.error`，但拒绝加密封装调用内的明文业务帧并返回 `unauthenticated`（`e2e_frame_rejected`）。收到 `e2e_session_unknown` 时仅断开当前连接与会话、重新握手，并**自动重试一次一元调用**（流式调用直接向上抛错）。
- **确定性测试向量**：在运行联调测试前，先用 `meshcall-router/conformance/testdata/noise_{nk,ik,ikpsk2}_25519_aesgcm_sha256.json` 与 `meshcall-router/conformance/testdata/e2e_handshakes.json` 对握手与帧编解码做逐字节校验。

### 错误码、解码与客户端本地校验

- **全部 10 个标准错误码**：完整映射 `invalid_argument`、`method_not_found`、`unauthenticated`、`permission_denied`、`deadline_exceeded`、`cancelled`、`unavailable`、`resource_exhausted`、`protocol_error`、`internal`，原样保留应用自定义错误码，并暴露 `retryable` 与 `details`（`source`、`reason`、`instance_id`、`attempts`、`violations` 列表 `{path, code, message}`）。
- **前向兼容解码**：解码响应与流条目时必须忽略未知字段。当收到的数据违反客户端生成契约时，抛出 `protocol_error`（`source: "client"`，`reason: "invalid_response"` 或 `"invalid_output_item"`）并附带脱敏后的 `details.violations`（绝不回显原始值）。见 [校验失败与可选/可空字段语义](protocol.md#校验失败与可选可空字段语义)。
- **元数据与配置校验**：发送前拒绝空元数据键（`invalid_argument`，`source: "client"`，`reason: "invalid_metadata"`）以及不区分大小写的 `meshcall-` 保留前缀键（`invalid_argument`，`source: "client"`，`reason: "reserved_metadata"`）。对于无效的静态配置（非法 URL 协议、非正上限或超时、非法 `idempotency_key` 字节长度、非法 `RetryPolicy` / `ReconnectPolicy`、不匹配的 E2E 配置），应在任何 I/O 前同步抛出符合目标语言习惯的配置异常（`meshcall-swift` 为 `ConfigurationError`，`meshcall-jvm` 为 `IllegalArgumentException`）。
<!-- /mc:block -->

<!-- mc:block id="clientrt.codegen-target" -->
## 2. 新增代码生成目标

所有单文件客户端生成器都位于 `meshcall-router/internal/codegen/`（每个目标一个 Go 文件：`golang.go`、`swift.go`、`kotlin.go`）。三个共享文件负责与语言无关的契约规约，保证不同语言从同一份契约生成的类型、嵌套关系、可选性与参数顺序完全一致：

- **`targets.go`**：在 `init()` 中调用 `registerTarget(Target{Language, Extension, Golden, FileName, Render})`。注册后，`internal/cli/generate.go`（`LookupTarget`、`Languages()`）与 golden 测试循环（`codegen_test.go` 中的 `Targets()`）会自动识别 `--language <name>`，无需再修改 CLI 代码。`TargetOptions` 透传 `--class-name`、`--package-name` 与 `--runtime-import`。
- **单文件输出路径约定（`TargetPath`）**：当 `--output` 以 `Target.Extension`（例如 `.swift` 或 `.kt`）结尾时，CLI 直接写入该文件路径；否则在 `--output` 目录下写入 `Target.FileName(service, opts)`。
- **`clientmodel.go`**：`BuildClientModel(service, naming, clientName)` 将 `.meshcall.json` 服务契约转换为语言无关的 `ClientModel`：
  - **`ClientModel.Targeted`**：当为 `true` 时，生成的客户端在构造函数中一次性绑定 `instance`（`boundInstance`），并在每次调用最后强制写入该实例 ID，防止调用方遗漏或按调用覆盖。
  - **`Types`（`TypeDecl`）**：包含 `DeclStruct`（内嵌匿名对象放入 `Nested`）、`DeclEnum`（**开放**字符串集合，以便新版本服务端新增取值时旧客户端仍可解码）与 `DeclAlias`（带 `AliasNullable`）。
  - **`Field`**：包含线上键名 `Key`、目标成员名 `Name`、`TypeExpr`、`Optional`、`RequiredNull` 以及 `Default` / `HasDefault`——严格保留“可选字段未传时省略”与“必填可空字段显式发送 `null`”的协议语义差异。
  - **`Methods`（`ClientMethod`）**：包含线上方法名 `Wire`、成员名 `Name`、`Shape`、展开的参数列表 `Params`（当无参数列表但请求体含必填字段时置 `WholeRequest`）、按结构体字段排序的 `RequestArgs`、`Response` / `Input` / `Output` 类型名、`Idempotent`（仅幂等 `unary` 方法为 `true`）与 `Deprecated`。
- **`naming.go`**：提供 `camelCase(value, fallback, upper, initialisms)` 与 `serviceBaseName(name)`。每个目标传入自己的 `Naming`（`TypeName`、`MemberName`、`ReservedParams`、`ReservedTypes`、`ReservedMembers`）及关键字转义函数；命名冲突会自动追加 `"Value"` 后缀。

### 对比两套现有客户端生成目标（`swift.go` vs. `kotlin.go`）

| 对比项 | `swift.go`（`--language swift`） | `kotlin.go`（`--language kotlin`） |
| --- | --- | --- |
| **后缀与 golden** | `.swift` / `client.swift`；`RuntimeImport` 默认 `"MeshCall"` | `.kt` / `client.kt`；`PackageName` 默认取 `GoPackageName(service)` |
| **缩写词与关键字转义** | `ID`、`URL`、`HTTP`、`JSON`、`API`、`IP`、`URI`、`UUID`；反引号转义（`swiftKeywords` 与调用点 `swiftLabel`） | `nil` 缩写表（`sessionId`、`HttpUrl`）；反引号转义（`kotlinKeywords`） |
| **结构体与 `RequiredNull`** | `public struct ...: Codable, Sendable, Hashable`；存在 `RequiredNull` 字段时生成自定义 `encode(to:)` 区分 `encode` 与 `encodeIfPresent` | 带 `@SerialName` 的 `@Serializable public data class`；`MeshCallJson` 启用 `encodeDefaults = false` + `explicitNulls = true`，`RequiredNull` 不带 `= null` 而可选字段默认 `= null` |
| **开放枚举（`DeclEnum`）** | `public struct <Name>: RawRepresentable, Codable, Sendable, Hashable, ExpressibleByStringLiteral` + `static let` 常量 | `public typealias <Name> = String` + `public object <Name>Values` 常量对象 |
| **定向客户端构造器** | `public init(_ rpc: any MeshCallRPC, instance: String)` | `public class <Client>(private val rpc: MeshCallRpc, private val boundInstance: String)` |
| **调用方法与 Java 互操作** | `async throws` 一元与客户端流、`ServerStream<Out>`、`DuplexCall<In, Out>`（接收 `DuplexCallOptions`） | Kotlin `suspend fun` / `Flow<Out>` / `DuplexCall<In, Out>`，**同时**为每个方法生成 `@JvmOverloads` 的 `<name>Async` Java 变体（`CompletableFuture<Res>`、`CallHandle` + `StreamObserver<Out>`、接收 `Iterable<In>` 的客户端流、`CompletableFuture<JavaDuplexCall<In, Out>>`；若与契约方法重名则自动编号 `Async2`、…） |

### 锁定与编译 golden 文件

1. 在每个待锁定的 `meshcall-router/internal/codegen/testdata/<case>/` 目录下创建空的 `<Golden>` 文件。
2. 在 `meshcall-router/` 下执行 `go test ./internal/codegen -update`，逐行审阅生成结果并提交。`codegen_test.go` 中的 `TestGeneratorsMatchGolden` 会自动遍历 `Targets()`。
3. **在 CI 中用目标运行时编译全部 golden 文件**，防止语法或运行时 API 漂移：
   - `scripts/check.sh swift` 会对所有 `testdata/*/client.swift` 执行 `swiftc -typecheck -swift-version 6`。
   - `meshcall-jvm/meshcall/build.gradle.kts` 将 `meshcall-router/internal/codegen/testdata`（排除与 `quickstart/` 重复的 `router/**`）直接加入 `test` Kotlin 源码集，由 `./gradlew build` 编译全部 `client.kt`。
<!-- /mc:block -->

<!-- mc:block id="clientrt.conformance" -->
## 3. 客户端一致性测试套件与全部 42 项场景

纯客户端运行时通过 [`meshcall-router/conformance/CLIENTS.md`](../../meshcall-router/conformance/CLIENTS.md) 定义的共享客户端一致性测试框架进行验证。与服务端一致性测试（`FIXTURE.md`）不同，这里由被测运行时在自身测试框架（XCTest、JUnit 等）中主动发起调用，接入受控的实时环境。

### `meshcall-conformance env` 行协议

在每个测试类或测试套件中启动一次共享环境：

```bash
meshcall-conformance env --fixture "<command that starts a FIXTURE.md program>"
```

该二进制会启动一个开发模式 `Router`、前置一台可暂停的 TCP 代理以及指定的 fixture（任意运行时的均可：`meshcall-go/bin/conformance-fixture`、`node meshcall-ts/dist/conformance/fixture.js` 或 `uv run --project meshcall-py --locked python meshcall-py/conformance/fixture.py`），等待 `conformance.v1.Fixture`（以及 `conformance.v1.Targeted`、`conformance.v1.Vault`、`conformance.v1.Paired`）注册完成，然后在 stdout 输出一行就绪 JSON：

```json
{"kind":"env.ready","router_url":"ws://127.0.0.1:PORT","instance_id":"fixture-1","e2e_key":"<base64url>","e2e_client_key":"<base64url>","e2e_pairings":[{"id":"pair-1","psk":"<base64url>"}]}
```

- **`env.ready` 字段说明**：`router_url` 指向 TCP 代理；`instance_id` 为 `"fixture-1"`；`e2e_key` 为 fixture 的 X25519 公钥；`e2e_client_key` 为 fixture 已预授权用于 `IK` 握手的客户端私钥；`e2e_pairings` 提供 **4 组一次性配对凭据**供 `IKpsk2` 测试使用（已消耗的配对需等 `restart_fixture` 后重置）。
- **stdin / stdout 控制命令**：每向 stdin 写入一行 `{"command":"<name>"}`，待执行完成后从 stdout 读取一行 `{"ok":true}` 或 `{"ok":false,"error":"..."}`：

| 命令 | 效果 |
| --- | --- |
| `restart_router` | 不发送关闭帧直接切断所有代理中的客户端连接，在原端口重启 `Router`（清空内存中的隧道与令牌），待 fixture 重新注册后返回 |
| `pause_router` | 暂停代理双向字节转发但不关闭 TCP（模拟移动端挂起或网络黑洞） |
| `resume_router` | 恢复代理双向字节转发 |
| `restart_fixture` | 终止并重启 fixture（清空其 E2E 会话与已配对客户端状态），待重新注册后返回 |
| `stop_fixture` | 停止 fixture 并等待其注销（用于测试 `instance_offline`） |
| `start_fixture` | 在 `stop_fixture` 之后重新启动 fixture，待注册后返回 |
| `stop` | 立即终止测试环境与 fixture 整个进程组 |

- **环境变量与参考 Harness**：支持 `MESHCALL_CONFORMANCE_BINARY`（未设置时自行构建 `cmd/meshcall-conformance`）以及 `MESHCALL_FIXTURE`（或指定 Go fixture 的 `MESHCALL_FIXTURE_BINARY`），使同一套测试能分别跑在 Go、TypeScript 与 Python fixture 上。参考实现见 [`meshcall-swift/Tests/MeshCallTests/LiveMesh.swift`](../../meshcall-swift/Tests/MeshCallTests/LiveMesh.swift) 与 [`meshcall-jvm/meshcall/src/test/kotlin/io/github/t4wefan/meshcall/Harness.kt`](../../meshcall-jvm/meshcall/src/test/kotlin/io/github/t4wefan/meshcall/Harness.kt)。

### 注册运行时与测试标记强校验

新增 `meshcall-router/conformance/clients_<runtime>.go`，向 `ClientRuntimes` 追加一条 `ClientRuntime` 记录：

- **`clients_swift.go`**：`Name: "swift"`，`Tests: "meshcall-swift/Tests"`，跳过 `duplex.no_idempotency_key`（由 `DuplexCallOptions` 在编译期禁止）与 `auth.credential_source`（`#83`）。
- **`clients_jvm.go`**：`Name: "jvm"`，`Tests: "meshcall-jvm/meshcall/src/test"`（注意为嵌套 Gradle 模块路径），跳过 `auth.credential_source`（`#83`）。

在每个对应的测试函数旁添加注释标记 `// conformance-scenario: <id>`（由正则 `conformance-scenario: ([a-z0-9_.]+)` 扫描）。[`meshcall-router/conformance/clients_test.go`](../../meshcall-router/conformance/clients_test.go) 中的 `TestClientRuntimesCoverEveryScenario` 会随每次 CI 的 `go test ./conformance` 执行；若 `ClientScenarios` 中存在任何未覆盖、拼写未知，或同时被标记又被跳过的场景，测试将直接失败。

### 全部 42 项 `ClientScenarios`（`conformance/clients.go`）

| 分类 | 场景 ID | 客户端必须验证的行为 |
| --- | --- | --- |
| **一元调用与路由（8）** | `unary.round_trip` | `echo` 原样返回输入；忽略响应中的未知字段 |
| | `unary.invalid_request` | 服务端契约校验失败返回 `invalid_argument`（`source: "server"`，`reason: "request"`）与 `violations`；连接保持可用 |
| | `unary.invalid_response` | `bad_response` 透传服务端返回的 `internal`（`reason: "invalid_response"`） |
| | `unary.undecodable_response` | 响应无法按客户端类型解码时抛出 `protocol_error`（`source: "client"`，`reason: "invalid_response"`）并附带 `violations` |
| | `unary.application_error` | `fail` 原样传递 `code`、`message`、`retryable` 与 `details`；无幂等键时不重试 |
| | `unary.retry` | 携带 `idempotency_key` 的可重试错误触发重试；最终错误带 `details.attempts` |
| | `targeted.instance` | 定向服务缺少 `instance_id` 报 `instance_required`、按实例 ID 路由、未知实例报 `instance_unknown` |
| | `router.method_not_found` | 调用未知方法返回 `method_not_found` |
| **流式与双向流（7）** | `stream.server_credit` | 超过初始 `16` 额度的服务端流能够完整、有序接收 |
| | `stream.concurrent` | 单连接上并发多条服务端流各自维护独立信用额度 |
| | `stream.early_exit` | 提前退出流消费发送 `call.cancel`；连接保持可用 |
| | `stream.client_stream` | 客户端流发送全部条目、发送 `stream.end` 并返回最终结果 |
| | `duplex.interleaved` | 输入开启期间双向交替收发条目；半关闭输入后正常结束 |
| | `duplex.server_half_close` | 服务端输出结束后，调用方输入仍可保持打开 |
| | `duplex.no_idempotency_key` | 双向流调用禁止携带 `idempotency_key`（或在编译期禁止） |
| **超时与取消（5）** | `deadline.server` | 服务端执行 `timeout_ms` 返回不可重试的 `deadline_exceeded` |
| | `deadline.idle` | 客户端本地执行输出流 `idle_timeout_ms`：`deadline_exceeded`（`source: "client"`，`reason: "idle"`） |
| | `deadline.connect` | 调用预算涵盖建连阶段；无端监听时返回可重试 `unavailable` |
| | `deadline.handshake` | 调用预算涵盖无应答握手：在 `timeout + grace` 内返回 `deadline_exceeded`（`source: "client"`） |
| | `cancel.caller` | 调用方取消在本地结束为 `cancelled`，且服务端处理器收到 `call.cancel` |
| **元数据与帧大小（3）** | `metadata.round_trip` | 请求 `metadata` 送达处理器，响应 `trailers` 送达调用方 |
| | `metadata.reserved` | `meshcall-` 前缀元数据在发送前被拒绝：`invalid_argument`（`reason: "reserved_metadata"`） |
| | `frame_size.request` | 超大请求仅令当前调用失败：`resource_exhausted`（`source: "client"`，`reason: "frame_too_large"`） |
| **隧道与端到端加密（15）** | `tunnel.scope` | 隧道仅可访问该实例授权范围内的服务（越权报 `tunnel_scope`）并携带签发身份 |
| | `tunnel.revoked` | 撤销隧道时以 `unauthenticated`（`tunnel_revoked`）终止在途调用；后续调用直接报同错且不再重连 |
| | `e2e.all_shapes` | E2E 隧道对全部 4 种调用形态加密封装；客户端正确解封错误消息与 `details` |
| | `e2e.wrong_key` | 固定的 `e2e_key` 与实例不匹配时握手失败：`unauthenticated`（`e2e_handshake_failed`） |
| | `e2e.handshake_instance_offline` | E2E 握手期间实例离线时保留可重试 `unavailable`（`reason: "instance_offline"`，`stage: "e2e_handshake"`），实例回归后恢复 |
| | `e2e.required` | 要求 E2E 的实例在开启普通隧道时拒绝并返回 `tunnel_rejected` |
| | `e2e.agreement` | `mtun_e2e.` 缺少 `e2e_key`（或普通凭据传 `e2e_key`）在建连前即被拒绝 |
| | `e2e.session_lost` | `restart_fixture` 后收到 `e2e_session_unknown` 会重新握手并自动重试一次一元调用 |
| | `e2e.test_vector` | Noise 握手结果匹配 `noise_{nk,ik,ikpsk2}_25519_aesgcm_sha256.json` 与 `e2e_handshakes.json` |
| | `e2e.ik` | 使用已授权客户端私钥访问 `conformance.v1.Paired`；对端报告 `Noise_IK_25519_AESGCM_SHA256` 与客户端公钥 |
| | `e2e.ik_unknown_key` | 未授权客户端私钥导致握手失败：不可重试 `unauthenticated`（`e2e_handshake_failed`） |
| | `e2e.peer_required` | 未认证客户端（`NK`）被 `conformance.v1.Paired` 拒绝（`permission_denied` / `e2e_peer_required`），但仍可访问 `Fixture` |
| | `e2e.pairing` | 未使用配对访问 `Paired`（报告 `Noise_IKpsk2_25519_AESGCM_SHA256` 与 `pairing_id`）；另一密钥复用同一配对报 `pairing_unknown`；已配对密钥不带配对即可用 `IK` 访问 `Paired` |
| | `e2e.pairing_wrong_psk` | 错误 PSK 报 `e2e_handshake_failed` 且不消耗配对；换用正确 PSK 后可成功配对 |
| | `e2e.pairing_reconnect` | 配对确认后经历断链（`pause_router` → `checkConnection` → `resume_router`），重新以 `IK` 握手并成功访问 `Paired` |
| **重连与凭据源（4）** | `reconnect.router_restart` | `restart_router` 使在途调用以可重试 `unavailable` 失败；下次调用自动重连 |
| | `reconnect.dead_socket` | `pause_router` 触发僵死连接断开并可重试失败；下次调用自动重连 |
| | `reconnect.failover` | 配置多个 `Router` URL 时自动跳过不可达端点 |
| | `auth.credential_source` | 使用动态凭据源建连；隧道撤销后下次调用从源拉取新凭据并成功；若新凭据仍被拒则以 `unauthenticated` 失败 |

### 共用 `env` 时的熔断器陷阱

共用同一个 `meshcall-conformance env` 的多个测试会共享 `Router` 的按实例熔断器（`meshcall-router/internal/router/breaker.go`）：来自 fixture 实例的**连续 5 次失败**（`internal`、`unavailable` 或 `Router` 侧触发的 `deadline_exceeded`）会打开熔断器并将 `fixture-1` 从路由中摘除 **`10s`**，导致后续原本正常的测试无辜报 `unavailable`（`circuit_open`）。

规避方式：

- 在故意制造失败的测试（如 `unary.retry`、`deadline.server`）末尾补发一次成功的 `echo` 调用，将连续失败计数清零。
- 将连续故意失败次数控制在 5 次以内，或借助 `restart_fixture` / `restart_router` 重置熔断器状态。
<!-- /mc:block -->

<!-- mc:block id="clientrt.repo-wiring" -->
## 4. 仓库、CI 与文档接线

运行时、代码生成目标与 42 项一致性测试在本地全部通过后，按以下清单接入仓库的检查、生成与文档体系：

| 文件 | 需要补充的内容 | 参考范例 |
| --- | --- | --- |
| [`scripts/check.sh`](../../scripts/check.sh) | 新增 `<runtime>_checks` 函数：构建 `meshcall-conformance` 与 Go fixture、运行运行时单元测试与一致性测试、编译或类型检查全部代码生成 golden 以及运行 demo；将 `<runtime>` 加入 `all`、`case` 分发与用法提示。 | `swift_checks`（`swiftc -typecheck` + iOS 模拟器构建 + `ts2swift`）、`jvm_checks`（`./gradlew --no-daemon --quiet build`） |
| [`.github/workflows/ci.yml`](../../.github/workflows/ci.yml) | 新增独立 CI job，在对应的运行环境与工具链上执行 `scripts/check.sh <runtime>`。 | `swift`（`macos-latest`）、`jvm`（`ubuntu-latest` + `actions/setup-java@v4` Temurin JDK `17`） |
| [`scripts/regenerate.sh`](../../scripts/regenerate.sh) | 新增用于重新生成已提交 demo 或一致性客户端的目标，并加入默认 `TARGETS` 列表，使 `drift` CI job 持续守护生成产物漂移。 | `ts2swift`（`demo/ts2swift`）、`kotlin`（`FixtureClient.kt`、`TargetedClient.kt`、`ShowcaseServiceClient.kt`） |
| [`docs/router.md`](../router.md) 与 [`docs/zh-CN/router.md`](router.md) | 在中英文两份 `meshcall generate` CLI 参考中补充新的 `--language` 取值。 | [CLI 与标志全量参考](router.md#cli-与标志全量参考) |
| [`docs/architecture.md`](../architecture.md) 与 [`docs/zh-CN/architecture.md`](architecture.md) | 在中英文架构文档的运行时能力矩阵与概览中补充该运行时。 | `docs/zh-CN/architecture.md` |
| [`README.md`](../../README.md) 与 [`README.zh-CN.md`](../../README.zh-CN.md) | 在根目录中英文 README 中补充包目录、环境前置与能力矩阵行。 | `meshcall-swift/` 与 `meshcall-jvm/` 条目 |
| [`CONTRIBUTING.md`](../../CONTRIBUTING.md) 与 [`CONTRIBUTING.zh-CN.md`](../../CONTRIBUTING.zh-CN.md) | 补充本地工具链前置条件与 `scripts/check.sh <runtime>` 检查命令。 | `CONTRIBUTING.zh-CN.md` |
| [`skills/meshcall/SKILL.md`](../../skills/meshcall/SKILL.md) | 补充新的 `--language` 值与客户端能力说明，并运行 `scripts/regenerate.sh skill` 同步 Go CLI 内嵌镜像（`meshcall-router/internal/skill/SKILL.md`）。 | `scripts/regenerate.sh skill` |
| [`AGENTS.md`](../../AGENTS.md) | 在 "What MeshCall is" 补充运行时目录，并在 "Conventions" 补充对应分支 domain 缩写（如 `swift`、`jvm`）。 | `AGENTS.md` |
| [`docs/blocks.config.json`](../blocks.config.json) | 注册新增的双语文档文件/块并将 `sources` 锚定到新运行时的关键源码文件，随后执行 `node scripts/docs-blocks.mjs lock` 与 `scripts/check.sh docs`。 | `scripts/docs-blocks.mjs` |
<!-- /mc:block -->
