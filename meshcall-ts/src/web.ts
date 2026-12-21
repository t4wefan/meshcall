/**
 * `meshcall/web`: a MeshCall client over the Router's HTTP v1 API
 * (docs/protocol.md → HTTP calls) using `fetch`. No Node imports: it runs in
 * browsers, Deno, Bun, edge runtimes and Node 18+. Browsers cannot set
 * `Authorization` on a WebSocket, which is why the web client speaks HTTP.
 *
 *   import { Router, Mesh } from "meshcall/web";
 *   const router = new Router("https://router.example");
 *   const mesh = new Mesh(router, { token: "mk_…" });
 *   const chat = new ChatClient(mesh); // any generated client without duplex methods
 *
 * Unary, server-stream and client-stream calls behave like WebSocket `Mesh`'s:
 * the same options, errors, trailers, local schema validation and unary retry
 * policy. A client stream's items are collected and sent as one NDJSON body.
 * Duplex is WebSocket-only.
 * Calling from another origin needs `--http-cors-origin` on the Router.
 */
import { z } from "zod";

import type { CallOptions, DuplexCallOptions } from "./client.js";
import {
  bindService, isService, method, mutates, normalizeServiceName, query, renderContract, service, serviceSpec,
  stream, contractEntry, type JsonSchema, type MethodSpec, type ServiceOptions, type ServiceSpec,
} from "./contract-core.js";
import { dependency, meta, type Injectable } from "./di.js";
import { contractWarnings, lintService, renderWarning, type ContractWarning } from "./diagnostics.js";
import { CallCancelledError, DeadlineExceededError, MeshCallError, ProtocolError, UnavailableError } from "./errors.js";
import type { RpcLogger } from "./log.js";
import {
  clientDeadlineGraceMs, retryUnary, validateMetadata, type ReconnectPolicy, type RetryPolicy,
} from "./policy.js";
import type { Metadata } from "./protocol.js";
import { mergeCallOptions, type MeshCallRpc, type RpcDuplex, type RpcStream } from "./rpc.js";
import type { DuplexChannel, RpcContext, ServerCallNext, ServerInterceptor } from "./service.js";
import { askCredentialSource, kindedSource, type CredentialOption, type CredentialSource } from "./credentials.js";
// Types only: importing router-auth's values would pull Node-only Buffer usage into browser bundles.
import type {
  IssuedToken, RegistryInstanceDetail, RegistryInstanceMethod, RegistryInstanceService, RegistryService, RenewedToken,
  RouterIdentity, RouterScope, TokenInfo,
} from "./router-auth.js";
import {
  checkTunnelCredential, normalizeScopeService, TUNNEL_CREDENTIAL_PREFIX, TunnelsClient,
  type E2EPairingPskHook, type E2EPeerHook, type ListTunnelsOptions, type Tunnel, type TunnelClosed,
  type TunnelClosedHook, type TunnelOffer, type TunnelOfferHook, type TunnelPolicy,
} from "./tunnel.js";
import {
  checkE2EAgreement, checkE2EIdentity, checkE2EKey, checkE2EPrivateKey, type E2EIdentity, type E2EPeer,
} from "./e2e.js";
import { WebSocketTransport } from "./web-socket.js";
import {
  WebMeshCallServer, WebRunningServer, type WebMountOptions, type WebServeOptions, type WebServerOptions,
} from "./web-server.js";
import { checkReceived } from "./validation.js";

export { z };
export {
  contractEntry, isService, method, mutates, normalizeServiceName, query, renderContract, service, serviceSpec,
  stream, type JsonSchema, type MethodSpec, type ServiceOptions, type ServiceSpec,
};
export { dependency, meta, type Injectable };
export { contractWarnings, lintService, renderWarning, type ContractWarning };
export type { DuplexChannel, RpcContext, ServerCallNext, ServerInterceptor };
export type {
  E2EPairingPskHook, E2EPeer, E2EPeerHook, Tunnel, TunnelClosed, TunnelClosedHook, TunnelOffer, TunnelOfferHook,
};
export { WebMeshCallServer, WebRunningServer, type WebMountOptions, type WebServeOptions, type WebServerOptions };

export type { CallOptions } from "./client.js";
export {
  CallCancelledError, DeadlineExceededError, ErrorCode, InternalError, InvalidArgumentError, MeshCallError,
  MethodNotFoundError, PermissionDeniedError, ProtocolError, ResourceExhaustedError, UnauthenticatedError,
  UnavailableError, type Violation,
} from "./errors.js";
export {
  e2ePublicKey, generateE2EKey, generateE2EPsk, type E2EIdentity, type E2EKeyPair, type E2EPairing,
} from "./e2e.js";
export type { MeshCallRpc, RpcDuplex, RpcStream } from "./rpc.js";
export { CredentialSourceError, type CredentialOption, type CredentialSource } from "./credentials.js";
export {
  TunnelsClient, type ListTunnelsOptions, type OpenedTunnel, type OpenTunnelRequest, type TunnelInfo, type TunnelScope,
} from "./tunnel.js";
export type {
  RegistryInstanceDetail, RegistryInstanceMethod, RegistryInstanceService,
};

export const DEFAULT_ROUTER_URL = "ws://127.0.0.1:8765";

export type RouterEndpoint = string | { readonly unixPath: string } | { readonly pipe: string };

export interface RouterOptions {
  readonly url?: RouterEndpoint | ReadonlyArray<RouterEndpoint>;
  /** Unix socket path (not on Windows: use `pipe`). */
  readonly unixPath?: string;
  /** Named pipe `\\.\pipe\NAME` (Windows only). */
  readonly pipe?: string;
}

const VALID_ROUTER_OPTION_KEYS = new Set(["url", "unixPath", "pipe"]);

function defaultRouterEndpoint(): string {
  const envUrl = (
    (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env?.MESHCALL_ROUTER_URL ?? ""
  ).trim();
  return envUrl !== "" ? envUrl : DEFAULT_ROUTER_URL;
}

function isHttpEndpoint(endpoint: RouterEndpoint): boolean {
  return typeof endpoint === "string" && (endpoint.startsWith("http://") || endpoint.startsWith("https://"));
}

function validateEndpointScheme(endpoint: RouterEndpoint): void {
  if (typeof endpoint !== "string") return;
  if (
    endpoint.startsWith("ws://") ||
    endpoint.startsWith("wss://") ||
    endpoint.startsWith("http://") ||
    endpoint.startsWith("https://") ||
    endpoint.startsWith("unix://") ||
    endpoint.startsWith("pipe://")
  ) {
    return;
  }
  throw new TypeError(
    `Router URL must use ws://, wss://, http://, https://, unix:// or pipe://, got ${JSON.stringify(endpoint)}`,
  );
}

export function formatRouterEndpointUrl(endpoint: RouterEndpoint): string {
  if (typeof endpoint === "string") return endpoint;
  if ("unixPath" in endpoint) {
    return endpoint.unixPath.startsWith("unix://") ? endpoint.unixPath : `unix://${endpoint.unixPath}`;
  }
  const bare = endpoint.pipe.startsWith("pipe://")
    ? endpoint.pipe.slice("pipe://".length)
    : endpoint.pipe.replace(/^\\\\\.\\pipe\\/u, "");
  return `pipe://${bare}`;
}

function resolveRouterEndpoints(options: RouterOptions): {
  endpoints: ReadonlyArray<RouterEndpoint>;
  isHttp: boolean;
} {
  for (const key of Object.keys(options)) {
    if (!VALID_ROUTER_OPTION_KEYS.has(key)) {
      throw new TypeError(
        `Router only describes an endpoint (url, unixPath, or pipe); unknown option ${JSON.stringify(key)} — pass connection and auth options to new Mesh(router, options)`,
      );
    }
  }
  const count = [options.url, options.unixPath, options.pipe].filter((v) => v !== undefined).length;
  if (count > 1) {
    throw new TypeError("Choose one of url, unixPath (not on Windows) or pipe (Windows)");
  }
  let endpoints: ReadonlyArray<RouterEndpoint>;
  if (options.unixPath !== undefined) {
    if (options.unixPath.trim() === "") throw new RangeError("unixPath must not be empty");
    endpoints = [{ unixPath: options.unixPath }];
  } else if (options.pipe !== undefined) {
    if (options.pipe.trim() === "") throw new RangeError("pipe must not be empty");
    endpoints = [{ pipe: options.pipe }];
  } else if (options.url !== undefined) {
    const list = Array.isArray(options.url)
      ? [...(options.url as ReadonlyArray<RouterEndpoint>)]
      : [options.url as RouterEndpoint];
    if (list.length === 0) throw new RangeError("At least one Router endpoint is required");
    endpoints = list;
  } else {
    endpoints = [defaultRouterEndpoint()];
  }

  for (const ep of endpoints) {
    validateEndpointScheme(ep);
  }
  const httpCount = endpoints.filter(isHttpEndpoint).length;
  if (httpCount > 0 && httpCount !== endpoints.length) {
    throw new TypeError("Cannot mix HTTP(S) and WebSocket/Unix/pipe endpoints in the same Router");
  }
  return { endpoints, isHttp: httpCount > 0 };
}

/**
 * Pure endpoint descriptor for a remote or external `meshcall-router`.
 * Performs zero I/O; pass it to `new Mesh(router)` or `await Mesh.connect(router)`.
 */
export class Router {
  public readonly options: RouterOptions;
  public readonly endpoints: ReadonlyArray<RouterEndpoint>;
  public readonly isHttp: boolean;

  public constructor(
    options: RouterOptions | RouterEndpoint | ReadonlyArray<RouterEndpoint> = {},
  ) {
    if (typeof options === "string") {
      this.options = { url: options };
    } else if (Array.isArray(options)) {
      this.options = { url: options };
    } else if (typeof options === "object" && options !== null) {
      if ("unixPath" in options && Object.keys(options).length === 1 && typeof options.unixPath === "string") {
        this.options = { unixPath: options.unixPath };
      } else if ("pipe" in options && Object.keys(options).length === 1 && typeof options.pipe === "string") {
        this.options = { pipe: options.pipe };
      } else {
        this.options = options as RouterOptions;
      }
    } else {
      throw new TypeError("Router expects a URL string, array of endpoints, or RouterOptions object");
    }
    const resolved = resolveRouterEndpoints(this.options);
    this.endpoints = resolved.endpoints;
    this.isHttp = resolved.isHttp;
  }

  public get url(): string {
    return formatRouterEndpointUrl(this.endpoints[0]!);
  }

  public get urls(): ReadonlyArray<string> {
    return this.endpoints.map(formatRouterEndpointUrl);
  }
}

export interface HttpTransportOptions {
  /** Authorization header value (e.g. `Bearer mk_...` or `Basic ...`), or built from `token`. */
  readonly authorization?: string;
  /** An API key (`mk_…`) or temporary token (`mt_…`), sent as a Bearer token. */
  readonly token?: string;
  /**
   * Asked for a bearer credential before every request instead of `token`;
   * a 401 from the Router asks it again and resends once
   * (docs/protocol.md → Credential sources).
   */
  readonly authSource?: CredentialSource;
  /** Extra headers on every request. */
  readonly headers?: Readonly<Record<string, string>>;
  /** Defaults to the global `fetch`. */
  readonly fetch?: typeof fetch;
  /** Built-in retry for unary calls; `false` disables. */
  readonly retry?: RetryPolicy | false;
  /** Reconnect backoff policy. */
  readonly reconnect?: ReconnectPolicy;
  /** Extra time past `timeoutMs` before failing locally. Defaults to `max(1s, 10%)`. */
  readonly deadlineGraceMs?: number;
  readonly logger?: RpcLogger;
}

export interface MeshWebOptions {
  /**
   * An API key (`mk_…`) or temporary token (`mt_…`), sent as a Bearer token;
   * or a function returning one, asked before every connection or request
   * (docs/protocol.md → Credential sources).
   */
  readonly token?: CredentialOption;
  /**
   * A tunnel credential (`mtun_…`): the Mesh reaches only the tunnel's
   * instance. Over `ws(s)://` it is sent in `hello`, never in the URL. Or a
   * function returning one (a new tunnel of the same instance), asked before
   * every connection; the Router refusing the old one asks it again.
   */
  readonly tunnel?: CredentialOption;
  /**
   * The instance public key the issuer pinned for this tunnel: every call is
   * then sealed end to end, and the connection fails unless the instance
   * proves it holds the matching private key. Take it from the issuer, never
   * from the Router. Needs `tunnel` and a `ws://` or `wss://` Router.
   */
  readonly e2eKey?: string;
  /**
   * This client's own key and the id of the instance whose key it pinned:
   * the client then authenticates itself to the instance (Noise IK), pairing
   * first (IKpsk2) with `pairing`. Never falls back to NK. Needs `e2eKey`.
   */
  readonly e2eIdentity?: E2EIdentity;
  /** WebSocket keepalive ping cadence; `null` disables. Default 15 s. */
  readonly pingIntervalMs?: number | null;
  /** Extra headers on every request. */
  readonly headers?: Readonly<Record<string, string>>;
  /** Defaults to the global `fetch`. */
  readonly fetch?: typeof fetch;
  /** Built-in retry for unary calls; `false` disables. */
  readonly retry?: RetryPolicy | false;
  /** Reconnect backoff policy. */
  readonly reconnect?: ReconnectPolicy;
  /** Extra time past `timeoutMs` before failing locally. Defaults to `max(1s, 10%)`. */
  readonly deadlineGraceMs?: number;
  readonly logger?: RpcLogger;
  /** Defaults to the global `WebSocket`. */
  readonly WebSocket?: typeof WebSocket;
  readonly maxFrameSize?: number;
  readonly handshakeTimeoutMs?: number;
  readonly pingTimeoutMs?: number;
}

/** A plain-JS typo must not leave the Mesh quietly anonymous; keeping this
 * table a `Record` makes the compiler insist on every option. */
const WEB_OPTIONS: Readonly<Record<keyof MeshWebOptions, true>> = {
  token: true, tunnel: true, e2eKey: true, e2eIdentity: true, pingIntervalMs: true, headers: true, fetch: true,
  retry: true, reconnect: true, deadlineGraceMs: true, logger: true, WebSocket: true, maxFrameSize: true,
  handshakeTimeoutMs: true, pingTimeoutMs: true,
};

function checkWebOptions(options: MeshWebOptions): void {
  for (const [key, value] of Object.entries(options)) {
    if (value === undefined || Object.hasOwn(WEB_OPTIONS, key)) continue;
    if (key === "credentials") {
      throw new TypeError("meshcall/web has no credentials option (accounts stay server-side): pass { token } or { tunnel }");
    }
    throw new TypeError("Unknown Mesh option " + JSON.stringify(key) + "; meshcall/web takes " + Object.keys(WEB_OPTIONS).join(", "));
  }
}

const REGISTRY_SERVICE = "meshcall.router.v1.Registry";
const ROUTER_AUTH_SERVICE = "meshcall.router.v1.AuthService";


/** Local deadline and caller signal folded into one AbortController. */
class CallControl {
  public readonly controller = new AbortController();
  private timer: ReturnType<typeof setTimeout> | undefined;
  private failure: MeshCallError | undefined;
  private readonly onAbort = () => this.abort(new CallCancelledError("Call was cancelled"));

  public constructor(private readonly options: CallOptions, budgetMs: number | undefined) {
    if (options.signal?.aborted === true) this.abort(new CallCancelledError("Call was cancelled"));
    options.signal?.addEventListener("abort", this.onAbort, { once: true });
    if (budgetMs !== undefined) {
      this.timer = setTimeout(() => this.abort(new DeadlineExceededError("Call deadline exceeded", {
        details: { source: "client" },
      })), budgetMs);
    }
  }

  public abort(error: MeshCallError): void {
    this.failure ??= error;
    this.controller.abort();
  }

  /** The error to report for a failed request: ours if we aborted it. */
  public error(cause: unknown): unknown {
    if (this.failure !== undefined) return this.failure;
    if (cause instanceof MeshCallError) return cause;
    return new UnavailableError("HTTP request failed: " + String(cause), { retryable: true });
  }

  public done(): void {
    if (this.timer !== undefined) clearTimeout(this.timer);
    this.options.signal?.removeEventListener("abort", this.onAbort);
  }
}

function trailersOf(headers: Headers): Metadata {
  const trailers: Record<string, string> = {};
  headers.forEach((value, name) => {
    if (name.toLowerCase().startsWith("meshcall-trailer-")) trailers[name.slice("meshcall-trailer-".length)] = value;
  });
  return trailers;
}

function errorOf(body: unknown, status: number): MeshCallError {
  const error = (body as { error?: { code?: unknown; message?: unknown; retryable?: unknown; details?: unknown } } | null)?.error;
  if (error !== undefined && typeof error.code === "string") {
    return MeshCallError.fromCode(error.code, typeof error.message === "string" ? error.message : "", {
      retryable: error.retryable === true,
      details: (error.details ?? null) as Record<string, unknown> | null,
    });
  }
  return new UnavailableError("HTTP " + status + " without a MeshCall error", { retryable: status >= 500 });
}

/** @internal HTTP v1 transport used by `Mesh` when connecting over HTTP(S). */
export class HttpTransport implements MeshCallRpc {
  private readonly base: string;
  private readonly fetcher: typeof fetch;
  private defaultCallOptions: CallOptions = {};

  public constructor(url: string, private readonly options: HttpTransportOptions = {}) {
    this.base = url.replace(/^ws(s?):/u, "http$1:").replace(/\/+$/u, "");
    this.fetcher = options.fetch ?? globalThis.fetch.bind(globalThis);
  }

  public withOptions(options: CallOptions): this {
    const clone = Object.create(HttpTransport.prototype) as this;
    Object.assign(clone, {
      base: this.base,
      fetcher: this.fetcher,
      options: this.options,
      defaultCallOptions: mergeCallOptions(this.defaultCallOptions, options),
    });
    return clone;
  }

  public async unary<Request, Response>(
    service: string, method: string, request: Request, options: CallOptions = {},
  ): Promise<Response> {
    const merged = mergeCallOptions(this.defaultCallOptions, options);
    return retryUnary(this.options.retry, merged, async (timeoutMs) => {
      const attemptOptions = timeoutMs === undefined ? merged : { ...merged, timeoutMs };
      const { body } = await this.call(service, method, JSON.stringify(request ?? null), "application/json", attemptOptions);
      checkReceived(merged.responseSchema, body, "response");
      return body as Response;
    });
  }

  public async clientStream<Request, Item, Response>(
    service: string, method: string, request: Request, items: AsyncIterable<Item>, options: CallOptions = {},
  ): Promise<Response> {
    options = mergeCallOptions(this.defaultCallOptions, options);
    const lines = [JSON.stringify(request ?? null)];
    for await (const item of items) lines.push(JSON.stringify(item));
    const { body } = await this.call(service, method, lines.join("\n") + "\n", "application/x-ndjson", options);
    checkReceived(options.responseSchema, body, "response");
    return body as Response;
  }

  public serverStream<Request, Item>(
    service: string, method: string, request: Request, options: CallOptions = {},
  ): RpcStream<Item> {
    options = mergeCallOptions(this.defaultCallOptions, options);
    return new HttpServerStream<Item>((control) => this.open(
      service, method, JSON.stringify(request ?? null), "application/json", options, control,
    ), options, this.budget(options));
  }

  public duplex<Request, InputItem, OutputItem>(
    _service: string, _method: string, _request: Request, _options?: DuplexCallOptions,
  ): RpcDuplex<InputItem, OutputItem> {
    throw new MeshCallError("method_not_found", "duplex methods are WebSocket-only", {
      details: { source: "client", reason: "duplex_over_http" },
    });
  }

  private budget(options: CallOptions): number | undefined {
    if (options.timeoutMs === undefined) return undefined;
    return options.timeoutMs + (this.options.deadlineGraceMs ?? clientDeadlineGraceMs(options.timeoutMs));
  }

  /** A call answered with one JSON document (unary, client stream). */
  private async call(
    service: string, method: string, body: string, contentType: string, options: CallOptions,
  ): Promise<{ body: unknown; trailers: Metadata }> {
    const control = new CallControl(options, this.budget(options));
    try {
      const response = await this.open(service, method, body, contentType, options, control);
      const text = await response.text();
      let parsed: unknown = null;
      try {
        parsed = text.trim() === "" ? null : JSON.parse(text);
      } catch {
        throw new ProtocolError("The Router's response is not JSON", { details: { source: "client" } });
      }
      return { body: parsed, trailers: trailersOf(response.headers) };
    } catch (error) {
      throw control.error(error);
    } finally {
      control.done();
    }
  }

  /** Sends the request; resolves with a 2xx response or throws the call's error. */
  private async open(
    service: string, method: string, body: string, contentType: string, options: CallOptions, control: CallControl,
  ): Promise<Response> {
    const headers: Record<string, string> = { ...(this.options.headers ?? {}), "Content-Type": contentType };
    const source = this.options.authSource;
    if (source !== undefined) {
      headers.Authorization = "Bearer " + await askCredentialSource(source);
    } else if (this.options.authorization !== undefined) {
      headers.Authorization = this.options.authorization;
    } else if (this.options.token !== undefined) {
      headers.Authorization = "Bearer " + this.options.token;
    }
    if (options.timeoutMs !== undefined) headers["MeshCall-Timeout-Ms"] = String(Math.max(1, Math.round(options.timeoutMs)));
    if (options.idleTimeoutMs !== undefined) headers["MeshCall-Idle-Timeout-Ms"] = String(Math.max(1, Math.round(options.idleTimeoutMs)));
    if (options.idempotencyKey !== undefined) headers["Idempotency-Key"] = options.idempotencyKey;
    if (options.instance !== undefined) headers["MeshCall-Instance"] = options.instance;
    for (const [key, value] of Object.entries(validateMetadata(options.metadata) ?? {})) headers["MeshCall-Meta-" + key] = value;
    const url = this.base + "/v1/call/" + encodeURIComponent(service) + "/" + encodeURIComponent(method);
    let response = await this.fetcher(url, { method: "POST", headers, body, signal: control.controller.signal });
    if (response.status === 401 && source !== undefined) {
      // The Router refused the credential before routing: nothing ran, so a
      // new one from the source may be sent once more.
      await response.body?.cancel().catch(() => undefined);
      headers.Authorization = "Bearer " + await askCredentialSource(source);
      response = await this.fetcher(url, { method: "POST", headers, body, signal: control.controller.signal });
    }
    if (response.ok) return response;
    let parsed: unknown = null;
    try {
      parsed = await response.json();
    } catch {
      // Not a MeshCall error envelope (a proxy's page, an empty body).
    }
    throw errorOf(parsed, response.status);
  }
}

/** A server stream read from NDJSON envelopes: {"item"} …, then {"end"} or {"error"}. */
class HttpServerStream<Item> implements RpcStream<Item> {
  public trailers: Readonly<Metadata> = {};
  private readonly control: CallControl;
  private reader: ReadableStreamDefaultReader<Uint8Array> | undefined;
  private readonly opened: Promise<void>;
  private readonly decoder = new TextDecoder();
  private buffer = "";
  private finished = false;

  public constructor(
    open: (control: CallControl) => Promise<Response>,
    private readonly options: CallOptions,
    budgetMs: number | undefined,
  ) {
    this.control = new CallControl(options, budgetMs);
    this.opened = open(this.control).then((response) => {
      if (response.body === null) throw new ProtocolError("The stream has no body", { details: { source: "client" } });
      this.reader = response.body.getReader();
    });
    this.opened.catch(() => undefined); // reported by next()
  }

  public [Symbol.asyncIterator](): AsyncIterableIterator<Item> {
    return this;
  }

  public async next(): Promise<IteratorResult<Item>> {
    if (this.finished) return { done: true, value: undefined };
    try {
      await this.opened;
      for (;;) {
        const newline = this.buffer.indexOf("\n");
        if (newline >= 0) {
          const line = this.buffer.slice(0, newline).trim();
          this.buffer = this.buffer.slice(newline + 1);
          if (line === "") continue;
          const result = this.envelope(line);
          if (result !== undefined) return result;
          continue;
        }
        const chunk = await this.reader!.read();
        if (chunk.done) {
          throw new UnavailableError("The stream ended without an end or error line", { retryable: true });
        }
        this.buffer += this.decoder.decode(chunk.value, { stream: true });
      }
    } catch (error) {
      this.finish();
      throw this.control.error(error);
    }
  }

  private envelope(line: string): IteratorResult<Item> | undefined {
    let parsed: { item?: unknown; end?: { trailers?: Metadata }; error?: unknown; trailers?: Metadata };
    try {
      parsed = JSON.parse(line) as typeof parsed;
    } catch {
      throw new ProtocolError("A stream line is not a JSON envelope", { details: { source: "client" } });
    }
    if ("item" in parsed) {
      checkReceived(this.options.itemSchema, parsed.item, "output_item");
      return { done: false, value: parsed.item as Item };
    }
    if (parsed.end !== undefined) {
      this.trailers = parsed.end.trailers ?? {};
      this.finish();
      return { done: true, value: undefined };
    }
    if (parsed.error !== undefined) {
      this.trailers = parsed.trailers ?? {};
      throw errorOf(parsed, 200);
    }
    return undefined; // unknown envelope kinds are ignored, like unknown fields
  }

  private finish(): void {
    this.finished = true;
    this.control.done();
  }

  public async cancel(_reason = "client_closed"): Promise<void> {
    if (this.finished) return;
    this.finish();
    // Closing the request is the cancellation: the Router sends call.cancel.
    this.control.abort(new CallCancelledError("Call was cancelled"));
    await this.reader?.cancel().catch(() => undefined);
  }

  public async return(): Promise<IteratorResult<Item>> {
    await this.cancel("iterator_closed");
    return { done: true, value: undefined };
  }

  public async [Symbol.asyncDispose](): Promise<void> {
    await this.cancel("iterator_closed");
  }
}

/** Sub-client for the Router's built-in `meshcall.router.v1.Registry` service (`mesh.registry`). */
export class RegistryClient {
  public constructor(private readonly rpc: MeshCallRpc) {}

  public async list(options?: CallOptions): Promise<RegistryService[]> {
    const result = await this.rpc.unary<Record<string, never>, { services: RegistryService[] }>(
      REGISTRY_SERVICE, "list", {}, { idempotent: true, ...options },
    );
    return result.services ?? [];
  }

  public describe(service: string, options?: CallOptions): Promise<RegistryService> {
    return this.rpc.unary(
      REGISTRY_SERVICE, "describe", { service: normalizeScopeService(service) }, { idempotent: true, ...options },
    );
  }

  public describeInstance(instanceId: string, options?: CallOptions): Promise<RegistryInstanceDetail> {
    return this.rpc.unary(
      REGISTRY_SERVICE, "describe_instance", { instance_id: instanceId }, { idempotent: true, ...options },
    );
  }
}

/** Sub-client for the Router's built-in `meshcall.router.v1.AuthService` (`mesh.auth`). */
export class AuthClient {
  public constructor(private readonly rpc: MeshCallRpc) {}

  public whoami(options?: CallOptions): Promise<RouterIdentity> {
    return this.rpc.unary(ROUTER_AUTH_SERVICE, "whoami", {}, { idempotent: true, ...options });
  }

  /**
   * Issue a scoped Bearer token. `ttlSeconds` may reach the Router's maximum
   * (`--token-max-ttl`, 30 days by default); expiry bounds new connections
   * only, so one made before it stays up until it closes or is revoked.
   */
  public issueToken(
    scopes: ReadonlyArray<RouterScope>,
    ttlSeconds = 900,
    options?: CallOptions & { readonly principal?: string },
  ): Promise<IssuedToken> {
    if (scopes.length === 0) throw new RangeError("issueToken needs at least one scope");
    if (!Number.isSafeInteger(ttlSeconds) || ttlSeconds <= 0) throw new RangeError("ttlSeconds must be a positive integer");
    const { principal, ...callOptions } = options ?? {};
    return this.rpc.unary(ROUTER_AUTH_SERVICE, "issue_token", {
      scopes: scopes.map((scope) => ({ ...scope, service: normalizeScopeService(scope.service) })),
      ttl_seconds: ttlSeconds,
      ...(principal !== undefined ? { principal } : {}),
    }, callOptions);
  }

  public async revokeToken(tokenId: string, options?: CallOptions): Promise<boolean> {
    if (tokenId === "") throw new RangeError("tokenId must not be empty");
    const result = await this.rpc.unary<{ token_id: string }, { revoked: boolean }>(
      ROUTER_AUTH_SERVICE, "revoke_token", { token_id: tokenId }, { idempotent: true, ...options },
    );
    return result.revoked;
  }

  /**
   * Move a token you issued to expire `ttlSeconds` from now. The secret,
   * scopes and instance ids stay, so its holder reconnects nothing. An
   * expired, revoked or unknown token rejects with `InvalidArgumentError`
   * (`reason: "token_expired"`): issue a new one.
   */
  public renewToken(tokenId: string, ttlSeconds: number, options?: CallOptions): Promise<RenewedToken> {
    if (tokenId === "") throw new RangeError("tokenId must not be empty");
    if (!Number.isSafeInteger(ttlSeconds) || ttlSeconds <= 0) throw new RangeError("ttlSeconds must be a positive integer");
    return this.rpc.unary(ROUTER_AUTH_SERVICE, "renew_token", { token_id: tokenId, ttl_seconds: ttlSeconds }, options);
  }

  /** Your outstanding tokens (never their secrets), expired ones still holding connections included. */
  public async listTokens(options?: CallOptions): Promise<TokenInfo[]> {
    const result = await this.rpc.unary<Record<string, never>, { tokens: TokenInfo[] }>(
      ROUTER_AUTH_SERVICE, "list_tokens", {}, { idempotent: true, ...options },
    );
    return result.tokens ?? [];
  }
}

function splitServicesAndOptions(
  args: ReadonlyArray<object | WebServeOptions>,
): { services: ReadonlyArray<object>; options: WebServeOptions } {
  if (args.length === 0) {
    throw new RangeError("At least one @service instance is required");
  }
  const last = args[args.length - 1]!;
  if (
    args.length > 1 &&
    typeof last === "object" &&
    last !== null &&
    !isService(last) &&
    Object.getPrototypeOf(last) === Object.prototype
  ) {
    return {
      services: args.slice(0, -1),
      options: last as WebServeOptions,
    };
  }
  return { services: args as ReadonlyArray<object>, options: {} };
}

/**
 * Browser-safe `Mesh` participant. The Router URL picks the transport:
 * `wss://` / `ws://` is a WebSocket (every call shape, duplex included, plus
 * serving `@service` instances with `mesh.mount(...)` and
 * `mesh.startServing()`; the credentials travel in `hello`), `https://` /
 * `http://` the HTTP v1 API over `fetch` (no duplex, no serving). Pass a
 * `Router` instance
 * (`new Mesh(new Router("wss://router.example"), { tunnel })`) and share
 * `mesh` across generated clients (`new ChatClient(mesh)`), `mesh.registry`,
 * `mesh.auth` and `mesh.tunnels`.
 */
export class Mesh implements MeshCallRpc {
  public readonly router: Router;
  public readonly registry: RegistryClient;
  public readonly auth: AuthClient;
  /** The Router's `TunnelService`: open, revoke and list tunnels. */
  public readonly tunnels: TunnelsClient;
  private readonly transport: HttpTransport | WebSocketTransport;
  private readonly meshOptions: MeshWebOptions;
  private readonly authorization: string | undefined;
  private readonly authSource: CredentialSource | undefined;
  private readonly isTunnelMesh: boolean;
  private readonly tunnelPolicies = new Map<string, TunnelPolicy>();
  private readonly mountedServices: object[] = [];
  private mountOptions: WebServeOptions = {};
  private activeServer: WebRunningServer | undefined;
  private root: Mesh;

  public constructor(router: Router, options: MeshWebOptions = {}) {
    if (!(router instanceof Router)) {
      throw new TypeError(
        "Mesh requires a Router instance; pass new Router(url) instead of a raw URL or options object",
      );
    }
    checkWebOptions(options);
    if (options.token !== undefined && options.tunnel !== undefined) {
      throw new TypeError("Specify either token or tunnel on Mesh, not both");
    }
    const { token, tunnel } = options;
    if (typeof token === "string" && token.startsWith(TUNNEL_CREDENTIAL_PREFIX)) {
      throw new TypeError("This is a tunnel credential: pass it as new Mesh(router, { tunnel })");
    }
    const authSource = typeof tunnel === "function" ? kindedSource(tunnel, "tunnel")
      : typeof token === "function" ? kindedSource(token, "token") : undefined;
    const bearer = typeof tunnel === "string" ? checkTunnelCredential(tunnel) : typeof token === "string" ? token : undefined;
    if (options.e2eKey !== undefined || tunnel !== undefined) {
      if (options.e2eKey !== undefined && tunnel === undefined) {
        throw new TypeError("e2eKey seals the calls of a tunnel: pass tunnel too");
      }
      // Refused here, before any payload goes towards the Router unsealed; a
      // source's credentials are checked the same way before each connection.
      if (typeof tunnel === "string") checkE2EAgreement(tunnel, options.e2eKey);
    }
    if (options.e2eKey !== undefined) {
      if (router.isHttp) {
        throw new TypeError("An end-to-end tunnel needs a ws:// or wss:// Router; HTTP calls cannot be sealed");
      }
      checkE2EKey(options.e2eKey);
    }
    if (options.e2eIdentity !== undefined) {
      if (options.e2eKey === undefined) {
        throw new TypeError("e2eIdentity authenticates this client to the instance whose key you pinned: pass e2eKey too");
      }
      checkE2EIdentity(options.e2eIdentity);
    }
    this.router = router;
    this.meshOptions = options;
    this.authorization = bearer === undefined ? undefined : "Bearer " + bearer;
    this.authSource = authSource;
    this.isTunnelMesh = tunnel !== undefined;
    this.root = this;
    if (router.isHttp) {
      const { token: _token, tunnel: _tunnel, ...rest } = options;
      this.transport = new HttpTransport(router.url, {
        ...rest, ...(bearer === undefined ? {} : { token: bearer }), ...(authSource === undefined ? {} : { authSource }),
      });
    } else {
      const urls = router.urls.filter((url) => /^wss?:\/\//u.test(url));
      if (urls.length !== router.urls.length) {
        throw new TypeError("meshcall/web connects to ws://, wss://, http:// or https:// Routers only");
      }
      this.transport = new WebSocketTransport(urls, {
        ...(bearer === undefined ? {} : { authorization: "Bearer " + bearer }),
        ...(authSource === undefined ? {} : { authSource }),
        ...(options.retry === undefined ? {} : { retry: options.retry }),
        ...(options.deadlineGraceMs === undefined ? {} : { deadlineGraceMs: options.deadlineGraceMs }),
        ...(options.pingIntervalMs === undefined ? {} : { pingIntervalMs: options.pingIntervalMs }),
        ...(options.pingTimeoutMs === undefined ? {} : { pingTimeoutMs: options.pingTimeoutMs }),
        ...(options.handshakeTimeoutMs === undefined ? {} : { handshakeTimeoutMs: options.handshakeTimeoutMs }),
        ...(options.maxFrameSize === undefined ? {} : { maxFrameSize: options.maxFrameSize }),
        ...(options.WebSocket === undefined ? {} : { WebSocket: options.WebSocket }),
        ...(options.logger === undefined ? {} : { logger: options.logger }),
        ...(options.e2eKey === undefined ? {} : { e2eKey: options.e2eKey }),
        ...(options.e2eIdentity === undefined ? {} : { e2eIdentity: options.e2eIdentity }),
      });
    }
    this.registry = new RegistryClient(this);
    this.auth = new AuthClient(this);
    this.tunnels = new TunnelsClient(this);
  }

  public static async connect(router: Router, options: MeshWebOptions = {}): Promise<Mesh> {
    const mesh = new Mesh(router, options);
    await mesh.connect();
    return mesh;
  }

  public withOptions(options: CallOptions): this {
    const clone = Object.create(Mesh.prototype) as this;
    const transport = this.transport.withOptions(options);
    Object.assign(clone, {
      router: this.router,
      transport,
      meshOptions: this.meshOptions,
      authorization: this.authorization,
      authSource: this.authSource,
      isTunnelMesh: this.isTunnelMesh,
      tunnelPolicies: this.tunnelPolicies,
      mountedServices: this.mountedServices,
      mountOptions: this.mountOptions,
      root: this.root,
      registry: new RegistryClient(clone),
      auth: new AuthClient(clone),
      tunnels: new TunnelsClient(clone),
    });
    return clone;
  }

  public mount(...args: [...ReadonlyArray<object>] | [...ReadonlyArray<object>, WebMountOptions]): this {
    if (this.root !== this) {
      this.root.mount(...args);
      return this;
    }
    const { services, options } = splitServicesAndOptions(args);
    const { acceptTunnels, onTunnelClosed, requireE2E, requireE2EPeer, ...serveOptions } = options as WebMountOptions;
    if (onTunnelClosed !== undefined && (acceptTunnels === undefined || acceptTunnels === false)) {
      throw new TypeError("onTunnelClosed needs acceptTunnels");
    }
    if (requireE2E === true && (acceptTunnels === undefined || acceptTunnels === false)) {
      throw new TypeError("requireE2E needs acceptTunnels");
    }
    if (requireE2EPeer === true && (acceptTunnels === undefined || acceptTunnels === false)) {
      throw new TypeError("requireE2EPeer needs acceptTunnels");
    }
    this.mountedServices.push(...services);
    this.mountOptions = { ...this.mountOptions, ...serveOptions };
    if (acceptTunnels !== undefined && acceptTunnels !== false) {
      const policy: TunnelPolicy = {
        accept: acceptTunnels,
        ...(onTunnelClosed === undefined ? {} : { onClosed: onTunnelClosed }),
        ...(requireE2E === true ? { requireE2E: true } : {}),
        ...(requireE2EPeer === true ? { requireE2EPeer: true } : {}),
      };
      for (const svc of services) this.tunnelPolicies.set(bindService(svc).definition.name, policy);
    }
    return this;
  }

  public async startServing(options: WebServeOptions = {}): Promise<WebRunningServer> {
    if (this.root !== this) {
      return this.root.startServing(options);
    }
    if (this.router.isHttp) {
      throw new TypeError(
        "Cannot serve services on an HTTP(S) Router; server registration requires WebSocket (ws:// or wss://)",
      );
    }
    if (this.isTunnelMesh) {
      throw new TypeError("A tunnel Mesh cannot serve services; use a token or anonymous Mesh");
    }
    if (this.mountedServices.length === 0) {
      throw new RangeError("No services mounted on Mesh; call mesh.mount(...) before serving");
    }
    if (this.activeServer !== undefined) {
      throw new Error("Mesh is already serving");
    }
    const merged: WebServeOptions = { ...this.mountOptions, ...options };
    const endpoints = this.router.urls;
    const server = new WebMeshCallServer({
      services: [...this.mountedServices],
      endpoints,
      ...(this.authorization === undefined ? {} : { authorization: this.authorization }),
      ...(this.authSource === undefined ? {} : { authSource: this.authSource }),
      ...(merged.instanceId === undefined ? {} : { instanceId: merged.instanceId }),
      ...(this.meshOptions.maxFrameSize === undefined ? {} : { maxFrameSize: this.meshOptions.maxFrameSize }),
      ...(merged.handshakeTimeoutMs !== undefined
        ? { handshakeTimeoutMs: merged.handshakeTimeoutMs }
        : this.meshOptions.handshakeTimeoutMs !== undefined
          ? { handshakeTimeoutMs: this.meshOptions.handshakeTimeoutMs }
          : {}),
      ...(this.meshOptions.pingIntervalMs === undefined ? {} : { pingIntervalMs: this.meshOptions.pingIntervalMs }),
      ...(this.meshOptions.pingTimeoutMs === undefined ? {} : { pingTimeoutMs: this.meshOptions.pingTimeoutMs }),
      ...(this.meshOptions.reconnect === undefined ? {} : { reconnect: this.meshOptions.reconnect }),
      ...(this.meshOptions.WebSocket === undefined ? {} : { WebSocket: this.meshOptions.WebSocket }),
      ...(merged.maxInflight === undefined ? {} : { maxInflight: merged.maxInflight }),
      ...(merged.strict === undefined ? {} : { strictContracts: merged.strict }),
      ...(merged.accessLog === undefined ? {} : { accessLog: merged.accessLog }),
      ...(merged.logLevel === undefined ? {} : { logLevel: merged.logLevel }),
      ...(merged.logger !== undefined
        ? { logger: merged.logger }
        : this.meshOptions.logger !== undefined
          ? { logger: this.meshOptions.logger }
          : {}),
      ...(merged.interceptors === undefined ? {} : { interceptors: merged.interceptors }),
      tunnelPolicies: this.tunnelPolicies,
      ...(merged.e2ePrivateKey === undefined ? {} : { e2ePrivateKey: checkE2EPrivateKey(merged.e2ePrivateKey) }),
      ...(merged.authorizeE2EPeer === undefined ? {} : { authorizeE2EPeer: merged.authorizeE2EPeer }),
      ...(merged.e2ePairingPsk === undefined ? {} : { e2ePairingPsk: merged.e2ePairingPsk }),
    });
    await server.start();
    const running = new WebRunningServer(
      server,
      endpoints[0]!,
      server.instanceId,
      merged.drainTimeoutMs,
      () => {
        if (this.activeServer === running) {
          this.activeServer = undefined;
        }
      },
    );
    this.activeServer = running;
    return running;
  }

  public async connect(): Promise<this> {
    if (this.transport instanceof WebSocketTransport) await this.transport.connect();
    return this;
  }

  public async close(): Promise<void> {
    if (this.root === this && this.activeServer !== undefined) {
      await this.activeServer.close();
    }
    // fetch keeps no persistent connection.
    if (this.transport instanceof WebSocketTransport) await this.transport.close();
  }

  public async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }

  public unary<Request, Response>(service: string, method: string, request: Request, options?: CallOptions): Promise<Response> {
    return this.transport.unary(service, method, request, options);
  }

  public serverStream<Request, Item>(service: string, method: string, request: Request, options?: CallOptions): RpcStream<Item> {
    return this.transport.serverStream(service, method, request, options);
  }

  public clientStream<Request, Item, Response>(
    service: string, method: string, request: Request, items: AsyncIterable<Item>, options?: CallOptions,
  ): Promise<Response> {
    return this.transport.clientStream(service, method, request, items, options);
  }

  public duplex<Request, InputItem, OutputItem>(
    service: string, method: string, request: Request, options?: DuplexCallOptions,
  ): RpcDuplex<InputItem, OutputItem> {
    return this.transport.duplex(service, method, request, options);
  }
}
