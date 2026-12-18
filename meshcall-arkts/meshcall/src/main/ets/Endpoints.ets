import { JsonObject, JsonValue } from "./JsonValue";
import { isValidWsUrl } from "./Options";

export const ENDPOINTS_SERVICE: string = "meshcall.router.v1.Endpoints";

export class DiscoveredEndpoints {
  public readonly others: Array<string>;
  public readonly refreshAfterMs: number;

  public constructor(others: Array<string>, refreshAfterMs: number) {
    this.others = others;
    this.refreshAfterMs = refreshAfterMs;
  }
}

/**
 * Filter an Endpoints/list payload to usable alternate WebSocket URLs,
 * excluding the currently active URL/node and never downgrading wss:// to ws://.
 */
export function filterDiscoveredEndpoints(activeUrl: string, payload: JsonValue): DiscoveredEndpoints | null {
  const rec: JsonObject | undefined = payload.asObject();
  if (rec === undefined) {
    return null;
  }
  const entries: Array<JsonValue> | undefined = rec.get("endpoints")?.asArray();
  if (entries === undefined) {
    return null;
  }
  const requireTls: boolean = activeUrl.toLowerCase().startsWith("wss://");
  const answeringNode: string = entries.length > 0 ? (entries[0].asObject()?.get("node")?.asString() ?? "") : "";
  const seen = new Set<string>([activeUrl]);
  const others: Array<string> = [];

  for (let i = 0; i < entries.length; i++) {
    const entry: JsonObject | undefined = entries[i].asObject();
    if (entry === undefined) {
      continue;
    }
    const node: string | undefined = entry.get("node")?.asString();
    if (node !== undefined && node.length > 0 && answeringNode.length > 0 && node === answeringNode) {
      continue;
    }
    const raw: string | undefined = entry.get("url")?.asString();
    if (raw === undefined || seen.has(raw) || !isValidWsUrl(raw)) {
      continue;
    }
    if (requireTls && raw.toLowerCase().startsWith("ws://")) {
      continue;
    }
    seen.add(raw);
    others.push(raw);
  }

  const refreshVal: JsonValue | undefined = rec.get("refresh_after_seconds");
  let refreshAfterMs: number = 60000;
  if (refreshVal !== undefined) {
    const secs: number | undefined = refreshVal.asNumber();
    if (secs !== undefined && Number.isFinite(secs) && secs > 0) {
      refreshAfterMs = Math.max(1000, Math.round(secs * 1000));
    }
  }
  return new DiscoveredEndpoints(others, refreshAfterMs);
}

/**
 * Order failover candidates: discovered alternate edges first, then configured
 * endpoints from cursor (holding activeUrl aside for last), deduplicated.
 */
export function buildFailoverEndpoints(
  discovered: Array<string>,
  configured: Array<string>,
  cursor: number,
  activeUrl: string | null,
): Array<string> {
  const seen = new Set<string>();
  const out: Array<string> = [];
  for (let i = 0; i < discovered.length; i++) {
    const u: string = discovered[i];
    if (!seen.has(u)) {
      seen.add(u);
      out.push(u);
    }
  }
  let activeFallback: string | null = null;
  if (configured.length > 0) {
    for (let offset = 0; offset < configured.length; offset++) {
      const ep: string = configured[(cursor + offset) % configured.length];
      if (activeUrl !== null && ep === activeUrl) {
        activeFallback = ep;
        continue;
      }
      if (!seen.has(ep)) {
        seen.add(ep);
        out.push(ep);
      }
    }
  }
  if (activeFallback !== null && !seen.has(activeFallback)) {
    seen.add(activeFallback);
    out.push(activeFallback);
  }
  return out;
}
