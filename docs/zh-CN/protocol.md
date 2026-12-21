<!-- mc:block id="proto.transport" -->
# MeshCall 逻辑协议规范 v1

[English](../protocol.md) | **简体中文**

MeshCall 在有序、可靠的连接上传输 JSON 逻辑帧（`meshcall/1`）。WebSocket 是首个物理传输层实现，但本规范定义的所有状态机、帧规则与错误契约均独立于底层传输协议。

## 传输层与连接准入

WebSocket 可运行在 TCP（`ws://host:port`、`wss://host:port`）或各平台唯一的本地传输通道上：

| 传输方式 | URL 写法 | 支持平台 | 安全与生命周期规则 |
| --- | --- | --- | --- |
| TCP / TLS | `ws://host:port`、`wss://host:port` | 全平台 | 集群节点必须使用 TCP；在回环或私网之外建议启用 TLS |
| Unix Domain Socket | `unix:///path` | Linux、macOS、FreeBSD | 绝对路径必须 `<= 103` 字节；父目录以权限 `0750` 创建；路径已存在时启动失败；优雅停机仅在 inode 仍一致（`SameFile`）时清理文件 |
| 命名管道 | `pipe://NAME`（`\\.\pipe\NAME`） | 仅 Windows | `NAME` 为 `1..256` 字符且不含 `\`；SDDL 仅允许当前用户、`SYSTEM` 与 `Administrators` 访问；读写缓冲区各 `64 KiB` |

在不支持的操作系统上使用另一种本地传输会被拒绝，并提示改用 `--unix-socket` 或 `--pipe`。WebSocket 升级、逻辑帧格式与 HTTP `/v1/` 调用在所有传输上完全一致。监听在 Unix Socket 或命名管道上的 `Router` 仅限本地使用，无法加入集群。

`Router` 在鉴权**之前**执行连接准入，避免连接风暴触达密码校验：

- **WebSocket 总连接上限**：`--max-connections`（默认 `10000`，与 `--http-max-inflight` 独立计数）。超出后的升级请求返回 HTTP `503` 与 `Retry-After: 1`。
- **匿名 WebSocket 连接上限**：`--max-anonymous-connections`（默认 `1000`，计入 `--max-connections` 之内）。超出后的无凭据升级请求返回 HTTP `503` 与 `Retry-After: 1`。若最初匿名建立的连接随后在 `hello.authorization` 中通过认证，其匿名名额会立即释放。
- **排空拒绝**：`Router` 停止期间，所有新升级请求返回 HTTP `503` 与 `Retry-After: 1`。
- **Origin / CORS 校验**：不带 `Origin` 请求头（Node、Python、Go、Swift、JVM）或同源浏览器的升级请求始终允许；跨源 WebSocket 升级仅在 `Origin` 匹配 `--http-cors-origin`（精确匹配或 `*`）时放行。
<!-- /mc:block -->

<!-- mc:block id="proto.handshake" -->
## 连接握手与服务注册

每条连接发出的第一帧必须是 `hello`，声明 `protocol: "meshcall/1"`、`role`（`client` 或 `server`）、非空 `peer_id`，以及可选的 `instance_id`、`capabilities` 与 `authorization`。接收方在接受调用前拒绝不支持的版本或非法 `hello`，校验通过后回复 `hello.ack`（`protocol`、`connection_id` 为 16 字节随机十六进制串）。

`Router` 对整个握手阶段（包括 `hello` 与 `server` 角色的 `server.register`）共用单一的 **`5s` 握手超时**：

1. **`capabilities` 能力协商**：对端忽略不认识的能力名。会应答隧道要约（`offer`）的服务实例在其中声明 `tunnels`（见[隧道](#隧道)）；二进制编码、压缩与按字节流控保留给后续小版本。
2. **服务端注册**：在 `Router` 模式下，`server` 角色在收到 `hello.ack` 后必须紧跟一帧不可变的 `server.register`（`instance_id`、`services[]`、`max_inflight?`）。`hello.instance_id` 必须非空且**必须等于** `server.register.instance_id`，任何不一致都会立即关闭连接。`Router` 在将实例暴露给路由池之前先入队 `server.register.ack`（`instance_id`）。
3. **方法超集与兼容性规则**：同一服务的不同实例不必注册完全相同的方法集——`Router` 按方法在注册了该方法的实例间路由（支持滚动升级）。仅在以下情况以关闭码 `1008` 拒绝注册：服务名非法/重复/属于保留前缀、凭据缺少 `register` 权限或不在 `instance_ids` 白名单中、`sticky` 键未以 `request.` 开头（或以 `.` 结尾）、`targeted` 与已有服务池冲突，或已有同名方法的 `stream` 调用形态或 `balance` 策略不一致。

### `hello` 中的凭据与拒绝码

无法在 WebSocket 升级请求上设置 HTTP `Authorization` 请求头的对端（浏览器），可将同格式值（`Basic …`、`Bearer mk_…`、`Bearer mt_…`、`Bearer mtun_…`）放入 `hello.authorization`。凭据绝不放入 URL。同时发送 HTTP `Authorization` 头与 `hello.authorization` 的连接会以 `1008`（`credentials sent twice`）关闭；以身份未授权的 `role` 连接会以 `1008`（`permission denied for role`）关闭。

`hello` 中被拒绝的凭据按 `4000 + HTTP 状态码` 关闭（关闭原因截断至 WebSocket 123 字节上限）：

| HTTP 升级状态码 | `hello` / 升级后关闭码 | 客户端错误码 | 可重试 | 常见触发条件 |
| --- | --- | --- | --- | --- |
| HTTP `401` | `4401` | `unauthenticated` | 否 | 未知、过期或已撤销的凭据 |
| HTTP `403` | `4403` | `permission_denied` | 否 | 保留给对有效身份的拒绝 |
| HTTP `429` | `4429` | `resource_exhausted` | 是 | 隧道连接数已达 `max_connections` |
| HTTP `503` | `4503` | `unavailable` | 是 | PBKDF2 密码校验并发槽（`8` 并发、`1m` / `1024` 条缓存）已满、`cluster_store_unavailable` 或 `instance_id_held` |
| — | `1008` | `permission_denied`（`policy_violation`） | 否（客户端）/ 是（服务端注册） | 重复发送 `Authorization`、角色无权限、服务注册非法/无权限/冲突或违反 `instance_ids` |

### 重复 `instance_id` 主动探活接管与 `4503` 占用

- **重复实例主动探活接管**：当 `server` 注册一个已由本节点非排空实例持有的 `instance_id`，且双方为**同一认证主体**（账号所有者与 `token_principal` 均一致）时，`Router` 主动向旧连接发送 `nonce: "probe-<16-hex>"` 的 `ping` 帧并等待 **`2s`** 接收匹配 `pong`。若旧连接无应答（例如系统休眠或 Wi-Fi 断开后的半开 TCP 连接），`Router` 立即驱逐旧连接（集群模式下同步释放集群存储声明），使新连接无需等待 `--idle-timeout` 即可接管。若旧连接应答或双方主体不同，则以 `1008`（`duplicate instance_id`）拒绝新连接。
- **可重试的 `4503`（`instance_id_held` 与 `cluster_store_unavailable`）**：当 `instance_id` 正被**本节点处于 `draining` 排空中的实例**占用、被**其他集群节点**持有，或本节点实例因其他节点在集群存储中接管该 `instance_id` 而被**隔离驱逐（Fencing）**时，`Router` 以关闭码 `4503`、原因 `instance_id_held` 关闭连接；当集群存储不可达而无法声明该 ID 时，以 `4503`、原因 `cluster_store_unavailable` 关闭。
- **运行时 `closeError` 差异提示**：在 `meshcall-py`、`meshcall-ts`、`meshcall-go`、`meshcall-swift` 与 `meshcall-jvm` 中，`4503` 关闭会映射为可重试的 `unavailable`（`source: "router"`），但 `Router` 的关闭原因（如 `instance_id_held`、`cluster_store_unavailable`）仅保留在 `message` 中，**不会写入 `details.reason`**。仅 RPC `call.error` 帧与 `4401` 白名单原因会填充 `details.reason`。
<!-- /mc:block -->

<!-- mc:block id="proto.frames" -->
## 兼容规则与逻辑帧

在 `meshcall/1` 协议内，所有帧解码器**必须忽略未知字段**，且**必须拒绝未知帧类型**。小版本可以在不升级协议版本的前提下向已有帧新增可选字段；新增帧类型或修改已有字段语义则必须升级协议版本。`Router` 原样转发调用帧，使其不认识的扩展字段能够无损到达对端。

> **管理 RPC 请求体严格校验**：虽然逻辑帧忽略未知字段，但 `Router` 内置管理服务（`meshcall.router.v1.Registry`、`meshcall.router.v1.AuthService`、`meshcall.router.v1.TunnelService`、`meshcall.router.v1.Endpoints`）在解析请求 `payload` 时启用严格模式（`DisallowUnknownFields`），出现未定义字段会返回 `invalid_argument`。

### 逻辑帧总表

每一帧都是单个 JSON 对象，包含字符串字段 `kind`。`call_id` 是客户端生成的全局唯一非空字符串（所有 `call.*` 与 `stream.*` 帧必填）。所有时间字段均为正整数毫秒。

| 帧类型 (`kind`) | 字段 | 说明 |
| --- | --- | --- |
| `hello` | `protocol`、`role`、`peer_id`、`instance_id?`、`capabilities?`、`authorization?` | 连接发起方发送的第一帧 |
| `hello.ack` | `protocol`、`connection_id` | 接收方的握手确认 |
| `server.register` | `instance_id`、`services[{name, methods[], targeted?, contract?}]`、`max_inflight?` | 仅 `Router` 模式；每条服务端连接发送一次 |
| `server.register.ack` | `instance_id` | `Router` 确认服务注册 |
| `server.drain` | — | 实例 → `Router`：退出所有路由池，继续完成存量调用 |
| `server.drain.ack` | `instance_id?` | `Router` → 实例 |
| `call.open` | `call_id`、`service`、`method`、`payload`、`timeout_ms?`、`idle_timeout_ms?`、`metadata?`、`idempotency_key?`、`instance_id?`、`e2e_session?`、`sealed?`、`cluster_scope?`、`cluster_target?` | `cluster_scope` 与 `cluster_target` 仅限节点间链路使用，外部客户端入站时会被剥离 |
| `call.result` | `call_id`、`payload?`、`metadata?`、`sealed?` | 终止帧 |
| `call.error` | `call_id`、`error{code, message, retryable?, details?}`、`metadata?`、`sealed?` | 终止帧 |
| `call.cancel` | `call_id`、`reason?` | 终止请求；本身不是终止帧 |
| `stream.item` | `call_id`、`direction`、`sequence`、`payload`、`sealed?` | `direction` 为 `client` 或 `server`；`sequence >= 0` |
| `stream.end` | `call_id`、`direction` | 半关闭指定方向 |
| `stream.window` | `call_id`、`direction`、`credit` | `credit > 0` |
| `ping` | `nonce` | 字符串 `nonce` 必填（即使为空串） |
| `pong` | `nonce` | 原样回显 `ping` 的 `nonce` |

`services[]` 中每项结构为 `{name, methods[{name, stream, balance{kind, key?}}], targeted?, contract?}`，其中 `stream` 取值为 `unary`、`server_stream`、`client_stream` 或 `duplex`，`balance.kind` 取值为 `round_robin`、`least_inflight`、`random`、`sticky` 或 `disabled`。

### 角色方向白名单与解码失败归属

握手完成后，各角色只允许发送下表中的帧；发送白名单之外的任何帧都会导致连接以 `1008`（`frame not allowed for role`）关闭：

| 角色 | 握手后允许发送的帧 |
| --- | --- |
| `client` | `call.open`、`call.cancel`、`stream.item`（`direction: "client"`）、`stream.end`（`direction: "client"`）、`stream.window`（`direction: "server"`）、`ping`、`pong` |
| `server` | `server.drain`、`call.result`、`call.error`、`stream.item`（`direction: "server"`）、`stream.end`（`direction: "server"`）、`stream.window`（`direction: "client"`）、`ping`、`pong`，**外加唯一例外**：调用 `meshcall.router.v1.Endpoints`（`list`）的 `call.open` |

**解码失败归属规则**：握手后的帧若解码或结构校验失败，**仅当** `role == "client"` 且 `call_id` 与 `kind` 均非空时，`Router` 才向该调用返回不可重试的 `call.error`（`protocol_error`）并保持连接不断开；其余任何解码失败（JSON 非法、缺少 `call_id` 或 `kind`，或来自 `server` 角色的任何解码失败）都会立即关闭连接。

### 帧大小上限

单帧编码大小的默认上限与 `Router` 允许的最大值均为 **`64 MiB`**（`67108864` UTF-8 字节；`--max-frame-size`；各运行时为 `max_frame_size` / `maxFrameSize` / `MaxFrameSize`，合法范围 `1..67108864`）。每个负载（含单个流条目）必须装入一帧，更大的数据应改为流式传输。

发送方在发出**之前**检查编码后的 UTF-8 字节长度，绝不发送超限帧。仅该调用以不可重试的 `resource_exhausted`（`reason: "frame_too_large"`）失败，连接保持打开：

- **客户端**：在本地让调用失败（`source: "client"`）；若超限的是输入 `stream.item`，调用已在对端打开，因此同时发送 `call.cancel`。
- **服务端**：若响应、输出流条目或错误帧超限，改为发送该 `call.error`（`source: "server"`，不带尾部元数据）并停止处理器。
- **跨运行时传输上限**：发送方按 `min(配置上限, 传输层上限)` 检查。`meshcall-jvm`（基于 OkHttp）出站 WebSocket 帧硬性上限为 **`16 MiB`**，不受 `maxFrameSize` 提高影响；入站帧仍按 `maxFrameSize` 接收。

收到超过自身读上限帧的一方会以 WebSocket 状态码 `1009` 关闭连接，因此通信各方与 `Router` 应配置一致的上限。

### 发送队列调度与写超时

`Router` 为每个对端维护按字节限额的发送队列（Outbox，`--outbox-size`，默认 `256 MiB`，必须 `>= --max-frame-size`）：

- **字节记账**：每入队一帧计入 `len(encoded_bytes) + 512` 字节（`512 B` 结构体开销用于限制小帧洪泛；空队列始终允许入队一帧最大尺寸帧）。队列溢出时立即断开慢节点。
- **按调用公平调度**：发送队列为每个 `call_id` 维护独立 FIFO，并在各调用间轮转调度。位于调用队头的控制帧（`ping`、`pong`、`call.cancel`、`stream.window`）优先于其他调用的数据帧出队，但**绝不会越过同一 `call_id` 更早入队的帧**（例如 `call.open`）。
- **写超时**：每帧 WebSocket 写入受 **`10s` 单帧写超时**约束，超时即断开连接。
<!-- /mc:block -->

<!-- mc:block id="proto.metadata" -->
## 元数据与尾部元数据

`metadata` 是可选 JSON 对象，键为非空字符串，值为字符串：

- `call.open` 上的 `metadata` 携带调用方请求元数据（链路追踪上下文、关联 ID、租户标识等）。
- `call.result` 与 `call.error` 上的 `metadata` 携带服务端返回的尾部元数据（`trailers`）。
- 键在线上区分大小写。空键会被客户端在本地拒绝，返回不可重试的 `invalid_argument`（`source: "client"`，`reason: "invalid_metadata"`）。

### 保留前缀与 `Router` 注入

- **`meshcall-` 保留前缀**：以 `meshcall-` 开头（**不区分大小写**）的键保留给运行时与 `Router`（统一以小写写入）。客户端拒绝调用方元数据中使用该前缀，返回不可重试的 `invalid_argument`（`source: "client"`，`reason: "reserved_metadata"`）；服务端同样拒绝将其作为尾部元数据返回。
- **`Router` 专属身份键**：以 `meshcall-tunnel-` 或 `meshcall-token-` 开头（不区分大小写）的键仅由 `Router` 设置。`Router` 在路由前会从每条客户端 `call.open` 中**剥离**所有匹配键，再按需注入：
  - 隧道连接注入 `meshcall-tunnel-id` 与 `meshcall-tunnel-principal`（见[隧道](#隧道)）；
  - 携带 `principal` 的临时范围令牌连接注入 `meshcall-token-principal`（见[临时范围令牌](#临时范围令牌)）。

### 依赖注入元数据错误与跨运行时查找差异

- **DI 元数据校验**：服务端处理器通过依赖注入（DI）声明类型化元数据时，缺少必填键返回 `invalid_argument`（`source: "server"`，`reason: "missing_metadata"`，附 `violations`），值解析失败返回 `invalid_argument`（`source: "server"`，`reason: "invalid_metadata"`，附 `violations`）。
- **跨运行时 `meta()` 查找差异**：Python 与 Go 中的 `meta()` 对用户自定义键执行**大小写不敏感**查找（对 `meshcall-` 保留键保持小写精确匹配），而 TypeScript（`meshcall` 与 `meshcall/web`）执行**严格区分大小写的精确匹配**。跨语言部署建议统一使用小写键名。
<!-- /mc:block -->

<!-- mc:block id="proto.naming" -->
## 服务命名、注册表与身份查询

### 服务命名语法

服务名是由点号（`.`）分隔的段序列，包含至少一个名称段与**恰好一个**版本段组：

| 段类型 | 语法（正则） | 规则 |
| --- | --- | --- |
| 名称段 | `^[A-Za-z][A-Za-z0-9_]*$` | 以 ASCII 字母开头，仅含字母、数字与 `_` |
| 主版本号形式 | `^v(0\|[1-9][0-9]*)$` | 禁止前导零（`v01` 非法） |
| 语义化版本形式 | `v<major>.<minor>.<patch>[-<prerelease>]` | `<minor>`：`^(0\|[1-9][0-9]*)$`；`<patch>`：`^(0\|[1-9][0-9]*)(-[0-9A-Za-z-]+)?$`（预发布后缀**不含点号**） |

省略版本号等价于追加 `.v0`，运行时在注册与调用前自动规范化（`chat` ≡ `chat.v0`）。合法示例：`chat.v1`、`demo.v1.Greeting`、`chat.v1.2.0`、`chat.v2.0.0-beta1`。路由按完整规范化名称精确匹配（`chat.v1` 与 `chat.v1.2.0` 是两个独立服务）。`meshcall.router.` 前缀保留给 `Router` 内置服务，服务实例不得注册。

### 最宽契约保留与 `Registry`

`services[].contract` 携带服务的跨语言可移植契约条目（版本、描述、方法 Schema、参数、注解，以及双向流方法的 `duplex_reason`）。契约对路由本身不透明（仅校验为合法 JSON）。当同一服务有多个实例注册时，`Router` 始终保留**方法数最多（最宽）**的那份契约，并在更宽的超集实例注册时自动替换旧契约。

`meshcall.router.v1.Registry` 提供三个一元方法（开发模式免认证可读；开启鉴权后需具备 `call` ACL；隧道连接始终可在其授权视图内调用）：

- `list {}` → `{services: [{name, version?, description?, targeted, instances: [{id, inflight, max_inflight?, breaker, draining, node?}], methods: [{name, stream, balance, description?, annotations?, deprecated?, parameters?, duplex_reason?, instances[]}]}], cluster?: {node, store, nodes: [{id, connected}]}}`
  - 返回结果按调用方的 `call` 权限过滤。正在排空的实例仍列在 `instances` 中并标记 `draining: true`。
  - 集群模式下，每个 `instances[]` 条目附带 `node`（实例所属节点 ID；对远端实例而言，`inflight` 与 `breaker` 反映当前边缘节点转发的局部视图），且顶层附带 `cluster` 状态。
- `describe {service}` → 返回单个服务对象外加按调用方可见方法过滤后的 `contract?`。查询无权访问或不存在的服务均返回相同的 `method_not_found`，防止通过 `Registry` 探测隐藏服务。
- `describe_instance {instance_id}` → O(1) 查询单个已注册实例：`{id, inflight, max_inflight?, breaker, draining, node?, capabilities?, services: [{name, targeted, methods: [{name, stream, balance}]}]}`（服务与方法均按确定性字典序排序并按调用方 `call` 权限过滤；正在排空的实例仍可查询并标记 `draining: true`）。在隧道连接上仅可见该隧道自身的目标实例。查询未注册实例、隧道视图外的其他实例或调用方无权访问任何方法的实例均返回相同的不可重试 `unavailable`（`instance_unknown`，附 `instance_id`），防止探测隐藏实例。

### 调用方身份自检（`AuthService/whoami`）

`meshcall.router.v1.AuthService/whoami`（`{}`）**免 `call` ACL**：任意已认证的 WebSocket 或 HTTP 对端（包括 `anonymous`、API Key、临时范围令牌与隧道连接）无需在 `call` 列表中授权即可调用。在开发模式（未配置鉴权）下返回 `unauthenticated`。

响应结构：

```json
{
  "username": "alice",
  "roles": ["client", "server"],
  "register": ["chat.v1"],
  "call": ["chat.v1/*"],
  "instance_ids": ["chat-1"],
  "principal": "user:alice",
  "expires_at_unix_ms": 1760000000000,
  "tunnel": { "...TunnelInfo（仅隧道连接存在）..." }
}
```

`instance_ids`、`principal` 与 `tunnel` 在为空时省略；永不过期的身份（账号、API Key、`anonymous`）的 `expires_at_unix_ms` 为 `null`。
<!-- /mc:block -->

<!-- mc:block id="proto.capacity" -->
## 容量限制、健康熔断与负载均衡

### 并发容量上限

| 限额 | 作用域 | 默认值 | 超限行为 |
| --- | --- | --- | --- |
| `max_inflight`（`server.register`） | 单个服务实例跨全部服务总并发 | `0`（不限） | `Router` 跳过满载实例；全部满载时返回可重试的 `resource_exhausted`（`overloaded`）。实例自身同步执行该上限（`source: "server"`，`overloaded`）以保持直连模式一致 |
| `--max-calls-per-connection` | 单条客户端连接并发调用数（含加入的幂等等待者） | `1000`（`0` 为不限） | 超出的 `call.open` 返回可重试的 `resource_exhausted`（`overloaded`），连接保持打开 |
| `--max-routes` | 单个 `Router` 节点全局 | `65536` | 超出的 `call.open` 返回可重试的 `resource_exhausted`（`overloaded`） |

### 按实例熔断器

每个 `Router` 节点在内存中为每个实例维护独立熔断器（实例重连即重置），包含 `closed`、`open`、`half_open` 三种状态：

- **计入失败的事件**：`Router` 超时触发、实例返回 `internal` 或 `unavailable`、或实例侧触发 `flow_control_violation`。业务错误不计入失败。
- **状态转换**：连续失败达到 `--breaker-threshold`（默认 `5` 次）后进入 `open` 状态，持续 `--breaker-cooldown`（默认 `10s`），期间从非定向负载均衡中排除。冷却期满后进入 `half_open` 并仅放行 **1 个**探测调用：成功则恢复 `closed`，失败则重新进入 `open` 冷却。
- **全部实例熔断**：当所有提供该方法的实例均被熔断器排除（且并非仅因 `max_inflight` 满载）时，`Router` 返回可重试的 `unavailable`（`circuit_open`）。

### 负载均衡策略

每个方法声明一种 `balance.kind` 策略：

| 策略 | 选择规则 | 集群作用域 |
| --- | --- | --- |
| `round_robin` | 按 `(service, method)` 在合格实例间轮转 | **本地优先**：本节点存在至少一个合格实例时优先在本节点内均衡，否则转发至远端节点 |
| `least_inflight` | 选择当前 `inflight` 最小的合格实例 | **本地优先** |
| `random` | 在合格实例间均匀随机选择 | **本地优先** |
| `sticky` | 按 `balance.key`（`request.<field>[.<nested>]`）从 `payload` 提取值，选择使 `sha256(instanceID + "\0" + canonicalKey)[:8]`（大端 uint64，最高随机权重 / Rendezvous HRW 哈希）最大的实例 | **全集群范围**：始终在全集群合格实例上计算，保证任意边缘节点哈希结果一致 |
| `disabled` | 要求恰好存在 `1` 个合格实例；多于 1 个时返回可重试的 `unavailable`（`balance_disabled`，容忍滚动切换重叠期） | **全集群范围**：跨全集群检测实例多副本冲突 |

**`sticky` 键规范化算法**：若 `payload` 不是合法 JSON 或缺失 `balance.key` 路径，`Router` 返回 `invalid_argument`。提取出的 JSON 值按紧凑 ASCII JSON 序列化：对象键按字典序排序、无空白字符、`< 32` 或 `> 126` 码点转义为 `\uXXXX`（高于 `0xffff` 使用 UTF-16 代理对）、整数保留完整精度（`-0` 归一为 `0`）、浮点数按固定小数格式（无小数点补 `.0`）输出，仅当 `0 < |x| < 1e-4` 或 `|x| >= 1e16` 时使用科学计数法。
<!-- /mc:block -->

<!-- mc:block id="proto.draining" -->
## 排空与 Router 停机

### 服务实例排空

即将退出的服务实例发送 `server.drain`：

1. `Router` 立即将该实例从所有服务池摘除（不再向其路由新的非定向调用；集群模式下同步更新目录为 `draining: true`），并回复 `server.drain.ack`（`instance_id`）。
2. 已路由到该实例的存量调用继续双向转发直至结束。
3. 实例在自身排空超时内等待存量调用完成（默认值：Python 与 TypeScript 为 `30s`，Go 为 `10s`），随后关闭连接。在关闭前其 `instance_id` 保持占用（同 ID 的重复注册会收到 `4503` `instance_id_held`）。

重复发送 `server.drain` 是幂等无害的；`client` 角色发送 `server.drain` 会被以 `1008` 关闭。直连服务端排空时会关闭监听器、保持已有连接打开，并按同样方式等待存量调用结束。

### `Router` 优雅停机

`Router` 收到 `SIGTERM` 或 `SIGINT`（再次收到信号则跳过等待）时按三步排空：

1. `/readyz` 返回 HTTP `503`（`{"status":"stopping"}`）。新 WebSocket 升级返回 HTTP `503` 与 `Retry-After: 1`；已有连接上的新 `call.open` 返回可重试的 `unavailable`（`router_draining`）。这类调用未触达任何实例，切换重试始终安全。
2. 所有无在途调用（既无客户端发起的调用，也无作为实例承接的路由调用）且发送队列为空的连接立即以 WebSocket 状态码 `1001`（`router shutting down`）关闭；活跃连接在最后一笔调用结束后立即以 `1001` 关闭。客户端与服务实例随之重连到其他存活 `Router`。
3. 超过 `--shutdown-timeout`（默认 `10s`）后，仍在途的调用被强制终止：客户端收到可重试的 `unavailable`（`router_shutdown`），服务实例收到 `call.cancel`（`reason: "router_shutdown"`），剩余连接在最多 `2s` 冲刷宽限后以 `1001` 关闭。

未走排空流程的停机（`--shutdown-on-stdin-close` 监听到标准输入关闭，或嵌入式调用 `Close()`）直接执行第 3 步。
<!-- /mc:block -->

<!-- mc:block id="proto.calls" -->
## 调用生命周期与终止帧

客户端生成全局唯一的 `call_id` 并发送 `call.open`（若该 `call_id` 在 `Router` 上仍处于活跃状态，返回 `protocol_error`）。在 `Router` 模式下，`Router` 在处理 `call.open` 时选定一个已注册实例，该路由映射在整个调用生命周期内不可变更，后续所有流数据、窗口、结果、错误与取消帧均沿同一路由转发。

每个方法属于以下四种调用形态之一：

| 调用形态 (`stream`) | 客户端流条目 | 服务端流条目 | 最终返回值负载 | 说明 |
| --- | --- | --- | --- | --- |
| `unary` | 否 | 否 | 是 | 支持幂等去重与客户端自动重试 |
| `server_stream` | 否 | 是 | 否（`call.result` 仅标志流结束与携带尾部元数据） | 支持 WebSocket 与 HTTP NDJSON |
| `client_stream` | 是 | 否 | 是 | 支持 WebSocket 与 HTTP NDJSON |
| `duplex` | 是 | 是 | 否（`call.result` 不带负载） | 受限形态，见[双向流调用](#双向流调用) |

### 终止帧、取消与断链语义

- **有且仅有一个终止帧**：每次调用以 `call.result` 或 `call.error` 之一结束。运行时接受的第一个终止帧生效，后续同 `call_id` 的帧一律忽略。
- **`call.cancel` 不是终止帧**：它仅表示请求终止。`Router` 收到客户端的 `call.cancel` 后，将其转发给实例并**立即释放路由**（同时扣减 `inflight` 与 `calls`，防止失联处理器长期占满 `Router` 容量），随后丢弃该 `call_id` 的所有后续帧（包括实例随后发出的终止帧）。客户端在发出 `call.cancel` 后即可立即在本地以 `cancelled` 结束调用。
- **断链语义**：连接断开会终止该连接上所有活跃调用；协议不恢复中断的流，也不在实例间迁移调用。客户端中途断链时，`Router` 向实例发送 `call.cancel`（`reason: "client_disconnected"`）；服务实例中途断链时，`Router` 向客户端发送可重试的 `unavailable`（`instance_lost`，附 `details.instance_id`）。
<!-- /mc:block -->

<!-- mc:block id="proto.targeted" -->
## 定向调用与实例绑定注册

每个服务实例都拥有稳定的 **`instance_id`**——可由运维人员配置（`instance_id=` / `instanceId` / `WithInstanceID`）或由 SDK 启动时生成——并暴露给处理器（`ctx.instance_id`）、`Registry` 与 `meshcall router inspect`。同一实例向所有 `Router` 注册及重连时均保持同一 `instance_id`。

### 显式定向路由

携带 `instance_id` 的 `call.open` 会跳过负载均衡策略，并**绕过熔断器**（调用方已显式点名该实例）：

| 目标实例状态 | `Router` 响应 | 可重试 |
| --- | --- | --- |
| 未注册该 `service` | `unavailable`、`instance_unknown`、`instance_id` | 否 |
| 所属集群节点失联且处于离线宽限期内 | `unavailable`、`instance_offline`、`instance_id` | 是 |
| 已注册 `service` 但未提供 `method` | `method_not_found`、`instance_id` | 否 |
| 排空中（已发 `server.drain`） | `unavailable`、`instance_draining`、`instance_id` | 是 |
| 远端集群节点链路断开 | `unavailable`、`instance_offline`、`instance_id` | 是 |
| 达到 `max_inflight` | `resource_exhausted`、`overloaded`、`instance_id` | 是 |
| 熔断器处于 `open` | **照常路由**（绕过熔断） | — |

### 定向服务与直连服务端一致性

- **`targeted: true`**：以 `targeted: true` 注册的服务要求每次 `call.open` 都必须携带 `instance_id`（适用于持有独占状态的会话、已加载模型或 Actor 实例）。未携带 `instance_id` 的调用在路由前即返回不可重试的 `invalid_argument`（`instance_required`）。同一服务的所有实例必须在 `targeted` 上一致（冲突以 `1008` 拒绝）；`sticky` 均衡会被忽略。发生 `instance_lost` 后，定向调用没有其他替代实例可切换。
- **直连服务端一致性**：直连服务端按自身 `instance_id` 执行完全相同的规则（`source: "server"`：外来 ID 返回 `instance_unknown`，定向服务缺省 ID 返回 `instance_required`）。

### 实例绑定注册（`instance_ids`）

账号、API Key 与临时范围令牌的注册范围可配置允许注册的 `instance_ids` 白名单（见 [router.md](router.md)）。尝试以白名单之外的 `instance_id` 注册会以 `1008` 关闭连接（客户端报告为 `permission_denied`、`policy_violation`）。若不配置 `instance_ids`，任意有权注册该服务的凭据都可能在隧道目标实例离线时冒充它注册。
<!-- /mc:block -->

<!-- mc:block id="proto.tunnels" -->
## 隧道

**隧道**允许受信任的签发方为客户端签发仅通向**单个服务实例**的受限凭据。在隧道连接上，`Router` 表现得像该实例专属的 `Router`：仅存在该实例在 `scopes` 内的服务，`instance_id` 隐式固定，范围外的一切均不可达。实例从 `Router` 注入的元数据（`meshcall-tunnel-id`、`meshcall-tunnel-principal`）得知调用方身份，而非轻信客户端自带元数据。

一条隧道记录包含：`tunnel_id`（`tun_<24-hex>`）、凭据的 SHA-256 摘要（`mtun_…` 或 `mtun_e2e.…`）、目标 `instance_id`、`scopes`（`1..128` 个目标实例提供的唯一服务及方法列表或 `"*"`）、签发方指定的 `principal`（`1..512` UTF-8 字节）、`expires_at`（`ttl_seconds` `1..86400`）、可选 `max_connections`（`0` 表示不限）以及可选 `e2e_key`（32 字节 X25519 公钥，无填充 base64url）。单个 `Router` 最多容纳 **`--max-tunnels`**（默认 `65536`）条活跃隧道与进行中要约（超出返回 `resource_exhausted`、`overloaded`）。

- **单机模式**：隧道仅保存在 `Router` 内存中；`Router` 重启后所有隧道丢失，客户端需重新向签发方申请。
- **集群模式**：隧道持久化保存在集群存储（`etcd`，不绑定节点 Lease）并实时同步到所有边缘节点，**单个 `Router` 节点重启不会丢失隧道**。已过期且无活跃连接、无集群隧道固定标记（Tunnel Pin）的隧道由集群 Leader 在 `LeaseTTL` 宽限期后执行垃圾回收。集群存储中断期间，`open` 与 `revoke` 返回可重试的 `unavailable`（`cluster_store_unavailable`），缓存的隧道仍在 `--cluster-store-grace`（默认 `5m`）内继续放行新连接。

### 开启、撤销与列出

内置一元服务 `meshcall.router.v1.TunnelService`：

| 方法 | 请求 | 返回结果 |
| --- | --- | --- |
| `open` | `instance_id`、`scopes[{service, methods[]}]`、`principal`、`ttl_seconds`（`1..86400`）、`max_connections?`、`e2e_key?`、`intersect_scopes?` | `credential`（`mtun_…` / `mtun_e2e.…`，仅返回一次）、`tunnel_id`、`instance_id`、`principal`、`scopes`、`expires_at_unix_ms`、`max_connections?`、`e2e_key?`、`connections`、`online` |
| `revoke` | `tunnel_id` | `revoked` |
| `list` | `{instance_id?, principal?}` | `tunnels[]`（字段与 `open` 相同，不含 `credential`） |

仅具备相应 `call` ACL 的账号与 API Key 可调用 `TunnelService`（开发模式下任何人均可）；临时范围令牌、`anonymous` 与隧道连接不得签发隧道。默认情况下（`intersect_scopes: false` 或省略），每个 scope 必须指向目标实例已注册的服务与方法，且不超出签发方自身的 `call` 权限。当 `intersect_scopes: true` 时，`Router` 先对**每一项**请求的 `(service, method)` 严格校验语法与签发方 `call` 权限（越权请求始终返回 `permission_denied`，绝不静默丢弃或探测目标隐藏服务），再以 O(1) 将其与目标实例实际注册的服务与方法取交集（单机与集群模式行为一致）：对至少提供一个方法的已匹配服务保留通配符 `["*"]`，显式方法白名单按原序取交集并去重；若交集为空则返回不可重试的 `unavailable`（`no_matching_scopes`，附 `instance_id`）。最终生效的 `scopes` 同步用于 `TunnelHost/offer`、隧道 ACL、集群持久化与 `open` 返回值。`revoke` 与 `list` 仅能操作签发方自己的隧道（`list` 支持可选的 `instance_id` 与 `principal` 精确过滤；`{}` 返回全部）。

`open` 失败契约：目标未注册 → `unavailable` / `instance_unknown`；目标排空中 → `unavailable` / `instance_draining`；集群目标离线 → `unavailable` / `instance_offline`；scope/TTL/`e2e_key` 非法 → `invalid_argument`；scope 越权 → `permission_denied`；启用 `intersect_scopes: true` 时交集为空 → 不可重试 `unavailable` / `no_matching_scopes`；实例拒绝或缺少 `tunnels` 能力 → `permission_denied` / `tunnel_rejected`；容量已满 → `resource_exhausted` / `overloaded`；集群存储不可达 → `unavailable` / `cluster_store_unavailable`。

### 实例同意

在 `open` 返回前，`Router` 必须先向目标实例发起隧道要约；仅在 `hello.capabilities` 中声明 `tunnels` 的实例才会收到要约（其余立即以 `tunnel_rejected` 失败）。要约是 `Router` 在实例连接上发起的一元调用，目标为 `meshcall.router.v1.TunnelHost`（不计入 `max_inflight`，`timeout_ms: 10000`）：

- **`offer`** — `{tunnel_id, instance_id, principal, scopes, expires_at_unix_ms, resumed, e2e_key?, credential_digest?}`（端到端隧道附带 `e2e_key` 与 `credential_digest`）。实例回复 `{"accept": true}` 表示接受，回复 `{"accept": false, "reason"?}`、出错或 **`10s`** 内无应答均视为拒绝。仅在实例接受后隧道才生效且 `open` 返回。要约超时会使 `open` 以 `deadline_exceeded` 失败并取消要约。
- **`closed`** — `{tunnel_id, reason}`（单向通知，`Router` 不等待应答）。原因包括：`revoked`、`expired`、`rejected`、`key_changed`、`offer_timeout`、`instance_changed`、`abandoned`（签发方在实例应答前取消或断开），以及 `store_unavailable`（实例接受后写入集群存储失败）。

### 隧道连接与生命周期

客户端将隧道凭据作为 Bearer Token 放入 HTTP `Authorization` 头或 `hello.authorization`。过期凭据返回 HTTP `401` / 关闭码 `4401`；达到 `max_connections` 返回 HTTP `429` / 关闭码 `4429`（在途 HTTP 请求计为连接）。在隧道连接上：

- `call.open` 仅解析到目标实例且仅限 `scopes` 内方法（`instance_id` 隐含为目标，可省略或等于目标）。任何越界调用（其他实例、其他服务、scope 外方法、`Router` 管理服务）均返回 `permission_denied`（`tunnel_scope`，附隧道自身 `instance_id`），无论目标是否存在响应完全一致。
- `meshcall.router.v1.Registry/list`、`meshcall.router.v1.Registry/describe`、`meshcall.router.v1.Registry/describe_instance`（三者始终放行）与 `/v1/openapi.json` 仅暴露该隧道的受限视图，且仅列出目标实例（对视图外服务的 `describe` 返回 `method_not_found`，对其他实例的 `describe_instance` 返回 `unavailable` / `instance_unknown`）。
- 角色固定为 `client`（不可注册服务，不可签发令牌或隧道）。`meshcall.router.v1.AuthService/whoami` 返回 `tunnel` 字段。
- `Router` 剥离客户端 `meshcall-tunnel-*`，注入 `meshcall-tunnel-id`、`meshcall-tunnel-principal` 与目标 `instance_id`，并将幂等去重隔离在 `t:<tunnel_id>` 作用域内。

**生命周期与重新要约**：`expires_at` 仅限制*新建*连接；已建立连接持续存活直至撤销或关闭，过期隧道在最后一条连接断开时关闭。撤销会立即以 `4401` `tunnel_revoked` 关闭所有活跃连接；密钥变更以 `4401` `key_changed` 关闭；其他关闭使用 `4401` `tunnel_closed`。在途调用随之以不可重试的 `unauthenticated`（`source: "router"`，`details.reason` 为对应关闭原因）失败，客户端会缓存该拒绝并不再重连（除非配置了[凭据源](#凭据源)）。目标离线期间调用返回可重试的 `unavailable`（`instance_offline`）。目标以同一身份且携带 `tunnels` 能力重连后，`Router` 以 `resumed: true` 重新要约所有未过期隧道；接受即恢复，拒绝或超时则关闭；以其他身份或缺少 `tunnels` 能力重连则以 `instance_changed` 关闭。
<!-- /mc:block -->

<!-- mc:block id="proto.e2e" -->
## 端到端加密

开启隧道时指定 `e2e_key` 即可在客户端与服务实例间端到端加密封装调用内容。`Router` 仍执行路由、scope 鉴权、超时与流控——可见服务名、方法名、耗时、流结构、帧大小以及错误 `code`/`retryable`——但无法窥见负载、调用方元数据、尾部元数据或错误消息与详情。

### 公钥固定、凭据识别与强制策略

- **X25519 公钥固定**：实例持有稳定的静态 X25519 密钥对（32 字节，无填充 base64url）。签发方通过带外方式得知公钥并在 `TunnelService/open` 中传入 `e2e_key`（格式错误由 `Router` 返回 `invalid_argument`）。实例会拒绝 `e2e_key` 与自身公钥不符的要约（`{"accept": false, "reason": "e2e_key_mismatch"}`）。客户端**绝不从 `Router` 或实例获取公钥**：客户端仅针对本地固定的公钥发起握手，失败即返回不可重试的 `unauthenticated`（`e2e_handshake_failed`），绝不降级为明文。
- **凭据自标识**：端到端隧道凭据以 `mtun_e2e.` 开头（普通隧道凭据以 `mtun_` 开头且不含 `.`）。运行时在连接前即拒绝不匹配配置（`mtun_e2e.` 缺少 `e2e_key`，或普通 `mtun_` 附带 `e2e_key`）。
- **强制启用 E2E**：实例挂载时可启用 `require_e2e`（需已配置私钥），拒绝一切不含 `e2e_key` 的明文要约（`{"accept": false, "reason": "e2e_required"}`）。在端到端隧道上，`Router` 拒绝所有缺少 `e2e_session` 与 `sealed` 的非握手 `call.open` 以及所有 HTTP `/v1/call`，返回 `permission_denied`（`tunnel_e2e_required`），且不对加密封装调用执行幂等去重。
- **永不加密的 `Router` 内置服务**：`Router` 自身应答的内置服务（`meshcall.router.v1.AuthService`、`meshcall.router.v1.Registry`、`meshcall.router.v1.TunnelService`、`meshcall.router.v1.Endpoints`）即便在端到端隧道连接上也始终明文传输，绝不加密封装。

### Noise 握手（`Noise_NK_25519_AESGCM_SHA256`）

每条客户端连接在发出首笔加密封装调用前，调用一元方法 `meshcall.router.v1.TunnelHost/handshake` `{message, protocol?, pairing_id?}` → `{message}`（消息 1 超时 `10s`；无填充 base64url；Noise 负载为空）：

- **协议名初始化**：省略 `protocol` 时默认为 `Noise_NK_25519_AESGCM_SHA256`（`<- s` · `-> e, es` · `<- e, ee`；消息 1 = **48 字节**，消息 2 = **48 字节**）。由于 MeshCall 的三个 Noise 协议名（`Noise_NK_25519_AESGCM_SHA256`、`Noise_IK_25519_AESGCM_SHA256`、`Noise_IKpsk2_25519_AESGCM_SHA256`）长度均 `<= 32` 字节（`HASHLEN`），`InitializeSymmetric` **将协议名零填充至 32 字节**（不求哈希）以初始化 `h` 与 `ck`。
- **Prologue 绑定**：NK 的 prologue 为 `meshcall-e2e/1|<credential_digest>`，其中 `<credential_digest>` 为隧道凭据 UTF-8 字节的小写十六进制 SHA-256。客户端自行对凭据求哈希；`Router` 在要约中将 `credential_digest`（而非凭据原文）告知实例。因此针对某条隧道发起的握手无法经由另一条隧道完成（`e2e_handshake_failed`）。
- **会话派生与上限**：`session` ID 为最终握手哈希 `h` 的前 16 字节（32 位小写十六进制）。Noise `Split()` 派生两把 32 字节 AES-256-GCM 密钥（客户端 → 实例与实例 → 客户端）。实例每条隧道最多保留 **`16` 个活跃会话**（淘汰最旧者），隧道关闭时全部丢弃。
- **确定性测试向量**：NK、IK 与 IKpsk2 的逐字节标准测试向量见 [e2e_handshakes.json](../../meshcall-router/conformance/testdata/e2e_handshakes.json)。
- **路由与错误保留**：`Router` 仅在端到端隧道上路由 `TunnelHost/handshake`（普通隧道返回 `permission_denied` / `tunnel_scope`；其他连接返回 `method_not_found` 或 `permission_denied`）。仅密钥、验签或实例显式拒绝握手会产生 `unauthenticated`（`e2e_handshake_failed` 或 `pairing_unknown`）；其余中断握手的路由/传输错误（`instance_offline`、`unavailable`、`deadline_exceeded`、`cancelled`、连接断开）均保留原始 `code` 与 `retryable` 并附加 `details.stage = "e2e_handshake"`，使重连与重试策略继续生效。

### 加密封装帧、重放窗口与会话恢复

可选字段 `sealed` 为无填充 base64url，解码后布局为 `counter（8 字节大端）|| AES-256-GCM(key, nonce = 0x00000000 || counter, plaintext = JSON, aad)`：

| 帧类型 | 保留明文 | 加密封装 JSON 对象 | 明文字段替换值 |
| --- | --- | --- | --- |
| `call.open` | 除 `payload` 与客户端 `metadata` 外的所有字段，外加 `e2e_session` | `{payload, metadata}` | `payload: null` |
| `stream.item` | `kind`、`call_id`、`direction`、`sequence` | `{payload}` | `payload: null` |
| `call.result` | `kind`、`call_id` | `{payload, metadata}` | `payload: null` |
| `call.error` | `kind`、`call_id`、`error.code`、`error.retryable` | `{message, details, metadata}` | `error.message: "sealed"` |

- **关联数据（AAD）**：`meshcall-e2e/1|<kind>|<call_id>|<service>|<method>|<direction>|<sequence>|<e2e_session>` 的 UTF-8 字节（帧中不存在的字段为空串；后续帧沿用该调用的 `service`、`method` 与 `e2e_session`）。
- **重放窗口（`1024`）**：每个方向计数器从 `0` 开始。接收方维护最近 **`1024`** 个计数器的滑动位图窗口，且**必须先通过 AES-GCM 认证校验后才推进或标记窗口**，拒绝重复计数器与落出窗口的旧计数器。
- **明文帧处理与元数据合并**：控制帧（`stream.window`、`stream.end`、`call.cancel`、`ping`、`pong`）无业务负载，保持明文。明文 `call.error`（由 `Router` 合成）**原样透传**；但加密调用中任何未加密的业务内容帧（缺少 `sealed` 的 `call.open`、`stream.item`、`call.result`）均以 `unauthenticated`（`e2e_frame_rejected`）拒绝。解封 `call.open` 时，运行时先剔除密文对象中的任何 `meshcall-` 键，再用 `Router` 的明文 `metadata` **覆盖合并**，防止伪造 `meshcall-tunnel-*`。
- **`e2e_session_unknown`**：引用实例未知会话的调用在处理器运行前即返回 `unauthenticated`（`e2e_session_unknown`）。客户端收到后**仅丢弃当前会话及其对应连接**（不影响其他连接），在下一次调用前重新握手，对**一元调用自动重试一次**，流式调用则直接向上报错。
- **`e2e_frame_rejected`**：已知会话的帧若 AEAD 验签失败、触发重放检测或 AAD 绑定不符，仅终止该次调用并返回 `unauthenticated`（`e2e_frame_rejected`），会话本身保持有效。
- **密钥轮换**：实例更换新密钥后会因 `e2e_key_mismatch` 拒绝固定旧公钥的隧道重新要约，隧道随即以 `key_changed` 关闭（`4401` `key_changed`）。v1 协议不提供双密钥过渡窗口。
<!-- /mc:block -->

<!-- mc:block id="proto.e2e-auth" -->
### 客户端认证与配对

客户端可持有自身的静态 X25519 密钥对向实例证明身份，使实例即使在 `Router` 放行的情况下也能拒绝未知客户端：

| `protocol` | Noise 模式 | 消息 1 / 消息 2 | 适用场景 |
| --- | --- | --- | --- |
| `Noise_IK_25519_AESGCM_SHA256` | `<- s` · `-> e, es, s, ss` · `<- e, ee, se` | `96 B` / `48 B` | 实例已认识静态公钥的客户端 |
| `Noise_IKpsk2_25519_AESGCM_SHA256` | `<- s` · `-> e, es, s, ss` · `<- e, ee, se, psk` | `96 B` / `48 B` | 首次配对，证明客户端持有带外预共享密钥（PSK） |

- **Prologue 与 PSK 混合规则**：两种握手均使用 prologue `meshcall-e2e/1|<credential_digest>|<instance_id>`，同时绑定隧道与目标实例 ID。遵循 Noise PSK 规范，在 `Noise_IKpsk2_25519_AESGCM_SHA256` 中每个 `e` 令牌都会同时执行 **`MixHash(e.public)` 与 `MixKey(e.public)`**，`psk` 令牌执行 `MixKeyAndHash(psk)`。
- **已知客户端（`IK`）**：实例解密消息 1 后调用 `authorize_e2e_peer`。拒绝、钩子异常或超时均返回完全一致的 `unauthenticated`（`e2e_handshake_failed`），防止客户端探测已知公钥列表。未配置该钩子的实例接受任意客户端公钥（处理器仍可读取）。
- **首次配对（`IKpsk2`）与确认**：
  1. 实例所有者通过带外方式（绝不经过 `Router`，例如设备屏幕二维码）向客户端提供 `instance_id`、`e2e_key`、`pairing_id`（`1..128` 字节，明文发送）与 32 字节 PSK（无填充 base64url）。
  2. 实例通过 `e2e_pairing_psk` 查找 PSK。未知、已过期或已消耗的 `pairing_id`（或未配置/异常的钩子）统一返回 `unauthenticated` 与 **`pairing_unknown`**（错误文案一致，且与 `e2e_handshake_failed` 明确区分）。
  3. 因 `psk` 在消息 2 末尾才混入，消息 1 尚不能证明客户端持有 PSK。实例将派生会话放入**待确认（pending）**表（每条隧道上限 **`16` 个待确认会话**，超出淘汰最旧者）；针对待确认会话发起业务调用会返回 `e2e_session_unknown`。
  4. 客户端通过第二次 `TunnelHost/handshake` 调用 `{session, confirm}` → `{}` 证明持有 PSK：使用**客户端发送计数器 `0`** 与 AAD `meshcall-e2e/1|confirm|<session>` 对**精确明文 `"{}"`** 加密封装。客户端为确认步骤设置 **`120s` 超时**以等待设备端人工确认。
  5. 仅当 `confirm` 成功解密且明文严格等于 `"{}"` 时，实例才携带 `peer_key` 与 `pairing_id` 调用 `authorize_e2e_peer`（应用只应在此处持久化信任关系并消耗配对，绝不可在消息 1 时执行）。校验失败、被拒绝或找不到待确认会话都会丢弃该待确认会话并返回 `e2e_handshake_failed`。
  6. 配对确认后，客户端在同一 `Mesh` 的后续所有握手自动切换为 `IK`；未确认成功的配对将继续使用 `IKpsk2` 重试直至被拒绝。
- **处理器上下文与强制认证**：处理器通过 `ctx.e2e` 读取 `protocol`、`session`，以及 `IK`/`IKpsk2` 的 `peer_key` 与 `pairing_id`。挂载时开启 `require_e2e_peer`（隐含 `require_e2e` 且要求配置 `authorize_e2e_peer`）后，实例会拒绝一切非已认证 `IK`/`IKpsk2` 会话的调用——包括普通隧道、`NK` 会话、账号定向调用与直连调用——返回 `permission_denied`（`e2e_peer_required`），不受 `Router` ACL 影响。
- **禁止降级**：配置了静态密钥（或配对信息）的客户端**绝不**从 `IK` 或 `IKpsk2` 降级到 `NK`。
<!-- /mc:block -->

<!-- mc:block id="proto.tokens" -->
## 临时范围令牌

`meshcall.router.v1.AuthService` 允许 `Router` 账号将自身权限的子集（可绑定 `instance_ids`）委托为临时范围令牌（`mt_…`）。`Router` 仅存储令牌的 SHA-256 摘要与非涉密 `token_id`（`tok_<24-hex>`）。

| 方法 | 请求 | 返回结果 |
| --- | --- | --- |
| `issue_token` | `ttl_seconds`、`scopes[{service, methods?, register?, instance_ids?}]`、`principal?` | `token`（仅返回一次）、`token_id`、`expires_at_unix_ms`、`scopes`、`principal?` |
| `renew_token` | `token_id`、`ttl_seconds` | `token_id`、`expires_at_unix_ms` |
| `revoke_token` | `token_id` | `revoked` |
| `list_tokens` | `{}` | `tokens[{token_id, issuer, principal?, instance_ids?, expires_at_unix_ms, expired, connections}]` |
| `revoke_principal` | `principal`、`ttl_seconds?`、`issuer?` | `revoked`、`disconnected`、`expires_at_unix_ms` |

### 上限、权限范围与 `principal`

- **调用方限制**：仅账号（且 `call` ACL 包含对应方法）可调用上述五个方法；`renew_token`、`revoke_token` 与 `list_tokens` 仅作用于调用方自己签发的令牌。
- **TTL 与容量**：`ttl_seconds` 取值范围为 `1` 至 `--token-max-ttl`（默认 `720h` / 30 天；SDK 默认 `900s`）。小于 `1` 返回 `invalid_argument`（`ttl_invalid`）；超过上限返回 `invalid_argument`（`ttl_too_long`，并附 `details.max_ttl_seconds`）。`Router` 最多同时持有 `--max-tokens`（默认 `65536`）个活跃令牌（含仍持有连接的过期令牌）；超出返回可重试的 `resource_exhausted`（`overloaded`）。
- **权限范围（`scopes`）**：`1..128` 个唯一的具体业务服务名（禁止 `*`、`/` 与 `meshcall.router.*`），每项至少授予 `methods`（`*` 或具体方法名）或 `register: true` 之一。`instance_ids` 仅允许用于注册范围，省略时继承签发方的 `instance_ids` 约束。
- **身份主体（`principal`）**：可选的签发方自定义字符串（`<= 512` UTF-8 字节，超出返回 `invalid_argument`）。会在 `issue_token`、`list_tokens` 与 `whoami` 中返回；`Router` 会在该令牌的每条 WebSocket 与 HTTP `call.open` 上剥离客户端 `meshcall-token-*` 后注入 `meshcall-token-principal`；将一元调用幂等去重隔离在 `p:<principal>` 作用域内；服务端运行时仅在 `Router` 连接上将其暴露为调用上下文（`ctx.token_principal` / `ctx.tokenPrincipal` / `ctx.TokenPrincipal`）。

### 无状态 Ed25519 JWT 与 `revoke_principal`

上游控制面可使用 `Router` 鉴权文件中配置的 `jwt_issuers` 离线签发无状态 **Ed25519（`EdDSA`）JWT**，由 `Router` 本地验签——不占用 `--max-tokens` 槽位，也不写入集群存储：

- **识别与 Header**：`Authorization: Bearer <token>` 中不以 `mk_`、`mt_`、`mtun_` 开头且恰好包含两个 `.` 的三段式紧凑 JWS 走 JWT 验签（要求 `alg: "EdDSA"`、可选 `typ: "JWT"`、必填 `kid`）；其他 `alg` 一律返回 `401`。
- **Claims 与权限天花板**：`iss` 与 `kid` 须命中已配置的签发方及 Ed25519 公钥；`iat` 与 `exp` 必填（满足 `now < exp`、`exp > iat`、`exp - iat <= min(issuer.max_ttl_seconds, --token-max-ttl)`，`iat` 及可选 `nbf` 允许 `60s` 时钟漂移）；若配置了 `issuer.audience` 则 `aud`（字符串或字符串数组）须包含该值；`sub`（`<= 512` B）映射为 `principal`（注入 `meshcall-token-principal`，幂等去重作用域 `p:<principal>`，`whoami` 返回 `username: "jwt:<issuer>"`）；`scopes` 遵循与 `issue_token` 完全一致的校验规则和签发方权限天花板。
- **按需吊销（`revoke_principal`）**：账号可调用 `revoke_principal {principal, ttl_seconds?, issuer?}`（`ttl_seconds` 默认取 `max(3600, 已配置 JWT 最大 TTL)` 并受 `--token-max-ttl` 限制；`issuer` 为空表示对该 `principal` 的全部 JWT 签发方生效）。`Router` 记录 `not_before = now` 与 `expires = now + ttl_seconds`（集群模式下同步至 `etcd` 的 `revocations/` 并在过期后自动清理），立即以 `4401` `token_revoked` 断开所有匹配的且 `iat <= not_before` 的在线 JWT 连接，并拒绝后续 `iat <= not_before` 的握手直至条目过期。单纯过期不踢断已建立的 JWT 连接。

### 生命周期、续期与集群持久化

- **过期与吊销**：`expires_at` 仅限制*新建*连接与 HTTP 请求（过期后返回 HTTP `401` 或关闭码 `4401`）。过期前建立的连接继续存活直至断开或被吊销。`revoke_token` 会立即以 `4401` `token_revoked` 关闭该令牌的所有活跃连接（即便已过期）：在途 WebSocket 调用以不可重试的 `unauthenticated`（`token_revoked`）失败，在途 HTTP 调用返回 `401` 与相同错误，客户端会缓存该拒绝（除非配置了凭据源）。
- **续期**：`renew_token` 将 `expires_at` 更新为 `now + ttl_seconds`，不改变密钥、范围与 `instance_ids`。已过期、已吊销、未知或属于其他签发方的令牌均返回一致的 `invalid_argument`（`token_expired`）。
- **单机与集群持久化**：单机模式下令牌仅存于内存，`Router` 重启即失效。集群模式下令牌持久化写入 `etcd`（不绑定节点 Lease）并同步到全部边缘节点，单节点重启不丢失。`renew_token` 通过 `PutIfExists` 更新，绝不复活已被吊销或回收的令牌；已过期且无连接的令牌由集群 Leader 在 `LeaseTTL` 宽限后垃圾回收，活跃连接可平稳结束。集群存储中断期间，写入类 RPC 返回可重试的 `unavailable`（`cluster_store_unavailable`），缓存令牌在 `--cluster-store-grace`（默认 `5m`）内继续放行新连接，超过宽限期后新令牌/隧道连接返回 HTTP `503` / `4503`（`cluster_store_unavailable`）。
<!-- /mc:block -->

<!-- mc:block id="proto.credentials" -->
## 凭据源

凭据源属于纯运行时能力，不改变线上协议：`Router` 看到的仍是携带普通凭据的普通连接。

对端可传入回调函数代替静态令牌或隧道字符串（Python 为 `token=` / `tunnel=`，TypeScript 为 `token` / `tunnel`，Go 为 `WithTokenSource` / `WithTunnelSource`）。运行时在每次建立连接（含首次连接与重连）及每个 HTTP 请求前调用该函数，缓存策略由调用方自行控制：

- **凭据源失败**：函数抛出异常或返回空字符串时，当次连接尝试按 `Router` 不可达处理——返回可重试的 `unavailable`（`credential_source`）。
- **凭据类型不匹配**：函数返回错误类型的凭据（例如令牌源返回隧道凭据，或固定了 `e2e_key` 却返回普通 `mtun_` 凭据）时，在发送任何数据前立即抛出 `CredentialSourceError`。
- **收到 `401` / `4401` 时的单次刷新重试**：
  - **客户端**：不缓存拒绝结果，立即再次调用凭据源并重连一次。若刷新后的凭据仍被拒绝，则本次尝试以 `unauthenticated` 失败，下一次调用会再次询问凭据源。连接被 `4401` 关闭时已在途的调用仍以该错误失败（可能已在对端执行）；后续调用会用新凭据重连。返回 `401` 的 HTTP 请求（路由前即被拒）会换新凭据重试一次，但 `client_stream` 除外（请求体无法重发）。
  - **服务实例**：按常规退避策略持续重连，每次重连前询问凭据源，配置了凭据源时永不永久放弃该 `Router`。
- **与 E2E 的协作**：由于 Noise prologue 绑定了隧道凭据的哈希，凭据轮换后会重新执行一次握手；已经确认的配对仍保持已确认状态，后续继续使用 `IK`。
- **跨运行时差异**：纯客户端运行时（`meshcall-swift` 与 `meshcall-jvm`）目前**仅支持静态凭据**，暂不支持动态凭据源回调。
<!-- /mc:block -->

<!-- mc:block id="proto.discovery" -->
## 集群端点发现

内置一元服务 `meshcall.router.v1.Endpoints`（`list {}` → `{endpoints: [{url, node?}], refresh_after_seconds, stale?}`）向 WebSocket 客户端与服务实例通告所有健康边缘 `Router` 的公网 WebSocket 地址（`--cluster-public-url`）：

- **按连接 HRW 排序**：应答的 `Router` 始终将自身公网地址排在最前，其余存活集群边缘节点按当前连接的 64 位大端最高随机权重分数 `sha256(nodeID + "\0" + connectionID)[:8]` 降序排列（同分按 `nodeID` 字典序打破平局），确保边缘宕机时海量连接均匀分散重连。
- **双角色免 ACL 访问**：任意已认证 WebSocket 对端——包括 `client` 连接、`server` 角色服务实例（这是允许 `server` 发送 `call.open` 的唯一例外），以及普通/端到端隧道连接——无需 `call` ACL 即可调用 `Endpoints/list`。该调用始终明文传输，绝不加密封装。
- **存储故障降级**：当 `etcd` 不可达时，边缘节点继续返回最近缓存的对端地址列表并标注 `"stale": true`。
- **运行时刷新周期与故障转移顺序**：
  - 运行时在收到 `hello.ack` 后查询 `Endpoints/list`，并按 `refresh_after_seconds` 周期刷新（`Router` 默认 `60s`；运行时**仅钳制为 `>= 1s`，无上限**）。
  - 断线重连时，候选 `ws://` / `wss://` 地址的尝试顺序为：**已发现的其他边缘节点优先 → 其他静态配置地址 → 刚刚失败的当前地址垫底**。
  - 运行时**绝不会**将已启用的 `wss://` 配置降级到发现的 `ws://` 地址。
- **跨运行时差异**：在 `meshcall/web` 中，`WebMeshCallServer` 支持 `Endpoints/list` 自动发现与故障转移，而浏览器 `WebSocketTransport` 客户端目前暂不支持。
<!-- /mc:block -->

<!-- mc:block id="proto.timeouts" -->
## 超时控制

`timeout_ms`（正整数毫秒）是单次调用的总时间预算，由每个参与节点自处理 `call.open` 起使用各自的**单调时钟**独立计时，无需节点间墙钟同步。省略表示不限。

三层截止时间按递增裕量依次触发，保证正常情况下信息最权威的一层率先返回：

| 执行层级 | 触发时刻 | 触发动作 |
| --- | --- | --- |
| **1. 服务端** | `timeout_ms` | 取消业务处理器，发送 `call.error`（`deadline_exceeded`，`source: "server"`） |
| **2. `Router`** | `timeout_ms + --deadline-grace`（默认 `+500ms`；集群入口转发至宿主节点加 `+1s`，转发至远端去重归属节点加 `+2s`） | 向客户端发送 `call.error`（`deadline_exceeded`，`source: "router"`），向实例发送 `call.cancel`（`reason: "deadline_exceeded"`），计入熔断失败并释放路由 |
| **3. 客户端** | `timeout_ms + max(1s, 10%)`（覆盖建连 + 握手 + 调用） | 在本地以 `deadline_exceeded`（`source: "client"`）失败，并尽力发送 `call.cancel` |

### 流空闲超时（`idle_timeout_ms`）

`idle_timeout_ms`（正整数毫秒）约束同一流方向上相邻两帧 `stream.item`（或从 `call.open` 到首条条目）的最大间隔。一元调用忽略该字段，且 `Router` **不执行**流空闲超时；由每个流方向的**消费端**独立执行：

- **客户端消费 `direction = "server"`**：在本地以 `deadline_exceeded`（`source: "client"`，`idle`）结束调用，并发送 `call.cancel`（`reason: "deadline_exceeded"`）。
- **服务端消费 `direction = "client"`**：取消业务处理器并发送 **`call.error`（`deadline_exceeded`，`source: "server"`，`idle`）**——绝不发送 `call.cancel`（`server` 发送 `call.cancel` 违反角色白名单，会被以 `1008` 断链）。

`deadline_exceeded` 永不标记 `retryable`；是否可安全重试取决于方法语义。
<!-- /mc:block -->

<!-- mc:block id="proto.idempotency" -->
## 幂等键与重试策略

`idempotency_key`（`1..128` UTF-8 字节，超长导致帧解码失败）标识一次调用的逻辑意图，使重试保持安全，并透传给服务端处理器。

### `Router` 去重（5 元组键）

对于未加密封装的**一元调用**，`Router` 按 **5 元组** `(service, method, idempotency_key, instance_id, scope)` 去重：

- 非定向调用的 `instance_id` 为空（同一幂等键发往两个不同定向实例视作两次独立调用）。
- `scope` 用于隔离不同调用方：隧道连接为 `"t:" + tunnel_id`，带 `principal` 的临时范围令牌为 `"p:" + token_principal`，其余为 `""`。

缓存约束：**`60s` TTL** 与 **`4096` 条 FIFO 容量上限**（绝不淘汰仍在途的条目）。去重表仅为内存缓存，`Router` 重启后会丢失，最坏情况下对遵守幂等键的处理器多执行一次。

- **合并等待与重放**：首笔调用在途期间，携带相同去重键的后续 `call.open` 会作为等待者加入（计入 `--max-calls-per-connection`）并收到同一终止帧（改写为各自的 `call_id`）；完成后终止帧在 `60s` 窗口内直接重放。
- **传输失败与业务错误分类（`dedupTransportFailure`）**：
  - 瞬态路由/传输失败**不会污染重放缓存**；在途等待者收到同一失败，条目转为 `60s` 墓碑以便重试重新执行：
    - `instance_lost`、`node_lost`、`instance_offline`、`instance_draining`、`overloaded` → 使等待者失败并记录 `lastInstance`，下次非定向重试优先避开该实例。
    - `deadline_exceeded`、`flow_control_violation`、`router_draining`、`router_shutdown`、`cancelled` → 使等待者失败，不标记避开该实例。
  - 其余已落定的 `call.error`（如 `invalid_argument`、`permission_denied` 或业务错误）**会被缓存并重放**。
- **取消规则**：等待者发送 `call.cancel` 仅移除其自身，主调用继续运行。主调用方取消或断开时，`Router` 向实例转发 `call.cancel`，并向所有加入的等待者返回可重试的 `cancelled`（`source: "router"`，`cancelled`）。
- **不去重的形态**：`server_stream` 与 `client_stream` 仅透传 `idempotency_key` 而不去重；`duplex` 携带 `idempotency_key` 会在路由前（及直连服务端）被拒绝，返回不可重试的 `invalid_argument`（`idempotency_key_on_duplex`）；加密封装的 E2E 调用永不去重（密文终止帧只能在原 Noise 会话内解密）。

### 客户端内置 `RetryPolicy` 默认值

客户端运行时仅在满足以下全部条件时自动重试失败的**一元调用**：`retryable` 为 `true`、`code` 位于 `retry_codes`（默认 `unavailable`、`resource_exhausted`），且契约将方法标注为 `idempotent` 或调用携带了 `idempotency_key`。各运行时默认退避参数为：**最多 `3` 次尝试**、**初始延迟 `100ms`**、**最大延迟 `2s`**、**`2x` 倍增**、**`±20%` 抖动**。所有尝试共享同一个 `timeout_ms`，经历重试后的最终错误会附加 `details.attempts`。
<!-- /mc:block -->

<!-- mc:block id="proto.streaming" -->
## 流方向与流量控制

- **方向与严格序号**：`client` 方向由客户端生产、服务端消费；`server` 方向由服务端生产、客户端消费。两个方向的 `sequence` 彼此独立，均从 `0` 开始严格递增（`0, 1, 2, …`）。
- **半关闭**：`stream.end` 仅关闭指定发送方向，不关闭对向流，也不终止调用。
- **条目信用额度（`stream.window`）**：生产方在无信用时不得发送 `stream.item`。每帧 `stream.window` 授予指定方向额外 `credit > 0` 个条目额度（各运行时标准初始窗口为**每个方向 `16` 条**；HTTP 服务端流初始授予 `128` 条，每刷新写出 `64` 条补发 `64` 条）。生产方运行时可在等待信用期间预取 1 个条目，以便无需额外额度即发现迭代器结束。
- **`Router` 强制校验**：`Router` 按路由、按方向追踪信用额度，累加时在 `MaxInt64` 处饱和防溢出。信用归零时收到的任何 `stream.item` 均被丢弃（绝不转发）：
  - `Router` 以不可重试的 `protocol_error`（`source: "router"`，`flow_control_violation`；若为实例违规同时附 `instance_id`）终止该调用，向实例发送 `call.cancel`（`reason: "flow_control_violation"`），双方连接均保持不断开。
  - **熔断记账**：若违规生产方为**服务实例**，`Router` 同时为该实例记入一次熔断器失败。
  - 消费端运行时执行对称的信用校验（`protocol_error`）。
- **慢节点保护**：由于被缓冲的流条目都出自消费端主动授予的信用，`Router` 按字节（`--outbox-size`）而非帧数限制队列。停滞的消费端若使其请求的数据超过 `--outbox-size`，将作为慢节点被断开。
<!-- /mc:block -->

<!-- mc:block id="proto.duplex" -->
## 双向流调用

`duplex` 调用复用相同的 `stream.item`、`stream.end` 与 `stream.window` 帧实现双向并发流式传输。两个方向各自维护独立序号、信用额度、半关闭与消费端执行的 `idle_timeout_ms`。调用以**不带负载**的 `call.result` 或 `call.error` 结束（尾部元数据照常随终止帧返回）。

双向流是受限的最后手段，方法必须在契约中显式提供 `duplex_reason`。`duplex` 方法受以下硬性约束：

- **绝不重试、绝不去重**，禁止携带 `idempotency_key`（`invalid_argument`、`idempotency_key_on_duplex`），且不可标注 `idempotent` 或 `read_only`；
- **不可通过 HTTP 访问**（`405`、`method_not_found`、`duplex_over_http`）；
- **全生命周期固定到单个实例**：仅在 `call.open` 时均衡一次，排空期间等待其结束（受排空超时限制）；
- 超时、熔断器与拦截器均将其视为单次调用（仅观测打开与终止，不逐条观测流条目）；
- **存在双向死锁风险**：若客户端持续发送而不并发读取输出，服务端输出信用耗尽后会阻塞、停止读取输入，最终导致客户端输入信用也耗尽而死锁。运行时不检测此类死锁，必须并发读写输出（或严格交替收发）。

只要两个方向不需要真正交错通信，就优先选用 `server_stream` + 一元调用，或 `client_stream`。
<!-- /mc:block -->

<!-- mc:block id="proto.liveness" -->
## 心跳保活

MeshCall 在协议层使用 `ping` / `pong` 帧保活，而非依赖底层传输机制，以确保 TCP、Unix Socket、命名管道与浏览器表现完全一致：

- **主动连接方**（客户端或连接到 `Router` 的服务实例）：空闲满 `ping_interval`（默认 **`15s`**）时发送 `ping`；若 **`10s`**（`ping_timeout` 默认值）内未收到匹配 `nonce` 的 `pong`，则主动断开连接，连接上所有活跃调用以可重试的 `unavailable` 失败。
- **被动接收方**（`Router` 或直连服务端）：若超过 `idle_timeout`（`--idle-timeout`，默认 **`45s`**，必须大于 `ping_interval + ping_timeout`）未收到任何帧，即关闭连接。
- **控制帧优先级**：任意对端必须以控制优先级回复携带相同 `nonce` 的 `pong`；未匹配任何已发 `ping` 的 `pong` 被忽略。
- **`Router` 主动发送 `ping` 的两种例外**：常规连接由空闲超时守护，但在以下两种场景中 `Router` 会主动发送 `ping`：
  1. **重复实例主动探活**：同认证主体以重复本机 `instance_id` 重连时，`Router` 向旧连接发送 `nonce: "probe-<16-hex>"` 的 `ping` 并等待 `2s`（见[连接握手与服务注册](#连接握手与服务注册)）。
  2. **集群节点间链路保活**：`/cluster/v1/link` 双方每 **`5s`** 发送 `ping`，静默 **`15s`** 即断开链路（见[集群节点间链路](#集群节点间链路)）。
- **移动端回前台即时探活**：`meshcall-swift`（`checkConnection(timeout:)` 默认 `3s`）与 `meshcall-jvm`（`checkConnection(timeoutMs = 3_000)` / `checkConnectionAsync`）提供按需 `ping` 探测，供 App 回到前台（`onResume` / `scenePhase`）时立即清理半开连接，无需等待 `ping_interval`。
<!-- /mc:block -->

<!-- mc:block id="proto.errors" -->
## 错误码与连接关闭码

协议错误通过 `call.error.error = {code, message, retryable?, details?}` 返回稳定的机器可读错误码。默认绝不透出内部异常详情与堆栈。业务错误可在同一信封内使用带命名空间的错误码。

### 标准错误码

| 错误码 (`code`) | 含义 | 默认 `retryable` | 常见来源 |
| --- | --- | --- | --- |
| `cancelled` | 调用被调用方或对端取消 | 否（加入的去重等待者为是） | client、server、Router |
| `deadline_exceeded` | `timeout_ms` 或 `idle_timeout_ms` 超时 | 否 | server、Router、client |
| `invalid_argument` | 请求/输入校验失败、元数据非法或调用不可路由 | 否 | server、Router、client |
| `method_not_found` | 未知服务或方法（或 HTTP 拒绝 duplex） | 否 | server、Router |
| `permission_denied` | 身份无权限（或实例要求已认证 E2E 客户端） | 否 | Router、server |
| `unauthenticated` | 凭据无效/过期/被吊销，或 E2E 握手/帧校验失败 | 否 | Router、server、client |
| `resource_exhausted` | 达到容量上限（`max_inflight`、并发/连接上限或 `frame_too_large`） | 是（`frame_too_large` 为否） | Router、server、client |
| `unavailable` | 无可用实例、连接断开、熔断打开或集群存储不可达 | 是（`instance_unknown`、`no_matching_scopes` 为否） | Router、client、server |
| `protocol_error` | 帧或 Schema 违反本协议 | 否 | 任意节点 |
| `internal` | 服务端意外异常或服务端输出契约校验 bug | 否 | server |

### 结构化 `details` 与 `reason` 全表

`details` 包含结构化字段：`source`（`client` | `router` | `server`）、`reason`、`instance_id`、`attempts`（客户端重试策略在尝试次数 `> 1` 时附加）、`stage`（非密码学故障中断 E2E 握手时为 `e2e_handshake`）、`violations`（`[{path, code, message}]`）以及 `max_ttl_seconds`（`ttl_too_long` 时附带）。

| `details.reason` | 错误码 | 来源 (`source`) | 可重试 | 触发条件与恢复方式 |
| --- | --- | --- | --- | --- |
| `no_instances` | `unavailable` | `router` | 是 | `service` 没有任何已注册实例；退避重试 |
| `instance_lost` | `unavailable` | `router` | 是 | 处理中的实例断开（附 `instance_id`）；切换实例重试 |
| `overloaded` | `resource_exhausted` | `router` / `server` | 是 | 触达 `max_inflight`、`--max-calls-per-connection`、`--max-routes`、`--max-tunnels`、`--max-tokens` 或 `--http-max-inflight` |
| `circuit_open` | `unavailable` | `router` | 是 | 所有提供该方法的实例均处于熔断状态；等待冷却后重试 |
| `balance_disabled` | `unavailable` | `router` | 是 | `balance: disabled` 方法存在多个已注册实例 |
| `cancelled` | `cancelled` | `router` | 是 | 加入的幂等调用被主调用方取消或断链 |
| `instance_unknown` | `unavailable` | `router` / `server` | 否 | 定向调用的 `instance_id` 未注册该 `service`（或 `Registry/describe_instance` 查询不存在/无权访问的实例） |
| `no_matching_scopes` | `unavailable` | `router` | 否 | `TunnelService/open` 启用 `intersect_scopes: true` 时，目标 `instance_id` 未注册所请求的任何服务或方法 |
| `instance_draining` | `unavailable` | `router` | 是 | 定向调用的 `instance_id` 正在排空 |
| `instance_required` | `invalid_argument` | `router` / `server` | 否 | 调用 `targeted: true` 服务时未传 `instance_id` |
| `instance_offline` | `unavailable` | `router` | 是 | 隧道目标离线、远端集群链路断开或集群节点失联且处于 `--cluster-offline-grace` 宽限期内 |
| `node_lost` | `unavailable` | `router` | 是 | 跨节点转发中的调用丢失目标集群节点或 `/cluster/v1/link` |
| `instance_id_held` | `unavailable`（关闭码 `4503`） | `router` | 是 | `instance_id` 被本地排空实例或其他集群节点持有（`closeError` 将其写入 `message`） |
| `cluster_store_unavailable` | `unavailable`（RPC / `4503` / `503`） | `router` | 是 | 集群存储（`etcd`）不可达导致写入失败或超过 `--cluster-store-grace` |
| `router_draining` | `unavailable` | `router` | 是 | `Router` 排空中；调用未到达任何实例，可安全切节点重试 |
| `router_shutdown` | `unavailable` | `router` | 是 | `Router` 停机超时中止在途调用 |
| `tunnel_rejected` | `permission_denied` | `router` | 否 | `TunnelService/open` 被实例拒绝（`e2e_key_mismatch`、`e2e_required` 或业务策略）或实例缺少 `tunnels` 能力 |
| `tunnel_scope` | `permission_denied` | `router` | 否 | 隧道连接上的调用超出授权视图（`instance_id` 为隧道目标） |
| `tunnel_e2e_required` | `permission_denied` | `router` | 否 | 在端到端隧道上发送明文 `call.open` 或发起 HTTP `/v1/call` |
| `e2e_peer_required` | `permission_denied` | `server` | 否 | 服务开启了 `require_e2e_peer`（需 `IK` / `IKpsk2`），但调用来自明文/NK/直连/账号路径 |
| `e2e_handshake_failed` | `unauthenticated` | `server` / `client` | 否 | 密钥非法、Noise 消息验证失败、客户端被拒绝或配对 `confirm` 失败 |
| `pairing_unknown` | `unauthenticated` | `server` | 否 | `IKpsk2` 握手中的 `pairing_id` 未知、已过期或已使用 |
| `e2e_session_unknown` | `unauthenticated` | `server` | 否 | 未知或未确认的待定 E2E 会话；客户端断开该连接、重新握手并对一元调用重试一次 |
| `e2e_frame_rejected` | `unauthenticated` | `server` / `client` | 否 | 密文被篡改、重放、落出窗口、跨调用挪用或业务内容帧意外明文 |
| `tunnel_revoked` | `unauthenticated` | `router` | 否 | `Router` 以 `4401` `tunnel_revoked` 关闭隧道；需向签发方重新申请 |
| `tunnel_closed` | `unauthenticated` | `router` | 否 | `Router` 以 `4401` `tunnel_closed` 关闭隧道（实例变更或拒绝重新要约） |
| `key_changed` | `unauthenticated` | `router` | 否 | 实例轮换 X25519 公钥（`4401` `key_changed`）；需重新固定公钥并申请新隧道 |
| `token_revoked` | `unauthenticated` | `router` | 否 | `Router` 以 `4401` `token_revoked`（或 HTTP `401`）断开被吊销令牌的连接 |
| `token_expired` | `invalid_argument` | `router` | 否 | `renew_token` 目标已过期、已吊销、未知或属于他人；改为签发新令牌 |
| `ttl_invalid` | `invalid_argument` | `router` | 否 | `issue_token` / `renew_token` 的 `ttl_seconds < 1` |
| `ttl_too_long` | `invalid_argument` | `router` | 否 | `ttl_seconds` 超过 `--token-max-ttl`（`details.max_ttl_seconds` 给出上限） |
| `credential_source` | `unavailable` | `client` | 是 | 凭据源回调抛错或返回空值 |
| `idempotency_key_on_duplex` | `invalid_argument` | `router` / `server` | 否 | `duplex` 调用携带了 `idempotency_key` |
| `flow_control_violation` | `protocol_error` | `router` / 对端 | 否 | 生产方在无信用时发送 `stream.item` |
| `frame_too_large` | `resource_exhausted` | `client` / `server` | 否 | 出站帧超过 `max_frame_size`（或 JVM OkHttp `16 MiB` 上限） |
| `idle` | `deadline_exceeded` | `client` / `server` | 否 | 流消费端 `idle_timeout_ms` 超时 |
| `reserved_metadata` | `invalid_argument` | `client` / `server` | 否 | 调用方元数据或服务端尾部元数据使用了保留前缀 `meshcall-` |
| `missing_metadata` | `invalid_argument` | `server` | 否 | 缺少必填的 DI 元数据键（附 `violations`） |
| `invalid_metadata` | `invalid_argument` | `client` / `server` | 否 | 元数据键为空或 DI 元数据值解析失败 |
| `request` / `input_item` | `invalid_argument` | `server` | 否 | 请求负载或客户端流条目未通过契约 Schema（附 `violations`） |
| `invalid_response` / `invalid_output_item` | `internal`（`server`）/ `protocol_error`（`client`） | `server` / `client` | 否 | 响应或服务端流条目未通过契约 Schema（服务端 bug 或客户端版本偏移） |
| `policy_violation` | `permission_denied` | `router` | 否 | 连接以 `1008` 关闭（角色无权、注册被拒或非法帧） |
| `duplex_over_http` | `method_not_found`（`405`） | `router` | 否 | 通过 HTTP `/v1/call` 调用 `duplex` 方法 |
| `http_method` | `invalid_argument`（`400`） | `router` | 否 | 对 `/v1/call/*` 发送非 `POST` 请求（返回 `Allow: POST`） |
| `http_path` | `invalid_argument`（`400`）/ `method_not_found`（`404`） | `router` | 否 | `/v1/call/{service}/{method}` 路径格式非法或未知 `/v1/*` 路径 |
| `http_content_type` | `invalid_argument`（`415`） | `router` | 否 | HTTP `client_stream` 缺少 `Content-Type: application/x-ndjson` |
| `http_body` | `invalid_argument`（`400`） | `router` | 否 | JSON/NDJSON 非法，或请求体/单行超过 `--max-frame-size` |
| `http_header` | `invalid_argument`（`400`） | `router` | 否 | `MeshCall-Timeout-Ms`、`MeshCall-Idle-Timeout-Ms`、`Idempotency-Key` 非法或超时大于 `--http-max-timeout` |
| `store_unavailable` | （`TunnelHost/closed`） | `router` | — | 实例接受隧道要约后写入集群存储失败时发给实例的关闭通知 |

### WebSocket 关闭码与重连规则

| 关闭码 / HTTP 状态 | 映射的客户端错误 | 是否填充 `details.reason` | 重连行为 |
| --- | --- | --- | --- |
| `4401` / HTTP `401` | `unauthenticated`（不可重试） | **仅当**关闭原因在 `4401` 白名单内：`tunnel_revoked`、`tunnel_closed`、`key_changed`、`token_revoked` | 客户端与实例均停止重连（配置[凭据源](#凭据源)除外） |
| `4403` / HTTP `403` | `permission_denied`（不可重试） | 否（写入 `message`） | 客户端停止重连 |
| `4429` / HTTP `429` | `resource_exhausted`（可重试） | 否（写入 `message`） | 按退避策略重连 |
| `4503` / HTTP `503` | `unavailable`（可重试） | 否（`instance_id_held`、`cluster_store_unavailable` 等关闭原因保留在 `message`） | 按退避策略重连 |
| `1008` | `permission_denied`（不可重试） | `policy_violation`（`Router` 原因写入 `message`） | 客户端停止；**服务实例继续重试**注册（冲突可能解除） |
| `1001`、`1009` 或网络断开 | `unavailable`（可重试） | 否 | 按退避策略重连 |

当所有已配置的 `Router` 均拒绝某服务实例的凭据（`401` / `4401`，且未配置凭据源）时，`run` / `serve` 以该 `unauthenticated` 错误退出，以便进程管理器用新凭据重启。
<!-- /mc:block -->

<!-- mc:block id="proto.validation" -->
## 校验失败与可选/可空字段语义

服务端会依据契约校验请求负载、每个输入流条目、响应负载以及每个输出流条目：

- **请求或输入条目无效**：返回 `invalid_argument`、`source: "server"`、`reason: "request"` 或 `"input_item"`、固定信封 `message`（`"Invalid request"` / `"Invalid input stream item"`）以及 `details.violations`：元素为 `{path, code, message}` 的列表，其中 `path` 为点分路径（如 `"profile.tags.0"`，根为 `""`），`code` 为简短校验关键字（如 `type`、`missing`、`int_parsing`）。
- **响应或输出条目无效**：返回 `internal`、`source: "server"`、`reason: "invalid_response"` 或 `"invalid_output_item"`。这属于服务自身 bug，违规详情仅记录在服务端日志中，绝不发送到线上。
- **客户端 Schema 校验**：持有契约的客户端（所有生成客户端及 Python Pydantic 客户端）同样校验收到的响应与输出流条目。不匹配时在本地报告 `protocol_error`（`source: "client"`，`reason: "invalid_response"` 或 `"invalid_output_item"`，附 `violations`），表明双方契约版本偏移，重试无法修复。
- **零值泄露不变量**：校验错误的任何字段都绝不得回显被拒绝的原始输入值。运行时为每个错误码提供类型化异常子类（`InvalidArgumentError`、`DeadlineExceededError` 等），调用方无需比对原始字符串。

### 可选字段 vs. 可空字段

跨语言通信中，可选字段（未出现在 JSON Schema `required` 中）与可空字段具有严格区分的线上语义：

| 字段类别 | 线上协议约定 | 当前各服务端运行时实测行为 |
| --- | --- | --- |
| **可选非可空字段**（不在 `required` 中，Schema 禁止 `null`） | 客户端未传值时**应省略该键**，而非发送 `null` | **跨运行时差异**：TypeScript 服务端（`meshcall` / `meshcall/web`）通过 `normalizeNullOptionals` 剥离 `null`（视同未传并应用默认值）；**Python（Pydantic）与 Go（JSON Schema 校验器）目前会以 `invalid_argument` 拒绝 `null`** |
| **必填可空字段**（在 `required` 中，Schema 允许 `null`） | 始终在线上发送（为空时发 `null`） | 所有服务端运行时均原样保留 `null` |
| **必填非可空字段**（在 `required` 中，Schema 禁止 `null`） | 必须存在且不为 `null` | 缺失或为 `null` 时一律以 `invalid_argument` 拒绝 |

为确保与全部服务端运行时兼容，客户端对未设置的可选非可空字段应始终省略键名，避免序列化为 `null`。
<!-- /mc:block -->

<!-- mc:block id="proto.http" -->
## HTTP 调用

`Router` 在同一监听端口上接受普通 HTTP 请求，并将每个请求翻译为虚拟客户端的逻辑帧，因此鉴权、负载均衡、超时、熔断、去重与定向路由行为与 WebSocket 调用方完全一致。HTTP **完整支持 `unary` 与 `server_stream`，支持带背压的 NDJSON `client_stream`，不支持 `duplex`**。

路径分流规则：`/healthz` 与 `/readyz` 响应健康检查；以 `/v1/` 开头且不带 `Upgrade: websocket` 的请求走 HTTP v1 映射（在 `/v1/` 前缀下保持稳定）；其余路径均为 WebSocket 升级。`Router` HTTP 服务器默认执行 `ReadHeaderTimeout: 5s`、`MaxHeaderBytes: 16 KiB` 与 `IdleTimeout: 120s`。

### 请求

`POST /v1/call/{service}/{method}`：

| 请求头 | 映射的帧字段与规则 |
| --- | --- |
| `Authorization` | `Basic …`、`Bearer mk_…`、`Bearer mt_…` 或 `Bearer mtun_…`；省略时为 `anonymous` |
| `MeshCall-Timeout-Ms` | `timeout_ms`（正整数；不得超过 `--http-max-timeout`） |
| `MeshCall-Idle-Timeout-Ms` | `idle_timeout_ms`（正整数） |
| `Idempotency-Key` | `idempotency_key`（`<= 128` 字节） |
| `MeshCall-Instance` | `instance_id`（定向调用） |
| `MeshCall-Meta-<key>` | 写入一条 `metadata`，`<key>` 统一转为小写 |

未提供 `MeshCall-Timeout-Ms` 时，`unary` 与 `client_stream` 默认采用 `--http-default-timeout`（默认 `30s`，受 `--http-max-timeout` 截断）；`server_stream` 不设默认超时，以便长生命周期更新流持续运行。

按调用形态区分的请求体格式：

- **`unary` / `server_stream`**：JSON 请求负载（空请求体等价于 `{}`），不校验 `Content-Type`（兼容 `curl -d` 默认表单类型）。
- **`client_stream`**：必须携带 `Content-Type: application/x-ndjson`（否则返回 `415`、`invalid_argument`、`http_content_type`）。第 1 行为请求负载，后续每个非空行为一条输入流条目。`Router` 仅在实例授予信用时才读取下一行，借 TCP 窗口反向施加背压而不在 `Router` 内存中无界缓冲；读请求体受 `--idle-timeout` 约束。
- **`duplex`**：以 `405`（`method_not_found`、`duplex_over_http`）拒绝。
- **客户端断开**：关闭 HTTP 请求会向实例发送 `call.cancel`。

HTTP 准入与请求校验失败均返回 `{"error": {...}}`（`source: "router"`）：对 `/v1/call/*` 使用非 `POST` 方法 → `400`（`Allow: POST`、`http_method`）；`/v1/call/*` 路径格式非法 → `400`（`http_path`）；未知 `/v1/*` 路径 → `404`（`method_not_found`、`http_path`）；JSON/NDJSON 非法或请求体/单行超过 `--max-frame-size` → `400`（`http_body`）；请求头非法或超时大于 `--http-max-timeout` → `400`（`http_header`）；`Router` 停机中 → `503`（`unavailable`）；并发 HTTP 调用超过 `--http-max-inflight`（默认 `10000`）→ `429` + `Retry-After: 1`（`resource_exhausted`、`overloaded`）。

### 响应

- **`unary` 与 `client_stream`**：`200`、`Content-Type: application/json`，返回紧凑 JSON 结果负载。每条服务端尾部元数据输出为 `MeshCall-Trailer-<key>` 响应头（**错误响应同样会输出尾部元数据响应头**）。
- **`server_stream`**：`200`、`Content-Type: application/x-ndjson`、`X-Accel-Buffering: no`。`Router` 初始向实例授予 `128` 条流控信用，每刷新写出 `64` 条补发 `64` 条。每行是一个带类型信封的 JSON：

```text
{"item": {...}}
{"item": {...}}
{"end": {"trailers": {"key": "value"}}}
```

首条条目写出后发生的错误会用 `{"error": {...}, "trailers": {...}}` 替代 `end` 行。每条完整流必定以且仅以一个 `end` 或 `error` 行结束（缺失结束行说明响应被中途截断）。首条条目之前的错误按普通 HTTP 状态码、JSON 错误信封与 `MeshCall-Trailer-<key>` 响应头返回：

| 错误码 | HTTP 状态码 |
| --- | --- |
| `invalid_argument` | `400`（`http_content_type` 为 `415`） |
| `unauthenticated` | `401` |
| `permission_denied` | `403` |
| `method_not_found` | `404`（`duplex_over_http` 为 `405`） |
| `resource_exhausted` | `429` |
| `cancelled` | `499` |
| `internal`、`protocol_error`、业务错误码 | `500` |
| `unavailable` | `503` |
| `deadline_exceeded` | `504` |

### 服务发现与健康检查

- `GET /v1/services` → `meshcall.router.v1.Registry/list`；`GET /v1/services/{service}` → `meshcall.router.v1.Registry/describe`；`GET /v1/openapi.json` → 根据已注册契约实时生成的 OpenAPI 3.1 文档。三者均需要 Registry 调用权限并按调用方权限过滤（隧道连接仅展示隧道视图）。
- `GET /healthz`（`200`，`{"status":"ok"}`）与 `GET /readyz`（`200`，`{"status":"ready"}`，排空停机时返回 `503` `{"status":"stopping"}`）无需凭据、不暴露任何服务，且带 `Cache-Control: no-store`。集群模式下，`/readyz` 额外返回 `{"status":"ready","cluster_store":"up"|"unavailable"}`；存储中断期间仍保持 HTTP `200`，避免负载均衡器摘除节点而误伤存活连接。

### 浏览器与跨域

- 跨源 HTTP 调用与 WebSocket 升级仅对 `--http-cors-origin` 列出的源开放（精确匹配或 `*`）。未列出的 `OPTIONS` 预检返回 `403`；放行的预检返回 `204`，并附带 `Access-Control-Allow-Methods: GET, POST`、`Access-Control-Allow-Headers: Authorization, *`、`Access-Control-Max-Age: 600`、`Access-Control-Expose-Headers: *` 与 `Vary: Origin`。
- 协议从不使用 Cookie，凭据必须显式传递（`Authorization` 请求头或 `hello.authorization`）。
- TypeScript 的 `meshcall/web` 入口零 Node 依赖，同时支持：
  - `ws(s)://` 客户端（全部 4 种调用形态、隧道与 E2E），
  - 基于 `fetch` 的 `http(s)://` 客户端（一元、服务端流、客户端流），
  - **`WebMeshCallServer`**，可直接在浏览器运行时内挂载并提供 MeshCall 服务。

### 部署与代理缓冲

部署在 `Router` 前方的反向代理必须关闭 `client_stream` 请求体缓冲（nginx：`proxy_request_buffering off`），并关闭 `server_stream` 响应缓冲（nginx：`proxy_buffering off`，或遵循 `Router` 在流式响应上发出的 `X-Accel-Buffering: no`）。
<!-- /mc:block -->

<!-- mc:block id="proto.cluster-link" -->
## 集群节点间链路

`Router` 集群节点通过集群存储（`etcd`）发现集群成员与实例目录，并在各节点的私有 `--cluster-listen` 地址上建立专用 WebSocket 链路 `/cluster/v1/link`（支持 `ws://`，配置集群 TLS/mTLS 后为 `wss://`）转发跨节点 RPC 帧。

### 确定性拨号与 4 帧 HMAC-SHA256 双向握手

每对节点之间维护一条链路：字典序**较小 `NodeID`** 的节点主动发起拨号（退避 `50ms` 至 `2s`），较大节点被动接收。同对端的新认证链路会立即取代旧链路（旧链路上的在途调用以可重试的 `unavailable`、`node_lost` 结束）。

双方在 `5s` 握手超时内使用共享集群密钥（`>= 16` 字节）完成双向挑战认证：

1. **拨号方 → 接收方**：`node.hello` `{kind, protocol: "meshcall/1", cluster, node_id, nonce}`（`nonce` 为 16 字节随机十六进制串）。
2. **接收方 → 拨号方**：`node.hello.ack` `{kind, node_id, nonce, proof}`，其中 `proof` 为十六进制 `HMAC-SHA256(key, "meshcall-node-link\0acceptor\0<cluster>\0<dialerID>\0<acceptorID>\0<dialerNonce>\0<acceptorNonce>\0")`。
3. **拨号方 → 接收方**：`node.auth` `{kind, proof}`，按相同输入但角色替换为 `"dialer"` 计算。
4. **接收方 → 拨号方**：`node.ready` `{kind}`。

同时绑定双方节点 ID、双方随机 `nonce`、集群名与角色可彻底防范重放与反射攻击。握手校验失败以 `1008` 关闭链路。

### 帧裕量、转发字段与集群时间窗口

- **帧长裕量与链路保活**：节点间链路的读写上限为 `MaxFrameSize + 64 KiB`（`linkFrameSlack`），允许入口节点附加内部转发字段而不触碰 `MaxFrameSize`。链路双方每 **`5s`** 发送 `ping`，静默 **`15s`** 即断开链路。
- **内部转发字段**：入口节点在转发 `call.open` 时附加 `cluster_scope`（调用方去重作用域 `t:<tunnel_id>` 或 `p:<principal>`）与 `cluster_target`（非定向调用路由至指定远端实例时传递目标 ID，使服务实例侧看到的 `instance_id` 仍为空）。这两个字段在外部客户端入站与投递给本地实例前均会被剥离。
- **去重归属节点与环回改写**：未加密的带幂等键非定向一元调用，会转发至使 `sha256(nodeID + "\0" + dedupKey)[:8]` 最大的已连接集群节点。若该去重归属节点 `O` 最终选中了位于原入口节点 `I` 上的实例（`I → O → I` 共用同一链路），`O` 会将出站 `call_id` 改写为 `meshcall-hop-<24-hex>`，并在响应返回时还原原始 `call_id`。
- **截止时间裕量**：入口节点直转宿主节点时为自身兜底计时器增加 **`+1s`**（`clusterDeadlineSlack`），转发给远端去重归属节点时增加 **`+2s`**，确保宿主节点的截止时间率先触发并取消实例处理器。
- **集群时间窗口**：
  - **租约 TTL**（`--cluster-lease-ttl`，默认 `10s`，每 `LeaseTTL / 3` 续租）：约束故障节点的 `nodes/` 与 `instances/` 目录项在 `etcd` 中的存活上限。
  - **离线宽限期**（`--cluster-offline-grace`，默认 `60s`）：为失联节点上的实例保留墓碑，使其在重连到存活节点期间，定向调用收到可重试的 `unavailable`（`instance_offline`）而非 `instance_unknown`。
  - **存储中断宽限期**（`--cluster-store-grace`，默认 `5m`）：`etcd` 不可达期间，缓存的临时范围令牌与隧道继续放行新连接；超出宽限期后，新的令牌/隧道连接返回 HTTP `503` / `4503`（`cluster_store_unavailable`）。
- **链路断开**：`/cluster/v1/link` 断开会立即终止所有途经该链路的路由——调用方收到可重试的 `unavailable`（`node_lost`，已知时附 `instance_id`），服务实例收到 `call.cancel`（`reason: "node_lost"`）。
<!-- /mc:block -->
