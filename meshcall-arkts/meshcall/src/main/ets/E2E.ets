import {
  base64UrlDecode,
  base64UrlEncode,
  concatBytes,
  hexEncode,
  MeshCallCrypto,
  RawKeyPair,
  utf8ByteLength,
  utf8Decode,
  utf8Encode,
} from "./Crypto";
import { ConfigurationError, copyJsonObject, ErrorCodes, MeshCallError } from "./Errors";
import { Frame } from "./Frame";
import { JsonObject, JsonValue } from "./JsonValue";

export const E2E_PROLOGUE: string = "meshcall-e2e/1";
export const E2E_WINDOW: bigint = 1024n;
export const TUNNEL_HOST_SERVICE: string = "meshcall.router.v1.TunnelHost";
export const TUNNEL_HANDSHAKE_METHOD: string = "handshake";
export const E2E_CREDENTIAL_PREFIX: string = "mtun_e2e.";
export const ROUTER_SERVICE_PREFIX: string = "meshcall.router.";
export const E2E_CONFIRM_TIMEOUT_MS: number = 120000;
export const MAX_PAIRING_ID_BYTES: number = 128;

const SEALED_NOTICE: string = "sealed";
const RESERVED_META_PREFIX: string = "meshcall-";

export function isE2ECredential(credential?: string): boolean {
  return credential !== undefined && credential.startsWith(E2E_CREDENTIAL_PREFIX);
}

export function checkE2EAgreement(credential?: string, e2eKey?: string): void {
  if (isE2ECredential(credential) && e2eKey === undefined) {
    throw new ConfigurationError(
      "This is an end-to-end tunnel credential: pass the instance's e2eKey the issuer gave you",
    );
  }
  if (e2eKey !== undefined && !isE2ECredential(credential)) {
    throw new ConfigurationError("e2eKey needs the credential of an end-to-end tunnel (mtun_e2e.…)");
  }
}

export function keyBytes(value: string, what: string): Uint8Array {
  const raw: Uint8Array | null = base64UrlDecode(value);
  if (raw === null || raw.length !== 32) {
    throw new ConfigurationError(what + " is 32 bytes, base64url without padding");
  }
  return raw;
}

/** An X25519 key pair in base64url without padding. */
export class E2EKeyPair {
  public readonly privateKey: string;
  public readonly publicKey: string;

  public constructor(privateKey: string, publicKey: string) {
    this.privateKey = privateKey;
    this.publicKey = publicKey;
  }

  public static async generate(crypto: MeshCallCrypto): Promise<E2EKeyPair> {
    const pair: RawKeyPair = await crypto.x25519GenerateKeyPair();
    return new E2EKeyPair(base64UrlEncode(pair.privateKey), base64UrlEncode(pair.publicKey));
  }

  public static async publicKeyOf(privateKey: string, crypto: MeshCallCrypto): Promise<string> {
    const raw: Uint8Array = keyBytes(privateKey, "An E2E private key");
    const pub: Uint8Array = await crypto.x25519PublicKeyFromPrivate(raw);
    return base64UrlEncode(pub);
  }
}

/** One-time pairing secret handed out-of-band (never through the Router). */
export class E2EPairing {
  public readonly id: string;
  public readonly psk: string;

  public constructor(id: string, psk: string) {
    this.id = id;
    this.psk = psk;
  }

  public toString(): string {
    return "E2EPairing(id: " + this.id + ")";
  }
}

/** Client static X25519 identity for Noise_IK / Noise_IKpsk2 mutual authentication. */
export class E2EIdentity {
  public readonly privateKey: string;
  public readonly instanceId: string;
  public readonly pairing?: E2EPairing;

  public constructor(privateKey: string, instanceId: string, pairing?: E2EPairing) {
    this.privateKey = privateKey;
    this.instanceId = instanceId;
    this.pairing = pairing;
  }

  public validate(): void {
    keyBytes(this.privateKey, "An E2E private key (E2EIdentity.privateKey)");
    if (this.instanceId.length === 0) {
      throw new ConfigurationError("E2EIdentity needs the instanceId whose key you pinned");
    }
    if (this.pairing !== undefined) {
      const idBytes: number = utf8ByteLength(this.pairing.id);
      if (idBytes === 0 || idBytes > MAX_PAIRING_ID_BYTES) {
        throw new ConfigurationError("A pairing id is 1 to " + MAX_PAIRING_ID_BYTES.toString() + " bytes");
      }
      keyBytes(this.pairing.psk, "A pairing PSK");
    }
  }

  public toString(): string {
    return (
      "E2EIdentity(instanceId: " +
      this.instanceId +
      ", pairing: " +
      (this.pairing !== undefined ? this.pairing.toString() : "none") +
      ")"
    );
  }
}

export class E2EError extends Error {
  public readonly kind: string;

  public constructor(kind: string, message: string) {
    super(message);
    this.name = "E2EError";
    this.kind = kind;
  }
}

export enum NoiseProtocolKind {
  NK = "Noise_NK_25519_AESGCM_SHA256",
  IK = "Noise_IK_25519_AESGCM_SHA256",
  IKpsk2 = "Noise_IKpsk2_25519_AESGCM_SHA256",
}

enum NoiseToken {
  E = 0,
  S = 1,
  ES = 2,
  SS = 3,
  EE = 4,
  SE = 5,
  PSK = 6,
}

function patternMessages(proto: NoiseProtocolKind): Array<Array<NoiseToken>> {
  if (proto === NoiseProtocolKind.NK) {
    return [
      [NoiseToken.E, NoiseToken.ES],
      [NoiseToken.E, NoiseToken.EE],
    ];
  }
  if (proto === NoiseProtocolKind.IK) {
    return [
      [NoiseToken.E, NoiseToken.ES, NoiseToken.S, NoiseToken.SS],
      [NoiseToken.E, NoiseToken.EE, NoiseToken.SE],
    ];
  }
  return [
    [NoiseToken.E, NoiseToken.ES, NoiseToken.S, NoiseToken.SS],
    [NoiseToken.E, NoiseToken.EE, NoiseToken.SE, NoiseToken.PSK],
  ];
}

export function gcmNonce(counter: bigint): Uint8Array {
  const nonce = new Uint8Array(12);
  let v: bigint = counter;
  for (let i = 11; i >= 4; i--) {
    nonce[i] = Number(v & 0xffn);
    v = v >> 8n;
  }
  return nonce;
}

function encodeUint64BE(counter: bigint): Uint8Array {
  const out = new Uint8Array(8);
  let v: bigint = counter;
  for (let i = 7; i >= 0; i--) {
    out[i] = Number(v & 0xffn);
    v = v >> 8n;
  }
  return out;
}

function decodeUint64BE(bytes: Uint8Array, offset: number): bigint {
  let v: bigint = 0n;
  for (let i = 0; i < 8; i++) {
    v = (v << 8n) | BigInt(bytes[offset + i]);
  }
  return v;
}

async function noiseHkdf(
  crypto: MeshCallCrypto,
  chainingKey: Uint8Array,
  ikm: Uint8Array,
  count: number,
): Promise<Array<Uint8Array>> {
  const temp: Uint8Array = await crypto.hmacSha256(chainingKey, ikm);
  const out: Array<Uint8Array> = [];
  let prev: Uint8Array = new Uint8Array(0);
  for (let i = 1; i <= count; i++) {
    prev = await crypto.hmacSha256(temp, concatBytes(prev, new Uint8Array([i])));
    out.push(prev);
  }
  return out;
}

class SymmetricState {
  private readonly crypto: MeshCallCrypto;
  public h: Uint8Array;
  public ck: Uint8Array;
  public k: Uint8Array | null = null;
  public n: bigint = 0n;

  private constructor(crypto: MeshCallCrypto, nameBytes: Uint8Array) {
    this.crypto = crypto;
    this.h = nameBytes;
    this.ck = nameBytes;
  }

  public static async create(
    crypto: MeshCallCrypto,
    protocolName: string,
    prologue: Uint8Array,
  ): Promise<SymmetricState> {
    const raw: Uint8Array = utf8Encode(protocolName);
    let initial: Uint8Array;
    if (raw.length <= 32) {
      initial = new Uint8Array(32);
      initial.set(raw, 0);
    } else {
      initial = await crypto.sha256(raw);
    }
    const state = new SymmetricState(crypto, initial);
    await state.mixHash(prologue);
    return state;
  }

  public async mixHash(data: Uint8Array): Promise<void> {
    this.h = await this.crypto.sha256(concatBytes(this.h, data));
  }

  public async mixKey(ikm: Uint8Array): Promise<void> {
    const out: Array<Uint8Array> = await noiseHkdf(this.crypto, this.ck, ikm, 2);
    this.ck = out[0];
    this.k = out[1];
    this.n = 0n;
  }

  public async mixKeyAndHash(ikm: Uint8Array): Promise<void> {
    const out: Array<Uint8Array> = await noiseHkdf(this.crypto, this.ck, ikm, 3);
    this.ck = out[0];
    await this.mixHash(out[1]);
    this.k = out[2];
    this.n = 0n;
  }

  public async encryptAndHash(plaintext: Uint8Array): Promise<Uint8Array> {
    let out: Uint8Array = plaintext;
    if (this.k !== null) {
      out = await this.crypto.aes256GcmSeal(this.k, gcmNonce(this.n), plaintext, this.h);
      this.n = this.n + 1n;
    }
    await this.mixHash(out);
    return out;
  }

  public async decryptAndHash(ciphertext: Uint8Array): Promise<Uint8Array> {
    let out: Uint8Array = ciphertext;
    if (this.k !== null) {
      try {
        out = await this.crypto.aes256GcmOpen(this.k, gcmNonce(this.n), ciphertext, this.h);
      } catch (_err) {
        throw new E2EError("does_not_open", "sealed field does not open");
      }
      this.n = this.n + 1n;
    }
    await this.mixHash(ciphertext);
    return out;
  }

  public async split(): Promise<Array<Uint8Array>> {
    return noiseHkdf(this.crypto, this.ck, new Uint8Array(0), 2);
  }
}

export class NoiseHandshakeOptions {
  public readonly protocol: NoiseProtocolKind;
  public readonly initiator: boolean;
  public readonly prologue: Uint8Array;
  public readonly localStatic?: Uint8Array;
  public readonly remoteStatic?: Uint8Array;
  public readonly psk?: Uint8Array;
  public readonly ephemeral?: Uint8Array;

  public constructor(
    protocol: NoiseProtocolKind,
    initiator: boolean,
    prologue: Uint8Array,
    localStatic?: Uint8Array,
    remoteStatic?: Uint8Array,
    psk?: Uint8Array,
    ephemeral?: Uint8Array,
  ) {
    this.protocol = protocol;
    this.initiator = initiator;
    this.prologue = prologue;
    this.localStatic = localStatic;
    this.remoteStatic = remoteStatic;
    this.psk = psk;
    this.ephemeral = ephemeral;
  }
}

/** Two-message Noise handshake (NK, IK, IKpsk2) over X25519 + AES-256-GCM + SHA-256. */
export class NoiseHandshake {
  private readonly crypto: MeshCallCrypto;
  public readonly protocol: NoiseProtocolKind;
  public readonly initiator: boolean;
  private readonly sym: SymmetricState;
  private readonly sPriv: Uint8Array | null;
  private readonly sPub: Uint8Array | null;
  public remoteStaticPub: Uint8Array | null;
  private readonly psk: Uint8Array | null;
  private ePriv: Uint8Array | null;
  private ePub: Uint8Array | null;
  private rePub: Uint8Array | null = null;
  private turn: number = 0;

  private constructor(
    crypto: MeshCallCrypto,
    protocol: NoiseProtocolKind,
    initiator: boolean,
    sym: SymmetricState,
    sPriv: Uint8Array | null,
    sPub: Uint8Array | null,
    rsPub: Uint8Array | null,
    psk: Uint8Array | null,
    ePriv: Uint8Array | null,
    ePub: Uint8Array | null,
  ) {
    this.crypto = crypto;
    this.protocol = protocol;
    this.initiator = initiator;
    this.sym = sym;
    this.sPriv = sPriv;
    this.sPub = sPub;
    this.remoteStaticPub = rsPub;
    this.psk = psk;
    this.ePriv = ePriv;
    this.ePub = ePub;
  }

  public static async create(crypto: MeshCallCrypto, opts: NoiseHandshakeOptions): Promise<NoiseHandshake> {
    const isPsk: boolean = opts.protocol === NoiseProtocolKind.IKpsk2;
    if (isPsk !== (opts.psk !== undefined)) {
      throw new ConfigurationError("IKpsk2, and only IKpsk2, takes a PSK");
    }
    if (opts.psk !== undefined && opts.psk.length !== 32) {
      throw new ConfigurationError("A pairing PSK is 32 bytes");
    }
    if ((opts.protocol !== NoiseProtocolKind.NK || !opts.initiator) && opts.localStatic === undefined) {
      throw new ConfigurationError(opts.protocol + " needs this end's static key");
    }
    const sPriv: Uint8Array | null = opts.localStatic !== undefined ? opts.localStatic : null;
    const sPub: Uint8Array | null = sPriv !== null ? await crypto.x25519PublicKeyFromPrivate(sPriv) : null;
    const rsPub: Uint8Array | null = opts.remoteStatic !== undefined ? opts.remoteStatic : null;
    const responderStatic: Uint8Array | null = opts.initiator ? rsPub : sPub;
    if (responderStatic === null) {
      throw new ConfigurationError("The initiator needs the responder's static key");
    }
    const ePriv: Uint8Array | null = opts.ephemeral !== undefined ? opts.ephemeral : null;
    const ePub: Uint8Array | null = ePriv !== null ? await crypto.x25519PublicKeyFromPrivate(ePriv) : null;

    const sym: SymmetricState = await SymmetricState.create(crypto, opts.protocol, opts.prologue);
    await sym.mixHash(responderStatic);
    return new NoiseHandshake(
      crypto,
      opts.protocol,
      opts.initiator,
      sym,
      sPriv,
      sPub,
      rsPub,
      opts.psk !== undefined ? opts.psk : null,
      ePriv,
      ePub,
    );
  }

  public async writeMessage(payload: Uint8Array = new Uint8Array(0)): Promise<Uint8Array> {
    const tokens: Array<NoiseToken> = patternMessages(this.protocol)[this.turn];
    this.turn++;
    let out: Uint8Array = new Uint8Array(0);
    for (let i = 0; i < tokens.length; i++) {
      const token: NoiseToken = tokens[i];
      if (token === NoiseToken.E) {
        if (this.ePriv === null || this.ePub === null) {
          const generated: RawKeyPair = await this.crypto.x25519GenerateKeyPair();
          this.ePriv = generated.privateKey;
          this.ePub = generated.publicKey;
        }
        out = concatBytes(out, this.ePub);
        await this.sym.mixHash(this.ePub);
        if (this.psk !== null) {
          await this.sym.mixKey(this.ePub);
        }
      } else if (token === NoiseToken.S) {
        if (this.sPub === null) {
          throw new ConfigurationError("No static key");
        }
        const encrypted: Uint8Array = await this.sym.encryptAndHash(this.sPub);
        out = concatBytes(out, encrypted);
      } else if (token === NoiseToken.PSK) {
        await this.sym.mixKeyAndHash(this.psk !== null ? this.psk : new Uint8Array(0));
      } else {
        await this.sym.mixKey(await this.tokenDH(token));
      }
    }
    const encPayload: Uint8Array = await this.sym.encryptAndHash(payload);
    return concatBytes(out, encPayload);
  }

  public async readMessage(message: Uint8Array): Promise<Uint8Array> {
    const tokens: Array<NoiseToken> = patternMessages(this.protocol)[this.turn];
    this.turn++;
    let offset: number = 0;
    for (let i = 0; i < tokens.length; i++) {
      const token: NoiseToken = tokens[i];
      if (token === NoiseToken.E) {
        if (message.length - offset < 32) {
          throw new E2EError("short_message", "short handshake message");
        }
        const raw: Uint8Array = message.slice(offset, offset + 32);
        offset += 32;
        this.rePub = raw;
        await this.sym.mixHash(raw);
        if (this.psk !== null) {
          await this.sym.mixKey(raw);
        }
      } else if (token === NoiseToken.S) {
        const size: number = this.sym.k !== null ? 48 : 32;
        if (message.length - offset < size) {
          throw new E2EError("short_message", "short handshake message");
        }
        const chunk: Uint8Array = message.slice(offset, offset + size);
        offset += size;
        this.remoteStaticPub = await this.sym.decryptAndHash(chunk);
      } else if (token === NoiseToken.PSK) {
        await this.sym.mixKeyAndHash(this.psk !== null ? this.psk : new Uint8Array(0));
      } else {
        await this.sym.mixKey(await this.tokenDH(token));
      }
    }
    const rest: Uint8Array = message.slice(offset);
    if (this.sym.k !== null && rest.length < 16) {
      throw new E2EError("short_message", "short handshake message");
    }
    return this.sym.decryptAndHash(rest);
  }

  private async tokenDH(token: NoiseToken): Promise<Uint8Array> {
    let firstEphemeral: boolean = false;
    let secondEphemeral: boolean = false;
    if (token === NoiseToken.EE) {
      firstEphemeral = true;
      secondEphemeral = true;
    } else if (token === NoiseToken.ES) {
      firstEphemeral = true;
      secondEphemeral = false;
    } else if (token === NoiseToken.SE) {
      firstEphemeral = false;
      secondEphemeral = true;
    } else if (token === NoiseToken.SS) {
      firstEphemeral = false;
      secondEphemeral = false;
    } else {
      throw new E2EError("malformed", "malformed Noise DH token");
    }
    const mineEphemeral: boolean = this.initiator ? firstEphemeral : secondEphemeral;
    const theirsEphemeral: boolean = this.initiator ? secondEphemeral : firstEphemeral;
    const local: Uint8Array | null = mineEphemeral ? this.ePriv : this.sPriv;
    const remote: Uint8Array | null = theirsEphemeral ? this.rePub : this.remoteStaticPub;
    if (local === null || remote === null) {
      throw new E2EError("short_message", "missing key for Noise DH");
    }
    return this.crypto.x25519SharedSecret(local, remote);
  }

  public async split(): Promise<E2ESession> {
    const keys: Array<Uint8Array> = await this.sym.split();
    const sendKey: Uint8Array = this.initiator ? keys[0] : keys[1];
    const recvKey: Uint8Array = this.initiator ? keys[1] : keys[0];
    return new E2ESession(this.crypto, this.sym.h, sendKey, recvKey);
  }
}

/** Established E2E session with 64-bit counters and a 1024-entry replay window. */
export class E2ESession {
  private readonly crypto: MeshCallCrypto;
  public readonly id: string;
  public readonly hash: Uint8Array;
  public readonly sendKey: Uint8Array;
  public readonly receiveKey: Uint8Array;
  private sendCounter: bigint = 0n;
  private top: bigint = 0n;
  private readonly seen: Uint32Array = new Uint32Array(32); // 32 * 32 = 1024 bits

  public constructor(crypto: MeshCallCrypto, hash: Uint8Array, sendKey: Uint8Array, receiveKey: Uint8Array) {
    this.crypto = crypto;
    this.hash = hash;
    this.id = hexEncode(hash.slice(0, 16));
    this.sendKey = sendKey;
    this.receiveKey = receiveKey;
  }

  public async seal(plaintext: Uint8Array, aad: Uint8Array): Promise<string> {
    const counter: bigint = this.sendCounter;
    this.sendCounter = this.sendCounter + 1n;
    const ct: Uint8Array = await this.crypto.aes256GcmSeal(this.sendKey, gcmNonce(counter), plaintext, aad);
    const out: Uint8Array = concatBytes(encodeUint64BE(counter), ct);
    return base64UrlEncode(out);
  }

  public async open(sealed: string, aad: Uint8Array): Promise<Uint8Array> {
    const raw: Uint8Array | null = base64UrlDecode(sealed);
    if (raw === null || raw.length < 24) {
      throw new E2EError("malformed", "malformed sealed field");
    }
    const counter: bigint = decodeUint64BE(raw, 0);
    const ciphertext: Uint8Array = raw.slice(8);
    let plaintext: Uint8Array;
    try {
      plaintext = await this.crypto.aes256GcmOpen(this.receiveKey, gcmNonce(counter), ciphertext, aad);
    } catch (_err) {
      throw new E2EError("does_not_open", "sealed field does not open");
    }
    if (!this.accept(counter)) {
      throw new E2EError("replayed", "sealed field replayed or too old");
    }
    return plaintext;
  }

  private accept(n: bigint): boolean {
    if (n >= this.top) {
      if (n - this.top >= E2E_WINDOW) {
        this.seen.fill(0);
      } else {
        let skipped: bigint = this.top;
        while (skipped < n) {
          const idx: number = Number(skipped % E2E_WINDOW);
          const word: number = idx >>> 5;
          const mask: number = (1 << (idx & 31)) >>> 0;
          this.seen[word] = (this.seen[word] & (~mask >>> 0)) >>> 0;
          skipped = skipped + 1n;
        }
      }
      const idx: number = Number(n % E2E_WINDOW);
      const word: number = idx >>> 5;
      const mask: number = (1 << (idx & 31)) >>> 0;
      this.seen[word] = (this.seen[word] | mask) >>> 0;
      this.top = n + 1n;
      return true;
    }
    if (this.top - 1n - n >= E2E_WINDOW) {
      return false;
    }
    const idx: number = Number(n % E2E_WINDOW);
    const word: number = idx >>> 5;
    const mask: number = (1 << (idx & 31)) >>> 0;
    if ((this.seen[word] & mask) !== 0) {
      return false;
    }
    this.seen[word] = (this.seen[word] | mask) >>> 0;
    return true;
  }
}

export class SealedCall {
  public readonly session: E2ESession;
  public readonly service: string;
  public readonly method: string;

  public constructor(session: E2ESession, service: string, method: string) {
    this.session = session;
    this.service = service;
    this.method = method;
  }

  private aad(frame: Frame): Uint8Array {
    const seqVal: number | undefined = frame.get("sequence")?.asInt();
    const seqStr: string = seqVal !== undefined ? seqVal.toString() : "";
    const parts: Array<string> = [
      E2E_PROLOGUE,
      frame.kind,
      frame.callId ?? "",
      this.service,
      this.method,
      frame.direction ?? "",
      seqStr,
      this.session.id,
    ];
    return utf8Encode(parts.join("|"));
  }

  public async seal(frame: Frame): Promise<Frame> {
    const out: Frame = frame.clone();
    const parts: JsonObject = new Map<string, JsonValue>();
    if (frame.kind === "call.open" || frame.kind === "call.result" || frame.kind === "stream.item") {
      const payload: JsonValue | undefined = frame.get("payload");
      if (payload !== undefined) {
        parts.set("payload", payload);
      }
      if (frame.kind !== "stream.item") {
        const meta: JsonValue | undefined = frame.get("metadata");
        if (meta !== undefined && !meta.isNull) {
          parts.set("metadata", meta);
        }
      }
      out.set("payload", JsonValue.nullValue());
      out.delete("metadata");
      if (frame.kind === "call.open") {
        out.set("e2e_session", JsonValue.fromString(this.session.id));
      }
    } else if (frame.kind === "call.error") {
      const errObj: JsonObject = copyJsonObject(frame.get("error")?.asObject() ?? new Map<string, JsonValue>());
      const msgVal: JsonValue | undefined = errObj.get("message");
      parts.set("message", msgVal !== undefined ? msgVal : JsonValue.fromString(""));
      const detailsVal: JsonValue | undefined = errObj.get("details");
      if (detailsVal !== undefined && !detailsVal.isNull) {
        parts.set("details", detailsVal);
      }
      const meta: JsonValue | undefined = frame.get("metadata");
      if (meta !== undefined && !meta.isNull) {
        parts.set("metadata", meta);
      }
      errObj.set("message", JsonValue.fromString(SEALED_NOTICE));
      errObj.delete("details");
      out.set("error", JsonValue.fromObject(errObj));
      out.delete("metadata");
    } else {
      return frame;
    }
    const plaintext: Uint8Array = utf8Encode(JsonValue.fromObject(parts).toJsonString());
    const sealed: string = await this.session.seal(plaintext, this.aad(out));
    out.set("sealed", JsonValue.fromString(sealed));
    return out;
  }

  public async open(frame: Frame): Promise<Frame> {
    const sealed: string | undefined = frame.get("sealed")?.asString();
    if (sealed === undefined || sealed.length === 0) {
      if (frame.kind === "call.open" || frame.kind === "call.result" || frame.kind === "stream.item") {
        throw new E2EError("clear", "a frame of a sealed call arrived in clear");
      }
      return frame;
    }
    const plainBytes: Uint8Array = await this.session.open(sealed, this.aad(frame));
    const parsed: JsonValue = JsonValue.parse(utf8Decode(plainBytes));
    const parts: JsonObject | undefined = parsed.asObject();
    if (parts === undefined) {
      throw new E2EError("not_an_object", "sealed field is not a sealed object");
    }

    let cleanMeta: JsonObject | null = null;
    const rawMeta: JsonObject | undefined = parts.get("metadata")?.asObject();
    if (rawMeta !== undefined) {
      cleanMeta = new Map<string, JsonValue>();
      rawMeta.forEach((v: JsonValue, k: string) => {
        if (!k.toLowerCase().startsWith(RESERVED_META_PREFIX) && v.asString() !== undefined) {
          (cleanMeta as JsonObject).set(k, v);
        }
      });
    }

    const out: Frame = frame.clone();
    out.delete("sealed");
    if (frame.kind === "call.error") {
      const errObj: JsonObject = copyJsonObject(frame.get("error")?.asObject() ?? new Map<string, JsonValue>());
      const msgStr: string = parts.get("message")?.asString() ?? "";
      errObj.set("message", JsonValue.fromString(msgStr));
      const det: JsonValue | undefined = parts.get("details");
      if (det !== undefined && det.asObject() !== undefined) {
        errObj.set("details", det);
      } else {
        errObj.delete("details");
      }
      out.set("error", JsonValue.fromObject(errObj));
      if (cleanMeta !== null) {
        out.set("metadata", JsonValue.fromObject(cleanMeta));
      } else {
        out.delete("metadata");
      }
      return out;
    }

    const p: JsonValue | undefined = parts.get("payload");
    out.set("payload", p !== undefined ? p : JsonValue.nullValue());
    if (frame.kind === "call.open") {
      const merged: JsonObject = new Map<string, JsonValue>();
      if (cleanMeta !== null) {
        cleanMeta.forEach((v: JsonValue, k: string) => {
          merged.set(k, v);
        });
      }
      const clearMeta: JsonObject | undefined = frame.get("metadata")?.asObject();
      if (clearMeta !== undefined) {
        clearMeta.forEach((v: JsonValue, k: string) => {
          merged.set(k, v);
        });
      }
      if (merged.size > 0) {
        out.set("metadata", JsonValue.fromObject(merged));
      } else {
        out.delete("metadata");
      }
    } else if (frame.kind === "call.result") {
      if (cleanMeta !== null) {
        out.set("metadata", JsonValue.fromObject(cleanMeta));
      } else {
        out.delete("metadata");
      }
    }
    return out;
  }
}

export async function credentialDigest(crypto: MeshCallCrypto, credential: string): Promise<string> {
  return hexEncode(await crypto.sha256(utf8Encode(credential)));
}

export function tunnelPrologue(digest: string): Uint8Array {
  return utf8Encode(E2E_PROLOGUE + "|" + digest);
}

export function peerPrologue(digest: string, instanceId: string): Uint8Array {
  return utf8Encode(E2E_PROLOGUE + "|" + digest + "|" + instanceId);
}

export function confirmAad(sessionId: string): Uint8Array {
  return utf8Encode(E2E_PROLOGUE + "|confirm|" + sessionId);
}

export function handshakeFailed(why: string): MeshCallError {
  return MeshCallError.detailed(
    ErrorCodes.UNAUTHENTICATED,
    "End-to-end handshake failed: " + why,
    "client",
    "e2e_handshake_failed",
    false,
  );
}

function handshakeAnswer(reply: Frame): JsonValue {
  if (reply.kind === "call.error") {
    const errObj: JsonObject = reply.get("error")?.asObject() ?? new Map<string, JsonValue>();
    const details: JsonObject = copyJsonObject(errObj.get("details")?.asObject() ?? new Map<string, JsonValue>());
    const reason: string | undefined = details.get("reason")?.asString();
    const message: string = errObj.get("message")?.asString() ?? "";
    if (reason === "e2e_handshake_failed" || reason === "pairing_unknown") {
      throw new MeshCallError(ErrorCodes.UNAUTHENTICATED, message, false, details);
    }
    const code: string = errObj.get("code")?.asString() ?? ErrorCodes.UNAVAILABLE;
    const retryable: boolean = errObj.get("retryable")?.asBool() ?? false;
    details.set("stage", JsonValue.fromString("e2e_handshake"));
    throw new MeshCallError(code, message, retryable, details);
  }
  if (reply.kind !== "call.result") {
    throw handshakeFailed("unexpected " + reply.kind);
  }
  return reply.payload;
}

function makeHandshakeCall(callId: string, payload: JsonObject, timeoutMs?: number): Frame {
  const fields: JsonObject = new Map<string, JsonValue>();
  fields.set("call_id", JsonValue.fromString(callId));
  fields.set("service", JsonValue.fromString(TUNNEL_HOST_SERVICE));
  fields.set("method", JsonValue.fromString(TUNNEL_HANDSHAKE_METHOD));
  fields.set("payload", JsonValue.fromObject(payload));
  if (timeoutMs !== undefined) {
    fields.set("timeout_ms", JsonValue.fromNumber(timeoutMs));
  }
  return new Frame("call.open", fields);
}

export class ClientHandshake {
  public readonly frame: Frame;
  public readonly pairing?: E2EPairing;
  private readonly noise: NoiseHandshake;

  private constructor(frame: Frame, noise: NoiseHandshake, pairing?: E2EPairing) {
    this.frame = frame;
    this.noise = noise;
    this.pairing = pairing;
  }

  public static async create(
    crypto: MeshCallCrypto,
    pinnedKey: string,
    callId: string,
    credential: string,
    identity?: E2EIdentity,
    paired: boolean = false,
    ephemeral?: Uint8Array,
  ): Promise<ClientHandshake> {
    const remotePub: Uint8Array = keyBytes(pinnedKey, "An E2E key (the instance's X25519 public key)");
    const digest: string = await credentialDigest(crypto, credential);
    const payload: JsonObject = new Map<string, JsonValue>();
    let noise: NoiseHandshake;
    let activePairing: E2EPairing | undefined = undefined;

    if (identity !== undefined) {
      activePairing = paired ? undefined : identity.pairing;
      const proto: NoiseProtocolKind = activePairing !== undefined ? NoiseProtocolKind.IKpsk2 : NoiseProtocolKind.IK;
      const localPriv: Uint8Array = keyBytes(identity.privateKey, "An E2E private key (E2EIdentity.privateKey)");
      const psk: Uint8Array | undefined =
        activePairing !== undefined ? keyBytes(activePairing.psk, "A pairing PSK") : undefined;
      noise = await NoiseHandshake.create(
        crypto,
        new NoiseHandshakeOptions(
          proto,
          true,
          peerPrologue(digest, identity.instanceId),
          localPriv,
          remotePub,
          psk,
          ephemeral,
        ),
      );
      payload.set("protocol", JsonValue.fromString(proto));
      if (activePairing !== undefined) {
        payload.set("pairing_id", JsonValue.fromString(activePairing.id));
      }
    } else {
      noise = await NoiseHandshake.create(
        crypto,
        new NoiseHandshakeOptions(
          NoiseProtocolKind.NK,
          true,
          tunnelPrologue(digest),
          undefined,
          remotePub,
          undefined,
          ephemeral,
        ),
      );
    }

    const msg1: Uint8Array = await noise.writeMessage();
    payload.set("message", JsonValue.fromString(base64UrlEncode(msg1)));
    return new ClientHandshake(makeHandshakeCall(callId, payload), noise, activePairing);
  }

  public async finish(reply: Frame): Promise<E2ESession> {
    const answer: JsonValue = handshakeAnswer(reply);
    try {
      const msg: string | undefined = answer.getField("message")?.asString();
      if (msg === undefined) {
        throw new E2EError("malformed", "missing message");
      }
      const raw: Uint8Array | null = base64UrlDecode(msg);
      if (raw === null) {
        throw new E2EError("malformed", "invalid base64url");
      }
      await this.noise.readMessage(raw);
      return await this.noise.split();
    } catch (_err) {
      throw handshakeFailed("message 2 is not from the pinned instance key");
    }
  }

  public static async confirmFrame(session: E2ESession, callId: string): Promise<Frame> {
    const confirm: string = await session.seal(utf8Encode("{}"), confirmAad(session.id));
    const payload: JsonObject = new Map<string, JsonValue>();
    payload.set("session", JsonValue.fromString(session.id));
    payload.set("confirm", JsonValue.fromString(confirm));
    return makeHandshakeCall(callId, payload, E2E_CONFIRM_TIMEOUT_MS);
  }

  public static finishConfirm(reply: Frame): void {
    handshakeAnswer(reply);
  }
}
