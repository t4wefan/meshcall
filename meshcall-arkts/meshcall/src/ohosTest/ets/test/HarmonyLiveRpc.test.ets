import { abilityDelegatorRegistry } from "@kit.TestKit";
import { hilog } from "@kit.PerformanceAnalysisKit";
import { describe, expect, it } from "@ohos/hypium";
import {
  CallOptions,
  DuplexCall,
  E2EIdentity,
  E2EKeyPair,
  E2EPairing,
  ErrorCodes,
  HarmonyCrypto,
  JsonCodec,
  JsonCodecs,
  JsonObject,
  JsonValue,
  Mesh,
  MeshCallError,
  MeshOptions,
  NoiseProtocolKind,
  OpenedTunnel,
  OpenTunnelRequest,
  Router,
  RouterCredentials,
  ServerStream,
  TunnelGrant,
  TunnelScope,
} from "../../../../Index";

const FIXTURE: string = "conformance.v1.Fixture";
const PAIRED: string = "conformance.v1.Paired";

class LiveEnvParams {
  public readonly routerUrl: string;
  public readonly issuerUsername: string;
  public readonly issuerPassword: string;
  public readonly instanceId: string;
  public readonly e2eKey: string;
  public readonly e2eClientKey: string;
  public readonly e2ePairingId: string;
  public readonly e2ePairingPsk: string;

  public constructor(
    routerUrl: string,
    issuerUsername: string,
    issuerPassword: string,
    instanceId: string,
    e2eKey: string,
    e2eClientKey: string,
    e2ePairingId: string,
    e2ePairingPsk: string,
  ) {
    this.routerUrl = routerUrl;
    this.issuerUsername = issuerUsername;
    this.issuerPassword = issuerPassword;
    this.instanceId = instanceId;
    this.e2eKey = e2eKey;
    this.e2eClientKey = e2eClientKey;
    this.e2ePairingId = e2ePairingId;
    this.e2ePairingPsk = e2ePairingPsk;
  }
}

function readParam(params: Record<string, string>, key: string): string {
  const prefixed: string | undefined = params["-s " + key];
  if (prefixed !== undefined && prefixed.length > 0) {
    return prefixed;
  }
  const direct: string | undefined = params[key];
  return direct !== undefined ? direct : "";
}

function getLiveParams(): LiveEnvParams | null {
  const args: abilityDelegatorRegistry.AbilityDelegatorArgs = abilityDelegatorRegistry.getArguments();
  const params: Record<string, string> = args.parameters;
  const routerUrl: string = readParam(params, "routerUrl");
  if (routerUrl.length === 0) {
    if (readParam(params, "requireLive") === "1") {
      throw new Error("requireLive=1 but routerUrl was not passed via aa test -s routerUrl ...");
    }
    return null;
  }
  hilog.info(0x0000, "MeshCallTest", "Running live HarmonyOS RPC tests against %{public}s", routerUrl);
  return new LiveEnvParams(
    routerUrl,
    readParam(params, "issuerUsername"),
    readParam(params, "issuerPassword"),
    readParam(params, "instanceId"),
    readParam(params, "e2eKey"),
    readParam(params, "e2eClientKey"),
    readParam(params, "e2ePairingId"),
    readParam(params, "e2ePairingPsk"),
  );
}

class EchoMessage {
  public readonly value: number;
  public readonly text: string;

  public constructor(value: number, text: string) {
    this.value = value;
    this.text = text;
  }

  public static readonly CODEC: JsonCodec<EchoMessage> = new JsonCodec<EchoMessage>(
    (v: EchoMessage): JsonValue => {
      const o: JsonObject = new Map<string, JsonValue>();
      o.set("value", JsonCodecs.int.encode(v.value));
      o.set("text", JsonCodecs.string.encode(v.text));
      return JsonValue.fromObject(o);
    },
    (v: JsonValue, p: string): EchoMessage => {
      const o: JsonObject = JsonCodecs.decodeObject(v, p);
      return new EchoMessage(
        JsonCodecs.decodeRequired<number>(o, "value", p, JsonCodecs.int),
        JsonCodecs.decodeRequired<string>(o, "text", p, JsonCodecs.string),
      );
    },
  );
}

function createMesh(routerUrl: string): Mesh {
  return Mesh.create(Router.fromUrl(routerUrl));
}

async function openTunnel(env: LiveEnvParams, services: Array<string>, e2e: boolean): Promise<TunnelGrant> {
  const opts: MeshOptions = new MeshOptions();
  opts.credentials = RouterCredentials.basic(env.issuerUsername, env.issuerPassword);
  const issuer: Mesh = Mesh.create(Router.fromUrl(env.routerUrl), opts);
  try {
    const scopes: Array<TunnelScope> = [];
    for (let i = 0; i < services.length; i++) {
      scopes.push(new TunnelScope(services[i]));
    }
    const opened: OpenedTunnel = await issuer.tunnels.open(
      new OpenTunnelRequest(env.instanceId, scopes, "harmony-ohos-test", 3600, undefined, e2e ? env.e2eKey : undefined),
    );
    return opened.grant(env.routerUrl);
  } finally {
    issuer.close();
  }
}

export default function harmonyLiveRpcTest(): void {
  describe("HarmonyLiveRpc_OnDevice", () => {
    it("live_unary_errors_streams_and_duplex", 0, async () => {
      const env: LiveEnvParams | null = getLiveParams();
      if (env === null) {
        return;
      }
      const mesh: Mesh = createMesh(env.routerUrl);
      try {
        // 1. Unary round-trip with Unicode
        const echoed: EchoMessage = await mesh.unary<EchoMessage, EchoMessage>(
          FIXTURE,
          "echo",
          new EchoMessage(42, "héllo 鸿蒙 😀"),
          EchoMessage.CODEC,
          EchoMessage.CODEC,
        );
        expect(echoed.value).assertEqual(42);
        expect(echoed.text).assertEqual("héllo 鸿蒙 😀");

        // 2. Application error mapping
        const failReq: JsonObject = new Map<string, JsonValue>();
        failReq.set("code", JsonValue.fromString("app.v1.quota_exceeded"));
        failReq.set("message", JsonValue.fromString("no more"));
        failReq.set("retryable", JsonValue.fromBool(true));
        let caughtErr: MeshCallError | null = null;
        try {
          await mesh.unary<JsonObject, JsonObject>(
            FIXTURE,
            "fail",
            failReq,
            JsonCodecs.jsonObject,
            JsonCodecs.jsonObject,
          );
        } catch (err) {
          if (err instanceof MeshCallError) {
            caughtErr = err;
          }
        }
        expect(caughtErr !== null).assertTrue();
        if (caughtErr !== null) {
          expect(caughtErr.code).assertEqual("app.v1.quota_exceeded");
          expect(caughtErr.retryable).assertTrue();
        }

        // 3. Server stream with >16 credit backpressure replenishment
        const countReq: JsonObject = new Map<string, JsonValue>();
        countReq.set("n", JsonValue.fromNumber(40));
        countReq.set("gap_ms", JsonValue.fromNumber(0));
        const stream: ServerStream<JsonObject> = await mesh.serverStream<JsonObject, JsonObject>(
          FIXTURE,
          "count",
          countReq,
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        const items: Array<JsonObject> = await stream.collect();
        expect(items.length).assertEqual(40);
        expect(items[0].get("index")?.asInt()).assertEqual(0);
        expect(items[39].get("index")?.asInt()).assertEqual(39);

        // 4. Client stream sum
        const sumReq: JsonObject = new Map<string, JsonValue>();
        sumReq.set("offset", JsonValue.fromNumber(10));
        const inputs: Array<JsonObject> = [];
        for (let i = 1; i <= 20; i++) {
          const item: JsonObject = new Map<string, JsonValue>();
          item.set("value", JsonValue.fromNumber(i));
          inputs.push(item);
        }
        const sumRes: JsonObject = await mesh.clientStream<JsonObject, JsonObject, JsonObject>(
          FIXTURE,
          "sum",
          sumReq,
          inputs,
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        expect(sumRes.get("total")?.asInt()).assertEqual(220);

        // 5. Duplex chat
        const chatReq: JsonObject = new Map<string, JsonValue>();
        chatReq.set("prefix", JsonValue.fromString("hm:"));
        const duplex: DuplexCall<JsonObject, JsonObject> = await mesh.duplex<JsonObject, JsonObject, JsonObject>(
          FIXTURE,
          "chat",
          chatReq,
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        const m1: JsonObject = new Map<string, JsonValue>();
        m1.set("text", JsonValue.fromString("one"));
        const m2: JsonObject = new Map<string, JsonValue>();
        m2.set("text", JsonValue.fromString("two"));
        await duplex.send(m1);
        await duplex.send(m2);
        await duplex.closeSend();
        const r1: JsonObject | null = await duplex.next();
        const r2: JsonObject | null = await duplex.next();
        const r3: JsonObject | null = await duplex.next();
        const r4: JsonObject | null = await duplex.next();
        expect(r1?.get("text")?.asString()).assertEqual("hm:one");
        expect(r2?.get("text")?.asString()).assertEqual("hm:two");
        expect(r3?.get("text")?.asString()).assertEqual("done:2");
        expect(r4 === null).assertTrue();

        // 6. Health check
        const alive: boolean = await mesh.checkConnection(3000);
        expect(alive).assertTrue();
      } finally {
        mesh.close();
      }
    });

    it("live_e2e_nk_ik_and_ikpsk2_tunnels", 0, async () => {
      const env: LiveEnvParams | null = getLiveParams();
      if (env === null) {
        return;
      }

      // 1. Noise NK tunnel (unary + server stream)
      const nkGrant: TunnelGrant = await openTunnel(env, [FIXTURE], true);
      const nkMesh: Mesh = Mesh.fromTunnel(nkGrant);
      try {
        const res: EchoMessage = await nkMesh.unary<EchoMessage, EchoMessage>(
          FIXTURE,
          "echo",
          new EchoMessage(101, "nk-harmony"),
          EchoMessage.CODEC,
          EchoMessage.CODEC,
          CallOptions.DEFAULT.withTimeoutMs(10000),
        );
        expect(res.value).assertEqual(101);
        expect(res.text).assertEqual("nk-harmony");

        const countReq: JsonObject = new Map<string, JsonValue>();
        countReq.set("n", JsonValue.fromNumber(25));
        countReq.set("gap_ms", JsonValue.fromNumber(0));
        const stream: ServerStream<JsonObject> = await nkMesh.serverStream<JsonObject, JsonObject>(
          FIXTURE,
          "count",
          countReq,
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        const items: Array<JsonObject> = await stream.collect();
        expect(items.length).assertEqual(25);
        expect(items[24].get("index")?.asInt()).assertEqual(24);
      } finally {
        nkMesh.close();
      }

      // 2. Noise IK mutual auth tunnel
      const ikGrant: TunnelGrant = await openTunnel(env, [FIXTURE, PAIRED], true);
      const ikIdentity: E2EIdentity = new E2EIdentity(env.e2eClientKey, ikGrant.instanceId);
      const ikMesh: Mesh = Mesh.fromTunnel(ikGrant, ikIdentity);
      try {
        const peer: JsonObject = await ikMesh.unary<JsonObject, JsonObject>(
          PAIRED,
          "peer",
          new Map<string, JsonValue>(),
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        expect(peer.get("protocol")?.asString()).assertEqual(NoiseProtocolKind.IK);
        const expectedPub: string = await E2EKeyPair.publicKeyOf(env.e2eClientKey, HarmonyCrypto.INSTANCE);
        expect(peer.get("peer_key")?.asString()).assertEqual(expectedPub);
      } finally {
        ikMesh.close();
      }

      // 3. Noise IKpsk2 pairing tunnel + subsequent IK reconnect with newly paired key
      const pairGrant: TunnelGrant = await openTunnel(env, [FIXTURE, PAIRED], true);
      const freshPair: E2EKeyPair = await E2EKeyPair.generate(HarmonyCrypto.INSTANCE);
      const pairing: E2EPairing = new E2EPairing(env.e2ePairingId, env.e2ePairingPsk);
      const pskMesh: Mesh = Mesh.fromTunnel(
        pairGrant,
        new E2EIdentity(freshPair.privateKey, pairGrant.instanceId, pairing),
      );
      try {
        const peer: JsonObject = await pskMesh.unary<JsonObject, JsonObject>(
          PAIRED,
          "peer",
          new Map<string, JsonValue>(),
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        expect(peer.get("protocol")?.asString()).assertEqual(NoiseProtocolKind.IKpsk2);
        expect(peer.get("pairing_id")?.asString()).assertEqual(env.e2ePairingId);
      } finally {
        pskMesh.close();
      }

      // 4. Subsequent Noise IK connection using the freshly paired HarmonyOS key
      const ik2Grant: TunnelGrant = await openTunnel(env, [FIXTURE, PAIRED], true);
      const ik2Mesh: Mesh = Mesh.fromTunnel(ik2Grant, new E2EIdentity(freshPair.privateKey, ik2Grant.instanceId));
      try {
        const peer: JsonObject = await ik2Mesh.unary<JsonObject, JsonObject>(
          PAIRED,
          "peer",
          new Map<string, JsonValue>(),
          JsonCodecs.jsonObject,
          JsonCodecs.jsonObject,
        );
        expect(peer.get("protocol")?.asString()).assertEqual(NoiseProtocolKind.IK);
        expect(peer.get("peer_key")?.asString()).assertEqual(freshPair.publicKey);
      } finally {
        ik2Mesh.close();
      }

      // 5. Verify unknown key is rejected with UNAUTHENTICATED / e2e_handshake_failed
      const badGrant: TunnelGrant = await openTunnel(env, [FIXTURE, PAIRED], true);
      const unknownPair: E2EKeyPair = await E2EKeyPair.generate(HarmonyCrypto.INSTANCE);
      const badMesh: Mesh = Mesh.fromTunnel(badGrant, new E2EIdentity(unknownPair.privateKey, badGrant.instanceId));
      try {
        let authErr: MeshCallError | null = null;
        try {
          await badMesh.unary<JsonObject, JsonObject>(
            PAIRED,
            "peer",
            new Map<string, JsonValue>(),
            JsonCodecs.jsonObject,
            JsonCodecs.jsonObject,
          );
        } catch (err) {
          if (err instanceof MeshCallError) {
            authErr = err;
          }
        }
        expect(authErr !== null).assertTrue();
        if (authErr !== null) {
          expect(authErr.code).assertEqual(ErrorCodes.UNAUTHENTICATED);
          expect(authErr.reason).assertEqual("e2e_handshake_failed");
        }
      } finally {
        badMesh.close();
      }
    });
  });
}
