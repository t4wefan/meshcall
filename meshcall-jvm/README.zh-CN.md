<!-- mc:block id="pkg.jvm.overview" -->
# MeshCall JVM 运行时（Kotlin、Java、Android）

[English](./README.md) | **简体中文**

`meshcall-jvm` 是 [MeshCall](../README.zh-CN.md) 面向 JVM 与 Android 的纯客户端运行时。Kotlin、Java 与 Android 应用通过 MeshCall `Router`，在单条多路复用 WebSocket 连接上使用 MeshCall 逻辑协议（`meshcall/1`，见 [`docs/zh-CN/protocol.md`](../docs/zh-CN/protocol.md)）调用 Python、TypeScript 或 Go 服务，并保持完全一致的逻辑帧、错误码、`details` 键、截止时间、流控、隧道、端到端加密（E2E）与集群故障转移语义。

| 维度 | 规格说明 |
| --- | --- |
| **目标平台与字节码** | JVM `11` 字节码（使用 JDK `17` 构建与测试）；Android `minSdk 24` |
| **支持语言** | Kotlin `2.1+`（协程与 `Flow`）+ Java（基于 `CompletableFuture` 与 `StreamObserver` 的 `*Async` 方法） |
| **角色** | 纯客户端运行时（不支持注册服务与 `LocalRouter`） |
| **传输协议** | `ws://` 与 `wss://`（OkHttp；单条出站消息有效上限 `16 MiB`；凭据经 `Authorization` 升级头发送） |
| **安全与高可用** | 隧道（`mtun_`）、端到端加密封装（`Noise_NK_25519_AESGCM_SHA256`、`Noise_IK_25519_AESGCM_SHA256`、`Noise_IKpsk2_25519_AESGCM_SHA256`）、内置 `registry` / `auth` / `tunnels`、集群 `meshcall.router.v1.Endpoints/list` 自动发现与故障转移 |
| **代码生成** | `meshcall generate --language kotlin`（`kotlinx.serialization` 模型 + `suspend`/`Flow` + Java `*Async` 方法） |
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.install" -->
## 安装

Gradle 坐标为 `io.github.t4wefan:meshcall:0.5.1`。在发布至 Maven Central 之前，可通过 Gradle included build 从本仓库检出目录或 submodule 引入 `meshcall-jvm`：

```kotlin
// settings.gradle.kts
includeBuild("path/to/meshcall/meshcall-jvm")

// build.gradle.kts
plugins {
    kotlin("plugin.serialization") // 生成客户端依赖 kotlinx.serialization
}
dependencies {
    implementation("io.github.t4wefan:meshcall:0.5.1")
}
```

### 依赖与兼容性

- **Kotlin 与 Gradle**：要求 Kotlin `2.1+` 以及同版本的 `kotlin("plugin.serialization")` 插件。运行时元数据锁定为 Kotlin `2.2`（Kotlin `2.1`+ 编译器均可读取），使用 JDK `17` 工具链编译为 Java `11` 字节码。
- **运行时依赖库**：以 `api` 暴露 `kotlinx-coroutines-core`（`1.10.2+`）、`kotlinx-serialization-json`（`1.8.1+`）与 `com.squareup.okhttp3:okhttp`（`5.5.1`），并以 `implementation` 引入 `org.bouncycastle:bcprov-jdk18on`（`1.87`），仅用于纯 Java 的 RFC 7748 X25519 实现。
- **Android `minSdk 24` 与 R8 / ProGuard**：除 `kotlinx.serialization`、协程与 OkHttp 自带规则外无需额外 keep 规则——运行时完全不使用反射。R8 会裁掉所有未用到的 BouncyCastle 类，仅残留约 `100 KiB` 的 multi-release 资源，可在 Android 构建中排除：

```kotlin
android {
    packaging {
        resources.excludes += "META-INF/versions/*/org/bouncycastle/**"
    }
}
```
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.client-codegen" -->
## 代码生成与服务调用

从任意 Python `module:Class` 或跨语言可移植契约（`.meshcall.json`）生成类型化 Kotlin/Java 客户端：

```bash
uv run meshcall generate my_app.service:Chat --language kotlin \
  --package-name com.example.chat --output app/src/main/kotlin/com/example/chat
meshcall generate chat.meshcall.json --language kotlin \
  --package-name com.example.chat --output Chat.kt
```

代码生成会产出单个自包含文件（`<Name>Client.kt`，如 `demo.v1.Chat` → `ChatClient.kt`），包含 `@Serializable` 载荷模型、Kotlin `suspend`/`Flow` 方法以及 Java `*Async` 重载。不要手动修改生成文件；契约变化后重新生成即可。

### Kotlin 中的全部 4 种调用形态

```kotlin
import io.github.t4wefan.meshcall.*
import kotlinx.coroutines.launch

val mesh = Mesh(Router("wss://router.example.com"), MeshOptions(token = "mk_…"))
val chat = ChatClient(mesh).withOptions(CallOptions.DEFAULT.withTimeoutMs(10_000))

// 1. 一元调用（unary：suspend）
val reply = chat.send(text = "hi")

// 2. 服务端流（server_stream：冷 Flow；collectWithTrailers 返回服务端尾部元数据）
val trailers = chat.watch(room = "general").collectWithTrailers { event ->
    println(event)
}

// 3. 客户端流（client_stream：传入 Flow，suspend 返回结果）
val total = chat.upload(name = "a.txt", items = chunks)

// 4. 双向流调用（duplex：收集输出须与发送并发，避免耗尽信用额度而阻塞）
chat.talk().use { call ->
    launch { call.output.collect { println(it) } }
    call.send(Line("hello"))
    call.closeSend()
    call.await()
    println(call.trailers)
}
mesh.close()
```

### Java 中的全部 4 种调用形态（`*Async`）

每个生成方法都提供基于 JDK `8+` / Android API `24+` 原语的 `*Async` 变体（无需引入响应式库）：

- `unary` / `client_stream`：返回 `CompletableFuture<T>`（取消 future 即取消调用；客户端流输入接受 `Iterable<Item>`，内部经 `javaItems` 在 `Dispatchers.IO` 迭代）。
- `server_stream`：将条目推送给 `StreamObserver<Item>` 并返回 `CallHandle`（调用 `handle.cancel()` 发送 `call.cancel`）。条目信用额度（初始 `16` 条，每消费 1 条补发 `+1`）仅在 `onNext` 返回后发放，因此消费慢的观察者会自动对服务端施加背压。
- `duplex`：返回 `CompletableFuture<JavaDuplexCall<In, Out>>`，其 `send(item)` 与 `closeSend()` 严格按调用顺序串行执行并返回 `CompletableFuture<Void?>`。

```java
try (Mesh mesh = new Mesh(new Router("wss://router.example.com"), MeshOptions.DEFAULT.withToken("mk_…"))) {
    ChatClient chat = new ChatClient(mesh);
    Reply reply = chat.sendAsync("hi").get();

    CallHandle handle = chat.watchAsync("general", new StreamObserver<Event>() {
        @Override public void onNext(Event event) { /* 处理条目 */ }
        @Override public void onCompleted(Map<String, String> trailers) { /* 流正常结束 */ }
        @Override public void onError(Throwable error) { /* 处理错误 */ }
    });

    Total total = chat.uploadAsync("a.txt", items).get();

    JavaDuplexCall<Line, Line> talk = chat.talkAsync(lineObserver).get();
    talk.send(new Line("hello"));
    talk.closeSend().get();
}
```

### 定向服务、选项、类型映射与原始调用

- **定向服务**：`targeted: true` 服务的生成客户端在**构造期绑定 `instance`**——Kotlin 写 `SessionsClient(mesh, "a")`，Java 写 `new SessionsClient(mesh, "a")`——而非每次调用作为首个参数传入。`withOptions(...)` 会保留已绑定的实例。
- **作用域与单次调用选项**：可在 `Mesh` 或任意生成客户端上链式调用 `.withOptions(CallOptions.DEFAULT.withTimeoutMs(5_000))`，或传入尾随 `options: CallOptions`。标注为幂等的方法会自动设置 `idempotent = true`。
- **JSON Schema 到 Kotlin 类型映射**（由 `MeshCallJson` 编解码，配置为 `ignoreUnknownKeys = true`、`encodeDefaults = false`、`explicitNulls = true`）：

| JSON Schema | 生成的 Kotlin 类型 |
| --- | --- |
| `integer` / `number` / `string` / `boolean` | `Long` / `Double` / `String` / `Boolean` |
| `array`、带 `additionalProperties` 的对象 | `List<T>`、`Map<String, T>` |
| 带属性的 `object` | `@Serializable data class`（内联对象生成嵌套类，如 `Request.Diff`） |
| 字符串 `enum` | `String` 的 `typealias` 外加列出已知常量的 `*Values` 对象（开放集合；新版本服务端新增取值仍可正常解码） |
| 可选字段或可空字段 | `T? = null`；保持默认值的可选字段不编码（`encodeDefaults = false`）以应用服务端默认值；带 Schema 默认值的参数同步成为 Kotlin 参数默认值 |
| 多种类型的联合 | `JsonElement` |

- **原始调用**：不使用代码生成时，`Mesh`（`MeshCallRpc`）提供直接收发 `JsonElement` 的 `unary`、`serverStream`、`clientStream` 与 `duplex`；`io.github.t4wefan.meshcall` 包内的类型化扩展函数支持传入 `SerializationStrategy` / `DeserializationStrategy` 并使用 `MeshCallJson`。
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.tunnels-e2e" -->
## 隧道、端到端加密与内置 Router 客户端

### 隧道凭据与公钥固定

隧道凭据（`mtun_` 或 `mtun_e2e.`）将 `Mesh` 限定至单个目标实例（`instance_id` 由 `Router` 隐含补齐）。设置 `e2eKey` 后，所有业务调用的载荷、元数据与错误信息/详情均端到端加密封装（默认使用 `Noise_NK_25519_AESGCM_SHA256`）：

```kotlin
val mesh = Mesh(
    Router("wss://router.example.com"),
    MeshOptions(tunnel = credential, e2eKey = instancePublicKey), // 两者均来自签发方
)
val sessions = SessionsClient(mesh)
```

- **连接前一致性校验**：若同时设置了多个 `token`/`credentials`/`tunnel`、把 `mtun_` 传入 `token`/`credentials`、端到端凭据 `mtun_e2e.` 缺少 `e2eKey`，或非 `mtun_e2e.` 凭据配了 `e2eKey`，`Mesh` 构造函数会同步抛出 `IllegalArgumentException`。
- **绝不降级**：客户端始终向固定的 `e2eKey` 发起握手（绝不采信 `Router` 提供的公钥），也绝不退回明文。内置 `Router` 服务调用（`meshcall.router.*`）保持明文；若加密封装调用收到明文内容帧，客户端会以 `UnauthenticatedException`（`reason` 为 `e2e_frame_rejected`）拒绝该调用。

### 客户端认证（`IK`）与一次性配对（`IKpsk2`）

要让客户端使用自己的 X25519 密钥向实例证明身份（`Noise_IK_25519_AESGCM_SHA256`），先生成一次密钥对并传入 `E2EIdentity`：

```kotlin
val key = E2EKeyPair.generate() // 将 key.privateKey 妥善存入安全存储
val pub = E2EKeyPair.publicKey(key.privateKey)

val mesh = Mesh(
    Router("wss://router.example.com"),
    MeshOptions(
        tunnel = credential,
        e2eKey = instancePublicKey,
        e2eIdentity = E2EIdentity(key.privateKey, instanceId),
    ),
)
```

首次带外配对（例如扫描实例设备上展示的二维码，绝不经过 `Router`）时，附加 `E2EPairing(id, psk)`：

```kotlin
val identity = E2EIdentity(key.privateKey, qr.instanceId, E2EPairing(qr.pairingId, qr.psk))
val mesh = Mesh(
    Router("wss://router.example.com"),
    MeshOptions(tunnel = credential, e2eKey = qr.instanceKey, e2eIdentity = identity),
)
mesh.connect() // 执行 Noise_IKpsk2_25519_AESGCM_SHA256 与配对确认
```

Java 构建方式：`new E2EIdentity(privateKey, instanceId).withPairing(new E2EPairing(id, psk))` 以及 `MeshOptions.DEFAULT.withTunnel(…).withE2eKey(…).withE2eIdentity(identity)`。

- **握手与配对确认**：首次连接使用 `Noise_IKpsk2_25519_AESGCM_SHA256` 并在任何业务调用前完成配对确认（确认超时 `120s` 加客户端截止宽限，允许实例端等待人工批准）。确认通过后，同一个 `Mesh` 后续的所有握手（含重连）会自动切换为 `Noise_IK_25519_AESGCM_SHA256`。应用应持久化已配对状态，后续新建 `Mesh` 时不再传入 `pairing`。客户端绝不会从 `IK` 或 `IKpsk2` 降级回 `NK`。
- **连接前校验与脱敏**：`e2eIdentity` 缺少 `e2eKey`、非 32 字节无填充 base64url 密钥/PSK、`instanceId` 为空或 `pairing.id` 不在 `1`–`128` 字节（UTF-8）范围内，均在构造期抛出 `IllegalArgumentException`。`E2EKeyPair`、`E2EIdentity` 与 `E2EPairing` 的 `toString()` 均屏蔽密钥材料。
- **E2E 失败与恢复契约**：

| 异常子类（`code`） | `reason` / `details.stage` | 可重试 | 触发条件与恢复方式 |
| --- | --- | --- | --- |
| `UnauthenticatedException`（`unauthenticated`） | `pairing_unknown` | `false` | 未知、已消耗或已过期的 `pairing_id`（与 `e2e_handshake_failed` 明确区分）。需重新获取带外配对信息。 |
| `UnauthenticatedException`（`unauthenticated`） | `e2e_handshake_failed` | `false` | 客户端公钥未知（`IK`）、PSK 错误（`IKpsk2`）或固定的 `e2eKey` 不匹配。需重新配对或核对固定公钥。 |
| `PermissionDeniedException`（`permission_denied`） | `e2e_peer_required` | `false` | 服务端要求客户端认证（`require_e2e_peer`），但隧道使用 `NK`。需提供 `e2eIdentity`。 |
| `UnauthenticatedException`（`unauthenticated`） | `e2e_session_unknown` | `false` | 实例重启导致 E2E 会话表丢失。客户端仅断开该连接，在新连接上重新握手并自动重试 `unary` 调用**一次**；流式调用会失败并需重新收集。 |
| 任意非认证 `MeshCallException` | `details["stage"] == "e2e_handshake"` | 视错误而定 | 握手或配对确认期间发生断链、超时或 `Router` 错误；`details` 中保留 `stage` 便于排障。 |
| `UnauthenticatedException`（`unauthenticated`） | `tunnel_revoked`（关闭码 `4401`） | `false` | 隧道已被吊销。`Mesh` 会缓存此拒绝状态；需向签发方申请新的隧道凭据。 |

### 内置 Router 客户端（`mesh.registry`、`mesh.auth`、`mesh.tunnels`）

> [!NOTE]
> 以上三套内置 Router 客户端**仅提供 Kotlin `suspend` 方法**，**没有 Java `*Async` 包装**。

| 属性 | 内置 Router 服务 | 方法签名（Kotlin `suspend`） |
| --- | --- | --- |
| `mesh.registry`（`RegistryClient`） | `meshcall.router.v1.Registry` | `list(options)` → `List<RegistryService>`；`describe(service, options)` → `RegistryService` |
| `mesh.auth`（`AuthClient`） | `meshcall.router.v1.AuthService` | `whoami(options)` → `RouterIdentity`；`issueToken(scopes, ttlSeconds = 900, principal = null, options)` → `IssuedToken`；`renewToken(tokenId, ttlSeconds, options)` → `RenewedToken`；`listTokens(options)` → `List<TokenInfo>`；`revokeToken(tokenId, options)` → `Boolean` |
| `mesh.tunnels`（`TunnelsClient`） | `meshcall.router.v1.TunnelService` | `open(instance, scopes, principal, ttlSeconds = 3600, maxConnections = null, e2eKey = null, options)` → `OpenedTunnel`；`revoke(tunnelId, options)` → `Boolean`；`list(options)` → `List<TunnelInfo>` |

线级与 Router 规则详见 [`docs/zh-CN/protocol.md#隧道`](../docs/zh-CN/protocol.md#隧道)、[`docs/zh-CN/protocol.md#端到端加密`](../docs/zh-CN/protocol.md#端到端加密) 与 [`docs/zh-CN/router.md#内置-router-服务`](../docs/zh-CN/router.md#内置-router-服务)。
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.errors-policies" -->
## 错误层级、选项、策略与拦截器

### 异常层级

- **同步配置错误**在发起任何 I/O 前直接抛出 `IllegalArgumentException`（空或非 `ws(s)://` 的 `Router` 地址、冲突的 `token`/`credentials`/`tunnel`、非法 E2E/配对密钥或组合、非正数限额、非法 `CallOptions` 或非法策略）。
- **RPC 与运行时错误**均继承自 `MeshCallException`（含 `code: String`、`message`、`retryable: Boolean`、`details: JsonObject?`，以及 `.source`、`.reason`、`.instanceId`、`.attempts`）。`MeshCallException.fromCode` 将全部 10 个标准协议错误码（`ErrorCode.*`）映射为专用子类；应用自定义错误码保持普通 `MeshCallException`：

| 异常子类 | `ErrorCode` 常量（线级 `code`） | 附加字段与行为说明 |
| --- | --- | --- |
| `InvalidArgumentException` | `ErrorCode.INVALID_ARGUMENT`（`invalid_argument`） | `.violations: List<Violation>`（`path`、`code`、`message`）；本地 `meshcall-*` 元数据键以 `reserved_metadata` 拒绝（空键为 `invalid_metadata`） |
| `MethodNotFoundException` | `ErrorCode.METHOD_NOT_FOUND`（`method_not_found`） | — |
| `UnauthenticatedException` | `ErrorCode.UNAUTHENTICATED`（`unauthenticated`） | 关闭码 `4401`（`tunnel_revoked`、`tunnel_closed`、`key_changed`、`token_revoked`）会被缓存，后续调用立即返回同一异常 |
| `PermissionDeniedException` | `ErrorCode.PERMISSION_DENIED`（`permission_denied`） | 关闭码 `1008` 映射为 `policy_violation`；关闭码 `4403` 按 HTTP `403` 映射 |
| `DeadlineExceededException` | `ErrorCode.DEADLINE_EXCEEDED`（`deadline_exceeded`） | 本地超时标记 `source = "client"`；流空闲超时标记 `reason` 为 `idle` |
| `CallCancelledException` | `ErrorCode.CANCELLED`（`cancelled`） | **不是**协程 `CancellationException`，便于调用方将对端取消当作常规错误捕获 |
| `UnavailableException` | `ErrorCode.UNAVAILABLE`（`unavailable`） | 断链标记 `retryable = true`；关闭码 `4503` 按 HTTP `503` 映射 |
| `ResourceExhaustedException` | `ErrorCode.RESOURCE_EXHAUSTED`（`resource_exhausted`） | 超大帧仅使该次调用失败并标记 `frame_too_large`；关闭码 `4429` 按 HTTP `429` 映射 |
| `ProtocolErrorException` | `ErrorCode.PROTOCOL_ERROR`（`protocol_error`） | `.violations: List<Violation>`；反序列化不匹配标记 `invalid_response` 或 `invalid_output_item` |
| `InternalException` | `ErrorCode.INTERNAL`（`internal`） | — |

### 选项与策略默认值

在 Java 中从 `MeshOptions.DEFAULT` 出发，链式调用 `.withToken(...)`、`.withCredentials(...)`、`.withTunnel(...)`、`.withE2eKey(...)`、`.withE2eIdentity(...)`、`.withPeerId(...)`、`.withPingIntervalMs(...)`、`.withPingTimeoutMs(...)`、`.withDeadlineGraceMs(...)`、`.withHandshakeTimeoutMs(...)`、`.withMaxFrameSize(...)`、`.withHttpClient(...)`、`.withInterceptors(...)`、`.withReconnect(...)`、`.withRetry(...)`。

| 类型与属性 | 默认值 | 边界与行为 |
| --- | --- | --- |
| `MeshOptions.token` / `credentials` / `tunnel` | `null` | 至多三选一（`RouterCredentials.bearer(...)` 或 `.basic(...)`）；随 WebSocket 升级请求的 `Authorization` 头发送 |
| `MeshOptions.peerId` | `null` → 随机 UUID 十六进制串 | 未指定时自动生成 32 位小写十六进制 ID |
| `MeshOptions.pingIntervalMs` / `pingTimeoutMs` | `15_000L`（`15s`）/ `10_000L`（`10s`） | `pingIntervalMs = null` 或 `0` 禁用心跳保活；`pingTimeoutMs > 0` |
| `MeshOptions.deadlineGraceMs` | `null` → `max(1s, 10%)` | 超过 `CallOptions.timeoutMs` 后等待对端超时的本地宽限期，超时后发送 `call.cancel`；必须 `>= 0` |
| `MeshOptions.handshakeTimeoutMs` | `10_000L`（`10s`） | 必须 `> 0`；配对确认单独使用 `120s`（加客户端宽限） |
| `MeshOptions.maxFrameSize` | `64 MiB`（`DEFAULT_MAX_FRAME_SIZE`） | 必须 `> 0`；**OkHttp 对单条出站消息硬性限制为 `16 MiB`**（更大载荷请改用流式传输） |
| `MeshOptions.httpClient` | `null` → 惰性共享 `OkHttpClient` | **在 Android 上请传入应用共享的 `OkHttpClient`**，以复用其调度器与连接池，避免额外创建第二套连接池 |
| `MeshOptions.interceptors` | `emptyList()` | 仅支持 Kotlin `suspend` `ClientInterceptor`（首位位于最外层；包裹每次重试尝试；可改写 `info.options` 并在 `next` 返回后读取 `info.trailers`） |
| `CallOptions`（`CallOptions.DEFAULT`） | 全为 `null` / `idempotent = false` | 不可变对象，提供 `.withTimeoutMs`、`.withIdleTimeoutMs`、`.withMetadata`、`.withMetadataEntry`、`.withIdempotencyKey`（`1`–`128` 字节）、`.withIdempotent`、`.withInstance` |
| `ReconnectPolicy`（`ReconnectPolicy.DEFAULT`） | `enabled = true`，`100ms` → `30s`，`2.0x`，`±20%` 抖动，`maxAttempts = null` | 首次连通后无限次重连，直至关闭或调用 `timeoutMs` 耗尽；要求 `initialDelayMs > 0`、`maxDelayMs >= initialDelayMs`、`multiplier >= 1`、`jitter` 在 `0.0..1.0` 内 |
| `RetryPolicy`（`RetryPolicy.DEFAULT`） | `enabled = true`，`3` 次，`100ms` → `2s`，`2.0x`，`±20%` 抖动，`{unavailable, resource_exhausted}` | **仅重试 `unary` 调用**，且需同时满足 `retryable == true` 以及 `idempotent == true` 或带 `idempotencyKey`；重试次数 `> 1` 时填充 `.attempts`；可用 `RetryPolicy.DISABLED` 关闭。流式调用从不重试 |

完整协议错误码与重试规则见 [`docs/zh-CN/protocol.md#错误码与连接关闭码`](../docs/zh-CN/protocol.md#错误码与连接关闭码) 与 [`docs/zh-CN/protocol.md#幂等键与重试策略`](../docs/zh-CN/protocol.md#幂等键与重试策略)。
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.lifecycle-failover" -->
## 连接、集群故障转移与 Android 生命周期

### 惰性建连、静态多地址与集群 `Endpoints/list` 故障转移

- **惰性或显式建连**：`Mesh` 默认在首次调用时建立单条多路复用 WebSocket，也可通过 `mesh.connect()` / `Mesh.connect(router, options)` 提前建连（Java 使用 `mesh.connectAsync()`）。无参 `Router()` 会读取 `MESHCALL_ROUTER_URL`，未设置时默认 `ws://127.0.0.1:8765`。
- **静态故障转移**：通过 `Router(listOf("wss://a", "wss://b"))` 传入多个 `Router` 地址。
- **自动集群端点发现（`meshcall.router.v1.Endpoints/list`）**：建连成功后，`Mesh` 会周期性轮询 `meshcall.router.v1.Endpoints/list`（单次请求超时 `5s`；遇到 `method_not_found` 停止轮询，遇到瞬时错误 `5s` 后重试）。
  - 刷新周期遵循响应中的 `refresh_after_seconds`，仅钳制下限 **`>= 1s`**（`1_000L` ms，无上限；默认 `60s` / `60_000L` ms）。
  - 自动排除当前活跃地址/应答节点，且**绝不将 `wss://` 降级为 `ws://`**。
  - 断线重连时，候选地址按以下去重顺序尝试：**已发现的其他边缘节点优先 → 其余静态配置地址（自轮转游标起）→ 刚断开的活跃地址垫底**。
  - 可通过 `mesh.endpoint` 查看当前（或最近使用的）端点地址。

### `close()` 复用语义与 Android 前后台生命周期

`mesh.close()`（实现 `AutoCloseable`）在持有者 `Mesh` 上断开底层 WebSocket（`withOptions` 视图上为空操作），并让进行中的调用以 `unavailable` 失败，同时 `Mesh` 保持**可复用**：下一次调用会重新建连（端到端隧道会重新握手）。由于服务端流是冷 `Flow`，重新收集即打开新流：

```kotlin
class SessionsViewModel(private val mesh: Mesh, private val sessions: SessionsClient) : ViewModel() {
    private var watching: Job? = null

    fun onForeground() { // ProcessLifecycleOwner ON_START
        watching = viewModelScope.launch {
            sessions.watch(id)
                .retryWhen { e, _ -> e is UnavailableException && e.retryable }
                .collect { event -> cache.apply(event) }
        }
    }

    fun onBackground() { // ON_STOP
        watching?.cancel() // 发送 call.cancel
        mesh.close()       // 释放 socket；Mesh 仍可继续复用
    }
}
```

### 前台探活（`checkConnection`）

如果应用在短暂切入后台期间不调用 `close()`、希望保持流连接，请在 `onResume` 中调用 `mesh.checkConnection(timeoutMs = 3_000L)`（Java 使用 `mesh.checkConnectionAsync(3_000L)`）：

```kotlin
override fun onResume() {
    super.onResume()
    lifecycleScope.launch { mesh.checkConnection() } // 默认 timeoutMs: 3_000L
}
```

- 立即发送一次 `ping` 并最多等待 `min(timeoutMs, pingTimeoutMs)`（默认 `3s`）。
- 返回 `Boolean` 表示是否有存活连接作出应答，且在未连接时**绝不主动发起新连接**。
- 若被系统冻结的 socket 未及时应答，连接会立即断开，使活跃流以可重试的 `unavailable` 失败并由 `retryWhen` 重新订阅，无需等待 `15s + 10s` 的保活窗口。

协议细则见 [`docs/zh-CN/protocol.md#集群端点发现`](../docs/zh-CN/protocol.md#集群端点发现) 与 [`docs/zh-CN/protocol.md#心跳保活`](../docs/zh-CN/protocol.md#心跳保活)。
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.differences" -->
## 与全栈运行时的差异

| 能力维度 | `meshcall-jvm` | 全栈运行时（`meshcall-py`、`meshcall-ts`、`meshcall-go`） |
| --- | --- | --- |
| **服务托管与 `LocalRouter`** | 纯客户端运行时；不支持 `mount` / `serve` 与 `LocalRouter` | 支持 Client + Server + `LocalRouter` |
| **传输协议与出站帧上限** | 仅支持 `ws://` 与 `wss://`（`http(s)://`、`unix://`、`pipe://` 会带提示拒绝）；OkHttp 将单条出站 WebSocket 消息限制在 `16 MiB`（尽管 `DEFAULT_MAX_FRAME_SIZE` 为 `64 MiB`） | 支持 `ws(s)://`、`http(s)://`、`unix://`、`pipe://` 与直连服务端；完整 `64 MiB` 上限 |
| **动态凭据源（`CredentialSource`）** | 暂不支持（`#83`）；仅支持静态 `token` / `credentials` / `tunnel` | 支持（重连与认证失败时动态刷新） |
| **Java 互操作边界** | 生成客户端提供 `*Async` 包装，但内置的 `mesh.registry`、`mesh.auth`、`mesh.tunnels` 与 `ClientInterceptor` **仅支持 Kotlin `suspend`**（无 Java `*Async`） | 不适用 |
| **OpenTelemetry** | 无内置 OpenTelemetry 集成包 | `meshcall[otel]`（Python）、`meshcall/otel`（TS Node） |
| **Android API 24–32 上的 X25519** | 直接调用 BouncyCastle 纯 Java RFC 7748 `X25519`，不注册 JCA Provider（避免与 Android 内置 Provider 冲突；JCA `XDH` 需 Android API 33+）。AES-256-GCM、SHA-256 与 HMAC 在全部 API 24+ 均直接使用 JCA | 平台/标准库加密 |
| **载荷校验** | 通过 `kotlinx.serialization`（`MeshCallJson`）解码校验，不匹配时抛出 `ProtocolErrorException`（`invalid_response` / `invalid_output_item`），不执行完整 JSON Schema 关键字校验 | TS 支持完整 JSON Schema 校验；Python 使用 Pydantic；Go 执行 Schema 校验 |

完整 7 运行时能力对比见 [`docs/zh-CN/architecture.md#7-运行时能力矩阵`](../docs/zh-CN/architecture.md#7-运行时能力矩阵)。
<!-- /mc:block -->

<!-- mc:block id="pkg.jvm.verify-links" -->
## 验证与相关文档

在 `meshcall-jvm/` 下运行 Gradle 验证（或在仓库根目录运行 `scripts/check.sh jvm`）：

```bash
cd meshcall-jvm
./gradlew build          # 编译、单元测试、一致性集成测试、Kotlin 代码生成 golden 编译
./gradlew :examples:run  # 运行 showcase 示例的 Kotlin 客户端（读取 MESHCALL_ROUTER_URL）
```

在仓库根目录执行：

```bash
scripts/check.sh jvm
scripts/regenerate.sh kotlin
```

集成测试基于共享客户端一致性测试套件环境运行（`meshcall-conformance env`，见 [`meshcall-router/conformance/CLIENTS.md`](../meshcall-router/conformance/CLIENTS.md)）：Gradle 会用 `go build` 编译 `meshcall-conformance` 与 Go fixture（缺少 Go 时跳过），验证全部标有 `// conformance-scenario: <id>` 的客户端场景，编译 `meshcall-router/internal/codegen/testdata` 下的全部 Kotlin golden 文件，并按共享测试向量与 `e2e_handshakes.json` 校验 Noise `NK` / `IK` / `IKpsk2` 握手。设置 `MESHCALL_FIXTURE` 可切换其他运行时的 fixture，设置 `MESHCALL_CONFORMANCE_BINARY` 可复用预编译二进制。

### 相关文档

- [MeshCall 仓库概览](../README.zh-CN.md)
- [协议规范](../docs/zh-CN/protocol.md)
- [运行时架构](../docs/zh-CN/architecture.md)
- [构建纯客户端运行时](../docs/zh-CN/client-runtimes.md)
- [开发者指南](../docs/zh-CN/guide.md)
- [客户端一致性测试环境](../meshcall-router/conformance/CLIENTS.md)
<!-- /mc:block -->
