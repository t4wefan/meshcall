import assert from "node:assert/strict";
import { pbkdf2Sync } from "node:crypto";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import test from "node:test";

import {
  Mesh as NodeMesh, MeshCallError, Router as NodeRouter, RouterCredentials, WebSocketRouter,
  generateE2EKey, generateE2EPsk,
} from "../src/index.js";

function pbkdf2Hash(password: string): string {
  const salt = Buffer.from("meshcall-web-srv");
  const hash = pbkdf2Sync(password, salt, 600_000, 32, "sha256").toString("hex");
  return `pbkdf2-sha256$600000$${salt.toString("hex")}$${hash}`;
}

async function startAuthRouter(t: test.TestContext): Promise<{ url: string }> {
  const dir = await mkdtemp(join(tmpdir(), "meshcall-ts-web-srv-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const authFile = join(dir, "auth.json");
  await writeFile(
    authFile,
    JSON.stringify({
      users: [
        {
          username: "issuer",
          password_hash: pbkdf2Hash("secret"),
          roles: ["client", "server"],
          call: ["*"],
          register: ["*"],
        },
      ],
    }),
  );
  const router = new WebSocketRouter({ authFile });
  await router.start();
  t.after(() => router.stop());
  return { url: `ws://127.0.0.1:${router.boundPort}` };
}
import { findRouterBinary } from "../src/router.js";
import {
  Mesh as WebMesh, Router as WebRouter, UnauthenticatedError, method, service, z,
  type DuplexChannel, type RpcContext,
} from "../src/web.js";

const routerMissing = (() => { try { findRouterBinary(); return false; } catch { return "Go Router binary not built"; } })();

const Msg = z.object({ text: z.string() });
const CountReq = z.object({ n: z.number().int().min(1) });
const Chunk = z.object({ n: z.number().int() });
const SumRes = z.object({ total: z.number().int() });

@service("test.v1.BrowserDevice", { description: "A browser-hosted service.", targeted: true })
class BrowserDevice {
  @method({ description: "Echo text.", readOnly: true, request: Msg, response: Msg })
  public echo({ text }: { text: string }, ctx: RpcContext) {
    return { text: (ctx.tunnel?.principal ?? "direct") + ":" + text };
  }

  @method.serverStream({ description: "Count 0..n-1.", readOnly: true, request: CountReq, outputItem: Chunk })
  public async *count({ n }: { n: number }) {
    for (let i = 0; i < n; i += 1) yield { n: i };
  }

  @method.clientStream({ description: "Sum chunks.", idempotent: true, request: CountReq, inputItem: Chunk, response: SumRes })
  public async sum({ n }: { n: number }, items: AsyncIterable<{ n: number }>) {
    let total = n;
    for await (const item of items) total += item.n;
    return { total };
  }

  @method.duplex({
    description: "Duplex echo.", reason: "Interactive browser session.",
    request: Msg, inputItem: Msg, outputItem: Msg,
  })
  public async chat({ text }: { text: string }, ch: DuplexChannel<{ text: string }, { text: string }>) {
    for await (const item of ch) {
      await ch.send({ text: text + item.text });
    }
    ch.closeSend();
  }

  @method({ description: "Slow call for drain test.", readOnly: true, request: Chunk, response: Chunk })
  public async slow({ n }: { n: number }) {
    await delay(n);
    return { n };
  }
}

const silentLogger = {
  bind() { return this; },
  log() {},
  debug() {},
  info() {},
  warning() {},
  error() {},
};

test("meshcall/web serves all call shapes, token auth, and E2E pairing over WebSocket", { timeout: 25_000, skip: routerMissing }, async (t) => {
  const router = await startAuthRouter(t);
  const issuer = new NodeMesh(new NodeRouter(router.url), { credentials: RouterCredentials.basic("issuer", "secret") });
  t.after(() => issuer.close());

  const issued = await issuer.auth.issueToken([
    { service: "test.v1.BrowserDevice", register: true, instance_ids: ["browser-1"] },
  ], 600);

  const deviceKeys = await generateE2EKey();
  const pairingPsk = generateE2EPsk();
  const pairedKeys = new Set<string>();

  const browserMesh = new WebMesh(new WebRouter(router.url), {
    token: issued.token,
    logger: silentLogger,
  });
  browserMesh.mount(new BrowserDevice(), {
    acceptTunnels: true,
    e2ePrivateKey: deviceKeys.privateKey,
    requireE2E: true,
    requireE2EPeer: true,
    e2ePairingPsk: (id) => (id === "pair-1" && pairedKeys.size === 0 ? pairingPsk : undefined),
    authorizeE2EPeer: (peer) => {
      if (peer.peerKey === null) return false;
      pairedKeys.add(peer.peerKey);
      return true;
    },
  });
  const running = await browserMesh.startServing({ instanceId: "browser-1", accessLog: false });
  t.after(() => browserMesh.close());
  assert.equal(running.instanceId, "browser-1");

  // Open an E2E tunnel to the browser instance and pair via IKpsk2 from a WebMesh client.
  const tunnel = await issuer.tunnels.open({
    instance: "browser-1",
    scopes: [{ service: "test.v1.BrowserDevice", methods: ["*"] }],
    principal: "user:alice",
    ttlSeconds: 600,
    e2eKey: deviceKeys.publicKey,
  });
  const clientIdentity = await generateE2EKey();
  const clientMesh = new WebMesh(new WebRouter(router.url), {
    tunnel: tunnel.credential,
    e2eKey: deviceKeys.publicKey,
    e2eIdentity: {
      privateKey: clientIdentity.privateKey,
      instanceId: "browser-1",
      pairing: { id: "pair-1", psk: pairingPsk },
    },
    logger: silentLogger,
  });
  t.after(() => clientMesh.close());

  // Unary
  assert.deepEqual(
    await clientMesh.unary("test.v1.BrowserDevice", "echo", { text: "hi" }, { instance: "browser-1" }),
    { text: "user:alice:hi" },
  );
  // Server stream
  const streamed: number[] = [];
  for await (const item of clientMesh.serverStream<{ n: number }, { n: number }>(
    "test.v1.BrowserDevice", "count", { n: 3 }, { instance: "browser-1" },
  )) {
    streamed.push(item.n);
  }
  assert.deepEqual(streamed, [0, 1, 2]);
  // Client stream
  const sum = await clientMesh.clientStream("test.v1.BrowserDevice", "sum", { n: 10 }, (async function* () {
    yield { n: 1 };
    yield { n: 2 };
  })(), { instance: "browser-1" });
  assert.deepEqual(sum, { total: 13 });
  // Duplex
  const dup = clientMesh.duplex<{ text: string }, { text: string }, { text: string }>(
    "test.v1.BrowserDevice", "chat", { text: ">" }, { instance: "browser-1" },
  );
  await dup.send({ text: "one" });
  await dup.closeSend();
  const replies: string[] = [];
  for await (const item of dup) replies.push(item.text);
  assert.deepEqual(replies, [">one"]);

  // Non-E2E caller is rejected because authorizeE2EPeer is configured.
  const caller = new NodeMesh(new NodeRouter(router.url), {
    credentials: RouterCredentials.basic("issuer", "secret"),
  });
  t.after(() => caller.close());
  await assert.rejects(
    () => caller.unary("test.v1.BrowserDevice", "slow", { n: 10 }, { instance: "browser-1" }),
    (err: unknown) => err instanceof MeshCallError && err.code === "permission_denied",
  );

  // Drain waits for in-flight call before closing.
  const inFlight = clientMesh.unary("test.v1.BrowserDevice", "slow", { n: 80 }, { instance: "browser-1" });
  await delay(15);
  await running.close({ drain: true });
  assert.deepEqual(await inFlight, { n: 80 });
});

test("meshcall/web refuses serving on HTTP Router or tunnel Mesh, and supports rotating token source", { timeout: 20_000, skip: routerMissing }, async (t) => {
  await assert.rejects(
    () => new WebMesh(new WebRouter("http://127.0.0.1:8765")).mount(new BrowserDevice()).startServing(),
    TypeError,
  );
  await assert.rejects(
    () => new WebMesh(new WebRouter("ws://127.0.0.1:8765"), { tunnel: "mtun_abc" }).mount(new BrowserDevice()).startServing(),
    TypeError,
  );

  const router = await startAuthRouter(t);
  const issuer = new NodeMesh(new NodeRouter(router.url), { credentials: RouterCredentials.basic("issuer", "secret") });
  t.after(() => issuer.close());

  let current = await issuer.auth.issueToken([{ service: "test.v1.BrowserDevice", register: true }], 600);
  const web = new WebMesh(new WebRouter(router.url), {
    token: () => current.token,
    reconnect: { initialDelayMs: 10, maxDelayMs: 50 },
    logger: silentLogger,
  });
  web.mount(new BrowserDevice());
  await web.startServing({ instanceId: "browser-rot", accessLog: false });
  t.after(() => web.close());

  // Revoke first token and rotate to a second token; WebMeshCallServer re-registers with the new one.
  const firstId = current.token_id;
  current = await issuer.auth.issueToken([{ service: "test.v1.BrowserDevice", register: true }], 600);
  assert.equal(await issuer.auth.revokeToken(firstId), true);

  const caller = new NodeMesh(new NodeRouter(router.url), { credentials: RouterCredentials.basic("issuer", "secret") });
  t.after(() => caller.close());
  for (let i = 0; i < 60; i += 1) {
    try {
      const res = await caller.unary("test.v1.BrowserDevice", "echo", { text: "ok" }, { instance: "browser-rot" });
      assert.deepEqual(res, { text: "direct:ok" });
      return;
    } catch (error) {
      if (error instanceof UnauthenticatedError) throw error;
      if (error instanceof MeshCallError) await delay(25);
    }
  }
  assert.fail("browser server did not re-register with rotated token");
});
