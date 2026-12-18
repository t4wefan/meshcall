import { keyBytes } from "./E2E";
import { JsonCodec, JsonCodecs, JsonObject, JsonValue } from "./JsonValue";
import { CallOptions, TunnelGrant } from "./Options";

export const TUNNEL_SERVICE: string = "meshcall.router.v1.TunnelService";
export const ROUTER_AUTH_SERVICE: string = "meshcall.router.v1.AuthService";
export const REGISTRY_SERVICE: string = "meshcall.router.v1.Registry";

export interface BuiltinUnaryInvoker {
  unary<Req, Res>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    responseCodec: JsonCodec<Res>,
    options?: CallOptions,
  ): Promise<Res>;
}

/** Normalizes an unversioned service name to `.v0` as the Router expects. */
export function normalizeScopeService(service: string): string {
  if (service === "*" || service.length === 0) {
    return service;
  }
  const parts: Array<string> = service.split(".");
  for (let i = 0; i < parts.length; i++) {
    const p: string = parts[i];
    if (p.length > 1 && p.charAt(0) === "v") {
      const c: number = p.charCodeAt(1);
      if (c >= 0x30 && c <= 0x39) {
        return service;
      }
    }
  }
  return service + ".v0";
}

export class TunnelScope {
  public readonly service: string;
  public readonly methods: Array<string>;

  public constructor(service: string, methods: Array<string> = ["*"]) {
    this.service = service;
    this.methods = methods;
  }

  public static encode(value: TunnelScope): JsonValue {
    const obj: JsonObject = new Map<string, JsonValue>();
    obj.set("service", JsonCodecs.string.encode(value.service));
    obj.set("methods", JsonCodecs.array<string>(JsonCodecs.string).encode(value.methods));
    return JsonValue.fromObject(obj);
  }

  public static decode(value: JsonValue, path: string = ""): TunnelScope {
    const obj: JsonObject = JsonCodecs.decodeObject(value, path);
    return new TunnelScope(
      JsonCodecs.decodeRequired<string>(obj, "service", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<Array<string>>(obj, "methods", path, JsonCodecs.array<string>(JsonCodecs.string)),
    );
  }

  public static readonly CODEC: JsonCodec<TunnelScope> = new JsonCodec<TunnelScope>(
    (v: TunnelScope): JsonValue => TunnelScope.encode(v),
    (v: JsonValue, p: string): TunnelScope => TunnelScope.decode(v, p),
  );
}

export class TunnelInfo {
  public readonly tunnelId: string;
  public readonly instanceId: string;
  public readonly principal: string;
  public readonly scopes: Array<TunnelScope>;
  public readonly expiresAtUnixMs: number;
  public readonly maxConnections?: number;
  public readonly e2eKey?: string;
  public readonly connections: number;
  public readonly online: boolean;

  public constructor(
    tunnelId: string,
    instanceId: string,
    principal: string,
    scopes: Array<TunnelScope>,
    expiresAtUnixMs: number,
    connections: number,
    online: boolean,
    maxConnections?: number,
    e2eKey?: string,
  ) {
    this.tunnelId = tunnelId;
    this.instanceId = instanceId;
    this.principal = principal;
    this.scopes = scopes;
    this.expiresAtUnixMs = expiresAtUnixMs;
    this.connections = connections;
    this.online = online;
    this.maxConnections = maxConnections;
    this.e2eKey = e2eKey;
  }

  public static decode(value: JsonValue, path: string = ""): TunnelInfo {
    const obj: JsonObject = JsonCodecs.decodeObject(value, path);
    return new TunnelInfo(
      JsonCodecs.decodeRequired<string>(obj, "tunnel_id", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "instance_id", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "principal", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<Array<TunnelScope>>(obj, "scopes", path, JsonCodecs.array<TunnelScope>(TunnelScope.CODEC)),
      JsonCodecs.decodeRequired<number>(obj, "expires_at_unix_ms", path, JsonCodecs.int),
      JsonCodecs.decodeRequired<number>(obj, "connections", path, JsonCodecs.int),
      JsonCodecs.decodeRequired<boolean>(obj, "online", path, JsonCodecs.bool),
      JsonCodecs.decodeOptional<number>(obj, "max_connections", path, JsonCodecs.int),
      JsonCodecs.decodeOptional<string>(obj, "e2e_key", path, JsonCodecs.string),
    );
  }

  public static readonly CODEC: JsonCodec<TunnelInfo> = new JsonCodec<TunnelInfo>(
    (_v: TunnelInfo): JsonValue => JsonValue.emptyObject(),
    (v: JsonValue, p: string): TunnelInfo => TunnelInfo.decode(v, p),
  );
}

export class OpenedTunnel {
  public readonly credential: string;
  public readonly tunnelId: string;
  public readonly instanceId: string;
  public readonly principal: string;
  public readonly scopes: Array<TunnelScope>;
  public readonly expiresAtUnixMs: number;
  public readonly maxConnections?: number;
  public readonly e2eKey?: string;

  public constructor(
    credential: string,
    tunnelId: string,
    instanceId: string,
    principal: string,
    scopes: Array<TunnelScope>,
    expiresAtUnixMs: number,
    maxConnections?: number,
    e2eKey?: string,
  ) {
    this.credential = credential;
    this.tunnelId = tunnelId;
    this.instanceId = instanceId;
    this.principal = principal;
    this.scopes = scopes;
    this.expiresAtUnixMs = expiresAtUnixMs;
    this.maxConnections = maxConnections;
    this.e2eKey = e2eKey;
  }

  public grant(routerUrl: string): TunnelGrant {
    return new TunnelGrant(routerUrl, this.credential, this.instanceId, this.tunnelId, this.e2eKey);
  }

  public static decode(value: JsonValue, path: string = ""): OpenedTunnel {
    const obj: JsonObject = JsonCodecs.decodeObject(value, path);
    return new OpenedTunnel(
      JsonCodecs.decodeRequired<string>(obj, "credential", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "tunnel_id", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "instance_id", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<string>(obj, "principal", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<Array<TunnelScope>>(obj, "scopes", path, JsonCodecs.array<TunnelScope>(TunnelScope.CODEC)),
      JsonCodecs.decodeRequired<number>(obj, "expires_at_unix_ms", path, JsonCodecs.int),
      JsonCodecs.decodeOptional<number>(obj, "max_connections", path, JsonCodecs.int),
      JsonCodecs.decodeOptional<string>(obj, "e2e_key", path, JsonCodecs.string),
    );
  }

  public static readonly CODEC: JsonCodec<OpenedTunnel> = new JsonCodec<OpenedTunnel>(
    (_v: OpenedTunnel): JsonValue => JsonValue.emptyObject(),
    (v: JsonValue, p: string): OpenedTunnel => OpenedTunnel.decode(v, p),
  );
}

export class OpenTunnelRequest {
  public readonly instance: string;
  public readonly scopes: Array<TunnelScope>;
  public readonly principal: string;
  public readonly ttlSeconds: number;
  public readonly maxConnections?: number;
  public readonly e2eKey?: string;

  public constructor(
    instance: string,
    scopes: Array<TunnelScope>,
    principal: string,
    ttlSeconds: number = 3600,
    maxConnections?: number,
    e2eKey?: string,
  ) {
    this.instance = instance;
    this.scopes = scopes;
    this.principal = principal;
    this.ttlSeconds = ttlSeconds;
    this.maxConnections = maxConnections;
    this.e2eKey = e2eKey;
  }
}

export class TunnelsClient {
  private readonly invoker: BuiltinUnaryInvoker;

  public constructor(invoker: BuiltinUnaryInvoker) {
    this.invoker = invoker;
  }

  public async open(request: OpenTunnelRequest, options?: CallOptions): Promise<OpenedTunnel> {
    if (request.e2eKey !== undefined) {
      keyBytes(request.e2eKey, "An E2E key (the instance's X25519 public key)");
    }
    const wire: JsonObject = new Map<string, JsonValue>();
    wire.set("instance_id", JsonValue.fromString(request.instance));
    const normScopes: Array<TunnelScope> = [];
    for (let i = 0; i < request.scopes.length; i++) {
      const s: TunnelScope = request.scopes[i];
      normScopes.push(new TunnelScope(normalizeScopeService(s.service), s.methods));
    }
    wire.set("scopes", JsonCodecs.array<TunnelScope>(TunnelScope.CODEC).encode(normScopes));
    wire.set("principal", JsonValue.fromString(request.principal));
    wire.set("ttl_seconds", JsonValue.fromNumber(request.ttlSeconds));
    if (request.maxConnections !== undefined) {
      wire.set("max_connections", JsonValue.fromNumber(request.maxConnections));
    }
    if (request.e2eKey !== undefined) {
      wire.set("e2e_key", JsonValue.fromString(request.e2eKey));
    }
    return this.invoker.unary<JsonObject, OpenedTunnel>(
      TUNNEL_SERVICE,
      "open",
      wire,
      JsonCodecs.jsonObject,
      OpenedTunnel.CODEC,
      options,
    );
  }

  public async revoke(tunnelId: string, options?: CallOptions): Promise<boolean> {
    const wire: JsonObject = new Map<string, JsonValue>();
    wire.set("tunnel_id", JsonValue.fromString(tunnelId));
    const res: JsonObject = await this.invoker.unary<JsonObject, JsonObject>(
      TUNNEL_SERVICE,
      "revoke",
      wire,
      JsonCodecs.jsonObject,
      JsonCodecs.jsonObject,
      options,
    );
    return res.get("revoked")?.asBool() ?? false;
  }

  public async list(options?: CallOptions): Promise<Array<TunnelInfo>> {
    const res: JsonObject = await this.invoker.unary<JsonObject, JsonObject>(
      TUNNEL_SERVICE,
      "list",
      new Map<string, JsonValue>(),
      JsonCodecs.jsonObject,
      JsonCodecs.jsonObject,
      options,
    );
    const arr: Array<JsonValue> | undefined = res.get("tunnels")?.asArray();
    if (arr === undefined) {
      return [];
    }
    const out: Array<TunnelInfo> = [];
    for (let i = 0; i < arr.length; i++) {
      out.push(TunnelInfo.decode(arr[i], "tunnels." + i.toString()));
    }
    return out;
  }
}

export class RouterIdentity {
  public readonly username: string;
  public readonly roles: Array<string>;
  public readonly register: Array<string>;
  public readonly call: Array<string>;
  public readonly expiresAtUnixMs?: number;
  public readonly instanceIds?: Array<string>;
  public readonly principal?: string;
  public readonly tunnel?: TunnelInfo;

  public constructor(
    username: string,
    roles: Array<string>,
    register: Array<string>,
    call: Array<string>,
    expiresAtUnixMs?: number,
    instanceIds?: Array<string>,
    principal?: string,
    tunnel?: TunnelInfo,
  ) {
    this.username = username;
    this.roles = roles;
    this.register = register;
    this.call = call;
    this.expiresAtUnixMs = expiresAtUnixMs;
    this.instanceIds = instanceIds;
    this.principal = principal;
    this.tunnel = tunnel;
  }

  public static decode(value: JsonValue, path: string = ""): RouterIdentity {
    const obj: JsonObject = JsonCodecs.decodeObject(value, path);
    return new RouterIdentity(
      JsonCodecs.decodeRequired<string>(obj, "username", path, JsonCodecs.string),
      JsonCodecs.decodeRequired<Array<string>>(obj, "roles", path, JsonCodecs.array<string>(JsonCodecs.string)),
      JsonCodecs.decodeRequired<Array<string>>(obj, "register", path, JsonCodecs.array<string>(JsonCodecs.string)),
      JsonCodecs.decodeRequired<Array<string>>(obj, "call", path, JsonCodecs.array<string>(JsonCodecs.string)),
      JsonCodecs.decodeOptional<number>(obj, "expires_at_unix_ms", path, JsonCodecs.int),
      JsonCodecs.decodeOptional<Array<string>>(obj, "instance_ids", path, JsonCodecs.array<string>(JsonCodecs.string)),
      JsonCodecs.decodeOptional<string>(obj, "principal", path, JsonCodecs.string),
      JsonCodecs.decodeOptional<TunnelInfo>(obj, "tunnel", path, TunnelInfo.CODEC),
    );
  }

  public static readonly CODEC: JsonCodec<RouterIdentity> = new JsonCodec<RouterIdentity>(
    (_v: RouterIdentity): JsonValue => JsonValue.emptyObject(),
    (v: JsonValue, p: string): RouterIdentity => RouterIdentity.decode(v, p),
  );
}

export class RouterAuthClient {
  private readonly invoker: BuiltinUnaryInvoker;

  public constructor(invoker: BuiltinUnaryInvoker) {
    this.invoker = invoker;
  }

  public whoami(options?: CallOptions): Promise<RouterIdentity> {
    return this.invoker.unary<JsonObject, RouterIdentity>(
      ROUTER_AUTH_SERVICE,
      "whoami",
      new Map<string, JsonValue>(),
      JsonCodecs.jsonObject,
      RouterIdentity.CODEC,
      options,
    );
  }
}

export class RegistryClient {
  private readonly invoker: BuiltinUnaryInvoker;

  public constructor(invoker: BuiltinUnaryInvoker) {
    this.invoker = invoker;
  }

  public list(options?: CallOptions): Promise<JsonObject> {
    return this.invoker.unary<JsonObject, JsonObject>(
      REGISTRY_SERVICE,
      "list",
      new Map<string, JsonValue>(),
      JsonCodecs.jsonObject,
      JsonCodecs.jsonObject,
      options,
    );
  }

  public describe(service: string, options?: CallOptions): Promise<JsonObject> {
    const wire: JsonObject = new Map<string, JsonValue>();
    wire.set("service", JsonValue.fromString(normalizeScopeService(service)));
    return this.invoker.unary<JsonObject, JsonObject>(
      REGISTRY_SERVICE,
      "describe",
      wire,
      JsonCodecs.jsonObject,
      JsonCodecs.jsonObject,
      options,
    );
  }
}
