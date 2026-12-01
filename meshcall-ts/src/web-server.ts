import { bindService, contractEntry } from "./contract-core.js";
import { askCredentialSource, type CredentialSource } from "./credentials.js";
import { contractWarnings, renderWarning } from "./diagnostics.js";
import { buildFailoverEndpoints, ENDPOINTS_SERVICE, filterDiscoveredEndpoints } from "./endpoints.js";
import {
  CallCancelledError, closeError, DeadlineExceededError, ProtocolError, ResourceExhaustedError,
  UnauthenticatedError, UnavailableError,
} from "./errors.js";
import { DEFAULT_MAX_FRAME_SIZE, isFrameTooLarge, randomId, type FrameSink } from "./frame-sink.js";
import {
  DEFAULT_PING_INTERVAL_MS, DEFAULT_PING_TIMEOUT_MS, DEFAULT_RECONNECT, Liveness, reconnectDelays,
  type ReconnectPolicy,
} from "./liveness.js";
import type { LogContext, LogLevel, RpcLogger } from "./log.js";
import {
  decodeFrame, encodeFrame, FrameDecodeError, PROTOCOL_VERSION, type Frame, type RegisteredService,
} from "./protocol.js";
import { ServerSession, type RuntimeMethod, type RuntimeServices } from "./server-session.js";
import type { ServerInterceptor } from "./service.js";
import {
  TUNNEL_CAPABILITY, TunnelHost, type E2EPairingPskHook, type E2EPeerHook, type TunnelClosedHook,
  type TunnelOfferHook, type TunnelPolicy,
} from "./tunnel.js";
import { methodValidators } from "./validation.js";

const WS_OPEN = 1;
const WS_CLOSING = 2;
const encoder = new TextEncoder();

class WebConsoleLogger implements RpcLogger {
  public constructor(private readonly context: LogContext = {}) {}

  public bind(context: LogContext): RpcLogger {
    return new WebConsoleLogger({ ...this.context, ...context });
  }

  public log(level: LogLevel, message: string, ...args: unknown[]): void {
    const prefix = level.toUpperCase() + " " + message;
    if (args.length > 0) {
      console.error(prefix, ...args, JSON.stringify(this.context));
    } else {
      console.error(prefix, JSON.stringify(this.context));
    }
  }

  public debug(message: string, ...args: unknown[]): void { this.log("debug", message, ...args); }
  public info(message: string, ...args: unknown[]): void { this.log("info", message, ...args); }
  public warning(message: string, ...args: unknown[]): void { this.log("warning", message, ...args); }
  public error(message: string, ...args: unknown[]): void { this.log("error", message, ...args); }
}

interface PendingFrame {
  kind: Frame["kind"];
  encoded: string;
  resolve: () => void;
  reject: (error: unknown) => void;
}

function isControl(frame: Frame): boolean {
  return frame.kind === "call.cancel" || frame.kind === "stream.window"
    || frame.kind === "ping" || frame.kind === "pong";
}

class WebFrameWriter implements FrameSink {
  private readonly controls: PendingFrame[] = [];
  private readonly calls = new Map<string, PendingFrame[]>();
  private readonly order: string[] = [];
  private draining = false;
  private closed: Error | undefined;
  private closeFailure: Error | undefined;
  private settleGone!: () => void;
  public readonly gone = new Promise<void>((resolve) => { this.settleGone = resolve; });

  public constructor(
    private readonly socket: WebSocket,
    private readonly maxFrameSize: number,
  ) {
    socket.addEventListener("close", (event) => {
      this.closeFailure = closeError(event.code, event.reason);
      this.settleGone();
    });
  }

  public async send(frame: Frame): Promise<void> {
    if (this.closed !== undefined) throw this.closed;
    if (this.socket.readyState !== WS_OPEN) throw await this.closing();
    if (frame.kind === "call.cancel" && this.cancelQueuedCall(frame.call_id)) {
      return;
    }
    const encoded = encodeFrame(frame);
    const size = encoder.encode(encoded).byteLength;
    if (size > this.maxFrameSize) {
      throw new ResourceExhaustedError(`Not sent: ${frame.kind} is ${size} bytes, limit ${this.maxFrameSize}`, {
        details: { source: "server", reason: "frame_too_large" },
      });
    }
    const completion = new Promise<void>((resolve, reject) => {
      const pending: PendingFrame = { kind: frame.kind, encoded, resolve, reject };
      if (!("call_id" in frame) || isControl(frame)) {
        this.controls.push(pending);
      } else {
        let queue = this.calls.get(frame.call_id);
        if (queue === undefined) {
          queue = [];
          this.calls.set(frame.call_id, queue);
          this.order.push(frame.call_id);
        }
        queue.push(pending);
      }
    });
    if (!this.draining) {
      this.draining = true;
      queueMicrotask(() => this.drain());
    }
    await completion;
  }

  private cancelQueuedCall(callId: string): boolean {
    const queue = this.calls.get(callId);
    if (queue === undefined) return false;
    const unopened = queue.some((pending) => pending.kind === "call.open");
    this.calls.delete(callId);
    const index = this.order.indexOf(callId);
    if (index >= 0) this.order.splice(index, 1);
    const error = new CallCancelledError("Call was cancelled before sending");
    for (const pending of queue) pending.reject(error);
    return unopened;
  }

  private async closing(): Promise<Error> {
    if (this.socket.readyState === WS_CLOSING) await this.gone;
    return this.closeFailure ?? this.closed ?? new UnavailableError("Connection is closed");
  }

  public close(error: Error = this.closeFailure ?? new UnavailableError("Connection is closed")): void {
    this.settleGone();
    if (this.closed !== undefined) return;
    this.closed = error;
    for (const pending of this.controls.splice(0)) pending.reject(error);
    for (const queue of this.calls.values()) {
      for (const pending of queue) pending.reject(error);
    }
    this.calls.clear();
    this.order.length = 0;
  }

  private next(): PendingFrame | undefined {
    const control = this.controls.shift();
    if (control !== undefined) return control;
    const callId = this.order.shift();
    if (callId === undefined) return undefined;
    const queue = this.calls.get(callId)!;
    const pending = queue.shift();
    if (queue.length === 0) this.calls.delete(callId);
    else this.order.push(callId);
    return pending;
  }

  private drain(): void {
    try {
      while (this.closed === undefined) {
        const pending = this.next();
        if (pending === undefined) break;
        if (this.socket.readyState !== WS_OPEN) {
          throw this.closeFailure ?? new UnavailableError("Connection is closed");
        }
        this.socket.send(pending.encoded);
        pending.resolve();
      }
    } catch (error) {
      const failure = error instanceof Error ? error : new UnavailableError("Connection is closed");
      this.close(failure);
      try { this.socket.close(); } catch { /* already closed */ }
    } finally {
      this.draining = false;
    }
  }
}

export interface WebServeOptions {
  readonly instanceId?: string;
  readonly maxInflight?: number;
  readonly strict?: boolean;
  readonly accessLog?: boolean;
  readonly logLevel?: LogLevel;
  readonly logger?: RpcLogger;
  readonly interceptors?: ReadonlyArray<ServerInterceptor>;
  readonly drainTimeoutMs?: number;
  readonly handshakeTimeoutMs?: number;
  readonly e2ePrivateKey?: string;
  readonly authorizeE2EPeer?: E2EPeerHook;
  readonly e2ePairingPsk?: E2EPairingPskHook;
}

export interface WebMountOptions extends WebServeOptions {
  readonly acceptTunnels?: boolean | TunnelOfferHook;
  readonly onTunnelClosed?: TunnelClosedHook;
  readonly requireE2E?: boolean;
  readonly requireE2EPeer?: boolean;
}

export interface WebServerOptions {
  readonly services: ReadonlyArray<object>;
  readonly endpoints: ReadonlyArray<string>;
  readonly authorization?: string;
  readonly authSource?: CredentialSource;
  readonly instanceId?: string;
  readonly maxFrameSize?: number;
  readonly handshakeTimeoutMs?: number;
  readonly pingIntervalMs?: number | null;
  readonly pingTimeoutMs?: number;
  readonly reconnect?: ReconnectPolicy;
  readonly interceptors?: ReadonlyArray<ServerInterceptor>;
  readonly strictContracts?: boolean;
  readonly maxInflight?: number;
  readonly accessLog?: boolean;
  readonly logLevel?: LogLevel;
  readonly logger?: RpcLogger;
  readonly tunnelPolicies?: ReadonlyMap<string, TunnelPolicy>;
  readonly e2ePrivateKey?: string;
  readonly authorizeE2EPeer?: E2EPeerHook;
  readonly e2ePairingPsk?: E2EPairingPskHook;
  readonly WebSocket?: typeof WebSocket;
}

interface RouterLink {
  readonly configuredEndpoint: string;
  endpoint: string;
  discoveredOther: string[];
  socket: WebSocket | undefined;
  timer: ReturnType<typeof setTimeout> | undefined;
  endpointsTimer: ReturnType<typeof setTimeout> | undefined;
  refused?: boolean;
}

async function decodeMessageData(data: unknown): Promise<Frame> {
  if (typeof data === "string" || data instanceof ArrayBuffer || ArrayBuffer.isView(data)) {
    return decodeFrame(data);
  }
  if (typeof Blob !== "undefined" && data instanceof Blob) {
    return decodeFrame(await data.text());
  }
  return decodeFrame(String(data));
}

function closeWebSocket(socket: WebSocket): Promise<void> {
  if (socket.readyState === 3) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const done = () => resolve();
    socket.addEventListener("close", done, { once: true });
    try {
      socket.close(1000, "");
    } catch {
      resolve();
    }
  });
}

/**
 * Browser-safe WebSocket server connecting outbound to one or more Routers
 * and serving mounted `@service` instances (including tunnels and E2E).
 */
export class WebMeshCallServer {
  private readonly routerLinks: RouterLink[] = [];
  private readonly sessions = new Map<WebSocket, ServerSession>();
  private lifecycle: Promise<void> = Promise.resolve();
  private running = false;
  private stopping = false;
  private readonly services: RuntimeServices;
  private readonly targeted: ReadonlySet<string>;
  private readonly registration: RegisteredService[];
  private readonly logger: RpcLogger;
  private readonly maxFrameSize: number;
  private readonly handshakeTimeout: number;
  public readonly instanceId: string;
  private readonly tunnels: TunnelHost;
  private readonly requirePeer: ReadonlySet<string>;
  private settleRefused!: (error: UnauthenticatedError) => void;
  public readonly refused = new Promise<UnauthenticatedError>((resolve) => { this.settleRefused = resolve; });

  public constructor(private readonly options: WebServerOptions) {
    const policies = [...(options.tunnelPolicies?.values() ?? [])];
    if (options.e2ePrivateKey === undefined && policies.some((p) => p.requireE2E === true)) {
      throw new TypeError("requireE2E needs e2ePrivateKey");
    }
    if (options.e2ePrivateKey === undefined && policies.some((p) => p.requireE2EPeer === true)) {
      throw new TypeError("requireE2EPeer needs e2ePrivateKey");
    }
    if (options.authorizeE2EPeer === undefined && policies.some((p) => p.requireE2EPeer === true)) {
      throw new TypeError("requireE2EPeer needs authorizeE2EPeer");
    }
    if (options.endpoints.length === 0) {
      throw new RangeError("At least one Router endpoint is required");
    }
    this.maxFrameSize = options.maxFrameSize ?? DEFAULT_MAX_FRAME_SIZE;
    this.handshakeTimeout = options.handshakeTimeoutMs ?? 10_000;
    for (const value of [this.maxFrameSize, this.handshakeTimeout]) {
      if (!Number.isSafeInteger(value) || value <= 0) throw new RangeError("Limits must be positive integers");
    }
    if (options.maxInflight !== undefined && (!Number.isSafeInteger(options.maxInflight) || options.maxInflight < 1)) {
      throw new RangeError("maxInflight must be a positive integer");
    }
    this.instanceId = options.instanceId ?? randomId();
    this.tunnels = new TunnelHost(options.tunnelPolicies ?? new Map(), {
      instanceId: this.instanceId,
      ...(options.e2ePrivateKey === undefined ? {} : { e2ePrivateKey: options.e2ePrivateKey }),
      ...(options.authorizeE2EPeer === undefined ? {} : { authorizeE2EPeer: options.authorizeE2EPeer }),
      ...(options.e2ePairingPsk === undefined ? {} : { e2ePairingPsk: options.e2ePairingPsk }),
    });
    this.requirePeer = new Set(
      [...(options.tunnelPolicies?.entries() ?? [])].filter(([, p]) => p.requireE2EPeer === true).map(([name]) => name),
    );
    this.logger = options.logger ?? new WebConsoleLogger();
    const services = new Map<string, Map<string, RuntimeMethod>>();
    this.registration = [];
    const targeted = new Set<string>();
    for (const instance of options.services) {
      const { spec, definition: service } = bindService(instance);
      if (services.has(service.name)) throw new Error("Duplicate service name: " + service.name);
      const methods = new Map<string, RuntimeMethod>();
      for (const method of spec.methods) {
        methods.set(method.name, { definition: service.methods[method.name]!, validators: methodValidators(method) });
      }
      services.set(service.name, methods);
      if (spec.targeted) targeted.add(service.name);
      this.registration.push({
        name: service.name,
        contract: contractEntry(instance),
        ...(service.targeted === true ? { targeted: true } : {}),
        methods: Object.entries(service.methods).map(([name, method]) => ({
          name, stream: method.stream,
          balance: {
            kind: (method.balance ?? service.balance)?.kind ?? "round_robin",
            key: (method.balance ?? service.balance)?.key ?? null,
          },
        })),
      });
    }
    this.services = services;
    this.targeted = targeted;
  }

  public get isRunning(): boolean {
    return this.running;
  }

  public get routerConnected(): boolean {
    return this.routerLinks.some((link) => link.socket !== undefined);
  }

  public get routerEndpoints(): string[] {
    return this.routerLinks.filter((link) => link.socket !== undefined).map((link) => link.endpoint);
  }

  private logContractWarnings(): void {
    const findings = this.options.services.flatMap((service) => contractWarnings(service));
    if (findings.length === 0) return;
    if (this.options.strictContracts === true) {
      throw new Error("Strict mode: " + findings.length + " contract warning(s)\n" + findings.map(renderWarning).join("\n"));
    }
    const byCode = new Map<string, number>();
    for (const f of findings) byCode.set(f.code, (byCode.get(f.code) ?? 0) + 1);
    const summary = [...byCode.entries()].sort().map(([code, count]) => code + "×" + count).join(", ");
    this.logger.warning(findings.length + " contract warning(s) (" + summary
      + "); call contractWarnings(service) for details and hints");
  }

  public start(): Promise<void> {
    const operation = this.lifecycle.then(async () => {
      if (this.running) return;
      this.stopping = false;
      try {
        await this.startRouter();
        this.running = true;
        this.logContractWarnings();
      } catch (error) {
        await this.stop();
        throw error;
      }
    });
    this.lifecycle = operation.catch(() => undefined);
    return operation;
  }

  public close(options: { readonly drain?: boolean; readonly drainTimeoutMs?: number } = {}): Promise<void> {
    const operation = this.lifecycle.then(() => this.stop(options));
    this.lifecycle = operation.catch(() => undefined);
    return operation;
  }

  public async [Symbol.asyncDispose](): Promise<void> {
    await this.close({ drain: true });
  }

  private async drain(timeoutMs: number): Promise<void> {
    const deadline = performance.now() + timeoutMs;
    const connected = this.routerLinks.filter((link) => link.socket !== undefined);
    await Promise.all(connected.map(async (link) => {
      const session = link.socket === undefined ? undefined : this.sessions.get(link.socket);
      if (session === undefined) return;
      await session.writer.send({ kind: "server.drain" });
      await withDeadline(session.awaitDrainAck(), deadline, "Router did not acknowledge drain");
    }));
    while ([...this.sessions.values()].some((session) => session.inFlight > 0)) {
      if (performance.now() >= deadline) {
        this.logger.warning("Drain timed out with calls still in flight");
        break;
      }
      await new Promise((resolve) => setTimeout(resolve, 20));
    }
  }

  private async stop(options: { readonly drain?: boolean; readonly drainTimeoutMs?: number } = {}): Promise<void> {
    this.stopping = true;
    if (options.drain === true && this.running) {
      try {
        await this.drain(options.drainTimeoutMs ?? 30_000);
      } catch (error) {
        this.logger.warning("Drain did not complete cleanly: %s", error);
      }
    }
    this.running = false;
    for (const link of this.routerLinks) {
      if (link.timer !== undefined) clearTimeout(link.timer);
      if (link.endpointsTimer !== undefined) clearTimeout(link.endpointsTimer);
      link.timer = undefined;
      link.endpointsTimer = undefined;
      link.socket = undefined;
    }
    this.routerLinks.length = 0;
    const sockets = [...this.sessions.keys()];
    for (const session of this.sessions.values()) session.close();
    await Promise.all(sockets.map(closeWebSocket));
    this.sessions.clear();
  }

  private session(socket: WebSocket): { session: ServerSession; liveness: Liveness } {
    const writer = new WebFrameWriter(socket, this.maxFrameSize);
    const liveness = new Liveness(socket, writer, {
      pingIntervalMs: this.options.pingIntervalMs === undefined
        ? DEFAULT_PING_INTERVAL_MS : this.options.pingIntervalMs,
      pingTimeoutMs: this.options.pingTimeoutMs ?? DEFAULT_PING_TIMEOUT_MS,
    });
    const session = new ServerSession(this.services, writer, {
      logger: this.logger,
      accessLog: this.options.accessLog ?? true,
      logLevel: this.options.logLevel ?? "info",
      interceptors: this.options.interceptors ?? [],
      instanceId: this.instanceId,
      targeted: this.targeted,
      requirePeer: this.requirePeer,
      inflight: () => [...this.sessions.values()].reduce((sum, s) => sum + s.inFlight, 0),
      ...(this.options.maxInflight === undefined ? {} : { maxInflight: this.options.maxInflight }),
      tunnels: this.tunnels,
    }, liveness);
    this.sessions.set(socket, session);
    socket.addEventListener("close", (event) => {
      session.close();
      this.sessions.delete(socket);
      const link = this.routerLinks.find((candidate) => candidate.socket === socket);
      if (link !== undefined) {
        link.socket = undefined;
        if (link.endpointsTimer !== undefined) {
          clearTimeout(link.endpointsTimer);
          link.endpointsTimer = undefined;
        }
        const refusal = closeError(event.code, event.reason);
        if (refusal instanceof UnauthenticatedError && !this.stopping) this.refuseLink(link, refusal);
        else this.scheduleRouterReconnect(link);
      }
    });
    socket.addEventListener("error", () => {
      session.close();
      try { socket.close(); } catch { /* already closed */ }
    });
    return { session, liveness };
  }

  private refuseLink(link: RouterLink, error: UnauthenticatedError): void {
    if (this.options.authSource !== undefined) {
      this.logger.warning("Router %s refused credential of instance %s; asking source again: %s",
        JSON.stringify(link.endpoint), this.instanceId, error);
      this.scheduleRouterReconnect(link);
      return;
    }
    this.logger.error("Router %s refused credentials of instance %s; not retrying: %s",
      JSON.stringify(link.endpoint), this.instanceId, error);
    link.refused = true;
    if (this.routerLinks.every((candidate) => candidate.refused === true)) {
      this.running = false;
      this.settleRefused(error);
    }
  }

  private async startRouter(): Promise<void> {
    this.routerLinks.length = 0;
    for (const endpoint of this.options.endpoints) {
      this.routerLinks.push({
        configuredEndpoint: endpoint, endpoint, discoveredOther: [],
        socket: undefined, timer: undefined, endpointsTimer: undefined,
      });
    }
    const results = await Promise.allSettled(this.routerLinks.map((link) => this.startRouterLink(link)));
    if (results.every((r) => r.status === "rejected")) {
      throw (results[0] as PromiseRejectedResult).reason;
    }
    results.forEach((result, index) => {
      if (result.status === "rejected") {
        const link = this.routerLinks[index] as RouterLink;
        if (result.reason instanceof UnauthenticatedError) {
          this.refuseLink(link, result.reason);
          return;
        }
        this.logger.warning("Router %s refused instance %s at start (%s); retrying in the background",
          JSON.stringify(link.endpoint), this.instanceId, result.reason);
        this.scheduleRouterReconnect(link, true);
      }
    });
  }

  private scheduleRouterReconnect(link: RouterLink, quiet = false): void {
    if (this.stopping || link.socket !== undefined || link.timer !== undefined || link.refused === true) return;
    if (!quiet) {
      this.logger.warning("Router connection lost for instance %s at %s; reconnecting",
        this.instanceId, JSON.stringify(link.endpoint));
    }
    const delays = reconnectDelays(this.options.reconnect ?? DEFAULT_RECONNECT);
    const attempt = async () => {
      link.timer = undefined;
      if (this.stopping || link.socket !== undefined || link.refused === true) return;
      const candidates = link.discoveredOther.length > 0
        ? buildFailoverEndpoints(link.discoveredOther, [link.configuredEndpoint], 0, link.endpoint) as string[]
        : [link.endpoint];
      let lastError: unknown;
      for (const candidate of candidates) {
        try {
          await this.startRouterLink(link, candidate);
          this.logger.info("Router connection restored for instance %s at %s",
            this.instanceId, JSON.stringify(link.endpoint));
          return;
        } catch (error) {
          lastError = error;
          if (error instanceof UnauthenticatedError && !this.stopping) {
            this.refuseLink(link, error);
            if ((link.refused as boolean | undefined) === true) return;
            break;
          }
        }
      }
      if (this.stopping || (link.refused as boolean | undefined) === true) return;
      const next = delays.next();
      if (next.done === true) {
        this.logger.warning("Router reconnect stopped for instance %s: %s", this.instanceId, lastError);
        return;
      }
      link.timer = setTimeout(() => { void attempt(); }, next.value);
    };
    const first = delays.next();
    if (first.done !== true) {
      link.timer = setTimeout(() => { void attempt(); }, first.value);
    }
  }

  private async startRouterLink(link: RouterLink, targetEndpoint: string = link.endpoint): Promise<void> {
    const authorization = this.options.authSource !== undefined
      ? "Bearer " + await askCredentialSource(this.options.authSource)
      : this.options.authorization;
    const Socket = this.options.WebSocket ?? globalThis.WebSocket;
    if (Socket === undefined) {
      throw new UnavailableError("No WebSocket implementation is available", { retryable: false });
    }
    const socket = new Socket(targetEndpoint);
    const { session, liveness } = this.session(socket);
    await new Promise<void>((resolve, reject) => {
      let state: "hello" | "register" | "ready" = "hello";
      let settled = false;
      let inbound: Promise<void> = Promise.resolve();
      const fail = (error: unknown) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        reject(error);
        try { socket.close(); } catch { /* already closed */ }
      };
      const timer = setTimeout(() => fail(new DeadlineExceededError("Router handshake timed out")), this.handshakeTimeout);
      socket.addEventListener("error", () => fail(new UnavailableError("Router connection error")));
      socket.addEventListener("close", (event) => {
        clearTimeout(timer);
        fail(closeError(event.code, event.reason) ?? new UnavailableError("Router disconnected during registration"));
      });
      socket.addEventListener("open", () => {
        void session.writer.send({
          kind: "hello",
          protocol: PROTOCOL_VERSION,
          role: "server",
          peer_id: this.instanceId,
          instance_id: this.instanceId,
          ...(this.tunnels.enabled ? { capabilities: [TUNNEL_CAPABILITY] } : {}),
          ...(authorization === undefined ? {} : { authorization }),
        }).catch(fail);
      });
      socket.addEventListener("message", (event) => {
        inbound = inbound.then(async () => {
          try {
            const frame = await decodeMessageData(event.data);
            if (state === "hello") {
              if (frame.kind !== "hello.ack" || frame.protocol !== PROTOCOL_VERSION) {
                throw new ProtocolError("Expected compatible Router hello.ack");
              }
              state = "register";
              await session.writer.send({
                kind: "server.register",
                instance_id: this.instanceId,
                services: this.registration,
                ...(this.options.maxInflight === undefined ? {} : { max_inflight: this.options.maxInflight }),
              });
            } else if (state === "register") {
              if (frame.kind !== "server.register.ack" || frame.instance_id !== this.instanceId) {
                throw new ProtocolError("Expected matching server.register.ack");
              }
              state = "ready";
              settled = true;
              clearTimeout(timer);
              if (this.stopping) {
                try { socket.close(); } catch { /* already closed */ }
                reject(new UnavailableError("Server is stopping"));
                return;
              }
              link.endpoint = targetEndpoint;
              link.socket = socket;
              liveness.start();
              void this.refreshLinkEndpoints(link, socket, session, targetEndpoint);
              resolve();
            } else {
              session.handle(frame);
            }
          } catch (error) {
            if (state === "ready" && error instanceof FrameDecodeError && error.callId !== undefined) {
              session.rejectFrame(error.callId, error.message);
              return;
            }
            fail(error);
          }
        });
      });
    });
  }

  private async refreshLinkEndpoints(
    link: RouterLink,
    socket: WebSocket,
    session: ServerSession,
    activeUrl: string,
  ): Promise<void> {
    if (link.socket !== socket || this.stopping) return;
    let nextMs = 60_000;
    try {
      const frame = await session.callRouter(ENDPOINTS_SERVICE, "list", {});
      if (link.socket !== socket || this.stopping) return;
      if (frame.kind === "call.error") {
        if (frame.error.code === "method_not_found") return;
        nextMs = 5_000;
      } else if (frame.kind === "call.result") {
        const filtered = filterDiscoveredEndpoints(activeUrl, frame.payload);
        if (filtered !== undefined) {
          link.discoveredOther = filtered.others;
          nextMs = filtered.refreshAfterMs;
        }
      }
    } catch {
      return;
    }
    if (link.socket !== socket || this.stopping) return;
    link.endpointsTimer = setTimeout(() => {
      link.endpointsTimer = undefined;
      void this.refreshLinkEndpoints(link, socket, session, activeUrl);
    }, nextMs);
  }
}

export class WebRunningServer {
  public constructor(
    public readonly server: WebMeshCallServer,
    public readonly routerUrl: string,
    public readonly instanceId: string,
    private readonly drainTimeoutMs: number | undefined,
    private readonly onClosed?: () => void,
  ) {}

  public get url(): string {
    return this.routerUrl;
  }

  public async close(options: { readonly drain?: boolean; readonly drainTimeoutMs?: number } = {}): Promise<void> {
    try {
      await this.server.close({
        drain: options.drain ?? true,
        ...(options.drainTimeoutMs !== undefined
          ? { drainTimeoutMs: options.drainTimeoutMs }
          : this.drainTimeoutMs !== undefined
            ? { drainTimeoutMs: this.drainTimeoutMs }
            : {}),
      });
    } finally {
      this.onClosed?.();
    }
  }

  public async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }
}

async function withDeadline<T>(promise: Promise<T>, deadline: number, message: string): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      promise,
      new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new Error(message)), Math.max(0, deadline - performance.now()));
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}
