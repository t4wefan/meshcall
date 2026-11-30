import type { WebSocketEndpoint } from "./endpoint.js";

export const ENDPOINTS_SERVICE = "meshcall.router.v1.Endpoints";

export function isWebSocketUrl(endpoint: WebSocketEndpoint | undefined): endpoint is string {
  if (typeof endpoint !== "string") return false;
  const lower = endpoint.toLowerCase();
  return lower.startsWith("ws://") || lower.startsWith("wss://");
}

export interface DiscoveredEndpoints {
  readonly others: string[];
  readonly refreshAfterMs: number;
}

/**
 * Filter an Endpoints/list payload to usable alternate WebSocket URLs,
 * excluding the currently active URL/node and never downgrading `wss://` to `ws://`.
 */
export function filterDiscoveredEndpoints(activeUrl: string, payload: unknown): DiscoveredEndpoints | undefined {
  if (typeof payload !== "object" || payload === null || Array.isArray(payload)) {
    return undefined;
  }
  const record = payload as { readonly endpoints?: unknown; readonly refresh_after_seconds?: unknown };
  if (!Array.isArray(record.endpoints)) {
    return undefined;
  }
  const requireTls = activeUrl.toLowerCase().startsWith("wss://");
  let answeringNode = "";
  if (record.endpoints.length > 0 && typeof record.endpoints[0] === "object" && record.endpoints[0] !== null) {
    const firstNode = (record.endpoints[0] as { readonly node?: unknown }).node;
    if (typeof firstNode === "string") {
      answeringNode = firstNode;
    }
  }
  const seen = new Set<string>([activeUrl]);
  const others: string[] = [];
  for (const item of record.endpoints) {
    if (typeof item !== "object" || item === null) continue;
    const entry = item as { readonly url?: unknown; readonly node?: unknown };
    if (typeof entry.node === "string" && entry.node !== "" && answeringNode !== "" && entry.node === answeringNode) {
      continue;
    }
    if (typeof entry.url !== "string" || seen.has(entry.url) || !isWebSocketUrl(entry.url)) {
      continue;
    }
    if (requireTls && entry.url.toLowerCase().startsWith("ws://")) {
      continue;
    }
    seen.add(entry.url);
    others.push(entry.url);
  }
  const rawRefresh = record.refresh_after_seconds;
  const refreshAfterMs = typeof rawRefresh === "number" && Number.isFinite(rawRefresh) && rawRefresh > 0
    ? Math.max(1000, Math.round(rawRefresh * 1000))
    : 60_000;
  return { others, refreshAfterMs };
}

export function buildFailoverEndpoints(
  discovered: ReadonlyArray<string>,
  configured: ReadonlyArray<WebSocketEndpoint>,
  cursor: number,
  activeUrl: string | undefined,
): WebSocketEndpoint[] {
  const seen = new Set<WebSocketEndpoint>();
  const out: WebSocketEndpoint[] = [];
  for (const url of discovered) {
    if (!seen.has(url)) {
      seen.add(url);
      out.push(url);
    }
  }
  let activeFallback: WebSocketEndpoint | undefined;
  if (configured.length > 0) {
    for (let offset = 0; offset < configured.length; offset += 1) {
      const ep = configured[(cursor + offset) % configured.length] as WebSocketEndpoint;
      if (activeUrl !== undefined && ep === activeUrl) {
        activeFallback = ep;
        continue;
      }
      if (!seen.has(ep)) {
        seen.add(ep);
        out.push(ep);
      }
    }
  }
  if (activeFallback !== undefined && !seen.has(activeFallback)) {
    out.push(activeFallback);
  }
  return out;
}
