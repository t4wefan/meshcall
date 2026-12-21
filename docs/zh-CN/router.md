<!-- mc:block id="router.overview" -->
# Router 架构与运维参考

[English](../router.md) | **简体中文**

MeshCall 只有一套统一的 Router 实现：独立编译的 Go 可执行文件 `meshcall-router`（使用 Go `1.26.0` 构建）。各语言启动器——Python `LocalRouter`、TypeScript `LocalRouter` 与 Go `StartLocalRouter` / `NewLocalRouter`——均负责拉起、监管并停止同一个可执行文件，不在各语言内重复维护路由表，也不使用 FFI。在生产环境中，`meshcall-router` 可单机运行或接入 etcd 组成多节点集群，同时服务全部 6 套运行时与任意普通 HTTP 客户端。

```mermaid
flowchart LR
  PL["Python LocalRouter"] -. "监管子进程" .-> R["Go Router (meshcall-router)"]
  TL["TypeScript LocalRouter"] -. "监管子进程" .-> R
  GL["Go LocalRouter"] -. "监管子进程" .-> R

  PY["Python (Client + Server)"] <-->|"meshcall/1 (ws/unix/pipe/http)"| R
  TSN["TS Node (Client + Server)"] <-->|"meshcall/1 (ws/unix/pipe/http)"| R
  TSW["TS meshcall/web (Client + WebMeshCallServer)"] <-->|"ws(s) / http(s)"| R
  GO["Go (Client + Server)"] <-->|"meshcall/1 (ws/unix/pipe/http)"| R
  SW["Swift (纯客户端)"] <-->|"ws(s)"| R
  JV["JVM / Android (纯客户端)"] <-->|"ws(s)"| R
  HC["HTTP 客户端"] <-->|"/v1/call, /v1/services, /v1/openapi.json"| R

  R --> BI["内置服务: Registry / AuthService / TunnelService / Endpoints"]
  R <-->|"集群模式: /cluster/v1/link 与 etcd"| CL["集群对端节点 + etcd"]
```

### 传输协议

客户端与服务实例始终主动向 Router 发起连接，所有传输承载完全相同的 `meshcall/1` 逻辑帧：

| 传输方式 | Router 标志 | 客户端地址 | 说明与边界 |
| --- | --- | --- | --- |
| **TCP** | `--host`、`--port` | `ws://`、`wss://`、`http://`、`https://` | 默认 `127.0.0.1`，端口 `0` 由系统分配临时端口。同一监听器同时提供 WebSocket、`/v1/`、`/healthz` 与 `/readyz`。Router 自身不终结客户端 TLS，跨网络请置于 TLS 反向代理之后使用 `wss://` / `https://`。集群模式仅支持 TCP。 |
| **Unix 套接字** | `--unix-socket PATH` | `unix:///path` | 仅限非 Windows 平台；与 `--host`/`--port`/`--pipe` 互斥。路径解析为绝对路径且长度必须 `<= 103` 字节；若路径已存在则启动失败；父目录按 `0750` 权限创建。仅限单机模式（不可加入集群）。 |
| **命名管道** | `--pipe NAME` | `pipe://NAME` | 仅限 Windows（`\\.\pipe\NAME`）；与 `--host`/`--port`/`--unix-socket` 互斥。DACL 仅允许 Router 自身用户、`SYSTEM` 与 `Administrators` 访问。仅限单机模式（不可加入集群）。 |

### `LocalRouter` 启动器

三套全栈运行时均内置或自动查找 `meshcall-router`，通过子进程启动器传入 `--shutdown-on-stdin-close`：

| 运行时 | 入口 | 支持的启动器选项 |
| --- | --- | --- |
| **Python** | `LocalRouter(...)` | `host`（`"127.0.0.1"`）、`port`（`0`）、`unix_path`、`pipe`、`max_frame_size`、`outbox_size`、`binary_path`、`auth_file`、`max_connections`、`metrics_listen`、`http_cors_origins`、`http_default_timeout`、`startup_timeout`（`10s`）、`shutdown_timeout`（`5s`）。 |
| **TypeScript** | `LocalRouter.start({...})` / `new LocalRouter({...})` | `host`、`port`（`0`）、`unixPath`、`pipe`、`maxFrameSize`、`outboxSize`、`binaryPath`、`authFile`、`maxConnections`、`metricsListen`、`httpCorsOrigins`、`httpDefaultTimeoutMs`、`startupTimeoutMs`、`shutdownTimeoutMs`。 |
| **Go** | `StartLocalRouter(ctx, opts...)` / `NewLocalRouter(opts...)` | `WithHost`（`"127.0.0.1"`）、`WithPort`（`8765`；传 `0` 分配临时端口）、`WithUnixSocket`、`WithPipe`、`WithHTTPConfig(defaultTimeout, corsOrigins...)`、`WithMetricsListen`、`WithAuthFile`、`WithRouterLimits(outboxSize, maxConnections)`、`WithRouterBinary`。 |

> **Go 注意事项**：`WithMaxFrameSize` 是 `MeshOption`，而非 `LocalRouterOption`。若需调整 Go 启动的 Router 的 `--max-frame-size`，请通过环境变量 `MESHCALL_ROUTER_MAX_FRAME_SIZE` 传入，或直接运行 `meshcall-router`。

### 机器就绪消息（`router.ready`）

完成监听后，`meshcall-router` 向 `stdout` 输出单行 JSON（所有诊断日志输出至 `stderr`）：

- **必含字段**：`kind`（`"router.ready"`）、`protocol`（`"meshcall/1"`）、`pid`。
- **传输字段**（互斥）：`host` 与 `port`（TCP）、`unix_path`（Unix 套接字）或 `pipe`（Windows 命名管道）。
- **可选字段**：`metrics`（启用 `--metrics-listen` 后的实际绑定地址）、`node` 与 `cluster_address`（启用集群模式时）。
- `router.ready` 不输出 `url` 字段；各语言 `LocalRouter` 包装器会根据 `host`、`port`、`unix_path` 或 `pipe` 自行拼装 `url`（`ws://`、`unix://`、`pipe://`）与 `http_url`。

容器化部署与发布二进制说明见 [Go Router 构建与部署指南](../../meshcall-router/README.zh-CN.md)。
<!-- /mc:block -->

<!-- mc:block id="router.registration-routing" -->
## 服务注册与调用路由

### 连接握手与角色帧校验

1. **升级阶段认证**：启用鉴权后，Router 在 WebSocket HTTP Upgrade 阶段先校验 `Authorization` 头（未携带时视为 `anonymous`；携带无效凭据返回 HTTP `401`）。
2. **共享 `5s` 握手超时**：单一 `5s` 截止时间同时覆盖读取 `hello`（含可选的 `hello.authorization`）以及 `role: "server"` 的 `server.register` 读取与注册完成。
3. **`hello` / `hello.ack`**：对端声明 `protocol: "meshcall/1"`、`role`（`"client"` 或 `"server"`）、非空 `peer_id`、可选 `capabilities`（如 `["tunnels"]`），服务端还必须提供 `instance_id`。身份无权使用该角色时连接以 `1008` 关闭。Router 回复 `hello.ack` 并附带 16 字节随机十六进制 `connection_id`。
4. **角色帧白名单**：握手完成后，客户端允许发送 `call.open`、`call.cancel`、`stream.item`/`stream.end`（`direction: "client"`）、`stream.window`（`direction: "server"`）、`ping` 与 `pong`。服务端允许发送 `server.drain`、`call.result`、`call.error`、`stream.item`/`stream.end`（`direction: "server"`）、`stream.window`（`direction: "client"`）、`ping` 与 `pong`，外加唯一例外：向 `meshcall.router.v1.Endpoints/list` 发送 `call.open`。任何越界帧都会导致连接以 `1008` 关闭。
5. **畸形帧处理**：握手后若 `client` 帧解码失败但仍带有非空 `call_id` 与 `kind`，Router 回复不可重试的 `call.error`（`protocol_error`）并保持连接不断开；其余任何解码错误均直接断开连接。

### 服务实例注册（`server.register`）

`server` 对端必须发送 `instance_id` 与 `hello.instance_id` 完全一致的 `server.register`，声明 `services`、`methods`（`unary`、`server_stream`、`client_stream`、`duplex`）、`balance` 策略、`targeted` 标志、可选的跨语言可移植契约 `contract` 以及 `max_inflight`（`0` 表示不限）。

- **校验与兼容性**：Router 拒绝非法或重复服务名、保留前缀 `meshcall.router.`、无权限注册的服务、违反 `instance_ids` 绑定的注册、非法 sticky 键，以及同名服务下的冲突注册（`targeted` 标志不同，或同名方法的 `stream` 调用形态 / `balance` 策略不同）。注册时不比对负载 JSON Schema，负载校验由服务实例与对应客户端运行时执行。
- **方法超集滚动升级**：同一服务的不同实例允许注册彼此的*方法超集*。服务池的方法集是所有在线实例注册方法的并集（实例离开时重建），调用仅在注册了该方法的实例子集上负载均衡。因此滚动发布可先上线包含新方法的新实例，旧实例继续无中断服务既有方法。
- **保留最宽契约**：Router 在服务池中保留方法数最多（`len(methods)` 最大）的注册契约，且 `meshcall.router.v1.Registry` 按方法列出提供该方法的 `instances`（若仅为子集，`meshcall router inspect` 会标注 `on: ...`）。

### 路由固定与四张内存表

1. **原样转发**：收到 `call.open` 并通过 ACL 校验、剥离保留的 `meshcall-tunnel-*` / `meshcall-token-*` 元数据（按需注入 Router 自有身份元数据）后，Router 逐字节转发帧，未知扩展字段与调用方 `metadata` 无损抵达服务实例。
2. **路由固定（Route Pinning）**：Router 在 `call_id` 下记录 `(client, instance)` 映射。该调用后续全部 `stream.item`、`stream.window`、`stream.end`、`call.cancel`、`call.result` 与 `call.error` 严格沿固定路由转发，活跃调用或流绝不在中途切换实例。
3. **路由销毁**：收到终止帧 `call.result` 或 `call.error` 后，Router 移除路由并将目标实例的 `inflight` 精确减 1。客户端发送 `call.cancel` 时，Router 立即转发取消帧并删除路由，此后实例发来的滞后帧直接丢弃。

Router 在内存中维护四张核心表：

| 内存表 | 键 | 内容 |
| --- | --- | --- |
| **对端连接表**（`peers`） | `*peer` | 所有已连接的 WebSocket 客户端、服务端，以及在途 HTTP 虚拟客户端。 |
| **实例表**（`instances`） | `instance_id` | 本机服务端对端以及集群中其他节点的远端目录占位项（`home != nil`）。 |
| **服务池表**（`services`） | `service` | 非排空实例列表（按 `instance_id` 排序）、方法并集、`targeted` 标志、最宽契约、按方法维护的轮询游标。 |
| **活跃路由表**（`routes`） | `call_id` | 固定的客户端/实例（或节点链路）、流控信用、截止时间堆索引、去重项（另含集群环回转发用的 `forwarded` 映射）。 |

单机模式下这四张表全部仅驻留内存；在[集群模式](#router-集群高可用)下，节点成员、实例目录、临时范围令牌、隧道与隧道固定标记通过 etcd 同步，而连接、活跃路由、信用额度、熔断器与轮询游标仍保持节点本地。

### 重复 `instance_id` 主动探活接管

当服务实例因静默断网（如系统休眠或 NAT 重置）重连时，其旧的半开 TCP 连接可能仍滞留在本机注册表中。

- **触发条件**：若新连接的服务端携带的 `instance_id` 已被本机一个**非排空**连接占用，且双方经认证属于**同一主体**（相同的 owner 与 `token_principal`；无鉴权的开发模式不会触发），Router 会在拒绝注册前先向旧连接主动探活。
- **主动 `ping` 探测（`2s`）**：Router 向旧连接发送 `nonce` 为 `probe-<16-hex>` 的协议级 `ping`，并等待最多 `2s` 接收匹配的 `pong`（同一旧连接上的并发探测会复用在途探测）。
- **超时驱逐**：若旧连接在 `2s` 内未响应（或其上下文已关闭），Router 立即驱逐旧连接——将其移出 `instances` 与服务池、标记其隧道离线、取消旧套接字，并在集群模式下同步删除其在 etcd 中的目录项——使新连接无需等待 `--idle-timeout`（`45s`）即可立刻接管。
- **存活或他处占用时的拒绝**：若旧连接回复了 `pong`，新注册以 `1008`（`duplicate instance_id`）关闭。若 `instance_id` 正在本机排空或被另一集群节点持有，Router 以可重试的 `4503`（`instance_id_held`）关闭，供实例退避重试。
<!-- /mc:block -->

<!-- mc:block id="router.balancing-targeting" -->
## 负载均衡与定向调用

### 负载均衡策略

无目标调用会先对注册了目标方法的实例执行资格过滤：节点链路可达（集群模式） → 非上次丢失调用待避开的实例（除非仅剩该实例） → 未达 `max_inflight` → 熔断器允许放行（`closed`，或无在途探测的 `half_open`）。若无可用候选：有满载实例返回 `resource_exhausted`（`overloaded`），否则有熔断实例返回 `unavailable`（`circuit_open`），否则返回 `unavailable`（`no_instances`）。

| 策略（`balance.kind`） | 选路规则 | 失败与边界行为 |
| --- | --- | --- |
| `round_robin` | 按 `(service, method)` 维护游标，在按 `instance_id` 排序的候选列表中轮询。 | 默认策略。 |
| `least_inflight` | 选择当前 `inflight` 最少的候选；相同时取字典序最小的 `instance_id`。 | `inflight` 按实例跨所有注册服务统一统计。 |
| `random` | 从合格候选中等概率随机选择一个。 | — |
| `sticky` | 提取声明的 `request.<field>` 字段，编码为规范化 JSON，通过最高随机权重哈希（Rendezvous / HRW）选出胜者。 | 字段缺失或非合法 JSON 返回不可重试的 `invalid_argument`。 |
| `disabled` | 要求全集群恰好只有 1 个合格候选实例。 | 候选数 `> 1` 时返回可重试的 `unavailable`（`balance_disabled`），支持滚动切换期间的重试交接。 |

**`sticky` 规范化 JSON 与 HRW 算法**：
- 粘性键路径必须以 `request.` 开头且不能以 `.` 结尾。
- 提取值按紧凑规范化 JSON 序列化：对象键按字典序排序；字符串对控制字符及非 ASCII 字符做 ASCII 转义（`\uXXXX` / UTF-16 代理对）；整数保留完整精度（`-0` 规范为 `0`）；浮点数按定点数格式（整数值的浮点补 `.0`），在 `0 < |x| < 1e-4` 或 `|x| >= 1e16` 时使用科学计数法。
- Router 对每个候选计算 `score = uint64_be(sha256(instanceID + "\0" + canonicalKey)[:8])` 并取最高分。实例增删时仅迁移其新赢得或原持有的键。
- 流式调用仅在 `call.open` 时做一次选路，已打开的流绝不迁移。

**集群本地优先与全集群一致策略**：
- `round_robin`、`least_inflight` 与 `random` 优先选择本机合格实例（`home == nil`），仅当本机无合格实例（缺失、满载或熔断）时才跨节点溢出。
- `sticky` 与 `disabled` 始终在**全集群所有**合格实例上评估，确保粘性哈希在任意边缘节点结果一致，且 `disabled` 严格校验全集群单实例约束。

### 定向调用与 `targeted: true`

任何携带 `instance_id` 的 `call.open` 都会跳过负载均衡与实例级熔断器（调用方已显式点名），Router 仅检查实例注册、方法存在性、排空状态、节点链路可达性与 `max_inflight`：

| 条件 | 错误 `code` | `details.reason` | `retryable` |
| --- | --- | --- | --- |
| 实例未注册该 `service`（且不在离线宽限期内） | `unavailable` | `instance_unknown` | `false` |
| 实例随其集群节点丢失（在 `--cluster-offline-grace` 内）或节点链路断开 | `unavailable` | `instance_offline` | `true` |
| 实例未提供该 `method` | `method_not_found` | — | `false` |
| 实例已发送 `server.drain` | `unavailable` | `instance_draining` | `true` |
| 实例已达 `max_inflight` 上限 | `resource_exhausted` | `overloaded` | `true` |

各实例持有独立状态的服务应声明 `targeted: true`（Python `@service(..., targeted=True)`、TypeScript `@service(name, { targeted: true })`、Go `WithTargeted(true)`）：
- 该服务的所有实例在 `targeted` 标志上必须保持一致。
- 未带 `instance_id` 的 `call.open` 在路由前即以不可重试的 `invalid_argument`（`instance_required`）拒绝。
- 全部 5 个代码生成目标（`python`、`typescript`、`go`、`swift`、`kotlin`）的生成客户端均在构造期绑定 `instance`（如 `ActorClient(mesh, "a")`、`new ActorClient(mesh, "a")`、`NewClient(mesh, "a")`、`ActorClient(mesh: mesh, instance: "a")`），编译期杜绝漏传或单次调用误改目标。
- `meshcall router inspect` 会标注 `[targeted]`，`meshcall call ... --instance ID` 可直接点名调用。
<!-- /mc:block -->

<!-- mc:block id="router.resilience-limits" -->
## 容错机制、上限与故障边界

### 实例优雅排空（`server.drain`）

服务实例准备停止时发送 `server.drain`（幂等）。Router 立即将其从所有服务池移除（集群模式下在 etcd 中更新 `draining: true`）并回复 `server.drain.ack`。`instance_id` 在连接关闭前保持占用，以便已路由的在途调用自然结束。Python `await mesh.drain()`、TypeScript `await mesh.drain()` 与 Go `mesh.Drain(ctx)`（以及 `run` / `serve` / `startServing` 退出时）会自动执行该流程。

### Router 优雅关闭

收到 `SIGTERM` 或 `SIGINT` 后，Router 进入排空模式（完整规范见[协议规范：Router 停机](protocol.md#router-优雅停机)）：
- `/readyz` 立即返回 HTTP `503`（`{"status":"stopping"}`）。
- 新的 WebSocket 升级返回 HTTP `503` 及 `Retry-After: 1`；新的 `call.open` 返回可重试的 `unavailable`（`router_draining`）。
- 空闲连接立即以 `1001` 关闭；仍有在途调用的连接在最后一个调用结束并冲刷完发送队列后以 `1001` 关闭。
- 超过 `--shutdown-timeout`（默认 `10s`；`0` 表示立即结束在途调用）或收到第二个 `SIGTERM`/`SIGINT` 后，剩余在途调用以可重试的 `unavailable`（`router_shutdown`）结束，实例收到 `call.cancel`（`reason: "router_shutdown"`）；随后预留 `2s` 冲刷宽限期再强制关闭套接字。
- `--shutdown-on-stdin-close`（供 Python、TypeScript 与 Go 的 `LocalRouter` 启动器使用）在 stdin 关闭时直接执行 `Close()`，立即以 `router_shutdown` 结束在途调用。嵌入 Router 的 Go 程序可调用 `r.Shutdown()` 排空，或调用 `r.Close()` 立即停止。

### 并发上限与实例级熔断器

- **`max_inflight`**：由实例在 `server.register` 中声明（`0` 表示不限）。Router 自动绕开满载实例；当所有合格实例均满载时返回可重试的 `resource_exhausted`（`overloaded`）。
- **熔断器**：在内存中按实例独立维护。当 Router 截止时间在该实例上触发、实例违反流控，或实例返回 `internal` / `unavailable` 错误时记为一次失败（`invalid_argument` 等应用错误不计入）。连续失败达到 `--breaker-threshold`（默认 `5`，最小 `1`）后，熔断器进入 `open` 状态并持续 `--breaker-cooldown`（默认 `10s`），随后转为 `half_open` 每次仅放行 1 个探测调用：成功则清零并关闭熔断器，失败则重新熔断。状态可在 `Snapshot()`、Registry 与 Prometheus 中查看。

### 一元调用幂等去重（5 元组）

携带 `idempotency_key`（`<= 128` 字节）的非加密封装 `unary` 调用按 **5 元组** 去重：

`(service, method, idempotency_key, instance_id, scope)`

- 无目标调用的 `instance_id` 为 `""`（因此定向重复请求仅在同一实例上匹配）。
- `scope` 用于隔离调用方身份：隧道连接为 `"t:" + tunnel_id`，带 `principal` 的临时范围令牌为 `"p:" + token_principal`，其余为 `""`。
- **在途合并与重放**：并发重复请求会加入正在执行的调用（每个等待方均计入 `--max-calls-per-connection`），并收到相同的终止帧（改写为各自的 `call_id`）。取消等待方仅移除该等待方，不取消主调用。已落定的终止帧（`call.result` 与应用级 `call.error`）在 FIFO 缓存中保留 **`60s`**，上限 **`4096`** 条（绝不淘汰在途项；Router 重启后缓存丢失是安全的）。
- **传输失败 vs. 落定的 `call.error`**：瞬时路由/节点失败（`dedupTransportFailure`）会令在途等待方失败，但**不写入重放缓存**。其中原因为 `instance_lost`、`node_lost`、`instance_offline`、`instance_draining` 或 `overloaded` 时会留下 `60s` 墓碑记录 `lastInstance`，下次重试优先避开该实例；原因为 `deadline_exceeded`、`flow_control_violation`、`router_draining`、`router_shutdown` 或 `cancelled` 时清除而不避开特定实例。
- **排除项**：`duplex` 调用携带 `idempotency_key` 返回不可重试的 `invalid_argument`（`idempotency_key_on_duplex`）。E2E 加密封装调用永不去重。

### 三层截止时间、空闲超时与心跳探活

- **截止时间**（详见[协议规范：超时](protocol.md#超时控制)）：Router 使用单一最小堆（`deadlineHeap`）管理所有携带 `timeout_ms` 的路由调用，在 `timeout_ms + --deadline-grace`（默认 `500ms`；集群入口跳额外加 `+1s` 或 `+2s` 裕量）触发兜底。到期时向客户端返回 `deadline_exceeded`（`details.source = "router"`），向实例发送 `call.cancel`（`reason: "deadline_exceeded"`），计入实例熔断失败并释放路由。Router 不执行 `idle_timeout_ms`。
- **空闲超时与心跳**：Router 对对端发来的 `ping` 回复 `pong`，并关闭超过 `--idle-timeout`（默认 `45s`，最小 `1s`；SDK 默认每 `15s` 发一次 `ping`）无任何帧到达的客户端或服务端连接。此外，Router 会在两种场景下**主动发送 `ping`**：同主体重复 `instance_id` 探活（`probe-<16-hex>`，`2s` 超时）以及集群节点间链路（`5s` 间隔、`15s` 空闲超时）。

### 发送队列（Outbox）、流控执行与硬性上限

每个对端连接（及集群链路）拥有按字节计界的发送队列，按调用保持 FIFO 并在调用间公平轮转：
- 每个入队帧按 `len(encoded_bytes) + 512` 字节计费（防止海量极小帧淹没内存，同时空队列始终允许塞入一帧最大帧）。
- 位于某调用队头的优先控制帧（`call.cancel`、`stream.window`、`ping`、`pong`）优先于数据帧调度，但绝不越过该调用尚未发出的 `call.open`。
- 单帧 WebSocket 写超时为 `10s`。若对端停止读取导致队列超出 `--outbox-size`，Router 主动断开该对端并递增 `meshcall_router_outbox_drops_total`。
- **流控执行**：Router 为每条路由追踪 `clientCredit` 与 `serverCredit`。当剩余信用为 `0` 时发送的 `stream.item` 会被直接丢弃，该调用以不可重试的 `protocol_error`（`flow_control_violation`）结束，实例收到 `call.cancel`，双方连接保持不断开（若由实例违规，则记录一次实例熔断失败）。

| 上限 / 常量 | 默认值 / 取值 | 超限行为 |
| --- | --- | --- |
| `--max-frame-size` | `64 MiB`（上限 `64 MiB`，下限 `1 B`） | 断开连接 / HTTP `400`（`http_body`） |
| `--outbox-size` | `256 MiB`（`>= max-frame-size`，每帧 `+512 B` 开销） | 断开慢对端；`meshcall_router_outbox_drops_total++` |
| `--max-calls-per-connection` | `1000`（`0` 不限；含去重等待方） | 可重试 `resource_exhausted`（`overloaded`），连接不断开 |
| `--max-routes` | `65536`（`>= 1`） | 可重试 `resource_exhausted`（`overloaded`） |
| `--max-tunnels` | `65536`（`>= 1`，活跃隧道 + 待决要约） | 可重试 `resource_exhausted`（`overloaded`） |
| 去重缓存容量 / TTL | `4096` 条 / `60s` | FIFO 淘汰最早的已落定条目 |
| WebSocket 单帧写超时 | `10s` | 断开对端连接 |

客户端断开时，Router 取消其全部在途服务调用（`reason: "client_disconnected"`）；服务实例断开时，其全部在途客户端调用以可重试的 `unavailable`（`instance_lost`）失败。重启 Router 会丢弃全部在途路由，不提供自动调用重放或流恢复；单机模式下注册信息、临时范围令牌与隧道也会随之丢失，而集群模式下的令牌与隧道持久化在 etcd 中。
<!-- /mc:block -->

<!-- mc:block id="router.cluster-ha" -->
## Router 集群高可用

多个 TCP `meshcall-router` 节点可通过共享 **etcd**（`--cluster-etcd`）组成高可用集群。每个边缘节点共享全集群实例目录、临时范围令牌与隧道状态，并通过持久、双向认证的节点间 WebSocket 链路转发跨节点调用。本机 Router（`--unix-socket`、`--pipe` 或 `LocalRouter`）始终单机运行，不可加入集群。

### etcd 键空间与租约语义

所有键均位于 `/meshcall/<cluster>/` 下（`<cluster>` 来自 `--cluster-name`，默认 `meshcall`；`NodeID` 默认随机 `node-<12-hex>`，最长 `128` 字节且不可含 `/`）：

| 键路径模式 | 租约属性 | 用途与边界 |
| --- | --- | --- |
| `/meshcall/<cluster>/nodes/<nodeID>` | **绑定租约**（`--cluster-lease-ttl`，默认 `10s`，每 `LeaseTTL/3` 续期） | 节点成员记录：`address`、`public_urls`、`started`。若 `NodeID` 已被存活节点占用，启动直接失败。 |
| `/meshcall/<cluster>/instances/<instanceID>` | **绑定租约**（同一节点租约） | 实例目录：`node`、`owner`、`peer_id`、`services`（含契约）、`max_inflight`、`capabilities`、`draining`。单实例 JSON 序列化硬上限 `1 MiB`（低于 etcd 默认 `1.5 MiB` 请求限制）。 |
| `/meshcall/<cluster>/tokens/<tokenID>` | **无租约（持久化）** | 共享临时范围令牌（SHA-256 摘要、签发方、身份主体、ACL、过期时间、`revoked`）。单个边缘节点重启不丢失。 |
| `/meshcall/<cluster>/revocations/<sha256>` | **无租约（持久化）** | 按需 JWT 主体吊销条目（`issuer`、`principal`、`not_before_unix_s`、`expires_at_unix_ms`），全集群边缘同步并在过期满 `LeaseTTL` 后由 Leader GC 清理。 |
| `/meshcall/<cluster>/tunnels/<tunnelID>` | **无租约（持久化）** | 共享隧道（摘要、所有者、目标 `instance_id`、身份主体、scopes、过期时间、`max_connections`、`e2e_key`、`host_user`、`host_node`、`host_peer_id`、`online`、`closed_reason`）。跨边缘重启与宿主切换不丢失。 |
| `/meshcall/<cluster>/pins/tunnels/<tunnelID>/<nodeID>` | **绑定租约**（同一节点租约） | 隧道固定标记：节点在隧道临近过期（`<= 2 * LeaseTTL`）或已过期但仍有活跃连接时写入，保护该隧道不被 Leader GC 删除。 |

存储操作超时 `3s`；异步写入缓存在 `4096` 长度的队列中并在每次租约续期时自动修复（reconcile）；Watch 断线重连退避范围为 `100ms` 至 `2s`。

### 节点间链路（`/cluster/v1/link`）

集群边缘节点之间通过 `--cluster-listen` 维护全互联拓扑（每对节点 1 条 WebSocket 连接；若其他节点需拨号不同地址则设 `--cluster-advertise`，当 `--cluster-listen` 为 `0.0.0.0` 等未指定 IP 时必须显式设置 `--cluster-advertise`）：
- **确定性拨号方**：**字典序较小的 `NodeID`** 主动拨号 `ws(s)://<addr>/cluster/v1/link`（重连退避 `50ms` 至 `2s`）。
- **4 帧 HMAC-SHA256 双向挑战握手（`5s` 超时）**：
  1. 拨号方发送 `node.hello`（`protocol`、`cluster`、`node_id`、16 字节随机十六进制 `nonce`）。
  2. 接收方回复 `node.hello.ack`（`node_id`、`nonce`、接收方 `proof`）。
  3. 拨号方校验接收方 `proof` 并发送 `node.auth`（拨号方 `proof`）。
  4. 接收方校验拨号方 `proof` 并回复 `node.ready`。
  - 每侧 `proof` 均使用 `--cluster-key-file` 或 `MESHCALL_ROUTER_CLUSTER_KEY`（至少 `16` 字节）计算 `HMAC-SHA256(key, "meshcall-node-link\0" + role + "\0" + cluster + "\0" + dialer + "\0" + acceptor + "\0" + dialerNonce + "\0" + acceptorNonce + "\0")`，彻底杜绝重放与反射攻击。
- **可选双向 TLS（mTLS）**：配置 `--cluster-tls-cert` 与 `--cluster-tls-key`（TLS 1.2+）启用链路加密，再叠加 `--cluster-tls-ca` 强制校验对端客户端证书。
- **保活与帧裕量**：链路每 `5s` 发一次 `ping`，`15s` 空闲超时关闭；单帧读写上限为 `MaxFrameSize + 64 KiB`（`linkFrameSlack`），为附加的 `cluster_scope` / `cluster_target` 留足空间。链路中断会使途经该链路的在途调用以可重试的 `unavailable`（`node_lost`）失败，并向宿主节点侧实例发送 `call.cancel`（`reason: "node_lost"`）。

### 跨节点路由、去重归属转发与截止时间裕量

| 调用类别 | 转发路径 | 截止时间兜底裕量 |
| --- | --- | --- |
| **定向调用 / `TunnelHost` 调用** | 入口节点写入 `cluster_scope` 并转发至实例宿主节点，由宿主节点在本地完成去重与路由。 | 入口节点 `+1s` |
| **无目标调用（非去重）** | 入口节点选定远端实例后写入 `cluster_target = instance_id`（保持 `instance_id` 为空），转发至宿主节点。 | 入口节点 `+1s` |
| **无目标带幂等键一元调用** | 入口节点在自身与已连接节点上用 HRW `sha256(nodeID + "\0" + dedupKey)[:8]` 选出去重归属节点并携带 `cluster_scope` 转发。归属节点执行去重并负载均衡；若选中的实例恰好位于原入口节点（`I -> O -> I` 环回），归属节点将出站 `call_id` 改写为 `meshcall-hop-<24-hex>`（登记于 `forwarded` 表）以避免共享链路上的 `call_id` 冲突。 | 入口节点 `+2s`；归属节点再转发至远端宿主节点时 `+1s` |

### 隔离驱逐（Fencing）、离线宽限期与存储中断宽限期

- **隔离驱逐（`4503` `instance_id_held`）**：当节点丢失租约或 Watch 发现另一节点抢占了某 `instance_id` 时，旧节点立即以可重试的 `4503`（`instance_id_held`）关闭本地旧连接。同理，若实例在旧节点租约过期前重连到新边缘，新边缘 `Store.Create` 失败后会以可重试的 `4503`（`instance_id_held`）关闭，让 SDK 退避重试而非永久放弃。
- **离线宽限期（`--cluster-offline-grace`，默认 `60s`）**：当远端节点退出或租约过期后，其余边缘节点在 `--cluster-offline-grace` 期间为其原实例保留墓碑，对定向调用返回可重试的 `unavailable`（`instance_offline`）而非不可重试的 `instance_unknown`。
- **存储中断宽限期（`--cluster-store-grace`，默认 `5m`）**：
  - etcd 不可达期间，所有写存储操作（新实例注册、`issue_token`/`renew_token`/`revoke_token`、`TunnelService/open`/`revoke`）返回可重试的 `4503` / `unavailable`（`cluster_store_unavailable`）。
  - 已建立连接、在途调用以及静态 Basic / API Key 鉴权不受影响。
  - 已缓存的临时范围令牌与隧道在 `--cluster-store-grace` 内仍允许新连接接入；宽限期满后，新的令牌/隧道握手返回 HTTP `503`（`cluster_store_unavailable`，经 `hello` 则关闭 `4503`），避免存储长期失联时静默绕过吊销。
  - `/readyz` 继续返回 HTTP `200` 并附带 `{"status":"ready","cluster_store":"unavailable"}`，避免负载均衡器在 etcd 抖动时同时摘除所有边缘节点；该状态会同步暴露在 `meshcall_router_cluster_store_up`（`0`）与 `meshcall router inspect` 中。

### 隧道固定标记、确定性 Leader GC、CAS 与 Watch 滞后兜底

- **隧道固定标记与 Leader GC**：当前存活节点中**字典序最小 `NodeID`** 担任确定性 GC Leader，每次租约续期时在独立 GC 协程上触发清理，避免阻塞租约续期（`KeepAlive`）与路由转发锁（`r.mu`）。每批最多清理 `1024` 条令牌与 `1024` 条隧道（最多 `16` 个并发删除请求），当存在过期令牌积压时自动连续排空下一批。已过期且超过 `gcGrace = LeaseTTL` 的令牌（`connections == 0`）或隧道（`connections == 0` 且 `pins/tunnels/<tid>/` 下无任何节点固定标记）会从 etcd 删除。
- **平滑 `expiredGC`**：若 Leader GC 删除某过期令牌或隧道时，其他节点上仍有活跃连接，该节点不会踢掉活跃对端，而是标记 `expiredGC = true`，待最后一条连接关闭后在本地自动清理。
- **隧道 CAS 更新**：宿主断线将隧道标为 `online = false` 时，使用 `CompareAndPut` 校验上次序列化的存储值（`rawEntry`），防止旧节点覆盖实例已在另一边缘重连后的新宿主记录。
- **Watch 滞后单次直查兜底**：若转发的隧道调用在 Watch 推送到达前先抵达宿主边缘，宿主边缘会执行一次直接的 `Store.Get` 补查，确认不存在后才返回 `instance_offline`。
- **边缘发现**：边缘节点通过 `meshcall.router.v1.Endpoints/list` 广播 `--cluster-public-url`；Go、Python、TypeScript（Node 及 `WebMeshCallServer`）、Swift 与 JVM 运行时会自动刷新边缘列表并在断线重连时自动故障转移。
<!-- /mc:block -->

<!-- mc:block id="router.auth-acl" -->
## 账号、API Key 与 ACL 权限配置

通过 `--auth-file PATH`（`MESHCALL_ROUTER_AUTH_FILE`）或内联 JSON 环境变量 `MESHCALL_ROUTER_AUTH` 启用鉴权（二者互斥，同时设置会导致启动失败）。均未配置时进入开发模式（无需鉴权；关闭 `AuthService`；任何人均可开启隧道）。鉴权配置仅在启动时加载一次，修改后需重启 Router。

### JSON Schema 与校验规则

JSON 解码启用 `DisallowUnknownFields` 并拒绝尾随多余内容。**只要满足 `len(users) + len(api_keys) + len(jwt_issuers) > 0` 即为合法配置**——仅包含 `api_keys` 或仅包含 `jwt_issuers`（不含 `users`）的文件完全合法（Router 会自动生成内部占位哈希以保持 Basic 拒绝的恒定耗时）。

```json
{
  "users": [
    {
      "username": "app",
      "password_hash": "pbkdf2-sha256$600000$<32-hex-salt>$<64-hex-key>",
      "roles": ["client"],
      "call": [
        "chat.v1.ChatService/send",
        "chat.v1.ChatService/history",
        "meshcall.router.v1.AuthService/*",
        "meshcall.router.v1.Registry/*"
      ]
    },
    {
      "username": "box-a",
      "password_hash": "pbkdf2-sha256$600000$<32-hex-salt>$<64-hex-key>",
      "roles": ["server"],
      "register": ["dev.v1.Workspace"],
      "instance_ids": ["box-a"]
    },
    {
      "username": "anonymous",
      "roles": ["client"],
      "call": ["status.v1.Health/*"]
    }
  ],
  "api_keys": [
    {
      "id": "ci-bot",
      "key_hash": "<64-hex-sha256-digest>",
      "roles": ["client"],
      "call": ["build.v1.Jobs/*"]
    }
  ],
  "jwt_issuers": [
    {
      "issuer": "aa-control",
      "audience": "meshcall",
      "max_ttl_seconds": 3600,
      "roles": ["client", "server"],
      "register": ["*"],
      "call": ["*"],
      "keys": [
        {
          "kid": "k1",
          "public_key": "<32-byte-ed25519-pubkey-base64url-or-pem>"
        }
      ]
    }
  ]
}
```

| 字段 | 约束与语义 |
| --- | --- |
| `users[].username` | 非空且唯一，不能包含 `:`、`\r` 或 `\n`。 |
| `users[].password_hash` | 由 `meshcall-router hash-password` 生成：`pbkdf2-sha256$600000$<32-hex-salt>$<64-hex-key>`（PBKDF2-HMAC-SHA256、`600,000` 次迭代、16 字节随机盐；密码长度 `1..1024` UTF-8 字节）。 |
| `api_keys[].id` | 非空且唯一，不能包含 `_`、`:`、空格、`\r` 或 `\n`。身份名称记为 `api-key:<id>`。 |
| `api_keys[].key_hash` | 由 `meshcall-router new-api-key ID` 生成的 `mk_<id>_<64-hex>` 密钥的 64 位十六进制 SHA-256 摘要。单次恒定时间哈希比对；不可签发临时范围令牌（若 `call` 允许则可开启隧道）。 |
| `jwt_issuers[].issuer` | 非空且唯一，不能包含 `:`、`\r` 或 `\n`。验签通过的 JWT 身份记为 `jwt:<issuer>`，`sub` 映射为 `principal`（`<= 512` B）。 |
| `jwt_issuers[].audience` | 可选；非空时要求 JWT `aud`（字符串或字符串数组）包含该值。 |
| `jwt_issuers[].max_ttl_seconds` | 可选（`>= 1`，默认 `3600`）；JWT 须满足 `exp - iat <= min(max_ttl_seconds, --token-max-ttl)`。 |
| `jwt_issuers[].keys[]` | 至少包含 1 把 Ed25519 公钥 `{kid, public_key}`（同签发方内 `kid` 唯一；`public_key` 支持 32 字节原始 base64url、标准 base64 或 PKIX PEM `PUBLIC KEY`）。仅允许 `alg: "EdDSA"`；无状态 JWT 不占用 `--max-tokens` 槽位，内置 4096 条 / `30s` 验签缓存并实时复核过期与吊销状态。 |
| `roles` | 非空数组，元素仅允许 `"client"`、`"server"` 或两者。 |
| `register` | 精确服务名或 `"*"`（不允许局部通配符或 `/`）。省略不授予任何权限，与 `call` 完全独立。 |
| `call` | `"service/method"`、`"service/*"` 或 `"*"`。省略不授予任何权限，与 `register` 完全独立。 |
| `instance_ids` | `users`、`api_keys` 与 `jwt_issuers` 均可选。一旦填写**必须非空**，元素为精确非空 ID（不含 `*`、`\r`、`\n`）；省略则不限制。以未授权 ID 注册将以 `1008` 关闭。请务必为隧道目标实例绑定此项，防止离线冒充。 |
| 保留用户 `anonymous` | `users` 中的可选条目（`username: "anonymous"`）：必须省略 `password_hash`、省略 `register`、`roles` 只能是 `["client"]`，且不可签发令牌或隧道（违反任意项均启动失败）。未配置该条目时，匿名调用方可建立连接但一切调用均返回 `permission_denied`。 |

使用内置子命令生成凭据：
- `meshcall-router hash-password`：从标准输入读取密码（去除末尾 `\r\n`，最长 `1024` UTF-8 字节），向 stdout 打印 `password_hash`。
- `meshcall-router new-api-key ID`：向 stdout 一次性打印 `mk_<id>_<64-hex>`，向 stderr 打印可直接粘贴进 `api_keys` 的 JSON 条目。
- `meshcall-router new-jwt-key [KID [ISSUER]]`：向 stdout 打印 32 字节 Ed25519 私钥种子（base64url），向 stderr 打印对应公钥与 `jwt_issuers` 示例 JSON。

### 认证通道、PBKDF2 限流与错误码

- **请求头 vs. `hello.authorization`**：账号使用 `Authorization: Basic ...`；API Key（`mk_`）、临时范围令牌（`mt_`）与隧道凭据（`mtun_` / `mtun_e2e.`）使用 `Authorization: Bearer ...`（绝不通过 URL 查询参数传递）。无法在 WebSocket 升级中设置请求头的对端（如使用 `meshcall/web` 的浏览器）应不带 `Authorization` 头建连，并在 `hello.authorization` 中发送相同的值。两处同时提供会以 `1008`（`credentials sent twice`）关闭。
- **连接时认证，调用时授权**：未携带凭据视为 `anonymous`；携带无效凭据在升级前直接返回 HTTP `401`（绝不降级为匿名）。经 `hello.authorization` 认证失败时以 `4000 + HTTP 状态码` 关闭：`4401`（凭据无效）、`4403`（权限不足）、`4429`（隧道达到 `max_connections`）、`4503`（认证繁忙或 `cluster_store_unavailable`）。角色或注册越权以 `1008` 关闭；无权限调用一律返回 `permission_denied`（HTTP `403`），无论目标是否存在。
- **PBKDF2 并发限流与 Basic 缓存**：同时最多执行 **`8`** 个 PBKDF2 密码校验（超出返回 HTTP `503` / `4503` `authentication busy`）。成功的 Basic 校验在内存中缓存 **`1m`**（以请求头 SHA-256 为键，上限 **`1024`** 条，满载清空；失败永不缓存）。高频 HTTP 调用方仍应优先使用 API Key 或临时范围令牌。
- **客户端重定向与保留元数据清理**：
  - Python 要求 `websockets 16.1+`，以确保跨源重定向时剥离 `Authorization` 头；Node 客户端默认不跟随重定向。
  - Router 在每个 `call.open` 上按大小写不敏感方式剥离调用方传入的 `meshcall-tunnel-*` 与 `meshcall-token-*` 元数据，随后再注入 Router 自有身份元数据。
- **连接数上限**：`--max-connections`（默认 `10000`，仅计 WebSocket 升级，在认证前拦截；超限返回 HTTP `503` + `Retry-After: 1`）与 `--max-anonymous-connections`（默认 `1000`，包含在 `--max-connections` 额度内；超限返回 HTTP `503` + `Retry-After: 1`）。
- 跨源浏览器 WebSocket 必须将其源加入 `--http-cors-origin`，该选项同时约束 HTTP 与 WebSocket 升级（详见[协议规范：连接握手与服务注册](protocol.md#连接握手与服务注册)）。
<!-- /mc:block -->

<!-- mc:block id="router.http-gateway" -->
## HTTP v1 网关

Router 主监听器在 `/v1/` 下提供 HTTP 入口以及免鉴权健康探针（完整线级映射见[协议规范：HTTP 调用](protocol.md#http-调用)）。每个 HTTP 请求都在 Router 内部作为短生命周期虚拟客户端运行，复用与 WebSocket 完全一致的 ACL、负载均衡、截止时间、熔断器、去重、定向与隧道规则；关闭 HTTP 请求即取消底层调用。

### 端点列表

| 方法与路径 | 行为与鉴权 |
| --- | --- |
| `POST /v1/call/{service}/{method}` | 调用 `unary`、`server_stream` 或 `client_stream`。`duplex` 返回 HTTP `405`（`method_not_found`，`duplex_over_http`）；非 `POST` 返回 HTTP `400`（`http_method`）并附带 `Allow: POST`。 |
| `GET /v1/services` | 代理至 `meshcall.router.v1.Registry/list`（按调用方 ACL 过滤）。 |
| `GET /v1/services/{service}` | 代理至 `meshcall.router.v1.Registry/describe`（不存在或无权访问均返回 `404` / `method_not_found`）。 |
| `GET /v1/openapi.json` | 实时生成可调用服务的 OpenAPI `3.1.0` 文档（需 `meshcall.router.v1.Registry/list` 权限）。自动将所有 `#/$defs/` 提升并改写至 `#/components/schemas/`（保证名称唯一），标注 `x-meshcall-stream` 与 `x-meshcall-annotations`，跳过 `duplex` 方法，启用鉴权时附带 `bearer`/`basic` `securitySchemes`。 |
| `GET /healthz` | 免鉴权存活探针：`200 {"status":"ok"}`（`Cache-Control: no-store`）。 |
| `GET /readyz` | 免鉴权就绪探针：`200 {"status":"ready"}`（集群模式下为 `{"status":"ready","cluster_store":"up"|"unavailable"}`）；排空停机时返回 `503 {"status":"stopping"}`。 |

### 流式传输（NDJSON）与背压

- **`server_stream`**：Router 设置 `Content-Type: application/x-ndjson` 与 `X-Accel-Buffering: no`，逐条刷新 `{"item":...}`，末尾输出 `{"end":{"trailers":...}}` 或 `{"error":...,"trailers":...}`（若在第一条之前出错，则直接按映射 HTTP 状态码返回普通 JSON 错误）。Router 初始授予 **`128`** 条信用，每写出 `64` 条补发 **`64`** 条，将 TCP 写背压直接传导给服务实例。
- **`client_stream`**：要求 `Content-Type: application/x-ndjson`（否则返回 HTTP `415` / `http_content_type`）。第 1 行为请求 payload JSON，后续非空行按服务实例授予的 `stream.window` 信用逐行读取（单行受 `--max-frame-size` 与 `--idle-timeout` 读超时约束）。
- 置于反向代理（如 nginx）之后时，务必关闭缓冲（`proxy_request_buffering off; proxy_buffering off;`）。

### 请求/响应头、CORS 与 HTTP 限制

| HTTP 头 | 方向 | 语义 |
| --- | --- | --- |
| `Authorization` | 请求 | 每次请求携带 `Basic ...` 或 `Bearer ...`；鉴权失败返回 JSON 错误信封。 |
| `MeshCall-Timeout-Ms` | 请求 | 正整数，调用截止时间（毫秒）。 |
| `MeshCall-Idle-Timeout-Ms` | 请求 | 正整数，流空闲超时（毫秒）。 |
| `Idempotency-Key` | 请求 | 一元调用幂等键（`<= 128` 字节）。 |
| `MeshCall-Instance` | 请求 | 显式指定的目标 `instance_id`。 |
| `MeshCall-Meta-<key>` | 请求 | 转为小写 `<key>` 放入调用 `metadata`。 |
| `MeshCall-Trailer-<key>` | 响应 | 在 `unary`、`client_stream` 及首条前错误响应上返回尾部元数据。 |

- **CORS（`--http-cors-origin`）**：可重复或逗号分隔，支持精确源匹配或 `*`。命中时返回 `Access-Control-Allow-Origin: <origin>`、`Vary: Origin` 与 `Access-Control-Expose-Headers: *`；处理 `OPTIONS` 预检（`GET, POST`、`Access-Control-Allow-Headers: Authorization, *`、`Access-Control-Max-Age: 600`；未命中返回 HTTP `403`）。同一白名单同时约束跨源 WebSocket 升级。
- **超时与上限**：
  - `--http-default-timeout`（默认 `30s`）**仅**作用于未传 `MeshCall-Timeout-Ms` 的 `unary` 与 `client_stream` 请求（不作用于 `server_stream`）；若配置了更小的 `--http-max-timeout`，会自动向下钳制到 `--http-max-timeout`。
  - `--http-max-timeout`（默认 `0` 表示不限）会拒绝请求更长 `MeshCall-Timeout-Ms` 的调用，返回 HTTP `400`（`invalid_argument` / `http_header`）。
  - `--http-max-inflight`（默认 `10000`）限制并发 HTTP 请求数，超出返回 HTTP `429` + `Retry-After: 1`（`resource_exhausted` / `overloaded`）。
  - HTTP 服务器硬上限：`ReadHeaderTimeout: 5s`、`MaxHeaderBytes: 16 KiB`、`IdleTimeout: 120s`，请求体不超过 `--max-frame-size`。

```bash
curl http://127.0.0.1:8765/v1/call/demo.v1.Counter/add -d '{"a": 1, "b": 2}'
curl -N http://127.0.0.1:8765/v1/call/demo.v1.Counter/count -d '{"n": 5}'
curl http://127.0.0.1:8765/v1/openapi.json
printf '{"offset":0}\n{"value":1}\n{"value":2}\n' | \
  curl http://127.0.0.1:8765/v1/call/demo.v1.Sum/sum -H 'Content-Type: application/x-ndjson' --data-binary @-
meshcall call demo.v1.Counter.add '{"a": 1, "b": 2}' --http
```
<!-- /mc:block -->

<!-- mc:block id="router.builtin-services" -->
## 内置 Router 服务

所有内置服务均位于保留命名空间 `meshcall.router.` 下，遵循标准的一元 `call.open` / `call.result` / `call.error` 协议。

### `meshcall.router.v1.Registry`

暴露当前已注册的服务、实例健康度与跨语言可移植契约（大型响应的排序、契约解析与 JSON 序列化均在释放 Router 转发锁后执行）：
- `list {}`：返回 `{services, cluster?}`，其中每个服务包含 `name`、`version`、`description`、`targeted`、`instances`（`id`、`inflight`、`max_inflight`、`breaker`、`draining`，集群模式下还带 `node`）及 `methods`（`name`、`stream`、`balance`、`description`、`annotations`、`deprecated`、`parameters`、`duplex_reason`、`instances`）。集群模式下 `cluster` 返回 `{node, store: "up"|"unavailable", nodes: [{id, connected}]}`（有意隐藏内部链路地址），远端实例的 `inflight`/`breaker` 反映当前边缘节点的转发视图。
- `describe {service}`：在同上信息外追加经 ACL 过滤的 `contract` JSON。
- `describe_instance {instance_id}`：O(1) 单实例查询，返回经调用方权限过滤的 `{id, inflight, max_inflight?, breaker, draining, node?, capabilities?, services: [{name, targeted, methods: [{name, stream, balance}]}]}`（排空中的实例仍可查询）。
- **ACL 与防枚举**：开发模式免鉴权可用；启用鉴权后需在 `call` 中配置 `meshcall.router.v1.Registry/*`（或具体方法），且仅返回调用方有权调用的方法（在隧道连接上仅展示目标实例及隧道 scope 内的方法）。查询无权访问或不存在的服务均返回 `method_not_found`；查询无权访问、隧道外或不存在的实例均返回不可重试的 `unavailable`（`instance_unknown`）。

### `meshcall.router.v1.AuthService`

仅在启用鉴权时可用（开发模式返回 `unauthenticated`）。只有 `users` 账号可以签发、续期、吊销或列出临时范围令牌（临时范围令牌、API Key、隧道与 `anonymous` 均不可操作）。

| 方法 | 请求参数 | 权限与行为 |
| --- | --- | --- |
| `whoami` | `{}` | 任何已认证客户端身份（无需单独配置 `call` ACL）。返回 `username`、`roles`、`register`、`call`、`expires_at_unix_ms`，以及可选的 `instance_ids`、`principal` 与 `tunnel`。 |
| `issue_token` | `ttl_seconds`、`scopes`、`principal?` | 具备对应 `call` ACL 的账号。返回 `token`（`mt_...`，仅返回一次）、`token_id`（`tok_<24-hex>`，可安全记日志）、`expires_at_unix_ms`、生效的 `scopes` 与 `principal?`。 |
| `renew_token` | `token_id`、`ttl_seconds` | 具备对应 `call` ACL 的账号；仅限本人签发的未过期令牌。不换密钥不断连即后移过期时间；未知/已吊销/已过期返回 `invalid_argument`（`token_expired`）。 |
| `revoke_token` | `token_id` | 具备对应 `call` ACL 的账号；仅限本人令牌。返回 `{revoked}`，立即以 `4401` `token_revoked` 关闭该令牌上的所有连接（包括已过期但仍持有连接的令牌）。 |
| `list_tokens` | `{}` | 具备对应 `call` ACL 的账号；列出本人所有活跃令牌（含已过期但仍有连接的令牌），从不返回密钥。 |
| `revoke_principal` | `principal`、`ttl_seconds?`、`issuer?` | 具备对应 `call` ACL 的账号。记录轻量 JWT 吊销条目（`not_before = now`、`expires = now + ttl_seconds`，默认取 `max(3600, 已配置最大 JWT TTL)` 并受 `--token-max-ttl` 限制；`issuer` 为空匹配全部签发方），立即以 `4401` `token_revoked` 断开匹配的在线 JWT 连接（`iat <= not_before`），返回 `{revoked, disconnected, expires_at_unix_ms}`。集群模式下经 etcd 全节点同步。 |

- **Scope 与权限边界**：`1..128` 个唯一且具体的业务服务名（拒绝通配符与 `meshcall.router.*`）。每项支持 `methods`（`["*"]` 或方法名）、可选 `register: true`（Python 为 `RouterScope(register_service=True)`）及可选 `instance_ids`（仅用于注册 scope；继承或收窄签发方的 `instance_ids`）。超出签发账号自身权限的请求返回 `permission_denied`。
- **身份主体与上限**：可选 `principal`（`<= 512` UTF-8 字节）会由 Router 自动以 `meshcall-token-principal` 注入每次 WebSocket 与 HTTP 调用。`ttl_seconds` 取值 `1` 至 `--token-max-ttl`（默认 `720h` / 30 天；SDK 默认 `900s`；超长返回 `invalid_argument`、`ttl_too_long` 及 `details.max_ttl_seconds`）。全节点/全集群最多同时存在 `--max-tokens` 个令牌（默认 `65536`，含已过期但仍持有连接的令牌；超限返回可重试的 `resource_exhausted` / `overloaded`）。
- **过期语义**：过期仅阻止**新**连接；过期前建立的连接保持在线，直至对端断开或令牌被吊销。
- **单机 vs. 集群持久化**：在**单机模式**下，临时范围令牌仅驻留进程内存，Router 重启即失效。在**集群模式**下，令牌以无租约键持久化于 etcd（`/meshcall/<cluster>/tokens/<tokenID>`），全集群边缘同步、单节点重启不丢失、`revoke_token` 全局广播、`renew_token` 通过 `PutIfExists` 防止已吊销令牌复活，并由 Leader GC 在过期满 `LeaseTTL` 且无活跃连接后回收（`expiredGC` 保障活跃连接不断开）。

```python
import os
from meshcall import Mesh, Router, RouterCredentials, RouterScope

credentials = RouterCredentials(username="app", password=os.environ["ROUTER_PASSWORD"])
async with Mesh(Router(uri), credentials=credentials) as issuer_mesh:
    issued = await issuer_mesh.auth.issue_token(
        scopes=[RouterScope(service="chat.v1.ChatService", methods=["send", "history"])],
        ttl_seconds=900,
    )
    async with Mesh(Router(uri), token=issued.token) as scoped_mesh:
        # 将 scoped_mesh 传入生成客户端：ChatServiceClient(scoped_mesh)
        pass
    await issuer_mesh.auth.revoke_token(issued.token_id)
```

```typescript
import { Mesh, Router } from "meshcall";

await using issuerMesh = await Mesh.connect(new Router(uri), {
  credentials: { username: "app", password: process.env.ROUTER_PASSWORD! },
});
const issued = await issuerMesh.auth.issueToken(
  [{ service: "chat.v1.ChatService", methods: ["send", "history"] }],
  900,
);
await using scopedMesh = await Mesh.connect(new Router(uri), { token: issued.token });
// 将 scopedMesh 传入生成客户端：new ChatServiceClient(scopedMesh)
await issuerMesh.auth.revokeToken(issued.token_id);
```

### `meshcall.router.v1.TunnelService` 与 `meshcall.router.v1.TunnelHost`

为单个服务实例签发隔离凭据（线级细节见[协议规范：隧道](protocol.md#隧道)与[协议规范：端到端加密](protocol.md#端到端加密)）。签发方须为 `users` 账号或 `api_keys`（开发模式下不限），其 `call` ACL 需同时覆盖 `TunnelService/*` 与拟委派的服务方法。

- **`open {instance_id, scopes, principal, ttl_seconds, max_connections?, e2e_key?, intersect_scopes?}`**：校验 `principal`（`1..512` B）、`ttl_seconds`（`1..86400`）、`scopes`（`1..128` 个服务；启用 `intersect_scopes: true` 时以 O(1) 与目标实例已注册的服务/方法取交集，同时仍对每项请求严格校验签发方 `call` 权限，交集为空时返回不可重试 `unavailable` / `no_matching_scopes`）及 `--max-tunnels` 上限（默认 `65536`）。Router 将最终生效的 `scopes` 通过 `meshcall.router.v1.TunnelHost/offer`（`10s` 超时）发往目标实例，实例须主动启用隧道接收（Python `accept_tunnels=True`、TypeScript `{ acceptTunnels: true }`、Go `meshcall.WithAcceptTunnels(decide)`）。同意后返回 `tunnel_id`（`tun_<24-hex>`）、`credential`（`mtun_...`，带 `e2e_key` 时为 `mtun_e2e....`）、生效 `scopes` 及隧道元数据。
- **`revoke {tunnel_id}`** 与 **`list {instance_id?, principal?}`**：仅操作本人签发的隧道（`list` 支持可选的 `instance_id`、`principal` 精确过滤；`{}` 返回全部）。`revoke` 立即以 `4401` `tunnel_revoked` 关闭该隧道的全部连接，并通过 `meshcall.router.v1.TunnelHost/closed` 通知宿主实例。
- **隧道视图与重连重提**：隧道客户端仅能看到目标实例在 scope 内的方法，调用时无需传 `instance_id`，越界调用返回 `permission_denied`（`tunnel_scope`），且每次调用均由 Router 注入 `meshcall-tunnel-id` 与 `meshcall-tunnel-principal`。宿主实例重连后，Router 仅在重连连接与原 `hostUser` 一致且仍具备 `"tunnels"` 能力时重新发送 `offer`（`resumed: true`），否则以 `instance_changed` 关闭隧道。
- **端到端加密（`e2e_key`）**：固定 32 字节 base64url X25519 公钥后，凭据前缀变为 `mtun_e2e.`，且 `offer` 携带 `credential_digest`（凭据 SHA-256）。Router 拒绝该隧道上所有未加密封装的调用（含所有 HTTP 调用，返回 `permission_denied` / `tunnel_e2e_required`），以明文响应自身 `AuthService`/`Registry`，将 `meshcall.router.v1.TunnelHost/handshake` 转发至宿主实例，且从不对加密封装调用去重。重提时若实例因 `e2e_key_mismatch` 拒绝，Router 以 `4401` `key_changed` 关闭隧道。客户端认证（`IK` / `IKpsk2` 配对）握手由 Router 透明中继，Router 无法绕过宿主实例放行未知客户端。
- **单机 vs. 集群持久化**：在**单机模式**下，隧道仅存于内存，Router 重启即丢失。在**集群模式**下，隧道以无租约键持久化于 etcd（`/meshcall/<cluster>/tunnels/<tunnelID>`），跨边缘重启与宿主跨节点重连均不丢失，临近/超过过期时由 `/meshcall/<cluster>/pins/tunnels/...` 租约固定标记保护活跃连接，吊销与关闭全局同步（关闭写入最多重试 3 次），最终由 Leader GC 在解除固定标记且过期满 `LeaseTTL` 后清理。

### `meshcall.router.v1.Endpoints`

- **`list {}`**：返回 `{endpoints: [{url, node?}], refresh_after_seconds, stale?}`。
- **双角色免 ACL**：无论 `client` 还是 `server` 连接均可直接调用，无需在 `call` ACL 中额外授权（这也是 `role: "server"` 唯一允许发送的 `call.open`）。
- **排序与刷新**：先列出本节点配置的 `--cluster-public-url`，随后将其余集群节点广播的地址按该连接的 HRW 得分 `sha256(nodeID + "\0" + peerID)[:8]` 确定性排序，将重连流量均匀分散至各边缘节点。存储不可达时 `stale` 为 `true`。`refresh_after_seconds` 默认 `60`（Go 嵌入配置 `Config.EndpointsRefresh`，钳制 `>= 1`）。
<!-- /mc:block -->

<!-- mc:block id="router.metrics" -->
## Prometheus 指标

通过 `--metrics-listen ADDR`（`MESHCALL_ROUTER_METRICS_LISTEN`，默认关闭）开启 Prometheus 指标暴露。指标在独立 TCP 地址的 `http://ADDR/metrics` 上提供（`text/plain; version=0.0.4; charset=utf-8`，`ReadHeaderTimeout: 5s`；其他路径返回 `404`），绝不挂在公开端口上——因为标签会暴露服务名、方法名与实例 ID。`router.ready` 通过 `metrics` 字段报告实际绑定地址。所有计数器与直方图均驻留内存，随进程重启清零。

| 指标 | 类型 | 标签 | 统计范围与行为细节 |
| --- | --- | --- | --- |
| `meshcall_router_calls_total` | counter | `service`、`method`、`code` | 本节点。调用结束（`ok` 或错误码）或在 `call.open` 被拒时递增。调用未注册服务/方法时使用空标签 `service=""`、`method=""`，防止调用方制造标签基数爆炸。 |
| `meshcall_router_call_duration_seconds` | histogram | `service`、`method` | 本节点。仅统计已路由调用（从收到 `call.open` 至终止帧；路由前被拒的调用不记入耗时）。 |
| `meshcall_router_connections` | gauge | `role`（`client`、`server`） | 本节点。**`role="client"` 同时包含在途 HTTP 调用**（虚拟客户端）与 WebSocket 客户端。 |
| `meshcall_router_anonymous_connections` | gauge | — | 本节点。以 `anonymous` 身份打开的 WebSocket 连接数。 |
| `meshcall_router_http_inflight` | gauge | — | 本节点。当前在 `/v1/` 下执行中的 HTTP 调用数。 |
| `meshcall_router_routes` | gauge | — | 本节点。本地路由表中当前固定的活跃调用数。 |
| `meshcall_router_instance_inflight` | gauge | `service`、`instance` | **仅限本机实例**（`home == nil`）；集群远端实例由其各自宿主节点上报。 |
| `meshcall_router_instance_breaker_open` | gauge | `service`、`instance` | **仅限本机实例**。熔断器处于 **`open` 或 `half_open` 时均为 `1`**，`closed` 时为 `0`。 |
| `meshcall_router_outbox_drops_total` | counter | — | 本节点。因发送队列超出 `--outbox-size` 而被断开的对端（含节点间链路）总数。 |
| `meshcall_router_cluster_store_up` | gauge | — | 仅集群模式。etcd 可达且本节点持有租约时为 `1`，否则为 `0`。 |
| `meshcall_router_cluster_nodes` | gauge | — | 仅集群模式。本节点已知的**其他**集群节点数量（不含自身）。 |
| `meshcall_router_cluster_links` | gauge | — | 仅集群模式。当前已建立的节点间 WebSocket 链路数。 |
| `meshcall_router_cluster_forwarded_calls_total` | counter | `direction`（`out`、`in`） | 仅集群模式。向外转发给其他节点的调用数（`out`）或经链路接收入站的调用数（`in`）。 |

**直方图分桶**（`meshcall_router_call_duration_seconds`，单位秒）：
`[0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60]` 及 `+Inf`。
<!-- /mc:block -->

<!-- mc:block id="router.cli-flags-ref" -->
## CLI 与标志全量参考

### `meshcall-router` 标志（全部 42 项）

除 `--version` 外，所有标志均自动对应 `MESHCALL_ROUTER_<FLAG>` 环境变量（全大写并将 `-` 替换为 `_`，例如 `--idle-timeout` → `MESHCALL_ROUTER_IDLE_TIMEOUT`）。命令行标志始终优先于环境变量。

#### 监听与传输

| 标志 | 环境变量 | 默认值 | 说明与边界 |
| --- | --- | --- | --- |
| `--host` | `MESHCALL_ROUTER_HOST` | `127.0.0.1` | TCP 绑定主机（与 `--unix-socket` / `--pipe` 互斥）。 |
| `--port` | `MESHCALL_ROUTER_PORT` | `0` | TCP 绑定端口（`0..65535`；`0` 分配临时端口；与 `--unix-socket` / `--pipe` 互斥）。 |
| `--unix-socket` | `MESHCALL_ROUTER_UNIX_SOCKET` | `""` | Unix 套接字路径（非 Windows；`<= 103` B；仅单机）。 |
| `--pipe` | `MESHCALL_ROUTER_PIPE` | `""` | Windows 命名管道 `\\.\pipe\NAME`（仅单机）。 |

#### 帧、限流、截止时间与生命周期

| 标志 | 环境变量 | 默认值 | 说明与边界 |
| --- | --- | --- | --- |
| `--max-frame-size` | `MESHCALL_ROUTER_MAX_FRAME_SIZE` | `67108864`（`64 MiB`） | 最大单帧字节数（`1..67108864`）。 |
| `--outbox-size` | `MESHCALL_ROUTER_OUTBOX_SIZE` | `268435456`（`256 MiB`） | 单对端发送队列字节预算（`>= --max-frame-size`）。 |
| `--max-calls-per-connection` | `MESHCALL_ROUTER_MAX_CALLS_PER_CONNECTION` | `1000` | 单连接并发调用上限（`0` 表示不限）。 |
| `--max-routes` | `MESHCALL_ROUTER_MAX_ROUTES` | `65536` | 单节点并发路由调用上限（`>= 1`；超限返回 `resource_exhausted`）。 |
| `--max-tunnels` | `MESHCALL_ROUTER_MAX_TUNNELS` | `65536` | 活跃隧道与待决要约上限（`>= 1`；超限返回 `resource_exhausted`）。 |
| `--shutdown-timeout` | `MESHCALL_ROUTER_SHUTDOWN_TIMEOUT` | `10s` | `SIGTERM`/`SIGINT` 优雅排空等待时长（`0` 表示立即结束）。 |
| `--deadline-grace` | `MESHCALL_ROUTER_DEADLINE_GRACE` | `500ms` | Router 强制截止前在 `timeout_ms` 上叠加的宽限（`>= 0`）。 |
| `--idle-timeout` | `MESHCALL_ROUTER_IDLE_TIMEOUT` | `45s` | 关闭静默连接的空闲时长阈值（`>= 1s`）。 |
| `--breaker-threshold` | `MESHCALL_ROUTER_BREAKER_THRESHOLD` | `5` | 触发实例熔断的连续失败次数（`>= 1`）。 |
| `--breaker-cooldown` | `MESHCALL_ROUTER_BREAKER_COOLDOWN` | `10s` | 熔断开启后进入半开探测前的冷却时长（`> 0`）。 |
| `--shutdown-on-stdin-close` | `MESHCALL_ROUTER_SHUTDOWN_ON_STDIN_CLOSE` | `false` | 父进程关闭 stdin 时立即通过 `Close()` 退出。 |
| `--version` | *（无——不映射）* | `false` | 打印 `meshcall-router <version>` 并退出。 |

#### 鉴权与令牌

| 标志 | 环境变量 | 默认值 | 说明与边界 |
| --- | --- | --- | --- |
| `--auth-file` | `MESHCALL_ROUTER_AUTH_FILE` | `""` | 鉴权 JSON 文件路径（与 `MESHCALL_ROUTER_AUTH` 互斥）。 |
| `--max-connections` | `MESHCALL_ROUTER_MAX_CONNECTIONS` | `10000` | 并发 WebSocket 连接上限（不含 HTTP 调用；超限返回 `503`）。 |
| `--max-anonymous-connections` | `MESHCALL_ROUTER_MAX_ANONYMOUS_CONNECTIONS` | `1000` | `--max-connections` 内的匿名 WebSocket 上限（超限返回 `503`）。 |
| `--token-max-ttl` | `MESHCALL_ROUTER_TOKEN_MAX_TTL` | `720h`（30 天） | `issue_token` / `renew_token` 允许的最长 TTL（`>= 1s`）。 |
| `--max-tokens` | `MESHCALL_ROUTER_MAX_TOKENS` | `65536` | 同时存在的最大临时范围令牌数（`>= 1`）。 |

#### HTTP v1 网关与指标

| 标志 | 环境变量 | 默认值 | 说明与边界 |
| --- | --- | --- | --- |
| `--http-default-timeout` | `MESHCALL_ROUTER_HTTP_DEFAULT_TIMEOUT` | `30s` | 未传 `MeshCall-Timeout-Ms` 时 HTTP `unary` 与 `client_stream` 默认超时（向下钳制至 `--http-max-timeout`）。 |
| `--http-max-timeout` | `MESHCALL_ROUTER_HTTP_MAX_TIMEOUT` | `0` | HTTP 调用允许的最大超时（`0` 表示不限）。 |
| `--http-max-inflight` | `MESHCALL_ROUTER_HTTP_MAX_INFLIGHT` | `10000` | 并发 HTTP 调用上限（超限返回 `429`）。 |
| `--http-cors-origin` | `MESHCALL_ROUTER_HTTP_CORS_ORIGIN` | `""` | 允许的浏览器源（可重复或逗号分隔；精确匹配或 `*`；同时作用于 HTTP 与 WebSocket）。 |
| `--metrics-listen` | `MESHCALL_ROUTER_METRICS_LISTEN` | `""` | 独立 Prometheus `/metrics` TCP 监听地址（默认关闭）。 |

#### 集群高可用与 etcd

| 标志 | 环境变量 | 默认值 | 说明与边界 |
| --- | --- | --- | --- |
| `--cluster-etcd` | `MESHCALL_ROUTER_CLUSTER_ETCD` | `""` | 逗号分隔的 etcd 端点；设置即开启集群模式（仅 TCP）。 |
| `--cluster-name` | `MESHCALL_ROUTER_CLUSTER_NAME` | `meshcall` | `/meshcall/<name>/` 下的集群命名空间（不可含 `/`）。 |
| `--node-id` | `MESHCALL_ROUTER_NODE_ID` | 随机（`node-<12-hex>`） | 唯一集群节点 ID（`<= 128` B，不可含 `/`）。 |
| `--cluster-listen` | `MESHCALL_ROUTER_CLUSTER_LISTEN` | `""` | `/cluster/v1/link` 私网 TCP 监听地址（集群模式必填）。 |
| `--cluster-advertise` | `MESHCALL_ROUTER_CLUSTER_ADVERTISE` | 实际绑定的 `--cluster-listen` | 供其他节点拨号的地址（当 `--cluster-listen` 为未指定 IP 时必填）。 |
| `--cluster-key-file` | `MESHCALL_ROUTER_CLUSTER_KEY_FILE` | `""` | 节点间链路共享密钥文件路径（`>= 16` B；与 `MESHCALL_ROUTER_CLUSTER_KEY` 互斥）。 |
| `--cluster-tls-cert` | `MESHCALL_ROUTER_CLUSTER_TLS_CERT` | `""` | 节点间链路 TLS 证书（须与 `--cluster-tls-key` 成对配置）。 |
| `--cluster-tls-key` | `MESHCALL_ROUTER_CLUSTER_TLS_KEY` | `""` | 节点间链路 TLS 私钥。 |
| `--cluster-tls-ca` | `MESHCALL_ROUTER_CLUSTER_TLS_CA` | `""` | 启用节点间链路 mTLS 的 CA 证书束。 |
| `--cluster-etcd-ca` | `MESHCALL_ROUTER_CLUSTER_ETCD_CA` | `""` | etcd TLS 的 CA 证书。 |
| `--cluster-etcd-cert` | `MESHCALL_ROUTER_CLUSTER_ETCD_CERT` | `""` | etcd TLS 客户端证书（须与 `--cluster-etcd-key` 成对配置）。 |
| `--cluster-etcd-key` | `MESHCALL_ROUTER_CLUSTER_ETCD_KEY` | `""` | etcd TLS 客户端私钥。 |
| `--cluster-lease-ttl` | `MESHCALL_ROUTER_CLUSTER_LEASE_TTL` | `10s` | 节点成员、实例目录与隧道固定标记租约 TTL（`>= 1s`）。 |
| `--cluster-offline-grace` | `MESHCALL_ROUTER_CLUSTER_OFFLINE_GRACE` | `60s` | 节点丢失后返回 `instance_offline` 的墓碑时长（`>= 0`）。 |
| `--cluster-store-grace` | `MESHCALL_ROUTER_CLUSTER_STORE_GRACE` | `5m` | etcd 中断期间继续信任缓存令牌/隧道的宽限期（`>= 0`）。 |
| `--cluster-public-url` | `MESHCALL_ROUTER_CLUSTER_PUBLIC_URL` | `""` | 经 `Endpoints/list` 广播的公网 `ws://` / `wss://` 地址（可重复或逗号分隔）。 |

#### 仅环境变量配置、子命令与 Go 嵌入选项

- **仅限环境变量**：
  - `MESHCALL_ROUTER_AUTH`：内联鉴权 JSON 文档（与 `--auth-file` / `MESHCALL_ROUTER_AUTH_FILE` 互斥）。
  - `MESHCALL_ROUTER_CLUSTER_KEY`：内联集群链路共享密钥（`>= 16` B；与 `--cluster-key-file` 互斥）。
  - `MESHCALL_ROUTER_CLUSTER_ETCD_USERNAME` / `MESHCALL_ROUTER_CLUSTER_ETCD_PASSWORD`：etcd 认证用户名与密码。
- **`meshcall-router` 子命令**：`meshcall-router hash-password`（从标准输入生成密码哈希）与 `meshcall-router new-api-key ID`（生成 `mk_<id>_<64-hex>` 与对应 `api_keys` JSON 条目）。
- **仅 Go 嵌入配置（`router.Config`）**：`Config.EndpointsRefresh` 控制 `Endpoints/list` 返回的 `refresh_after_seconds`（默认 `60s`，钳制 `>= 1s`）。

---

### `meshcall` CLI 参考（全部 7 个子命令）

`meshcall` 二进制与 `meshcall-router` 同包发布（亦可通过 `uv run meshcall` 或 `npx meshcall` 调用）。全局标志可放在子命令之前或之后：

| 全局标志 | 默认值 | 说明 |
| --- | --- | --- |
| `--router URL` | `$MESHCALL_ROUTER_URL` 或 `ws://127.0.0.1:8765` | Router 地址（`ws://`、`wss://`、`unix:///path`、`pipe://NAME`；配合 `call --http` 也支持 `http(s)://`）。 |
| `--auth user:pass` | `""` | HTTP Basic 凭据（与 `--token`、`--tunnel` 互斥）。 |
| `--token BEARER` | `""` | API Key（`mk_`）或临时范围令牌（`mt_`）；拒绝 `mtun_` 凭据。 |
| `--tunnel CRED` | `""` | 以 `mtun_` 开头的隧道凭据（与 `--auth`、`--token` 互斥）。 |
| `--timeout DURATION` | `30s` | `call` 调用截止时间（管理类子命令使用 `10s` RPC 超时）。 |
| `--json` | `false` | 机器可读 JSON 输出（错误以 `{code, message, retryable?, details?, hint?}` 输出至 stderr）。 |

| 子命令 | 参数与标志 | 行为 |
| --- | --- | --- |
| `router inspect` | `[service]` | 列出已注册服务、实例健康度（`inflight`、上限、`node`、`breaker`、`draining`）、方法（含 `on:` 子集标注），以及本人的 `tunnels`、`tokens`（含已过期但仍持有连接的令牌）与 `cluster` 状态。传入 `[service]` 时输出完整契约。 |
| `call` | `svc.method ['{json}']` `--metadata k=v`（可重复） `--idempotency-key K` `--idle-timeout D` `--instance ID` `--stdin`（别名 `--items-from-stdin`） `--http` | 调用任意方法（`server_stream` 每条输出一行 JSON；`--stdin` 按行读取 JSON 供给 `client_stream` 与 `duplex`；`--http` 经 `/v1/call/` 调用并拒绝 `duplex`）。**E2E 隧道区分**：`mtun_e2e.` 可用于 `router inspect`，但 `call` 会在本地直接拒绝，防止未加密数据发出（请改用传入 `e2e_key` 的运行时）。 |
| `token renew` | `TOKEN_ID --ttl DURATION` | 调用 `AuthService/renew_token`（`>= 1s`，向上取整至整秒），不换密钥不断连。 |
| `generate` | `<contract.json\|module:Class> --output PATH`（短标志 `-o`） `[--language python\|typescript\|go\|swift\|kotlin]` `[--single-file]` `[--service NAME]` `[--class-name N]` `[--package-name N]` `[--package-version V]` `[--runtime-import M]` `[--runtime-version V]` `[--meshcall-requirement R]` | 生成强类型客户端（默认 `--language python`）。`go`（`.go` 结尾写该文件，否则 `PATH/client.go`，默认包名 `<last>client`）、`swift`（`.swift` 结尾写该文件，否则 `PATH/<Client>.swift`）与 `kotlin`（`.kt` 结尾写该文件，否则 `PATH/<Client>.kt`，默认包名 `<last>client`）始终生成单文件；`python` 与 `typescript` 默认生成完整包，加 `--single-file` 改为单文件。`module:Class` 通过 `MESHCALL_PYTHON`（`uv run meshcall` 自动设置）导出 Python 契约；不直接接受 `.ts` 源文件（请先通过 `writeContract` / `meshcall.WriteContract` 导出）。 |
| `export` | `module:Class --output contract.json`（`-o`） | 通过 `MESHCALL_PYTHON` 导出 Python 服务的跨语言可移植契约。 |
| `init` | `[dir] [--agent universal\|claude\|cursor\|copilot\|windsurf\|all] [--force]` | 向项目安装官方 MeshCall 编码 Agent Skill 与带标记的指令段落（`--agent` 可重复或逗号分隔；别名：`agents`/`codex`/`antigravity`/`gemini`/`opencode`/`default` → `universal`，`claude-code` → `claude`，`github-copilot` → `copilot`）。重复运行幂等；若本地修改过 Skill 文件则默认保留，加 `--force` 覆盖。 |
| `version` | — | 打印 `meshcall <version>`。 |

**`meshcall init --agent` 目标路径**：

| 目标 | Skill / 规则文件 | 项目指令文件 |
| --- | --- | --- |
| `universal`（默认） | `.agents/skills/meshcall/SKILL.md` | `AGENTS.md` |
| `claude` | `.claude/skills/meshcall/SKILL.md` | `CLAUDE.md` |
| `cursor` | `.cursor/rules/meshcall.mdc` | `AGENTS.md` |
| `copilot` | `.github/skills/meshcall/SKILL.md` | `.github/copilot-instructions.md` |
| `windsurf` | `.windsurf/rules/meshcall.md` | `AGENTS.md` |

**退出码**：`0` 成功，`1` RPC / 调用级失败（附带未知方法列表、请求 Schema 形态或 `router inspect` 提示），`2` CLI 用法、参数或本地准备错误。
<!-- /mc:block -->

<!-- mc:block id="router.connect-verify" -->
## 连接服务与跨语言验证

### 连接服务

**Python**：

```python
from meshcall import LocalRouter, Mesh

async with LocalRouter(host="127.0.0.1", port=8765) as router:  # auth_file=... 启用鉴权
    mesh = Mesh(router)
    mesh.mount(MyService(), instance_id="python-1")
    async with mesh.serve():
        ...
```

**TypeScript**：

```typescript
import { LocalRouter, Mesh } from "meshcall";

await using router = await LocalRouter.start({ host: "127.0.0.1", port: 8765 }); // authFile 启用鉴权
const mesh = new Mesh(router);
mesh.mount(new MyService(), { instanceId: "typescript-1" });
await using srv = await mesh.startServing();
```

**Go**：

```go
package main

import (
	"context"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

func run(ctx context.Context, svc *MyService) error {
	router, err := meshcall.StartLocalRouter(ctx, meshcall.WithHost("127.0.0.1"), meshcall.WithPort(8765))
	if err != nil {
		return err
	}
	defer router.Stop()

	mesh := meshcall.NewMesh(router)
	mesh.Mount(svc, meshcall.WithInstanceID("go-1"))
	srv, err := mesh.StartServing(ctx)
	if err != nil {
		return err
	}
	defer srv.Close()
	<-ctx.Done()
	return nil
}
```

连接需要鉴权的 Router 时，Python 在 `Mesh` 中传入 `token=...` 或 `credentials=RouterCredentials(...)`，TypeScript 传入 `{ token }` 或 `{ credentials: { username, password } }`，Go 传入 `meshcall.WithToken(...)` 或 `meshcall.WithAuth(meshcall.BasicAuth(...))`（均接受账号、API Key 或临时范围令牌）。任意语言的客户端都通过 `Mesh(Router(...))` 经 WebSocket、Unix 套接字、命名管道或 HTTP 连接 Router，无需知晓单个服务实例地址。

### 跨语言互操作与一致性验证

请先构建 `meshcall-router` 并安装 TypeScript 运行时依赖，然后执行全量或指定检查：

```bash
scripts/check.sh                # 完整 CI 套件：Go Router、Py、TS、Go 运行时、示例、漂移与文档
scripts/check.sh go conformance # Go Router 单测 + TCP 与本地传输上的跨运行时一致性测试
MESHCALL_RUN_INTEROP=1 uv run --directory meshcall-py \
  pytest -q tests/test_multilang_interop.py
```

互操作测试套件覆盖 Python、TypeScript 与 Go 之间的一元、服务端流与客户端流生成客户端、TCP 与本地传输、流固定绑定、断线清理、各语言启动器、跨语言令牌签发及集群/隧道流程。完整一致性测试矩阵见[运行时架构：协议一致性测试套件](architecture.md#一致性测试套件与跨语言互操作)。
<!-- /mc:block -->
