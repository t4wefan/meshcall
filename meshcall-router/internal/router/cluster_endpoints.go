package router

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	EndpointsService        = "meshcall.router.v1.Endpoints"
	DefaultEndpointsRefresh = 60 * time.Second
)

// EndpointInfo describes one edge Router reachable by external clients and instances.
type EndpointInfo struct {
	URL  string `json:"url"`
	Node string `json:"node,omitempty"`
}

// EndpointsResponse is returned by meshcall.router.v1.Endpoints/list.
type EndpointsResponse struct {
	Endpoints           []EndpointInfo `json:"endpoints"`
	RefreshAfterSeconds int            `json:"refresh_after_seconds"`
	Stale               bool           `json:"stale,omitempty"`
}

func validatePublicURLs(urls []string) ([]string, error) {
	if len(urls) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(urls))
	out := make([]string, 0, len(urls))
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parsed, err := url.Parse(trimmed)
		if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
			return nil, fmt.Errorf("cluster public url must be ws:// or wss:// with host, got %q", raw)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out, nil
}

// Called under Router.mu.
func (r *Router) endpoints(p *peer, f frame) {
	fail := func(code, message string) { p.send(callError(f.CallID, code, message, false)) }
	if f.Method != "list" {
		fail("method_not_found", "Unknown Endpoints method "+f.Method)
		return
	}
	var request struct{}
	if !readRequest(f.Payload, &request) {
		fail("invalid_argument", "list expects an empty object")
		return
	}
	refresh := r.config.EndpointsRefresh
	if refresh <= 0 {
		refresh = DefaultEndpointsRefresh
	}
	refreshSeconds := max(1, int(refresh/time.Second))

	list := []EndpointInfo{}
	seen := make(map[string]bool)
	appendURLs := func(nodeID string, urls []string) {
		for _, u := range urls {
			if seen[u] {
				continue
			}
			seen[u] = true
			list = append(list, EndpointInfo{URL: u, Node: nodeID})
		}
	}

	stale := false
	if r.cluster == nil {
		appendURLs("", r.config.PublicURLs)
	} else {
		appendURLs(r.cluster.id, r.config.PublicURLs)
		type scoredNode struct {
			id    string
			urls  []string
			score uint64
		}
		others := make([]scoredNode, 0, len(r.cluster.nodes))
		for id, n := range r.cluster.nodes {
			if len(n.publicURLs) == 0 {
				continue
			}
			digest := sha256.Sum256([]byte(id + "\x00" + p.id))
			others = append(others, scoredNode{
				id:    id,
				urls:  n.publicURLs,
				score: binary.BigEndian.Uint64(digest[:8]),
			})
		}
		slices.SortFunc(others, func(a, b scoredNode) int {
			if a.score > b.score {
				return -1
			}
			if a.score < b.score {
				return 1
			}
			return strings.Compare(a.id, b.id)
		})
		for _, n := range others {
			appendURLs(n.id, n.urls)
		}
		stale = !r.cluster.storeReachable()
	}

	payload, err := json.Marshal(EndpointsResponse{
		Endpoints:           list,
		RefreshAfterSeconds: refreshSeconds,
		Stale:               stale,
	})
	if err != nil {
		fail("internal", "Could not encode endpoints result")
		return
	}
	p.send(frame{Kind: "call.result", CallID: f.CallID, Payload: payload})
}
