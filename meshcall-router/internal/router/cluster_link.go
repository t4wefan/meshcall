package router

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/coder/websocket"
)

// Node links: one WebSocket per pair of nodes (the smaller id dials), carrying
// the call frames of every call between them, multiplexed by call_id. A link
// is a *peer with role "node"; on the ingress node a forwarded route is
// {client: caller, link: the home node's link}, on the home node it is
// {client: link, instance: instance}.

const (
	linkPath = "/cluster/v1/link"
	// linkFrameSlack is what the ingress may add to a call.open (cluster_scope).
	linkFrameSlack   = 64 << 10
	linkPingInterval = 5 * time.Second
	linkIdleTimeout  = 15 * time.Second
)

type linkHello struct {
	Kind     string `json:"kind"`
	Protocol string `json:"protocol,omitempty"`
	Cluster  string `json:"cluster,omitempty"`
	NodeID   string `json:"node_id,omitempty"`
	Nonce    string `json:"nonce,omitempty"`
	Proof    string `json:"proof,omitempty"`
}

// proof binds both nonces and both ids, so it can be neither replayed nor
// reflected back to its sender.
func (c *cluster) proof(role, dialer, acceptor, dialerNonce, acceptorNonce string) string {
	mac := hmac.New(sha256.New, c.config.Key)
	for _, part := range []string{"meshcall-node-link", role, c.config.Name, dialer, acceptor, dialerNonce, acceptorNonce} {
		mac.Write([]byte(part))
		mac.Write([]byte{0})
	}
	return hex.EncodeToString(mac.Sum(nil))
}

func readHello(ctx context.Context, conn *websocket.Conn, kind string) (linkHello, error) {
	var h linkHello
	_, data, err := conn.Read(ctx)
	if err != nil {
		return h, err
	}
	if json.Unmarshal(data, &h) != nil || h.Kind != kind {
		return h, errors.New("expected " + kind)
	}
	return h, nil
}

func writeHello(ctx context.Context, conn *websocket.Conn, h linkHello) error {
	data, _ := json.Marshal(h)
	return conn.Write(ctx, websocket.MessageText, data)
}

func (c *cluster) serveLink(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != linkPath {
		http.NotFound(w, req)
		return
	}
	conn, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(int64(c.r.config.MaxFrameSize + linkFrameSlack))
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	refuse := func(reason string) {
		slog.Warn("node link refused", "reason", reason, "remote", req.RemoteAddr)
		_ = conn.Close(websocket.StatusPolicyViolation, reason)
	}
	hello, err := readHello(ctx, conn, "node.hello")
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	if hello.Protocol != Protocol || hello.Cluster != c.config.Name || hello.NodeID == "" || hello.NodeID == c.id || hello.Nonce == "" {
		refuse("node hello does not match this cluster")
		return
	}
	nonce := randomHex(16)
	ack := linkHello{Kind: "node.hello.ack", NodeID: c.id, Nonce: nonce, Proof: c.proof("acceptor", hello.NodeID, c.id, hello.Nonce, nonce)}
	if writeHello(ctx, conn, ack) != nil {
		_ = conn.CloseNow()
		return
	}
	auth, err := readHello(ctx, conn, "node.auth")
	expected := c.proof("dialer", hello.NodeID, c.id, hello.Nonce, nonce)
	if err != nil || !hmac.Equal([]byte(auth.Proof), []byte(expected)) {
		refuse("node link authentication failed")
		return
	}
	if writeHello(ctx, conn, linkHello{Kind: "node.ready"}) != nil {
		_ = conn.CloseNow()
		return
	}
	cancel()
	c.runLink(conn, hello.NodeID)
}

func (c *cluster) dialLoop(ctx context.Context, n *clusterNode) {
	defer c.wg.Done()
	backoff := 50 * time.Millisecond
	for ctx.Err() == nil {
		c.r.mu.Lock()
		addr := n.addr
		c.r.mu.Unlock()
		if addr != "" {
			if conn, err := c.dial(ctx, n.id, addr); err == nil {
				backoff = 50 * time.Millisecond
				c.runLink(conn, n.id)
			} else if ctx.Err() == nil {
				slog.Debug("node link dial failed", "node", n.id, "error", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}

func (c *cluster) dial(ctx context.Context, id, addr string) (*websocket.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scheme := "ws://"
	options := &websocket.DialOptions{}
	if c.config.ClientTLS != nil {
		scheme = "wss://"
		options.HTTPClient = &http.Client{Transport: &http.Transport{TLSClientConfig: c.config.ClientTLS}}
	}
	conn, _, err := websocket.Dial(dialCtx, scheme+addr+linkPath, options)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(int64(c.r.config.MaxFrameSize + linkFrameSlack))
	fail := func(err error) (*websocket.Conn, error) {
		_ = conn.CloseNow()
		return nil, err
	}
	nonce := randomHex(16)
	if err := writeHello(dialCtx, conn, linkHello{Kind: "node.hello", Protocol: Protocol, Cluster: c.config.Name, NodeID: c.id, Nonce: nonce}); err != nil {
		return fail(err)
	}
	ack, err := readHello(dialCtx, conn, "node.hello.ack")
	if err != nil {
		return fail(err)
	}
	if ack.NodeID != id || !hmac.Equal([]byte(ack.Proof), []byte(c.proof("acceptor", c.id, id, nonce, ack.Nonce))) {
		slog.Warn("node link: the node at the address did not prove the cluster key", "node", id, "address", addr)
		return fail(errors.New("node link authentication failed"))
	}
	if err := writeHello(dialCtx, conn, linkHello{Kind: "node.auth", Proof: c.proof("dialer", c.id, id, nonce, ack.Nonce)}); err != nil {
		return fail(err)
	}
	if _, err := readHello(dialCtx, conn, "node.ready"); err != nil {
		return fail(err)
	}
	return conn, nil
}

// runLink serves an authenticated link until it closes. A newer link to the
// same node replaces an older one; calls on the older one end with node_lost.
func (c *cluster) runLink(conn *websocket.Conn, id string) {
	r := c.r
	ctx, cancel := context.WithCancel(c.ctx)
	link := &peer{conn: conn, ctx: ctx, cancel: cancel, role: "node", id: id, out: newOutbox(r.config.OutboxSize), drops: &r.metrics.outboxDrops}
	r.mu.Lock()
	if c.ctx.Err() != nil {
		r.mu.Unlock()
		cancel()
		_ = conn.CloseNow()
		return
	}
	n := c.node(id)
	link.node = n
	previous := n.link
	n.link = link
	if previous != nil {
		previous.cancel()
		r.linkGone(previous)
	}
	r.mu.Unlock()
	slog.Info("node link up", "node", c.id, "peer", id)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		link.writeLoop(r.config.MaxFrameSize+linkFrameSlack, func() bool { return false })
	}()
	go func() {
		ticker := time.NewTicker(linkPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				link.send(frame{Kind: "ping", Nonce: randomHex(4)})
			}
		}
	}()
	for {
		read, idle := context.WithTimeout(ctx, linkIdleTimeout)
		f, err := readFrame(read, conn)
		idle()
		if err != nil {
			break
		}
		switch f.Kind {
		case "ping":
			link.send(frame{Kind: "pong", Nonce: f.Nonce})
		case "pong":
		default:
			r.forwardFromNode(link, f)
		}
	}
	cancel()
	link.out.close()
	_ = conn.CloseNow()
	<-writerDone
	r.mu.Lock()
	if n.link == link {
		n.link = nil
	}
	r.linkGone(link)
	r.mu.Unlock()
	slog.Info("node link down", "node", c.id, "peer", id)
}

// linkGone ends every call that crossed a link. Called under r.mu; safe to
// call twice for one link.
func (r *Router) linkGone(link *peer) {
	for id, rt := range r.routes {
		instID := ""
		if rt.instance != nil {
			instID = rt.instance.instanceID
		}
		switch {
		case rt.client == link:
			// The caller's node is gone: like a client disconnecting.
			if rt.dedup != nil && rt.dedup.route == rt {
				r.dedupFail(rt.dedup, nodeLost(id, instID), nil)
			}
			r.finishRoute(rt, "cancelled")
			r.endRoute(id, rt)
			rt.toInstance(frame{Kind: "call.cancel", CallID: id, Reason: "node_lost"})
		case rt.link == link:
			if rt.dedup != nil && rt.dedup.route == rt {
				r.dedupFail(rt.dedup, nodeLost(id, instID), rt.instance)
			}
			r.finishRoute(rt, "unavailable")
			r.endRoute(id, rt)
			rt.client.send(nodeLost(id, instID))
		}
	}
	for _, entry := range r.dedup {
		entry.waiters = slices.DeleteFunc(entry.waiters, func(w dedupWaiter) bool { return w.client == link })
	}
	for _, o := range r.offers {
		if o.link == link {
			r.endOffer(o)
			r.offerRefused(o, nodeLost(o.clientCall, o.tunnel.instanceID), "instance_lost")
		}
	}
}

func nodeLost(id, instance string) frame {
	if instance == "" {
		return routerError(id, "unavailable", "Lost the connection to the cluster node", true, "node_lost", "")
	}
	return routerError(id, "unavailable", "Lost the connection to the cluster node of instance "+instance, true, "node_lost", instance)
}

// forwardFromNode handles a call frame arriving over a link: a call another
// node forwards to an instance here, or the answer to one this node forwarded.
func (r *Router) forwardFromNode(link *peer, f frame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if link.ctx.Err() != nil {
		return
	}
	if f.Kind == "call.open" {
		r.openFromNode(link, f)
		return
	}
	if o := r.offers[f.CallID]; o != nil && o.link == link {
		r.answerOffer(o, f)
		return
	}
	if rt := r.forwarded[f.CallID]; rt != nil {
		if rt.link == link && allowedFrame("server", f) {
			r.relayFromInstance(rt, withCallID(f, rt.id))
		}
		return
	}
	rt := r.routes[f.CallID]
	switch {
	case rt == nil:
		if f.Kind == "call.cancel" {
			r.dedupCancelWaiter(link, f.CallID)
		}
	case rt.client == link && allowedFrame("client", f):
		r.relayFromClient(rt, f)
	case rt.link == link && allowedFrame("server", f):
		r.relayFromInstance(rt, f)
	}
}

// openFromNode routes a call the ingress node has already authenticated,
// authorised and annotated with the caller's identity. Called under r.mu.
func (r *Router) openFromNode(link *peer, f frame) {
	r.openFromNodeInner(link, f, false)
}

func (r *Router) openFromNodeInner(link *peer, f frame, fetched bool) {
	refuse := func(e frame) {
		r.refuse(f, e.Error.Code)
		link.send(e)
	}
	if r.routes[f.CallID] != nil {
		refuse(callError(f.CallID, "protocol_error", "Duplicate call_id", false))
		return
	}
	if r.draining {
		refuse(routerError(f.CallID, "unavailable", "Router is shutting down", true, "router_draining", ""))
		return
	}
	if f.InstanceID != "" {
		// Case 1: targeted call (or TunnelHost call) to an instance on this node.
		var instance *peer
		if f.Service == TunnelHostService {
			instance = r.instances[f.InstanceID]
			if instance == nil || instance.home != nil {
				refuse(routerError(f.CallID, "unavailable", "Instance "+f.InstanceID+" is offline", true, "instance_offline", f.InstanceID))
				return
			}
			if !slices.Contains(instance.capabilities, TunnelCapability) {
				refuse(routerError(f.CallID, "permission_denied", "Instance "+f.InstanceID+" does not accept tunnels", false, "tunnel_rejected", f.InstanceID))
				return
			}
		} else {
			var refusal *frame
			instance, refusal = r.targetInstanceByID(f, f.InstanceID, false)
			if refusal != nil {
				refuse(*refusal)
				return
			}
			if instance.home != nil {
				// The ingress's directory is behind: the instance moved.
				refuse(routerError(f.CallID, "unavailable", "Instance "+f.InstanceID+" is on another cluster node", true, "instance_offline", f.InstanceID))
				return
			}
		}
		if tid := forwardedTunnelID(f.Metadata); tid != "" {
			t := r.tunnels[tid]
			if t == nil && !fetched && r.cluster != nil && r.cluster.storeReachable() {
				// Watch lag: fetch the newly opened tunnel directly from the cluster store once.
				c := r.cluster
				key := c.tunnelKey(tid)
				go func() {
					ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
					val, found, err := c.config.Store.Get(ctx, key)
					cancel()
					c.observe(err)
					r.mu.Lock()
					defer r.mu.Unlock()
					if link.ctx.Err() != nil {
						return
					}
					if err == nil && found {
						c.tunnelPut(tid, val)
					}
					r.openFromNodeInner(link, f, true)
				}()
				return
			}
			if t == nil || t.closed || t.host != instance {
				refuse(routerError(f.CallID, "unavailable", "Instance "+f.InstanceID+" is offline", true, "instance_offline", f.InstanceID))
				return
			}
		}
		scope := f.ClusterScope
		f.ClusterScope, f.ClusterTarget, f.raw = "", "", nil
		key := ""
		if f.Idempotency != "" && r.methodStream(f.Service, f.Method) == "unary" && f.Sealed == "" {
			key = dedupKeyFor(f, scope)
			if entry := r.dedupLookup(key); entry != nil {
				if entry.result != nil {
					link.send(withCallID(*entry.result, f.CallID))
					return
				}
				if entry.route != nil {
					entry.waiters = append(entry.waiters, dedupWaiter{client: link, callID: f.CallID})
					link.calls++
					return
				}
				r.dedupRemove(entry)
			}
		}
		rt := &route{id: f.CallID, service: f.Service, method: f.Method, started: time.Now(), client: link, instance: instance, index: -1}
		r.routes[f.CallID] = rt
		instance.inflight++
		link.calls++
		if f.TimeoutMS != nil {
			r.track(rt, time.Duration(*f.TimeoutMS)*time.Millisecond)
		}
		if key != "" {
			r.dedupInsert(key, rt)
		}
		r.cluster.forwardedIn.Add(1)
		instance.send(f)
		return
	}

	if f.ClusterTarget != "" {
		// Case 2: untargeted call routed to a specific instance on this node.
		instance, refusal := r.targetInstanceByID(f, f.ClusterTarget, true)
		if refusal != nil {
			refuse(*refusal)
			return
		}
		if instance.home != nil {
			refuse(routerError(f.CallID, "unavailable", "Instance "+f.ClusterTarget+" is on another cluster node", true, "instance_offline", f.ClusterTarget))
			return
		}
		f.ClusterScope, f.ClusterTarget, f.raw = "", "", nil
		rt := &route{id: f.CallID, service: f.Service, method: f.Method, started: time.Now(), client: link, instance: instance, index: -1}
		r.routes[f.CallID] = rt
		instance.inflight++
		link.calls++
		if f.TimeoutMS != nil {
			r.track(rt, time.Duration(*f.TimeoutMS)*time.Millisecond)
		}
		r.cluster.forwardedIn.Add(1)
		instance.send(f)
		return
	}

	// Case 3: untargeted keyed unary call delegated to this node as dedup owner.
	if f.Idempotency == "" || r.methodStream(f.Service, f.Method) != "unary" || f.Sealed != "" {
		refuse(callError(f.CallID, "protocol_error", "A node link carries only targeted calls or keyed unary calls", false))
		return
	}
	scope := f.ClusterScope
	f.ClusterScope, f.ClusterTarget, f.raw = "", "", nil
	key := dedupKeyFor(f, scope)
	var avoid *peer
	if entry := r.dedupLookup(key); entry != nil {
		if entry.result != nil {
			link.send(withCallID(*entry.result, f.CallID))
			return
		}
		if entry.route != nil {
			entry.waiters = append(entry.waiters, dedupWaiter{client: link, callID: f.CallID})
			link.calls++
			return
		}
		avoid = entry.lastInstance
		r.dedupRemove(entry)
	}
	instance, isProbe, refusal := r.selectInstance(f, avoid)
	if refusal != nil {
		refuse(*refusal)
		return
	}
	rt := &route{id: f.CallID, service: f.Service, method: f.Method, started: time.Now(), client: link, instance: instance, probe: isProbe, index: -1}
	var slack time.Duration
	if instance.home != nil {
		rt.link, slack = instance.home.link, clusterDeadlineSlack
		if rt.client == rt.link {
			rt.outID = "meshcall-hop-" + randomHex(12)
			r.forwarded[rt.outID] = rt
		}
		f.ClusterTarget = instance.instanceID
		r.cluster.forwardedOut.Add(1)
	}
	r.routes[f.CallID] = rt
	instance.inflight++
	link.calls++
	if f.TimeoutMS != nil {
		r.track(rt, time.Duration(*f.TimeoutMS)*time.Millisecond+slack)
	}
	r.dedupInsert(key, rt)
	r.cluster.forwardedIn.Add(1)
	rt.toInstance(f)
}

func forwardedTunnelID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var metadata map[string]string
	if json.Unmarshal(raw, &metadata) != nil {
		return ""
	}
	return metadata[tunnelIDKey]
}
