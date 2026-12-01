package io.github.t4wefan.meshcall

import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.doubleOrNull
import java.net.URI

internal const val ENDPOINTS_SERVICE: String = "meshcall.router.v1.Endpoints"

internal data class DiscoveredEndpoints(val others: List<String>, val refreshAfterMs: Long)

internal fun isWebSocketUrl(raw: String?): Boolean {
    if (raw == null) return false
    val lower = raw.lowercase()
    if (!lower.startsWith("ws://") && !lower.startsWith("wss://")) return false
    return runCatching { !URI(raw).host.isNullOrBlank() }.getOrDefault(false)
}

/**
 * Filter an `Endpoints/list` payload to usable alternate WebSocket URLs,
 * excluding the currently active URL/node and never downgrading `wss://` to `ws://`.
 */
internal fun filterDiscoveredEndpoints(activeUrl: String, payload: JsonElement?): DiscoveredEndpoints? {
    val record = payload as? JsonObject ?: return null
    val entries = record["endpoints"] as? JsonArray ?: return null
    val requireTls = activeUrl.lowercase().startsWith("wss://")
    val answeringNode = (entries.firstOrNull() as? JsonObject)
        ?.get("node")
        ?.let { (it as? JsonPrimitive)?.takeIf { p -> p.isString }?.contentOrNull }
        ?: ""

    val seen = HashSet<String>().apply { add(activeUrl) }
    val others = ArrayList<String>()
    for (item in entries) {
        val entry = item as? JsonObject ?: continue
        val node = (entry["node"] as? JsonPrimitive)?.takeIf { it.isString }?.contentOrNull ?: ""
        if (node.isNotEmpty() && answeringNode.isNotEmpty() && node == answeringNode) continue
        val url = (entry["url"] as? JsonPrimitive)?.takeIf { it.isString }?.contentOrNull ?: continue
        if (url in seen || !isWebSocketUrl(url)) continue
        if (requireTls && url.lowercase().startsWith("ws://")) continue
        seen.add(url)
        others.add(url)
    }

    val rawRefresh = (record["refresh_after_seconds"] as? JsonPrimitive)
        ?.takeIf { !it.isString }
        ?.doubleOrNull
    val refreshAfterMs = if (rawRefresh != null && rawRefresh.isFinite() && rawRefresh > 0.0) {
        maxOf(1_000L, Math.round(rawRefresh * 1000.0))
    } else {
        60_000L
    }
    return DiscoveredEndpoints(others, refreshAfterMs)
}

internal fun buildFailoverEndpoints(
    discovered: List<String>,
    configured: List<String>,
    cursor: Int,
    activeUrl: String?,
): List<String> {
    val seen = HashSet<String>()
    val out = ArrayList<String>(discovered.size + configured.size)
    for (url in discovered) {
        if (seen.add(url)) out.add(url)
    }
    var activeFallback: String? = null
    if (configured.isNotEmpty()) {
        for (offset in configured.indices) {
            val ep = configured[(cursor + offset) % configured.size]
            if (activeUrl != null && ep == activeUrl) {
                activeFallback = ep
                continue
            }
            if (seen.add(ep)) out.add(ep)
        }
    }
    if (activeFallback != null && seen.add(activeFallback)) {
        out.add(activeFallback)
    }
    return out
}
