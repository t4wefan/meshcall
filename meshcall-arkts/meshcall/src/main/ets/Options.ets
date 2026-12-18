import { base64Encode, MeshCallCrypto, newPeerId, utf8ByteLength, utf8Encode } from "./Crypto";
import { checkE2EAgreement, E2EIdentity, keyBytes } from "./E2E";
import { ConfigurationError, ErrorCode, ErrorCodes, MeshCallError } from "./Errors";
import { DEFAULT_MAX_FRAME_SIZE } from "./Frame";
import { JsonCodec, JsonCodecs, JsonObject, JsonValue } from "./JsonValue";
import { WebSocketFactory } from "./Transport";

const RESERVED_METADATA_PREFIX: string = "meshcall-";

export function isReservedMetadataKey(key: string): boolean {
  return key.toLowerCase().startsWith(RESERVED_METADATA_PREFIX);
}

export function validateMetadata(metadata: Map<string, string>): void {
  metadata.forEach((_value: string, key: string) => {
    if (key.length === 0) {
      throw MeshCallError.detailed(
        ErrorCodes.INVALID_ARGUMENT,
        "metadata keys must not be empty",
        "client",
        "invalid_metadata",
        false,
      );
    }
    if (isReservedMetadataKey(key)) {
      throw MeshCallError.detailed(
        ErrorCodes.INVALID_ARGUMENT,
        "metadata key \"" + key + "\" uses the reserved prefix \"meshcall-\"",
        "client",
        "reserved_metadata",
        false,
      );
    }
  });
}

/** Cooperative cancellation token (pure ArkTS replacement for AbortSignal). */
export class CallCancelToken {
  private cancelledFlag: boolean = false;
  private listeners: Array<() => void> = [];

  public get isCancelled(): boolean {
    return this.cancelledFlag;
  }

  public onCancel(listener: () => void): () => void {
    if (this.cancelledFlag) {
      listener();
      return () => {};
    }
    this.listeners.push(listener);
    return () => {
      const next: Array<() => void> = [];
      for (let i = 0; i < this.listeners.length; i++) {
        if (this.listeners[i] !== listener) {
          next.push(this.listeners[i]);
        }
      }
      this.listeners = next;
    };
  }

  public _trigger(): void {
    if (this.cancelledFlag) {
      return;
    }
    this.cancelledFlag = true;
    const current: Array<() => void> = this.listeners;
    this.listeners = [];
    for (let i = 0; i < current.length; i++) {
      current[i]();
    }
  }
}

export class CallCancelController {
  public readonly token: CallCancelToken = new CallCancelToken();

  public cancel(): void {
    this.token._trigger();
  }
}

export function copyStringMap(src?: Map<string, string>): Map<string, string> {
  const out = new Map<string, string>();
  if (src !== undefined) {
    src.forEach((v: string, k: string) => {
      out.set(k, v);
    });
  }
  return out;
}

export function mergeStringMaps(base: Map<string, string>, extra: Map<string, string>): Map<string, string> {
  const out: Map<string, string> = copyStringMap(base);
  extra.forEach((v: string, k: string) => {
    out.set(k, v);
  });
  return out;
}

/** Per-call options for unary, server-stream, and client-stream calls. */
export class CallOptions {
  public static readonly DEFAULT: CallOptions = new CallOptions();

  public readonly timeoutMs?: number;
  public readonly idleTimeoutMs?: number;
  public readonly metadata: Map<string, string>;
  public readonly idempotencyKey?: string;
  public readonly idempotent: boolean;
  public readonly instance?: string;
  public readonly cancelToken?: CallCancelToken;

  public constructor(
    timeoutMs?: number,
    idleTimeoutMs?: number,
    metadata?: Map<string, string>,
    idempotencyKey?: string,
    idempotent: boolean = false,
    instance?: string,
    cancelToken?: CallCancelToken,
  ) {
    this.timeoutMs = timeoutMs;
    this.idleTimeoutMs = idleTimeoutMs;
    this.metadata = copyStringMap(metadata);
    this.idempotencyKey = idempotencyKey;
    this.idempotent = idempotent;
    this.instance = instance;
    this.cancelToken = cancelToken;
  }

  public withTimeoutMs(timeoutMs: number): CallOptions {
    return new CallOptions(
      timeoutMs,
      this.idleTimeoutMs,
      this.metadata,
      this.idempotencyKey,
      this.idempotent,
      this.instance,
      this.cancelToken,
    );
  }

  public withIdleTimeoutMs(idleTimeoutMs: number): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      idleTimeoutMs,
      this.metadata,
      this.idempotencyKey,
      this.idempotent,
      this.instance,
      this.cancelToken,
    );
  }

  public withMetadata(metadata: Map<string, string>): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      mergeStringMaps(this.metadata, metadata),
      this.idempotencyKey,
      this.idempotent,
      this.instance,
      this.cancelToken,
    );
  }

  public withHeader(key: string, value: string): CallOptions {
    const next: Map<string, string> = copyStringMap(this.metadata);
    next.set(key, value);
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      next,
      this.idempotencyKey,
      this.idempotent,
      this.instance,
      this.cancelToken,
    );
  }

  public withIdempotencyKey(key: string): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      this.metadata,
      key,
      this.idempotent,
      this.instance,
      this.cancelToken,
    );
  }

  public withIdempotent(idempotent: boolean): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      this.metadata,
      this.idempotencyKey,
      idempotent || this.idempotent,
      this.instance,
      this.cancelToken,
    );
  }

  public withInstance(instance: string): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      this.metadata,
      this.idempotencyKey,
      this.idempotent,
      instance,
      this.cancelToken,
    );
  }

  public withCancelToken(token: CallCancelToken): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      this.metadata,
      this.idempotencyKey,
      this.idempotent,
      this.instance,
      token,
    );
  }

  public merged(extra: CallOptions): CallOptions {
    return new CallOptions(
      extra.timeoutMs !== undefined ? extra.timeoutMs : this.timeoutMs,
      extra.idleTimeoutMs !== undefined ? extra.idleTimeoutMs : this.idleTimeoutMs,
      mergeStringMaps(this.metadata, extra.metadata),
      extra.idempotencyKey !== undefined ? extra.idempotencyKey : this.idempotencyKey,
      extra.idempotent || this.idempotent,
      extra.instance !== undefined ? extra.instance : this.instance,
      extra.cancelToken !== undefined ? extra.cancelToken : this.cancelToken,
    );
  }

  public validate(): void {
    if (this.timeoutMs !== undefined && (!Number.isFinite(this.timeoutMs) || this.timeoutMs <= 0)) {
      throw new ConfigurationError("timeoutMs must be positive");
    }
    if (this.idleTimeoutMs !== undefined && (!Number.isFinite(this.idleTimeoutMs) || this.idleTimeoutMs <= 0)) {
      throw new ConfigurationError("idleTimeoutMs must be positive");
    }
    validateMetadata(this.metadata);
    if (this.instance !== undefined && this.instance.length === 0) {
      throw new ConfigurationError("instance must not be empty");
    }
    if (this.idempotencyKey !== undefined) {
      const len: number = utf8ByteLength(this.idempotencyKey);
      if (len === 0 || len > 128) {
        throw new ConfigurationError("idempotencyKey must be 1..128 bytes");
      }
    }
  }
}

/**
 * Duplex call options: prevents idempotencyKey at compile time because duplex
 * calls are never retried or deduplicated.
 */
export class DuplexCallOptions {
  public static readonly DEFAULT: DuplexCallOptions = new DuplexCallOptions();

  public readonly timeoutMs?: number;
  public readonly idleTimeoutMs?: number;
  public readonly metadata: Map<string, string>;
  public readonly instance?: string;
  public readonly cancelToken?: CallCancelToken;

  public constructor(
    timeoutMs?: number,
    idleTimeoutMs?: number,
    metadata?: Map<string, string>,
    instance?: string,
    cancelToken?: CallCancelToken,
  ) {
    this.timeoutMs = timeoutMs;
    this.idleTimeoutMs = idleTimeoutMs;
    this.metadata = copyStringMap(metadata);
    this.instance = instance;
    this.cancelToken = cancelToken;
  }

  public withTimeoutMs(timeoutMs: number): DuplexCallOptions {
    return new DuplexCallOptions(timeoutMs, this.idleTimeoutMs, this.metadata, this.instance, this.cancelToken);
  }

  public withIdleTimeoutMs(idleTimeoutMs: number): DuplexCallOptions {
    return new DuplexCallOptions(this.timeoutMs, idleTimeoutMs, this.metadata, this.instance, this.cancelToken);
  }

  public withMetadata(metadata: Map<string, string>): DuplexCallOptions {
    return new DuplexCallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      mergeStringMaps(this.metadata, metadata),
      this.instance,
      this.cancelToken,
    );
  }

  public withInstance(instance: string): DuplexCallOptions {
    return new DuplexCallOptions(this.timeoutMs, this.idleTimeoutMs, this.metadata, instance, this.cancelToken);
  }

  public withCancelToken(token: CallCancelToken): DuplexCallOptions {
    return new DuplexCallOptions(this.timeoutMs, this.idleTimeoutMs, this.metadata, this.instance, token);
  }

  public toCallOptions(): CallOptions {
    return new CallOptions(
      this.timeoutMs,
      this.idleTimeoutMs,
      this.metadata,
      undefined,
      false,
      this.instance,
      this.cancelToken,
    );
  }
}

export enum StreamShape {
  UNARY = "unary",
  SERVER_STREAM = "server_stream",
  CLIENT_STREAM = "client_stream",
  DUPLEX = "duplex",
}

export class ClientCallInfo {
  public readonly service: string;
  public readonly method: string;
  public readonly shape: StreamShape;
  public options: CallOptions;
  public trailers: Map<string, string> = new Map<string, string>();

  public constructor(service: string, method: string, shape: StreamShape, options: CallOptions) {
    this.service = service;
    this.method = method;
    this.shape = shape;
    this.options = options;
  }
}

export type ClientCallNext = (info: ClientCallInfo) => Promise<void>;
export type ClientInterceptor = (info: ClientCallInfo, next: ClientCallNext) => Promise<void>;

export class ReconnectPolicy {
  public static readonly DEFAULT: ReconnectPolicy = new ReconnectPolicy();
  public static readonly DISABLED: ReconnectPolicy = new ReconnectPolicy(false);

  public readonly enabled: boolean;
  public readonly initialDelayMs: number;
  public readonly maxDelayMs: number;
  public readonly multiplier: number;
  public readonly jitter: number;
  public readonly maxAttempts?: number;

  public constructor(
    enabled: boolean = true,
    initialDelayMs: number = 100,
    maxDelayMs: number = 30000,
    multiplier: number = 2,
    jitter: number = 0.2,
    maxAttempts?: number,
  ) {
    this.enabled = enabled;
    this.initialDelayMs = initialDelayMs;
    this.maxDelayMs = maxDelayMs;
    this.multiplier = multiplier;
    this.jitter = jitter;
    this.maxAttempts = maxAttempts;
  }

  public validate(): void {
    if (
      this.initialDelayMs <= 0 ||
      this.maxDelayMs < this.initialDelayMs ||
      this.multiplier < 1 ||
      this.jitter < 0 ||
      this.jitter > 1 ||
      (this.maxAttempts !== undefined && this.maxAttempts < 1)
    ) {
      throw new ConfigurationError("Invalid reconnect policy");
    }
  }
}

export class RetryPolicy {
  public static readonly DEFAULT: RetryPolicy = new RetryPolicy();
  public static readonly DISABLED: RetryPolicy = new RetryPolicy(false);

  public readonly enabled: boolean;
  public readonly maxAttempts: number;
  public readonly initialDelayMs: number;
  public readonly maxDelayMs: number;
  public readonly multiplier: number;
  public readonly jitter: number;
  public readonly retryCodes: Set<ErrorCode>;

  public constructor(
    enabled: boolean = true,
    maxAttempts: number = 3,
    initialDelayMs: number = 100,
    maxDelayMs: number = 2000,
    multiplier: number = 2,
    jitter: number = 0.2,
    retryCodes?: Set<ErrorCode>,
  ) {
    this.enabled = enabled;
    this.maxAttempts = maxAttempts;
    this.initialDelayMs = initialDelayMs;
    this.maxDelayMs = maxDelayMs;
    this.multiplier = multiplier;
    this.jitter = jitter;
    this.retryCodes =
      retryCodes !== undefined
        ? retryCodes
        : new Set<ErrorCode>([ErrorCodes.UNAVAILABLE, ErrorCodes.RESOURCE_EXHAUSTED]);
  }

  public validate(): void {
    if (
      this.maxAttempts < 1 ||
      this.initialDelayMs <= 0 ||
      this.maxDelayMs < this.initialDelayMs ||
      this.multiplier < 1 ||
      this.jitter < 0 ||
      this.jitter > 1
    ) {
      throw new ConfigurationError("Invalid retry policy");
    }
  }

  public delayMs(attempt: number): number {
    const base: number = Math.min(this.maxDelayMs, this.initialDelayMs * Math.pow(this.multiplier, attempt - 1));
    return jitteredMs(base, this.jitter);
  }
}

export function jitteredMs(value: number, jitter: number): number {
  const spread: number = value * jitter;
  return Math.max(0, Math.round(value + (Math.random() * 2 - 1) * spread));
}

export function clientDeadlineGraceMs(timeoutMs: number): number {
  return Math.max(1000, Math.round(timeoutMs * 0.1));
}

export enum CredentialKind {
  BEARER = "bearer",
  BASIC = "basic",
}

export class RouterCredentials {
  public readonly kind: CredentialKind;
  public readonly token?: string;
  public readonly username?: string;
  public readonly password?: string;

  private constructor(kind: CredentialKind, token?: string, username?: string, password?: string) {
    this.kind = kind;
    this.token = token;
    this.username = username;
    this.password = password;
  }

  public static bearer(token: string): RouterCredentials {
    return new RouterCredentials(CredentialKind.BEARER, token, undefined, undefined);
  }

  public static basic(username: string, password: string): RouterCredentials {
    return new RouterCredentials(CredentialKind.BASIC, undefined, username, password);
  }

  public authorization(): string {
    if (this.kind === CredentialKind.BEARER) {
      const t: string = this.token ?? "";
      if (t.length === 0 || t.includes("\r") || t.includes("\n")) {
        throw new ConfigurationError("A token is required");
      }
      return "Bearer " + t;
    }
    const u: string = this.username ?? "";
    const p: string = this.password ?? "";
    if (u.length === 0 || p.length === 0 || u.includes(":") || u.includes("\r") || u.includes("\n")) {
      throw new ConfigurationError("A username and password are required");
    }
    return "Basic " + base64Encode(utf8Encode(u + ":" + p));
  }
}

/** Dynamic credential fetcher invoked before each connect/reconnect attempt. */
export type CredentialSource = () => Promise<string>;

export enum CredentialSourceKind {
  TOKEN = "token",
  TUNNEL = "tunnel",
}

/** Router endpoint(s): one or more ws:// or wss:// URLs. */
export class Router {
  public static readonly DEFAULT_URL: string = "ws://127.0.0.1:8765";
  public readonly urls: Array<string>;

  public constructor(urls: Array<string>) {
    if (urls.length === 0) {
      throw new ConfigurationError("At least one Router endpoint is required");
    }
    const validated: Array<string> = [];
    for (let i = 0; i < urls.length; i++) {
      const text: string = urls[i];
      if (!isValidWsUrl(text)) {
        throw new ConfigurationError("Router URL must use ws:// or wss://, got " + text);
      }
      validated.push(text);
    }
    this.urls = validated;
  }

  public static fromUrl(url: string = Router.DEFAULT_URL): Router {
    return new Router([url]);
  }

  public get url(): string {
    return this.urls[0];
  }
}

export function isValidWsUrl(raw: string): boolean {
  const lower: string = raw.toLowerCase();
  let rest: string = "";
  if (lower.startsWith("ws://")) {
    rest = raw.slice(5);
  } else if (lower.startsWith("wss://")) {
    rest = raw.slice(6);
  } else {
    return false;
  }
  if (rest.length === 0) {
    return false;
  }
  const slashIdx: number = rest.indexOf("/");
  const authority: string = slashIdx >= 0 ? rest.slice(0, slashIdx) : rest;
  if (authority.length === 0) {
    return false;
  }
  const atIdx: number = authority.lastIndexOf("@");
  const hostPort: string = atIdx >= 0 ? authority.slice(atIdx + 1) : authority;
  if (hostPort.length === 0) {
    return false;
  }
  if (hostPort.startsWith("[")) {
    const closeIdx: number = hostPort.indexOf("]");
    return closeIdx > 1;
  }
  const colonIdx: number = hostPort.indexOf(":");
  const host: string = colonIdx >= 0 ? hostPort.slice(0, colonIdx) : hostPort;
  return host.length > 0;
}

/** Tunnel grant handed by a control plane or tunnel issuer. */
export class TunnelGrant {
  public readonly routerUrl: string;
  public readonly credential: string;
  public readonly instanceId: string;
  public readonly tunnelId?: string;
  public readonly e2eKey?: string;

  public constructor(
    routerUrl: string,
    credential: string,
    instanceId: string,
    tunnelId?: string,
    e2eKey?: string,
  ) {
    this.routerUrl = routerUrl;
    this.credential = credential;
    this.instanceId = instanceId;
    this.tunnelId = tunnelId;
    this.e2eKey = e2eKey;
  }

  public static encode(value: TunnelGrant): JsonValue {
    const obj: JsonObject = new Map<string, JsonValue>();
    obj.set("router_url", JsonValue.fromString(value.routerUrl));
    obj.set("credential", JsonValue.fromString(value.credential));
    obj.set("instance_id", JsonValue.fromString(value.instanceId));
    if (value.tunnelId !== undefined) {
      obj.set("tunnel_id", JsonValue.fromString(value.tunnelId));
    }
    if (value.e2eKey !== undefined) {
      obj.set("e2e_key", JsonValue.fromString(value.e2eKey));
    }
    return JsonValue.fromObject(obj);
  }

  public static decode(value: JsonValue, path: string = ""): TunnelGrant {
    const obj: JsonObject = JsonCodecs.decodeObject(value, path);
    return new TunnelGrant(
      JsonCodecs.decodeRequired<string>(obj, "router_url", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "credential", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "instance_id", path, JsonCodecs.string),
      JsonCodecs.decodeOptional<string>(obj, "tunnel_id", path, JsonCodecs.string),
      JsonCodecs.decodeOptional<string>(obj, "e2e_key", path, JsonCodecs.string),
    );
  }

  public static readonly CODEC: JsonCodec<TunnelGrant> = new JsonCodec<TunnelGrant>(
    (v: TunnelGrant): JsonValue => TunnelGrant.encode(v),
    (v: JsonValue, p: string): TunnelGrant => TunnelGrant.decode(v, p),
  );
}

/** Connection options of a Mesh client. */
export class MeshOptions {
  public credentials?: RouterCredentials;
  public credentialSource?: CredentialSource;
  public credentialSourceKind: CredentialSourceKind = CredentialSourceKind.TOKEN;
  public e2eKey?: string;
  public e2eIdentity?: E2EIdentity;
  public peerId: string;
  public maxFrameSize: number = DEFAULT_MAX_FRAME_SIZE;
  public handshakeTimeoutMs: number = 10000;
  public deadlineGraceMs?: number;
  public pingIntervalMs: number | null = 15000;
  public pingTimeoutMs: number = 10000;
  public reconnect: ReconnectPolicy = ReconnectPolicy.DEFAULT;
  public retry: RetryPolicy = RetryPolicy.DEFAULT;
  public interceptors: Array<ClientInterceptor> = [];
  public callOptions: CallOptions = CallOptions.DEFAULT;
  public crypto?: MeshCallCrypto;
  public webSocketFactory?: WebSocketFactory;

  public constructor(peerId?: string) {
    this.peerId = peerId !== undefined ? peerId : newPeerId();
  }

  public clone(): MeshOptions {
    const out = new MeshOptions(this.peerId);
    out.credentials = this.credentials;
    out.credentialSource = this.credentialSource;
    out.credentialSourceKind = this.credentialSourceKind;
    out.e2eKey = this.e2eKey;
    out.e2eIdentity = this.e2eIdentity;
    out.maxFrameSize = this.maxFrameSize;
    out.handshakeTimeoutMs = this.handshakeTimeoutMs;
    out.deadlineGraceMs = this.deadlineGraceMs;
    out.pingIntervalMs = this.pingIntervalMs;
    out.pingTimeoutMs = this.pingTimeoutMs;
    out.reconnect = this.reconnect;
    out.retry = this.retry;
    out.interceptors = this.interceptors.slice();
    out.callOptions = this.callOptions;
    out.crypto = this.crypto;
    out.webSocketFactory = this.webSocketFactory;
    return out;
  }

  public validate(): void {
    if (this.credentials !== undefined && this.credentialSource !== undefined) {
      throw new ConfigurationError("Pass either credentials or credentialSource, not both");
    }
    if (this.credentialSource === undefined) {
      checkE2EAgreement(this.credentials?.token, this.e2eKey);
    } else if (this.e2eKey !== undefined && this.credentialSourceKind !== CredentialSourceKind.TUNNEL) {
      throw new ConfigurationError("e2eKey requires a tunnel credential source");
    }
    if (this.e2eKey !== undefined) {
      keyBytes(this.e2eKey, "An E2E key (the instance's X25519 public key)");
    }
    if (this.e2eIdentity !== undefined) {
      if (this.e2eKey === undefined) {
        throw new ConfigurationError(
          "e2eIdentity authenticates this client to the instance whose key you pinned: pass e2eKey too",
        );
      }
      this.e2eIdentity.validate();
    }
    if (this.credentials !== undefined) {
      this.credentials.authorization();
    }
    if (this.maxFrameSize <= 0 || this.handshakeTimeoutMs <= 0 || this.pingTimeoutMs <= 0) {
      throw new ConfigurationError("Limits must be positive");
    }
    if (this.pingIntervalMs !== null && this.pingIntervalMs <= 0) {
      throw new ConfigurationError("pingIntervalMs must be positive");
    }
    if (this.deadlineGraceMs !== undefined && this.deadlineGraceMs < 0) {
      throw new ConfigurationError("deadlineGraceMs must not be negative");
    }
    this.reconnect.validate();
    this.retry.validate();
    this.callOptions.validate();
  }
}
