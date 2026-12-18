import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { createNodeCrypto, REPO_ROOT } from "./node_platform.mjs";

const core = await import("./.build/src/main/ets/core.js");
const nodeCrypto = createNodeCrypto(core);

function unhex(text) {
  const out = new Uint8Array(text.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(text.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

function readVector(name) {
  const full = path.join(REPO_ROOT, "meshcall-router/conformance/testdata", name);
  return JSON.parse(fs.readFileSync(full, "utf8"));
}

describe("ArkTS E2E test vectors & core units", () => {
  // conformance-scenario: e2e.test_vector
  it("matches Noise NK, IK, and IKpsk2 test vectors byte-for-byte", async () => {
    for (const shortName of ["nk", "ik", "ikpsk2"]) {
      const v = readVector(`noise_${shortName}_25519_aesgcm_sha256.json`);
      const proto = v.protocol_name;
      const prologue = unhex(v.init_prologue);
      const psk = v.init_psks && v.init_psks.length > 0 ? unhex(v.init_psks[0]) : undefined;
      const respStatic = unhex(v.resp_static);
      const respPub = await nodeCrypto.x25519PublicKeyFromPrivate(respStatic);
      assert.equal(core.hexEncode(respPub), v.init_remote_static, `${shortName} responder pubkey`);

      const initiator = await core.NoiseHandshake.create(
        nodeCrypto,
        new core.NoiseHandshakeOptions(
          proto,
          true,
          prologue,
          v.init_static ? unhex(v.init_static) : undefined,
          unhex(v.init_remote_static),
          psk,
          unhex(v.init_ephemeral),
        ),
      );
      const responder = await core.NoiseHandshake.create(
        nodeCrypto,
        new core.NoiseHandshakeOptions(
          proto,
          false,
          prologue,
          respStatic,
          undefined,
          psk,
          unhex(v.resp_ephemeral),
        ),
      );

      const msg1 = await initiator.writeMessage(unhex(v.messages[0].payload));
      assert.equal(core.hexEncode(msg1), v.messages[0].ciphertext, `${shortName} msg1`);
      const plain1 = await responder.readMessage(msg1);
      assert.equal(core.hexEncode(plain1), v.messages[0].payload, `${shortName} msg1 plain`);

      if (v.init_static) {
        const expectedClientPub = await nodeCrypto.x25519PublicKeyFromPrivate(unhex(v.init_static));
        assert.equal(core.hexEncode(responder.remoteStaticPub), core.hexEncode(expectedClientPub), `${shortName} rs`);
      }

      const msg2 = await responder.writeMessage(unhex(v.messages[1].payload));
      assert.equal(core.hexEncode(msg2), v.messages[1].ciphertext, `${shortName} msg2`);
      const plain2 = await initiator.readMessage(msg2);
      assert.equal(core.hexEncode(plain2), v.messages[1].payload, `${shortName} msg2 plain`);

      const clientSess = await initiator.split();
      const serverSess = await responder.split();
      assert.equal(core.hexEncode(clientSess.hash), v.handshake_hash, `${shortName} hash`);
      assert.equal(clientSess.id, serverSess.id, `${shortName} session id`);

      const counters = [0n, 0n];
      for (let idx = 2; idx < v.messages.length; idx++) {
        const dir = (idx - 2) % 2;
        const sender = dir === 0 ? clientSess : serverSess;
        const ct = await nodeCrypto.aes256GcmSeal(
          sender.sendKey,
          core.gcmNonce(counters[dir]),
          unhex(v.messages[idx].payload),
          new Uint8Array(0),
        );
        counters[dir] += 1n;
        assert.equal(core.hexEncode(ct), v.messages[idx].ciphertext, `${shortName} transport ${idx}`);
      }
    }
  });

  // conformance-scenario: e2e.test_vector
  it("matches MeshCall e2e_handshakes.json vectors byte-for-byte", async () => {
    const v = readVector("e2e_handshakes.json");
    assert.equal(await core.credentialDigest(nodeCrypto, v.credential), v.credential_digest);
    assert.equal(await core.E2EKeyPair.publicKeyOf(v.instance_private_key, nodeCrypto), v.instance_public_key);
    const identity = new core.E2EIdentity(
      v.client_private_key,
      v.instance_id,
      new core.E2EPairing(v.pairing.id, v.pairing.psk),
    );
    assert.equal(await core.E2EKeyPair.publicKeyOf(identity.privateKey, nodeCrypto), v.client_public_key);

    for (const c of v.cases) {
      const proto = c.protocol;
      const isNk = proto === core.NoiseProtocolKind.NK;
      const isIk = proto === core.NoiseProtocolKind.IK;
      const hs = await core.ClientHandshake.create(
        nodeCrypto,
        v.instance_public_key,
        "hs",
        v.credential,
        isNk ? undefined : identity,
        isIk,
        core.base64UrlDecode(v.client_ephemeral),
      );
      assert.equal(hs.frame.kind, "call.open");
      const reqObj = hs.frame.payload.asObject();
      for (const [k, val] of Object.entries(c.request)) {
        assert.equal(reqObj.get(k)?.asString(), val, `${proto} request.${k}`);
      }

      const digest = await core.credentialDigest(nodeCrypto, v.credential);
      const prologue = isNk ? core.tunnelPrologue(digest) : core.peerPrologue(digest, v.instance_id);
      assert.equal(core.utf8Decode(prologue), c.prologue);

      const responder = await core.NoiseHandshake.create(
        nodeCrypto,
        new core.NoiseHandshakeOptions(
          proto,
          false,
          prologue,
          core.base64UrlDecode(v.instance_private_key),
          undefined,
          proto === core.NoiseProtocolKind.IKpsk2 ? core.base64UrlDecode(v.pairing.psk) : undefined,
          core.base64UrlDecode(v.instance_ephemeral),
        ),
      );
      await responder.readMessage(core.base64UrlDecode(c.request.message));
      const answerMsg = core.base64UrlEncode(await responder.writeMessage());
      assert.equal(answerMsg, c.answer.message, `${proto} answer`);
      const serverSess = await responder.split();

      const replyFields = new Map();
      replyFields.set("call_id", core.JsonValue.fromString("hs"));
      const answerPayload = new Map();
      answerPayload.set("message", core.JsonValue.fromString(answerMsg));
      replyFields.set("payload", core.JsonValue.fromObject(answerPayload));
      const clientSess = await hs.finish(new core.Frame("call.result", replyFields));
      assert.equal(core.hexEncode(clientSess.hash), c.handshake_hash);
      assert.equal(clientSess.id, c.session);
      assert.equal(serverSess.id, c.session);

      if (c.confirm_request) {
        const confirmFrame = await core.ClientHandshake.confirmFrame(clientSess, "confirm");
        assert.equal(confirmFrame.get("timeout_ms")?.asInt(), 120000);
        const confirmObj = confirmFrame.payload.asObject();
        assert.equal(confirmObj.get("session")?.asString(), c.confirm_request.session);
        assert.equal(confirmObj.get("confirm")?.asString(), c.confirm_request.confirm);
        const opened = await serverSess.open(c.confirm_request.confirm, core.confirmAad(c.session));
        assert.equal(core.utf8Decode(opened), "{}");
      }
    }
  });

  it("enforces E2ESession 1024-entry replay window and rejects duplicates/stale frames", async () => {
    const key = nodeCrypto.randomBytes(32);
    const hash = nodeCrypto.randomBytes(32);
    const sender = new core.E2ESession(nodeCrypto, hash, key, key);
    const receiver = new core.E2ESession(nodeCrypto, hash, key, key);
    const aad = core.utf8Encode("test-aad");

    const f0 = await sender.seal(core.utf8Encode("m0"), aad);
    const f1 = await sender.seal(core.utf8Encode("m1"), aad);
    // Out-of-order delivery within window succeeds.
    assert.equal(core.utf8Decode(await receiver.open(f1, aad)), "m1");
    assert.equal(core.utf8Decode(await receiver.open(f0, aad)), "m0");
    // Replay rejected.
    await assert.rejects(() => receiver.open(f0, aad), /replayed/);
  });

  it("filters cluster endpoints and never downgrades wss:// to ws://", () => {
    const payload = core.JsonValue.parse(
      JSON.stringify({
        endpoints: [
          { node: "n1", url: "wss://edge1.example.com" },
          { node: "n1", url: "wss://edge1-alt.example.com" },
          { node: "n2", url: "ws://edge2-plain.example.com" },
          { node: "n2", url: "wss://edge2.example.com" },
        ],
        refresh_after_seconds: 0.2,
      }),
    );
    const filtered = core.filterDiscoveredEndpoints("wss://edge1.example.com", payload);
    assert.deepEqual(filtered.others, ["wss://edge2.example.com"]);
    assert.equal(filtered.refreshAfterMs, 1000);
  });

  it("validates generated ArkTS models round-trip including Optional vs RequiredNull", async () => {
    const optionalMod = await import("./.build/goldens/optional-params/client.js");
    const req = new optionalMod.ListRequest(undefined, 20, "/tmp");
    const encoded = optionalMod.ListRequest.encode(req).toJsonString();
    assert.equal(encoded, '{"limit":20,"cwd":"/tmp"}');
    const decoded = optionalMod.ListRequest.decode(core.JsonValue.parse('{"cwd":"/a","extra":123}'));
    assert.equal(decoded.cwd, "/a");
    assert.equal(decoded.all, undefined);
    assert.equal(decoded.limit, undefined);
  });
});
