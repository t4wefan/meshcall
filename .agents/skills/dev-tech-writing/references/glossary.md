# MeshCall Bilingual Terminology Glossary (`references/glossary.md`)

Unified English ↔ Simplified Chinese terminology for all MeshCall
documentation. Keep protocol literals (frame kinds, fields, error codes,
`details.reason`, CLI flags, env vars, HTTP headers) in backticks and
untranslated in both locales.

---

## 1. Core Architecture & API Terms

| English | Simplified Chinese (`zh-CN`) | Notes / Avoid Mixing |
| --- | --- | --- |
| MeshCall logical protocol (`meshcall/1`) | MeshCall 逻辑协议（`meshcall/1`） | — |
| Service | 服务 | — |
| Method | 方法 | — |
| Contract | 契约 | 不用“合同” |
| Service definition | 服务定义 | — |
| Portable contract (`.meshcall.json`) | 跨语言可移植契约（`.meshcall.json`） | — |
| Router | `Router`（或 路由器） | 正文优先保留 `Router` |
| LocalRouter | `LocalRouter`（本地子进程 Router） | — |
| Mesh | `Mesh`（网格运行时） | API 类名保留反引号 |
| Generated client | 生成客户端 | — |
| Client-only runtime | 纯客户端运行时 | 指 `meshcall-swift`、`meshcall-jvm` |
| Full-stack runtime | 全栈运行时 | 指同时支持 Client + Server 的 `meshcall-py`、`meshcall-ts`、`meshcall-go` |
| Direct mode / Direct server | Direct 直连模式 / 直连服务端 | 不经 Router 的点对点 WebSocket 连接 |
| Logical frame | 逻辑帧 | — |
| Dependency injection (DI) | 依赖注入（DI） | — |
| Strict mode (`MESHCALL_STRICT=1`) | 严格模式（`MESHCALL_STRICT=1`） | — |
| Contract warning (`W001`–`W006`) | 契约告警（`W001`–`W006`） | 注：无 `W004` |
| Request binding mode | 请求绑定模式 | `request_object` / `positional` / `single_schema` |
| Interceptor | 拦截器 | — |
| Conformance suite | 一致性测试套件 | — |

---

## 2. Call Shapes, Routing & Flow Control

| English | Simplified Chinese (`zh-CN`) | Notes / Avoid Mixing |
| --- | --- | --- |
| Call shape | 调用形态 | 统一不用“调用形状”与“调用形态”混用 |
| Unary call (`unary`) | 一元调用（`unary`） | — |
| Server stream (`server_stream`) | 服务端流（`server_stream`） | — |
| Client stream (`client_stream`) | 客户端流（`client_stream`） | — |
| Duplex call (`duplex`) | 双向流调用（`duplex`） | 明确标注为受限的最后手段 |
| Terminal frame | 终止帧 | `call.result` / `call.error` / `call.cancel` |
| Metadata | 元数据（`metadata`） | 请求头方向 |
| Trailers | 尾部元数据（`trailers`） | 响应结束随终止帧返回 |
| Targeted service / targeted call | 定向服务 / 定向调用 | 不用“目标服务” |
| Load balancing policy | 负载均衡策略 | `round_robin` / `least_inflight` / `random` / `sticky` / `disabled` |
| Rendezvous hashing (HRW) | 最高随机权重哈希（Rendezvous / HRW） | — |
| Flow control / item credit | 流控 / 条目信用额度（Credit） | — |
| Backpressure | 背压 | — |
| Fair scheduler | 公平调度器 | 按 `call_id` 轮转调度 |
| Outbox | 发送队列（Outbox） | — |
| Drain / Draining | 排空 / 排空中 | 不用“排水”“下线排流” |
| Relative deadline | 相对截止时间 | — |
| Three-layer deadline | 三层截止时间 | 服务端 / Router / 客户端 |
| Idle timeout (`idle_timeout_ms`) | 流空闲超时（`idle_timeout_ms`） | — |
| Keepalive (`ping` / `pong`) | 心跳保活（`ping` / `pong`） | — |
| Idempotency key (`idempotency_key`) | 幂等键（`idempotency_key`） | — |
| Deduplication (dedup) | 去重 | — |
| Circuit breaker | 熔断器 | `closed` / `open` / `half_open` |
| Retry policy / Reconnect policy | 重试策略 / 重连策略 | — |
| Optional field vs. nullable field | 可选字段 vs. 可空字段 | 严格区分“键缺失”与“值为 `null`” |

---

## 3. Auth, Tunnels, E2E & Cluster HA

| English | Simplified Chinese (`zh-CN`) | Notes / Avoid Mixing |
| --- | --- | --- |
| Account / ACL | 账号 / 访问控制列表（ACL） | — |
| API key | API Key | 保留英文写法 |
| Scoped temporary token | 临时范围令牌（或 临时范围 Token） | 同篇保持一致，优先「临时范围令牌」 |
| Token principal (`principal`) | 身份主体（`principal`） | — |
| Credential source | 凭据源 | 统一不用“凭证函数”“凭据提供器”混用 |
| Tunnel | 隧道 | — |
| Tunnel host (instance) | 隧道宿主实例 | — |
| Tunnel offer / Instance consent | 隧道要约（`offer`）/ 实例同意 | — |
| End-to-end encryption (E2E) | 端到端加密（E2E） | — |
| Sealed call / Sealed frame | 加密封装调用 / 加密封装帧 | — |
| Key pinning (`e2e_key`) | 公钥固定（`e2e_key`） | — |
| Client authentication (`IK`) | 客户端认证（`IK`） | — |
| Client pairing (`IKpsk2`) | 客户端配对（`IKpsk2`） | — |
| Pre-shared key (PSK) | 预共享密钥（PSK） | — |
| Replay window | 重放窗口 | 大小 `1024` |
| Cluster mode | 集群模式 | — |
| Inter-node link (`/cluster/v1/link`) | 节点间链路（`/cluster/v1/link`） | — |
| Fencing | 隔离驱逐（Fencing） | 旧节点被 `4503 instance_id_held` 驱逐 |
| Offline grace window | 离线宽限期 | `--cluster-offline-grace`，默认 `60s` |
| Store outage grace window | 存储中断宽限期 | `--cluster-store-grace`，默认 `5m` |
| Tunnel pin | 隧道固定标记（Tunnel Pin） | etcd `pins/tunnels/<tid>/<nodeID>` |
| Leader GC | Leader 垃圾回收（Leader GC） | 最小存活 `NodeID` 执行 |
| Cluster endpoint discovery | 集群端点发现（`Endpoints/list`） | — |
| Active takeover / Dead duplicate eviction | 重复实例主动探活接管 | Router 发 `ping(probe-...)` 等待 `2s` |

---

## 4. Untranslatable Protocol Literals (Always Keep Exact in Backticks)

- **Frame kinds**: `hello`, `hello.ack`, `server.register`, `server.register.ack`, `server.drain`, `server.drain.ack`, `call.open`, `call.result`, `call.error`, `call.cancel`, `stream.item`, `stream.end`, `stream.window`, `ping`, `pong`, `node.hello`, `node.hello.ack`, `node.auth`, `node.ready`.
- **Error codes**: `invalid_argument`, `method_not_found`, `unauthenticated`, `permission_denied`, `deadline_exceeded`, `cancelled`, `unavailable`, `resource_exhausted`, `protocol_error`, `internal`.
- **Close codes**: `1001`, `1008`, `4401`, `4403`, `4429`, `4503`.
- **Built-in services**: `meshcall.router.v1.Registry`, `meshcall.router.v1.AuthService`, `meshcall.router.v1.TunnelService`, `meshcall.router.v1.TunnelHost`, `meshcall.router.v1.Endpoints`.
