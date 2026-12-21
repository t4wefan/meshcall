<!-- mc:block id="pkg.router.overview" -->
# meshcall-router

[English](./README.md) | **简体中文**

MeshCall Router（`meshcall-router`）与 CLI（`meshcall`）的独立 Go 实现。Python、TypeScript 与 Go SDK（`LocalRouter` / `StartLocalRouter`）在托管本地路由时将 `meshcall-router` 作为子进程启动，各语言 SDK 不重复实现路由逻辑。

| 维度 | 说明 |
| --- | --- |
| **二进制产物** | `meshcall-router`（Router 守护进程 + `hash-password` / `new-api-key`）与 `meshcall`（CLI：`router inspect`、`call`、`token renew`、`generate`、`export`、`init`、`version`） |
| **构建要求** | Go `1.26.0`+（仅源码编译需要；使用预编译二进制无需安装 Go 工具链） |
| **预编译目标** | 14 个 OS/架构组合 — Linux（`amd64`、`arm64`、`386`、`armv7`、`riscv64`、`ppc64le`、`s390x`）、macOS（`amd64`、`arm64`）、Windows（`amd64`、`arm64`、`386`）、FreeBSD（`amd64`、`arm64`），附 `checksums.txt` |
| **传输协议** | `ws://` / `wss://`（经 TLS 反向代理）、`http://` / `https://`（`/v1/`）、`unix://`（Linux/macOS/FreeBSD）、`pipe://`（Windows） |
| **内置服务** | `meshcall.router.v1.Registry`、`meshcall.router.v1.AuthService`、`meshcall.router.v1.TunnelService`、`meshcall.router.v1.Endpoints`（配合实例侧 `meshcall.router.v1.TunnelHost`） |
| **Docker 镜像** | `FROM scratch`，静态二进制（`CGO_ENABLED=0`），以 UID/GID `65532` 运行，暴露端口 `8765` |
<!-- /mc:block -->

<!-- mc:block id="pkg.router.install-ready" -->
## 安装、路径解析与就绪契约

### 分发方式与源码构建

每个打标签的 Release 都会发布 14 份预编译压缩包（每份并排包含 `meshcall-router` 与 `meshcall`）以及 `checksums.txt`。`scripts/release/bundle.sh` 会将这些相同二进制打包进各语言 SDK：PyPI 上为平台专属 wheel（`meshcall/bin/`），npm 上为可选依赖包 `meshcall-router-<os>-<cpu>`。安装 SDK 即可自动获得两个二进制文件。

在没有预打包 wheel 或 npm 平台包的环境中，可将对应版本的 Release 下载到用户缓存目录（`~/.cache/meshcall/router/<version>/`，遵循 `XDG_CACHE_HOME`），并在解压前按 `checksums.txt` 校验 SHA-256：

```bash
uv run meshcall router install      # Python
npx meshcall router install         # Node
```

`uv run meshcall …` 与 `npx meshcall …` 是薄启动器：自身仅处理 `router install` 与 `router path`，其余所有命令均转发给 Go `meshcall` 二进制执行（首次使用时按需自动安装）。

在仓库根目录从源码构建两个二进制（需 Go `1.26.0`+）：

```bash
go -C meshcall-router build -trimpath -o bin/meshcall-router ./cmd/meshcall-router
go -C meshcall-router build -trimpath -o bin/meshcall ./cmd/meshcall
./meshcall-router/bin/meshcall-router --host 127.0.0.1 --port 8765
```

### 二进制解析顺序

SDK 启动器与 `LocalRouter` 严格按以下顺序查找 `meshcall-router`，**绝不**搜索当前工作目录、现场编译源码或回退到特定语言实现的 Router：

1. 显式传入的 `binary_path` / `binaryPath`（或 `WithRouterBinary`），或环境变量 `MESHCALL_ROUTER_BINARY`。
2. SDK 内置二进制（PyPI wheel `meshcall/bin/` 或 npm `meshcall-router-<os>-<cpu>`）。
3. 用户级缓存（`~/.cache/meshcall/router/<version>/`）。
4. 包含该 SDK 的源码仓库下的 `meshcall-router/bin/`。
5. `PATH` 中的 `meshcall-router`。

运行 `meshcall router path` 可查看最终解析到的可执行文件路径。

### 启动就绪契约（`router.ready`）

绑定监听地址后，`meshcall-router` 向 **stdout** 输出一行机器可读的 JSON，并将所有诊断日志写往 **stderr**。`LocalRouter` / `StartLocalRouter` 会等待该行输出后再返回。

| 字段 | 出现条件 | 含义 |
| --- | --- | --- |
| `kind` | 始终存在 | `"router.ready"` |
| `protocol` | 始终存在 | `"meshcall/1"` |
| `pid` | 始终存在 | Router 进程 PID |
| `host`、`port` | TCP 监听 | 实际绑定的 TCP 主机与端口（`--port 0` 时为系统分配端口） |
| `unix_path` | `--unix-socket` | 绑定的 Unix 域套接字路径 |
| `pipe` | `--pipe` | 绑定的 Windows 命名管道名称（`\\.\pipe\<pipe>`） |
| `metrics` | `--metrics-listen` | 绑定的 Prometheus 指标 TCP 地址 |
| `node`、`cluster_address` | 集群模式 | 集群节点 ID 与通告的节点间链路地址 |
<!-- /mc:block -->

<!-- mc:block id="pkg.router.cli-ref" -->
## CLI 与标志参考

### 环境变量映射规则

除 **`--version`** 外，`meshcall-router` 的每个标志均可通过 `MESHCALL_ROUTER_<FLAG>` 配置：全大写并将 `-` 替换为 `_`（例如 `--idle-timeout` → `MESHCALL_ROUTER_IDLE_TIMEOUT=30s`、`--auth-file` → `MESHCALL_ROUTER_AUTH_FILE`）。命令行标志优先于环境变量；环境变量值非法时启动直接失败并指出变量名。`LocalRouter` / `StartLocalRouter` 子进程会继承父进程的环境变量。

### `meshcall-router` 标志

#### 监听与传输

| 标志 | 环境变量 | 默认值 | 行为说明 |
| --- | --- | --- | --- |
| `--host` | `MESHCALL_ROUTER_HOST` | `127.0.0.1` | TCP 绑定主机；与 `--unix-socket`、`--pipe` 互斥 |
| `--port` | `MESHCALL_ROUTER_PORT` | `0` | TCP 绑定端口（`0` 表示随机可用端口）；与 `--unix-socket`、`--pipe` 互斥 |
| `--unix-socket` | `MESHCALL_ROUTER_UNIX_SOCKET` | `""` | Unix 域套接字路径（仅限 Linux、macOS、FreeBSD；Windows 上拒绝）；永不覆盖已有文件；退出时仅在仍归属本实例时删除；不可与 `--cluster-etcd` 联用 |
| `--pipe` | `MESHCALL_ROUTER_PIPE` | `""` | Windows 命名管道 `\\.\pipe\<NAME>`（仅限 Windows；其他平台拒绝；仅允许同用户、`SYSTEM` 与 `Administrators` 访问）；不可与 `--cluster-etcd` 联用 |

#### 帧、容量、截止时间与生命周期

| 标志 | 环境变量 | 默认值 | 行为说明 |
| --- | --- | --- | --- |
| `--max-frame-size` | `MESHCALL_ROUTER_MAX_FRAME_SIZE` | `64 MiB` | 单条逻辑帧最大字节数（`1..67108864`，`64 MiB` 同时为允许上限） |
| `--outbox-size` | `MESHCALL_ROUTER_OUTBOX_SIZE` | `256 MiB` | 单个慢速对端断开前允许在发送队列（Outbox）中积压的字节上限（`>= --max-frame-size`） |
| `--max-connections` | `MESHCALL_ROUTER_MAX_CONNECTIONS` | `10000` | 最大并发 WebSocket 连接数；超出时新升级请求返回 HTTP `503` + `Retry-After`（不计入 HTTP 调用） |
| `--max-anonymous-connections` | `MESHCALL_ROUTER_MAX_ANONYMOUS_CONNECTIONS` | `1000` | `--max-connections` 内未携带凭据（`anonymous`）的连接上限 |
| `--max-calls-per-connection` | `MESHCALL_ROUTER_MAX_CALLS_PER_CONNECTION` | `1000` | 单条连接最大并发调用数（`0` 表示不限）；超出时以可重试的 `resource_exhausted`（`overloaded`）拒绝 |
| `--max-routes` | `MESHCALL_ROUTER_MAX_ROUTES` | `65536` | 单节点最大并发路由调用数（`>= 1`）；超出时以可重试的 `resource_exhausted`（`overloaded`）拒绝 |
| `--max-tunnels` | `MESHCALL_ROUTER_MAX_TUNNELS` | `65536` | 活跃隧道与进行中要约上限（`>= 1`）；超出时以可重试的 `resource_exhausted`（`overloaded`）拒绝 |
| `--deadline-grace` | `MESHCALL_ROUTER_DEADLINE_GRACE` | `500ms` | 在 Router 兜底触发超时前叠加到每次调用 `timeout_ms` 上的宽限，使服务实例自身的 `deadline_exceeded` 优先返回 |
| `--idle-timeout` | `MESHCALL_ROUTER_IDLE_TIMEOUT` | `45s` | 关闭在此期间无任何上行数据的连接（对端每 `15s` 发送 `ping`）；同时约束 HTTP 请求体持续到达间隔 |
| `--breaker-threshold` | `MESHCALL_ROUTER_BREAKER_THRESHOLD` | `5` | 触发实例熔断器打开的连续失败次数（`internal`、`unavailable` 或 Router 超时） |
| `--breaker-cooldown` | `MESHCALL_ROUTER_BREAKER_COOLDOWN` | `10s` | 熔断器打开后排除该实例的冷却时长，期满后放行 1 次半开探测调用 |
| `--shutdown-timeout` | `MESHCALL_ROUTER_SHUTDOWN_TIMEOUT` | `10s` | 收到 `SIGTERM`/`SIGINT` 后等待进行中调用排空的上限（`0` 表示立即终止） |
| `--shutdown-on-stdin-close` | `MESHCALL_ROUTER_SHUTDOWN_ON_STDIN_CLOSE` | `false` | 父进程关闭 stdin 时立即退出（`LocalRouter` 使用该标志避免残留孤儿进程） |
| `--version` | *（无）* | `false` | 打印 `meshcall-router <version>` 并退出；不参与 `MESHCALL_ROUTER_*` 映射 |

#### HTTP v1 网关、指标与鉴权

HTTP v1 网关暴露 `POST /v1/call/{service}/{method}`、`GET /v1/services`、`GET /v1/openapi.json`、`GET /healthz` 与 `GET /readyz`。

| 标志 | 环境变量 | 默认值 | 行为说明 |
| --- | --- | --- | --- |
| `--http-default-timeout` | `MESHCALL_ROUTER_HTTP_DEFAULT_TIMEOUT` | `30s` | 未传 `MeshCall-Timeout-Ms` 的 HTTP 一元与客户端流调用的默认超时 |
| `--http-max-timeout` | `MESHCALL_ROUTER_HTTP_MAX_TIMEOUT` | `0` | HTTP 调用允许申请的最大超时上限（`0` 表示不设上限） |
| `--http-max-inflight` | `MESHCALL_ROUTER_HTTP_MAX_INFLIGHT` | `10000` | 最大并发 HTTP 调用数；超出返回 HTTP `429` |
| `--http-cors-origin` | `MESHCALL_ROUTER_HTTP_CORS_ORIGIN` | `""` | 允许跨域访问的浏览器 Origin（可重复或逗号分隔；`*` 表示任意）；同时作用于 HTTP v1 与跨源 WebSocket 升级 |
| `--metrics-listen` | `MESHCALL_ROUTER_METRICS_LISTEN` | `""` | 在独立 TCP 地址上暴露 Prometheus `/metrics`（默认关闭，绝不暴露在公共端口） |
| `--auth-file` | `MESHCALL_ROUTER_AUTH_FILE` | `""` | JSON 账号与 ACL 权限配置文件路径；与内联环境变量 `MESHCALL_ROUTER_AUTH` 互斥 |
| `--token-max-ttl` | `MESHCALL_ROUTER_TOKEN_MAX_TTL` | `720h`（`30d`） | `issue_token` 与 `renew_token` 允许的最大 TTL（`>= 1s`；过期仅限制新建连接） |
| `--max-tokens` | `MESHCALL_ROUTER_MAX_TOKENS` | `65536` | 活跃临时范围令牌上限（`>= 1`），含已过期但仍持有在线连接的令牌 |

#### 集群模式（全部 16 项标志）

设置 `--cluster-etcd` 即可开启基于 etcd 与节点间链路（`/cluster/v1/link`）的多节点 Router 集群模式。**`--cluster-etcd` 不可与 `--unix-socket` 或 `--pipe` 组合使用。**

| 标志 | 环境变量 | 默认值 | 行为说明 |
| --- | --- | --- | --- |
| `--cluster-etcd` | `MESHCALL_ROUTER_CLUSTER_ETCD` | `""` | 逗号分隔的 etcd 端点列表；设置后启用集群模式 |
| `--cluster-name` | `MESHCALL_ROUTER_CLUSTER_NAME` | `"meshcall"` | 用于隔离共享同一 etcd 的多套集群的键前缀名称 |
| `--node-id` | `MESHCALL_ROUTER_NODE_ID` | 随机生成 | 集群内唯一节点 ID（两个在线节点不可重名） |
| `--cluster-listen` | `MESHCALL_ROUTER_CLUSTER_LISTEN` | `""` | 接收 `/cluster/v1/link` 节点间链路的私网 TCP 地址 |
| `--cluster-advertise` | `MESHCALL_ROUTER_CLUSTER_ADVERTISE` | 已绑定的 `--cluster-listen` | 供其他集群节点主动拨号连接的通告地址 |
| `--cluster-key-file` | `MESHCALL_ROUTER_CLUSTER_KEY_FILE` | `""` | 节点间链路共享 HMAC 密钥文件路径（`>= 16` 字节）；与 `MESHCALL_ROUTER_CLUSTER_KEY` 互斥 |
| `--cluster-tls-cert` | `MESHCALL_ROUTER_CLUSTER_TLS_CERT` | `""` | 节点间链路 TLS 证书（需同时指定 `--cluster-tls-key`） |
| `--cluster-tls-key` | `MESHCALL_ROUTER_CLUSTER_TLS_KEY` | `""` | 节点间链路 TLS 私钥（需同时指定 `--cluster-tls-cert`） |
| `--cluster-tls-ca` | `MESHCALL_ROUTER_CLUSTER_TLS_CA` | `""` | 用于开启节点间链路双向 TLS（`mTLS`）的 CA 证书 |
| `--cluster-etcd-ca` | `MESHCALL_ROUTER_CLUSTER_ETCD_CA` | `""` | 连接 etcd 的 TLS CA 证书 |
| `--cluster-etcd-cert` | `MESHCALL_ROUTER_CLUSTER_ETCD_CERT` | `""` | 连接 etcd 的客户端 mTLS 证书（需同时指定 `--cluster-etcd-key`） |
| `--cluster-etcd-key` | `MESHCALL_ROUTER_CLUSTER_ETCD_KEY` | `""` | 连接 etcd 的客户端 mTLS 私钥（需同时指定 `--cluster-etcd-cert`） |
| `--cluster-lease-ttl` | `MESHCALL_ROUTER_CLUSTER_LEASE_TTL` | `10s` | 节点成员关系与实例目录条目的 etcd 租约 TTL |
| `--cluster-offline-grace` | `MESHCALL_ROUTER_CLUSTER_OFFLINE_GRACE` | `60s` | 节点失联后调用该节点实例返回可重试 `instance_offline` 的离线宽限期 |
| `--cluster-store-grace` | `MESHCALL_ROUTER_CLUSTER_STORE_GRACE` | `5m` | etcd 不可达期间，本地缓存的临时范围令牌与隧道仍可认证新连接的存储中断宽限期 |
| `--cluster-public-url` | `MESHCALL_ROUTER_CLUSTER_PUBLIC_URL` | `""` | 通过 `meshcall.router.v1.Endpoints/list` 对外通告的 `ws://` 或 `wss://` 地址（可重复或逗号分隔） |

**仅环境变量配置项**（无对应命令行标志）：`MESHCALL_ROUTER_AUTH`（内联鉴权 JSON）、`MESHCALL_ROUTER_CLUSTER_KEY`（内联集群链路密钥）、`MESHCALL_ROUTER_CLUSTER_ETCD_USERNAME` 与 `MESHCALL_ROUTER_CLUSTER_ETCD_PASSWORD`。

### `meshcall` CLI 参考（全部 7 个子命令）

全局标志（可置于子命令之前或之后）：`--router URL`（默认 `MESHCALL_ROUTER_URL` 或 `ws://127.0.0.1:8765`）、`--auth user:pass`（Basic 认证）、`--token T`（API Key `mk_` 或临时范围令牌；拒绝 `mtun_`）、`--tunnel C`（隧道凭据 `mtun_`；与 `--auth`、`--token` 互斥）、`--json`（机器可读输出）与 `--timeout D`（默认 `30s`）。

| 子命令 | 用途与关键标志 |
| --- | --- |
| `router inspect [service]` | 查看已注册服务、实例、熔断/排空状态、方法签名、当前账号的隧道与令牌以及集群拓扑（指定服务名时输出契约详情） |
| `call svc.method ['{json}']` | 调用一元、流式或双向流方法（`--metadata k=v`、`--idempotency-key K`、`--idle-timeout D`、`--instance ID`、`--stdin`、`--http`）。**遇到 `mtun_e2e.` 端到端隧道凭据时直接拒绝发送未加密载荷**（`router inspect` 仍可用） |
| `token renew TOKEN_ID --ttl D` | 延长临时范围令牌的有效期（如 `720h`），不轮换密钥也不中断已有连接 |
| `generate <contract.json\|module:Class> --output PATH` | 为全部 5 个目标语言生成强类型客户端：`--language python\|typescript\|go\|swift\|kotlin`（支持 `--single-file`、`--service`、`--class-name`、`--package-name`、`--package-version`、`--runtime-import`、`--runtime-version`、`--meshcall-requirement`） |
| `export module:Class --output contract.json` | 将 Python 服务导出为跨语言可移植契约 `.meshcall.json` |
| `init [dir]` | 在项目中安装内嵌的 MeshCall 编码助手 Skill（`--agent universal\|claude\|cursor\|copilot\|windsurf\|all`、`--force`） |
| `version` | 打印 `meshcall <version>` 并退出 |

**退出码**：`0` 表示成功；`1` 表示 RPC 或运行期失败（设置 `--json` 时向 stderr 输出结构化 JSON）；`2` 表示用法、标志或参数错误。

完整的 Router 运维规范、Prometheus 指标清单、集群高可用机制与全量参数说明，见 [Router 架构与运维参考](../docs/zh-CN/router.md#cli-与标志全量参考)。
<!-- /mc:block -->

<!-- mc:block id="pkg.router.auth-tunnels-builtin" -->
## 鉴权、关闭码与内置服务

### 账号与 ACL 权限配置

通过 `--auth-file /path/to/router-auth.json`、`MESHCALL_ROUTER_AUTH_FILE` 或内联 `MESHCALL_ROUTER_AUTH` 启用鉴权（同时设置文件与 `MESHCALL_ROUTER_AUTH` 会导致启动失败）。未提供鉴权配置时，Router 运行在开发模式，`AuthService` 无法签发令牌。

鉴权文档可配置 `users`、`api_keys`、`jwt_issuers` 或任意组合——**要求 `users` + `api_keys` + `jwt_issuers` 合计至少有 1 条记录**（仅配置 `api_keys` 或仅配置 `jwt_issuers` 均合法）。未携带凭据的连接对应保留用户 `anonymous`（仅允许 `roles: ["client"]`，不可设置 `password_hash` 或 `register`，默认无任何调用权限），受 `--max-anonymous-connections` 限制。

使用内置辅助子命令生成凭据：

```bash
# 生成加盐 PBKDF2-HMAC-SHA256 密码哈希（从 stdin 读取密码）
python3 -c 'import getpass,sys; sys.stdout.write(getpass.getpass("Password: "))' \
  | ./meshcall-router/bin/meshcall-router hash-password

# 向 stdout 打印一次 mk_ API Key，向 stderr 打印对应的 SHA-256 api_keys 配置条目
./meshcall-router/bin/meshcall-router new-api-key billing-worker

# 向 stdout 打印 32 字节 Ed25519 私钥种子（base64url），向 stderr 打印对应的 jwt_issuers 配置条目
./meshcall-router/bin/meshcall-router new-jwt-key k1 aa-control
```

凭据必须通过 HTTP `Authorization` 请求头（或浏览器 WebSocket 的 `hello` 帧）传输，严禁出现在 URL 查询字符串或命令行参数中。`meshcall-router` 自身仅提供明文 WebSocket 与 HTTP；公网或跨机部署请前置 TLS 反向代理提供 `wss://` / `https://`，并为流式调用关闭代理响应缓冲。

### WebSocket 关闭码

| 关闭码 | 触发条件 | 说明 |
| --- | --- | --- |
| `4401` | 凭据无效、已过期或已吊销 | 适用时附带结构化原因 `tunnel_revoked`、`tunnel_closed`、`key_changed` 或 `token_revoked` |
| `4403` | 握手阶段权限不足（如不允许该角色） | 不可重试 |
| `4429` | 触发临时连接或认证速率限制 | 可重试 |
| `4503` | 临时鉴权/存储不可用，或 `instance_id_held`（旧实例排空中或集群隔离驱逐中） | 可重试 |
| `1008` | 协议或策略违规（`policy_violation`、非法/越权帧、注册冲突） | 不可重试 |
| `1001` | Router 优雅停机（`going away`） | 客户端重连或故障转移 |

### 内置 Router 服务

| 服务名 | 方法 | 用途 |
| --- | --- | --- |
| `meshcall.router.v1.Registry` | `list`、`describe`、`describe_instance` | 查询已注册服务、单实例视图（`describe_instance`）、在线实例、熔断/排空状态及保留的最宽 JSON 契约 |
| `meshcall.router.v1.AuthService` | `whoami`、`issue_token`、`renew_token`、`list_tokens`、`revoke_token`、`revoke_principal` | 调用方身份自检、临时范围令牌生命周期管理（含 `principal` 注入）与按需 JWT 主体吊销 |
| `meshcall.router.v1.TunnelService` | `open`、`revoke`、`list` | 开启（支持可选 `intersect_scopes`）、撤销与列出（支持按 `instance_id` / `principal` 过滤）实例级隧道（配合实例侧 `meshcall.router.v1.TunnelHost`） |
| `meshcall.router.v1.Endpoints` | `list` | 通告集群边缘节点地址（`--cluster-public-url`），驱动客户端与服务端自动故障转移 |

完整配置 Schema 与错误规则见 [账号、API Key 与 ACL 权限配置](../docs/zh-CN/router.md#账号api-key-与-acl-权限配置) 与 [错误码与连接关闭码](../docs/zh-CN/protocol.md#错误码与连接关闭码)。
<!-- /mc:block -->

<!-- mc:block id="pkg.router.docker-prod" -->
## Docker 与生产生命周期

### Docker 运行方式

`Dockerfile` 构建基于 `FROM scratch` 的极简镜像，仅包含静态编译的 `meshcall-router`（`CGO_ENABLED=0`），以非 root UID/GID `65532` 运行，默认 `CMD ["--host", "0.0.0.0", "--port", "8765"]` 并暴露端口 `8765`。挂载鉴权、TLS 或集群密钥文件时，需确保 UID/GID `65532` 具备读取权限。

通过绑定挂载配置：

```bash
docker build -t meshcall-router ./meshcall-router
docker run --rm -p 127.0.0.1:8765:8765 \
  --mount type=bind,src=/absolute/path/router-auth.json,dst=/config/auth.json,readonly \
  meshcall-router --host 0.0.0.0 --port 8765 --auth-file /config/auth.json
```

纯环境变量配置（无需挂载文件）：

```bash
docker run --rm -p 127.0.0.1:8765:8765 \
  -e MESHCALL_ROUTER_HOST=0.0.0.0 \
  -e MESHCALL_ROUTER_PORT=8765 \
  -e MESHCALL_ROUTER_AUTH="$(cat router-auth.json)" \
  meshcall-router
```

### 健康探针（`/healthz` 与 `/readyz`）

两个探针均无需凭据，也不会暴露任何已注册服务信息。

| 端点 | 正常响应 | 排空或降级响应 |
| --- | --- | --- |
| `GET /healthz` | `200` `{"status":"ok"}` | 进程存活期间始终返回 `200` |
| `GET /readyz` | `200` `{"status":"ready"}`（单机）或 `{"status":"ready","cluster_store":"up"}`（集群） | 排空期间返回 `503` `{"status":"stopping"}`；集群模式下 etcd 中断时保持 `200` 并返回 `{"status":"ready","cluster_store":"unavailable"}`，避免负载均衡器摘除节点切断已有连接 |

### `SIGTERM` / `SIGINT` 优雅排空语义

收到 `SIGTERM` 或 `SIGINT` 时，`meshcall-router` 先执行排空再退出：

1. `/readyz` 立即返回 `503`（`{"status":"stopping"}`）。
2. 新的 WebSocket 升级与 HTTP 调用均收到 HTTP `503`。
3. 已有连接上新发起的 `call.open` 以可重试的 `unavailable`（`router_draining`）失败。
4. 空闲连接立即以 WebSocket `1001` 关闭；忙碌连接在最后一条进行中调用完成后关闭。
5. 超过 `--shutdown-timeout`（默认 `10s`；`0` 表示不等待）仍未结束的调用以可重试的 `unavailable`（`router_shutdown`）终止，对应服务实例收到 `call.cancel`。
6. 再次收到信号将跳过剩余等待并立即退出。由 `--shutdown-on-stdin-close` 托管的子进程 Router 在 stdin 关闭时立即终止。

详见 [`Router` 优雅停机](../docs/zh-CN/protocol.md#router-优雅停机)、[Prometheus 指标](../docs/zh-CN/router.md#prometheus-指标) 与 [Router 集群高可用](../docs/zh-CN/router.md#router-集群高可用)。
<!-- /mc:block -->

<!-- mc:block id="pkg.router.verify-links" -->
## 验证与相关文档

在仓库根目录运行静态检查与启用竞态检测的 Go 测试套件：

```bash
go -C meshcall-router vet ./...
go -C meshcall-router test -race ./...
```

Go 测试套件覆盖调用所有权、路由清理、身份认证、权限范围委托、令牌过期与吊销、隧道、集群高可用与隔离驱逐、发送队列公平调度、粘性路由规范化、HTTP v1 网关以及套接字清理。Python、TypeScript、Go、Swift 与 JVM 测试套件均复用同一个可执行文件；CI 仅构建一次并将同一产物分发给各语言任务。

- [MeshCall 概览](../README.zh-CN.md)
- [Router 架构与运维参考](../docs/zh-CN/router.md)
- [协议规范](../docs/zh-CN/protocol.md)
- [运行时架构设计](../docs/zh-CN/architecture.md)
- [开发者指南](../docs/zh-CN/guide.md)
<!-- /mc:block -->
