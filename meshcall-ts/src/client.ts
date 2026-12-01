import { randomUUID } from "node:crypto";

import WebSocket, { type RawData } from "ws";

import type { JsonSchema } from "./contract.js";
import { closeSocket, createSocket, type WebSocketEndpoint } from "./endpoint.js";
import {
  CallCancelledError, closeError, DeadlineExceededError, handshakeError, MeshCallError, PermissionDeniedError, ProtocolError,
  UnauthenticatedError, UnavailableError,
} from "./errors.js";
import {
  checkE2EAgreement, checkE2EIdentity, E2EClient, ROUTER_SERVICE_PREFIX, SealedCall,
  type ClientHandshake, type E2EIdentity, type E2ESession,
} from "./e2e.js";
import { askCredentialSource, CredentialSourceError, isRouterRefusal, type CredentialSource } from "./credentials.js";
import { buildFailoverEndpoints, ENDPOINTS_SERVICE, filterDiscoveredEndpoints, isWebSocketUrl } from "./endpoints.js";
import { AsyncQueue, CreditWindow, INITIAL_STREAM_CREDIT } from "./flow.js";
import {
  clientDeadlineGraceMs,
  DEFAULT_PING_INTERVAL_MS,
  DEFAULT_PING_TIMEOUT_MS,
  DEFAULT_RETRY,
  Liveness,
  reconnectDelays,
  type ReconnectPolicy,
  retryDelayMs,
  type RetryPolicy,
  validateMetadata,
} from "./liveness.js";
import { ConsoleRpcLogger, type RpcLogger } from "./logging.js";
import { mergeCallOptions, type MeshCallRpc, type RpcDuplex, type RpcStream } from "./rpc.js";
import { DEFAULT_MAX_FRAME_SIZE, FrameWriter, isFrameTooLarge } from "./transport.js";
import { checkReceived } from "./validation.js";
import {
  type CallCancelFrame,
  type CallErrorFrame,
  type CallOpenFrame,
  type CallResultFrame,
  decodeFrame,
  type Frame,
  FrameDecodeError,
  type Metadata,
  type StreamEndFrame,
  type StreamItemFrame,
  type StreamWindowFrame,
  PROTOCOL_VERSION,
} from "./protocol.js";

import type { RouterCredentials } from "./router-auth.js";

export { INITIAL_STREAM_CREDIT } from "./flow.js";
export { mergeCallOptions } from "./rpc.js";

export interface CallOptions {
  /** Total budget for the call, including connecting. */
  timeoutMs?: number;
  /** Longest allowed gap between consecutive stream items. */
  idleTimeoutMs?: number;
  /** Request metadata delivered to the service handler. */
  metadata?: Metadata;
  /**
   * Lets the Router join or replay duplicate unary calls and lets the retry
   * policy re-send a non-idempotent method safely. 1–128 bytes.
   */
  idempotencyKey?: string;
  /** The method's own semantics; generated clients set this from the contract. */
  idempotent?: boolean;
  /** Address one service instance by id; required for targeted services. */
  instance?: string;
  /**
   * Contract schemas the result / each output item must satisfy; generated
   * clients set them so a server drifting from the client's contract fails
   * as `protocol_error` here instead of surfacing as a bad value.
   */
  responseSchema?: JsonSchema;
  itemSchema?: JsonSchema;
  signal?: AbortSignal;
}

/**
 * Options for a duplex call: it is never retried or deduplicated, so it
 * takes no idempotency key and no `idempotent` flag, and has no result.
 */
export type DuplexCallOptions = Omit<CallOptions, "idempotencyKey" | "idempotent" | "responseSchema">;

export interface MeshCallClientOptions {
  readonly auth?: RouterCredentials;
  /**
   * Asked for a bearer credential before every connection instead of `auth`
   * (docs/protocol.md → Credential sources); a refusal asks it again.
   */
  readonly authSource?: CredentialSource;
  readonly maxFrameSize?: number;
  readonly handshakeTimeoutMs?: number;
  /**
   * How long past `timeoutMs` to wait for the peer's own deadline error
   * before failing locally. Defaults to `max(1s, 10%)`.
   */
  readonly deadlineGraceMs?: number;
  /** Keepalive ping cadence; `null` disables pinging. */
  readonly pingIntervalMs?: number | null;
  readonly pingTimeoutMs?: number;
  /**
   * How a lost connection is re-established. In-flight calls fail with a
   * retryable `unavailable`; the next call reconnects lazily with backoff,
   * waiting at most its own `timeoutMs`.
   */
  readonly reconnect?: ReconnectPolicy;
  /** Wrap every outgoing call; the first interceptor is outermost. */
  readonly interceptors?: ReadonlyArray<ClientInterceptor>;
  /** Built-in retry for unary calls; `false` disables. */
  readonly retry?: RetryPolicy | false;
  /** Where the client reports background events that callers cannot see. */
  readonly logger?: RpcLogger;
  /**
   * Seal every call end to end towards the instance holding this pinned
   * public key (a tunnel connection; docs/protocol.md → End-to-end encryption).
   */
  readonly e2eKey?: string;
  /**
   * This client's own key: it then authenticates itself to the instance
   * (Noise IK, or IKpsk2 while pairing). Needs `e2eKey`.
   */
  readonly e2eIdentity?: E2EIdentity;
}

/**
 * What a client interceptor sees for one outgoing call. `options` may be
 * replaced to add metadata or adjust timeouts before the call is sent.
 * `trailers` is filled for unary and client-stream calls once `next`
 * resolves; streams expose trailers on the returned object.
 */
export interface ClientCallInfo {
  readonly service: string;
  readonly method: string;
  readonly stream: "unary" | "server_stream" | "client_stream" | "duplex";
  options: CallOptions;
  trailers: Readonly<Metadata>;
}

/**
 * Runs the rest of the client chain and resolves with what the call returns:
 * the response for unary and client-stream calls, or the `MeshCallServerStream`
 * (`MeshCallDuplexCall`) for server streams (duplex calls). It may be called
 * more than once to retry.
 */
export type ClientCallNext = (info: ClientCallInfo) => Promise<unknown>;

export type ClientInterceptor = (info: ClientCallInfo, next: ClientCallNext) => Promise<unknown>;

interface InputState {
  readonly credit: CreditWindow;
  sequence: number;
  closed: boolean;
}

interface PendingCall {
  resolve: (value: unknown) => void;
  reject: (error: unknown) => void;
  timer?: ReturnType<typeof setTimeout>;
  signal?: AbortSignal;
  abortListener?: () => void;
  input?: InputState;
  closed: boolean;
}

/** A server-to-client stream with explicit cancellation. */
export class MeshCallServerStream<Item>
  implements RpcStream<Item>
{
  private state: ServerStreamState<Item> | undefined;

  public constructor(private readonly open: Promise<ServerStreamState<Item>>) {
    open.then((state) => { this.state = state; }, () => undefined);
  }

  /** @internal */
  public get opened(): Promise<ServerStreamState<Item>> {
    return this.open;
  }

  public [Symbol.asyncIterator](): AsyncIterableIterator<Item> {
    return this;
  }

  public async next(): Promise<IteratorResult<Item>> {
    return (await this.open).next();
  }

  /** Server trailers; populated once the stream has terminated. */
  public get trailers(): Readonly<Metadata> {
    return this.state?.trailers ?? {};
  }

  public async cancel(reason = "client_closed"): Promise<void> {
    await (await this.open).cancel(reason);
  }

  public async return(): Promise<IteratorResult<Item>> {
    await this.cancel("iterator_closed");
    return { done: true, value: undefined };
  }

  public async [Symbol.asyncDispose](): Promise<void> {
    await this.cancel("iterator_closed");
  }
}

/**
 * A duplex call: `send` input items while iterating output items. The output
 * ends when the call ends successfully; a failure is thrown from the
 * iteration. Read output concurrently with sending: a caller that only sends
 * stalls once the server's output credit runs out.
 */
export class MeshCallDuplexCall<Input, Output> extends MeshCallServerStream<Output> implements RpcDuplex<Input, Output> {
  public async send(item: Input): Promise<void> {
    await (await this.opened).sendInput(item);
  }

  /** Half-close the input; the server's iteration of it then ends. */
  public async closeSend(): Promise<void> {
    await (await this.opened).closeInput();
  }
}

export class MeshCallClient implements MeshCallRpc {
  private root: MeshCallClient;
  private ownsRoot = true;
  private defaultCallOptions: CallOptions = {};
  private socket: WebSocket | undefined;
  private connectingSocket: WebSocket | undefined;
  private writer: FrameWriter | undefined;
  private liveness: Liveness | undefined;
  private connectPromise: Promise<void> | undefined;
  private everConnected = false;
  // The Router's 4401 answer (revoked or expired credentials): later calls
  // fail with it, reason included, instead of reconnecting.
  private refused: UnauthenticatedError | undefined;
  private closed = false;
  private readonly calls = new Map<string, PendingCall>();
  private readonly streams = new Map<string, ServerStreamState<unknown>>();
  /** Trailers of settled non-stream calls, consumed once by the call entry point. */
  private readonly trailers = new Map<string, Readonly<Metadata>>();
  /** The end-to-end session of the current connection (`e2eKey` set). */
  private e2e: E2ESession | undefined;
  private readonly sealedCalls = new Map<string, SealedCall>();
  /** Handshakes every connection (`e2eKey` set) and remembers a confirmed pairing. */
  private readonly e2eClient: E2EClient | undefined;
  // Sealing and opening are async: frames go through these in order.
  private outbound: Promise<void> = Promise.resolve();
  private inbound: Promise<void> = Promise.resolve();

  private readonly endpoints: ReadonlyArray<WebSocketEndpoint>;
  /** Index of the endpoint in use (or to try first); advances on failure. */
  private cursor = 0;
  private activeEndpoint: WebSocketEndpoint | undefined;
  private discoveredOther: string[] = [];
  private endpointsTimer: ReturnType<typeof setTimeout> | undefined;
  private readonly internalCalls = new Map<string, {
    resolve: (frame: Frame) => void;
    reject: (error: unknown) => void;
  }>();

  /**
   * `url` may be a list of endpoints: they are tried in order starting from
   * the last one that worked, so several independent Routers give failover
   * without any Router-side coordination.
   */
  public constructor(
    url: WebSocketEndpoint | ReadonlyArray<WebSocketEndpoint>,
    private readonly peerId: string = randomUUID().replaceAll("-", ""),
    private readonly options: MeshCallClientOptions = {},
  ) {
    this.root = this;
    this.endpoints = Array.isArray(url) ? [...(url as ReadonlyArray<WebSocketEndpoint>)] : [url as WebSocketEndpoint];
    if (options.authSource === undefined) checkE2EAgreement(options.auth?.token, options.e2eKey);
    if (options.e2eIdentity !== undefined) {
      if (options.e2eKey === undefined) {
        throw new TypeError("e2eIdentity authenticates this client to the instance whose key you pinned: pass e2eKey too");
      }
      checkE2EIdentity(options.e2eIdentity);
    }
    if (options.e2eKey !== undefined) {
      this.e2eClient = new E2EClient(options.e2eKey, options.auth?.token ?? "", options.e2eIdentity);
    }
    if (this.endpoints.length === 0) throw new RangeError("At least one endpoint is required");
    for (const value of [options.maxFrameSize, options.handshakeTimeoutMs, options.pingTimeoutMs]) {
      if (value !== undefined && (!Number.isSafeInteger(value) || value <= 0)) {
        throw new RangeError("Limits must be positive integers");
      }
    }
    for (const value of [options.deadlineGraceMs, options.pingIntervalMs]) {
      if (value !== undefined && value !== null && (!Number.isFinite(value) || value < 0)) {
        throw new RangeError("Durations must be non-negative");
      }
    }
    reconnectDelays(options.reconnect ?? {}).next(); // validate eagerly
  }

  /**
   * Return a shallow view sharing this client's connection with overridden per-call options.
   */
  public withOptions(options: CallOptions): this {
    const clone = Object.create(MeshCallClient.prototype) as this;
    clone.root = this.root;
    clone.ownsRoot = false;
    clone.defaultCallOptions = mergeCallOptions(this.defaultCallOptions, options);
    Object.assign(clone, {
      endpoints: this.root.endpoints,
      peerId: this.root.peerId,
      options: this.root.options,
    });
    return clone;
  }

  /**
   * Connect if not connected. After a loss this retries with backoff per the
   * reconnect policy; concurrent callers share one attempt sequence.
   */
  public async connect(): Promise<void> {
    if (this.root !== this) {
      return this.root.connect();
    }
    if (this.socket?.readyState === WebSocket.OPEN) {
      return;
    }
    if (this.connectPromise !== undefined) {
      return this.connectPromise;
    }
    this.closed = false;
    this.connectPromise = this.openWithRetry();
    try {
      await this.connectPromise;
    } finally {
      this.connectPromise = undefined;
    }
  }

  /** The endpoint of the current (or most recently used) connection. */
  public get endpoint(): WebSocketEndpoint {
    if (this.root !== this) return this.root.endpoint;
    return this.activeEndpoint ?? (this.endpoints[this.cursor % this.endpoints.length] as WebSocketEndpoint);
  }

  private async openWithRetry(): Promise<void> {
    // A socket that is closing may be about to say the credentials are gone.
    if (this.socket?.readyState === WebSocket.CLOSING) await this.writer?.gone;
    if (this.refused !== undefined) throw this.refused;
    const policy = this.options.reconnect ?? {};
    const retry = (policy.enabled ?? true) && this.everConnected;
    const delays = retry ? reconnectDelays(policy) : undefined;
    let askedAgain = false;
    for (;;) {
      try {
        await this.openAnyEndpoint();
        this.everConnected = true;
        return;
      } catch (error) {
        // A source may have a new credential: ask it once more, at once.
        if (this.options.authSource !== undefined && !askedAgain && isRouterRefusal(error)) {
          askedAgain = true;
          continue;
        }
        // Refused credentials fail the same way again: report them at once.
        if (error instanceof UnauthenticatedError || error instanceof PermissionDeniedError) throw error;
        if (error instanceof CredentialSourceError) throw error;
        const next = delays?.next();
        if (next === undefined || next.done === true || this.closed) {
          throw error instanceof MeshCallError ? error
            : new UnavailableError("Could not connect: " + String(error), { retryable: true });
        }
        await new Promise((resolve) => setTimeout(resolve, next.value));
      }
    }
  }

  /** `connect()` bounded by the caller's local budget. */
  private async connectWithin(options: CallOptions, startedAt: number): Promise<void> {
    const budget = this.localBudgetMs(options, startedAt);
    if (budget === undefined) {
      await this.connect();
      return;
    }
    let timer: ReturnType<typeof setTimeout> | undefined;
    const expired = new Promise<never>((_, reject) => {
      timer = setTimeout(() => reject(localDeadlineError()), budget);
    });
    try {
      await Promise.race([this.connect(), expired]);
    } finally {
      clearTimeout(timer);
    }
  }

  public async unary<Request, Response>(
    service: string,
    method: string,
    request: Request,
    options: CallOptions = {},
  ): Promise<Response> {
    const merged = mergeCallOptions(this.defaultCallOptions, options);
    if (this.root !== this) {
      return this.root.unary(service, method, request, merged);
    }
    this.validateOptions(merged);
    const info: ClientCallInfo = { service, method, stream: "unary", options: merged, trailers: {} };
    return this.runChain(info, async (info) => {
      try {
        return await this.unaryAttempt<Response>(info, request);
      } catch (error) {
        if (!(error instanceof UnauthenticatedError) || error.reason !== "e2e_session_unknown") throw error;
        // The instance lost the session (it reconnected): the call never ran.
        // The stale socket was already dropped when the error arrived; retry once.
        return this.unaryAttempt<Response>(info, request);
      }
    }) as Promise<Response>;
  }

  private async unaryAttempt<Response>(info: ClientCallInfo, request: unknown): Promise<Response> {
    this.ensureNotAborted(info.options);
    const startedAt = performance.now();
    await this.connectWithin(info.options, startedAt);
    this.ensureNotAborted(info.options);

    const callId = newCallId();
    const { result } = this.registerCall<Response>(callId, info.options, startedAt);
    try {
      await this.send(this.openFrame(callId, info.service, info.method, request, info.options));
    } catch (error) {
      this.rejectPending(callId, error);
    }
    try {
      const payload = await result;
      checkReceived(info.options.responseSchema, payload, "response");
      return payload;
    } finally {
      info.trailers = this.trailerOf(callId);
    }
  }

  /** Drop the connection (its end-to-end session is stale); the next call reconnects. */
  private resetConnection(stale?: WebSocket): void {
    const socket = this.socket;
    if (socket === undefined || (stale !== undefined && socket !== stale)) return;
    this.detach(socket, new UnavailableError("End-to-end session reset", { retryable: true }));
    socket.close(1000, "e2e session reset");
  }

  private detach(socket: WebSocket, error: unknown): void {
    if (this.socket !== socket) return;
    if (this.endpointsTimer !== undefined) {
      clearTimeout(this.endpointsTimer);
      this.endpointsTimer = undefined;
    }
    this.socket = undefined;
    this.writer?.close(error instanceof Error ? error : undefined);
    this.writer = undefined;
    this.liveness?.stop();
    this.liveness = undefined;
    this.e2e = undefined;
    this.rejectAll(error);
    for (const pending of this.internalCalls.values()) pending.reject(error);
    this.internalCalls.clear();
    this.sealedCalls.clear();
  }

  /**
   * Sends an async iterable to the server and resolves with its final result.
   * The server grants input credit with stream.window frames.
   */
  public async clientStream<Request, Item, Response>(
    service: string,
    method: string,
    request: Request,
    items: AsyncIterable<Item>,
    options: CallOptions = {},
  ): Promise<Response> {
    const merged = mergeCallOptions(this.defaultCallOptions, options);
    if (this.root !== this) {
      return this.root.clientStream(service, method, request, items, merged);
    }
    this.validateOptions(merged);
    const info: ClientCallInfo = { service, method, stream: "client_stream", options: merged, trailers: {} };
    return this.runChain(info, async (info) => {
      this.ensureNotAborted(info.options);
      const startedAt = performance.now();
      await this.connectWithin(info.options, startedAt);
      this.ensureNotAborted(info.options);

      const callId = newCallId();
      const input: InputState = {
        credit: new CreditWindow(),
        sequence: 0,
        closed: false,
      };
      const { pending, result } = this.registerCall<Response>(
        callId,
        info.options,
        startedAt,
        input,
      );
      try {
        await this.send(this.openFrame(callId, info.service, info.method, request, info.options));
      } catch (error) {
        this.rejectPending(callId, error);
        return result;
      }

      const stop = new AbortController();
      let pumpSettled = false;
      const pump = this.pumpInput(callId, pending, items, stop.signal).finally(
        () => {
          pumpSettled = true;
        },
      );
      // The server normally sends call.result after stream.end. If it fails
      // early, stop the producer without making its late rejection unhandled.
      pump.catch(() => undefined);
      try {
        const payload = await result;
        checkReceived(info.options.responseSchema, payload, "response");
        return payload;
      } finally {
        info.trailers = this.trailerOf(callId);
        if (!pumpSettled) {
          stop.abort();
        }
      }
    }) as Promise<Response>;
  }

  /** Returns a lazy async iterator for server-produced items. */
  public serverStream<Request, Item>(
    service: string,
    method: string,
    request: Request,
    options: CallOptions = {},
  ): MeshCallServerStream<Item> {
    const merged = mergeCallOptions(this.defaultCallOptions, options);
    if (this.root !== this) {
      return this.root.serverStream(service, method, request, merged);
    }
    this.validateOptions(merged);
    const info: ClientCallInfo = { service, method, stream: "server_stream", options: merged, trailers: {} };
    const innermost = async (info: ClientCallInfo): Promise<MeshCallServerStream<Item>> =>
      new MeshCallServerStream<Item>(
        this.openServerStream(info.service, info.method, request, info.options),
      );
    if (this.options.interceptors === undefined || this.options.interceptors.length === 0) {
      return new MeshCallServerStream(this.openServerStream(service, method, request, merged));
    }
    return new MeshCallServerStream(this.runChain(info, innermost).then((stream) => {
      if (!(stream instanceof MeshCallServerStream)) {
        throw new TypeError("Client interceptors must return the stream produced by next");
      }
      return (stream as MeshCallServerStream<Item>).opened;
    }));
  }

  /**
   * Opens a duplex call (docs/protocol.md → Duplex calls). Never retried; an
   * idempotency key is refused by the server.
   */
  public duplex<Request, Input, Output>(
    service: string,
    method: string,
    request: Request,
    options: DuplexCallOptions = {},
  ): MeshCallDuplexCall<Input, Output> {
    const { idempotencyKey: _k, idempotent: _i, responseSchema: _r, ...baseDuplex } = this.defaultCallOptions;
    const merged = mergeCallOptions(baseDuplex, options);
    if (this.root !== this) {
      return this.root.duplex(service, method, request, merged);
    }
    this.validateOptions(merged);
    const info: ClientCallInfo = { service, method, stream: "duplex", options: merged, trailers: {} };
    const innermost = async (info: ClientCallInfo): Promise<MeshCallDuplexCall<Input, Output>> =>
      new MeshCallDuplexCall<Input, Output>(
        this.openServerStream(info.service, info.method, request, info.options, true),
      );
    if (this.options.interceptors === undefined || this.options.interceptors.length === 0) {
      return new MeshCallDuplexCall(this.openServerStream(service, method, request, merged, true));
    }
    return new MeshCallDuplexCall(this.runChain(info, innermost).then((call) => {
      if (!(call instanceof MeshCallDuplexCall)) {
        throw new TypeError("Client interceptors must return the call produced by next");
      }
      return (call as MeshCallDuplexCall<Input, Output>).opened;
    }));
  }

  /**
   * Invoke the interceptor chain; the first interceptor is outermost. The
   * built-in retry policy wraps everything so user interceptors see each
   * attempt.
   */
  private runChain(info: ClientCallInfo, innermost: ClientCallNext): Promise<unknown> {
    let next = innermost;
    for (const interceptor of [...(this.options.interceptors ?? [])].reverse()) {
      const inner = next;
      next = (info) => interceptor(info, inner);
    }
    if (this.options.retry !== false && info.stream === "unary") {
      const policy = { ...DEFAULT_RETRY, ...(this.options.retry ?? {}) };
      if (policy.enabled) {
        const inner = next;
        next = (info) => retryCall(policy, info, inner);
      }
    }
    return next(info);
  }

  private trailerOf(callId: string): Readonly<Metadata> {
    const trailers = this.trailers.get(callId) ?? {};
    this.trailers.delete(callId);
    return trailers;
  }

  public async close(): Promise<void> {
    if (!this.ownsRoot) return;
    this.closed = true;
    if (this.endpointsTimer !== undefined) {
      clearTimeout(this.endpointsTimer);
      this.endpointsTimer = undefined;
    }
    const sockets = new Set([this.socket, this.connectingSocket]);
    this.socket = undefined;
    this.connectingSocket = undefined;
    this.liveness?.stop();
    this.liveness = undefined;
    this.writer?.close();
    this.writer = undefined;
    const closedErr = new UnavailableError("Client is closed");
    this.rejectAll(closedErr);
    for (const pending of this.internalCalls.values()) pending.reject(closedErr);
    this.internalCalls.clear();
    await Promise.all([...sockets].map((socket) => socket === undefined ? undefined : closeSocket(socket)));
  }

  private async callInternal(socket: WebSocket, writer: FrameWriter, service: string, method: string, payload: unknown): Promise<Frame> {
    const callId = newCallId();
    return new Promise<Frame>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.internalCalls.delete(callId);
        reject(new DeadlineExceededError("Endpoints request timed out"));
      }, 5_000);
      timer.unref?.();
      this.internalCalls.set(callId, {
        resolve: (frame) => { clearTimeout(timer); resolve(frame); },
        reject: (err) => { clearTimeout(timer); reject(err); },
      });
      void writer.send({ kind: "call.open", call_id: callId, service, method, payload, timeout_ms: 5_000 }).catch((err) => {
        clearTimeout(timer);
        this.internalCalls.delete(callId);
        reject(err);
      });
      void socket;
    });
  }

  private async refreshEndpoints(socket: WebSocket, activeUrl: string): Promise<void> {
    if (this.socket !== socket || this.writer === undefined) return;
    let nextMs = 60_000;
    try {
      const frame = await this.callInternal(socket, this.writer, ENDPOINTS_SERVICE, "list", {});
      if (this.socket !== socket) return;
      if (frame.kind === "call.error") {
        if (frame.error.code === "method_not_found") return;
        nextMs = 5_000;
      } else if (frame.kind === "call.result") {
        const filtered = filterDiscoveredEndpoints(activeUrl, frame.payload);
        if (filtered !== undefined) {
          this.discoveredOther = filtered.others;
          nextMs = filtered.refreshAfterMs;
        }
      }
    } catch {
      return;
    }
    if (this.socket !== socket || this.closed) return;
    this.endpointsTimer = setTimeout(() => {
      this.endpointsTimer = undefined;
      void this.refreshEndpoints(socket, activeUrl);
    }, nextMs);
    this.endpointsTimer.unref?.();
  }

  public async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }

  private async openServerStream<Item>(
    service: string,
    method: string,
    request: unknown,
    options: CallOptions,
    duplex = false,
  ): Promise<ServerStreamState<Item>> {
    this.ensureNotAborted(options);
    const startedAt = performance.now();
    await this.connectWithin(options, startedAt);
    this.ensureNotAborted(options);

    const callId = newCallId();
    const stream = new ServerStreamState<Item>(
      callId,
      (frame) => this.send(frame),
      () => {
        this.streams.delete(callId);
        this.sealedCalls.delete(callId);
      },
      options.itemSchema,
      duplex,
    );
    this.streams.set(callId, stream as ServerStreamState<unknown>);
    try {
      await this.send(this.openFrame(callId, service, method, request, options));
      stream.grant(INITIAL_STREAM_CREDIT);
      await this.send({
        kind: "stream.window",
        call_id: callId,
        direction: "server",
        credit: INITIAL_STREAM_CREDIT,
      });
      stream.arm(options, this.localBudgetMs(options, startedAt));
      return stream;
    } catch (error) {
      stream.fail(error);
      throw error;
    }
  }

  /** Milliseconds left in the client-side budget, which started before connecting. */
  private localBudgetMs(options: CallOptions, startedAt: number): number | undefined {
    if (options.timeoutMs === undefined) return undefined;
    const grace = this.options.deadlineGraceMs ?? clientDeadlineGraceMs(options.timeoutMs);
    return Math.max(0, options.timeoutMs + grace - (performance.now() - startedAt));
  }

  private registerCall<Response>(
    callId: string,
    options: CallOptions,
    startedAt: number,
    input?: InputState,
  ): { pending: PendingCall; result: Promise<Response> } {
    let resolveResult: (value: Response) => void = () => undefined;
    let rejectResult: (error: unknown) => void = () => undefined;
    const result = new Promise<Response>((resolve, reject) => {
      resolveResult = resolve;
      rejectResult = reject;
    });
    // The caller awaits `result` only after the call.open frame is written,
    // which waits for the socket. A deadline or abort in that window rejects
    // it with nobody holding it yet; Node would report an unhandled rejection
    // and hosts that exit on those would go down. The caller still receives
    // the same error from the same promise.
    result.catch(() => undefined);
    const pending: PendingCall = {
      resolve: (value) => resolveResult(value as Response),
      reject: rejectResult,
      closed: false,
      ...(input === undefined ? {} : { input }),
    };
    const budget = this.localBudgetMs(options, startedAt);
    if (budget !== undefined) {
      pending.timer = setTimeout(() => {
        this.cancelPending(callId, localDeadlineError(), "deadline_exceeded");
      }, budget);
    }
    if (options.signal !== undefined) {
      pending.signal = options.signal;
      pending.abortListener = () => {
        this.cancelPending(
          callId,
          new CallCancelledError("Call was cancelled"),
          "caller_cancelled",
        );
      };
      options.signal.addEventListener("abort", pending.abortListener, {
        once: true,
      });
    }
    this.calls.set(callId, pending);
    return { pending, result };
  }

  private async pumpInput(
    callId: string,
    pending: PendingCall,
    items: AsyncIterable<unknown>,
    stop: AbortSignal,
  ): Promise<void> {
    const input = pending.input;
    if (input === undefined) {
      throw new Error("Client stream is missing input state");
    }
    const iterator = items[Symbol.asyncIterator]();
    try {
      while (!stop.aborted && !pending.closed) {
        const next = await iterator.next();
        if (next.done === true || stop.aborted || pending.closed) {
          break;
        }
        await input.credit.acquire();
        if (stop.aborted || pending.closed) {
          break;
        }
        await this.send({
          kind: "stream.item",
          call_id: callId,
          direction: "client",
          sequence: input.sequence,
          payload: next.value,
        });
        input.sequence += 1;
      }
      if (!stop.aborted && !pending.closed && !input.closed) {
        input.closed = true;
        await this.send({
          kind: "stream.end",
          call_id: callId,
          direction: "client",
        });
      }
    } catch (error) {
      if (!pending.closed) {
        this.cancelPending(callId, error, "input_producer_failed");
      }
      throw error;
    } finally {
      await iterator.return?.();
    }
  }

  private openFrame(
    callId: string,
    service: string,
    method: string,
    request: unknown,
    options: CallOptions,
  ): CallOpenFrame {
    // Every frame of a call opened on an E2E connection is sealed under its session.
    // The Router answers its own services itself: those calls stay clear.
    if (this.e2e !== undefined && !service.startsWith(ROUTER_SERVICE_PREFIX)) {
      this.sealedCalls.set(callId, new SealedCall(this.e2e, service, method));
    }
    const frame: CallOpenFrame = {
      kind: "call.open",
      call_id: callId,
      service,
      method,
      // JSON.stringify drops undefined; the wire requires payload to exist.
      payload: request === undefined ? null : request,
    };
    if (options.timeoutMs !== undefined) frame.timeout_ms = Math.max(1, Math.round(options.timeoutMs));
    if (options.instance !== undefined) frame.instance_id = options.instance;
    if (options.idleTimeoutMs !== undefined) {
      frame.idle_timeout_ms = Math.max(1, Math.round(options.idleTimeoutMs));
    }
    const metadata = validateMetadata(options.metadata);
    if (metadata !== null) frame.metadata = metadata;
    if (options.idempotencyKey !== undefined) frame.idempotency_key = options.idempotencyKey;
    return frame;
  }

  /** One pass over candidate endpoints: discovered alternate edges first after a loss. */
  private async openAnyEndpoint(): Promise<void> {
    const candidates: WebSocketEndpoint[] = this.everConnected && this.discoveredOther.length > 0
      ? buildFailoverEndpoints(
        this.discoveredOther,
        this.endpoints,
        this.cursor,
        isWebSocketUrl(this.activeEndpoint) ? this.activeEndpoint : undefined,
      )
      : Array.from({ length: this.endpoints.length }, (_, offset) =>
        this.endpoints[(this.cursor + offset) % this.endpoints.length] as WebSocketEndpoint);
    let last: unknown;
    for (const endpoint of candidates) {
      try {
        await this.open(endpoint, await this.currentAuth());
        this.activeEndpoint = endpoint;
        const configuredIdx = this.endpoints.indexOf(endpoint);
        if (configuredIdx >= 0) this.cursor = configuredIdx;
        return;
      } catch (error) {
        last = error;
      }
    }
    throw last;
  }

  /** The credentials for the next connection: fixed, or fresh from the source. */
  private async currentAuth(): Promise<RouterCredentials | undefined> {
    const source = this.options.authSource;
    if (source === undefined) return this.options.auth;
    const e2eKey = this.options.e2eKey;
    const token = await askCredentialSource(source, (credential) => checkE2EAgreement(credential, e2eKey));
    this.e2eClient?.useCredential(token);
    return { token };
  }

  private async open(endpoint: WebSocketEndpoint, auth: RouterCredentials | undefined): Promise<void> {
    const maxSize = this.options.maxFrameSize ?? DEFAULT_MAX_FRAME_SIZE;
    const timeout = this.options.handshakeTimeoutMs ?? 10_000;
    const socket = createSocket(endpoint, maxSize, timeout, auth);
    const writer = new FrameWriter(socket, maxSize, "client");
    const liveness = new Liveness(socket, writer, {
      pingIntervalMs: this.options.pingIntervalMs === undefined
        ? DEFAULT_PING_INTERVAL_MS : this.options.pingIntervalMs,
      pingTimeoutMs: this.options.pingTimeoutMs ?? DEFAULT_PING_TIMEOUT_MS,
    });
    this.connectingSocket = socket;
    try {
      await new Promise<void>((resolve, reject) => {
        let ready = false;
        let handshaking = false;
        const withStage = (error: unknown): unknown => {
          if (
            !handshaking ||
            !(error instanceof MeshCallError) ||
            error.reason === "e2e_handshake_failed" ||
            error.reason === "pairing_unknown"
          ) {
            return error;
          }
          return MeshCallError.fromCode(error.code, error.message, {
            retryable: error.retryable,
            details: { ...(error.details ?? {}), stage: "e2e_handshake" },
          });
        };
        const fail = (error: unknown) => {
          clearTimeout(timer);
          reject(withStage(error));
          writer.close();
          socket.close();
        };
        const expire = () => fail(new DeadlineExceededError(handshaking ? "End-to-end handshake timed out" : "MeshCall handshake timed out"));
        let timer = setTimeout(expire, timeout);
        socket.once("open", () => {
          void writer.send({
            kind: "hello", protocol: PROTOCOL_VERSION, role: "client", peer_id: this.peerId,
          }).catch(fail);
        });
        const becomeReady = (session: E2ESession | undefined) => {
          ready = true;
          this.socket = socket;
          this.writer = writer;
          this.liveness = liveness;
          this.e2e = session;
          this.outbound = Promise.resolve();
          this.inbound = Promise.resolve();
          liveness.start();
          clearTimeout(timer);
          if (isWebSocketUrl(endpoint)) {
            void this.refreshEndpoints(socket, endpoint);
          }
          resolve();
        };
        // After hello.ack on an E2E tunnel: the instance must answer the
        // handshake towards the pinned key before any call is made.
        let handshake: ClientHandshake | undefined;
        socket.on("message", (data) => {
          if (ready) {
            this.handleMessage(data, socket);
            return;
          }
          try {
            const frame = decodeFrame(data);
            if (handshaking) {
              const current = handshake;
              if (current === undefined || !("call_id" in frame) || frame.call_id !== current.callId) return;
              current.receive(frame, newCallId()).then(async (session) => {
                if (session !== undefined) {
                  becomeReady(session);
                  return;
                }
                // A pairing's confirmation may wait for a person at the instance.
                clearTimeout(timer);
                timer = setTimeout(expire, current.timeoutMs);
                await writer.send(current.frame);
              }).catch(fail);
              return;
            }
            if (frame.kind !== "hello.ack" || frame.protocol !== PROTOCOL_VERSION) {
              throw new ProtocolError("Expected compatible hello.ack");
            }
            const e2e = this.e2eClient;
            if (e2e === undefined) {
              becomeReady(undefined);
              return;
            }
            handshaking = true;
            void e2e.start(newCallId()).then(async (started) => {
              handshake = started;
              await writer.send(started.frame);
            }).catch(fail);
          } catch (error) {
            fail(error);
          }
        });
        socket.on("unexpected-response", (request, response) => {
          // The Router refused the upgrade (401, 403, 429): say why.
          let body = "";
          response.setEncoding("utf8");
          response.on("data", (chunk: string) => { body += chunk; });
          response.on("end", () => {
            const status = response.statusCode ?? 0;
            fail(handshakeError(status, body) ?? new UnavailableError("Unexpected server response: " + String(status), { retryable: true }));
          });
          response.on("error", () => undefined);
          request.on("error", () => undefined);
        });
        socket.on("close", (code: number, reason: Buffer) => {
          clearTimeout(timer);
          liveness.stop();
          writer.close();
          const error = closeError(code, reason.toString()) ?? new UnavailableError("Connection was lost", { retryable: true });
          // With a source, the next connection asks it for a new credential instead.
          if (ready && error instanceof UnauthenticatedError && this.options.authSource === undefined) this.refused = error;
          if (this.socket === socket) {
            this.detach(socket, error);
            // Start the next connect from the following endpoint: the one
            // that just died is the least likely to come back first.
            if (this.endpoints.length > 1) this.cursor = (this.cursor + 1) % this.endpoints.length;
          }
          reject(error);
        });
        socket.on("error", (error) => {
          if (this.socket === socket) this.rejectAll(error);
          fail(error);
        });
      });
    } catch (error) {
      await closeSocket(socket);
      throw error;
    } finally {
      if (this.connectingSocket === socket) this.connectingSocket = undefined;
    }
  }

  private handleMessage(data: RawData, socket: WebSocket): void {
    let frame: Frame;
    try {
      frame = decodeFrame(data);
    } catch (error) {
      // A malformed frame that still names a call fails only that call.
      const callId = error instanceof FrameDecodeError ? error.callId : undefined;
      if (callId !== undefined && (this.calls.has(callId) || this.streams.has(callId))) {
        const failure = new ProtocolError(String((error as Error).message));
        this.rejectPending(callId, failure);
        this.streams.get(callId)?.fail(failure);
        return;
      }
      this.rejectAll(error);
      this.socket?.close(1002, "Invalid MeshCall frame");
      return;
    }
    if (this.liveness?.observe(frame) === true) {
      return;
    }
    if (this.e2e !== undefined && "call_id" in frame) {
      const callId = frame.call_id;
      this.inbound = this.inbound.then(async () => {
        const sealed = this.sealedCalls.get(callId);
        if (sealed === undefined) {
          this.route(frame);
          return;
        }
        let opened: Frame;
        try {
          opened = await sealed.open(frame);
        } catch (error) {
          // A frame the instance did not seal: not from the other end. The
          // session stays; only this call ends.
          const failure = new UnauthenticatedError("Sealed frame rejected: " + (error as Error).message, {
            details: { source: "client", reason: "e2e_frame_rejected" },
          });
          this.cancelPending(callId, failure, "e2e_frame_rejected");
          const stream = this.streams.get(callId);
          if (stream !== undefined) {
            stream.fail(failure);
            void this.send({ kind: "call.cancel", call_id: callId, reason: "e2e_frame_rejected" }).catch(() => undefined);
          }
          return;
        }
        this.route(opened);
        if (opened.kind === "call.error" && opened.error.details?.reason === "e2e_session_unknown") {
          // The instance lost the session: whatever the call shape, drop only
          // this stale socket before a retry or new call can reuse it.
          this.resetConnection(socket);
        }
      }).catch(() => undefined);
      return;
    }
    this.route(frame);
  }

  private route(frame: Frame): void {
    if ((frame.kind === "call.result" || frame.kind === "call.error") && this.internalCalls.has(frame.call_id)) {
      const pending = this.internalCalls.get(frame.call_id);
      this.internalCalls.delete(frame.call_id);
      pending?.resolve(frame);
      return;
    }
    if (frame.kind === "stream.window") {
      this.handleWindow(frame);
    } else if (frame.kind === "stream.item") {
      this.handleItem(frame);
    } else if (frame.kind === "stream.end") {
      this.handleEnd(frame);
    } else if (frame.kind === "call.result") {
      this.resolvePending(frame);
    } else if (frame.kind === "call.error") {
      this.rejectCall(frame);
    }
  }

  private handleWindow(frame: StreamWindowFrame): void {
    const pending = this.calls.get(frame.call_id);
    if (pending !== undefined) {
      if (frame.direction !== "client" || pending.input === undefined) {
        this.rejectPending(
          frame.call_id,
          new ProtocolError("Invalid input stream window"),
        );
        return;
      }
      try {
        pending.input.credit.grant(frame.credit);
      } catch (error) {
        this.rejectPending(frame.call_id, error);
      }
      return;
    }
    this.streams.get(frame.call_id)?.receiveWindow(frame);
  }

  private handleItem(frame: StreamItemFrame): void {
    const stream = this.streams.get(frame.call_id);
    if (stream !== undefined) {
      stream.receiveItem(frame);
      return;
    }
    if (this.calls.has(frame.call_id)) {
      this.rejectPending(
        frame.call_id,
        new ProtocolError("Unexpected output stream item"),
      );
    }
  }

  private handleEnd(frame: StreamEndFrame): void {
    const stream = this.streams.get(frame.call_id);
    if (stream !== undefined) {
      stream.receiveEnd(frame);
      return;
    }
    if (this.calls.has(frame.call_id)) {
      this.rejectPending(
        frame.call_id,
        new ProtocolError("Unexpected output stream end"),
      );
    }
  }

  private resolvePending(frame: CallResultFrame): void {
    const stream = this.streams.get(frame.call_id);
    if (stream !== undefined) {
      stream.receiveResult(frame.metadata ?? {});
      return;
    }
    const pending = this.takePending(
      frame.call_id,
      new CallCancelledError("Call is complete"),
    );
    if (pending !== undefined) {
      this.trailers.set(frame.call_id, frame.metadata ?? {});
      pending.resolve(frame.payload);
    }
  }

  private rejectCall(frame: CallErrorFrame): void {
    const error = MeshCallError.fromCode(frame.error.code, frame.error.message, {
      retryable: frame.error.retryable ?? false,
      details: frame.error.details ?? null,
    });
    const stream = this.streams.get(frame.call_id);
    if (stream !== undefined) {
      stream.fail(error, frame.metadata ?? {});
      return;
    }
    if (this.calls.has(frame.call_id)) this.trailers.set(frame.call_id, frame.metadata ?? {});
    this.rejectPending(frame.call_id, error);
  }

  private cancelPending(callId: string, error: unknown, reason: string): void {
    const pending = this.takePending(callId, error);
    if (pending === undefined) {
      return;
    }
    const frame: CallCancelFrame = {
      kind: "call.cancel",
      call_id: callId,
      reason,
    };
    void this.send(frame).catch(() => undefined);
    pending.reject(error);
  }

  private rejectPending(callId: string, error: unknown): void {
    const pending = this.takePending(callId, error);
    pending?.reject(error);
  }

  private rejectAll(error: unknown): void {
    for (const callId of [...this.calls.keys()]) {
      this.rejectPending(callId, error);
    }
    for (const stream of [...this.streams.values()]) {
      stream.fail(error);
    }
  }

  private takePending(callId: string, closeError: unknown): PendingCall | undefined {
    const pending = this.calls.get(callId);
    if (pending === undefined) {
      return undefined;
    }
    this.calls.delete(callId);
    this.sealedCalls.delete(callId);
    pending.closed = true;
    pending.input?.credit.close(closeError);
    if (pending.timer !== undefined) {
      clearTimeout(pending.timer);
    }
    if (pending.signal !== undefined && pending.abortListener !== undefined) {
      pending.signal.removeEventListener("abort", pending.abortListener);
    }
    return pending;
  }

  private validateOptions(options: CallOptions): void {
    for (const [name, value] of [["timeoutMs", options.timeoutMs], ["idleTimeoutMs", options.idleTimeoutMs]] as const) {
      if (value !== undefined && (!Number.isFinite(value) || value <= 0)) {
        throw new RangeError(name + " must be positive");
      }
    }
    validateMetadata(options.metadata);
    if (options.instance !== undefined && options.instance === "") throw new RangeError("instance must not be empty");
    if (options.idempotencyKey !== undefined) {
      const bytes = Buffer.byteLength(options.idempotencyKey);
      if (bytes < 1 || bytes > 128) throw new RangeError("idempotencyKey must be 1..128 bytes");
    }
  }

  private ensureNotAborted(options: CallOptions): void {
    if (options.signal?.aborted === true) {
      throw new CallCancelledError("Call was cancelled");
    }
  }

  private async send(frame: Frame): Promise<void> {
    const writer = this.writer;
    if (writer === undefined) {
      throw new UnavailableError("Client is not connected");
    }
    if (this.e2e === undefined) {
      await writer.send(frame);
      return;
    }
    // Taken now: a call settling meanwhile must not let its content out in clear.
    const sealed = "call_id" in frame ? this.sealedCalls.get(frame.call_id) : undefined;
    if (sealed === undefined && (frame.kind === "stream.item"
      || (frame.kind === "call.open" && !frame.service.startsWith(ROUTER_SERVICE_PREFIX)))) {
      throw new CallCancelledError("Call is closed");
    }
    const run = this.outbound.then(async () => writer.send(sealed === undefined ? frame : await sealed.seal(frame)));
    this.outbound = run.catch(() => undefined);
    await run;
  }
}

async function retryCall(policy: Required<RetryPolicy>, info: ClientCallInfo, next: ClientCallNext): Promise<unknown> {
  const options = info.options;
  const mayRetry = options.idempotent === true || options.idempotencyKey !== undefined;
  const deadline = options.timeoutMs === undefined ? undefined : performance.now() + options.timeoutMs;
  for (let attempt = 1; ; attempt += 1) {
    try {
      return await next(info);
    } catch (error) {
      const give = (e: MeshCallError): never => {
        if (attempt > 1) {
          throw MeshCallError.fromCode(e.code, e.message, { retryable: e.retryable, details: { ...(e.details ?? {}), attempts: attempt } });
        }
        throw e;
      };
      if (!(error instanceof MeshCallError) || !mayRetry || !error.retryable
        || !policy.retryCodes.includes(error.code) || attempt >= policy.maxAttempts) {
        if (error instanceof MeshCallError) give(error);
        throw error;
      }
      const delay = retryDelayMs(policy, attempt);
      if (deadline !== undefined) {
        const remaining = deadline - performance.now();
        if (remaining <= delay) give(error);
        info.options = { ...info.options, timeoutMs: remaining - delay };
      }
      await new Promise((resolve) => setTimeout(resolve, delay));
    }
  }
}

function localDeadlineError(reason?: "idle"): MeshCallError {
  return new MeshCallError(
    "deadline_exceeded",
    reason === "idle" ? "Output stream idle timeout" : "Call deadline exceeded",
    { details: reason === undefined ? { source: "client" } : { source: "client", reason } },
  );
}

class ServerStreamState<Item> {
  private readonly queue = new AsyncQueue<Item>();
  private allowance = 0;
  private expectedSequence = 0;
  private ended = false;
  private terminal = false;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private idleTimer: ReturnType<typeof setTimeout> | undefined;
  private idleTimeoutMs: number | undefined;
  private signal: AbortSignal | undefined;
  private abortListener: (() => void) | undefined;
  public trailers: Readonly<Metadata> = {};
  /** The input side of a duplex call; absent for a server stream. */
  private readonly input: { credit: CreditWindow; sequence: number; closed: boolean } | undefined;

  public constructor(
    private readonly callId: string,
    private readonly send: (frame: Frame) => Promise<void>,
    private readonly remove: () => void,
    private readonly itemSchema?: JsonSchema,
    duplex = false,
  ) {
    this.input = duplex ? { credit: new CreditWindow(), sequence: 0, closed: false } : undefined;
  }

  public receiveWindow(frame: StreamWindowFrame): void {
    if (this.input === undefined || frame.direction !== "client") {
      this.fail(new ProtocolError("Unexpected output stream window"));
      return;
    }
    try {
      this.input.credit.grant(frame.credit);
    } catch (error) {
      this.fail(error);
    }
  }

  public async sendInput(item: unknown): Promise<void> {
    const input = this.input;
    if (input === undefined) throw new ProtocolError("Call has no input stream");
    if (input.closed) throw new ProtocolError("Input stream is closed");
    await input.credit.acquire();
    if (this.terminal) throw new CallCancelledError("Call is closed");
    // Claim the sequence before awaiting so concurrent sends stay in order.
    const sequence = input.sequence;
    input.sequence += 1;
    try {
      await this.send({ kind: "stream.item", call_id: this.callId, direction: "client", sequence, payload: item });
    } catch (error) {
      if (isFrameTooLarge(error)) this.abort(error, "frame_too_large"); // the call is open at the peer
      throw error;
    }
  }

  public async closeInput(): Promise<void> {
    const input = this.input;
    if (input === undefined) throw new ProtocolError("Call has no input stream");
    if (input.closed || this.terminal) return;
    input.closed = true;
    await this.send({ kind: "stream.end", call_id: this.callId, direction: "client" });
  }

  public grant(credit: number): void {
    this.allowance += credit;
  }

  public arm(options: CallOptions, budgetMs: number | undefined): void {
    if (this.terminal) {
      return;
    }
    if (options.signal?.aborted === true) {
      this.abort(new CallCancelledError("Call was cancelled"), "caller_cancelled");
      return;
    }
    if (budgetMs !== undefined) {
      this.timer = setTimeout(() => {
        this.abort(localDeadlineError(), "deadline_exceeded");
      }, budgetMs);
    }
    this.idleTimeoutMs = options.idleTimeoutMs;
    this.armIdle();
    if (options.signal !== undefined) {
      this.signal = options.signal;
      this.abortListener = () => {
        this.abort(
          new CallCancelledError("Call was cancelled"),
          "caller_cancelled",
        );
      };
      options.signal.addEventListener("abort", this.abortListener, {
        once: true,
      });
    }
  }

  /** (Re)start the gap timer; measured between arrivals, not between reads. */
  private armIdle(): void {
    if (this.idleTimer !== undefined) {
      clearTimeout(this.idleTimer);
      this.idleTimer = undefined;
    }
    if (this.idleTimeoutMs === undefined || this.ended || this.terminal) return;
    this.idleTimer = setTimeout(() => {
      this.abort(localDeadlineError("idle"), "deadline_exceeded");
    }, this.idleTimeoutMs);
  }

  public async next(): Promise<IteratorResult<Item>> {
    const result = await this.queue.next();
    if (!result.done && !this.ended && !this.terminal) {
      this.allowance += 1;
      try {
        await this.send({
          kind: "stream.window",
          call_id: this.callId,
          direction: "server",
          credit: 1,
        });
      } catch (error) {
        this.abort(error, "window_send_failed");
        throw error;
      }
    }
    return result;
  }

  public receiveItem(frame: StreamItemFrame): void {
    if (this.terminal || frame.direction !== "server") {
      this.fail(new ProtocolError("Invalid output stream item"));
      return;
    }
    if (this.ended || this.allowance <= 0) {
      this.fail(
        new ProtocolError("Output stream exceeded granted credit"),
      );
      return;
    }
    if (frame.sequence !== this.expectedSequence) {
      this.fail(
        new MeshCallError(
          "protocol_error",
          `Expected server sequence ${this.expectedSequence}, got ${frame.sequence}`,
        ),
      );
      return;
    }
    this.allowance -= 1;
    this.expectedSequence += 1;
    this.armIdle();
    try {
      checkReceived(this.itemSchema, frame.payload, "output_item");
    } catch (error) {
      this.fail(error);
      return;
    }
    this.queue.push(frame.payload as Item);
  }

  public receiveEnd(frame: StreamEndFrame): void {
    if (this.terminal || frame.direction !== "server" || this.ended) {
      this.fail(new ProtocolError("Invalid output stream end"));
      return;
    }
    this.ended = true;
    this.armIdle();
    // The consumer sees the end once the terminal frame (with trailers) arrives.
  }

  public receiveResult(trailers: Readonly<Metadata>): void {
    if (this.terminal) {
      return;
    }
    if (!this.ended) {
      this.fail(
        new MeshCallError(
          "protocol_error",
          "Server result arrived before output stream end",
        ),
      );
      return;
    }
    this.terminal = true;
    this.trailers = trailers;
    this.cleanup();
    this.remove();
    this.queue.close();
  }

  public fail(error: unknown, trailers: Readonly<Metadata> = {}): void {
    if (this.terminal) {
      return;
    }
    this.terminal = true;
    this.trailers = trailers;
    this.cleanup();
    this.remove();
    this.queue.fail(error);
  }

  public async cancel(reason: string): Promise<void> {
    if (this.terminal) {
      return;
    }
    this.terminal = true;
    this.cleanup();
    this.remove();
    this.queue.close();
    await this.send({
      kind: "call.cancel",
      call_id: this.callId,
      reason,
    }).catch(() => undefined);
  }

  private abort(error: unknown, reason: string): void {
    if (this.terminal) {
      return;
    }
    this.terminal = true;
    this.cleanup();
    this.remove();
    this.queue.fail(error);
    void this.send({
      kind: "call.cancel",
      call_id: this.callId,
      reason,
    }).catch(() => undefined);
  }

  private cleanup(): void {
    this.input?.credit.close(new CallCancelledError("Call is closed"));
    for (const timer of [this.timer, this.idleTimer]) {
      if (timer !== undefined) clearTimeout(timer);
    }
    this.timer = undefined;
    this.idleTimer = undefined;
    if (this.signal !== undefined && this.abortListener !== undefined) {
      this.signal.removeEventListener("abort", this.abortListener);
      this.signal = undefined;
      this.abortListener = undefined;
    }
  }
}

function newCallId(): string {
  return randomUUID().replaceAll("-", "");
}
