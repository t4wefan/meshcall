import { describe, expect, it } from "@ohos/hypium";
import {
  base64UrlDecode,
  base64UrlEncode,
  ClientHandshake,
  confirmAad,
  credentialDigest,
  E2EIdentity,
  E2EKeyPair,
  E2EPairing,
  E2ESession,
  Frame,
  HarmonyCrypto,
  hexEncode,
  JsonObject,
  JsonValue,
  NoiseHandshake,
  NoiseHandshakeOptions,
  NoiseProtocolKind,
  peerPrologue,
  tunnelPrologue,
  utf8Decode,
  utf8Encode,
} from "../../../../Index";

function unhex(text: string): Uint8Array {
  const out: Uint8Array = new Uint8Array(text.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(text.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

function mustB64(text: string): Uint8Array {
  const raw: Uint8Array | null = base64UrlDecode(text);
  if (raw === null) {
    throw new Error("Invalid base64url vector: " + text);
  }
  return raw;
}

class HandshakeVectorCase {
  public readonly protocol: NoiseProtocolKind;
  public readonly prologue: string;
  public readonly requestMessage: string;
  public readonly requestProtocol?: string;
  public readonly requestPairingId?: string;
  public readonly answerMessage: string;
  public readonly handshakeHash: string;
  public readonly session: string;
  public readonly confirmSession?: string;
  public readonly confirmCiphertext?: string;

  public constructor(
    protocol: NoiseProtocolKind,
    prologue: string,
    requestMessage: string,
    answerMessage: string,
    handshakeHash: string,
    session: string,
    requestProtocol?: string,
    requestPairingId?: string,
    confirmSession?: string,
    confirmCiphertext?: string,
  ) {
    this.protocol = protocol;
    this.prologue = prologue;
    this.requestMessage = requestMessage;
    this.requestProtocol = requestProtocol;
    this.requestPairingId = requestPairingId;
    this.answerMessage = answerMessage;
    this.handshakeHash = handshakeHash;
    this.session = session;
    this.confirmSession = confirmSession;
    this.confirmCiphertext = confirmCiphertext;
  }
}

// Canonical MeshCall conformance test vectors from meshcall-router/conformance/testdata/e2e_handshakes.json
const VECTOR_CREDENTIAL: string = "mtun_e2e.conformance-vector-credential";
const VECTOR_CREDENTIAL_DIGEST: string = "65a2a0710aadd037dd93c1b8e62f7bbe41c134789a887befa95d5c58a1d36802";
const VECTOR_INSTANCE_ID: string = "fixture-1";
const VECTOR_INSTANCE_PRIV: string = "f2Q4dPsSJ8EiBhFdvbnRyYR-anDlT9DQs8CH4I0hLws";
const VECTOR_INSTANCE_PUB: string = "3K1uDyFSsjCPBtPBWEKr0iBVNIW09L6uWvzrc_QcZkU";
const VECTOR_CLIENT_PRIV: string = "cMNhPie5IxG7f1dsK7llWEnlHTIGvTIASY-nBV_K0po";
const VECTOR_CLIENT_PUB: string = "MRJyDK8_WHhkbf66vIDbrTma_-dPXKAMhsz4kAaBjDQ";
const VECTOR_INSTANCE_EPH: string = "_7pc1H-dgoIFNEXV8renc0jrrkOkEjKibJQYT3k6LH0";
const VECTOR_CLIENT_EPH: string = "G6VLsMQswBg1-Gcx0bU5UZWxWOHrAx5BftQr89zQK8s";
const VECTOR_PAIRING_ID: string = "pair-vector";
const VECTOR_PAIRING_PSK: string = "z9rxSEue1OeVDLC2fWYqyu-mRCng57wVWWoJcQZ-_jg";

const VECTOR_CASES: Array<HandshakeVectorCase> = [
  new HandshakeVectorCase(
    NoiseProtocolKind.NK,
    "meshcall-e2e/1|65a2a0710aadd037dd93c1b8e62f7bbe41c134789a887befa95d5c58a1d36802",
    "FB8LXRSz981VRAXp7FJKFwmoRuIV3cQ6cmLgD58Otm8yv2c73jT585MMwAOOgWd8",
    "KoZcjkIHzOAKNiXQs3pJA00Rsdurk-Tpvb7KgbyLHDVdbstSL7pgT2cKx78SpAFU",
    "58cd9a2da0d6fb7a28f3238a037955cfce981edecf77fde1c1c28baa9c88d654",
    "58cd9a2da0d6fb7a28f3238a037955cf",
  ),
  new HandshakeVectorCase(
    NoiseProtocolKind.IK,
    "meshcall-e2e/1|65a2a0710aadd037dd93c1b8e62f7bbe41c134789a887befa95d5c58a1d36802|fixture-1",
    "FB8LXRSz981VRAXp7FJKFwmoRuIV3cQ6cmLgD58Otm9GWD6MnjFxp-uNxqsFlQsPRli6ul5NekFkWfZG8gWiYffm6Yq9biwtw9Sjm1juN6YKtZMgap-H22DM0GjPlNcH",
    "KoZcjkIHzOAKNiXQs3pJA00Rsdurk-Tpvb7KgbyLHDVhKIx2MU55LpeAE5NblnVH",
    "49a2edae576f86e8c74be0334cdbf208e7b447e312521f64ad931e8a008828df",
    "49a2edae576f86e8c74be0334cdbf208",
    "Noise_IK_25519_AESGCM_SHA256",
  ),
  new HandshakeVectorCase(
    NoiseProtocolKind.IKpsk2,
    "meshcall-e2e/1|65a2a0710aadd037dd93c1b8e62f7bbe41c134789a887befa95d5c58a1d36802|fixture-1",
    "FB8LXRSz981VRAXp7FJKFwmoRuIV3cQ6cmLgD58Otm8nH5VHmIVtUtzLolgK5QSxmORg2SDpCBw1Vc6VRB4tKWYaDl0ZtnLu7ByU8myQ8pJPqCEu1sO4mezs_KCqfhob",
    "KoZcjkIHzOAKNiXQs3pJA00Rsdurk-Tpvb7KgbyLHDUkqG3r-x30rOcMUt-qdHbp",
    "23f489ee16839c6ac627b03317514719ea0884eb96efbdddeccc00682ff0599b",
    "23f489ee16839c6ac627b03317514719",
    "Noise_IKpsk2_25519_AESGCM_SHA256",
    "pair-vector",
    "23f489ee16839c6ac627b03317514719",
    "AAAAAAAAAACGcrm1RNeAxN2OeLORg5s1f-k",
  ),
];

export default function harmonyCryptoTest(): void {
  describe("HarmonyCrypto_OnDevice", () => {
    const crypto: HarmonyCrypto = HarmonyCrypto.INSTANCE;

    it("sha256_and_hmac_sha256_vectors", 0, async () => {
      const emptyHash: Uint8Array = await crypto.sha256(new Uint8Array(0));
      expect(hexEncode(emptyHash)).assertEqual("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855");

      const abcHash: Uint8Array = await crypto.sha256(utf8Encode("abc"));
      expect(hexEncode(abcHash)).assertEqual("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");

      // RFC 4231 Test Case 2: key="Jefe", data="what do ya want for nothing?"
      const mac: Uint8Array = await crypto.hmacSha256(
        utf8Encode("Jefe"),
        utf8Encode("what do ya want for nothing?"),
      );
      expect(hexEncode(mac)).assertEqual("5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843");

      // HMAC with empty data (used by Noise HKDF).
      const emptyMac: Uint8Array = await crypto.hmacSha256(new Uint8Array(32), new Uint8Array(0));
      expect(emptyMac.length).assertEqual(32);

      const rnd: Uint8Array = crypto.randomBytes(32);
      expect(rnd.length).assertEqual(32);
    });

    it("x25519_rfc7748_and_keygen", 0, async () => {
      // RFC 7748 Section 6.1 test vector
      const alicePriv: Uint8Array = unhex("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a");
      const alicePubExpected: string = "8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a";
      const bobPriv: Uint8Array = unhex("5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb");
      const bobPubExpected: string = "de9edb7d7b7dc1b4d35b61c2ece435373f8343c85b78674dadfc7e146f882b4f";
      const sharedExpected: string = "4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742";

      const alicePub: Uint8Array = await crypto.x25519PublicKeyFromPrivate(alicePriv);
      const bobPub: Uint8Array = await crypto.x25519PublicKeyFromPrivate(bobPriv);
      expect(hexEncode(alicePub)).assertEqual(alicePubExpected);
      expect(hexEncode(bobPub)).assertEqual(bobPubExpected);

      const ab: Uint8Array = await crypto.x25519SharedSecret(alicePriv, bobPub);
      const ba: Uint8Array = await crypto.x25519SharedSecret(bobPriv, alicePub);
      expect(hexEncode(ab)).assertEqual(sharedExpected);
      expect(hexEncode(ba)).assertEqual(sharedExpected);

      // Generated key pair round-trip
      const kp1 = await crypto.x25519GenerateKeyPair();
      const kp2 = await crypto.x25519GenerateKeyPair();
      expect(kp1.privateKey.length).assertEqual(32);
      expect(kp1.publicKey.length).assertEqual(32);
      const derived1: Uint8Array = await crypto.x25519PublicKeyFromPrivate(kp1.privateKey);
      expect(hexEncode(derived1)).assertEqual(hexEncode(kp1.publicKey));
      const s1: Uint8Array = await crypto.x25519SharedSecret(kp1.privateKey, kp2.publicKey);
      const s2: Uint8Array = await crypto.x25519SharedSecret(kp2.privateKey, kp1.publicKey);
      expect(hexEncode(s1)).assertEqual(hexEncode(s2));
    });

    it("aes256_gcm_empty_and_nonempty_edge_cases", 0, async () => {
      // Exact cross-platform vectors (verified against Node OpenSSL / NIST SP 800-38D)
      const vecKey: Uint8Array = new Uint8Array(32).fill(0x11);
      const vecNonce: Uint8Array = new Uint8Array(12).fill(0x22);
      const vecAad: Uint8Array = utf8Encode("abc");
      const vecPt: Uint8Array = utf8Encode("hello");

      const v1: Uint8Array = await crypto.aes256GcmSeal(vecKey, vecNonce, vecPt, vecAad);
      expect(hexEncode(v1)).assertEqual("7f926b25af9a683ca5cbf7b92cca7c0e7a5a91c645");
      expect(utf8Decode(await crypto.aes256GcmOpen(vecKey, vecNonce, v1, vecAad))).assertEqual("hello");

      const v3: Uint8Array = await crypto.aes256GcmSeal(vecKey, vecNonce, vecPt, new Uint8Array(0));
      expect(hexEncode(v3)).assertEqual("7f926b25af76ef1418445d55ffaefd03a243ad7d9a");
      expect(utf8Decode(await crypto.aes256GcmOpen(vecKey, vecNonce, v3, new Uint8Array(0)))).assertEqual("hello");

      const v4: Uint8Array = await crypto.aes256GcmSeal(vecKey, vecNonce, new Uint8Array(0), new Uint8Array(0));
      expect(hexEncode(v4)).assertEqual("260eedd2b53aa11680e50715f5205dff");
      expect((await crypto.aes256GcmOpen(vecKey, vecNonce, v4, new Uint8Array(0))).length).assertEqual(0);

      const v2: Uint8Array = await crypto.aes256GcmSeal(vecKey, vecNonce, new Uint8Array(0), vecAad);
      expect(hexEncode(v2)).assertEqual("4898f78eaf74bfaf9b255bb590553ed5");
      expect((await crypto.aes256GcmOpen(vecKey, vecNonce, v2, vecAad)).length).assertEqual(0);

      // Tampered tag MUST reject
      const tampered: Uint8Array = new Uint8Array(v1);
      tampered[tampered.length - 1] = tampered[tampered.length - 1] ^ 0x01;
      let rejected: boolean = false;
      try {
        await crypto.aes256GcmOpen(vecKey, vecNonce, tampered, vecAad);
      } catch (_err) {
        rejected = true;
      }
      expect(rejected).assertTrue();
    });

    it("meshcall_e2e_handshakes_vectors_nk_ik_ikpsk2", 0, async () => {
      const digest: string = await credentialDigest(crypto, VECTOR_CREDENTIAL);
      expect(digest).assertEqual(VECTOR_CREDENTIAL_DIGEST);

      const instPub: string = await E2EKeyPair.publicKeyOf(VECTOR_INSTANCE_PRIV, crypto);
      expect(instPub).assertEqual(VECTOR_INSTANCE_PUB);

      const identity: E2EIdentity = new E2EIdentity(
        VECTOR_CLIENT_PRIV,
        VECTOR_INSTANCE_ID,
        new E2EPairing(VECTOR_PAIRING_ID, VECTOR_PAIRING_PSK),
      );
      const clientPub: string = await E2EKeyPair.publicKeyOf(identity.privateKey, crypto);
      expect(clientPub).assertEqual(VECTOR_CLIENT_PUB);

      for (let i = 0; i < VECTOR_CASES.length; i++) {
        const c: HandshakeVectorCase = VECTOR_CASES[i];
        const isNk: boolean = c.protocol === NoiseProtocolKind.NK;
        const isIk: boolean = c.protocol === NoiseProtocolKind.IK;
        const hs: ClientHandshake = await ClientHandshake.create(
          crypto,
          VECTOR_INSTANCE_PUB,
          "hs",
          VECTOR_CREDENTIAL,
          isNk ? undefined : identity,
          isIk,
          mustB64(VECTOR_CLIENT_EPH),
        );
        const reqObj: JsonObject | undefined = hs.frame.payload.asObject();
        expect(reqObj !== undefined).assertTrue();
        if (reqObj !== undefined) {
          expect(reqObj.get("message")?.asString()).assertEqual(c.requestMessage);
          if (c.requestProtocol !== undefined) {
            expect(reqObj.get("protocol")?.asString()).assertEqual(c.requestProtocol);
          }
          if (c.requestPairingId !== undefined) {
            expect(reqObj.get("pairing_id")?.asString()).assertEqual(c.requestPairingId);
          }
        }

        const prologue: Uint8Array = isNk ? tunnelPrologue(digest) : peerPrologue(digest, VECTOR_INSTANCE_ID);
        expect(utf8Decode(prologue)).assertEqual(c.prologue);

        const responder: NoiseHandshake = await NoiseHandshake.create(
          crypto,
          new NoiseHandshakeOptions(
            c.protocol,
            false,
            prologue,
            mustB64(VECTOR_INSTANCE_PRIV),
            undefined,
            c.protocol === NoiseProtocolKind.IKpsk2 ? mustB64(VECTOR_PAIRING_PSK) : undefined,
            mustB64(VECTOR_INSTANCE_EPH),
          ),
        );
        await responder.readMessage(mustB64(c.requestMessage));
        const answerMsg: string = base64UrlEncode(await responder.writeMessage());
        expect(answerMsg).assertEqual(c.answerMessage);
        const serverSess: E2ESession = await responder.split();

        const replyFields: JsonObject = new Map<string, JsonValue>();
        replyFields.set("call_id", JsonValue.fromString("hs"));
        const answerPayload: JsonObject = new Map<string, JsonValue>();
        answerPayload.set("message", JsonValue.fromString(answerMsg));
        replyFields.set("payload", JsonValue.fromObject(answerPayload));
        const clientSess: E2ESession = await hs.finish(new Frame("call.result", replyFields));
        expect(hexEncode(clientSess.hash)).assertEqual(c.handshakeHash);
        expect(clientSess.id).assertEqual(c.session);
        expect(serverSess.id).assertEqual(c.session);

        if (c.confirmSession !== undefined && c.confirmCiphertext !== undefined) {
          const confirmFrame: Frame = await ClientHandshake.confirmFrame(clientSess, "confirm");
          const confirmObj: JsonObject | undefined = confirmFrame.payload.asObject();
          expect(confirmObj !== undefined).assertTrue();
          if (confirmObj !== undefined) {
            expect(confirmObj.get("session")?.asString()).assertEqual(c.confirmSession);
            expect(confirmObj.get("confirm")?.asString()).assertEqual(c.confirmCiphertext);
          }
          const opened: Uint8Array = await serverSess.open(c.confirmCiphertext, confirmAad(c.session));
          expect(utf8Decode(opened)).assertEqual("{}");
        }
      }
    });

    it("e2e_session_replay_window_on_device", 0, async () => {
      const key: Uint8Array = crypto.randomBytes(32);
      const hash: Uint8Array = crypto.randomBytes(32);
      const sender: E2ESession = new E2ESession(crypto, hash, key, key);
      const receiver: E2ESession = new E2ESession(crypto, hash, key, key);
      const aad: Uint8Array = utf8Encode("harmony-replay-aad");

      const f0: string = await sender.seal(utf8Encode("m0"), aad);
      const f1: string = await sender.seal(utf8Encode("m1"), aad);
      expect(utf8Decode(await receiver.open(f1, aad))).assertEqual("m1");
      expect(utf8Decode(await receiver.open(f0, aad))).assertEqual("m0");

      let replayed: boolean = false;
      try {
        await receiver.open(f0, aad);
      } catch (_err) {
        replayed = true;
      }
      expect(replayed).assertTrue();
    });
  });
}
