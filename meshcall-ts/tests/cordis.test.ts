import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import test from "node:test";

import { Context } from "cordis";
import { build } from "esbuild";

import {
  LocalRouter,
  MeshCallError,
  mutates,
  query,
  service,
  stream,
  z,
  type CallOptions,
  type DuplexCallOptions,
  type DuplexChannel,
  type MeshCallRpc,
  type RpcContext,
  type RpcDuplex,
  type RpcStream,
} from "../src/index.js";
import { findRouterBinary } from "../src/router.js";
import {
  defineRpcClientService,
  isolateServices,
  MeshCallClientService,
  MeshCallHostService,
  renderCordisGlueModule,
  type CordisRpcClient,
} from "../src/cordis.js";
import { MeshCallWebClientService } from "../src/cordis-web.js";

const routerMissing = (() => {
  try {
    findRouterBinary();
    return false;
  } catch {
    return "Go Router binary not built";
  }
})();

async function waitFor(predicate: () => boolean, timeoutMs = 5_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 15));
  }
  throw new Error(`Timed out after ${timeoutMs}ms`);
}

const Msg = z.object({ text: z.string(), metaRole: z.string().optional(), instanceId: z.string().optional() });
const Chunk = z.object({ seq: z.number().int(), label: z.string() });
type Msg = z.infer<typeof Msg>;
type Chunk = z.infer<typeof Chunk>;

@service("cordis.v1.Demo", { targeted: true, description: "Demo service for meshcall/cordis." })
class DemoService {
  activeStreams = 0;
  activeDuplex = 0;

  constructor(private readonly label: string) {}

  @query({ description: "Echo a greeting with caller metadata.", input: { text: z.string() }, output: Msg })
  async echo(text: string, ctx: RpcContext): Promise<Msg> {
    return {
      text: `${this.label}:${text}`,
      metaRole: ctx.metadata["x-role"] ?? "",
      instanceId: ctx.instanceId,
    };
  }

  @stream({ description: "Live stream until cancelled.", input: { start: z.number().int() }, output: Chunk })
  async *ticks(start: number, ctx: RpcContext): AsyncIterable<Chunk> {
    this.activeStreams += 1;
    let seq = start;
    try {
      while (!ctx.signal.aborted) {
        yield { seq: seq++, label: this.label };
        await new Promise<void>((resolve) => {
          const timer = setTimeout(resolve, 20);
          ctx.signal.addEventListener("abort", () => {
            clearTimeout(timer);
            resolve();
          }, { once: true });
        });
      }
    } finally {
      this.activeStreams -= 1;
    }
  }

  @mutates({
    description: "Interactive duplex echo.",
    reason: "Tests Cordis Fiber cancellation of duplex channels.",
    input: {},
    streamInput: Msg,
    streamOutput: Msg,
  })
  async talk(channel: DuplexChannel<Msg, Msg>, ctx: RpcContext): Promise<void> {
    this.activeDuplex += 1;
    try {
      for await (const incoming of channel) {
        if (ctx.signal.aborted) return;
        await channel.send({ text: `dup:${this.label}:${incoming.text}` });
      }
    } finally {
      this.activeDuplex -= 1;
    }
  }
}

class DemoClient {
  readonly #instance: string;
  constructor(private readonly rpc: MeshCallRpc, instance: string) {
    this.#instance = instance;
  }
  withOptions(options: Omit<CallOptions, "instance">): DemoClient {
    return new DemoClient(this.rpc.withOptions(options), this.#instance);
  }
  echo(text: string, options?: Omit<CallOptions, "instance">): Promise<Msg> {
    return this.rpc.unary("cordis.v1.Demo", "echo", { text }, { idempotent: true, ...options, instance: this.#instance });
  }
  ticks(start: number, options?: Omit<CallOptions, "instance">): RpcStream<Chunk> {
    return this.rpc.serverStream("cordis.v1.Demo", "ticks", { start }, { idempotent: true, ...options, instance: this.#instance });
  }
  talk(options?: Omit<DuplexCallOptions, "instance">): RpcDuplex<Msg, Msg> {
    if (!this.rpc.duplex) throw new TypeError("duplex unsupported");
    return this.rpc.duplex("cordis.v1.Demo", "talk", {}, { ...options, instance: this.#instance });
  }
}

const DemoRpcPlugin = defineRpcClientService(DemoClient, {
  name: "rpc:demo",
  service: "cordis.v1.Demo",
  targeted: true,
});

declare module "cordis" {
  interface Context {
    "rpc:demo": CordisRpcClient<DemoClient>;
  }
}

test("meshcall/cordis/web bundles for browsers with zero Node imports", async () => {
  const entry = fileURLToPath(new URL("../src/cordis-web.js", import.meta.url));
  const result = await build({
    entryPoints: [entry],
    bundle: true,
    platform: "browser",
    format: "esm",
    write: false,
    logLevel: "silent",
  });
  const code = result.outputFiles[0]!.text;
  assert.doesNotMatch(code, /from\s*"node:|require\("(node:|ws)/u);
});

test("meshcall/cordis: unary, server_stream, duplex auto-cancellation, intercept merging & zero effect leak", { timeout: 20000, skip: routerMissing }, async (t) => {
  const root = new Context();
  t.after(async () => { await root.fiber.dispose(); });

  const demoSvc = new DemoService("node-a");
  const host = await root.use(MeshCallHostService, {
    scopes: { local: { instanceId: "inst-a", serveOptions: { accessLog: false } } },
  });
  await host.expose(demoSvc, { scopes: ["local"] });

  await root.use(MeshCallClientService, { router: host.getRouter("local") });
  await root.use(DemoRpcPlugin, { instance: "inst-a" });

  // 1. Unary + ctx.intercept + inject metadata merge + withOptions chaining
  const scoped = root.intercept("rpc:demo", {
    timeoutMs: 5_000,
    metadata: { "x-role": "scope-role" },
  });
  let echoRes: Msg | undefined;
  await scoped.use({
    inject: { "rpc:demo": { metadata: { "x-plugin": "p1", "x-role": "inject-role" } } },
    async apply(ctx) {
      echoRes = await ctx.rpc.demo.echo("hello");
    },
  });
  assert.equal(echoRes?.text, "node-a:hello");
  assert.equal(echoRes?.metaRole, "scope-role");
  assert.equal(echoRes?.instanceId, "inst-a");

  // 2. Server stream auto-cancels when consumer Fiber disposes
  const seenTicks: number[] = [];
  const tickFiber = root.use({
    inject: ["rpc:demo"] as const,
    apply(ctx) {
      const s = ctx.rpc.demo.ticks(10);
      void (async () => {
        try {
          for await (const item of s) seenTicks.push(item.seq);
        } catch {
          // cancelled
        }
      })();
    },
  });
  await tickFiber;
  await waitFor(() => seenTicks.length >= 2);
  assert.equal(demoSvc.activeStreams, 1);
  assert.ok(tickFiber.getEffects().some((e) => e.label === "meshcall.stream(cordis.v1.Demo/ticks)"));
  await tickFiber.dispose();
  await waitFor(() => demoSvc.activeStreams === 0);

  // 3. Duplex channel auto-cancels when consumer Fiber disposes
  const dupReplies: string[] = [];
  const dupFiber = root.use({
    inject: ["rpc:demo"] as const,
    async apply(ctx) {
      const ch = ctx.rpc.demo.talk();
      await ch.send({ text: "ping-1" });
      void (async () => {
        try {
          for await (const item of ch) dupReplies.push(item.text);
        } catch {
          // cancelled
        }
      })();
    },
  });
  await dupFiber;
  await waitFor(() => dupReplies.includes("dup:node-a:ping-1"));
  assert.equal(demoSvc.activeDuplex, 1);
  assert.ok(dupFiber.getEffects().some((e) => e.label === "meshcall.duplex(cordis.v1.Demo/talk)"));
  await dupFiber.dispose();
  await waitFor(() => demoSvc.activeDuplex === 0);

  // 4. Natural stream cancel cleans up effect entry on long-lived Fiber (zero leak)
  const cleanFiber = root.use({
    inject: ["rpc:demo"] as const,
    async apply(ctx) {
      const s = ctx.rpc.demo.ticks(0);
      const first = await s.next();
      assert.equal(first.done, false);
      await s.cancel("done");
    },
  });
  await cleanFiber;
  await waitFor(() => demoSvc.activeStreams === 0);
  assert.equal(cleanFiber.getEffects().filter((e) => e.label?.startsWith("meshcall.stream(")).length, 0);
});

test("meshcall/cordis: fail-closed authorize (bailAsync), cascade middleware, and isolateServices", { timeout: 20000, skip: routerMissing }, async (t) => {
  const root = new Context();
  t.after(async () => { await root.fiber.dispose(); });

  const svcA = new DemoService("A");
  const svcB = new DemoService("B");
  const host = await root.use(MeshCallHostService, {
    scopes: {
      devA: { instanceId: "dev-a", requireAuthorization: true, serveOptions: { accessLog: false } },
      devB: { instanceId: "dev-b", requireAuthorization: false, serveOptions: { accessLog: false } },
    },
  });
  await host.expose(svcA, { scopes: ["devA"] });
  await host.expose(svcB, { scopes: ["devB"] });

  const ctxA = isolateServices(root, ["meshcallClient", "rpc:demo"]);
  await ctxA.use(MeshCallClientService, { router: host.getRouter("devA") });
  await ctxA.use(DemoRpcPlugin, { instance: "dev-a" });

  const ctxB = isolateServices(root, ["meshcallClient", "rpc:demo"]);
  await ctxB.use(MeshCallClientService, { router: host.getRouter("devB") });
  await ctxB.use(DemoRpcPlugin, { instance: "dev-b" });

  // devB open; devA fails closed without an authorize listener
  assert.equal((await ctxB.rpc.demo.echo("hi")).text, "B:hi");
  await assert.rejects(
    () => ctxA.rpc.demo.echo("hi"),
    (err: unknown) => err instanceof MeshCallError && err.code === "permission_denied",
  );

  // Mount ACL + audit middleware plugins dynamically
  const audited: string[] = [];
  const aclFiber = root.use({
    inject: ["meshcallHost"] as const,
    apply(ctx) {
      ctx.meshcallHost.on("authorize", (inv) => {
        if (inv.scope !== "devA") return;
        return inv.rpc.metadata["x-role"] === "owner"
          ? { allow: true }
          : { allow: false, reason: "role_denied" };
      });
    },
  });
  const auditFiber = root.use({
    inject: ["meshcallHost"] as const,
    apply(ctx) {
      ctx.meshcallHost.on("invoke", async (inv, next) => {
        audited.push(`${inv.scope}:${inv.rpc.method}`);
        return next();
      });
    },
  });
  await Promise.all([aclFiber, auditFiber]);

  const ownerA = ctxA.intercept("rpc:demo", { metadata: { "x-role": "owner" } });
  assert.equal((await ownerA.rpc.demo.echo("ok")).text, "A:ok");
  assert.deepEqual(audited, ["devA:echo"]);

  await auditFiber.dispose();
  await ownerA.rpc.demo.echo("no-audit");
  assert.deepEqual(audited, ["devA:echo"]);

  await aclFiber.dispose();
  await assert.rejects(
    () => ownerA.rpc.demo.echo("blocked-again"),
    (err: unknown) => err instanceof MeshCallError && err.code === "permission_denied",
  );
});

test("meshcall/cordis/web: MeshCallWebClientService calls HTTP Router end-to-end", { timeout: 20000, skip: routerMissing }, async (t) => {
  const router = await LocalRouter.start({ port: 0 });
  const root = new Context();
  t.after(async () => {
    await root.fiber.dispose();
    await router.stop();
  });

  const host = await root.use(MeshCallHostService, {
    scopes: { http: { router, instanceId: "web-inst", serveOptions: { accessLog: false } } },
  });
  await host.expose(new DemoService("web"), { scopes: ["http"] });

  const webCtx = isolateServices(root, ["meshcallClient", "rpc:demo"]);
  await webCtx.use(MeshCallWebClientService, {
    router: router.httpUrl!,
    meshOptions: {
      reconnect: { initialDelayMs: 10, maxDelayMs: 50 },
      logger: { bind() { return this; }, log() {}, debug() {}, info() {}, warning() {}, error() {} },
    },
  });
  await webCtx.use(DemoRpcPlugin, { instance: "web-inst" });

  const res = await webCtx.rpc.demo.echo("from-web");
  assert.equal(res.text, "web:from-web");
});

test("renderCordisGlueModule emits compact typed Cordis v4 glue", () => {
  const rendered = renderCordisGlueModule(
    {
      protocol: "meshcall/1",
      services: [
        { name: "demo.v1.Admin", version: "1", targeted: false, methods: [{ name: "status", stream: "unary" }] },
        { name: "demo.v1.Device", version: "1", targeted: true, methods: [{ name: "watch", stream: "server_stream" }] },
      ],
    },
    { clientsImportPath: "./clients/index.js" },
  );
  assert.match(rendered, /from "meshcall\/cordis"/);
  assert.match(rendered, /export const AdminRpcPlugin = defineRpcClientService/);
  assert.match(rendered, /export const DeviceRpcPlugin = defineRpcClientService/);
  assert.match(rendered, /declare module "cordis"/);
  assert.match(rendered, /rpc: Namespace<this, "rpc">/);
});
