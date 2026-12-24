<!-- mc:block id="pkg.ts.overview" -->
# meshcall (TypeScript SDK)

[English](./README.md) | **简体中文**

面向 Node.js、浏览器、Deno、Bun 与边缘运行时的异步强类型流式 RPC 框架。服务使用 `@service` 类与 Zod v4 schema 定义契约（`z` 已重新导出），通过 `Mesh` 注册到独立 Go `Router`，并与 Python、Go、Swift 与 Kotlin/JVM 对端无缝互操作。

| 能力维度 | `meshcall`（TypeScript） |
| --- | --- |
| **最低运行时** | Node `>= 20`（ESM、`zod ^4`、TypeScript 5+ TC39 装饰器）+ 现代浏览器 / Deno / Bun / 边缘运行时 |
| **角色** | 全栈 Node 运行时（Client + Server + `LocalRouter`）+ 浏览器 `meshcall/web` 客户端与 `wss://` 服务端（`WebMeshCallServer`） |
| **子路径导出** | `meshcall`（`.`）、`meshcall/web`（`./web`，零 Node 依赖）、`meshcall/otel`（`./otel`）、`meshcall/cordis`（`./cordis`）、`meshcall/cordis/web`（`./cordis/web`，零 Node 依赖） |
| **传输协议** | Node：`ws(s)://`、`http(s)://`、`unix://`、`pipe://`、Direct 直连模式（`MeshCallServer`）；Web：`ws(s)://`（Client + Server）、`http(s)://`（Client） |
| **安全与高可用** | 隧道、端到端加密（基于 WebCrypto 的 `Noise_NK_25519_AESGCM_SHA256` / `Noise_IK_25519_AESGCM_SHA256` / `Noise_IKpsk2_25519_AESGCM_SHA256`）、`CredentialSource`、集群 `meshcall.router.v1.Endpoints/list` 故障转移 |
| **代码生成** | `meshcall generate --language typescript`（同时支持 `python`、`go`、`swift`、`kotlin`） |
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.install" -->
## 安装

要求 **Node `>= 20`** 且启用 ESM（`"type": "module"`）。

```bash
yarn add meshcall zod
# 或：npm install meshcall zod

# OpenTelemetry（meshcall/otel）的可选 peer dependency：
yarn add @opentelemetry/api

# Cordis v4 集成（meshcall/cordis、meshcall/cordis/web）的可选 peer dependency：
yarn add cordis
```

- `meshcall` 重新导出了 `zod`（`^4`）的 `z`，保证只存在一份 Zod 实例；`@opentelemetry/api`（`^1.4.0`）为可选依赖（仅导入 `meshcall/otel` 时需要），`cordis`（`>=4.0.0-rc.0`）同样为可选依赖（仅导入 `meshcall/cordis` / `meshcall/cordis/web` 时需要）。
- 装饰器为 **TC39 标准装饰器**：TypeScript 5+ 无需额外编译选项，**切勿**开启 `experimentalDecorators`。
- **`await using` 运行时注意事项**：显式资源管理语法（`await using`）在 **Node 24+** 原生支持。在 **Node 20–22** 上，请改用 `try` / `finally`（`await mesh.close()`、`await server.close()`），或由 TypeScript 对 `using` 声明进行降级编译。
- 安装 `meshcall` 会自动拉取匹配当前平台的可选包 `meshcall-router-<os>-<cpu>`，内含预编译的 `meshcall-router` 与 `meshcall` CLI 二进制（无需 Go 工具链）。若当前平台无可选二进制包，运行一次 `npx meshcall router install`，或通过 `MESHCALL_ROUTER_BINARY` 指定二进制路径。

如果项目中使用 AI 编程助手，只需安装一次官方 Agent 技能：

```bash
npx meshcall init                  # 默认生成：.agents/skills/meshcall/SKILL.md + AGENTS.md
npx meshcall init --agent claude   # 可选目标：claude | cursor | copilot | windsurf | all
```
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.service-di" -->
## 定义服务、依赖注入与托管运行

服务就是一个 `@service` 类，方法通过 `@query`、`@mutates` 与 `@stream` 声明，并用 Zod schema 描述输入与输出。

```typescript
import {
  dependency,
  LocalRouter,
  Mesh,
  meta,
  mutates,
  query,
  service,
  stream,
  z,
  type DuplexChannel,
  type RpcContext,
} from "meshcall";

const Message = z.object({ text: z.string() }).meta({ id: "Message" });

const authorization = meta("authorization");
const currentUser = dependency(
  (header: string | undefined) => (header ?? "").replace(/^Bearer\s+/u, ""),
  { inject: [authorization] },
);

@service("chat.v1.Chat", {
  description: "Chat sessions.",
  balance: { kind: "sticky", key: "request.session_id" },
})
class Chat {
  @query({
    description: "Read a session's latest message.",
    input: { session_id: z.string() },
    output: Message,
  })
  async lastMessage(session_id: string) {
    return { text: `last message in ${session_id}` };
  }

  @mutates({
    description: "Append a message and return the reply.",
    idempotent: true,
    input: { session_id: z.string(), text: z.string() },
    output: Message,
    inject: [currentUser],
  })
  async send(session_id: string, text: string, user: string, ctx: RpcContext) {
    ctx.logger.info("session=%s user=%s", session_id, user);
    return { text: `${user}: ${text}` };
  }

  @stream({
    description: "Stream replies as they arrive.",
    input: { session_id: z.string(), limit: z.int().min(1).max(100).default(20) },
    output: Message,
  })
  async *watch(session_id: string, limit: number) {
    for (let i = 0; i < limit; i += 1) {
      yield { text: `${session_id} #${i}` };
    }
  }

  @mutates({
    description: "Store a stream of messages.",
    idempotent: true,
    input: { session_id: z.string() },
    streamInput: Message,
    output: Message,
  })
  async ingest(session_id: string, items: AsyncIterable<{ text: string }>) {
    let count = 0;
    for await (const _ of items) count += 1;
    return { text: `${session_id}: ingested ${count}` };
  }

  @mutates({
    description: "Bidirectional conversation.",
    reason: "Interactive token-by-token echo requires full duplex.",
    input: { session_id: z.string() },
    streamInput: Message,
    streamOutput: Message,
  })
  async converse(session_id: string, channel: DuplexChannel<{ text: string }, { text: string }>) {
    for await (const item of channel) {
      await channel.send({ text: `${session_id}: ${item.text}` });
    }
  }
}
```

### 调用形态、依赖注入与 `normalizeNullOptionals`

- **全部 4 种调用形态**：
  - `@query` 声明纯读取（`readOnly: true`、`idempotent: true`）。
  - `@mutates` 声明修改状态的一元调用、客户端流（`streamInput`）或双向流方法（未传 `idempotent: true` 时默认为 `destructive: true`）。
  - `@stream` 声明服务端流（产出 `output` 条目的 `async *` 生成器）。
  - **双向流（`duplex`）** 是受限的最后手段：在 `@mutates` 上同时指定 **`streamInput`**、**`streamOutput`** 与 **`reason`**（装饰器上**没有** `channel` 键），处理函数接收 `DuplexChannel<In, Out>`。双向流不重试、不去重，且拒绝 `idempotencyKey`。
- **严格模式**：设置 `MESHCALL_STRICT=1`（或在 `mesh.mount(...)` / `mesh.serve(...)` 中传 `strict: true`），遇到契约告警（`W001`–`W006`）会立即失败。也可以在代码中调用 `contractWarnings(service)` 或 `lintService(service)`。
- **依赖注入与区分大小写的 `meta()`**：
  - 在装饰器的 `inject` 数组中列出 `meta(key, { required, default, schema })` 与 `dependency(provider, { inject })`，解析结果按顺序注入在业务参数之后、`RpcContext` 之前。生成器 provider（`function*` / `async function*`）会在调用结束时执行 `finally` 块。
  - **跨运行时差异**：TypeScript 的 `meta(key)` 通过 `context.metadata[key]` 做**区分大小写的精确匹配**（与 Python、Go 的大小写不敏感匹配不同）。缺失或非法的必填头会抛出 `InvalidArgumentError`（`reason: "missing_metadata"` 或 `"invalid_metadata"`）。
- **可选非空字段输入（`normalizeNullOptionals`）**：TypeScript 服务端会将 Zod `.optional()` / `.default(...)`（非可空）输入字段上的 `null` 视同未传，从而兼容将未设字段序列化为 `null` 的 Python / Go 客户端；`.nullable()`、`.nullish()` 以及必填非空字段保持原有严格语义。

### 挂载、托管与 `LocalRouter`

```typescript
const router = await LocalRouter.start({ port: 0 });
const mesh = new Mesh(router);
mesh.mount(new Chat(), { instanceId: "chat-1", maxInflight: 64, strict: true });

const server = await mesh.startServing({ drainTimeoutMs: 30_000 });
try {
  console.log(`serving on ${server.url}`);
  // ...
} finally {
  await mesh.drain();      // 排空在途调用并注销服务
  await mesh.close();      // 关闭客户端传输与自有 LocalRouter
  await router.stop();
}
```

- **`mesh.mount(...services, options?)`** 在本地挂载 `@service` 实例（无 I/O），接受 `MountOptions`（`instanceId`、`maxInflight`、`strict`、`interceptors`、`drainTimeoutMs`、`acceptTunnels`、`onTunnelClosed`、`e2ePrivateKey`、`requireE2E`、`requireE2EPeer`、`authorizeE2EPeer`、`e2ePairingPsk`）。
- **`await mesh.startServing(options?)`** 在后台启动托管并返回 `RunningServer`（`.url`、`.instanceId`、`.close()`）；**`await mesh.serve(options?)`** 阻塞直到收到 `SIGINT` / `SIGTERM`，随后排空并关闭；**`await mesh.drain(timeoutMs?)`** 可显式排空。
- **`LocalRouter.start(options)`** 管理本地 `meshcall-router` 子进程，支持 `host`、`port`、`unixPath`、`pipe`、`maxFrameSize`（默认且最大 `64 MiB`）、`outboxSize`（不得小于 `maxFrameSize`）、`maxConnections`、`binaryPath`、`authFile`、`metricsListen`、`httpCorsOrigins`、`httpDefaultTimeoutMs`、`startupTimeoutMs`（`10_000`）与 `shutdownTimeoutMs`（`5_000`）。
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.client-codegen" -->
## 生成强类型客户端与 CLI 探测

先将 TypeScript 服务导出为跨语言可移植契约 `.meshcall.json`，再使用 `meshcall generate` 为**全部 5 种目标语言**（`typescript`、`python`、`go`、`swift`、`kotlin`）生成强类型客户端：

```typescript
import { writeContract } from "meshcall";
import { Chat } from "./service.js";

await writeContract([Chat], "service.meshcall.json");
```

```bash
# meshcall generate 只接受 .meshcall.json 契约文件（或 Python module:Class），
# 不能直接传入 .ts 源文件。
npx meshcall generate service.meshcall.json --language typescript --output generated/chat-ts
npx meshcall generate service.meshcall.json --language python --output generated/chat-py
npx meshcall generate service.meshcall.json --language go --output internal/chatclient
npx meshcall generate service.meshcall.json --language swift --output Sources/ChatClient
npx meshcall generate service.meshcall.json --language kotlin --output src/main/kotlin/chat
```

### 通过生成客户端发起调用

```typescript
import { Mesh, Router } from "meshcall";
import { ActorClient } from "meshcall-actor-v1-actor-client";
import { ChatClient } from "meshcall-chat-v1-chat-client";

const mesh = await Mesh.connect(new Router()); // 读取 MESHCALL_ROUTER_URL 或默认 ws://127.0.0.1:8765
try {
  const chat = new ChatClient(mesh); // 共享 Mesh 连接

  // 通过 .withOptions(...) 或末尾 options 参数传入单次调用选项：
  const reply = await chat
    .withOptions({ timeoutMs: 5_000, metadata: { "x-caller-id": "cli" } })
    .send("s1", "hello", { idempotencyKey: "send-s1-1" });
  console.log(reply.text);

  // 定向服务在客户端构造期绑定实例 ID：
  const actor = new ActorClient(mesh, "a");
  console.log(await actor.status());
} finally {
  await mesh.close();
}
```

- 生成客户端面向 `MeshCallRpc` 接口（同时兼容 `meshcall` 与 `meshcall/web` 的 `Mesh`），并依据内嵌 JSON Schema 校验响应数据。
- 对于 `@service(..., { targeted: true })` 的定向服务，生成客户端在构造期绑定实例（`new ActorClient(mesh, "a")`），定向方法的单次选项中省略 `instance`。

### 命令行在线探测与调用

```bash
npx meshcall router inspect --router ws://127.0.0.1:8765
npx meshcall call chat.v1.Chat.lastMessage '{"session_id": "s1"}'
```
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.transports-failover" -->
## 传输协议、浏览器运行时（`meshcall/web`）与集群故障转移

无参 `new Router()` 会读取 `MESHCALL_ROUTER_URL`，未设置时回退到 `ws://127.0.0.1:8765`。传入 URL 数组（`new Router(["ws://a:8765", "ws://b:8765"])`）即可配置静态故障转移列表。

| 传输协议与入口 | 服务端挂载 / 托管 | 双向流 | 集群 `Endpoints/list` 故障转移 | 说明与边界 |
| --- | --- | --- | --- | --- |
| **Node `meshcall` — `ws(s)://`** | 支持（`MeshCallServer`） | 支持 | Client + Server | 完整能力 |
| **Node `meshcall` — `unix://` / `pipe://`** | 支持 | 支持 | 不适用（本地监听） | `{ unixPath }`（Linux / macOS / FreeBSD）或 `{ pipe }`（Windows） |
| **Node `meshcall` — `http(s)://`** | 不支持（`mesh.mount()` 抛 `TypeError`） | 不支持（`method_not_found`，`reason: "duplex_over_http"`） | 不支持 | 支持一元重试、服务端/客户端流与内置 `Router` 服务；**跳过客户端 `interceptors`** |
| **Node `meshcall` — Direct 直连模式** | 支持（`new MeshCallServer({ services, host, port })`） | 支持 | 不适用 | 不经 `Router` 的点对点 WebSocket；服务端默认空闲超时 `idleTimeoutMs: 45_000`（`45s`） |
| **浏览器 `meshcall/web` — `ws(s)://`** | 支持（`mesh.mount(...)` + `mesh.startServing()`，基于 `WebMeshCallServer`） | 支持 | **仅服务端（`WebMeshCallServer`）支持；`WebSocketTransport` 客户端仅用静态 URL 列表** | 零 Node 依赖；凭据随 `hello.authorization` 发送；支持隧道与 E2E |
| **浏览器 `meshcall/web` — `http(s)://`** | 不支持（`mesh.startServing()` 抛 `TypeError`） | 不支持（`method_not_found`，`reason: "duplex_over_http"`） | 不支持 | 基于 `fetch` 的 HTTP v1；跨域需要 `Router` 配置 `--http-cors-origin` |

### 浏览器与边缘运行时（`meshcall/web`）

`meshcall/web` 不含任何 Node 依赖，可直接在浏览器、Deno、Bun 与边缘运行时中运行。

```typescript
import { Mesh, Router, query, service, z } from "meshcall/web";
import { ChatClient } from "meshcall-chat-v1-chat-client";

// 1. 客户端：wss:// 支持全部 4 种调用形态、隧道与 E2E；https:// 走 HTTP v1：
const mesh = new Mesh(new Router("wss://router.example"), { token: "mt_…" });
const chat = new ChatClient(mesh);
const reply = await chat.withOptions({ timeoutMs: 5_000 }).lastMessage("s1");

// 2. 在浏览器内通过 wss:// 托管 @service（WebMeshCallServer）：
const Status = z.object({ ready: z.boolean() }).meta({ id: "Status" });

@service("browser.v1.Tab", { description: "In-browser worker service." })
class Tab {
  @query({ description: "Report tab readiness.", input: {}, output: Status })
  async ping() {
    return { ready: true };
  }
}

mesh.mount(new Tab(), { instanceId: "tab-1" });
const running = await mesh.startServing(); // WebRunningServer
```

- **`meshcall/web` 禁止 `{ credentials }`**：传入 `{ credentials }` 会直接抛出 `TypeError`（账号凭据应留在服务端；浏览器侧请使用 `{ token }` 或 `{ tunnel }`）。
- **自定义运行时实现**：可在 `MeshWebOptions` 中传入自定义 `{ WebSocket }` 或 `{ fetch }` 覆盖全局实现。

### 集群故障转移（`Endpoints/list`）语义

在支持的运行时角色（Node `MeshCallClient`、Node `MeshCallServer` 以及 `meshcall/web` 的 `WebMeshCallServer`）上，对端会周期性查询 `meshcall.router.v1.Endpoints/list`：

- `refresh_after_seconds` 仅做下限钳制 `>= 1s`（无上限；默认 `60s`）。
- `wss://` 对端**绝不降级**到发现列表中的 `ws://` 地址。
- 断线重连严格按以下顺序尝试：**发现的其他集群边缘节点优先 → 其他静态配置地址 → 当前失败端点垫底**。
- `meshcall/web` 的 `WebSocketTransport` 客户端**不调用** `Endpoints/list`，仅在传给 `new Router([...])` 的静态 URL 列表之间故障转移。

详见[协议规范 — 集群端点发现](../docs/zh-CN/protocol.md#集群端点发现)。
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.auth-tunnels-e2e" -->
## 鉴权、内置服务、隧道与端到端加密

### 静态凭据与动态凭据源（`CredentialSource`）

向 `new Mesh(router, options)` 传入 `token`、`credentials`（仅 Node）或 `tunnel` 之一：

- **静态凭据**：`{ token: "mk_..." }`、`{ credentials: RouterCredentials.bearer("mk_...") }` 或 `{ credentials: RouterCredentials.basic("admin", password) }`。
- **动态凭据源（`CredentialSource`）**：向 `token` 或 `tunnel` 传入 `() => string | Promise<string>`（Node `meshcall` 与 `meshcall/web` 均支持）。运行时会在每次建连、注册或 HTTP 请求前调用它，并在收到 `Router` 的 `401` 或 `4401` 拒绝后重新获取。
  - 若凭据源抛错或返回 `""`，本次尝试以可重试的 `UnavailableError`（`reason: "credential_source"`）失败。
  - 若凭据源返回与配置不匹配的凭据类型（例如 `token` 凭据源返回了 `mtun_` 隧道凭据，或固定 `e2eKey` 时返回了明文 `mtun_` 凭据），运行时抛出不可重试的 `CredentialSourceError`。

### `Mesh` 内置 `Router` 客户端

`meshcall` 与 `meshcall/web` 均内置三个强类型子客户端：

- **`mesh.registry`**（`meshcall.router.v1.Registry`）：`await mesh.registry.list()`、`await mesh.registry.describe(service)`、`await mesh.registry.describeInstance(instanceId)`。
- **`mesh.auth`**（`meshcall.router.v1.AuthService`）：
  - `await mesh.auth.whoami()`
  - `await mesh.auth.issueToken(scopes, ttlSeconds = 900, { principal }?)` —— 指定 `principal` 时，`Router` 会注入 `meshcall-token-principal`，服务端处理函数通过 `ctx.tokenPrincipal` 读取。
  - `await mesh.auth.renewToken(tokenId, ttlSeconds)` —— 已过期、已吊销或未知的令牌会以 `InvalidArgumentError`（`reason: "token_expired"`）拒绝。
  - `await mesh.auth.listTokens()`
  - `await mesh.auth.revokeToken(tokenId)`
- **`mesh.tunnels`**（`meshcall.router.v1.TunnelService`）：
  - `await mesh.tunnels.open({ instance, scopes, principal, ttlSeconds, maxConnections, e2eKey, intersectScopes })`
  - `await mesh.tunnels.revoke(tunnelId)`
  - `await mesh.tunnels.list({ instance?, principal? })`

### 隧道与端到端加密（WebCrypto）

端到端加密隧道基于标准 WebCrypto（`crypto.subtle` + X25519 + AES-GCM），无需安装额外依赖包，Node `meshcall` 与浏览器 `meshcall/web`（安全上下文）共享同一套实现。密钥与 PSK 为 32 字节无填充 base64url 字符串，通过 `await generateE2EKey()`（`E2EKeyPair`）、`await e2ePublicKey(privateKey)` 与 `generateE2EPsk()` 生成。

```typescript
import {
  generateE2EKey,
  generateE2EPsk,
  Mesh,
  Router,
  type E2EIdentity,
  type E2EPairing,
  type E2EPeer,
} from "meshcall";

// 1. 服务端实例持有静态 X25519 私钥，并在 mount(...) 中启用隧道与 E2E 策略
const serverKeys = await generateE2EKey();
const pairing: E2EPairing = { id: "pair-1", psk: generateE2EPsk() };
const trustedClients = new Set<string>();

serverMesh.mount(new Chat(), {
  instanceId: "worker-1",
  acceptTunnels: true,
  onTunnelClosed: (closed) => console.log("tunnel closed:", closed.tunnelId, closed.reason),
  e2ePrivateKey: serverKeys.privateKey,
  requireE2E: true,
  requireE2EPeer: true,
  authorizeE2EPeer: (peer: E2EPeer) => {
    if (peer.pairingId === pairing.id && peer.peerKey !== undefined) {
      trustedClients.add(peer.peerKey);
      return true;
    }
    return peer.peerKey !== undefined && trustedClients.has(peer.peerKey);
  },
  e2ePairingPsk: (id) => (id === pairing.id ? pairing.psk : undefined),
});

// 2. 签发方打开隧道并固定实例公钥
const opened = await issuerMesh.tunnels.open({
  instance: "worker-1",
  scopes: ["chat.v1.Chat"],
  principal: "alice",
  e2eKey: serverKeys.publicKey,
});

// 3. 客户端连接：省略 e2eIdentity 走 NK；不带 pairing 走 IK；首次配对带 pairing 走 IKpsk2
const clientKeys = await generateE2EKey();
const e2eIdentity: E2EIdentity = {
  privateKey: clientKeys.privateKey,
  instanceId: "worker-1",
  pairing,
};
const clientMesh = await Mesh.connect(new Router("wss://router.example"), {
  tunnel: opened.credential,
  e2eKey: serverKeys.publicKey,
  e2eIdentity,
});
```

- **处理函数上下文**：经隧道到达的调用填充 `ctx.tunnel`（`id`、`principal`、`scopes`、`sealed`），加密封装调用同时填充 `ctx.e2e`（`E2EPeer`：`protocol`、`session`、`tunnel`、`peerKey`、`pairingId`）。
- **生命周期与错误契约**：
  - 传入 `mtun_e2e.` 凭据却未传 `e2eKey`（或在 HTTP `Router` 上传入 `e2eKey`）会在发送任何帧前抛出 `TypeError`。
  - 未知、已消耗或过期的 `pairing_id` 返回 `UnauthenticatedError`（`reason: "pairing_unknown"`），与 PSK 错误、密钥不匹配或客户端被拒（`reason: "e2e_handshake_failed"`）明确区分。
  - 若服务端丢失了 E2E 会话，调用返回 `UnauthenticatedError`（`reason: "e2e_session_unknown"`）；客户端会自动断链并重新握手一次。
  - 调用开启 `requireE2EPeer: true` 的服务但未通过客户端认证时，返回 `PermissionDeniedError`（`reason: "e2e_peer_required"`）。

详见[协议规范 — 隧道](../docs/zh-CN/protocol.md#隧道)与[端到端加密](../docs/zh-CN/protocol.md#端到端加密)。
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.errors-policies" -->
## 错误层级、策略默认值、拦截器与 OpenTelemetry

### 错误层级

所有 RPC 错误继承自 `MeshCallError`，提供 `.code`、`.message`、`.retryable`、`.details`、`.source`（`"client"` | `"router"` | `"server"`）与 `.reason`。协议错误码导出在 `ErrorCode` 上。

| 错误类 | `ErrorCode` / 基类 | 关键属性与说明 |
| --- | --- | --- |
| `InvalidArgumentError` | `invalid_argument` | `.violations: Violation[]`（含 `path`、`code`、`message`，不回显输入值） |
| `MethodNotFoundError` | `method_not_found` | 服务/方法不存在，或 `reason: "duplex_over_http"` |
| `UnauthenticatedError` | `unauthenticated` | 鉴权失败、关闭码 `4401`、`pairing_unknown`、`e2e_handshake_failed`、`e2e_session_unknown` |
| `PermissionDeniedError` | `permission_denied` | ACL / 范围拒绝、关闭码 `1008`（`policy_violation`）、`tunnel_rejected`、`e2e_peer_required` |
| `DeadlineExceededError` | `deadline_exceeded` | 调用超时或流空闲超时（`reason: "idle"`） |
| `CallCancelledError` | `cancelled` | RPC 取消（包括触发 `CallOptions.signal` 中止） |
| `UnavailableError` | `unavailable` | 断链、无可用实例、`credential_source`、`instance_offline`（通常 `retryable: true`） |
| `ResourceExhaustedError` | `resource_exhausted` | `overloaded`、`frame_too_large`、`flow_control_violation`、限流 |
| `ProtocolError` | `protocol_error` | 非法帧或客户端响应 Schema 校验失败 |
| `InternalError` | `internal` | 服务端未捕获异常，或服务端输出违反自身契约 |
| `CredentialSourceError` | `TypeError` | `CredentialSource` 返回了不匹配的凭据类型；**绝不重试** |

### `MeshOptions`、`ServeOptions` 与 `CallOptions` 默认值

| 选项 / 策略 | 默认值 | 说明 |
| --- | --- | --- |
| `pingIntervalMs` / `pingTimeoutMs` | `15_000`（`15s`）/ `10_000`（`10s`） | 传 `pingIntervalMs: null` 可关闭心跳保活 |
| `handshakeTimeoutMs` | `10_000`（`10s`） | 客户端与服务端的 WebSocket 握手超时 |
| `deadlineGraceMs` | `max(1000, timeoutMs * 0.1)`（`max(1s, 10%)`） | 客户端超过 `timeoutMs` 后等待对端返回 `deadline_exceeded` 的宽限时间 |
| `drainTimeoutMs` | `30_000`（`30s`） | 在 `ServeOptions` / `MountOptions` / `mesh.drain(timeoutMs)` 上配置 |
| `maxFrameSize` | `64 MiB`（`67108864` 字节） | 同时为 `Router` 上限 |
| `reconnect`（`ReconnectPolicy`） | `enabled: true`、`initialDelayMs: 100`、`maxDelayMs: 30_000`（`30s`）、`multiplier: 2`、`jitter: 0.2`、`maxAttempts: undefined` | 带抖动指数退避；`maxAttempts: undefined` 表示持续重连 |
| `retry`（`RetryPolicy \| false`） | `enabled: true`、`maxAttempts: 3`、`initialDelayMs: 100`、`maxDelayMs: 2_000`（`2s`）、`multiplier: 2`、`jitter: 0.2`、`retryCodes: ["unavailable", "resource_exhausted"]` | 仅限一元调用，且须 `retryable: true` 并满足方法 `idempotent` 或携带 `idempotencyKey` |
| `CallOptions.signal` | `undefined` | 标准 `AbortSignal`；中止时发送 `call.cancel` 并以 `CallCancelledError` 拒绝 |

### 拦截器与 `meshcall/otel`

```typescript
import { Mesh, Router, type ClientInterceptor, type ServerInterceptor } from "meshcall";
import { otelClientInterceptor, otelServerInterceptor } from "meshcall/otel";

const addHeader: ClientInterceptor = async (info, next) => {
  info.options = {
    ...info.options,
    metadata: { ...(info.options.metadata ?? {}), "x-app": "demo" },
  };
  return next(info);
};

const auditServer: ServerInterceptor = async (ctx, _request, next) => next();

const clientMesh = new Mesh(new Router("ws://127.0.0.1:8765"), {
  interceptors: [otelClientInterceptor(), addHeader],
});

const serverMesh = new Mesh(new Router("ws://127.0.0.1:8765"));
serverMesh.mount(new Chat(), {
  interceptors: [otelServerInterceptor(), auditServer],
});
```

- `meshcall/otel` 依赖可选 peer dependency `@opentelemetry/api`（`^1.4.0`），为每次调用生成 `CLIENT` / `SERVER` span（`service/method`）与 `meshcall.calls` / `meshcall.call.duration` 指标，并按 W3C trace context 跨语言传递（与 Python `meshcall.otel` 一致）。未配置 OpenTelemetry SDK 时两者为空操作。
- **拦截器生效边界**：
  - **HTTP 传输（`http://` / `https://`）会跳过 Node `Mesh` 的客户端 `interceptors`**。
  - **`meshcall/web` 仅支持服务端 `interceptors`（`WebMeshCallServer`）**，不运行客户端拦截器。
<!-- /mc:block -->

<!-- mc:block id="pkg.ts.verify-links" -->
## 验证

在 `meshcall-ts/` 目录下运行：

```bash
yarn run check && yarn test
```

## 相关文档

- [仓库总览与快速上手](../README.zh-CN.md)
- [使用指南与场景速查手册](../docs/zh-CN/guide.md)
- [协议规范](../docs/zh-CN/protocol.md)
- [运行时架构](../docs/zh-CN/architecture.md)
- [Router 运维、鉴权与 CLI](../docs/zh-CN/router.md)
<!-- /mc:block -->
