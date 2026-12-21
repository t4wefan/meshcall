import type { CallOptions } from "./client.js";
import { normalizeServiceName } from "./contract-core.js";
import { TOKEN_PRINCIPAL_KEY, type BalanceKind, type StreamKind } from "./protocol.js";
import type { MeshCallRpc } from "./rpc.js";
import type { TunnelInfo } from "./tunnel.js";

export { TOKEN_PRINCIPAL_KEY };

export type RouterCredentials =
  | { readonly username: string; readonly password: string; readonly token?: never }
  | { readonly token: string; readonly username?: never; readonly password?: never };

export const RouterCredentials = {
  bearer(token: string): RouterCredentials {
    const creds: RouterCredentials = { token };
    authorizationHeader(creds);
    return creds;
  },
  basic(username: string, password: string): RouterCredentials {
    const creds: RouterCredentials = { username, password };
    authorizationHeader(creds);
    return creds;
  },
} as const;

export function authorizationHeader(auth: RouterCredentials): string {
  if (auth.token !== undefined) {
    if (!auth.token || /[\r\n]/u.test(auth.token) || auth.username !== undefined || auth.password !== undefined) {
      throw new TypeError("Set either a token or username/password");
    }
    return "Bearer " + auth.token;
  }
  if (!auth.username || !auth.password || /[:\r\n]/u.test(auth.username)) {
    throw new TypeError("A username and password are required");
  }
  return "Basic " + Buffer.from(auth.username + ":" + auth.password, "utf8").toString("base64");
}

export interface RouterScope {
  readonly service: string;
  readonly methods?: ReadonlyArray<string>;
  readonly register?: boolean;
  /** Restrict a registration scope to these instance ids. */
  readonly instance_ids?: ReadonlyArray<string>;
}

export function normalizeScopeService(service: string): string {
  if (service === "*" || service === "") return service;
  try {
    return normalizeServiceName(service).name;
  } catch {
    return service;
  }
}

export interface IssuedToken {
  readonly token: string;
  readonly token_id: string;
  readonly expires_at_unix_ms: number;
  readonly scopes: ReadonlyArray<RouterScope>;
  readonly principal?: string;
}

/** `renewToken`'s answer: the same token, with its new expiry. */
export interface RenewedToken {
  readonly token_id: string;
  readonly expires_at_unix_ms: number;
}

/** An outstanding temporary token as its issuer sees it (never the secret). */
export interface TokenInfo {
  readonly token_id: string;
  readonly issuer: string;
  readonly principal?: string;
  readonly instance_ids?: ReadonlyArray<string>;
  readonly expires_at_unix_ms: number;
  /** Past its expiry: it admits no new connection, but these stay up until revoked. */
  readonly expired: boolean;
  readonly connections: number;
}

export interface RouterIdentity {
  readonly username: string;
  readonly roles: ReadonlyArray<"client" | "server">;
  readonly register: ReadonlyArray<string>;
  readonly call: ReadonlyArray<string>;
  readonly expires_at_unix_ms: number | null;
  /** The instance ids this identity may register under, when bound. */
  readonly instance_ids?: ReadonlyArray<string>;
  /** The issuer-chosen principal of a temporary token, when set. */
  readonly principal?: string;
  /** The tunnel this connection belongs to, on a tunnel connection. */
  readonly tunnel?: TunnelInfo;
}

export const ROUTER_AUTH_SERVICE = "meshcall.router.v1.AuthService";
export const REGISTRY_SERVICE = "meshcall.router.v1.Registry";

export interface RegistryBalance {
  readonly kind: BalanceKind;
  readonly key?: string | null;
}

export interface RegistryInstance {
  readonly id: string;
  readonly inflight: number;
  readonly max_inflight?: number | null;
  readonly breaker: string;
  readonly draining: boolean;
  readonly node?: string;
}

export interface RegistryInstanceMethod {
  readonly name: string;
  readonly stream: StreamKind;
  readonly balance: RegistryBalance;
}

export interface RegistryInstanceService {
  readonly name: string;
  readonly targeted: boolean;
  readonly methods: ReadonlyArray<RegistryInstanceMethod>;
}

export interface RegistryInstanceDetail {
  readonly id: string;
  readonly inflight: number;
  readonly max_inflight?: number | null;
  readonly breaker: string;
  readonly draining: boolean;
  readonly node?: string;
  readonly capabilities?: ReadonlyArray<string>;
  readonly services: ReadonlyArray<RegistryInstanceService>;
}

export interface RegistryMethod {
  readonly name: string;
  readonly description?: string | null;
  readonly stream: StreamKind;
  readonly balance: RegistryBalance;
  readonly annotations?: Readonly<Record<string, unknown>> | null;
  readonly parameters?: ReadonlyArray<string>;
  readonly duplex_reason?: string | null;
  readonly instances?: ReadonlyArray<string>;
}

export interface RegistryService {
  readonly name: string;
  readonly version?: string | null;
  readonly description?: string | null;
  readonly targeted: boolean;
  readonly instances: ReadonlyArray<RegistryInstance>;
  readonly methods: ReadonlyArray<RegistryMethod>;
  readonly contract?: Readonly<Record<string, unknown>> | null;
}

export class RouterAuthClient {
  public constructor(private readonly client: MeshCallRpc) {}

  public whoami(options?: CallOptions): Promise<RouterIdentity> {
    return this.client.unary(ROUTER_AUTH_SERVICE, "whoami", {}, options);
  }

  public issueToken(
    request:
      | ReadonlyArray<RouterScope>
      | { readonly scopes: ReadonlyArray<RouterScope>; readonly ttl_seconds?: number; readonly principal?: string },
    options?: CallOptions,
  ): Promise<IssuedToken> {
    const rawScopes = Array.isArray(request)
      ? request
      : (request as { readonly scopes: ReadonlyArray<RouterScope> }).scopes;
    const ttlSeconds = Array.isArray(request)
      ? 900
      : ((request as { readonly ttl_seconds?: number }).ttl_seconds ?? 900);
    const principal = Array.isArray(request)
      ? undefined
      : (request as { readonly principal?: string }).principal;
    const scopes = rawScopes.map((scope) => ({
      ...scope,
      service: normalizeScopeService(scope.service),
    }));
    return this.client.unary(ROUTER_AUTH_SERVICE, "issue_token", {
      scopes,
      ttl_seconds: ttlSeconds,
      ...(principal !== undefined ? { principal } : {}),
    }, options);
  }

  public async revokeToken(tokenId: string, options?: CallOptions): Promise<boolean> {
    const result = await this.client.unary<{ token_id: string }, { revoked: boolean }>(
      ROUTER_AUTH_SERVICE, "revoke_token", { token_id: tokenId }, options,
    );
    return result.revoked;
  }

  public renewToken(tokenId: string, ttlSeconds: number, options?: CallOptions): Promise<RenewedToken> {
    return this.client.unary(ROUTER_AUTH_SERVICE, "renew_token", { token_id: tokenId, ttl_seconds: ttlSeconds }, options);
  }

  public async listTokens(options?: CallOptions): Promise<TokenInfo[]> {
    const result = await this.client.unary<Record<string, never>, { tokens: TokenInfo[] }>(
      ROUTER_AUTH_SERVICE, "list_tokens", {}, options,
    );
    return result.tokens ?? [];
  }
}
