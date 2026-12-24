/**
 * `meshcall/cordis/web`: Browser, Deno, Bun, and edge-safe Cordis v4 integration
 * backed by `meshcall/web` (zero Node.js imports).
 */

import { Context, Service, type Disposable } from "cordis";

import type { MeshCallRpc } from "./rpc.js";
import { Mesh, Router, type MeshWebOptions } from "./web.js";
import { ensureCordisNamespace, type MeshCallRpcProvider } from "./cordis-core.js";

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

export interface MeshCallWebClientServiceConfig {
  /** Target `meshcall/web` `Router` or URL string (`https://`, `http://`, `wss://`, `ws://`). */
  readonly router: Router | string;
  readonly meshOptions?: MeshWebOptions;
  /** Optional namespace name registered on root Context (defaults to `"rpc"`). */
  readonly namespace?: string | false;
}

/**
 * Browser-safe Cordis v4 `"meshcallClient"` service wrapping `meshcall/web`'s `Mesh`.
 */
export class MeshCallWebClientService extends Service implements MeshCallRpcProvider {
  static readonly name = "meshcallClient";

  private readonly _config: MeshCallWebClientServiceConfig;
  private _mesh: Mesh | null = null;

  constructor(ctx: Context, config: MeshCallWebClientServiceConfig) {
    super(ctx, "meshcallClient");
    this._config = config;
    if (config.namespace !== false) {
      ensureCordisNamespace(ctx, config.namespace ?? "rpc");
    }
  }

  get mesh(): Mesh {
    if (!this._mesh) {
      throw new Error(
        "MeshCallWebClientService is not active yet; await its Fiber before accessing mesh.",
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
    const mesh = new Mesh(endpoint, this._config.meshOptions);
    this._mesh = mesh;
    return async () => {
      this._mesh = null;
      await mesh.close().catch(() => {});
    };
  }
}
