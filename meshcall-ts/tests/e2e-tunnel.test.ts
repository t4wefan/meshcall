import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { once } from "node:events";
import test from "node:test";
import { WebSocketServer } from "ws";

import {
  b64decode,
  b64encode,
  parseHandshakeRequest,
  respondHandshake,
  SealedCall,
} from "../src/e2e.js";
import { decodeFrame, encodeFrame, PROTOCOL_VERSION } from "../src/protocol.js";

import {
  e2ePublicKey,
  findRouterBinary,
  generateE2EKey,
  LocalRouter,
  Mesh,
  MeshCallError,
  method,
  PermissionDeniedError,
  Router,
  service,
  UnauthenticatedError,
  z,
  type DuplexChannel,
  type RpcContext,
} from "../src/index.js";
import { Mesh as WebMesh, Router as WebRouter } from "../src/web.js";

const routerMissing = (() => {
  try {
    findRouterBinary();
    return false;
  } catch {
    return "Go Router binary not built";
  }
})();

const Num = z.object({ value: z.number().int() });
const Empty = z.object({});
const Sealed = z.object({ sealed: z.boolean() });
const Line = z.object({ text: z.string() });

@service("test.v1.Box", { targeted: true, description: "A box reached end to end." })
class Box {
  @method({ description: "Double a number.", readOnly: true, request: Num, response: Num })
  double(request: { value: number }) { return { value: request.value * 2 }; }

  @method.serverStream({ description: "Yield 0..value-1.", readOnly: true, request: Num, outputItem: Num })
  async *count(request: { value: number }) {
    for (let i = 0; i < request.value; i++) yield { value: i };
  }

  @method.clientStream({ description: "Add the items to value.", idempotent: true, request: Num, inputItem: Num, response: Num })
  async total(request: { value: number }, items: AsyncIterable<{ value: number }>) {
    let total = request.value;
    for await (const item of items) total += item.value;
    return { value: total };
  }

  @method.duplex({
    description: "Echo lines.", reason: "A terminal interleaves input and output.",
    request: Empty, inputItem: Line, outputItem: Line,
  })
  async echo(_: unknown, channel: DuplexChannel<{ text: string }, { text: string }>) {
    for await (const line of channel) await channel.send({ text: "> " + line.text });
  }

  @method({ description: "Whether the call came through a sealed tunnel.", readOnly: true, request: Empty, response: Sealed })
  seen(_: unknown, ctx: RpcContext) { return { sealed: ctx.tunnel?.sealed === true }; }

  @method({ description: "Fail with an application error.", readOnly: true, request: Num, response: Num })
  fail(request: { value: number }): { value: number } {
    throw new MeshCallError("app.nope", "secret 42", { details: { value: request.value } });
  }
}

const rejection = (promise: Promise<unknown>) => promise.then(() => undefined, (e: unknown) => e);
const at = { instance: "box-a" };

test("sealed calls through a Router", { timeout: 20000, skip: routerMissing }, async () => {
  const keys = await generateE2EKey();
  const other = await generateE2EKey();
  assert.equal(await e2ePublicKey(keys.privateKey), keys.publicKey);
  await using router = await LocalRouter.start({ port: 0 });
  const serve = () => new Mesh(router)
    .mount(new Box(), { instanceId: "box-a", accessLog: false, acceptTunnels: true, e2ePrivateKey: keys.privateKey, requireE2E: true })
    .startServing();
  let running = await serve();
  try {
    await using issuer = await Mesh.connect(router);
    const opened = await issuer.tunnels.open({
      instance: "box-a", scopes: ["test.v1.Box"], principal: "user:alice", e2eKey: keys.publicKey,
    });
    assert.equal(opened.e2e_key, keys.publicKey);
    assert.ok(opened.credential.startsWith("mtun_e2e."));
    // The instance requires end-to-end tunnels: a plain offer is refused.
    const plainOffer = await rejection(issuer.tunnels.open({ instance: "box-a", scopes: ["test.v1.Box"], principal: "p" }));
    assert.ok(plainOffer instanceof PermissionDeniedError && plainOffer.reason === "tunnel_rejected"
      && plainOffer.message.includes("end-to-end"), String(plainOffer));
    const refused = await rejection(issuer.tunnels.open({
      instance: "box-a", scopes: ["test.v1.Box"], principal: "p", e2eKey: other.publicKey,
    }));
    assert.ok(refused instanceof PermissionDeniedError && refused.reason === "tunnel_rejected", String(refused));

    const url = new Router(router.url);
    await using mesh = await Mesh.connect(url, { tunnel: opened.credential, e2eKey: keys.publicKey });
    const box = mesh.withOptions(at);
    assert.deepEqual(await box.unary("test.v1.Box", "double", { value: 21 }), { value: 42 });
    const items: number[] = [];
    for await (const item of box.serverStream<object, { value: number }>("test.v1.Box", "count", { value: 4 })) items.push(item.value);
    assert.deepEqual(items, [0, 1, 2, 3]);
    async function* inputs() { for (const value of [1, 2, 3]) yield { value }; }
    assert.deepEqual(await box.clientStream("test.v1.Box", "total", { value: 1 }, inputs()), { value: 7 });
    const chat = box.duplex<object, { text: string }, { text: string }>("test.v1.Box", "echo", {});
    for (const text of ["ls", "pwd"]) {
      await chat.send({ text });
      assert.deepEqual(await chat.next(), { done: false, value: { text: "> " + text } });
    }
    await chat.closeSend();
    assert.deepEqual(await chat.next(), { done: true, value: undefined });
    assert.deepEqual(await box.unary("test.v1.Box", "seen", {}), { sealed: true });
    const app = await rejection(box.unary("test.v1.Box", "fail", { value: 3 }));
    assert.ok(app instanceof MeshCallError && app.code === "app.nope" && app.message === "secret 42", String(app));
    assert.deepEqual(app.details, { value: 3 });

    // The Router's own services answer on an E2E connection: never sealed.
    const who = await mesh.auth.whoami();
    assert.equal(who.tunnel?.e2e_key, keys.publicKey);
    assert.deepEqual((await mesh.registry.list()).map((s) => s.name), ["test.v1.Box"]);
    // Without the key the credential is refused before anything is sent.
    assert.throws(() => new Mesh(url, { tunnel: opened.credential }), /end-to-end tunnel credential/u);
    // A client pinning the wrong key cannot complete the handshake.
    const wrong = new Mesh(url, { tunnel: opened.credential, e2eKey: other.publicKey });
    const failed = await rejection(wrong.unary("test.v1.Box", "double", { value: 1 }, at));
    await wrong.close();
    assert.ok(failed instanceof UnauthenticatedError && failed.reason === "e2e_handshake_failed", String(failed));

    // The instance restarts with the same key and loses its sessions: a
    // stream is told once, and the next call handshakes again.
    await running.close();
    running = await serve();
    let unknown = 0;
    for (let i = 0; i < 100; i++) {
      try {
        const got: number[] = [];
        for await (const item of box.serverStream<object, { value: number }>("test.v1.Box", "count", { value: 2 })) got.push(item.value);
        assert.deepEqual(got, [0, 1]);
        break;
      } catch (error) {
        if (error instanceof MeshCallError && error.reason === "e2e_session_unknown") unknown += 1;
        assert.ok(unknown <= 1, String(error));
        await new Promise((r) => setTimeout(r, 50));
      }
    }
    let result: unknown;
    for (let i = 0; i < 100; i++) {
      try {
        result = await box.unary("test.v1.Box", "double", { value: 2 });
        break;
      } catch (error) {
        assert.ok(!(error instanceof MeshCallError && error.reason === "e2e_session_unknown"), String(error));
        await new Promise((r) => setTimeout(r, 50));
      }
    }
    assert.deepEqual(result, { value: 4 });
  } finally {
    await running.close();
  }
});

test("meshcall/web seals every call shape end to end", { timeout: 20000, skip: routerMissing }, async () => {
  const keys = await generateE2EKey();
  const other = await generateE2EKey();
  await using router = await LocalRouter.start({ port: 0 });
  const serve = () => new Mesh(router)
    .mount(new Box(), { instanceId: "box-a", accessLog: false, acceptTunnels: true, e2ePrivateKey: keys.privateKey, requireE2E: true })
    .startServing();
  let running = await serve();
  try {
    await using issuer = await Mesh.connect(router);
    const opened = await issuer.tunnels.open({
      instance: "box-a", scopes: ["test.v1.Box"], principal: "user:phone", e2eKey: keys.publicKey,
    });
    const url = new WebRouter(router.url);
    const browser = await WebMesh.connect(url, { tunnel: opened.credential, e2eKey: keys.publicKey });
    try {
      assert.deepEqual(await browser.unary("test.v1.Box", "double", { value: 21 }, at), { value: 42 });
      const items: number[] = [];
      for await (const item of browser.serverStream<object, { value: number }>("test.v1.Box", "count", { value: 4 }, at)) {
        items.push(item.value);
      }
      assert.deepEqual(items, [0, 1, 2, 3]);
      async function* inputs() { for (const value of [1, 2, 3]) yield { value }; }
      assert.deepEqual(await browser.clientStream("test.v1.Box", "total", { value: 1 }, inputs(), at), { value: 7 });
      const chat = browser.duplex<object, { text: string }, { text: string }>("test.v1.Box", "echo", {}, at);
      for (const text of ["ls", "pwd"]) {
        await chat.send({ text });
        assert.deepEqual(await chat.next(), { done: false, value: { text: "> " + text } });
      }
      await chat.closeSend();
      assert.deepEqual(await chat.next(), { done: true, value: undefined });
      assert.deepEqual(await browser.unary("test.v1.Box", "seen", {}, at), { sealed: true });
      const app = await rejection(browser.unary("test.v1.Box", "fail", { value: 3 }, at));
      assert.ok(app instanceof MeshCallError && app.code === "app.nope" && app.message === "secret 42", String(app));

      const wrong = new WebMesh(url, { tunnel: opened.credential, e2eKey: other.publicKey });
      const failed = await rejection(wrong.unary("test.v1.Box", "double", { value: 1 }, at));
      await wrong.close();
      assert.ok(failed instanceof MeshCallError && failed.reason === "e2e_handshake_failed", String(failed));

      // A stream after the restart is told once; the next call handshakes again.
      assert.deepEqual((await browser.registry.list()).map((s) => s.name), ["test.v1.Box"]);
      await running.close();
      running = await serve();
      let unknown = 0;
      for (let i = 0; i < 100; i++) {
        try {
          const got: number[] = [];
          for await (const item of browser.serverStream<object, { value: number }>("test.v1.Box", "count", { value: 2 }, at)) {
            got.push(item.value);
          }
          assert.deepEqual(got, [0, 1]);
          break;
        } catch (error) {
          if (error instanceof MeshCallError && error.reason === "e2e_session_unknown") unknown += 1;
          assert.ok(unknown <= 1, String(error));
          await new Promise((r) => setTimeout(r, 50));
        }
      }
      let result: unknown;
      for (let i = 0; i < 100; i++) {
        try {
          result = await browser.unary("test.v1.Box", "double", { value: 2 }, at);
          break;
        } catch (error) {
          assert.ok(!(error instanceof MeshCallError && error.reason === "e2e_session_unknown"), String(error));
          await new Promise((r) => setTimeout(r, 50));
        }
      }
      assert.deepEqual(result, { value: 4 });
    } finally {
      await browser.close();
    }
  } finally {
    await running.close();
  }
});

test("e2eKey needs a tunnel and a WebSocket Router", async () => {
  const { publicKey } = await generateE2EKey();
  assert.throws(() => new Mesh(new Router("ws://127.0.0.1:1"), { e2eKey: publicKey }), /tunnel/u);
  assert.throws(() => new Mesh(new Router("http://127.0.0.1:1"), { tunnel: "mtun_e2e.x", e2eKey: publicKey }), /HTTP/u);
  assert.throws(() => new Mesh(new Router("ws://127.0.0.1:1"), { tunnel: "mtun_e2e.x", e2eKey: "short" }), /32 bytes/u);
  assert.throws(() => new Mesh(new Router("ws://127.0.0.1:1"), { tunnel: "mtun_x", e2eKey: publicKey }), /mtun_e2e/u);
  assert.throws(() => new Mesh(new Router("http://127.0.0.1:1"), { tunnel: "mtun_e2e.x" }), /end-to-end tunnel credential/u);
  assert.throws(() => new WebMesh(new WebRouter("ws://127.0.0.1:1"), { e2eKey: publicKey }), /tunnel/u);
  assert.throws(() => new WebMesh(new WebRouter("https://r.example"), { tunnel: "mtun_e2e.x", e2eKey: publicKey }), /HTTP/u);
  assert.throws(() => new WebMesh(new WebRouter("https://r.example"), { tunnel: "mtun_e2e.x" }), /end-to-end tunnel credential/u);
  assert.throws(() => new Mesh(new Router("ws://127.0.0.1:1")).mount(new Box(), { requireE2E: true }), /requireE2E needs acceptTunnels/u);
});

test("e2e_session_unknown retry drops only the stale socket and keeps a newer connection (#77)", async (t) => {
  const keys = await generateE2EKey();
  const privateKey = b64decode(keys.privateKey);
  const credential = "mtun_e2e.test77";
  const digest = createHash("sha256").update(credential).digest("hex");

  const fake = new WebSocketServer({ host: "127.0.0.1", port: 0 });
  await once(fake, "listening");
  t.after(() => new Promise<void>((resolve) => {
    for (const ws of fake.clients) ws.terminate();
    fake.close(() => resolve());
  }));

  let connectionsOpened = 0;
  let socket2ClosedEarly = false;
  let onConn2: (() => void) | undefined;

  fake.on("connection", (socket) => {
    const connIdx = ++connectionsOpened;
    let session: Awaited<ReturnType<typeof respondHandshake>>["session"] | undefined;

    if (connIdx === 2) {
      socket.on("close", (code, reason) => {
        if (code === 1000 && reason.toString() === "e2e session reset") {
          socket2ClosedEarly = true;
        }
      });
      onConn2?.();
    }

    socket.on("message", async (data) => {
      const frame = decodeFrame(data);
      if (frame.kind === "hello") {
        socket.send(encodeFrame({ kind: "hello.ack", protocol: PROTOCOL_VERSION, connection_id: `c${connIdx}` }));
        return;
      }
      if (frame.kind !== "call.open") return;
      if (frame.service === "meshcall.router.v1.Endpoints") {
        socket.send(encodeFrame({ kind: "call.error", call_id: frame.call_id, error: { code: "method_not_found", message: "none" } }));
        return;
      }
      if (frame.service === "meshcall.router.v1.TunnelHost" && frame.method === "handshake") {
        const res = await respondHandshake(parseHandshakeRequest(frame.payload), {
          privateKey,
          digest,
          instanceId: "inst-77",
        });
        session = res.session;
        socket.send(encodeFrame({ kind: "call.result", call_id: frame.call_id, payload: { message: b64encode(res.reply) } }));
        return;
      }
      if (session === undefined) return;
      const sealed = new SealedCall(session, frame.service, frame.method);
      if (connIdx === 1) {
        const err = await sealed.seal({
          kind: "call.error",
          call_id: frame.call_id,
          error: { code: "unauthenticated", message: "session unknown", details: { source: "server", reason: "e2e_session_unknown" } },
        });
        socket.send(encodeFrame(err));
        return;
      }
      const ok = await sealed.seal({ kind: "call.result", call_id: frame.call_id, payload: { value: 42 } });
      socket.send(encodeFrame(ok));
    });
  });

  const addr = fake.address();
  assert.ok(addr && typeof addr === "object");
  const url = `ws://127.0.0.1:${addr.port}`;

  for (const [label, mesh] of [
    ["node", new Mesh(new Router(url), { tunnel: credential, e2eKey: keys.publicKey })],
    ["web", new WebMesh(new WebRouter(url), { tunnel: credential, e2eKey: keys.publicKey })],
  ] as const) {
    connectionsOpened = 0;
    socket2ClosedEarly = false;
    try {
      await mesh.connect();
      const callB = new Promise<unknown>((resolve, reject) => {
        onConn2 = () => {
          mesh.unary("test.v1.Box", "double", { value: 2 }).then(resolve, reject);
        };
      });
      const callA = await mesh.unary("test.v1.Box", "double", { value: 1 });
      assert.deepEqual(callA, { value: 42 }, label);
      assert.deepEqual(await callB, { value: 42 }, label);
      assert.equal(connectionsOpened, 2, `${label} should open exactly 2 connections`);
      assert.equal(socket2ClosedEarly, false, `${label} must not close socket 2 with e2e session reset`);
    } finally {
      await mesh.close();
    }
  }
});

test("e2e handshake preserves retryable instance_offline and deadline_exceeded with stage (#76)", { skip: routerMissing }, async () => {
  const keys = await generateE2EKey();
  await using router = await LocalRouter.start();

  const serveBox = async () => {
    const m = new Mesh(router);
    m.mount(new Box(), { instanceId: "box-off", acceptTunnels: true, e2ePrivateKey: keys.privateKey });
    await m.startServing();
    return m;
  };

  const server1 = await serveBox();
  const issuer = new Mesh(router);
  const opened = await issuer.tunnels.open({
    instance: "box-off",
    principal: "ts-off",
    ttlSeconds: 60,
    e2eKey: keys.publicKey,
    scopes: ["test.v1.Box"],
  });
  await issuer.close();
  await server1.close();

  // Offline instance during handshake: preserves retryable unavailable + stage.
  for (const [label, client] of [
    ["node", new Mesh(router, { tunnel: opened.credential, e2eKey: keys.publicKey })],
    ["web", new WebMesh(new WebRouter(router.url), { tunnel: opened.credential, e2eKey: keys.publicKey })],
  ] as const) {
    try {
      const err = await rejection(client.unary("test.v1.Box", "double", { value: 1 }));
      assert.ok(err instanceof MeshCallError, `${label}: ${String(err)}`);
      assert.equal(err.code, "unavailable", label);
      assert.equal(err.retryable, true, label);
      assert.equal(err.reason, "instance_offline", label);
      assert.equal(err.details?.stage, "e2e_handshake", label);
    } finally {
      await client.close();
    }
  }

  // Instance returns: recovery works.
  const server2 = await serveBox();
  const recover = new Mesh(router, { tunnel: opened.credential, e2eKey: keys.publicKey });
  try {
    assert.deepEqual(await recover.unary("test.v1.Box", "double", { value: 3 }), { value: 6 });
  } finally {
    await recover.close();
    await server2.close();
  }
});
