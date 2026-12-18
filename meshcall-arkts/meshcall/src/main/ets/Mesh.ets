import { ClientCore, PendingCall, sleepMs, StreamState } from "./ClientCore";
import { MeshCallCrypto } from "./Crypto";
import { E2EIdentity } from "./E2E";
import { ConfigurationError, ErrorCodes, MeshCallError } from "./Errors";
import { decodeReceived, JsonCodec, JsonValue } from "./JsonValue";
import {
  CallOptions,
  ClientCallInfo,
  ClientInterceptor,
  CredentialSource,
  CredentialSourceKind,
  DuplexCallOptions,
  MeshOptions,
  RetryPolicy,
  Router,
  RouterCredentials,
  StreamShape,
  TunnelGrant,
} from "./Options";
import { ClientInputSource, DuplexCall, ServerStream } from "./Streams";
import { WebSocketFactory } from "./Transport";
import { BuiltinUnaryInvoker, RegistryClient, RouterAuthClient, TunnelsClient } from "./Tunnels";

/** Platform provider registry set by Index.ets on HarmonyOS or by test harnesses. */
let defaultCryptoProvider: MeshCallCrypto | null = null;
let defaultSocketFactoryProvider: WebSocketFactory | null = null;

export function registerDefaultPlatform(crypto: MeshCallCrypto, socketFactory: WebSocketFactory): void {
  defaultCryptoProvider = crypto;
  defaultSocketFactoryProvider = socketFactory;
}

/** Interface called by generated ArkTS clients; Mesh implements it. */
export interface MeshCallRpc extends BuiltinUnaryInvoker {
  unary<Req, Res>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    responseCodec: JsonCodec<Res>,
    options?: CallOptions,
  ): Promise<Res>;

  serverStream<Req, Out>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    outputCodec: JsonCodec<Out>,
    options?: CallOptions,
  ): Promise<ServerStream<Out>>;

  clientStream<Req, In, Res>(
    service: string,
    method: string,
    request: Req,
    items: Array<In> | ClientInputSource<In>,
    requestCodec: JsonCodec<Req>,
    inputCodec: JsonCodec<In>,
    responseCodec: JsonCodec<Res>,
    options?: CallOptions,
  ): Promise<Res>;

  duplex<Req, In, Out>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    inputCodec: JsonCodec<In>,
    outputCodec: JsonCodec<Out>,
    options?: DuplexCallOptions,
  ): Promise<DuplexCall<In, Out>>;

  withOptions(options: CallOptions): MeshCallRpc;
}

/**
 * A MeshCall client connected to a Router. One Mesh holds one WebSocket,
 * opened lazily on the first call and re-opened lazily after connection loss.
 */
export class Mesh implements MeshCallRpc {
  public readonly core: ClientCore;
  private readonly defaults: CallOptions;
  private readonly owner: boolean;

  private constructor(core: ClientCore, defaults: CallOptions, owner: boolean) {
    this.core = core;
    this.defaults = defaults;
    this.owner = owner;
  }

  public static create(router: Router, options?: MeshOptions): Mesh {
    const opts: MeshOptions = options !== undefined ? options.clone() : new MeshOptions();
    const crypto: MeshCallCrypto | null = opts.crypto !== undefined ? opts.crypto : defaultCryptoProvider;
    const factory: WebSocketFactory | null =
      opts.webSocketFactory !== undefined ? opts.webSocketFactory : defaultSocketFactoryProvider;
    if (crypto === null) {
      throw new ConfigurationError("No MeshCallCrypto provider registered or supplied in MeshOptions.crypto");
    }
    if (factory === null) {
      throw new ConfigurationError(
        "No WebSocketFactory provider registered or supplied in MeshOptions.webSocketFactory",
      );
    }
    const core = new ClientCore(router.urls, opts, crypto, factory);
    return new Mesh(core, opts.callOptions, true);
  }

  /** Creates a Mesh connected through a TunnelGrant (optionally with E2EIdentity). */
  public static fromTunnel(grant: TunnelGrant, identity?: E2EIdentity, options?: MeshOptions): Mesh {
    if (!grant.credential.startsWith("mtun_") || /\s/.test(grant.credential)) {
      throw new ConfigurationError(
        "A tunnel credential starts with 'mtun_'; it is the credential the issuer returned",
      );
    }
    const opts: MeshOptions = options !== undefined ? options.clone() : new MeshOptions();
    opts.credentials = RouterCredentials.bearer(grant.credential);
    opts.e2eKey = grant.e2eKey;
    if (identity !== undefined) {
      opts.e2eIdentity = identity;
    }
    return Mesh.create(Router.fromUrl(grant.routerUrl), opts);
  }

  /** Creates a Mesh whose tunnel credential is fetched dynamically from a CredentialSource. */
  public static fromTunnelSource(
    router: Router,
    source: CredentialSource,
    e2eKey?: string,
    identity?: E2EIdentity,
    options?: MeshOptions,
  ): Mesh {
    const opts: MeshOptions = options !== undefined ? options.clone() : new MeshOptions();
    opts.credentials = undefined;
    opts.credentialSource = source;
    opts.credentialSourceKind = CredentialSourceKind.TUNNEL;
    opts.e2eKey = e2eKey;
    if (identity !== undefined) {
      opts.e2eIdentity = identity;
    }
    return Mesh.create(router, opts);
  }

  public withOptions(options: CallOptions): Mesh {
    return new Mesh(this.core, this.defaults.merged(options), false);
  }

  public get tunnels(): TunnelsClient {
    return new TunnelsClient(this);
  }

  public get auth(): RouterAuthClient {
    return new RouterAuthClient(this);
  }

  public get registry(): RegistryClient {
    return new RegistryClient(this);
  }

  public connect(): Promise<void> {
    return this.core.connect();
  }

  public get endpoint(): string {
    return this.core.endpoint;
  }

  public checkConnection(timeoutMs: number = 3000): Promise<boolean> {
    return this.core.checkConnection(timeoutMs);
  }

  public close(): void {
    if (!this.owner) {
      return;
    }
    this.core.close();
  }

  public async unary<Req, Res>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    responseCodec: JsonCodec<Res>,
    options?: CallOptions,
  ): Promise<Res> {
    const merged: CallOptions = this.defaults.merged(options ?? CallOptions.DEFAULT);
    merged.validate();
    const payload: JsonValue = requestCodec.encode(request);
    const info = new ClientCallInfo(service, method, StreamShape.UNARY, merged);
    let result: Res | undefined = undefined;
    let hasResult: boolean = false;

    await this.runChain(info, async (callInfo: ClientCallInfo): Promise<void> => {
      let raw: JsonValue;
      try {
        raw = await this.unaryAttempt(callInfo, payload);
      } catch (err) {
        if (err instanceof Error && ClientCore.isLostSession(err)) {
          raw = await this.unaryAttempt(callInfo, payload);
        } else {
          throw err instanceof Error ? err : new Error(String(err));
        }
      }
      result = decodeReceived<Res>(raw, responseCodec, "invalid_response");
      hasResult = true;
    });

    if (!hasResult) {
      throw MeshCallError.detailed(
        ErrorCodes.INTERNAL,
        "Client interceptor returned without calling next",
        "client",
        "interceptor_skipped_next",
        false,
      );
    }
    return result as Res;
  }

  private async unaryAttempt(info: ClientCallInfo, payload: JsonValue): Promise<JsonValue> {
    if (info.options.cancelToken !== undefined && info.options.cancelToken.isCancelled) {
      throw MeshCallError.callCancelled();
    }
    const pending: PendingCall = await this.core.openCall(info.service, info.method, payload, info.options, false);
    try {
      return await this.core.awaitResult(pending);
    } finally {
      info.trailers = pending.trailers;
    }
  }

  public async serverStream<Req, Out>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    outputCodec: JsonCodec<Out>,
    options?: CallOptions,
  ): Promise<ServerStream<Out>> {
    const merged: CallOptions = this.defaults.merged(options ?? CallOptions.DEFAULT);
    merged.validate();
    const payload: JsonValue = requestCodec.encode(request);
    const info = new ClientCallInfo(service, method, StreamShape.SERVER_STREAM, merged);
    let stream: ServerStream<Out> | null = null;

    await this.runChain(info, async (callInfo: ClientCallInfo): Promise<void> => {
      const state: StreamState = await this.core.openStream(
        callInfo.service,
        callInfo.method,
        payload,
        callInfo.options,
        false,
      );
      stream = new ServerStream<Out>(this.core, state, outputCodec);
    });

    if (stream === null) {
      throw MeshCallError.detailed(
        ErrorCodes.INTERNAL,
        "Client interceptor returned without calling next",
        "client",
        "interceptor_skipped_next",
        false,
      );
    }
    return stream;
  }

  public async clientStream<Req, In, Res>(
    service: string,
    method: string,
    request: Req,
    items: Array<In> | ClientInputSource<In>,
    requestCodec: JsonCodec<Req>,
    inputCodec: JsonCodec<In>,
    responseCodec: JsonCodec<Res>,
    options?: CallOptions,
  ): Promise<Res> {
    const merged: CallOptions = this.defaults.merged(options ?? CallOptions.DEFAULT);
    merged.validate();
    const payload: JsonValue = requestCodec.encode(request);
    const info = new ClientCallInfo(service, method, StreamShape.CLIENT_STREAM, merged);
    let result: Res | undefined = undefined;
    let hasResult: boolean = false;

    await this.runChain(info, async (callInfo: ClientCallInfo): Promise<void> => {
      const pending: PendingCall = await this.core.openCall(
        callInfo.service,
        callInfo.method,
        payload,
        callInfo.options,
        true,
      );
      const pump = async (): Promise<void> => {
        try {
          if (Array.isArray(items)) {
            for (let i = 0; i < items.length; i++) {
              if (pending.closed) {
                return;
              }
              await this.core.sendPendingInput(pending, inputCodec.encode(items[i]));
            }
          } else {
            while (!pending.closed) {
              const nextItem: In | null = await items.next();
              if (nextItem === null) {
                break;
              }
              await this.core.sendPendingInput(pending, inputCodec.encode(nextItem));
            }
          }
          this.core.closePendingInput(pending);
        } catch (err) {
          if (!pending.closed) {
            const error: Error = err instanceof Error ? err : new Error(String(err));
            this.core.cancelCall(pending, error, "input_producer_failed");
          }
        }
      };
      // Start pumping concurrently with awaiting the server result.
      pump();
      try {
        const raw: JsonValue = await this.core.awaitResult(pending);
        result = decodeReceived<Res>(raw, responseCodec, "invalid_response");
        hasResult = true;
      } finally {
        info.trailers = pending.trailers;
      }
    });

    if (!hasResult) {
      throw MeshCallError.detailed(
        ErrorCodes.INTERNAL,
        "Client interceptor returned without calling next",
        "client",
        "interceptor_skipped_next",
        false,
      );
    }
    return result as Res;
  }

  public async duplex<Req, In, Out>(
    service: string,
    method: string,
    request: Req,
    requestCodec: JsonCodec<Req>,
    inputCodec: JsonCodec<In>,
    outputCodec: JsonCodec<Out>,
    options?: DuplexCallOptions,
  ): Promise<DuplexCall<In, Out>> {
    const duplexOpts: DuplexCallOptions = options ?? DuplexCallOptions.DEFAULT;
    // Strip any default idempotencyKey because duplex calls forbid idempotency keys.
    const baseNoKey = new CallOptions(
      this.defaults.timeoutMs,
      this.defaults.idleTimeoutMs,
      this.defaults.metadata,
      undefined,
      false,
      this.defaults.instance,
      this.defaults.cancelToken,
    );
    const merged: CallOptions = baseNoKey.merged(duplexOpts.toCallOptions());
    merged.validate();
    const payload: JsonValue = requestCodec.encode(request);
    const info = new ClientCallInfo(service, method, StreamShape.DUPLEX, merged);
    let call: DuplexCall<In, Out> | null = null;

    await this.runChain(info, async (callInfo: ClientCallInfo): Promise<void> => {
      const state: StreamState = await this.core.openStream(
        callInfo.service,
        callInfo.method,
        payload,
        callInfo.options,
        true,
      );
      call = new DuplexCall<In, Out>(this.core, state, inputCodec, outputCodec);
    });

    if (call === null) {
      throw MeshCallError.detailed(
        ErrorCodes.INTERNAL,
        "Client interceptor returned without calling next",
        "client",
        "interceptor_skipped_next",
        false,
      );
    }
    return call;
  }

  /** Executes RetryPolicy (outermost, unary only) wrapping the interceptor onion. */
  private async runChain(
    info: ClientCallInfo,
    terminal: (callInfo: ClientCallInfo) => Promise<void>,
  ): Promise<void> {
    const interceptors: Array<ClientInterceptor> = this.core.options.interceptors;
    const invokeChain = async (callInfo: ClientCallInfo): Promise<void> => {
      const dispatch = (index: number): Promise<void> => {
        if (index >= interceptors.length) {
          return terminal(callInfo);
        }
        return interceptors[index](callInfo, (nextInfo: ClientCallInfo): Promise<void> => {
          return dispatch(index + 1);
        });
      };
      await dispatch(0);
    };

    const policy: RetryPolicy = this.core.options.retry;
    const canRetry: boolean =
      info.shape === StreamShape.UNARY &&
      policy.enabled &&
      policy.maxAttempts > 1 &&
      (info.options.idempotent || info.options.idempotencyKey !== undefined);

    if (!canRetry) {
      await invokeChain(info);
      return;
    }

    const totalTimeoutMs: number | undefined = info.options.timeoutMs;
    const startMs: number = Date.now();
    let attempt: number = 0;

    while (true) {
      attempt++;
      let attemptInfo: ClientCallInfo = info;
      if (totalTimeoutMs !== undefined) {
        const remaining: number = totalTimeoutMs - (Date.now() - startMs);
        if (remaining <= 0) {
          throw MeshCallError.localDeadline(false);
        }
        attemptInfo = new ClientCallInfo(
          info.service,
          info.method,
          info.shape,
          info.options.withTimeoutMs(remaining),
        );
      }
      try {
        await invokeChain(attemptInfo);
        info.trailers = attemptInfo.trailers;
        return;
      } catch (err) {
        if (
          !(err instanceof MeshCallError) ||
          !err.retryable ||
          !policy.retryCodes.has(err.code) ||
          attempt >= policy.maxAttempts
        ) {
          if (err instanceof MeshCallError && attempt > 1) {
            throw err.withDetail("attempts", JsonValue.fromNumber(attempt));
          }
          throw err instanceof Error ? err : new Error(String(err));
        }
        let waitMs: number = policy.delayMs(attempt);
        if (totalTimeoutMs !== undefined) {
          const remaining: number = totalTimeoutMs - (Date.now() - startMs);
          if (remaining <= 0) {
            throw err.withDetail("attempts", JsonValue.fromNumber(attempt));
          }
          waitMs = Math.min(waitMs, remaining);
        }
        await sleepMs(waitMs);
        if (info.options.cancelToken !== undefined && info.options.cancelToken.isCancelled) {
          throw MeshCallError.callCancelled();
        }
      }
    }
  }
}
