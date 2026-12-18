import { MeshCallCrypto, newPeerId } from "./Crypto";
import {
  ClientHandshake,
  E2E_CONFIRM_TIMEOUT_MS,
  E2ESession,
  isE2ECredential,
  ROUTER_SERVICE_PREFIX,
  SealedCall,
} from "./E2E";
import { buildFailoverEndpoints, DiscoveredEndpoints, ENDPOINTS_SERVICE, filterDiscoveredEndpoints } from "./Endpoints";
import {
  closeError,
  CredentialSourceError,
  ErrorCodes,
  handshakeError,
  MeshCallError,
} from "./Errors";
import { Frame, FrameDecodeError, PROTOCOL_VERSION } from "./Frame";
import { connectionError, FrameWriter } from "./FrameWriter";
import { JsonObject, JsonValue } from "./JsonValue";
import {
  CallCancelToken,
  CallOptions,
  clientDeadlineGraceMs,
  CredentialSourceKind,
  jitteredMs,
  MeshOptions,
  validateMetadata,
} from "./Options";
import { MeshCallWebSocket, SocketClosed, WebSocketFactory, WebSocketOpenOptions } from "./Transport";

export const INITIAL_STREAM_CREDIT: number = 16;

interface DeferredWaiter<T> {
  resolve: (value: T) => void;
  reject: (err: Error) => void;
}

class OneShotPromise<T> {
  private settled: boolean = false;
  private okValue?: T;
  private errValue?: Error;
  private waiters: Array<DeferredWaiter<T>> = [];

  public resolve(value: T): void {
    if (this.settled) {
      return;
    }
    this.settled = true;
    this.okValue = value;
    const list: Array<DeferredWaiter<T>> = this.waiters;
    this.waiters = [];
    for (let i = 0; i < list.length; i++) {
      list[i].resolve(value);
    }
  }

  public reject(err: Error): void {
    if (this.settled) {
      return;
    }
    this.settled = true;
    this.errValue = err;
    const list: Array<DeferredWaiter<T>> = this.waiters;
    this.waiters = [];
    for (let i = 0; i < list.length; i++) {
      list[i].reject(err);
    }
  }

  public wait(): Promise<T> {
    if (this.settled) {
      if (this.errValue !== undefined) {
        return Promise.reject(this.errValue);
      }
      return Promise.resolve(this.okValue as T);
    }
    return new Promise<T>((resolve: (v: T) => void, reject: (e: Error) => void) => {
      this.waiters.push({ resolve, reject });
    });
  }
}

class CreditWindow {
  private credit: number = 0;
  private failure: Error | null = null;
  private waiters: Array<DeferredWaiter<void>> = [];

  public acquire(): Promise<void> {
    if (this.failure !== null) {
      return Promise.reject(this.failure);
    }
    if (this.credit > 0) {
      this.credit--;
      return Promise.resolve();
    }
    return new Promise<void>((resolve: () => void, reject: (e: Error) => void) => {
      this.waiters.push({ resolve, reject });
    });
  }

  public grant(amount: number): void {
    if (amount <= 0) {
      throw MeshCallError.protocolViolation("Stream credit must be positive");
    }
    if (this.failure !== null) {
      return;
    }
    this.credit += amount;
    while (this.credit > 0 && this.waiters.length > 0) {
      this.credit--;
      const w: DeferredWaiter<void> = this.waiters.shift() as DeferredWaiter<void>;
      w.resolve();
    }
  }

  public close(err: Error): void {
    if (this.failure !== null) {
      return;
    }
    this.failure = err;
    const list: Array<DeferredWaiter<void>> = this.waiters;
    this.waiters = [];
    for (let i = 0; i < list.length; i++) {
      list[i].reject(err);
    }
  }
}

export class InputState {
  public readonly credit: CreditWindow = new CreditWindow();
  public sequence: number = 0;
  public closed: boolean = false;
}

export class PendingCall {
  public readonly callId: string;
  public readonly promise: OneShotPromise<JsonValue> = new OneShotPromise<JsonValue>();
  public trailers: Map<string, string> = new Map<string, string>();
  public timerId: number | null = null;
  public cancelUnsub: (() => void) | null = null;
  public readonly input: InputState | null;
  public closed: boolean = false;

  public constructor(callId: string, hasInput: boolean) {
    this.callId = callId;
    this.input = hasInput ? new InputState() : null;
  }
}

export class StreamState {
  public readonly callId: string;
  public readonly input: InputState | null;
  private items: Array<JsonValue> = [];
  private waiters: Array<DeferredWaiter<JsonValue | null>> = [];
  private outcomeDone: boolean = false;
  private outcomeErr: Error | null = null;
  public allowance: number = 0;
  public expectedSequence: number = 0;
  public ended: boolean = false;
  public terminal: boolean = false;
  public trailers: Map<string, string> = new Map<string, string>();
  public timerId: number | null = null;
  public idleTimerId: number | null = null;
  public cancelUnsub: (() => void) | null = null;
  public idleTimeoutMs?: number;

  public constructor(callId: string, duplex: boolean) {
    this.callId = callId;
    this.input = duplex ? new InputState() : null;
  }

  public push(item: JsonValue): void {
    if (this.outcomeDone) {
      return;
    }
    if (this.waiters.length > 0) {
      const w: DeferredWaiter<JsonValue | null> = this.waiters.shift() as DeferredWaiter<JsonValue | null>;
      w.resolve(item);
    } else {
      this.items.push(item);
    }
  }

  public finishOk(): void {
    if (this.outcomeDone) {
      return;
    }
    this.outcomeDone = true;
    this.outcomeErr = null;
    if (this.items.length > 0) {
      return;
    }
    const list: Array<DeferredWaiter<JsonValue | null>> = this.waiters;
    this.waiters = [];
    for (let i = 0; i < list.length; i++) {
      list[i].resolve(null);
    }
  }

  public finishErr(err: Error): void {
    if (this.outcomeDone) {
      return;
    }
    this.outcomeDone = true;
    this.outcomeErr = err;
    if (this.items.length > 0) {
      return;
    }
    const list: Array<DeferredWaiter<JsonValue | null>> = this.waiters;
    this.waiters = [];
    for (let i = 0; i < list.length; i++) {
      list[i].reject(err);
    }
  }

  public next(): Promise<JsonValue | null> {
    if (this.items.length > 0) {
      const item: JsonValue = this.items.shift() as JsonValue;
      return Promise.resolve(item);
    }
    if (this.outcomeDone) {
      if (this.outcomeErr !== null) {
        return Promise.reject(this.outcomeErr);
      }
      return Promise.resolve(null);
    }
    return new Promise<JsonValue | null>((resolve: (v: JsonValue | null) => void, reject: (e: Error) => void) => {
      this.waiters.push({ resolve, reject });
    });
  }
}

class ActiveConnection {
  public readonly endpoint: string;
  public readonly socket: MeshCallWebSocket;
  public readonly writer: FrameWriter;
  public readonly e2e: E2ESession | null;
  public pingTimerId: number | null = null;
  public pongTimerId: number | null = null;
  public endpointsTimerId: number | null = null;
  public pendingNonce: string | null = null;
  public probes: Array<(alive: boolean) => void> = [];
  public sealChain: Promise<void> = Promise.resolve();
  public stopped: boolean = false;

  public constructor(
    endpoint: string,
    socket: MeshCallWebSocket,
    writer: FrameWriter,
    e2e: E2ESession | null,
  ) {
    this.endpoint = endpoint;
    this.socket = socket;
    this.writer = writer;
    this.e2e = e2e;
  }
}

class ResolvedCredential {
  public readonly authorization?: string;
  public readonly rawToken?: string;

  public constructor(authorization?: string, rawToken?: string) {
    this.authorization = authorization;
    this.rawToken = rawToken;
  }
}

/**
 * Single-connection MeshCall client core: lazy connect, reconnect backoff,
 * cluster endpoint discovery, keepalive, credential sources, E2E handshakes,
 * flow-controlled streams, deadlines, and cancellation.
 */
export class ClientCore {
  public readonly endpoints: Array<string>;
  public readonly options: MeshOptions;
  private readonly staticAuthorization?: string;
  private readonly staticToken?: string;
  private readonly crypto: MeshCallCrypto;
  private readonly socketFactory: WebSocketFactory;

  private cursor: number = 0;
  private activeEndpoint: string | null = null;
  private discoveredOther: Array<string> = [];
  private connection: ActiveConnection | null = null;
  private connecting: Promise<void> | null = null;
  private everConnected: boolean = false;
  private refused: MeshCallError | null = null;
  private closed: boolean = false;
  private paired: boolean = false;

  private readonly calls: Map<string, PendingCall> = new Map<string, PendingCall>();
  private readonly streams: Map<string, StreamState> = new Map<string, StreamState>();
  private readonly sealedCalls: Map<string, SealedCall> = new Map<string, SealedCall>();
  private readonly internalCalls: Map<string, OneShotPromise<Frame>> = new Map<string, OneShotPromise<Frame>>();

  public constructor(
    endpoints: Array<string>,
    options: MeshOptions,
    crypto: MeshCallCrypto,
    socketFactory: WebSocketFactory,
  ) {
    if (endpoints.length === 0) {
      throw new Error("At least one endpoint is required");
    }
    options.validate();
    this.endpoints = endpoints.slice();
    this.options = options;
    this.staticAuthorization = options.credentials !== undefined ? options.credentials.authorization() : undefined;
    this.staticToken = options.credentials?.token;
    this.crypto = crypto;
    this.socketFactory = socketFactory;
  }

  public get endpoint(): string {
    if (this.activeEndpoint !== null) {
      return this.activeEndpoint;
    }
    return this.endpoints[this.cursor % this.endpoints.length];
  }

  public get discoveredEndpoints(): Array<string> {
    return this.discoveredOther.slice();
  }

  public get isConnected(): boolean {
    return this.connection !== null;
  }

  public async connect(): Promise<void> {
    if (this.connection !== null) {
      return;
    }
    if (this.connecting !== null) {
      return this.connecting;
    }
    this.closed = false;
    const attempt: Promise<void> = this.openWithRetry();
    this.connecting = attempt;
    try {
      await attempt;
    } finally {
      if (this.connecting === attempt) {
        this.connecting = null;
      }
    }
  }

  private async resolveCredential(): Promise<ResolvedCredential> {
    const source = this.options.credentialSource;
    if (source === undefined) {
      return new ResolvedCredential(this.staticAuthorization, this.staticToken);
    }
    let token: string;
    try {
      token = await source();
    } catch (err) {
      const msg: string = err instanceof Error ? err.message : String(err);
      throw MeshCallError.detailed(
        ErrorCodes.UNAVAILABLE,
        "Credential source failed: " + msg,
        "client",
        "credential_source",
        true,
      );
    }
    if (token.length === 0) {
      throw MeshCallError.detailed(
        ErrorCodes.UNAVAILABLE,
        "Credential source returned an empty credential",
        "client",
        "credential_source",
        true,
      );
    }
    if (token.includes("\r") || token.includes("\n") || /\s/.test(token)) {
      throw new CredentialSourceError("Credential source returned a credential containing whitespace");
    }
    const isTunnel: boolean = token.startsWith("mtun_");
    if (this.options.credentialSourceKind === CredentialSourceKind.TUNNEL) {
      if (!isTunnel) {
        throw new CredentialSourceError("Tunnel credential source must return an mtun_ credential");
      }
      if (this.options.e2eKey !== undefined && !isE2ECredential(token)) {
        throw new CredentialSourceError("End-to-end tunnel requires an mtun_e2e. credential");
      }
      if (this.options.e2eKey === undefined && isE2ECredential(token)) {
        throw new CredentialSourceError("Received an mtun_e2e. credential without a pinned e2eKey");
      }
    } else {
      if (isTunnel) {
        throw new CredentialSourceError("Token credential source returned a tunnel credential");
      }
    }
    return new ResolvedCredential("Bearer " + token, token);
  }

  private async openWithRetry(): Promise<void> {
    if (this.refused !== null && this.options.credentialSource === undefined) {
      throw this.refused;
    }
    const shouldRetry: boolean = this.options.reconnect.enabled && this.everConnected;
    let attemptIndex: number = 0;
    let delayMs: number = this.options.reconnect.initialDelayMs;

    while (true) {
      try {
        await this.openAnyEndpointWithCredentialRefresh();
        this.everConnected = true;
        return;
      } catch (err) {
        if (err instanceof CredentialSourceError) {
          throw err;
        }
        const mcErr: MeshCallError = err instanceof MeshCallError ? err : MeshCallError.lost(String(err));
        if (mcErr.code === ErrorCodes.UNAUTHENTICATED || mcErr.code === ErrorCodes.PERMISSION_DENIED) {
          throw mcErr;
        }
        if (!shouldRetry || this.closed) {
          throw mcErr;
        }
        if (this.options.reconnect.maxAttempts !== undefined && attemptIndex >= this.options.reconnect.maxAttempts) {
          throw mcErr;
        }
        attemptIndex++;
        const waitMs: number = jitteredMs(delayMs, this.options.reconnect.jitter);
        delayMs = Math.min(this.options.reconnect.maxDelayMs, delayMs * this.options.reconnect.multiplier);
        await sleepMs(waitMs);
        if (this.closed) {
          throw new MeshCallError(ErrorCodes.UNAVAILABLE, "Client is closed", false);
        }
      }
    }
  }

  private async openAnyEndpointWithCredentialRefresh(): Promise<void> {
    try {
      await this.openAnyEndpoint();
    } catch (err) {
      if (
        this.options.credentialSource !== undefined &&
        err instanceof MeshCallError &&
        err.code === ErrorCodes.UNAUTHENTICATED &&
        err.source === "router"
      ) {
        // Query the dynamic credential source once more on 4401/401 refusal.
        await this.openAnyEndpoint();
        return;
      }
      throw err instanceof Error ? err : new Error(String(err));
    }
  }

  private async openAnyEndpoint(): Promise<void> {
    const candidates: Array<string> =
      this.everConnected && this.discoveredOther.length > 0
        ? buildFailoverEndpoints(this.discoveredOther, this.endpoints, this.cursor, this.activeEndpoint)
        : this.configuredCandidates();
    let lastError: MeshCallError = MeshCallError.lost("Could not connect");
    for (let i = 0; i < candidates.length; i++) {
      const url: string = candidates[i];
      try {
        await this.openOne(url);
        this.activeEndpoint = url;
        const idx: number = this.endpoints.indexOf(url);
        if (idx >= 0) {
          this.cursor = idx;
        }
        return;
      } catch (err) {
        if (err instanceof CredentialSourceError) {
          throw err;
        }
        lastError = err instanceof MeshCallError ? err : MeshCallError.lost(String(err));
      }
    }
    throw lastError;
  }

  private configuredCandidates(): Array<string> {
    const out: Array<string> = [];
    for (let i = 0; i < this.endpoints.length; i++) {
      out.push(this.endpoints[(this.cursor + i) % this.endpoints.length]);
    }
    return out;
  }

  private async openOne(url: string): Promise<void> {
    const cred: ResolvedCredential = await this.resolveCredential();
    const wsOpts: WebSocketOpenOptions = {
      maxFrameSize: this.options.maxFrameSize,
      handshakeTimeoutMs: this.options.handshakeTimeoutMs,
    };
    const socket: MeshCallWebSocket = this.socketFactory(url, wsOpts);
    const writer = new FrameWriter(socket, this.options.maxFrameSize, this.options.e2eKey !== undefined);

    let timedOut: boolean = false;
    let confirming: boolean = false;
    let e2eHandshaking: boolean = false;
    let watchdogId: number | null = null;

    const armWatchdog = (ms: number): void => {
      if (watchdogId !== null) {
        clearTimer(watchdogId);
      }
      watchdogId = setTimer(ms, () => {
        timedOut = true;
        socket.close(1000, "handshake timed out");
      });
    };

    armWatchdog(this.options.handshakeTimeoutMs);
    try {
      await socket.open();
      const helloFields: JsonObject = new Map<string, JsonValue>();
      helloFields.set("protocol", JsonValue.fromString(PROTOCOL_VERSION));
      helloFields.set("role", JsonValue.fromString("client"));
      helloFields.set("peer_id", JsonValue.fromString(this.options.peerId));
      if (cred.authorization !== undefined) {
        helloFields.set("authorization", JsonValue.fromString(cred.authorization));
      }
      await writer.send(new Frame("hello", helloFields));
      const ack: Frame = await this.receiveHandshakeFrame(socket, writer);
      if (ack.kind !== "hello.ack" || ack.get("protocol")?.asString() !== PROTOCOL_VERSION) {
        throw MeshCallError.protocolViolation("Expected compatible hello.ack");
      }

      let session: E2ESession | null = null;
      if (this.options.e2eKey !== undefined) {
        e2eHandshaking = true;
        const callId: string = newPeerId(this.crypto);
        const handshake: ClientHandshake = await ClientHandshake.create(
          this.crypto,
          this.options.e2eKey,
          callId,
          cred.rawToken ?? "",
          this.options.e2eIdentity,
          this.paired,
        );
        await writer.send(handshake.frame);
        const reply: Frame = await this.receiveAnswer(callId, socket, writer);
        const established: E2ESession = await handshake.finish(reply);
        if (handshake.pairing !== undefined) {
          confirming = true;
          armWatchdog(E2E_CONFIRM_TIMEOUT_MS);
          const confirmId: string = newPeerId(this.crypto);
          const confirmFrame: Frame = await ClientHandshake.confirmFrame(established, confirmId);
          await writer.send(confirmFrame);
          const confirmReply: Frame = await this.receiveAnswer(confirmId, socket, writer);
          ClientHandshake.finishConfirm(confirmReply);
          this.paired = true;
        }
        session = established;
        e2eHandshaking = false;
      }

      if (this.closed) {
        throw new MeshCallError(ErrorCodes.UNAVAILABLE, "Client is closed", false);
      }
      if (watchdogId !== null) {
        clearTimer(watchdogId);
        watchdogId = null;
      }
      this.install(new ActiveConnection(url, socket, writer, session));
    } catch (err) {
      if (watchdogId !== null) {
        clearTimer(watchdogId);
        watchdogId = null;
      }
      let failure: MeshCallError = timedOut
        ? new MeshCallError(
            ErrorCodes.DEADLINE_EXCEEDED,
            confirming ? "End-to-end pairing confirmation timed out" : "MeshCall handshake timed out",
            false,
          )
        : this.classifyConnectError(err instanceof Error ? err : new Error(String(err)));
      if (e2eHandshaking && failure.reason !== "e2e_handshake_failed" && failure.reason !== "pairing_unknown") {
        failure = failure.withDetail("stage", JsonValue.fromString("e2e_handshake"));
      }
      if (failure.code === ErrorCodes.UNAUTHENTICATED && failure.source === "router" && this.options.credentialSource === undefined) {
        this.refused = failure;
      }
      writer.close(failure);
      socket.close(1000, "");
      throw failure;
    }
  }

  private async receiveAnswer(callId: string, socket: MeshCallWebSocket, writer: FrameWriter): Promise<Frame> {
    while (true) {
      const frame: Frame = await this.receiveHandshakeFrame(socket, writer);
      if (frame.callId === callId) {
        return frame;
      }
    }
  }

  private async receiveHandshakeFrame(socket: MeshCallWebSocket, writer: FrameWriter): Promise<Frame> {
    while (true) {
      const text: string = await socket.receive();
      let frame: Frame;
      try {
        frame = Frame.decode(text);
      } catch (err) {
        const msg: string = err instanceof FrameDecodeError ? err.message : "Invalid MeshCall frame";
        throw MeshCallError.protocolViolation(msg);
      }
      if (frame.kind === "ping") {
        const pongFields: JsonObject = new Map<string, JsonValue>();
        const nonce: JsonValue | undefined = frame.get("nonce");
        pongFields.set("nonce", nonce !== undefined ? nonce : JsonValue.fromString(""));
        writer.enqueue(new Frame("pong", pongFields));
        continue;
      }
      if (frame.kind === "pong") {
        continue;
      }
      return frame;
    }
  }

  private classifyConnectError(err: Error): MeshCallError {
    if (err instanceof MeshCallError) {
      return err;
    }
    if (err instanceof SocketClosed) {
      if (err.httpStatus !== undefined) {
        const mapped: MeshCallError | null = handshakeError(err.httpStatus, err.reason);
        if (mapped !== null) {
          return mapped;
        }
        return new MeshCallError(
          ErrorCodes.UNAVAILABLE,
          "Unexpected server response: " + err.httpStatus.toString(),
          true,
        );
      }
      const mappedClose: MeshCallError | null = closeError(err.code, err.reason);
      if (mappedClose !== null) {
        return mappedClose;
      }
      return new MeshCallError(
        ErrorCodes.UNAVAILABLE,
        "Could not connect: " + (err.underlying ?? "connection closed"),
        true,
      );
    }
    const msg: string = err instanceof Error ? err.message : String(err);
    return new MeshCallError(ErrorCodes.UNAVAILABLE, "Could not connect: " + msg, true);
  }

  private install(conn: ActiveConnection): void {
    this.connection = conn;
    this.runReader(conn);
    this.schedulePing(conn);
    this.startEndpointsRefresh(conn);
  }

  private async runReader(conn: ActiveConnection): Promise<void> {
    while (!conn.stopped) {
      try {
        const text: string = await conn.socket.receive();
        await this.handleMessage(text, conn);
      } catch (err) {
        const error: Error = err instanceof Error ? err : new Error(String(err));
        this.connectionLost(conn, connectionError(error));
        return;
      }
    }
  }

  private startEndpointsRefresh(conn: ActiveConnection): void {
    const runOnce = async (): Promise<void> => {
      if (this.connection !== conn || this.closed || conn.stopped) {
        return;
      }
      const nextMs: number | null = await this.refreshEndpointsOnce(conn);
      if (nextMs === null || this.connection !== conn || this.closed || conn.stopped) {
        return;
      }
      conn.endpointsTimerId = setTimer(nextMs, () => {
        conn.endpointsTimerId = null;
        runOnce();
      });
    };
    runOnce();
  }

  private async refreshEndpointsOnce(conn: ActiveConnection): Promise<number | null> {
    if (this.connection !== conn || this.closed) {
      return null;
    }
    let frame: Frame;
    try {
      frame = await this.callInternal(conn, ENDPOINTS_SERVICE, "list", JsonValue.emptyObject());
    } catch (_err) {
      return null;
    }
    if (this.connection !== conn || this.closed) {
      return null;
    }
    if (frame.kind === "call.error") {
      const code: string | undefined = frame.get("error")?.asObject()?.get("code")?.asString();
      if (code === ErrorCodes.METHOD_NOT_FOUND) {
        return null;
      }
      return 5000;
    }
    if (frame.kind === "call.result") {
      const filtered: DiscoveredEndpoints | null = filterDiscoveredEndpoints(conn.endpoint, frame.payload);
      if (filtered !== null) {
        this.discoveredOther = filtered.others;
        return filtered.refreshAfterMs;
      }
    }
    return 60000;
  }

  private async callInternal(
    conn: ActiveConnection,
    service: string,
    method: string,
    payload: JsonValue,
  ): Promise<Frame> {
    if (this.connection !== conn) {
      throw new MeshCallError(ErrorCodes.UNAVAILABLE, "Client is not connected", true);
    }
    const callId: string = newPeerId(this.crypto);
    const promise = new OneShotPromise<Frame>();
    this.internalCalls.set(callId, promise);
    const timerId: number = setTimer(5000, () => {
      this.failInternal(callId, new MeshCallError(ErrorCodes.DEADLINE_EXCEEDED, "Endpoints request timed out", false));
    });
    try {
      const fields: JsonObject = new Map<string, JsonValue>();
      fields.set("call_id", JsonValue.fromString(callId));
      fields.set("service", JsonValue.fromString(service));
      fields.set("method", JsonValue.fromString(method));
      fields.set("payload", payload);
      fields.set("timeout_ms", JsonValue.fromNumber(5000));
      await conn.writer.enqueue(new Frame("call.open", fields));
      return await promise.wait();
    } catch (err) {
      const error: Error = err instanceof Error ? err : new Error(String(err));
      this.failInternal(callId, error);
      throw error;
    } finally {
      clearTimer(timerId);
      this.internalCalls.delete(callId);
    }
  }

  private failInternal(callId: string, err: Error): void {
    const p: OneShotPromise<Frame> | undefined = this.internalCalls.get(callId);
    if (p !== undefined) {
      this.internalCalls.delete(callId);
      p.reject(err);
    }
  }

  private async connectWithin(budgetMs: number | undefined, cancelToken?: CallCancelToken): Promise<void> {
    if (this.connection !== null) {
      return;
    }
    if (cancelToken !== undefined && cancelToken.isCancelled) {
      throw MeshCallError.callCancelled();
    }
    return new Promise<void>((resolve: () => void, reject: (e: Error) => void) => {
      let settled: boolean = false;
      let timerId: number | null = null;
      let unsub: (() => void) | null = null;

      const finish = (err?: Error): void => {
        if (settled) {
          return;
        }
        settled = true;
        if (timerId !== null) {
          clearTimer(timerId);
          timerId = null;
        }
        if (unsub !== null) {
          unsub();
          unsub = null;
        }
        if (err !== undefined) {
          reject(err);
        } else {
          resolve();
        }
      };

      if (budgetMs !== undefined) {
        timerId = setTimer(Math.max(0, budgetMs), () => {
          finish(MeshCallError.localDeadline(false));
        });
      }
      if (cancelToken !== undefined) {
        unsub = cancelToken.onCancel(() => {
          finish(MeshCallError.callCancelled());
        });
      }

      this.connect().then(
        () => finish(),
        (err: Object | null | undefined) => finish(err instanceof Error ? err : new Error(String(err))),
      );
    });
  }

  private connectionLost(conn: ActiveConnection, err: MeshCallError): void {
    if (this.connection !== conn) {
      return;
    }
    this.connection = null;
    conn.stopped = true;
    this.stopLiveness(conn, false);
    conn.writer.close(err);
    if (err.code === ErrorCodes.UNAUTHENTICATED && this.options.credentialSource === undefined) {
      this.refused = err;
    }
    this.rejectAll(err);
    this.sealedCalls.clear();
    if (this.endpoints.length > 1) {
      this.cursor = (this.cursor + 1) % this.endpoints.length;
    }
  }

  private resetConnection(): void {
    const conn: ActiveConnection | null = this.connection;
    if (conn === null) {
      return;
    }
    this.connectionLost(conn, new MeshCallError(ErrorCodes.UNAVAILABLE, "End-to-end session reset", true));
    conn.socket.close(1000, "e2e session reset");
  }

  public close(): void {
    this.closed = true;
    const conn: ActiveConnection | null = this.connection;
    if (conn !== null) {
      this.connectionLost(conn, new MeshCallError(ErrorCodes.UNAVAILABLE, "Client is closed", false));
      conn.socket.close(1000, "client closed");
    }
    this.rejectAll(new MeshCallError(ErrorCodes.UNAVAILABLE, "Client is closed", false));
  }

  // Keepalive & foreground checkConnection

  private schedulePing(conn: ActiveConnection): void {
    if (this.options.pingIntervalMs === null || conn.pingTimerId !== null || this.connection !== conn) {
      return;
    }
    conn.pingTimerId = setTimer(this.options.pingIntervalMs, () => {
      conn.pingTimerId = null;
      this.sendPing(conn, undefined);
    });
  }

  private sendPing(conn: ActiveConnection, timeoutMs?: number): void {
    if (conn.pingTimerId !== null) {
      clearTimer(conn.pingTimerId);
      conn.pingTimerId = null;
    }
    if (this.connection !== conn || conn.pendingNonce !== null) {
      return;
    }
    const nonce: string = newPeerId(this.crypto);
    conn.pendingNonce = nonce;
    const waitMs: number = timeoutMs !== undefined ? timeoutMs : this.options.pingTimeoutMs;
    conn.pongTimerId = setTimer(waitMs, () => {
      conn.pongTimerId = null;
      this.keepaliveFailed(conn, "keepalive timeout");
    });
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("nonce", JsonValue.fromString(nonce));
    conn.writer.enqueue(new Frame("ping", fields)).catch(() => {
      this.keepaliveFailed(conn, "keepalive send failed");
    });
  }

  private receivePong(conn: ActiveConnection, nonce?: string): void {
    if (nonce === undefined || nonce !== conn.pendingNonce) {
      return;
    }
    conn.pendingNonce = null;
    if (conn.pongTimerId !== null) {
      clearTimer(conn.pongTimerId);
      conn.pongTimerId = null;
    }
    const probes: Array<(alive: boolean) => void> = conn.probes;
    conn.probes = [];
    for (let i = 0; i < probes.length; i++) {
      probes[i](true);
    }
    this.schedulePing(conn);
  }

  private keepaliveFailed(conn: ActiveConnection, reason: string): void {
    if (this.connection !== conn) {
      return;
    }
    this.connectionLost(conn, MeshCallError.lost("Connection was lost: " + reason));
    conn.socket.close(1001, reason);
  }

  private stopLiveness(conn: ActiveConnection, alive: boolean): void {
    if (conn.pingTimerId !== null) {
      clearTimer(conn.pingTimerId);
      conn.pingTimerId = null;
    }
    if (conn.pongTimerId !== null) {
      clearTimer(conn.pongTimerId);
      conn.pongTimerId = null;
    }
    if (conn.endpointsTimerId !== null) {
      clearTimer(conn.endpointsTimerId);
      conn.endpointsTimerId = null;
    }
    const probes: Array<(alive: boolean) => void> = conn.probes;
    conn.probes = [];
    for (let i = 0; i < probes.length; i++) {
      probes[i](alive);
    }
  }

  public async checkConnection(timeoutMs: number = 3000): Promise<boolean> {
    const conn: ActiveConnection | null = this.connection;
    if (conn === null) {
      return false;
    }
    if (conn.pendingNonce === null) {
      this.sendPing(conn, Math.min(timeoutMs, this.options.pingTimeoutMs));
    }
    if (this.connection !== conn) {
      return false;
    }
    return new Promise<boolean>((resolve: (alive: boolean) => void) => {
      conn.probes.push(resolve);
    });
  }

  // Inbound frame routing

  private async handleMessage(text: string, conn: ActiveConnection): Promise<void> {
    if (this.connection !== conn) {
      return;
    }
    let frame: Frame;
    try {
      frame = Frame.decode(text);
    } catch (err) {
      const decodeErr: FrameDecodeError | null = err instanceof FrameDecodeError ? err : null;
      const msg: string = decodeErr !== null ? decodeErr.message : "Invalid MeshCall frame";
      if (
        decodeErr !== null &&
        decodeErr.callId !== undefined &&
        (this.calls.has(decodeErr.callId) || this.streams.has(decodeErr.callId))
      ) {
        const failure: MeshCallError = MeshCallError.protocolViolation(msg);
        this.rejectPending(decodeErr.callId, failure);
        const st: StreamState | undefined = this.streams.get(decodeErr.callId);
        if (st !== undefined) {
          this.failStream(st, failure);
        }
        return;
      }
      this.connectionLost(conn, MeshCallError.protocolViolation(msg));
      conn.socket.close(1002, "Invalid MeshCall frame");
      return;
    }

    if (frame.kind === "ping") {
      const pongFields: JsonObject = new Map<string, JsonValue>();
      const nonce: JsonValue | undefined = frame.get("nonce");
      pongFields.set("nonce", nonce !== undefined ? nonce : JsonValue.fromString(""));
      conn.writer.enqueue(new Frame("pong", pongFields));
      return;
    }
    if (frame.kind === "pong") {
      this.receivePong(conn, frame.get("nonce")?.asString());
      return;
    }

    const callId: string | undefined = frame.callId;
    if (conn.e2e !== null && callId !== undefined) {
      const sealed: SealedCall | undefined = this.sealedCalls.get(callId);
      if (sealed !== undefined) {
        let opened: Frame;
        try {
          opened = await sealed.open(frame);
        } catch (err) {
          const msg: string = err instanceof Error ? err.message : String(err);
          const failure: MeshCallError = MeshCallError.detailed(
            ErrorCodes.UNAUTHENTICATED,
            "Sealed frame rejected: " + msg,
            "client",
            "e2e_frame_rejected",
            false,
          );
          this.cancelPending(callId, failure, "e2e_frame_rejected");
          const st: StreamState | undefined = this.streams.get(callId);
          if (st !== undefined) {
            this.abortStream(st, failure, "e2e_frame_rejected");
          }
          return;
        }
        if (this.connection !== conn) {
          return;
        }
        this.route(opened);
        if (opened.kind === "call.error") {
          const reason: string | undefined = opened.get("error")?.asObject()?.get("details")?.asObject()?.get("reason")?.asString();
          if (reason === "e2e_session_unknown") {
            this.resetConnection();
          }
        }
        return;
      }
    }

    this.route(frame);
  }

  private route(frame: Frame): void {
    const callId: string | undefined = frame.callId;
    if (callId === undefined) {
      return;
    }
    if (frame.kind === "call.result" || frame.kind === "call.error") {
      const internal: OneShotPromise<Frame> | undefined = this.internalCalls.get(callId);
      if (internal !== undefined) {
        this.internalCalls.delete(callId);
        internal.resolve(frame);
        return;
      }
    }
    if (frame.kind === "stream.window") {
      this.receiveWindow(frame, callId);
    } else if (frame.kind === "stream.item") {
      this.receiveItem(frame, callId);
    } else if (frame.kind === "stream.end") {
      this.receiveEnd(frame, callId);
    } else if (frame.kind === "call.result") {
      this.receiveResult(frame, callId);
    } else if (frame.kind === "call.error") {
      this.receiveError(frame, callId);
    }
  }

  private receiveWindow(frame: Frame, callId: string): void {
    const credit: number = frame.get("credit")?.asInt() ?? 0;
    const pending: PendingCall | undefined = this.calls.get(callId);
    if (pending !== undefined) {
      if (frame.direction !== "client" || pending.input === null) {
        this.rejectPending(callId, MeshCallError.protocolViolation("Invalid input stream window"));
        return;
      }
      try {
        pending.input.credit.grant(credit);
      } catch (err) {
        this.rejectPending(callId, err instanceof Error ? err : new Error(String(err)));
      }
      return;
    }
    const stream: StreamState | undefined = this.streams.get(callId);
    if (stream === undefined) {
      return;
    }
    if (stream.input === null || frame.direction !== "client") {
      this.failStream(stream, MeshCallError.protocolViolation("Unexpected output stream window"));
      return;
    }
    try {
      stream.input.credit.grant(credit);
    } catch (err) {
      this.failStream(stream, err instanceof Error ? err : new Error(String(err)));
    }
  }

  private receiveItem(frame: Frame, callId: string): void {
    const stream: StreamState | undefined = this.streams.get(callId);
    if (stream === undefined) {
      if (this.calls.has(callId)) {
        this.rejectPending(callId, MeshCallError.protocolViolation("Unexpected output stream item"));
      }
      return;
    }
    if (stream.terminal || frame.direction !== "server") {
      this.failStream(stream, MeshCallError.protocolViolation("Invalid output stream item"));
      return;
    }
    if (stream.ended || stream.allowance <= 0) {
      this.failStream(stream, MeshCallError.protocolViolation("Output stream exceeded granted credit"));
      return;
    }
    const seq: number = frame.get("sequence")?.asInt() ?? -1;
    if (seq !== stream.expectedSequence) {
      this.failStream(
        stream,
        MeshCallError.protocolViolation(
          "Expected server sequence " + stream.expectedSequence.toString() + ", got " + seq.toString(),
        ),
      );
      return;
    }
    stream.allowance--;
    stream.expectedSequence++;
    this.armIdle(stream);
    stream.push(frame.payload);
  }

  private receiveEnd(frame: Frame, callId: string): void {
    const stream: StreamState | undefined = this.streams.get(callId);
    if (stream === undefined) {
      if (this.calls.has(callId)) {
        this.rejectPending(callId, MeshCallError.protocolViolation("Unexpected output stream end"));
      }
      return;
    }
    if (stream.terminal || frame.direction !== "server" || stream.ended) {
      this.failStream(stream, MeshCallError.protocolViolation("Invalid output stream end"));
      return;
    }
    stream.ended = true;
    this.armIdle(stream);
  }

  private receiveResult(frame: Frame, callId: string): void {
    const stream: StreamState | undefined = this.streams.get(callId);
    if (stream !== undefined) {
      if (stream.terminal) {
        return;
      }
      if (!stream.ended) {
        this.failStream(stream, MeshCallError.protocolViolation("Server result arrived before output stream end"));
        return;
      }
      stream.terminal = true;
      stream.trailers = frame.metadata;
      this.cleanupStream(stream);
      stream.finishOk();
      return;
    }
    const pending: PendingCall | null = this.takePending(callId, MeshCallError.callCancelled("Call is complete"));
    if (pending === null) {
      return;
    }
    pending.trailers = frame.metadata;
    pending.promise.resolve(frame.payload);
  }

  private receiveError(frame: Frame, callId: string): void {
    const errObj: JsonObject = frame.get("error")?.asObject() ?? new Map<string, JsonValue>();
    const code: string = errObj.get("code")?.asString() ?? ErrorCodes.INTERNAL;
    const message: string = errObj.get("message")?.asString() ?? "";
    const retryable: boolean = errObj.get("retryable")?.asBool() ?? false;
    const details: JsonObject | undefined = errObj.get("details")?.asObject();
    const error = new MeshCallError(code, message, retryable, details);

    const stream: StreamState | undefined = this.streams.get(callId);
    if (stream !== undefined) {
      this.failStream(stream, error, frame.metadata);
      return;
    }
    const pending: PendingCall | null = this.takePending(callId, error);
    if (pending === null) {
      return;
    }
    pending.trailers = frame.metadata;
    pending.promise.reject(error);
  }

  // Outbound frame sending (strictly serialized for E2E counter ordering)

  private async sendFrame(frame: Frame): Promise<void> {
    const conn: ActiveConnection | null = this.connection;
    if (conn === null) {
      throw new MeshCallError(ErrorCodes.UNAVAILABLE, "Client is not connected", true);
    }
    if (conn.e2e === null) {
      await conn.writer.enqueue(frame);
      return;
    }
    const callId: string | undefined = frame.callId;
    const sealed: SealedCall | undefined = callId !== undefined ? this.sealedCalls.get(callId) : undefined;
    if (sealed === undefined) {
      const service: string = frame.get("service")?.asString() ?? "";
      if (
        frame.kind === "stream.item" ||
        (frame.kind === "call.open" && !service.startsWith(ROUTER_SERVICE_PREFIX))
      ) {
        throw MeshCallError.callCancelled("Call is closed");
      }
      await conn.writer.enqueue(frame);
      return;
    }
    // Serialize async AES-GCM sealing + writer.enqueue so counters leave in exact order.
    const prev: Promise<void> = conn.sealChain;
    let release: () => void = () => {};
    conn.sealChain = new Promise<void>((res: () => void) => {
      release = res;
    });
    await prev;
    let sendPromise: Promise<void>;
    try {
      const sealedFrame: Frame = await sealed.seal(frame);
      sendPromise = conn.writer.enqueue(sealedFrame);
    } finally {
      release();
    }
    await sendPromise;
  }

  private sendBestEffort(frame: Frame): void {
    this.sendFrame(frame).catch(() => {});
  }

  private buildOpenFrame(
    callId: string,
    service: string,
    method: string,
    request: JsonValue,
    options: CallOptions,
  ): Frame {
    const conn: ActiveConnection | null = this.connection;
    if (conn !== null && conn.e2e !== null && !service.startsWith(ROUTER_SERVICE_PREFIX)) {
      this.sealedCalls.set(callId, new SealedCall(conn.e2e, service, method));
    }
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(callId));
    fields.set("service", JsonValue.fromString(service));
    fields.set("method", JsonValue.fromString(method));
    fields.set("payload", request);
    if (options.timeoutMs !== undefined) {
      fields.set("timeout_ms", JsonValue.fromNumber(Math.max(1, Math.round(options.timeoutMs))));
    }
    if (options.instance !== undefined) {
      fields.set("instance_id", JsonValue.fromString(options.instance));
    }
    if (options.idleTimeoutMs !== undefined) {
      fields.set("idle_timeout_ms", JsonValue.fromNumber(Math.max(1, Math.round(options.idleTimeoutMs))));
    }
    if (options.metadata.size > 0) {
      const metaObj: JsonObject = new Map<string, JsonValue>();
      options.metadata.forEach((v: string, k: string) => {
        metaObj.set(k, JsonValue.fromString(v));
      });
      fields.set("metadata", JsonValue.fromObject(metaObj));
    }
    if (options.idempotencyKey !== undefined) {
      fields.set("idempotency_key", JsonValue.fromString(options.idempotencyKey));
    }
    return new Frame("call.open", fields);
  }

  private localBudgetMs(options: CallOptions, startMs: number): number | undefined {
    if (options.timeoutMs === undefined) {
      return undefined;
    }
    const grace: number =
      this.options.deadlineGraceMs !== undefined
        ? this.options.deadlineGraceMs
        : clientDeadlineGraceMs(options.timeoutMs);
    return Math.max(0, options.timeoutMs + grace - (Date.now() - startMs));
  }

  // Unary & client-stream calls

  public async openCall(
    service: string,
    method: string,
    request: JsonValue,
    options: CallOptions,
    hasInput: boolean,
  ): Promise<PendingCall> {
    validateMetadata(options.metadata);
    const startMs: number = Date.now();
    await this.connectWithin(this.localBudgetMs(options, startMs), options.cancelToken);
    if (options.cancelToken !== undefined && options.cancelToken.isCancelled) {
      throw MeshCallError.callCancelled();
    }
    const callId: string = newPeerId(this.crypto);
    const pending = new PendingCall(callId, hasInput);
    const budget: number | undefined = this.localBudgetMs(options, startMs);
    if (budget !== undefined) {
      pending.timerId = setTimer(budget, () => {
        pending.timerId = null;
        this.cancelPending(callId, MeshCallError.localDeadline(false), "deadline_exceeded");
      });
    }
    if (options.cancelToken !== undefined) {
      pending.cancelUnsub = options.cancelToken.onCancel(() => {
        this.cancelPending(callId, MeshCallError.callCancelled(), "caller_cancelled");
      });
    }
    this.calls.set(callId, pending);
    try {
      await this.sendFrame(this.buildOpenFrame(callId, service, method, request, options));
    } catch (err) {
      this.rejectPending(callId, err instanceof Error ? err : new Error(String(err)));
    }
    return pending;
  }

  public awaitResult(pending: PendingCall): Promise<JsonValue> {
    return pending.promise.wait();
  }

  public async sendPendingInput(pending: PendingCall, item: JsonValue): Promise<void> {
    if (pending.input === null || pending.closed) {
      throw MeshCallError.callCancelled("Call is closed");
    }
    await pending.input.credit.acquire();
    if (pending.closed) {
      throw MeshCallError.callCancelled("Call is closed");
    }
    const seq: number = pending.input.sequence;
    pending.input.sequence++;
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(pending.callId));
    fields.set("direction", JsonValue.fromString("client"));
    fields.set("sequence", JsonValue.fromNumber(seq));
    fields.set("payload", item);
    try {
      await this.sendFrame(new Frame("stream.item", fields));
    } catch (err) {
      if (err instanceof MeshCallError && err.isFrameTooLarge) {
        this.cancelPending(pending.callId, err, "frame_too_large");
      }
      throw err instanceof Error ? err : new Error(String(err));
    }
  }

  public closePendingInput(pending: PendingCall): void {
    if (pending.input === null || pending.closed || pending.input.closed) {
      return;
    }
    pending.input.closed = true;
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(pending.callId));
    fields.set("direction", JsonValue.fromString("client"));
    this.sendBestEffort(new Frame("stream.end", fields));
  }

  public cancelCall(pending: PendingCall, err: Error, reason: string): void {
    this.cancelPending(pending.callId, err, reason);
  }

  private cancelPending(callId: string, err: Error, reason: string): void {
    const pending: PendingCall | null = this.takePending(callId, err);
    if (pending === null) {
      return;
    }
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(callId));
    fields.set("reason", JsonValue.fromString(reason));
    this.sendBestEffort(new Frame("call.cancel", fields));
    pending.promise.reject(err);
  }

  private rejectPending(callId: string, err: Error): void {
    const pending: PendingCall | null = this.takePending(callId, err);
    if (pending !== null) {
      pending.promise.reject(err);
    }
  }

  private takePending(callId: string, closingErr: Error): PendingCall | null {
    const pending: PendingCall | undefined = this.calls.get(callId);
    if (pending === undefined) {
      return null;
    }
    this.calls.delete(callId);
    this.sealedCalls.delete(callId);
    pending.closed = true;
    if (pending.input !== null) {
      pending.input.credit.close(closingErr);
    }
    if (pending.timerId !== null) {
      clearTimer(pending.timerId);
      pending.timerId = null;
    }
    if (pending.cancelUnsub !== null) {
      pending.cancelUnsub();
      pending.cancelUnsub = null;
    }
    return pending;
  }

  private rejectAll(err: Error): void {
    const callIds: Array<string> = Array.from(this.calls.keys());
    for (let i = 0; i < callIds.length; i++) {
      this.rejectPending(callIds[i], err);
    }
    const streamList: Array<StreamState> = Array.from(this.streams.values());
    for (let i = 0; i < streamList.length; i++) {
      this.failStream(streamList[i], err);
    }
    const internalIds: Array<string> = Array.from(this.internalCalls.keys());
    for (let i = 0; i < internalIds.length; i++) {
      this.failInternal(internalIds[i], err);
    }
  }

  // Server streams & duplex calls

  public async openStream(
    service: string,
    method: string,
    request: JsonValue,
    options: CallOptions,
    duplex: boolean,
  ): Promise<StreamState> {
    validateMetadata(options.metadata);
    const startMs: number = Date.now();
    await this.connectWithin(this.localBudgetMs(options, startMs), options.cancelToken);
    if (options.cancelToken !== undefined && options.cancelToken.isCancelled) {
      throw MeshCallError.callCancelled();
    }
    const callId: string = newPeerId(this.crypto);
    const stream = new StreamState(callId, duplex);
    this.streams.set(callId, stream);
    try {
      await this.sendFrame(this.buildOpenFrame(callId, service, method, request, options));
      stream.allowance += INITIAL_STREAM_CREDIT;
      const winFields: JsonObject = new Map<string, JsonValue>();
      winFields.set("call_id", JsonValue.fromString(callId));
      winFields.set("direction", JsonValue.fromString("server"));
      winFields.set("credit", JsonValue.fromNumber(INITIAL_STREAM_CREDIT));
      await this.sendFrame(new Frame("stream.window", winFields));
    } catch (err) {
      const error: Error = err instanceof Error ? err : new Error(String(err));
      this.failStream(stream, error);
      throw error;
    }
    const budget: number | undefined = this.localBudgetMs(options, startMs);
    if (budget !== undefined) {
      stream.timerId = setTimer(budget, () => {
        stream.timerId = null;
        this.abortStream(stream, MeshCallError.localDeadline(false), "deadline_exceeded");
      });
    }
    if (options.cancelToken !== undefined) {
      stream.cancelUnsub = options.cancelToken.onCancel(() => {
        this.abortStream(stream, MeshCallError.callCancelled(), "caller_cancelled");
      });
    }
    stream.idleTimeoutMs = options.idleTimeoutMs;
    this.armIdle(stream);
    return stream;
  }

  public async nextStreamItem(stream: StreamState): Promise<JsonValue | null> {
    const item: JsonValue | null = await stream.next();
    if (item !== null && !stream.ended && !stream.terminal) {
      stream.allowance++;
      const fields: JsonObject = new Map<string, JsonValue>();
      fields.set("call_id", JsonValue.fromString(stream.callId));
      fields.set("direction", JsonValue.fromString("server"));
      fields.set("credit", JsonValue.fromNumber(1));
      try {
        await this.sendFrame(new Frame("stream.window", fields));
      } catch (err) {
        const error: Error = err instanceof Error ? err : new Error(String(err));
        this.abortStream(stream, error, "window_send_failed");
        throw error;
      }
    }
    return item;
  }

  public async sendStreamInput(stream: StreamState, item: JsonValue): Promise<void> {
    if (stream.input === null) {
      throw MeshCallError.protocolViolation("Call has no input stream");
    }
    if (stream.input.closed) {
      throw MeshCallError.protocolViolation("Input stream is closed");
    }
    await stream.input.credit.acquire();
    if (stream.terminal) {
      throw MeshCallError.callCancelled("Call is closed");
    }
    const seq: number = stream.input.sequence;
    stream.input.sequence++;
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(stream.callId));
    fields.set("direction", JsonValue.fromString("client"));
    fields.set("sequence", JsonValue.fromNumber(seq));
    fields.set("payload", item);
    try {
      await this.sendFrame(new Frame("stream.item", fields));
    } catch (err) {
      if (err instanceof MeshCallError && err.isFrameTooLarge) {
        this.abortStream(stream, err, "frame_too_large");
      }
      throw err instanceof Error ? err : new Error(String(err));
    }
  }

  public async closeStreamInput(stream: StreamState): Promise<void> {
    if (stream.input === null) {
      throw MeshCallError.protocolViolation("Call has no input stream");
    }
    if (stream.input.closed || stream.terminal) {
      return;
    }
    stream.input.closed = true;
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(stream.callId));
    fields.set("direction", JsonValue.fromString("client"));
    await this.sendFrame(new Frame("stream.end", fields));
  }

  public cancelStream(stream: StreamState, reason: string): void {
    if (stream.terminal) {
      return;
    }
    stream.terminal = true;
    this.cleanupStream(stream);
    stream.finishOk();
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(stream.callId));
    fields.set("reason", JsonValue.fromString(reason));
    this.sendBestEffort(new Frame("call.cancel", fields));
  }

  public abortStream(stream: StreamState, err: Error, reason: string): void {
    if (stream.terminal) {
      return;
    }
    stream.terminal = true;
    this.cleanupStream(stream);
    stream.finishErr(err);
    const fields: JsonObject = new Map<string, JsonValue>();
    fields.set("call_id", JsonValue.fromString(stream.callId));
    fields.set("reason", JsonValue.fromString(reason));
    this.sendBestEffort(new Frame("call.cancel", fields));
  }

  private failStream(stream: StreamState, err: Error, trailers?: Map<string, string>): void {
    if (stream.terminal) {
      return;
    }
    stream.terminal = true;
    if (trailers !== undefined) {
      stream.trailers = trailers;
    }
    this.cleanupStream(stream);
    stream.finishErr(err);
  }

  private armIdle(stream: StreamState): void {
    if (stream.idleTimerId !== null) {
      clearTimer(stream.idleTimerId);
      stream.idleTimerId = null;
    }
    if (stream.idleTimeoutMs === undefined || stream.ended || stream.terminal) {
      return;
    }
    stream.idleTimerId = setTimer(stream.idleTimeoutMs, () => {
      stream.idleTimerId = null;
      this.abortStream(stream, MeshCallError.localDeadline(true), "deadline_exceeded");
    });
  }

  private cleanupStream(stream: StreamState): void {
    if (stream.input !== null) {
      stream.input.credit.close(MeshCallError.callCancelled("Call is closed"));
    }
    if (stream.timerId !== null) {
      clearTimer(stream.timerId);
      stream.timerId = null;
    }
    if (stream.idleTimerId !== null) {
      clearTimer(stream.idleTimerId);
      stream.idleTimerId = null;
    }
    if (stream.cancelUnsub !== null) {
      stream.cancelUnsub();
      stream.cancelUnsub = null;
    }
    this.streams.delete(stream.callId);
    this.sealedCalls.delete(stream.callId);
  }

  public static isLostSession(err: Error): boolean {
    return err instanceof MeshCallError && err.code === ErrorCodes.UNAUTHENTICATED && err.reason === "e2e_session_unknown";
  }
}

export function sleepMs(ms: number): Promise<void> {
  return new Promise<void>((resolve: () => void) => {
    setTimer(ms, resolve);
  });
}

function setTimer(ms: number, fn: () => void): number {
  return setTimeout(fn, ms) as number;
}

function clearTimer(id: number): void {
  clearTimeout(id);
}
