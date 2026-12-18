<!-- mc:block id="pkg.arkts.overview" -->
# MeshCall for HarmonyOS（ArkTS）

[English](./README.md) | **简体中文**

`meshcall-arkts` 是 [MeshCall](../README.zh-CN.md) 面向纯血鸿蒙（HarmonyOS Stage 模型、ArkTS、API 12+）的纯客户端运行时。鸿蒙应用通过单条多路复用 WebSocket 连接 MeshCall `Router`，使用 `meshcall/1` 协议（[`docs/zh-CN/protocol.md`](../docs/zh-CN/protocol.md)）调用 Python、TypeScript 或 Go 服务，在帧格式、错误码、`details` 字段、超时截止、信用流控、隧道、端到端加密与集群故障转移上与其他运行时保持一致。

| 维度 | 规格 |
| --- | --- |
| **目标平台与 SDK** | HarmonyOS `5.0.0(12)`+（`compatibleSdkVersion: 5.0.0(12)`，`targetSdkVersion: 6.0.0(20)`），Stage 模型 HAR（`meshcall-arkts/meshcall`） |
| **语言约束** | 严格 ArkTS（零 `any`/`unknown`、零反射、零运行时代码生成、零第三方密码学或 Schema 依赖） |
| **角色** | 纯客户端（不含服务注册与 `LocalRouter`） |
| **传输** | 基于 `@kit.NetworkKit` 的 `ws://` 与 `wss://`（`HarmonyWebSocket`；凭据经 `hello.authorization` 传递） |
| **安全与高可用** | 原生 `@kit.CryptoArchitectureKit`（`HarmonyCrypto`：X25519 + AES-256-GCM + SHA-256 / HMAC-SHA256）、隧道（`mtun_`）、E2E 加密（`Noise_NK_25519_AESGCM_SHA256`、`Noise_IK_25519_AESGCM_SHA256`、`Noise_IKpsk2_25519_AESGCM_SHA256`）、动态 `CredentialSource`、内置 `registry` / `auth` / `tunnels` 客户端、`meshcall.router.v1.Endpoints/list` 集群发现与故障转移 |
| **代码生成** | `meshcall generate --language arkts`（单文件严格 ArkTS 模型、`JsonCodec<T>` 与强类型 `<Service>Client`） |
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.install" -->
## 安装与引入

`meshcall-arkts/meshcall` 是标准的 HarmonyOS Stage HAR 模块（`oh-package.json5` 包名 `meshcall`，版本 `0.5.2`）。在鸿蒙应用的 `oh-package.json5` 中以本地 HAR 依赖引入：

```json5
{
  "dependencies": {
    "meshcall": "file:../meshcall/meshcall-arkts/meshcall"
  }
}
```

在应用模块的 `src/main/module.json5` 中声明网络权限 `ohos.permission.INTERNET`：

```json5
{
  "module": {
    "requestPermissions": [
      { "name": "ohos.permission.INTERNET" }
    ]
  }
}
```

使用 DevEco Studio 或 HarmonyOS 命令行工具（`ohpm` + `hvigorw`）构建独立 `.har` 产物：

```bash
cd meshcall-arkts
ohpm install --all
hvigorw assembleHar --mode module -p module=meshcall@default -p product=default -p buildMode=release --no-daemon
```
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.client-codegen" -->
## 代码生成与服务调用

从任意 Python `module:Class` 或跨语言 `.meshcall.json` 契约生成单文件严格 ArkTS 客户端：

```bash
uv run meshcall generate my_app.service:Chat --language arkts --output entry/src/main/ets/generated
meshcall generate chat.meshcall.json --language arkts --output entry/src/main/ets/generated/ChatClient.ets
```

在 ArkTS 中导入 `Mesh`、`Router` 与生成客户端。导入 `"meshcall"` 会自动注册 `HarmonyCrypto` 与 `HarmonyWebSocket` 作为默认平台实现：

```typescript
import { CallOptions, Mesh, MeshOptions, Router, RouterCredentials } from "meshcall";
import { ChatClient, Message } from "./generated/ChatClient";

const opts: MeshOptions = new MeshOptions();
opts.credentials = RouterCredentials.bearer(token);
const mesh: Mesh = Mesh.create(Router.fromUrl("wss://router.example.com"), opts);

const chat: ChatClient = new ChatClient(mesh);
const reply: Message = await chat
  .withOptions(CallOptions.DEFAULT.withTimeoutMs(5000))
  .send("s1", "hello from HarmonyOS");

// 消费者驱动背压的服务端流（初始 16 条信用）
const stream = await chat.history("s1");
let item: Message | null = await stream.next();
while (item !== null) {
  console.info(item.text);
  item = await stream.next();
}
```

- **定向服务（Targeted）**：生成客户端在构造期绑定 `instance`（`new WorkerClient(mesh, "w1")`），每次调用自动附带，不可遗漏或误改。
- **双向流禁止 `idempotencyKey`**：`duplex` 调用只接受 `DuplexCallOptions`（编译期剔除 `idempotencyKey`），`Mesh.duplex` 也会剥离从默认选项继承的幂等键。
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.tunnels-e2e" -->
## 隧道、端到端加密与内置客户端

`meshcall-arkts` 基于鸿蒙原生 `@kit.CryptoArchitectureKit`（`X25519`、`AES256|GCM|NoPadding`、`SHA256`、`HMAC`、`createRandom`）完整实现普通隧道（`mtun_`）、服务端认证 E2E（`Noise_NK_25519_AESGCM_SHA256`）、双向认证（`Noise_IK_25519_AESGCM_SHA256`）以及首次配对（`Noise_IKpsk2_25519_AESGCM_SHA256`）：

```typescript
import { E2EIdentity, E2EKeyPair, E2EPairing, Mesh, TunnelGrant } from "meshcall";

const clientPair: E2EKeyPair = await E2EKeyPair.generate();
const grant: TunnelGrant = new TunnelGrant(routerUrl, credential, instanceId, tunnelId, pinnedInstancePubKey);
const identity: E2EIdentity = new E2EIdentity(
  clientPair.privateKey,
  instanceId,
  new E2EPairing(pairingId, pairingPsk),
);
const tunnelMesh: Mesh = Mesh.fromTunnel(grant, identity);
```

- **动态凭据源（`CredentialSource`）**：通过 `MeshOptions.credentialSource` 或 `Mesh.fromTunnelSource(router, source, e2eKey, identity)` 在每次建连前按需拉取令牌/隧道凭据，并在 `4401` 时自动刷新重试一次。
- **内置 Router 客户端**：提供 `mesh.auth.whoami()`、`mesh.tunnels`（`open`、`revoke`、`list`）与 `mesh.registry`（`list`、`describe`）。
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.errors-policies" -->
## 错误、拦截器与策略

- **`MeshCallError`**：暴露 `code`、`message`、`retryable`、`details`（`source`、`reason`、`instanceId`、`attempts`、`violations`）与 `trailers`。静态配置错误在发起 I/O 前同步抛出 `ConfigurationError`（凭据类型不匹配时抛出 `CredentialSourceError`）。
- **内置策略**：`RetryPolicy`（仅限 unary，3 次尝试，`100ms → 2s`，`±20%` 抖动）、`ReconnectPolicy`（`100ms → 30s`，无限重试）、协作式取消 `CallCancelController` / `CallCancelToken` 与洋葱模型 `ClientInterceptor`。
- **前向兼容解码**：生成的 `JsonCodec<T>` 自动忽略响应中的未知字段，严格区分可选省略与必填可空（`null`），并在解码失败时抛出带脱敏 `violations` 的 `protocol_error`（`source: "client"`，`reason: "invalid_response"` 或 `"invalid_output_item"`）。
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.lifecycle-failover" -->
## 生命周期、故障转移与鸿蒙平台说明

- **前后台切换恢复**：在 `UIAbility.onForeground()` 中调用 `await mesh.checkConnection(3000)` 立即探测底层 WebSocket，迅速清理应用后台挂起期间已假死的连接。
- **集群故障转移**：`hello.ack` 后明文调用 `meshcall.router.v1.Endpoints/list`，遵守 `refresh_after_seconds`（下限钳制 `>= 1s`），绝不将 `wss://` 降级为 `ws://`，重连顺序严格遵循「已发现的备用节点 → 其他静态 URL → 刚失败的 URL」。
- **鸿蒙 `@kit.CryptoArchitectureKit` 空明文 AAD 兼容**：鸿蒙原生 `AES256|GCM|NoPadding` 在 `plaintext.length === 0` 时会静默忽略 `GcmParamsSpec.aad`。`HarmonyCrypto` 已透明使用硬件 `AES256|ECB|NoPadding` + 恒定时间 NIST SP 800-38D GHASH 处理空明文 AAD 场景，确保含空载荷的 Noise 握手在所有鸿蒙 API 版本上逐字节互通。
- **鸿蒙 `@kit.NetworkKit` WebSocket `Origin` 端口说明**：鸿蒙底层 `libwebsockets` 默认发送不带端口的 `Origin` 请求头，会导致非默认端口上的同源校验服务端（如 Go `coder/websocket`）以 HTTP `403` 拒绝升级。`HarmonyWebSocket` 已开启 `supportOriginPort: true`（API `26.0.0` 起生效）；在 HarmonyOS API `12`–`25` 设备上，建议通过标准端口（`443`/`80`）、反向代理接入，或在非默认端口 Router 上配置 `--http-cors-origin`。
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.differences" -->
## 与全功能运行时的差异

- 纯客户端：不支持 `@service` 托管、服务端注册或 `LocalRouter`。
- 仅支持 WebSocket（`ws://` / `wss://`）：不支持 HTTP v1、Unix Socket 或 Windows 命名管道。
- `mesh.auth` 仅暴露 `whoami()`（签发/吊销令牌应由服务端签发者完成）。
- 为满足严格 ArkTS 静态检查约束，流消费采用拉取式 `ServerStream.next()` / `collect()` / `forEach()` 与 `ClientInputSource<T>`，不使用 `Symbol.asyncIterator`。
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.verify-links" -->
## 验证

无头验证（无需 DevEco Studio 即可运行；检测到 `hvigorw` 时自动追加构建 HAR）：

```bash
scripts/check.sh arkts
```

该命令执行严格 ArkTS 静态规则扫描、运行时核心与全部 16 个 golden `client.ets` 的严格编译、Noise `NK`/`IK`/`IKpsk2` 与 `e2e_handshakes.json` 测试向量验证，以及针对 `meshcall-conformance env` + Go Fixture 的全部 **42/42 项 `ClientScenarios`** 一致性测试。

真机/模拟器插桩测试（`ohosTest` Hypium，通过 `hdc rport` 实测原生 `@kit.CryptoArchitectureKit` 与 `@kit.NetworkKit` 对接宿主机真实 Go Router）：

```bash
node meshcall-arkts/tests/run-ohos-test.mjs
```

延伸阅读：[协议规范](../docs/zh-CN/protocol.md) · [架构设计](../docs/zh-CN/architecture.md) · [新增纯客户端运行时](../docs/zh-CN/client-runtimes.md)
<!-- /mc:block -->
