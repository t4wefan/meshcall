package meshcall

import (
	"encoding/json"
	"strings"
	"time"
)

const routerEndpointsService = "meshcall.router.v1.Endpoints"

type discoveredEndpointInfo struct {
	URL  string `json:"url"`
	Node string `json:"node,omitempty"`
}

type discoveredEndpointsResponse struct {
	Endpoints           []discoveredEndpointInfo `json:"endpoints"`
	RefreshAfterSeconds int                      `json:"refresh_after_seconds"`
	Stale               bool                     `json:"stale,omitempty"`
}

func isWSURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "ws://") || strings.HasPrefix(lower, "wss://")
}

// filterDiscoveredEndpoints extracts reachable alternate Router WebSocket URLs
// from an Endpoints/list payload, excluding the currently active node/URL and
// never downgrading wss:// to ws://.
func filterDiscoveredEndpoints(activeURL string, payload json.RawMessage) ([]endpoint, time.Duration, bool) {
	var resp discoveredEndpointsResponse
	if json.Unmarshal(payload, &resp) != nil {
		return nil, 0, false
	}
	requireTLS := strings.HasPrefix(strings.ToLower(activeURL), "wss://")
	answeringNode := ""
	if len(resp.Endpoints) > 0 {
		answeringNode = resp.Endpoints[0].Node
	}
	seen := map[string]bool{activeURL: true}
	var others []endpoint
	for _, entry := range resp.Endpoints {
		if entry.Node != "" && answeringNode != "" && entry.Node == answeringNode {
			continue
		}
		if seen[entry.URL] || !isWSURL(entry.URL) {
			continue
		}
		if requireTLS && strings.HasPrefix(strings.ToLower(entry.URL), "ws://") {
			continue
		}
		ep, err := parseEndpoint(entry.URL)
		if err != nil {
			continue
		}
		seen[entry.URL] = true
		others = append(others, ep)
	}
	refresh := time.Duration(resp.RefreshAfterSeconds) * time.Second
	if refresh < time.Second {
		if resp.RefreshAfterSeconds <= 0 {
			refresh = 60 * time.Second
		} else {
			refresh = time.Second
		}
	}
	return others, refresh, true
}

func buildFailoverCandidates(discovered, configured []endpoint, cursor int, activeURL string) []endpoint {
	seen := make(map[string]bool, len(discovered)+len(configured))
	out := make([]endpoint, 0, len(discovered)+len(configured))
	for _, ep := range discovered {
		if !seen[ep.text] {
			seen[ep.text] = true
			out = append(out, ep)
		}
	}
	var activeEp *endpoint
	if len(configured) > 0 {
		for offset := range configured {
			ep := configured[(cursor+offset)%len(configured)]
			if activeURL != "" && ep.text == activeURL {
				cp := ep
				activeEp = &cp
				continue
			}
			if !seen[ep.text] {
				seen[ep.text] = true
				out = append(out, ep)
			}
		}
	}
	if activeEp != nil && !seen[activeEp.text] {
		out = append(out, *activeEp)
	}
	return out
}
