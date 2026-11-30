import assert from "node:assert/strict";
import { once } from "node:events";
import test from "node:test";
import { WebSocketServer, type WebSocket } from "ws";

import {
  MeshCallClient,
  MeshCallServer,
  method,
  PROTOCOL_VERSION,
  service,
  z,
} from "../src/index.js";
import { decodeFrame, encodeFrame } from "../src/protocol.js";
import { ENDPOINTS_SERVICE, filterDiscoveredEndpoints } from "../src/endpoints.js";

const ECHO = "demo.v1.Echo";
const PingReq = z.object({}).meta({ id: "PingReq" });
const PingResp = z.object({ ok: z.boolean() }).meta({ id: "PingResp" });

@service(ECHO, { description: "Echo service." })
class EchoService {
  @method({ description: "Ping.", request: PingReq, response: PingResp })
  public async ping(): Promise<{ ok: boolean }> {
    return { ok: true };
  }
}

test("filterDiscoveredEndpoints excludes active node/url and never downgrades wss", () => {
  const filtered = filterDiscoveredEndpoints("wss://edge1.example:8765", {
    endpoints: [
      { url: "wss://edge1.example:8765", node: "n1" },
      { url: "wss://edge1-alt.example:8765", node: "n1" },
      { url: "ws://insecure.example:8765", node: "n2" },
      { url: "unix:///tmp/ignore.sock", node: "n3" },
      { url: "wss://edge2.example:8765", node: "n2" },
      { url: "wss://edge2.example:8765", node: "n2" },
      { url: "wss://edge3.example:8765", node: "n3" },
    ],
    refresh_after_seconds: 15,
  });
  assert.deepEqual(filtered, {
    others: ["wss://edge2.example:8765", "wss://edge3.example:8765"],
    refreshAfterMs: 15_000,
  });

  const wsFiltered = filterDiscoveredEndpoints("ws://edge1.example:8765", {
    endpoints: [
      { url: "ws://edge1.example:8765", node: "n1" },
      { url: "ws://edge2.example:8765", node: "n2" },
      { url: "wss://edge3.example:8765", node: "n3" },
    ],
    refresh_after_seconds: 0,
  });
  assert.deepEqual(wsFiltered, {
    others: ["ws://edge2.example:8765", "wss://edge3.example:8765"],
    refreshAfterMs: 60_000,
  });
});

async function startFakeEdge(
  endpointsFn: () => Array<{ url: string; node: string }>,
): Promise<{ url: string; stop: () => Promise<void> }> {
  const sockets = new Set<WebSocket>();
  const wss = new WebSocketServer({ host: "127.0.0.1", port: 0 });
  await once(wss, "listening");
  wss.on("connection", (socket) => {
    sockets.add(socket);
    socket.once("close", () => sockets.delete(socket));
    let instId = "";
    socket.on("message", (data) => {
      const frame = decodeFrame(data);
      if (frame.kind === "hello") {
        instId = frame.instance_id ?? "";
        socket.send(encodeFrame({ kind: "hello.ack", protocol: PROTOCOL_VERSION, connection_id: "c1" }));
      } else if (frame.kind === "server.register") {
        socket.send(encodeFrame({ kind: "server.register.ack", instance_id: instId }));
      } else if (frame.kind === "ping") {
        socket.send(encodeFrame({ kind: "pong", nonce: frame.nonce }));
      } else if (frame.kind === "call.open") {
        if (frame.service === ENDPOINTS_SERVICE && frame.method === "list") {
          socket.send(encodeFrame({
            kind: "call.result",
            call_id: frame.call_id,
            payload: { endpoints: endpointsFn(), refresh_after_seconds: 60 },
          }));
        } else {
          socket.send(encodeFrame({ kind: "call.result", call_id: frame.call_id, payload: { ok: true } }));
        }
      }
    });
  });
  const addr = wss.address();
  assert.ok(typeof addr === "object" && addr !== null);
  const url = "ws://127.0.0.1:" + addr.port;
  const stop = async () => {
    for (const s of sockets) s.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  };
  return { url, stop };
}

test("TypeScript client and server automatically fail over to discovered Endpoints", { timeout: 10_000 }, async (t) => {
  let urlA = "";
  let urlB = "";
  const edgeB = await startFakeEdge(() => [{ url: urlB, node: "nb" }]);
  urlB = edgeB.url;
  const edgeA = await startFakeEdge(() => [{ url: urlA, node: "na" }, { url: urlB, node: "nb" }]);
  urlA = edgeA.url;
  let edgeAStopped = false;
  t.after(async () => {
    if (!edgeAStopped) await edgeA.stop();
    await edgeB.stop();
  });

  const policy = { initialDelayMs: 10, maxDelayMs: 50 };
  const client = new MeshCallClient(urlA, undefined, { reconnect: policy });
  const server = new MeshCallServer({
    services: [new EchoService()],
    router: { endpoint: urlA },
    reconnect: policy,
  });
  t.after(async () => {
    await client.close();
    await server.close();
  });

  await client.connect();
  await server.start();

  const waitUntil = async (fn: () => boolean, timeoutMs = 2_000) => {
    const deadline = performance.now() + timeoutMs;
    while (performance.now() < deadline) {
      if (fn()) return;
      await new Promise((r) => setTimeout(r, 10));
    }
    throw new Error("timed out waiting for condition");
  };

  // Initial call triggers/waits for background Endpoints/list on A.
  const first = await client.unary<Record<string, never>, { ok: boolean }>(ECHO, "ping", {});
  assert.deepEqual(first, { ok: true });
  await waitUntil(() => (server.routerEndpoints.length === 1));

  // Give background refresh a moment to store discovered B before stopping A.
  await waitUntil(() => (client as unknown as { discoveredOther: string[] }).discoveredOther.length === 1);
  await waitUntil(() =>
    (server as unknown as { routerLinks: Array<{ discoveredOther: string[] }> }).routerLinks[0]?.discoveredOther.length === 1);

  // Stop edge A cleanly (terminates client and server sockets on A).
  edgeAStopped = true;
  await edgeA.stop();
  await waitUntil(() => (client as unknown as { socket: unknown }).socket === undefined);

  const afterFailover = await client.unary<Record<string, never>, { ok: boolean }>(ECHO, "ping", {});
  assert.deepEqual(afterFailover, { ok: true });
  assert.equal(client.endpoint, urlB);

  await waitUntil(() => server.routerConnected && server.routerEndpoints[0] === urlB, 3_000);
});
