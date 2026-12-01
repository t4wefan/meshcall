import { randomUUID } from "node:crypto";
import { mkdirSync } from "node:fs";
import { createServer, type Server as HttpServer } from "node:http";
import { dirname } from "node:path";
import WebSocket, { WebSocketServer, type RawData } from "ws";

import { closeSocket, createSocket, namedPipePath, unixSocketPath, type WebSocketEndpoint } from "./endpoint.js";
import { buildFailoverEndpoints, ENDPOINTS_SERVICE, filterDiscoveredEndpoints, isWebSocketUrl } from "./endpoints.js";
import { bindService, contractEntry } from "./contract.js";
import { contractWarnings, renderWarning } from "./diagnostics.js";
import { closeError, DeadlineExceededError, handshakeError, ProtocolError, UnauthenticatedError, UnavailableError } from "./errors.js";
import {
  DEFAULT_IDLE_TIMEOUT_MS, DEFAULT_PING_INTERVAL_MS, DEFAULT_PING_TIMEOUT_MS, Liveness,
  reconnectDelays, type ReconnectPolicy,
} from "./liveness.js";
import { ConsoleRpcLogger, type LogLevel, type RpcLogger } from "./logging.js";
import {
  decodeFrame, FrameDecodeError, PROTOCOL_VERSION, type Frame, type RegisteredService,
} from "./protocol.js";
import { ServerSession, type RuntimeMethod, type RuntimeServices } from "./server-session.js";
import type { ServerInterceptor } from "./service.js";
import { DEFAULT_MAX_FRAME_SIZE, FrameWriter } from "./transport.js";
import { methodValidators } from "./validation.js";

import { askCredentialSource, type CredentialSource } from "./credentials.js";
import type { RouterCredentials } from "./router-auth.js";
import { TUNNEL_CAPABILITY, TunnelHost, type E2EPairingPskHook, type E2EPeerHook, type TunnelPolicy } from "./tunnel.js";

export type { RpcContext, ServerCallNext, ServerInterceptor, DuplexChannel } from "./service.js";

export interface RouterConnectionOptions {
  readonly auth?: RouterCredentials;
  /**
   * Asked for a bearer credential before every registration attempt instead
   * of `auth`; a Router refusing it is retried with backoff, asking again,
   * instead of being given up (docs/protocol.md → Credential sources).
   */
  readonly authSource?: CredentialSource;
  /**
   * One Router, or several: the instance keeps one registration per Router,
   * each with its own reconnect loop, so clients can fail over between them.
   * `start()` succeeds once any Router accepted the registration.
   */
  readonly endpoint: WebSocketEndpoint | ReadonlyArray<WebSocketEndpoint>;
  readonly instanceId?: string;
}

interface RouterLink {
  readonly configuredEndpoint: WebSocketEndpoint;
  endpoint: WebSocketEndpoint;
  discoveredOther: string[];
  socket: WebSocket | undefined;
  timer: ReturnType<typeof setTimeout> | undefined;
  endpointsTimer: ReturnType<typeof setTimeout> | undefined;
  /** The Router refused the credentials; no more attempts. */
  refused?: boolean;
}

export interface MeshCallServerOptions {
  /** Instances of `@service` classes. */
  readonly services: ReadonlyArray<object>;
  readonly host?: string;
  readonly port?: number;
  /** Unix socket to listen on (not on Windows: use `pipe`). */
  readonly unixPath?: string;
  /** Named pipe `\\.\pipe\NAME` to listen on (Windows only). */
  readonly pipe?: string;
  readonly router?: RouterConnectionOptions;
  /**
   * This instance's id, visible to the Router, `router inspect` and targeted
   * callers. Generated when omitted; `router.instanceId` takes precedence.
   */
  readonly instanceId?: string;
  readonly maxFrameSize?: number;
  readonly handshakeTimeoutMs?: number;
  /** Direct mode: drop clients that send nothing for this long; `null` disables. */
  readonly idleTimeoutMs?: number | null;
  /** Router mode: keepalive ping cadence toward the Router; `null` disables. */
  readonly pingIntervalMs?: number | null;
  readonly pingTimeoutMs?: number;
  /** Router mode: how to re-register after the Router connection drops. */
  readonly reconnect?: ReconnectPolicy;
  /** Wrap every call; the first interceptor is outermost. */
  readonly interceptors?: ReadonlyArray<ServerInterceptor>;
  /** Fail `start()` on advisory contract warnings (also `MESHCALL_STRICT=1`). */
  readonly strictContracts?: boolean;
  /**
   * Calls this instance accepts concurrently. Enforced locally and, in Router
   * mode, announced at registration so the Router routes around a full
   * instance with a retryable `resource_exhausted` (`reason: "overloaded"`).
   */
  readonly maxInflight?: number;
  readonly accessLog?: boolean;
  readonly logLevel?: LogLevel;
  readonly colorize?: boolean;
  readonly logger?: RpcLogger;
  /** Router mode: tunnel consent per service name (`mesh.mount(..., { acceptTunnels })`). */
  readonly tunnelPolicies?: ReadonlyMap<string, TunnelPolicy>;
  /** Router mode: this instance's E2E private key, for end-to-end sealed tunnels. */
  readonly e2ePrivateKey?: string;
  /**
   * Router mode: which client keys this instance accepts on end-to-end
   * tunnels (IK, and IKpsk2 once a pairing client proved its PSK, with
   * `peer.pairingId` set). Without it any client key is accepted.
   */
  readonly authorizeE2EPeer?: E2EPeerHook;
  /** Router mode: the PSK of an unused pairing id, for clients pairing with IKpsk2. */
  readonly e2ePairingPsk?: E2EPairingPskHook;
}

export class MeshCallServer {
  private listener: WebSocketServer | undefined;
  private httpServer: HttpServer | undefined;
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
  private readonly instanceId: string;
  private readonly tunnels: TunnelHost;
  /** Services served only to authenticated end-to-end clients. */
  private readonly requirePeer: ReadonlySet<string>;
  private settleRefused!: (error: UnauthenticatedError) => void;
  /**
   * Router mode: settles with the error once every Router refused this
   * instance's credentials, so it can no longer register anywhere.
   */
  public readonly refused = new Promise<UnauthenticatedError>((resolve) => { this.settleRefused = resolve; });

  public constructor(private readonly options: MeshCallServerOptions) {
    const policies = [...(options.tunnelPolicies?.values() ?? [])];
    if (options.e2ePrivateKey === undefined && policies.some((p) => p.requireE2E === true)) {
      throw new TypeError("requireE2E needs e2ePrivateKey");
    }
    if (options.e2ePrivateKey === undefined && policies.some((p) => p.requireE2EPeer === true)) {
      throw new TypeError("requireE2EPeer needs e2ePrivateKey");
    }
    if (options.authorizeE2EPeer === undefined && policies.some((p) => p.requireE2EPeer === true)) {
      // Otherwise any client key would do: the Router alone would decide.
      throw new TypeError("requireE2EPeer needs authorizeE2EPeer");
    }
    if (options.router !== undefined &&
      (options.host !== undefined || options.port !== undefined || options.unixPath !== undefined || options.pipe !== undefined)) {
      throw new TypeError("Router mode cannot be combined with a Direct listener");
    }
    if ([options.unixPath, options.pipe, options.host ?? options.port].filter((v) => v !== undefined).length > 1) {
      throw new TypeError("Choose one of host/port, unixPath (not on Windows) or pipe (Windows)");
    }
    if (options.unixPath !== undefined) unixSocketPath(options.unixPath);
    if (options.pipe !== undefined) namedPipePath(options.pipe);
    this.maxFrameSize = options.maxFrameSize ?? DEFAULT_MAX_FRAME_SIZE;
    this.handshakeTimeout = options.handshakeTimeoutMs ?? 10_000;
    for (const value of [this.maxFrameSize, this.handshakeTimeout]) {
      if (!Number.isSafeInteger(value) || value <= 0) throw new RangeError("Limits must be positive integers");
    }
    if (options.maxInflight !== undefined && (!Number.isSafeInteger(options.maxInflight) || options.maxInflight < 1)) {
      throw new RangeError("maxInflight must be a positive integer");
    }
    this.instanceId = options.router?.instanceId ?? options.instanceId ?? randomUUID().replaceAll("-", "");
    this.tunnels = new TunnelHost(options.tunnelPolicies ?? new Map(), {
      instanceId: this.instanceId,
      ...(options.e2ePrivateKey === undefined ? {} : { e2ePrivateKey: options.e2ePrivateKey }),
      ...(options.authorizeE2EPeer === undefined ? {} : { authorizeE2EPeer: options.authorizeE2EPeer }),
      ...(options.e2ePairingPsk === undefined ? {} : { e2ePairingPsk: options.e2ePairingPsk }),
    });
    this.requirePeer = new Set(
      [...(options.tunnelPolicies?.entries() ?? [])].filter(([, p]) => p.requireE2EPeer === true).map(([name]) => name),
    );
    this.logger = options.logger ?? new ConsoleRpcLogger({}, options.colorize ?? false);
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

  public get boundPort(): number {
    const address = this.listener?.address();
    if (address === undefined || address === null || typeof address === "string") {
      throw new Error("MeshCall server is not running on TCP");
    }
    return address.port;
  }

  public get isRunning(): boolean {
    return this.running;
  }

  /** One summarised block per start; details come from `contractWarnings()`. */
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
      + "); call contractWarnings(service) for details and hints, or set MESHCALL_STRICT=1 / strictContracts to fail on them");
  }

  /** Router mode: whether at least one Router holds this instance's registration. */
  public get routerConnected(): boolean {
    return this.routerLinks.some((link) => link.socket?.readyState === WebSocket.OPEN);
  }

  /** Router mode: the endpoints currently holding a registration. */
  public get routerEndpoints(): ReadonlyArray<WebSocketEndpoint> {
    return this.routerLinks.filter((link) => link.socket?.readyState === WebSocket.OPEN).map((link) => link.endpoint);
  }

  /**
   * Re-register one link after its Router connection drops. The server stays
   * running throughout; calls that arrive in between fail at that Router with
   * retryable `unavailable` (other Routers keep serving).
   */
  private scheduleRouterReconnect(link: RouterLink, initialFailure = false): void {
    const router = this.options.router;
    const policy = this.options.reconnect ?? {};
    if (router === undefined || this.stopping || !(policy.enabled ?? true)) {
      if (!this.routerConnected) this.running = false;
      return;
    }
    const where = "instance " + this.instanceId + " at " + JSON.stringify(link.endpoint);
    if (!initialFailure) this.logger.warning("Router connection lost for %s; reconnecting", where);
    const delays = reconnectDelays(policy);
    const attempt = (): void => {
      const next = delays.next();
      if (next.done === true) {
        this.logger.error("Giving up on Router reconnection for %s", where);
        if (!this.routerConnected) this.running = false;
        return;
      }
      const attemptConnect = async (): Promise<void> => {
        const candidates = link.discoveredOther.length > 0
          ? buildFailoverEndpoints(
            link.discoveredOther,
            [link.configuredEndpoint],
            0,
            isWebSocketUrl(link.endpoint) ? link.endpoint : undefined,
          )
          : [link.endpoint];
        let lastError: unknown;
        for (const candidate of candidates) {
          try {
            await this.startRouterLink(router, link, candidate);
            this.logger.info("Router connection restored for instance %s at %s", this.instanceId, JSON.stringify(candidate));
            return;
          } catch (error) {
            if (error instanceof UnauthenticatedError) throw error;
            lastError = error;
          }
        }
        throw lastError;
      };
      link.timer = setTimeout(() => {
        link.timer = undefined;
        if (this.stopping) return;
        attemptConnect().catch(
          (error: unknown) => {
            if (error instanceof UnauthenticatedError && router.authSource === undefined) {
              this.refuseLink(link, error);
              return;
            }
            this.logger.warning("Router re-registration failed for %s: %s", where, error);
            attempt();
          },
        );
      }, next.value);
    };
    attempt();
  }

  /** The same credentials fail the same way again: stop reconnecting this link. */
  private refuseLink(link: RouterLink, error: UnauthenticatedError): void {
    if (this.options.router?.authSource !== undefined) {
      // A source may have a new credential: keep reconnecting, asking it.
      this.logger.warning("Router %s refused the credential of instance %s; asking the source again: %s",
        JSON.stringify(link.endpoint), this.instanceId, error);
      this.scheduleRouterReconnect(link, true);
      return;
    }
    this.logger.error("Router %s refused the credentials of instance %s; not retrying: %s",
      JSON.stringify(link.endpoint), this.instanceId, error);
    link.refused = true;
    if (this.routerLinks.every((candidate) => candidate.refused === true)) {
      this.running = false;
      this.settleRefused(error);
    }
  }

  public start(): Promise<void> {
    const operation = this.lifecycle.then(async () => {
      if (this.running) return;
      this.stopping = false;
      try {
        if (this.options.router === undefined) await this.startDirect();
        else await this.startRouter(this.options.router);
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

  /**
   * Stop the server. With `drain: true` it first stops taking new calls
   * (leaving the Router pool or closing the listener) and waits up to
   * `drainTimeoutMs` for in-flight calls to finish, so a rolling restart fails
   * no request; calls still running after that are cancelled as usual.
   */
  public close(options: { readonly drain?: boolean; readonly drainTimeoutMs?: number } = {}): Promise<void> {
    const operation = this.lifecycle.then(() => this.stop(options));
    this.lifecycle = operation.catch(() => undefined);
    return operation;
  }

  private async drain(timeoutMs: number): Promise<void> {
    const deadline = performance.now() + timeoutMs;
    const connected = this.routerLinks.filter((link) => link.socket !== undefined);
    if (this.options.router !== undefined) {
      await Promise.all(connected.map(async (link) => {
        const session = link.socket === undefined ? undefined : this.sessions.get(link.socket);
        if (session === undefined) return;
        await session.writer.send({ kind: "server.drain" });
        await withDeadline(session.awaitDrainAck(), deadline, "Router did not acknowledge drain");
      }));
    } else {
      // Stop accepting; existing clients keep running their calls.
      this.listener?.close();
    }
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
    const listener = this.listener;
    const http = this.httpServer;
    this.listener = undefined;
    this.httpServer = undefined;
    const sockets = [...this.sessions.keys()];
    for (const session of this.sessions.values()) session.close();
    await Promise.all(sockets.map(closeSocket));
    this.sessions.clear();
    if (listener !== undefined) {
      await new Promise<void>((resolve) => listener.close(() => resolve()));
    }
    if (http?.listening === true) {
      await new Promise<void>((resolve) => http.close(() => resolve()));
    }
  }

  private session(socket: WebSocket, role: "direct" | "router"): { session: ServerSession; liveness: Liveness } {
    const writer = new FrameWriter(socket, this.maxFrameSize, "server");
    const liveness = new Liveness(socket, writer, role === "direct"
      ? { idleTimeoutMs: this.options.idleTimeoutMs === undefined
          ? DEFAULT_IDLE_TIMEOUT_MS : this.options.idleTimeoutMs }
      : {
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
      ...(role === "router" ? { tunnels: this.tunnels } : {}),
    }, liveness);
    this.sessions.set(socket, session);
    socket.on("close", (code: number, reason: Buffer) => {
      session.close();
      this.sessions.delete(socket);
      const link = this.routerLinks.find((candidate) => candidate.socket === socket);
      if (link !== undefined) {
        link.socket = undefined;
        if (link.endpointsTimer !== undefined) {
          clearTimeout(link.endpointsTimer);
          link.endpointsTimer = undefined;
        }
        const refusal = closeError(code, reason.toString());
        if (refusal instanceof UnauthenticatedError && !this.stopping) this.refuseLink(link, refusal);
        else this.scheduleRouterReconnect(link);
      }
    });
    socket.on("error", () => {
      session.close();
      socket.close();
    });
    return { session, liveness };
  }

  private async startDirect(): Promise<void> {
    const path = this.options.pipe !== undefined ? namedPipePath(this.options.pipe)
      : this.options.unixPath !== undefined ? unixSocketPath(this.options.unixPath) : undefined;
    let listener: WebSocketServer;
    if (path === undefined) {
      listener = new WebSocketServer({
        host: this.options.host ?? "127.0.0.1", port: this.options.port ?? 0,
        maxPayload: this.maxFrameSize,
      });
    } else {
      if (this.options.unixPath !== undefined) mkdirSync(dirname(path), { recursive: true });
      this.httpServer = createServer();
      listener = new WebSocketServer({ server: this.httpServer, maxPayload: this.maxFrameSize });
    }
    this.listener = listener;
    listener.on("connection", (socket) => this.acceptDirect(socket));
    await new Promise<void>((resolve, reject) => {
      const ready = () => { listener.off("error", failed); resolve(); };
      const failed = (error: Error) => { listener.off("listening", ready); reject(error); };
      listener.once("listening", ready);
      listener.once("error", failed);
      if (this.httpServer !== undefined) {
        this.httpServer.once("error", failed);
        this.httpServer.listen(path);
      }
    });
  }

  private acceptDirect(socket: WebSocket): void {
    const { session, liveness } = this.session(socket, "direct");
    let ready = false;
    const timer = setTimeout(() => socket.close(1002, "MeshCall handshake timed out"), this.handshakeTimeout);
    socket.once("close", () => clearTimeout(timer));
    socket.on("message", (data) => {
      try {
        const frame = decodeFrame(data);
        if (!ready) {
          if (frame.kind !== "hello" || frame.role !== "client" || frame.protocol !== PROTOCOL_VERSION) {
            throw new ProtocolError("Expected compatible client hello");
          }
          ready = true;
          clearTimeout(timer);
          liveness.start();
          void session.writer.send({
            kind: "hello.ack", protocol: PROTOCOL_VERSION,
            connection_id: randomUUID().replaceAll("-", ""),
          }).catch(() => socket.close());
        } else {
          session.handle(frame);
        }
      } catch (error) {
        if (ready && error instanceof FrameDecodeError && error.callId !== undefined) {
          session.rejectFrame(error.callId, error.message);
          return;
        }
        socket.close(1002, "Invalid MeshCall frame");
      }
    });
  }

  private async startRouter(router: RouterConnectionOptions): Promise<void> {
    const endpoints = Array.isArray(router.endpoint)
      ? [...(router.endpoint as ReadonlyArray<WebSocketEndpoint>)] : [router.endpoint as WebSocketEndpoint];
    if (endpoints.length === 0) throw new RangeError("At least one Router endpoint is required");
    this.routerLinks.length = 0;
    for (const endpoint of endpoints) {
      this.routerLinks.push({
        configuredEndpoint: endpoint, endpoint, discoveredOther: [],
        socket: undefined, timer: undefined, endpointsTimer: undefined,
      });
    }
    const results = await Promise.allSettled(this.routerLinks.map((link) => this.startRouterLink(router, link)));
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

  private async startRouterLink(
    router: RouterConnectionOptions,
    link: RouterLink,
    targetEndpoint: WebSocketEndpoint = link.endpoint,
  ): Promise<void> {
    const auth = router.authSource === undefined ? router.auth : { token: await askCredentialSource(router.authSource) };
    const socket = createSocket(targetEndpoint, this.maxFrameSize, this.handshakeTimeout, auth);
    // link.socket is set only once registered: a failed attempt is retried by
    // the caller, and must neither start a second reconnect loop when it
    // closes nor displace a registration another attempt already holds.
    const { session, liveness } = this.session(socket, "router");
    await new Promise<void>((resolve, reject) => {
      let state: "hello" | "register" | "ready" = "hello";
      const fail = (error: unknown) => { clearTimeout(timer); reject(error); socket.close(); };
      const timer = setTimeout(() =>
        fail(new DeadlineExceededError("Router handshake timed out")),
        this.handshakeTimeout,
      );
      socket.once("error", fail);
      socket.once("unexpected-response", (request, response) => {
        const status = response.statusCode ?? 0;
        response.resume();
        request.on("error", () => undefined);
        fail(handshakeError(status) ?? new UnavailableError("Unexpected server response: " + String(status)));
      });
      socket.once("close", (code: number, reason: Buffer) => {
        clearTimeout(timer);
        // A refused registration says why (1008 with the Router's reason).
        reject(closeError(code, reason.toString()) ?? new UnavailableError("Router disconnected during registration"));
      });
      socket.once("open", () => {
        void session.writer.send({
          kind: "hello", protocol: PROTOCOL_VERSION, role: "server",
          peer_id: this.instanceId, instance_id: this.instanceId,
          ...(this.tunnels.enabled ? { capabilities: [TUNNEL_CAPABILITY] } : {}),
        }).catch(fail);
      });
      socket.on("message", (data: RawData) => {
        try {
          const frame: Frame = decodeFrame(data);
          if (state === "hello") {
            if (frame.kind !== "hello.ack" || frame.protocol !== PROTOCOL_VERSION) {
              throw new ProtocolError("Expected compatible Router hello.ack");
            }
            state = "register";
            void session.writer.send({
              kind: "server.register", instance_id: this.instanceId, services: this.registration,
              ...(this.options.maxInflight === undefined ? {} : { max_inflight: this.options.maxInflight }),
            }).catch(fail);
          } else if (state === "register") {
            if (frame.kind !== "server.register.ack" || frame.instance_id !== this.instanceId) {
              throw new ProtocolError("Expected matching server.register.ack");
            }
            state = "ready";
            clearTimeout(timer);
            socket.off("error", fail);
            if (this.stopping) {
              fail(new UnavailableError("Server is stopping"));
              return;
            }
            link.endpoint = targetEndpoint;
            link.socket = socket;
            liveness.start();
            if (isWebSocketUrl(targetEndpoint)) {
              void this.refreshLinkEndpoints(link, socket, session, targetEndpoint);
            }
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
    link.endpointsTimer.unref?.();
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
