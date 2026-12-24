/**
 * Runtime-agnostic Cordis v4 ↔ MeshCall client core (zero Node.js imports).
 *
 * Shared by both `meshcall/cordis` (Node + Universal) and `meshcall/cordis/web`
 * (Browsers, Edge, Deno, Bun). Requires optional peer dependency `cordis` v4.
 */

import {
  Context,
  Service,
  type Component,
  type Disposable,
  type Namespace,
} from "cordis";

import type { CallOptions, DuplexCallOptions } from "./client.js";
import type { MeshCallRpc, RpcDuplex, RpcStream } from "./rpc.js";

export type Awaitable<T> = T | Promise<T>;

// ---------------------------------------------------------------------------
// 1. Fiber-scoped RPC proxy (binds calls, streams & duplex to caller Fiber)
// ---------------------------------------------------------------------------

/** Per-scope/per-plugin default options accepted by `ctx.intercept(...)` & `inject`. */
export type RpcCallInterceptOptions = Omit<CallOptions, "instance">;

function combineAbortSignals(
  signals: ReadonlyArray<AbortSignal | undefined>,
): AbortSignal | undefined {
  const active: AbortSignal[] = [];
  for (const sig of signals) {
    if (sig && !active.includes(sig)) {
      active.push(sig);
    }
  }
  if (active.length === 0) return undefined;
  if (active.length === 1) return active[0];
  return AbortSignal.any(active);
}

function mergeRpcCallOptions<T extends CallOptions>(
  base: RpcCallInterceptOptions,
  override: T | undefined,
  fiberSignal: AbortSignal | undefined,
): T {
  const metadata =
    base.metadata || override?.metadata
      ? { ...(base.metadata ?? {}), ...(override?.metadata ?? {}) }
      : undefined;
  const signal = combineAbortSignals([fiberSignal, base.signal, override?.signal]);
  return {
    ...base,
    ...(override ?? ({} as T)),
    ...(metadata !== undefined ? { metadata } : {}),
    ...(signal !== undefined ? { signal } : {}),
  } as T;
}

function mergeInterceptValues(
  values: ReadonlyArray<RpcCallInterceptOptions | undefined>,
): RpcCallInterceptOptions {
  const merged: RpcCallInterceptOptions = {};
  let metadata: Record<string, string> | undefined;
  for (const entry of values) {
    if (!entry) continue;
    Object.assign(merged, entry);
    if (entry.metadata) {
      metadata = { ...(metadata ?? {}), ...entry.metadata };
    }
  }
  if (metadata) {
    merged.metadata = metadata;
  }
  return merged;
}

function wrapFiberScopedStream<Item, TStream extends RpcStream<Item>>(
  stream: TStream,
  callerCtx: Context,
  label: string,
  isDuplex: boolean,
): TStream {
  let finished = false;
  let unregister: Disposable | undefined;

  const markFinished = () => {
    if (finished) return;
    finished = true;
    const dispose = unregister;
    unregister = undefined;
    dispose?.();
  };

  if (callerCtx.fiber.isLive) {
    unregister = callerCtx.effect(() => {
      return () => {
        if (finished) return;
        finished = true;
        unregister = undefined;
        return stream.cancel("cordis_fiber_disposed").catch(() => {});
      };
    }, label);
  }

  const wrapped: RpcStream<Item> & Partial<RpcDuplex<unknown, Item>> = {
    get trailers() {
      return stream.trailers;
    },
    [Symbol.asyncIterator]() {
      return wrapped;
    },
    async next(): Promise<IteratorResult<Item>> {
      try {
        const res = await stream.next();
        if (res.done) {
          markFinished();
        }
        return res;
      } catch (err) {
        markFinished();
        throw err;
      }
    },
    async return(): Promise<IteratorResult<Item>> {
      markFinished();
      if (typeof stream.return === "function") {
        return stream.return();
      }
      await stream.cancel("iterator_returned").catch(() => {});
      return { value: undefined as never, done: true };
    },
    async cancel(reason?: string): Promise<void> {
      markFinished();
      await stream.cancel(reason);
    },
    async [Symbol.asyncDispose](): Promise<void> {
      markFinished();
      if (typeof stream[Symbol.asyncDispose] === "function") {
        await stream[Symbol.asyncDispose]!();
      } else {
        await stream.cancel("async_disposed");
      }
    },
  };

  if (isDuplex) {
    const duplex = stream as unknown as RpcDuplex<unknown, Item>;
    wrapped.send = (item: unknown) => duplex.send(item);
    wrapped.closeSend = () => duplex.closeSend();
  }

  return wrapped as TStream;
}

/**
 * Create a `MeshCallRpc` view bound to a calling Cordis `Context` / `Fiber`.
 * Every unary, client-stream, server-stream, and duplex call initiated through
 * this view inherits `defaults`, respects `callerCtx.fiber.signal`, and cancels
 * open streams automatically when `callerCtx.fiber` unloads.
 */
export function createFiberScopedRpc(
  baseRpc: MeshCallRpc,
  callerCtx: Context,
  defaults: RpcCallInterceptOptions = {},
): MeshCallRpc {
  const fiber = callerCtx.fiber;

  const trackPromise = <R>(promise: Promise<R>): Promise<R> => {
    if (fiber.isLive) {
      void fiber.task(() => promise.then(() => undefined, () => undefined));
    }
    return promise;
  };

  const scoped: MeshCallRpc = {
    unary<Request, Response>(
      service: string,
      method: string,
      request: Request,
      options?: CallOptions,
    ): Promise<Response> {
      const merged = mergeRpcCallOptions(defaults, options, fiber.signal);
      return trackPromise(baseRpc.unary<Request, Response>(service, method, request, merged));
    },

    serverStream<Request, Item>(
      service: string,
      method: string,
      request: Request,
      options?: CallOptions,
    ): RpcStream<Item> {
      const merged = mergeRpcCallOptions(defaults, options, fiber.signal);
      const raw = baseRpc.serverStream<Request, Item>(service, method, request, merged);
      return wrapFiberScopedStream(raw, callerCtx, `meshcall.stream(${service}/${method})`, false);
    },

    clientStream<Request, Item, Response>(
      service: string,
      method: string,
      request: Request,
      items: AsyncIterable<Item>,
      options?: CallOptions,
    ): Promise<Response> {
      const merged = mergeRpcCallOptions(defaults, options, fiber.signal);
      return trackPromise(
        baseRpc.clientStream<Request, Item, Response>(service, method, request, items, merged),
      );
    },

    ...(baseRpc.duplex
      ? {
          duplex<Request, InputItem, OutputItem>(
            service: string,
            method: string,
            request: Request,
            options?: DuplexCallOptions,
          ): RpcDuplex<InputItem, OutputItem> {
            const merged = mergeRpcCallOptions(defaults, options, fiber.signal);
            const raw = baseRpc.duplex!<Request, InputItem, OutputItem>(
              service,
              method,
              request,
              merged,
            );
            return wrapFiberScopedStream(
              raw,
              callerCtx,
              `meshcall.duplex(${service}/${method})`,
              true,
            );
          },
        }
      : {}),

    withOptions(extra: CallOptions) {
      const nextDefaults = mergeRpcCallOptions(defaults, extra, undefined);
      return createFiberScopedRpc(baseRpc, callerCtx, nextDefaults) as typeof scoped;
    },
  };

  return scoped;
}

// ---------------------------------------------------------------------------
// 2. Namespace & isolation helpers
// ---------------------------------------------------------------------------

const registeredNamespaces = new WeakMap<Context, Set<string>>();

/** Idempotently expose `ctx.<ns>.<service>` backed by `ctx["<ns>:<service>"]`. */
export function ensureCordisNamespace(ctx: Context, namespace: string): void {
  const root = ctx[Context.root];
  let set = registeredNamespaces.get(root);
  if (!set) {
    set = new Set();
    registeredNamespaces.set(root, set);
  }
  if (set.has(namespace)) return;
  set.add(namespace);
  const disposer = root[Context.services].namespace(namespace);
  root.fiber.leak(disposer);
}

/**
 * Create a child `Context` with isolated realms for all listed Cordis service
 * names (e.g. `["meshcallClient", "rpc:device", "rpc:logs"]`).
 */
export function isolateServices(ctx: Context, serviceNames: readonly string[]): Context {
  let isolated = ctx;
  for (const name of serviceNames) {
    isolated = isolated.isolate(name);
  }
  return isolated;
}

// ---------------------------------------------------------------------------
// 3. Transport-agnostic Cordis RPC client provider (`"meshcallClient"`)
// ---------------------------------------------------------------------------

export interface MeshCallRpcProvider {
  readonly rpc: MeshCallRpc;
}

export type MeshCallRpcServiceConfig =
  | {
      readonly rpc: MeshCallRpc;
      /** Close `rpc` when this Fiber unloads (defaults to `false` for externally owned `rpc`). */
      readonly closeOnDispose?: boolean;
      readonly namespace?: string | false;
    }
  | {
      readonly connect: () => Promise<MeshCallRpc>;
      /** Close the connected `rpc` when this Fiber unloads (defaults to `true`). */
      readonly closeOnDispose?: boolean;
      readonly namespace?: string | false;
    };

/**
 * Generic Cordis v4 `"meshcallClient"` provider accepting any `MeshCallRpc` or
 * async connector function (works in Node, browsers, Deno, Bun, and edge runtimes).
 */
export class MeshCallRpcService extends Service implements MeshCallRpcProvider {
  static readonly name = "meshcallClient";

  private readonly _config: MeshCallRpcServiceConfig;
  private _rpc: MeshCallRpc | null = null;

  constructor(ctx: Context, config: MeshCallRpcServiceConfig) {
    super(ctx, "meshcallClient");
    this._config = config;
    if (config.namespace !== false) {
      ensureCordisNamespace(ctx, config.namespace ?? "rpc");
    }
  }

  get rpc(): MeshCallRpc {
    if (!this._rpc) {
      throw new Error(
        "MeshCallRpcService is not active yet; await its Fiber before accessing rpc.",
      );
    }
    return this._rpc;
  }

  async [Service.init](): Promise<Disposable<Promise<void>>> {
    let rpc: MeshCallRpc;
    let shouldClose: boolean;
    if ("rpc" in this._config) {
      rpc = this._config.rpc;
      shouldClose = this._config.closeOnDispose ?? false;
    } else {
      rpc = await this._config.connect();
      shouldClose = this._config.closeOnDispose ?? true;
    }
    this._rpc = rpc;
    return async () => {
      this._rpc = null;
      if (shouldClose && typeof rpc.close === "function") {
        await rpc.close().catch(() => {});
      }
    };
  }
}

// ---------------------------------------------------------------------------
// 4. defineRpcClientService: wraps ANY generated MeshCall TS client class
// ---------------------------------------------------------------------------

export type TargetedClientConstructor<TClient> = new (rpc: MeshCallRpc, instance: string) => TClient;
export type UntargetedClientConstructor<TClient> = new (rpc: MeshCallRpc) => TClient;

export type RpcClientServiceConfig<Targeted extends boolean> = Targeted extends true
  ? {
      readonly instance: string;
      readonly defaultOptions?: RpcCallInterceptOptions;
    }
  : {
      readonly defaultOptions?: RpcCallInterceptOptions;
    };

export type CordisRpcClient<TClient> = Service<RpcCallInterceptOptions> & TClient;

export interface DefineRpcClientServiceOptions<
  TName extends string,
  Targeted extends boolean,
> {
  /** Cordis service key (e.g. `"rpc:chat"`). */
  readonly name: TName;
  /** Canonical MeshCall service name (e.g. `"chat.v1.Chat"`). */
  readonly service: string;
  /** Whether the MeshCall service is `targeted: true`. */
  readonly targeted: Targeted;
}

export type RpcClientPluginComponent<
  TClient,
  Targeted extends boolean,
> = Component.Constructor<
  Targeted extends true
    ? RpcClientServiceConfig<true>
    : RpcClientServiceConfig<false> | undefined
> & {
  readonly inject: readonly ["meshcallClient"];
  readonly meshcallService: string;
  readonly targeted: Targeted;
  new (
    ctx: Context,
    config: Targeted extends true
      ? RpcClientServiceConfig<true>
      : RpcClientServiceConfig<false> | undefined,
  ): CordisRpcClient<TClient>;
};

/**
 * Wrap any generated MeshCall TypeScript client class into a first-class Cordis v4
 * `Service<RpcCallInterceptOptions>` component.
 */
export function defineRpcClientService<TClient extends object, TName extends string>(
  ClientCtor: TargetedClientConstructor<TClient>,
  options: DefineRpcClientServiceOptions<TName, true>,
): RpcClientPluginComponent<TClient, true>;
export function defineRpcClientService<TClient extends object, TName extends string>(
  ClientCtor: UntargetedClientConstructor<TClient>,
  options: DefineRpcClientServiceOptions<TName, false>,
): RpcClientPluginComponent<TClient, false>;
export function defineRpcClientService<TClient extends object, TName extends string>(
  ClientCtor:
    | TargetedClientConstructor<TClient>
    | UntargetedClientConstructor<TClient>,
  options: DefineRpcClientServiceOptions<TName, boolean>,
): RpcClientPluginComponent<TClient, true> | RpcClientPluginComponent<TClient, false> {
  const namespaceIdx = options.name.indexOf(":");
  const namespace = namespaceIdx > 0 ? options.name.slice(0, namespaceIdx) : null;

  class GeneratedRpcClientService extends Service<RpcCallInterceptOptions> {
    static readonly inject = ["meshcallClient"] as const;
    static readonly meshcallService = options.service;
    static readonly targeted = options.targeted;

    private readonly _defCtx: Context;
    private readonly _instance: string | undefined;
    private readonly _defaults: RpcCallInterceptOptions;

    constructor(
      ctx: Context,
      config?: { instance?: string; defaultOptions?: RpcCallInterceptOptions },
    ) {
      super(ctx, options.name);
      this._defCtx = ctx;
      if (namespace) {
        ensureCordisNamespace(ctx, namespace);
      }
      if (options.targeted && (!config?.instance || !config.instance.trim())) {
        throw new Error(
          `Targeted MeshCall Cordis service "${options.name}" (${options.service}) requires a non-empty config.instance.`,
        );
      }
      this._instance = config?.instance;
      this._defaults = config?.defaultOptions ?? {};
    }

    override [Service.mergeIntercept](
      ...values: RpcCallInterceptOptions[]
    ): RpcCallInterceptOptions {
      return mergeInterceptValues(values);
    }

    protected _createScopedClient(): TClient {
      const callerCtx = this.ctx;
      const interceptOpts = this[Service.resolveIntercept]();
      const mergedDefaults = mergeInterceptValues([this._defaults, interceptOpts]);
      const clientService = this._defCtx.get("meshcallClient");
      if (!clientService) {
        throw new Error(
          `Cannot invoke "${options.name}" (${options.service}): meshcallClient service is unavailable.`,
        );
      }
      const scopedRpc = createFiberScopedRpc(clientService.rpc, callerCtx, mergedDefaults);
      if (options.targeted) {
        return new (ClientCtor as TargetedClientConstructor<TClient>)(scopedRpc, this._instance!);
      }
      return new (ClientCtor as UntargetedClientConstructor<TClient>)(scopedRpc);
    }
  }

  Object.defineProperty(GeneratedRpcClientService, "name", {
    value: `${ClientCtor.name}CordisService`,
    configurable: true,
  });

  for (const key of Object.getOwnPropertyNames(ClientCtor.prototype)) {
    if (key === "constructor") continue;
    const desc = Object.getOwnPropertyDescriptor(ClientCtor.prototype, key);
    if (!desc || typeof desc.value !== "function") continue;
    Object.defineProperty(GeneratedRpcClientService.prototype, key, {
      configurable: true,
      enumerable: false,
      writable: true,
      value(this: GeneratedRpcClientService, ...args: unknown[]) {
        const client = (
          this as unknown as {
            _createScopedClient(): Record<string, (...a: unknown[]) => unknown>;
          }
        )._createScopedClient();
        return client[key]!(...args);
      },
    });
  }

  return GeneratedRpcClientService as unknown as RpcClientPluginComponent<TClient, true>;
}

// ---------------------------------------------------------------------------
// 5. Thin Cordis glue codegen from any portable `*.meshcall.json` contract
// ---------------------------------------------------------------------------

export interface CordisContractMethod {
  readonly name: string;
  readonly stream: "unary" | "server_stream" | "client_stream" | "duplex";
}

export interface CordisContractService {
  readonly name: string;
  readonly version: string;
  readonly source_qualname?: string;
  readonly description?: string;
  readonly targeted?: boolean;
  readonly methods: ReadonlyArray<CordisContractMethod>;
}

export interface CordisContractDocument {
  readonly protocol: string;
  readonly services: ReadonlyArray<CordisContractService>;
}

export interface RenderCordisGlueOptions {
  /** Import specifier for generated MeshCall TS clients (e.g. `"./clients/index.js"`). */
  readonly clientsImportPath: string;
  /** Runtime module import specifier (defaults to `"meshcall/cordis"`). */
  readonly runtimeImportPath?: string;
  /** Cordis namespace prefix (defaults to `"rpc"`, yielding `"rpc:chat"` & `ctx.rpc.chat`). */
  readonly namespace?: string;
  /** Optional explicit mapping from canonical MeshCall service name to TS client class name. */
  readonly clientClassNames?: Readonly<Record<string, string>>;
}

export interface CordisGlueServiceEntry {
  readonly serviceName: string;
  readonly shortPascal: string;
  readonly shortCamel: string;
  readonly clientClassName: string;
  readonly pluginExportName: string;
  readonly cordisKey: string;
  readonly targeted: boolean;
  readonly methodCount: number;
  readonly description?: string;
}

function toCamelCase(pascal: string): string {
  if (!pascal) return pascal;
  return pascal.charAt(0).toLowerCase() + pascal.slice(1);
}

function deriveShortPascal(serviceName: string): string {
  const segment = serviceName.split(".").at(-1) ?? serviceName;
  return segment
    .replace(/[^a-zA-Z0-9]+(.)/g, (_, ch: string) => ch.toUpperCase())
    .replace(/^./, (ch) => ch.toUpperCase());
}

/** Extract normalized Cordis service metadata from a MeshCall contract document. */
export function extractCordisGlueEntries(
  contract: CordisContractDocument,
  options?: Pick<RenderCordisGlueOptions, "namespace" | "clientClassNames">,
): CordisGlueServiceEntry[] {
  const namespace = options?.namespace ?? "rpc";
  const prefix = namespace ? `${namespace}:` : "";
  return contract.services.map((svc) => {
    const shortPascal = deriveShortPascal(svc.name);
    const shortCamel = toCamelCase(shortPascal);
    const clientClassName = options?.clientClassNames?.[svc.name] ?? `${shortPascal}Client`;
    return {
      serviceName: svc.name,
      shortPascal,
      shortCamel,
      clientClassName,
      pluginExportName: `${shortPascal}RpcPlugin`,
      cordisKey: `${prefix}${shortCamel}`,
      targeted: Boolean(svc.targeted),
      methodCount: svc.methods.length,
      ...(svc.description ? { description: svc.description } : {}),
    };
  });
}

/** Render a compact TypeScript Cordis v4 glue module from a MeshCall contract JSON. */
export function renderCordisGlueModule(
  contract: CordisContractDocument,
  options: RenderCordisGlueOptions,
): string {
  const namespace = options.namespace ?? "rpc";
  const runtimeImportPath = options.runtimeImportPath ?? "meshcall/cordis";
  const entries = extractCordisGlueEntries(contract, options);
  const targetedEntries = entries.filter((e) => e.targeted);

  const lines: string[] = [
    "// Generated by meshcall/cordis glue generator. Do not edit manually.",
    `// Source protocol: ${contract.protocol} (${entries.length} services, ${entries.reduce((n, e) => n + e.methodCount, 0)} methods)`,
    "",
    `import type { Context, Fiber, Namespace } from "cordis";`,
    "import {",
    ...entries.map((e) => `  ${e.clientClassName},`),
    `} from ${JSON.stringify(options.clientsImportPath)};`,
    "import {",
    "  defineRpcClientService,",
    "  isolateServices,",
    "  type CordisRpcClient,",
    "  type RpcCallInterceptOptions,",
    `} from ${JSON.stringify(runtimeImportPath)};`,
    "",
  ];

  for (const e of entries) {
    lines.push(
      `/** Cordis v4 RPC client plugin for \`${e.serviceName}\` (${e.targeted ? "targeted" : "untargeted"}, ${e.methodCount} methods). */`,
      `export const ${e.pluginExportName} = defineRpcClientService(${e.clientClassName}, {`,
      `  name: ${JSON.stringify(e.cordisKey)},`,
      `  service: ${JSON.stringify(e.serviceName)},`,
      `  targeted: ${e.targeted},`,
      "});",
      "",
    );
  }

  lines.push(
    "export const ALL_RPC_SERVICE_KEYS = [",
    ...entries.map((e) => `  ${JSON.stringify(e.cordisKey)},`),
    "] as const;",
    "",
  );

  if (targetedEntries.length > 0) {
    lines.push(
      "export const TARGETED_RPC_SERVICE_KEYS = [",
      ...targetedEntries.map((e) => `  ${JSON.stringify(e.cordisKey)},`),
      "] as const;",
      "",
      "export interface RegisterTargetedRpcOptions {",
      "  readonly instance: string;",
      "  readonly defaultOptions?: RpcCallInterceptOptions;",
      "}",
      "",
      "/** Mount all targeted RPC client plugins into `ctx` bound to one instance ID. */",
      "export function registerTargetedRpcPlugins(",
      "  ctx: Context,",
      "  options: RegisterTargetedRpcOptions,",
      "): Fiber[] {",
      "  return [",
      ...targetedEntries.map((e) => `    ctx.use(${e.pluginExportName}, options),`),
      "  ];",
      "}",
      "",
      "/** Create an isolated child Context for a single targeted instance. */",
      "export function isolateTargetedRpcContext(ctx: Context, includeTransport = false): Context {",
      "  const keys = includeTransport",
      `    ? (["meshcallClient", ...TARGETED_RPC_SERVICE_KEYS] as const)`,
      "    : TARGETED_RPC_SERVICE_KEYS;",
      "  return isolateServices(ctx, keys);",
      "}",
      "",
    );
  }

  lines.push(
    `declare module "cordis" {`,
    "  interface Context {",
    ...entries.map(
      (e) => `    ${JSON.stringify(e.cordisKey)}: CordisRpcClient<${e.clientClassName}>;`,
    ),
    ...(namespace ? [`    ${namespace}: Namespace<this, ${JSON.stringify(namespace)}>;`] : []),
    "  }",
    "}",
    "",
  );

  return lines.join("\n");
}

declare module "cordis" {
  interface Context {
    meshcallClient: MeshCallRpcProvider;
    rpc: Namespace<this, "rpc">;
  }
}
