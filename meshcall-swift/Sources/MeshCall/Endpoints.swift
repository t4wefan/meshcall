import Foundation

let endpointsService = "meshcall.router.v1.Endpoints"

struct DiscoveredEndpoints: Sendable, Equatable {
    let others: [URL]
    let refreshAfter: Duration
}

/// Filter an `Endpoints/list` payload to usable alternate WebSocket URLs,
/// excluding the currently active URL/node and never downgrading `wss://` to `ws://`.
func filterDiscoveredEndpoints(activeURL: URL, payload: JSONValue) -> DiscoveredEndpoints? {
    guard let record = payload.objectValue, let entries = record["endpoints"]?.arrayValue else {
        return nil
    }
    let requireTLS = activeURL.scheme?.lowercased() == "wss"
    let answeringNode = entries.first?.objectValue?["node"]?.stringValue ?? ""
    var seen: Set<String> = [activeURL.absoluteString]
    var others: [URL] = []
    for item in entries {
        guard let entry = item.objectValue else { continue }
        if let node = entry["node"]?.stringValue, !node.isEmpty, !answeringNode.isEmpty, node == answeringNode {
            continue
        }
        guard let raw = entry["url"]?.stringValue,
              !seen.contains(raw),
              let url = URL(string: raw),
              let scheme = url.scheme?.lowercased(),
              scheme == "ws" || scheme == "wss",
              let host = url.host,
              !host.isEmpty
        else { continue }
        if requireTLS && scheme == "ws" {
            continue
        }
        seen.insert(raw)
        others.append(url)
    }

    let refreshSeconds: Double? = switch record["refresh_after_seconds"] {
    case .int(let value) where value > 0:
        Double(value)
    case .double(let value) where value.isFinite && value > 0:
        value
    default:
        nil
    }
    let refreshAfter: Duration = if let seconds = refreshSeconds {
        .milliseconds(max(1000, Int64((seconds * 1000.0).rounded())))
    } else {
        .seconds(60)
    }
    return DiscoveredEndpoints(others: others, refreshAfter: refreshAfter)
}

/// Order failover candidates: discovered alternate edges first, then configured
/// endpoints from `cursor` (holding `activeURL` aside for last), deduplicated.
func buildFailoverEndpoints(discovered: [URL], configured: [URL], cursor: Int, activeURL: URL?) -> [URL] {
    var seen: Set<String> = []
    var out: [URL] = []
    for url in discovered {
        if seen.insert(url.absoluteString).inserted {
            out.append(url)
        }
    }
    var activeFallback: URL?
    if !configured.isEmpty {
        for offset in 0..<configured.count {
            let ep = configured[(cursor + offset) % configured.count]
            if let activeURL, ep == activeURL {
                activeFallback = ep
                continue
            }
            if seen.insert(ep.absoluteString).inserted {
                out.append(ep)
            }
        }
    }
    if let activeFallback, seen.insert(activeFallback.absoluteString).inserted {
        out.append(activeFallback)
    }
    return out
}
