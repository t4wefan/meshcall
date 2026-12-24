/**
 * `meshcall/cordis`: Cordis v4 integration for MeshCall (Node.js & Universal).
 *
 * Bridges MeshCall's `LocalRouter`, `Mesh`, `ServerInterceptor`, and generated
 * TypeScript clients with Cordis v4's `Service`, `Fiber`, `EventEmitter`,
 * `ctx.intercept`, and `ctx.isolate`.
 *
 * Needs optional peer dependency `cordis` (>= 4.0.0-rc.0). For browser / edge
 * runtimes without Node.js APIs, import from `meshcall/cordis/web`.
 */

import {
  Context,
  EventEmitter,
  Service,
  type AsyncDisposable,
  type Disposable,
} from "cordis";

import { MeshCallError } from "./errors.js";
import {
  LocalRouter,
  Mesh,
  Router,
  type LocalRouterOptions,
  type MeshOptions,
  type MountOptions,
  type RunningServer,
  type ServeOptions,
} from "./router.js";
import type { MeshCallRpc } from "./rpc.js";
import type { RpcContext, ServerInterceptor } from "./service.js";
import {
  ensureCordisNamespace,
  type Awaitable,
  type MeshCallRpcProvider,
} from "./cordis-core.js";

export {
  createFiberScopedRpc,
  defineRpcClientService,
  ensureCordisNamespace,
  extractCordisGlueEntries,
  isolateServices,
  MeshCallRpcService,
  renderCordisGlueModule,
  type Awaitable,
  type CordisContractDocument,
  type CordisContractMethod,
  type CordisContractService,
  type CordisGlueServiceEntry,
  type CordisRpcClient,
  type DefineRpcClientServiceOptions,
  type MeshCallRpcProvider,
  type MeshCallRpcServiceConfig,
  type RenderCordisGlueOptions,
  type RpcCallInterceptOptions,
  type RpcClientPluginComponent,
  type RpcClientServiceConfig,
  type TargetedClientConstructor,
  type UntargetedClientConstructor,
} from "./cordis-core.js";

// ---------------------------------------------------------------------------
// 1. Node MeshCallClientService: owns an outbound `Mesh` in a Cordis Fiber
// ---------------------------------------------------------------------------

export interface MeshCallClientServiceConfig {
  /** Target `Router`, already-started `LocalRouter`, or Router URL string. */
  readonly router: Router | LocalRouter | string;
  readonly meshOptions?: MeshOptions;
  /** Optional namespace name registered on root Context (defaults to `"rpc"`). */
  readonly namespace?: string | false;
}

export class MeshCallClientService extends Service implements MeshCallRpcProvider {
  static readonly name = "meshcallClient";

  private readonly _config: MeshCallClientServiceConfig;
  private _mesh: Mesh | null = null;

  constructor(ctx: Context, config: MeshCallClientServiceConfig) {
    super(ctx, "meshcallClient");
    this._config = config;
    if (config.namespace !== false) {
      ensureCordisNamespace(ctx, config.namespace ?? "rpc");
    }
  }

  get mesh(): Mesh {
    if (!this._mesh) {
      throw new Error(
        "MeshCallClientService is not active yet; await its Fiber before accessing mesh.",
      );
    }
    return this._mesh;
  }

  get rpc(): MeshCallRpc {
    return this.mesh;
  }

  async [Service.init](): Promise<Disposable<Promise<void>>> {
    const endpoint =
      typeof this._config.router === "string"
        ? new Router(this._config.router)
        : this._config.router;
    const mesh = await Mesh.connect(endpoint, this._config.meshOptions);
    this._mesh = mesh;
    return async () => {
      this._mesh = null;
      await mesh.close().catch(() => {});
    };
  }
}

// ---------------------------------------------------------------------------
// 2. MeshCallHostService: scoped server exposure + Cordis middleware bridge
// ---------------------------------------------------------------------------

export interface MeshCallInvocation {
  readonly scope: string;
  readonly rpc: RpcContext;
  readonly request: unknown;
}

export interface MeshCallAuthDecision {
  readonly allow: boolean;
  readonly code?: string;
  readonly message?: string;
  readonly reason?: string;
}

export interface MeshCallHostEvents {
  /**
   * Authorization gate evaluated via `bailAsync` before invoking middleware/handler.
   * Return `{ allow: false, ... }` to deny, `{ allow: true }` to allow, or `undefined` to defer.
   */
  authorize(invocation: MeshCallInvocation): Awaitable<MeshCallAuthDecision | void>;

  /**
   * Onion middleware around every authorized RPC call (evaluated via `cascade`).
   */
  invoke(invocation: MeshCallInvocation, next: () => Promise<unknown>): Promise<unknown>;

  /** Emitted whenever a scope starts or reloads its MeshCallServer. */
  "scope:started"(
    scope: string,
    info: { readonly routerUrl: string; readonly instanceId: string; readonly serviceCount: number },
  ): void;

  /** Emitted whenever a scope drains and stops serving. */
  "scope:stopped"(scope: string): void;
}

export interface MeshCallHostScopeConfig {
  /** Use an existing `Router` / `LocalRouter`, URL string, or start a managed `LocalRouter`. */
  readonly router?: Router | LocalRouter | string;
  readonly localRouter?: LocalRouterOptions;
  /** Optional custom `Mesh` factory (e.g. for tests or custom credential/transport wiring). */
  readonly meshFactory?: (router: Router | LocalRouter) => Mesh;
  readonly instanceId: string;
  readonly meshOptions?: MeshOptions;
  readonly serveOptions?: Omit<ServeOptions, "instanceId">;
  /**
   * Fail-closed authorization enforcement: when `true`, calls are rejected with
   * `permission_denied` (`reason: "authorization_required"`) unless at least one
   * `authorize` listener explicitly returns `{ allow: true }`.
   */
  readonly requireAuthorization?: boolean;
  readonly drainTimeoutMs?: number;
}

export interface MeshCallHostConfig {
  readonly scopes: Readonly<Record<string, MeshCallHostScopeConfig>>;
}

export interface ExposeServiceOptions {
  readonly scopes: readonly string[];
  readonly mountOptions?: MountOptions;
}

interface MountedEntry {
  readonly service: object;
  readonly mountOptions?: MountOptions;
}

interface ScopeRuntime {
  readonly name: string;
  readonly config: MeshCallHostScopeConfig;
  ownedLocalRouter: LocalRouter | null;
  router: Router | LocalRouter | null;
  entries: Set<MountedEntry>;
  mesh: Mesh | null;
  running: RunningServer | null;
  syncChain: Promise<void>;
  disposed: boolean;
}

export interface MeshCallHostService
  extends Pick<EventEmitter<MeshCallHostEvents>, "on" | "once"> {}

export class MeshCallHostService extends Service {
  static readonly name = "meshcallHost";

  private readonly _config: MeshCallHostConfig;
  private readonly _scopes = new Map<string, ScopeRuntime>();
  private readonly _events: EventEmitter<MeshCallHostEvents>;

  static {
    EventEmitter.mixin(this.prototype, "_events", ["on", "once"]);
  }

  constructor(ctx: Context, config: MeshCallHostConfig) {
    super(ctx, "meshcallHost");
    this._config = config;
    this._events = new EventEmitter<MeshCallHostEvents>(ctx, { label: "ctx.meshcallHost" });
  }

  async [Service.init](): Promise<Disposable<Promise<void>>> {
    const startedRouters: LocalRouter[] = [];
    try {
      for (const [scopeName, scopeCfg] of Object.entries(this._config.scopes)) {
        let ownedLocalRouter: LocalRouter | null = null;
        let router: Router | LocalRouter;
        if (scopeCfg.router) {
          router =
            typeof scopeCfg.router === "string" ? new Router(scopeCfg.router) : scopeCfg.router;
        } else {
          ownedLocalRouter = await LocalRouter.start(scopeCfg.localRouter ?? { port: 0 });
          startedRouters.push(ownedLocalRouter);
          router = ownedLocalRouter;
        }
        this._scopes.set(scopeName, {
          name: scopeName,
          config: scopeCfg,
          ownedLocalRouter,
          router,
          entries: new Set(),
          mesh: null,
          running: null,
          syncChain: Promise.resolve(),
          disposed: false,
        });
      }
    } catch (err) {
      await Promise.allSettled(startedRouters.map((r) => r.stop()));
      throw err;
    }

    return async () => {
      const runtimes = [...this._scopes.values()];
      this._scopes.clear();
      for (const rt of runtimes) {
        rt.disposed = true;
        await this._enqueueScopeSync(rt, async () => {
          await this._stopScopeServer(rt);
        });
      }
      for (const rt of runtimes) {
        if (rt.ownedLocalRouter) {
          await rt.ownedLocalRouter.stop().catch(() => {});
          rt.ownedLocalRouter = null;
        }
      }
    };
  }

  /** Return the resolved Router URL for a configured scope. */
  getRouterUrl(scope: string): string {
    const rt = this._scopes.get(scope);
    if (!rt?.router) {
      throw new Error(`Unknown or uninitialized MeshCall host scope "${scope}".`);
    }
    return rt.router.url;
  }

  /** Return the underlying `Router` or `LocalRouter` for a configured scope. */
  getRouter(scope: string): Router | LocalRouter {
    const rt = this._scopes.get(scope);
    if (!rt?.router) {
      throw new Error(`Unknown or uninitialized MeshCall host scope "${scope}".`);
    }
    return rt.router;
  }

  /**
   * Expose a `@service` instance on one or more scopes, automatically bound to
   * the calling plugin's Cordis `Fiber`.
   */
  expose(service: object, options: ExposeServiceOptions): AsyncDisposable<Promise<void>> {
    const callerCtx = this.ctx;
    const targetScopes = [...new Set(options.scopes)];
    for (const scope of targetScopes) {
      if (!this._scopes.has(scope)) {
        throw new Error(`Cannot expose service on unknown MeshCall scope "${scope}".`);
      }
    }

    const entry: MountedEntry = {
      service,
      ...(options.mountOptions ? { mountOptions: options.mountOptions } : {}),
    };

    const label = `meshcallHost.expose(${(service as { constructor?: { name?: string } }).constructor?.name ?? "Service"} -> ${targetScopes.join(",")})`;
    return callerCtx.effect(async () => {
      for (const scope of targetScopes) {
        const rt = this._scopes.get(scope);
        if (!rt || rt.disposed) continue;
        rt.entries.add(entry);
      }
      await Promise.all(targetScopes.map((scope) => this._syncScope(scope)));

      return async () => {
        for (const scope of targetScopes) {
          const rt = this._scopes.get(scope);
          if (!rt) continue;
          rt.entries.delete(entry);
        }
        await Promise.all(targetScopes.map((scope) => this._syncScope(scope)));
      };
    }, label);
  }

  /** Wait until all in-flight scope mount/unmount transitions have settled. */
  async flush(): Promise<void> {
    await Promise.all([...this._scopes.values()].map((rt) => rt.syncChain));
  }

  private _buildServerInterceptor(scope: string, requireAuthorization: boolean): ServerInterceptor {
    return async (rpc: RpcContext, request: unknown, next) => {
      const invocation: MeshCallInvocation = { scope, rpc, request };

      const decision = await this._events.bailAsync("authorize", invocation);
      if (decision) {
        if (!decision.allow) {
          throw new MeshCallError(
            decision.code ?? "permission_denied",
            decision.message ?? `Call to ${rpc.service}.${rpc.method} denied`,
            {
              retryable: false,
              details: {
                reason: decision.reason ?? "authorization_denied",
                scope,
              },
            },
          );
        }
      } else if (requireAuthorization) {
        throw new MeshCallError(
          "permission_denied",
          `Call to ${rpc.service}.${rpc.method} requires explicit authorization on scope "${scope}"`,
          {
            retryable: false,
            details: {
              reason: "authorization_required",
              scope,
            },
          },
        );
      }

      return this._events.cascade("invoke", invocation, () => next());
    };
  }

  private _enqueueScopeSync(rt: ScopeRuntime, task: () => Promise<void>): Promise<void> {
    const next = rt.syncChain.then(task, task);
    rt.syncChain = next.catch(() => {});
    return next;
  }

  private _syncScope(scope: string): Promise<void> {
    const rt = this._scopes.get(scope);
    if (!rt) return Promise.resolve();
    return this._enqueueScopeSync(rt, async () => {
      if (rt.disposed || !rt.router) {
        await this._stopScopeServer(rt);
        return;
      }
      await this._stopScopeServer(rt);

      if (rt.entries.size === 0) {
        return;
      }

      const mesh = rt.config.meshFactory
        ? rt.config.meshFactory(rt.router)
        : new Mesh(rt.router, rt.config.meshOptions);
      for (const entry of rt.entries) {
        if (entry.mountOptions) {
          mesh.mount(entry.service, entry.mountOptions);
        } else {
          mesh.mount(entry.service);
        }
      }

      const cordisInterceptor = this._buildServerInterceptor(
        rt.name,
        rt.config.requireAuthorization ?? false,
      );
      const staticInterceptors = rt.config.serveOptions?.interceptors ?? [];
      const running = await mesh.startServing({
        ...rt.config.serveOptions,
        instanceId: rt.config.instanceId,
        drainTimeoutMs: rt.config.drainTimeoutMs ?? 5_000,
        interceptors: [...staticInterceptors, cordisInterceptor],
      });

      rt.mesh = mesh;
      rt.running = running;
      this._events.emit("scope:started", rt.name, {
        routerUrl: running.routerUrl,
        instanceId: running.instanceId,
        serviceCount: rt.entries.size,
      });
    });
  }

  private async _stopScopeServer(rt: ScopeRuntime): Promise<void> {
    const running = rt.running;
    const mesh = rt.mesh;
    rt.running = null;
    rt.mesh = null;
    if (running) {
      await running
        .close({ drain: true, drainTimeoutMs: rt.config.drainTimeoutMs ?? 5_000 })
        .catch(() => {});
      this._events.emit("scope:stopped", rt.name);
    }
    if (mesh) {
      await mesh.close().catch(() => {});
    }
  }
}

declare module "cordis" {
  interface Context {
    meshcallHost: MeshCallHostService;
  }
}
