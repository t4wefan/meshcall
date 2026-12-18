import assert from "node:assert/strict";
import net from "node:net";
import { after, before, describe, it } from "node:test";
import { createNodeCrypto, createNodeWebSocketFactory, LiveMeshEnv } from "./node_platform.mjs";

const core = await import("./.build/src/main/ets/core.js");
const nodeCrypto = createNodeCrypto(core);
core.registerDefaultPlatform(nodeCrypto, createNodeWebSocketFactory(core));

const FIXTURE = "conformance.v1.Fixture";
const TARGETED = "conformance.v1.Targeted";
const VAULT = "conformance.v1.Vault";
const PAIRED = "conformance.v1.Paired";

// Helper codecs matching the conformance fixture service schemas
function makeObjCodec(encoder, decoder) {
  return new core.JsonCodec(encoder, decoder);
}

const EmptyCodec = makeObjCodec(
  () => core.JsonValue.emptyObject(),
  (v, p) => {
    core.JsonCodecs.decodeObject(v, p);
    return {};
  },
);

const EchoCodec = makeObjCodec(
  (v) => {
    const o = new Map();
    o.set("value", core.JsonCodecs.int.encode(v.value));
    o.set("text", core.JsonCodecs.string.encode(v.text));
    return core.JsonValue.fromObject(o);
  },
  (v, p) => {
    const o = core.JsonCodecs.decodeObject(v, p);
    return {
      value: core.JsonCodecs.decodeRequired(o, "value", p, core.JsonCodecs.int),
      text: core.JsonCodecs.decodeRequired(o, "text", p, core.JsonCodecs.string),
    };
  },
);

const WrongEchoCodec = makeObjCodec(
  (v) => {
    const o = new Map();
    o.set("value", core.JsonCodecs.string.encode(v.value));
    o.set("text", core.JsonCodecs.string.encode(v.text));
    return core.JsonValue.fromObject(o);
  },
  (v, p) => {
    const o = core.JsonCodecs.decodeObject(v, p);
    return {
      value: core.JsonCodecs.decodeRequired(o, "value", p, core.JsonCodecs.string),
      text: core.JsonCodecs.decodeRequired(o, "text", p, core.JsonCodecs.string),
    };
  },
);

const AnyObjCodec = core.JsonCodecs.jsonObject;

function objFrom(record) {
  const m = new Map();
  for (const [k, v] of Object.entries(record)) {
    if (typeof v === "string") m.set(k, core.JsonValue.fromString(v));
    else if (typeof v === "number") m.set(k, core.JsonValue.fromNumber(v));
    else if (typeof v === "boolean") m.set(k, core.JsonValue.fromBool(v));
    else if (v === null) m.set(k, core.JsonValue.nullValue());
  }
  return m;
}

async function expectMeshError(fn) {
  try {
    await fn();
    assert.fail("Expected MeshCallError");
  } catch (err) {
    assert.ok(err instanceof core.MeshCallError, `Expected MeshCallError, got ${err}`);
    return err;
  }
}

async function resetBreaker(mesh) {
  await mesh.unary(FIXTURE, "echo", { value: 0, text: "reset" }, EchoCodec, EchoCodec);
}

async function getUnusedPort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.listen(0, "127.0.0.1", () => {
      const port = srv.address().port;
      srv.close(() => resolve(port));
    });
    srv.on("error", reject);
  });
}

describe("ArkTS client conformance (42 scenarios)", () => {
  let env;
  let mesh;

  before(async () => {
    env = await LiveMeshEnv.start(core);
    mesh = env.mesh();
  });

  after(async () => {
    if (mesh) mesh.close();
    if (env) await env.stop();
  });

  // conformance-scenario: unary.round_trip
  it("unary.round_trip", async () => {
    const input = { value: 7, text: "héllo 😀" };
    const out = await mesh.unary(FIXTURE, "echo", input, EchoCodec, EchoCodec);
    assert.deepEqual(out, input);
  });

  // conformance-scenario: unary.invalid_request
  it("unary.invalid_request", async () => {
    const err = await expectMeshError(() =>
      mesh.unary(FIXTURE, "echo", { value: "x", text: "y" }, WrongEchoCodec, EchoCodec),
    );
    assert.equal(err.code, core.ErrorCodes.INVALID_ARGUMENT);
    assert.equal(err.source, "server");
    assert.equal(err.reason, "request");
    assert.equal(err.violations[0]?.path, "value");
    const ok = await mesh.unary(FIXTURE, "echo", { value: 1, text: "ok" }, EchoCodec, EchoCodec);
    assert.equal(ok.value, 1);
  });

  // conformance-scenario: unary.invalid_response
  it("unary.invalid_response", async () => {
    const err = await expectMeshError(() => mesh.unary(FIXTURE, "bad_response", {}, EmptyCodec, AnyObjCodec));
    assert.equal(err.code, core.ErrorCodes.INTERNAL);
    assert.equal(err.reason, "invalid_response");
    await resetBreaker(mesh);
  });

  // conformance-scenario: unary.undecodable_response
  it("unary.undecodable_response", async () => {
    const err = await expectMeshError(() =>
      mesh.unary(FIXTURE, "echo", { value: 1, text: "x" }, EchoCodec, WrongEchoCodec),
    );
    assert.equal(err.code, core.ErrorCodes.PROTOCOL_ERROR);
    assert.equal(err.source, "client");
    assert.equal(err.reason, "invalid_response");
    assert.equal(err.violations[0]?.path, "value");
  });

  // conformance-scenario: unary.application_error
  it("unary.application_error", async () => {
    const err = await expectMeshError(() =>
      mesh.unary(
        FIXTURE,
        "fail",
        objFrom({ code: "app.v1.quota_exceeded", message: "no more", retryable: true }),
        AnyObjCodec,
        EmptyCodec,
      ),
    );
    assert.equal(err.code, "app.v1.quota_exceeded");
    assert.equal(err.message, "no more");
    assert.equal(err.retryable, true);
    assert.equal(err.details.get("from")?.asString(), "fixture");
    assert.equal(err.attempts, undefined);
  });

  // conformance-scenario: unary.retry
  it("unary.retry", async () => {
    const err = await expectMeshError(() =>
      mesh.unary(
        FIXTURE,
        "fail",
        objFrom({ code: "unavailable", message: "busy", retryable: true }),
        AnyObjCodec,
        EmptyCodec,
        core.CallOptions.DEFAULT.withIdempotencyKey(core.newPeerId(nodeCrypto)),
      ),
    );
    assert.equal(err.code, core.ErrorCodes.UNAVAILABLE);
    assert.equal(err.attempts, 3);
    await resetBreaker(mesh);
  });

  // conformance-scenario: targeted.instance
  it("targeted.instance", async () => {
    const missing = await expectMeshError(() => mesh.unary(TARGETED, "whoami", {}, EmptyCodec, AnyObjCodec));
    assert.equal(missing.code, core.ErrorCodes.INVALID_ARGUMENT);
    assert.equal(missing.reason, "instance_required");

    const found = await mesh.unary(
      TARGETED,
      "whoami",
      {},
      EmptyCodec,
      AnyObjCodec,
      core.CallOptions.DEFAULT.withInstance(env.instanceId),
    );
    assert.equal(found.get("instance")?.asString(), env.instanceId);

    const unknown = await expectMeshError(() =>
      mesh.unary(
        TARGETED,
        "whoami",
        {},
        EmptyCodec,
        AnyObjCodec,
        core.CallOptions.DEFAULT.withInstance("no-such-instance"),
      ),
    );
    assert.equal(unknown.code, core.ErrorCodes.UNAVAILABLE);
    assert.equal(unknown.reason, "instance_unknown");
  });

  // conformance-scenario: router.method_not_found
  it("router.method_not_found", async () => {
    const err = await expectMeshError(() => mesh.unary(FIXTURE, "nope", {}, EmptyCodec, EmptyCodec));
    assert.equal(err.code, core.ErrorCodes.METHOD_NOT_FOUND);
  });

  // conformance-scenario: stream.server_credit
  it("stream.server_credit", async () => {
    const stream = await mesh.serverStream(FIXTURE, "count", objFrom({ n: 40, gap_ms: 0 }), AnyObjCodec, AnyObjCodec);
    const items = await stream.collect();
    assert.deepEqual(
      items.map((x) => x.get("index")?.asInt()),
      Array.from({ length: 40 }, (_, i) => i),
    );
  });

  // conformance-scenario: stream.concurrent
  it("stream.concurrent", async () => {
    const counts = await Promise.all(
      [0, 1, 2, 3].map(async () => {
        const s = await mesh.serverStream(FIXTURE, "count", objFrom({ n: 50, gap_ms: 0 }), AnyObjCodec, AnyObjCodec);
        const arr = await s.collect();
        return arr.length;
      }),
    );
    assert.deepEqual(counts, [50, 50, 50, 50]);
  });

  // conformance-scenario: stream.early_exit
  it("stream.early_exit", async () => {
    const s = await mesh.serverStream(FIXTURE, "count", objFrom({ n: 1000, gap_ms: 5 }), AnyObjCodec, AnyObjCodec);
    const first = await s.next();
    assert.equal(first.get("index")?.asInt(), 0);
    s.cancel();
    const ok = await mesh.unary(FIXTURE, "echo", { value: 9, text: "after-cancel" }, EchoCodec, EchoCodec);
    assert.equal(ok.value, 9);
  });

  // conformance-scenario: stream.client_stream
  it("stream.client_stream", async () => {
    const inputItems = Array.from({ length: 25 }, (_, i) => objFrom({ value: i + 1 }));
    const res = await mesh.clientStream(FIXTURE, "sum", objFrom({ offset: 10 }), inputItems, AnyObjCodec, AnyObjCodec, AnyObjCodec);
    assert.equal(res.get("total")?.asInt(), 10 + (25 * 26) / 2);
  });

  // conformance-scenario: deadline.server
  it("deadline.server", async () => {
    const err = await expectMeshError(() =>
      mesh.unary(
        FIXTURE,
        "slow",
        objFrom({ ms: 2000, tag: "deadline" }),
        AnyObjCodec,
        AnyObjCodec,
        core.CallOptions.DEFAULT.withTimeoutMs(100),
      ),
    );
    assert.equal(err.code, core.ErrorCodes.DEADLINE_EXCEEDED);
    assert.equal(err.retryable, false);
    await resetBreaker(mesh);
  });

  // conformance-scenario: deadline.idle
  it("deadline.idle", async () => {
    const s = await mesh.serverStream(
      FIXTURE,
      "count",
      objFrom({ n: 3, gap_ms: 800 }),
      AnyObjCodec,
      AnyObjCodec,
      core.CallOptions.DEFAULT.withIdleTimeoutMs(150),
    );
    const err = await expectMeshError(async () => {
      while ((await s.next()) !== null) {}
    });
    assert.equal(err.code, core.ErrorCodes.DEADLINE_EXCEEDED);
    assert.equal(err.source, "client");
    assert.equal(err.reason, "idle");
  });

  // conformance-scenario: deadline.connect
  it("deadline.connect", async () => {
    const deadPort = await getUnusedPort();
    const opts = new core.MeshOptions();
    opts.retry = core.RetryPolicy.DISABLED;
    const m = core.Mesh.create(core.Router.fromUrl(`ws://127.0.0.1:${deadPort}`), opts);
    try {
      const err = await expectMeshError(() =>
        m.unary(FIXTURE, "echo", { value: 1, text: "x" }, EchoCodec, EchoCodec, core.CallOptions.DEFAULT.withTimeoutMs(500)),
      );
      assert.equal(err.code, core.ErrorCodes.UNAVAILABLE);
      assert.equal(err.retryable, true);
    } finally {
      m.close();
    }
  });

  // conformance-scenario: deadline.handshake
  it("deadline.handshake", async () => {
    const srv = net.createServer((sock) => {
      // Accept TCP but never answer WebSocket upgrade.
      sock.on("data", () => {});
    });
    await new Promise((res) => srv.listen(0, "127.0.0.1", res));
    const port = srv.address().port;
    const opts = new core.MeshOptions();
    opts.handshakeTimeoutMs = 5000;
    opts.deadlineGraceMs = 50;
    opts.retry = core.RetryPolicy.DISABLED;
    const m = core.Mesh.create(core.Router.fromUrl(`ws://127.0.0.1:${port}`), opts);
    try {
      const start = Date.now();
      const err = await expectMeshError(() =>
        m.unary(FIXTURE, "echo", { value: 1, text: "x" }, EchoCodec, EchoCodec, core.CallOptions.DEFAULT.withTimeoutMs(150)),
      );
      const elapsed = Date.now() - start;
      assert.equal(err.code, core.ErrorCodes.DEADLINE_EXCEEDED);
      assert.equal(err.source, "client");
      assert.ok(elapsed < 1500, `Expected fast deadline, took ${elapsed}ms`);
    } finally {
      m.close();
      srv.close();
    }
  });

  // conformance-scenario: cancel.caller
  it("cancel.caller", async () => {
    const ctrl = new core.CallCancelController();
    const tag = "cancel-" + core.newPeerId(nodeCrypto).slice(0, 8);
    setTimeout(() => ctrl.cancel(), 80);
    const err = await expectMeshError(() =>
      mesh.unary(
        FIXTURE,
        "slow",
        objFrom({ ms: 5000, tag }),
        AnyObjCodec,
        AnyObjCodec,
        core.CallOptions.DEFAULT.withCancelToken(ctrl.token),
      ),
    );
    assert.equal(err.code, core.ErrorCodes.CANCELLED);
    // Verify the server observed cancellation.
    let observed = false;
    for (let i = 0; i < 20; i++) {
      const res = await mesh.unary(FIXTURE, "cancelled_tags", {}, EmptyCodec, AnyObjCodec);
      const tags = (res.get("tags")?.asArray() || []).map((t) => t.asString());
      if (tags.includes(tag)) {
        observed = true;
        break;
      }
      await new Promise((r) => setTimeout(r, 50));
    }
    assert.equal(observed, true, "fixture should observe call.cancel");
  });

  // conformance-scenario: metadata.round_trip
  it("metadata.round_trip", async () => {
    let seenTrailers = null;
    const opts = new core.MeshOptions();
    opts.interceptors = [
      async (info, next) => {
        await next(info);
        seenTrailers = info.trailers;
      },
    ];
    const m = env.mesh(opts);
    try {
      const res = await m.unary(
        FIXTURE,
        "metadata_echo",
        {},
        EmptyCodec,
        AnyObjCodec,
        core.CallOptions.DEFAULT.withHeader("a", "1").withHeader("traceparent", "00-abc"),
      );
      assert.equal(res.get("metadata")?.asObject()?.get("a")?.asString(), "1");
      assert.equal(res.get("metadata")?.asObject()?.get("traceparent")?.asString(), "00-abc");
      assert.equal(seenTrailers?.get("echoed"), "yes");
      assert.equal(seenTrailers?.get("count"), "2");
    } finally {
      m.close();
    }
  });

  // conformance-scenario: metadata.reserved
  it("metadata.reserved", async () => {
    const err = await expectMeshError(() =>
      mesh.unary(
        FIXTURE,
        "echo",
        { value: 1, text: "x" },
        EchoCodec,
        EchoCodec,
        core.CallOptions.DEFAULT.withHeader("MeshCall-Fake", "no"),
      ),
    );
    assert.equal(err.code, core.ErrorCodes.INVALID_ARGUMENT);
    assert.equal(err.reason, "reserved_metadata");
  });

  // conformance-scenario: duplex.interleaved
  it("duplex.interleaved", async () => {
    const chat = await mesh.duplex(FIXTURE, "chat", objFrom({ prefix: ">" }), AnyObjCodec, AnyObjCodec, AnyObjCodec);
    await chat.send(objFrom({ text: "a" }));
    assert.equal((await chat.next()).get("text")?.asString(), ">a");
    await chat.send(objFrom({ text: "b" }));
    assert.equal((await chat.next()).get("text")?.asString(), ">b");
    await chat.closeSend();
    assert.equal((await chat.next()).get("text")?.asString(), "done:2");
    assert.equal(await chat.next(), null);
  });

  // conformance-scenario: duplex.server_half_close
  it("duplex.server_half_close", async () => {
    const call = await mesh.duplex(FIXTURE, "announce", {}, EmptyCodec, AnyObjCodec, AnyObjCodec);
    const hello = await call.next();
    assert.equal(hello.get("text")?.asString(), "hello");
    await call.send(objFrom({ text: "still listening" }));
    await call.closeSend();
    assert.equal(await call.next(), null);
  });

  // conformance-scenario: duplex.no_idempotency_key
  it("duplex.no_idempotency_key", async () => {
    // DuplexCallOptions omits idempotencyKey at compile time; Mesh.duplex also strips any inherited default key.
    assert.equal("idempotencyKey" in core.DuplexCallOptions.DEFAULT, false);
    const withKey = mesh.withOptions(core.CallOptions.DEFAULT.withIdempotencyKey("k-ignored"));
    const chat = await withKey.duplex(FIXTURE, "chat", objFrom({ prefix: "#" }), AnyObjCodec, AnyObjCodec, AnyObjCodec);
    await chat.send(objFrom({ text: "hi" }));
    assert.equal((await chat.next()).get("text")?.asString(), "#hi");
    await chat.closeSend();
    while ((await chat.next()) !== null) {}
  });

  // conformance-scenario: frame_size.request
  it("frame_size.request", async () => {
    const opts = new core.MeshOptions();
    opts.maxFrameSize = 1024;
    const m = env.mesh(opts);
    try {
      const err = await expectMeshError(() =>
        m.unary(FIXTURE, "echo", { value: 1, text: "x".repeat(2048) }, EchoCodec, EchoCodec),
      );
      assert.equal(err.code, core.ErrorCodes.RESOURCE_EXHAUSTED);
      assert.equal(err.source, "client");
      assert.equal(err.reason, "frame_too_large");
      const ok = await m.unary(FIXTURE, "echo", { value: 2, text: "small" }, EchoCodec, EchoCodec);
      assert.equal(ok.value, 2);
    } finally {
      m.close();
    }
  });

  // --- Tunnels & E2E ---

  async function openTunnel(services = [FIXTURE], e2e = false, principal = "user:alice/device:harmony") {
    const opened = await mesh.tunnels.open(
      new core.OpenTunnelRequest(
        env.instanceId,
        services.map((s) => new core.TunnelScope(s)),
        principal,
        600,
        undefined,
        e2e ? env.e2eKey : undefined,
      ),
    );
    return opened.grant(env.routerUrl);
  }

  // conformance-scenario: tunnel.scope
  it("tunnel.scope", async () => {
    const grant = await openTunnel([FIXTURE], false);
    assert.ok(grant.credential.startsWith("mtun_"));
    const tunnel = core.Mesh.fromTunnel(grant);
    try {
      const echo = await tunnel.unary(FIXTURE, "echo", { value: 5, text: "through" }, EchoCodec, EchoCodec);
      assert.equal(echo.value, 5);
      const seen = await tunnel.unary(FIXTURE, "tunnel_info", {}, EmptyCodec, AnyObjCodec);
      assert.equal(seen.get("tunnel_id")?.asString(), grant.tunnelId);
      assert.equal(seen.get("principal")?.asString(), "user:alice/device:harmony");
      assert.equal(seen.get("sealed")?.asBool(), false);

      const outside = await expectMeshError(() => tunnel.unary(TARGETED, "whoami", {}, EmptyCodec, AnyObjCodec));
      assert.equal(outside.code, core.ErrorCodes.PERMISSION_DENIED);
      assert.equal(outside.reason, "tunnel_scope");

      const identity = await tunnel.auth.whoami();
      assert.equal(identity.tunnel?.tunnelId, grant.tunnelId);
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: tunnel.revoked
  it("tunnel.revoked", async () => {
    const grant = await openTunnel([FIXTURE], true);
    const tunnel = core.Mesh.fromTunnel(grant);
    try {
      const stream = await tunnel.serverStream(FIXTURE, "count", objFrom({ n: 1000, gap_ms: 20 }), AnyObjCodec, AnyObjCodec);
      await stream.next();
      const revoked = await mesh.tunnels.revoke(grant.tunnelId);
      assert.equal(revoked, true);

      const ended = await expectMeshError(async () => {
        while ((await stream.next()) !== null) {}
      });
      assert.equal(ended.code, core.ErrorCodes.UNAUTHENTICATED);
      assert.equal(ended.reason, "tunnel_revoked");
      assert.equal(ended.source, "router");

      const later = await expectMeshError(() => tunnel.unary(FIXTURE, "echo", { value: 1, text: "x" }, EchoCodec, EchoCodec));
      assert.equal(later.code, core.ErrorCodes.UNAUTHENTICATED);
      assert.equal(later.reason, "tunnel_revoked");
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: e2e.all_shapes
  it("e2e.all_shapes", async () => {
    const grant = await openTunnel([FIXTURE, VAULT], true);
    assert.ok(grant.credential.startsWith("mtun_e2e."));
    const tunnel = core.Mesh.fromTunnel(grant);
    try {
      const echo = await tunnel.unary(FIXTURE, "echo", { value: 11, text: "sealed 🔒" }, EchoCodec, EchoCodec);
      assert.deepEqual(echo, { value: 11, text: "sealed 🔒" });
      const seen = await tunnel.unary(FIXTURE, "tunnel_info", {}, EmptyCodec, AnyObjCodec);
      assert.equal(seen.get("sealed")?.asBool(), true);
      const peek = await tunnel.unary(VAULT, "peek", {}, EmptyCodec, AnyObjCodec);
      assert.equal(peek.get("sealed")?.asBool(), true);

      const s = await tunnel.serverStream(FIXTURE, "count", objFrom({ n: 30, gap_ms: 0 }), AnyObjCodec, AnyObjCodec);
      const indices = (await s.collect()).map((x) => x.get("index")?.asInt());
      assert.deepEqual(indices, Array.from({ length: 30 }, (_, i) => i));

      const total = await tunnel.clientStream(
        FIXTURE,
        "sum",
        objFrom({ offset: 1 }),
        Array.from({ length: 20 }, (_, i) => objFrom({ value: i + 1 })),
        AnyObjCodec,
        AnyObjCodec,
        AnyObjCodec,
      );
      assert.equal(total.get("total")?.asInt(), 211);

      const chat = await tunnel.duplex(FIXTURE, "chat", objFrom({ prefix: ">" }), AnyObjCodec, AnyObjCodec, AnyObjCodec);
      await chat.send(objFrom({ text: "x" }));
      assert.equal((await chat.next()).get("text")?.asString(), ">x");
      await chat.closeSend();
      assert.equal((await chat.next()).get("text")?.asString(), "done:1");

      const err = await expectMeshError(() =>
        tunnel.unary(
          FIXTURE,
          "fail",
          objFrom({ code: "app.v1.secret", message: "only for you", retryable: false }),
          AnyObjCodec,
          EmptyCodec,
        ),
      );
      assert.equal(err.code, "app.v1.secret");
      assert.equal(err.message, "only for you");
      assert.equal(err.details.get("from")?.asString(), "fixture");
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: e2e.wrong_key
  it("e2e.wrong_key", async () => {
    const grant = await openTunnel([FIXTURE], true);
    const wrongKey = (await core.E2EKeyPair.generate(nodeCrypto)).publicKey;
    const badGrant = new core.TunnelGrant(grant.routerUrl, grant.credential, grant.instanceId, grant.tunnelId, wrongKey);
    const tunnel = core.Mesh.fromTunnel(badGrant);
    try {
      const err = await expectMeshError(() => tunnel.unary(FIXTURE, "echo", { value: 1, text: "x" }, EchoCodec, EchoCodec));
      assert.equal(err.code, core.ErrorCodes.UNAUTHENTICATED);
      assert.equal(err.reason, "e2e_handshake_failed");
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: e2e.handshake_instance_offline
  it("e2e.handshake_instance_offline", async () => {
    const grant = await openTunnel([FIXTURE], true);
    await env.stopFixture();
    const tunnel = core.Mesh.fromTunnel(grant);
    try {
      const err = await expectMeshError(() => tunnel.unary(FIXTURE, "echo", { value: 1, text: "x" }, EchoCodec, EchoCodec));
      assert.equal(err.code, core.ErrorCodes.UNAVAILABLE);
      assert.equal(err.retryable, true);
      assert.equal(err.reason, "instance_offline");
      assert.equal(err.stage, "e2e_handshake");

      await env.startFixture();
      let ok = null;
      for (let i = 0; i < 40; i++) {
        try {
          ok = await tunnel.unary(FIXTURE, "echo", { value: 2, text: "back" }, EchoCodec, EchoCodec);
          break;
        } catch (e) {
          if (e instanceof core.MeshCallError && e.reason === "instance_offline") {
            await new Promise((r) => setTimeout(r, 50));
          } else {
            throw e;
          }
        }
      }
      assert.equal(ok?.value, 2);
    } finally {
      tunnel.close();
      await env.startFixture().catch(() => {});
    }
  });

  // conformance-scenario: e2e.required
  it("e2e.required", async () => {
    const err = await expectMeshError(() => openTunnel([VAULT], false));
    assert.equal(err.code, core.ErrorCodes.PERMISSION_DENIED);
    assert.equal(err.reason, "tunnel_rejected");
  });

  // conformance-scenario: e2e.agreement
  it("e2e.agreement", async () => {
    const grant = await openTunnel([FIXTURE], true);
    const missingKey = new core.TunnelGrant(grant.routerUrl, grant.credential, grant.instanceId, grant.tunnelId, undefined);
    assert.throws(() => core.Mesh.fromTunnel(missingKey), core.ConfigurationError);
  });

  // conformance-scenario: e2e.session_lost
  it("e2e.session_lost", async () => {
    const grant = await openTunnel([FIXTURE], true);
    const tunnel = core.Mesh.fromTunnel(grant);
    try {
      await tunnel.unary(FIXTURE, "echo", { value: 1, text: "first" }, EchoCodec, EchoCodec);
      await env.restartFixture();
      const echo = await tunnel.unary(
        FIXTURE,
        "echo",
        { value: 2, text: "second" },
        EchoCodec,
        EchoCodec,
        core.CallOptions.DEFAULT.withTimeoutMs(10000),
      );
      assert.equal(echo.value, 2);
    } finally {
      tunnel.close();
    }
  });

  // --- Mutual Auth & Pairing (IK / IKpsk2) ---

  // conformance-scenario: e2e.ik
  it("e2e.ik", async () => {
    const grant = await openTunnel([FIXTURE, PAIRED], true);
    const identity = new core.E2EIdentity(env.e2eClientKey, grant.instanceId);
    const tunnel = core.Mesh.fromTunnel(grant, identity);
    try {
      const peer = await tunnel.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec);
      assert.equal(peer.get("protocol")?.asString(), core.NoiseProtocolKind.IK);
      assert.equal(
        peer.get("peer_key")?.asString(),
        await core.E2EKeyPair.publicKeyOf(env.e2eClientKey, nodeCrypto),
      );
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: e2e.ik_unknown_key
  it("e2e.ik_unknown_key", async () => {
    const grant = await openTunnel([FIXTURE, PAIRED], true);
    const unknownPriv = (await core.E2EKeyPair.generate(nodeCrypto)).privateKey;
    const identity = new core.E2EIdentity(unknownPriv, grant.instanceId);
    const tunnel = core.Mesh.fromTunnel(grant, identity);
    try {
      const err = await expectMeshError(() => tunnel.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec));
      assert.equal(err.code, core.ErrorCodes.UNAUTHENTICATED);
      assert.equal(err.reason, "e2e_handshake_failed");
      assert.equal(err.retryable, false);
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: e2e.peer_required
  it("e2e.peer_required", async () => {
    const grant = await openTunnel([FIXTURE, PAIRED], true);
    const tunnel = core.Mesh.fromTunnel(grant); // NK (no identity)
    try {
      const denied = await expectMeshError(() => tunnel.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec));
      assert.equal(denied.code, core.ErrorCodes.PERMISSION_DENIED);
      assert.equal(denied.reason, "e2e_peer_required");
      const ok = await tunnel.unary(FIXTURE, "echo", { value: 3, text: "nk-ok" }, EchoCodec, EchoCodec);
      assert.equal(ok.value, 3);
    } finally {
      tunnel.close();
    }
  });

  // conformance-scenario: e2e.pairing
  it("e2e.pairing", async () => {
    const pairing = env.e2ePairings[0];
    const clientPair = await core.E2EKeyPair.generate(nodeCrypto);
    const grant1 = await openTunnel([FIXTURE, PAIRED], true);
    const t1 = core.Mesh.fromTunnel(grant1, new core.E2EIdentity(clientPair.privateKey, grant1.instanceId, pairing));
    try {
      const peer = await t1.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec);
      assert.equal(peer.get("protocol")?.asString(), core.NoiseProtocolKind.IKpsk2);
      assert.equal(peer.get("pairing_id")?.asString(), pairing.id);
    } finally {
      t1.close();
    }

    // Reusing spent pairing with another key fails with pairing_unknown.
    const otherPair = await core.E2EKeyPair.generate(nodeCrypto);
    const grant2 = await openTunnel([FIXTURE, PAIRED], true);
    const t2 = core.Mesh.fromTunnel(grant2, new core.E2EIdentity(otherPair.privateKey, grant2.instanceId, pairing));
    try {
      const spent = await expectMeshError(() => t2.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec));
      assert.equal(spent.code, core.ErrorCodes.UNAUTHENTICATED);
      assert.equal(spent.reason, "pairing_unknown");
    } finally {
      t2.close();
    }

    // New client with the paired key and no pairing connects via IK.
    const grant3 = await openTunnel([FIXTURE, PAIRED], true);
    const t3 = core.Mesh.fromTunnel(grant3, new core.E2EIdentity(clientPair.privateKey, grant3.instanceId));
    try {
      const peer = await t3.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec);
      assert.equal(peer.get("protocol")?.asString(), core.NoiseProtocolKind.IK);
    } finally {
      t3.close();
    }
  });

  // conformance-scenario: e2e.pairing_wrong_psk
  it("e2e.pairing_wrong_psk", async () => {
    const pairing = env.e2ePairings[1];
    const clientPair = await core.E2EKeyPair.generate(nodeCrypto);
    const wrongPsk = core.base64UrlEncode(nodeCrypto.randomBytes(32));

    const grant1 = await openTunnel([FIXTURE, PAIRED], true);
    const t1 = core.Mesh.fromTunnel(
      grant1,
      new core.E2EIdentity(clientPair.privateKey, grant1.instanceId, new core.E2EPairing(pairing.id, wrongPsk)),
    );
    try {
      const err = await expectMeshError(() => t1.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec));
      assert.equal(err.code, core.ErrorCodes.UNAUTHENTICATED);
      assert.equal(err.reason, "e2e_handshake_failed");
    } finally {
      t1.close();
    }

    // Pairing was not spent: right PSK now succeeds.
    const grant2 = await openTunnel([FIXTURE, PAIRED], true);
    const t2 = core.Mesh.fromTunnel(grant2, new core.E2EIdentity(clientPair.privateKey, grant2.instanceId, pairing));
    try {
      const peer = await t2.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec);
      assert.equal(peer.get("protocol")?.asString(), core.NoiseProtocolKind.IKpsk2);
    } finally {
      t2.close();
    }
  });

  // conformance-scenario: e2e.pairing_reconnect
  it("e2e.pairing_reconnect", async () => {
    const pairing = env.e2ePairings[2];
    const clientPair = await core.E2EKeyPair.generate(nodeCrypto);
    const grant = await openTunnel([FIXTURE, PAIRED], true);
    const t = core.Mesh.fromTunnel(grant, new core.E2EIdentity(clientPair.privateKey, grant.instanceId, pairing));
    try {
      const first = await t.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec);
      assert.equal(first.get("protocol")?.asString(), core.NoiseProtocolKind.IKpsk2);

      await env.pauseRouter();
      const alive = await t.checkConnection(150);
      assert.equal(alive, false);
      await env.resumeRouter();

      const second = await t.unary(PAIRED, "peer", {}, EmptyCodec, AnyObjCodec);
      assert.equal(second.get("protocol")?.asString(), core.NoiseProtocolKind.IK);
    } finally {
      t.close();
      await env.resumeRouter().catch(() => {});
    }
  });

  // --- Reconnect, Failover & Dynamic Credential Source ---

  // conformance-scenario: reconnect.router_restart
  it("reconnect.router_restart", async () => {
    const m = env.mesh();
    try {
      const stream = await m.serverStream(FIXTURE, "count", objFrom({ n: 1000, gap_ms: 20 }), AnyObjCodec, AnyObjCodec);
      await stream.next();
      await env.restartRouter();
      const err = await expectMeshError(async () => {
        while ((await stream.next()) !== null) {}
      });
      assert.equal(err.code, core.ErrorCodes.UNAVAILABLE);
      assert.equal(err.retryable, true);

      const ok = await m.unary(FIXTURE, "echo", { value: 42, text: "reconnected" }, EchoCodec, EchoCodec);
      assert.equal(ok.value, 42);
    } finally {
      m.close();
    }
  });

  // conformance-scenario: reconnect.dead_socket
  it("reconnect.dead_socket", async () => {
    const opts = new core.MeshOptions();
    opts.pingIntervalMs = 100;
    opts.pingTimeoutMs = 150;
    const m = env.mesh(opts);
    try {
      const stream = await m.serverStream(FIXTURE, "count", objFrom({ n: 1000, gap_ms: 30 }), AnyObjCodec, AnyObjCodec);
      await stream.next();
      await env.pauseRouter();
      const err = await expectMeshError(async () => {
        while ((await stream.next()) !== null) {}
      });
      assert.equal(err.code, core.ErrorCodes.UNAVAILABLE);
      assert.equal(err.retryable, true);

      await env.resumeRouter();
      const ok = await m.unary(FIXTURE, "echo", { value: 77, text: "back" }, EchoCodec, EchoCodec);
      assert.equal(ok.value, 77);
    } finally {
      m.close();
      await env.resumeRouter().catch(() => {});
    }
  });

  // conformance-scenario: reconnect.failover
  it("reconnect.failover", async () => {
    const deadPort = await getUnusedPort();
    const router = new core.Router([`ws://127.0.0.1:${deadPort}`, env.routerUrl]);
    const m = core.Mesh.create(router);
    try {
      const ok = await m.unary(FIXTURE, "echo", { value: 88, text: "failover" }, EchoCodec, EchoCodec);
      assert.equal(ok.value, 88);
      assert.equal(m.endpoint, env.routerUrl);
    } finally {
      m.close();
    }
  });

  // conformance-scenario: auth.credential_source
  it("auth.credential_source", async () => {
    const grant1 = await openTunnel([FIXTURE], true);
    const grant2 = await openTunnel([FIXTURE], true);
    const revokedGrant = await openTunnel([FIXTURE], true);
    await mesh.tunnels.revoke(revokedGrant.tunnelId);

    const queue = [grant1.credential, grant2.credential, revokedGrant.credential, revokedGrant.credential];
    let idx = 0;
    const source = async () => {
      const cred = queue[Math.min(idx, queue.length - 1)];
      idx++;
      return cred;
    };

    const m = core.Mesh.fromTunnelSource(core.Router.fromUrl(env.routerUrl), source, env.e2eKey);
    try {
      const ok1 = await m.unary(FIXTURE, "echo", { value: 1, text: "cred1" }, EchoCodec, EchoCodec);
      assert.equal(ok1.value, 1);

      // Revoke first tunnel; next call fetches grant2 from source and succeeds.
      await mesh.tunnels.revoke(grant1.tunnelId);
      // Wait briefly for close frame to propagate.
      await new Promise((r) => setTimeout(r, 80));
      const ok2 = await m.unary(FIXTURE, "echo", { value: 2, text: "cred2" }, EchoCodec, EchoCodec);
      assert.equal(ok2.value, 2);

      // Revoke second tunnel; source now only returns revokedGrant -> fails unauthenticated.
      await mesh.tunnels.revoke(grant2.tunnelId);
      await new Promise((r) => setTimeout(r, 80));
      const denied = await expectMeshError(() => m.unary(FIXTURE, "echo", { value: 3, text: "revoked" }, EchoCodec, EchoCodec));
      assert.equal(denied.code, core.ErrorCodes.UNAUTHENTICATED);
    } finally {
      m.close();
    }
  });
});
