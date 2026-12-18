<!-- mc:block id="pkg.arkts.overview" -->
# MeshCall for HarmonyOS (ArkTS)

**English** | [简体中文](./README.zh-CN.md)

`meshcall-arkts` is the HarmonyOS (Stage model, ArkTS, API 12+) client-only runtime for [MeshCall](../README.md). HarmonyOS apps call Python, TypeScript, or Go services through a MeshCall `Router` over a single multiplexed WebSocket using the `meshcall/1` protocol ([`docs/protocol.md`](../docs/protocol.md)), with identical frames, error codes, `details` keys, deadlines, credit flow control, tunnels, end-to-end encryption, and cluster failover.

| Dimension | Specification |
| --- | --- |
| **Targets & SDK** | HarmonyOS `5.0.0(12)`+ (`compatibleSdkVersion: 5.0.0(12)`, `targetSdkVersion: 6.0.0(20)`), Stage model HAR (`meshcall-arkts/meshcall`) |
| **Language** | Strict ArkTS (zero `any`/`unknown`, zero reflection, zero runtime codegen, zero third-party crypto or schema dependencies) |
| **Role** | Client-only (no service registration or `LocalRouter`) |
| **Transport** | `ws://` and `wss://` via `@kit.NetworkKit` (`HarmonyWebSocket`; credentials in `hello.authorization`) |
| **Security & HA** | Native `@kit.CryptoArchitectureKit` (`HarmonyCrypto`: X25519 + AES-256-GCM + SHA-256 / HMAC-SHA256), tunnels (`mtun_`), E2E sealing (`Noise_NK_25519_AESGCM_SHA256`, `Noise_IK_25519_AESGCM_SHA256`, `Noise_IKpsk2_25519_AESGCM_SHA256`), dynamic `CredentialSource`, built-in `registry` / `auth` / `tunnels`, automatic cluster `meshcall.router.v1.Endpoints/list` discovery and failover |
| **Codegen** | `meshcall generate --language arkts` (single-file strict-ArkTS models, `JsonCodec<T>`, and typed `<Service>Client`) |
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.install" -->
## Install

`meshcall-arkts/meshcall` is a standard HarmonyOS Stage HAR module (`oh-package.json5` name `meshcall`, version `0.5.2`). Reference it as a local HAR dependency from your HarmonyOS app's `oh-package.json5`:

```json5
{
  "dependencies": {
    "meshcall": "file:../meshcall/meshcall-arkts/meshcall"
  }
}
```

Ensure your app module requests `ohos.permission.INTERNET` in `src/main/module.json5`:

```json5
{
  "module": {
    "requestPermissions": [
      { "name": "ohos.permission.INTERNET" }
    ]
  }
}
```

To build a standalone `.har` artifact with DevEco Studio or HarmonyOS Command Line Tools (`ohpm` + `hvigorw`):

```bash
cd meshcall-arkts
ohpm install --all
hvigorw assembleHar --mode module -p module=meshcall@default -p product=default -p buildMode=release --no-daemon
```
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.client-codegen" -->
## Codegen and calling services

Generate a single-file strict-ArkTS client from any Python `module:Class` or portable `.meshcall.json` contract:

```bash
uv run meshcall generate my_app.service:Chat --language arkts --output entry/src/main/ets/generated
meshcall generate chat.meshcall.json --language arkts --output entry/src/main/ets/generated/ChatClient.ets
```

Import `Mesh`, `Router`, and the generated client in ArkTS. Importing `"meshcall"` automatically registers `HarmonyCrypto` and `HarmonyWebSocket` as the default platform providers:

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

// Server stream with consumer-driven backpressure (16 initial credits)
const stream = await chat.history("s1");
let item: Message | null = await stream.next();
while (item !== null) {
  console.info(item.text);
  item = await stream.next();
}
```

- **Targeted services**: generated constructors bind `instance` once (`new WorkerClient(mesh, "w1")`) and apply it on every call.
- **No `idempotencyKey` on duplex**: duplex calls accept `DuplexCallOptions`, which omits `idempotencyKey` at compile time; `Mesh.duplex` also strips any inherited default key.
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.tunnels-e2e" -->
## Tunnels, E2E encryption, and built-in clients

`meshcall-arkts` implements plain tunnels (`mtun_`), server-authenticated E2E (`Noise_NK_25519_AESGCM_SHA256`), mutual authentication (`Noise_IK_25519_AESGCM_SHA256`), and first-time pairing (`Noise_IKpsk2_25519_AESGCM_SHA256`) using HarmonyOS's native `@kit.CryptoArchitectureKit` (`X25519`, `AES256|GCM|NoPadding`, `SHA256`, `HMAC`, `createRandom`):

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

- **Dynamic credentials (`CredentialSource`)**: pass `MeshOptions.credentialSource` or use `Mesh.fromTunnelSource(router, source, e2eKey, identity)` to fetch fresh tokens or tunnel credentials before each connect and retry once automatically on `4401`.
- **Built-in Router clients**: `mesh.auth.whoami()`, `mesh.tunnels` (`open`, `revoke`, `list`), and `mesh.registry` (`list`, `describe`).
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.errors-policies" -->
## Errors, interceptors, and policies

- **`MeshCallError`**: surfaces `code`, `message`, `retryable`, `details` (`source`, `reason`, `instanceId`, `attempts`, `violations`), and `trailers`. Configuration mistakes fail synchronously with `ConfigurationError` (and wrong credential kinds with `CredentialSourceError`).
- **Policies**: `RetryPolicy` (unary only, 3 attempts, `100ms → 2s`, `±20%` jitter), `ReconnectPolicy` (`100ms → 30s`, unlimited attempts), `CallCancelController` / `CallCancelToken` for cooperative cancellation, and `ClientInterceptor` onion chains.
- **Validation**: generated `JsonCodec<T>` codecs ignore unknown response fields, preserve optional-vs-required-null wire semantics, and report client-side decode failures as `protocol_error` (`source: "client"`, `reason: "invalid_response"` or `"invalid_output_item"`) with redacted `violations`.
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.lifecycle-failover" -->
## Lifecycle, failover, and HarmonyOS platform notes

- **Foreground resume**: call `await mesh.checkConnection(3000)` inside your `UIAbility.onForeground()` hook to probe the WebSocket immediately and drop sockets stalled while the app was suspended.
- **Cluster failover**: `meshcall.router.v1.Endpoints/list` runs in clear after `hello.ack`, respects `refresh_after_seconds` (clamped `>= 1s`), never downgrades `wss://` to `ws://`, and reconnects in standard order (discovered alternate edges → other static URLs → failed URL last).
- **HarmonyOS `@kit.CryptoArchitectureKit` empty-plaintext AAD**: HarmonyOS's native `AES256|GCM|NoPadding` cipher omits `GcmParamsSpec.aad` when `plaintext.length === 0`. `HarmonyCrypto` handles empty-plaintext AAD transparently via hardware-backed `AES256|ECB|NoPadding` + constant-time NIST SP 800-38D GHASH so Noise handshakes with empty payloads interoperate byte-for-byte across all HarmonyOS API levels.
- **HarmonyOS `@kit.NetworkKit` WebSocket `Origin` port**: HarmonyOS's underlying `libwebsockets` omits the port from its automatic `Origin` header by default, which causes same-origin servers on non-default ports (such as Go `coder/websocket`) to reject upgrades with HTTP `403`. `HarmonyWebSocket` sets `supportOriginPort: true` (supported since API `26.0.0`); on HarmonyOS API `12`–`25`, connect via standard ports (`443`/`80`), a reverse proxy, or configure `--http-cors-origin` on non-default-port Routers.
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.differences" -->
## Differences from full runtimes

- Client-only: no `@service` hosting, server registration, or `LocalRouter`.
- WebSocket (`ws://` / `wss://`) only: no HTTP v1, Unix socket, or Windows named pipe transport.
- `mesh.auth` exposes `whoami()` only (token issuance belongs on server-side issuers).
- Pull-based `ServerStream.next()` / `collect()` / `forEach()` and `ClientInputSource<T>` instead of `Symbol.asyncIterator` to satisfy strict ArkTS static rules.
<!-- /mc:block -->

<!-- mc:block id="pkg.arkts.verify-links" -->
## Verification

Headless verification (runs without DevEco Studio; also builds the HAR automatically when `hvigorw` is available):

```bash
scripts/check.sh arkts
```

This runs strict ArkTS static rule checks, strict TypeScript compilation of the runtime core and all 16 golden `client.ets` files, Noise `NK`/`IK`/`IKpsk2` + `e2e_handshakes.json` test vectors, and all **42/42 `ClientScenarios`** against `meshcall-conformance env` + Go fixture.

On-device / emulator instrumentation tests (`ohosTest` Hypium exercising real `@kit.CryptoArchitectureKit` and `@kit.NetworkKit` against a live host Go Router via `hdc rport`):

```bash
node meshcall-arkts/tests/run-ohos-test.mjs
```

See also: [Protocol](../docs/protocol.md) · [Architecture](../docs/architecture.md) · [Adding a client runtime](../docs/client-runtimes.md)
<!-- /mc:block -->
