package router

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A Router cluster (docs/router.md → Router cluster): nodes share membership
// and the instance directory through a ClusterStore and forward calls to each
// other over node links (cluster_link.go). Connections, routes, flow-control
// credit, breakers and balancing state stay on the node that owns them.
//
// An instance on another node is a *peer with home set and no connection: it
// sits in r.instances and the pools like a local one, so the Registry, the
// HTTP API and registration compatibility checks see the whole cluster, and
// its calls go over the home node's link.

// ClusterConfig makes a Router one node of a cluster.
type ClusterConfig struct {
	Store ClusterStore
	// Name separates clusters sharing one store (key prefix); default "meshcall".
	Name string
	// NodeID names this node; default random. Two live nodes cannot share it.
	NodeID string
	// Listen is the TCP address node links are accepted on; keep it on the
	// cluster's private network. Advertise is the address other nodes dial
	// (default: the bound Listen address, which must then not be unspecified).
	Listen    string
	Advertise string
	// Key authenticates node links (at least 16 bytes, the same on every node).
	Key []byte
	// TLS, when set, serves node links over TLS; ClientTLS dials them.
	TLS       *tls.Config
	ClientTLS *tls.Config
	// LeaseTTL bounds how long a lost node's instances stay in the directory.
	LeaseTTL time.Duration
	// OfflineGrace is how long calls to a lost node's instances get the
	// retryable instance_offline before instance_unknown.
	OfflineGrace time.Duration
	// StoreGrace is how long cached temporary tokens and tunnels continue
	// authenticating new connections while the cluster store is unreachable.
	StoreGrace time.Duration
}

const (
	DefaultClusterLeaseTTL     = 10 * time.Second
	DefaultClusterOfflineGrace = 60 * time.Second
	DefaultClusterStoreGrace   = 5 * time.Minute
	clusterOpTimeout           = 3 * time.Second
	// maxDirectoryEntry keeps an instance's registration (contracts included)
	// well under etcd's default request limit of 1.5 MiB.
	maxDirectoryEntry = 1 << 20
	// clusterDeadlineSlack lets the home node's deadline, which also cancels
	// the instance, fire before the ingress node's backstop.
	clusterDeadlineSlack = time.Second
	// Cluster GC deletes expired tokens and tunnels in bounded concurrent
	// batches on a dedicated goroutine so lease KeepAlive is never stalled.
	gcBatchSize         = 1024
	gcDeleteConcurrency = 16
)

type cluster struct {
	r              *Router
	config         ClusterConfig
	id             string
	prefix         string
	advertise      string
	listener       net.Listener
	server         *http.Server
	ctx            context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	lease          atomic.Int64 // 0 while not joined
	rejoin         chan struct{}
	gcWake         chan struct{}
	ops            chan clusterOp
	storeUp        atomic.Bool
	storeDownSince atomic.Int64 // UnixNano when store went down; 0 while up
	stopOnce       sync.Once
	// Under r.mu.
	nodes      map[string]*clusterNode
	tombstones map[string]time.Time
	// own is what the store holds under this node, as last seen.
	own map[string]directoryEntry
	// tunnelPins tracks nodes currently holding live connections on near-expiry/expired tunnels.
	tunnelPins    map[string]map[string]bool
	ownTunnelPins map[string]bool
	// Metrics.
	forwardedOut, forwardedIn atomic.Uint64
}

// clusterNode is another node. link is nil while no node link is up.
type clusterNode struct {
	id         string
	addr       string
	publicURLs []string
	link       *peer
	dialer     context.CancelFunc // set on the node that dials (the smaller id)
}

type nodeEntry struct {
	Address    string   `json:"address"`
	PublicURLs []string `json:"public_urls,omitempty"`
	Started    string   `json:"started"`
}

type directoryEntry struct {
	Node         string    `json:"node"`
	Owner        string    `json:"owner,omitempty"`
	PeerID       string    `json:"peer_id,omitempty"`
	Services     []service `json:"services"`
	MaxInflight  int       `json:"max_inflight,omitempty"`
	Capabilities []string  `json:"capabilities,omitempty"`
	Draining     bool      `json:"draining,omitempty"`
}

type clusterOp struct {
	run  func(context.Context) error
	done chan error
}

// registrationRetry refuses a registration with a retryable 4503 instead of
// 1008, because waiting fixes it: the store comes back, or the node that
// still holds the instance id loses its lease.
type registrationRetry struct{ reason string }

func (e *registrationRetry) Error() string { return e.reason }

var (
	errStoreDown    = &registrationRetry{"cluster_store_unavailable"}
	errInstanceHeld = &registrationRetry{"instance_id_held"}
	errNodeIDInUse  = errors.New("cluster node id is in use by another live node")
)

func startCluster(r *Router, config ClusterConfig) (*cluster, error) {
	if config.Store == nil {
		return nil, errors.New("cluster needs a store")
	}
	if len(config.Key) < 16 {
		return nil, errors.New("cluster key must be at least 16 bytes")
	}
	if config.Listen == "" {
		return nil, errors.New("cluster needs a listen address for node links")
	}
	if config.Name == "" {
		config.Name = "meshcall"
	}
	if strings.ContainsAny(config.Name, "/\x00") {
		return nil, errors.New("cluster name must not contain '/'")
	}
	if config.NodeID == "" {
		config.NodeID = "node-" + randomHex(6)
	}
	if strings.ContainsAny(config.NodeID, "/\x00") || len(config.NodeID) > 128 {
		return nil, errors.New("cluster node id must be at most 128 bytes without '/'")
	}
	if config.LeaseTTL == 0 {
		config.LeaseTTL = DefaultClusterLeaseTTL
	}
	if config.OfflineGrace == 0 {
		config.OfflineGrace = DefaultClusterOfflineGrace
	}
	if config.StoreGrace == 0 {
		config.StoreGrace = DefaultClusterStoreGrace
	}
	if config.LeaseTTL < time.Second || config.OfflineGrace < 0 || config.StoreGrace < 0 {
		return nil, errors.New("cluster lease ttl must be at least 1s")
	}
	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		return nil, fmt.Errorf("cluster listen: %w", err)
	}
	advertise := config.Advertise
	if advertise == "" {
		addr := listener.Addr().(*net.TCPAddr)
		if addr.IP.IsUnspecified() {
			_ = listener.Close()
			return nil, errors.New("cluster listen address is unspecified: set the advertise address other nodes dial")
		}
		advertise = addr.String()
	}
	if config.TLS != nil {
		listener = tls.NewListener(listener, config.TLS)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &cluster{
		r: r, config: config, id: config.NodeID, prefix: "/meshcall/" + config.Name + "/",
		advertise: advertise, listener: listener, ctx: ctx, cancel: cancel,
		rejoin: make(chan struct{}, 1), gcWake: make(chan struct{}, 1), ops: make(chan clusterOp, 4096),
		nodes: make(map[string]*clusterNode), tombstones: make(map[string]time.Time), own: make(map[string]directoryEntry),
		tunnelPins: make(map[string]map[string]bool), ownTunnelPins: make(map[string]bool),
	}
	// Join now when the store answers, so a duplicate node id fails Start;
	// a store that is down is joined in the background when it comes up.
	if err := c.join(); errors.Is(err, errNodeIDInUse) {
		cancel()
		_ = listener.Close()
		return nil, err
	} else if err != nil {
		slog.Warn("cluster store unavailable at start; joining when it answers", "node", c.id, "error", err)
	}
	c.server = &http.Server{Handler: http.HandlerFunc(c.serveLink), ReadHeaderTimeout: 5 * time.Second}
	c.r.config.Auth.setClusterManaged(true)
	c.wg.Add(5)
	go func() {
		defer c.wg.Done()
		if err := c.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && c.ctx.Err() == nil {
			slog.Error("cluster listener stopped", "error", err)
		}
	}()
	go c.writer()
	go c.leaseLoop()
	go c.gcLoop()
	go c.watchLoop()
	return c, nil
}

func (c *cluster) nodeKey(id string) string     { return c.prefix + "nodes/" + id }
func (c *cluster) instanceKey(id string) string { return c.prefix + "instances/" + id }
func (c *cluster) tunnelPinKey(tunnelID, nodeID string) string {
	return c.prefix + "pins/tunnels/" + tunnelID + "/" + nodeID
}

func (c *cluster) observe(err error) {
	up := err == nil || !errors.Is(err, ErrStoreUnavailable)
	if up {
		c.storeDownSince.Store(0)
	} else {
		c.storeDownSince.CompareAndSwap(0, time.Now().UnixNano())
	}
	if c.storeUp.Swap(up) != up {
		if up {
			slog.Info("cluster store reachable again", "node", c.id)
		} else {
			slog.Warn("cluster store unavailable: registrations fail with cluster_store_unavailable; established calls continue", "node", c.id, "error", err)
		}
	}
}

func (c *cluster) storeReachable() bool {
	return c.storeUp.Load() && c.lease.Load() != 0
}

func (c *cluster) authGraceExpired() bool {
	if c.storeUp.Load() {
		return false
	}
	since := c.storeDownSince.Load()
	return since != 0 && time.Since(time.Unix(0, since)) >= c.config.StoreGrace
}

// join takes a lease, adds this node to the membership and writes back the
// instances still connected here (after a lost lease). Instances another
// node has taken over meanwhile are closed here.
func (c *cluster) join() error {
	ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
	defer cancel()
	lease, err := c.config.Store.Grant(ctx, c.config.LeaseTTL)
	c.observe(err)
	if err != nil {
		return err
	}
	value, _ := json.Marshal(nodeEntry{
		Address:    c.advertise,
		PublicURLs: c.r.config.PublicURLs,
		Started:    time.Now().UTC().Format(time.RFC3339),
	})
	created, err := c.config.Store.Create(ctx, c.nodeKey(c.id), value, lease)
	c.observe(err)
	if err != nil || !created {
		revoke, stop := context.WithTimeout(context.Background(), clusterOpTimeout)
		_ = c.config.Store.Revoke(revoke, lease)
		stop()
		if err == nil {
			err = errNodeIDInUse
		}
		return err
	}
	c.r.mu.Lock()
	clear(c.ownTunnelPins)
	entries := make(map[string]directoryEntry)
	for id, p := range c.r.instances {
		if p.home == nil {
			entries[id] = c.entryFor(p)
		}
	}
	c.r.mu.Unlock()
	for id, entry := range entries {
		data, _ := json.Marshal(entry)
		created, err := c.config.Store.Create(ctx, c.instanceKey(id), data, lease)
		if err == nil && !created {
			c.fence(id)
		}
	}
	c.lease.Store(lease)
	slog.Info("joined cluster", "cluster", c.config.Name, "node", c.id, "address", c.advertise)
	return nil
}

// closeFencedPeer sends a retryable 4503 close frame without holding r.mu,
// then cancels the peer context.
func closeFencedPeer(p *peer) {
	go func() {
		if p.conn != nil {
			_ = p.conn.Close(StatusAuthUnavailable, "instance_id_held")
		}
		p.cancel()
	}()
}

// fence closes a local instance whose id the directory gives to another node.
func (c *cluster) fence(id string) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if p := c.r.instances[id]; p != nil && p.home == nil {
		slog.Warn("instance registered on another cluster node; closing it here", "instance", id)
		delete(c.r.instances, id)
		c.r.leavePools(p)
		closeFencedPeer(p)
	}
}

func (c *cluster) entryFor(p *peer) directoryEntry {
	return directoryEntry{Node: c.id, Owner: p.user.owner(), PeerID: p.id, Services: p.services, MaxInflight: p.maxInflight, Capabilities: p.capabilities, Draining: p.draining}
}

func (c *cluster) leaseLoop() {
	defer c.wg.Done()
	interval := c.config.LeaseTTL / 3
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-timer.C:
		case <-c.rejoin:
		}
		if lease := c.lease.Load(); lease != 0 {
			ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
			err := c.config.Store.KeepAlive(ctx, lease)
			cancel()
			c.observe(err)
			if errors.Is(err, ErrLeaseLost) {
				slog.Warn("cluster lease lost; rejoining", "node", c.id)
				c.lease.CompareAndSwap(lease, 0)
			} else if err == nil {
				c.reconcile()
				c.reconcileTunnelPins()
				c.wakeGC()
			}
		}
		if c.lease.Load() == 0 && c.ctx.Err() == nil {
			if err := c.join(); err != nil {
				if errors.Is(err, errNodeIDInUse) {
					slog.Error("cannot rejoin the cluster: node id in use", "node", c.id)
				}
				timer.Reset(min(interval, time.Second))
				continue
			}
		}
		c.expireTombstones()
		timer.Reset(interval)
	}
}

// reconcile repairs directory writes that were dropped or failed while the
// store was unavailable: entries for instances no longer here are deleted,
// and a drain is written again.
func (c *cluster) reconcile() {
	c.r.mu.Lock()
	var stale []string
	var drains []directoryEntry
	var drainIDs []string
	for id, entry := range c.own {
		p := c.r.instances[id]
		switch {
		case p == nil || p.home != nil:
			stale = append(stale, id)
		case p.draining && !entry.Draining:
			drains, drainIDs = append(drains, c.entryFor(p)), append(drainIDs, id)
		}
	}
	c.r.mu.Unlock()
	for _, id := range stale {
		c.unclaim(id)
	}
	for i, id := range drainIDs {
		c.update(id, drains[i])
	}
}

// isLeaderLocked reports whether this node has the smallest NodeID among all
// currently known live nodes (used to avoid duplicate cluster-wide GC deletes).
// Called under r.mu.
func (c *cluster) isLeaderLocked() bool {
	for id := range c.nodes {
		if id < c.id {
			return false
		}
	}
	return true
}

// pinTunnelLocked ensures a leased cluster pin exists for tunnelID on this node
// when a live connection is active near/past the tunnel's expiry. Called under r.mu.
func (c *cluster) pinTunnelLocked(tunnelID string) {
	if c.ownTunnelPins[tunnelID] {
		return
	}
	c.ownTunnelPins[tunnelID] = true
	if c.tunnelPins[tunnelID] == nil {
		c.tunnelPins[tunnelID] = make(map[string]bool)
	}
	c.tunnelPins[tunnelID][c.id] = true
	key := c.tunnelPinKey(tunnelID, c.id)
	c.async(func(ctx context.Context) error {
		lease := c.lease.Load()
		if lease == 0 {
			return nil
		}
		_, err := c.config.Store.Create(ctx, key, []byte("1"), lease)
		return err
	})
}

// unpinTunnelLocked releases this node's leased pin for tunnelID once no local
// connections remain. Called under r.mu.
func (c *cluster) unpinTunnelLocked(tunnelID string) {
	if !c.ownTunnelPins[tunnelID] {
		return
	}
	delete(c.ownTunnelPins, tunnelID)
	if holders := c.tunnelPins[tunnelID]; holders != nil {
		delete(holders, c.id)
		if len(holders) == 0 {
			delete(c.tunnelPins, tunnelID)
		}
	}
	key := c.tunnelPinKey(tunnelID, c.id)
	c.async(func(ctx context.Context) error {
		lease := c.lease.Load()
		if lease == 0 {
			return nil
		}
		_, err := c.config.Store.Delete(ctx, key, lease)
		return err
	})
}

// reconcileTunnelPins keeps leased pins aligned with local live tunnel connections
// that are approaching or past expiry.
func (c *cluster) reconcileTunnelPins() {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	pinWindow := c.config.LeaseTTL * 2
	for id, t := range c.r.tunnels {
		if !t.closed && t.connections > 0 && time.Until(t.expires) <= pinWindow {
			c.pinTunnelLocked(id)
		}
	}
	for id := range c.ownTunnelPins {
		t := c.r.tunnels[id]
		if t == nil || t.closed || t.connections == 0 {
			c.unpinTunnelLocked(id)
		}
	}
}

func (c *cluster) wakeGC() {
	select {
	case c.gcWake <- struct{}{}:
	default:
	}
}

func (c *cluster) gcLoop() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.gcWake:
		}
		for c.ctx.Err() == nil && c.storeReachable() {
			if !c.gcExpiredBatch() {
				break
			}
		}
	}
}

// gcExpiredBatch deletes up to gcBatchSize expired temporary tokens and
// expired tunnels from the cluster store once they have been expired past
// gcGrace with no active cluster pins. Runs on the deterministic leader node
// in a dedicated goroutine so lease KeepAlive and r.mu are never stalled.
// Reports whether additional GC-ready tokens remain for an immediate next pass.
func (c *cluster) gcExpiredBatch() bool {
	if !c.storeReachable() {
		return false
	}
	gcGrace := c.config.LeaseTTL
	now := time.Now()
	var tunnelKeys []string

	c.r.mu.Lock()
	leader := c.isLeaderLocked()
	if leader {
		for id, t := range c.r.tunnels {
			if len(tunnelKeys) >= gcBatchSize {
				break
			}
			if !now.Before(t.expires) && t.connections == 0 && len(c.tunnelPins[id]) == 0 && now.Sub(t.expires) >= gcGrace {
				tunnelKeys = append(tunnelKeys, c.tunnelKey(id))
			}
		}
	}
	c.r.mu.Unlock()

	if !leader {
		return false
	}
	tokenIDs, moreTokens := c.r.config.Auth.collectClusterGCTokens(now, gcGrace, gcBatchSize)
	if !c.deleteExpiredTokens(tokenIDs, now) {
		return false
	}
	revHashes, moreRevs := c.r.config.Auth.collectExpiredRevocations(now, gcGrace, gcBatchSize)
	if !c.deleteExpiredRevocations(revHashes, now) {
		return false
	}
	if !c.deleteExpiredTunnels(tunnelKeys) {
		return false
	}
	return moreTokens || moreRevs
}

func (c *cluster) deleteExpiredRevocations(hashes []string, now time.Time) bool {
	if len(hashes) == 0 {
		return true
	}
	workers := min(gcDeleteConcurrency, len(hashes))
	if workers == 1 {
		ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
		err := c.config.Store.DeleteKey(ctx, c.revocationKey(hashes[0]))
		cancel()
		c.observe(err)
		if err != nil {
			return false
		}
		c.r.config.Auth.forgetExpiredRevocation(hashes[0], now)
		return true
	}
	var nextIdx atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if failed.Load() || c.ctx.Err() != nil {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(hashes) {
					return
				}
				h := hashes[i]
				ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
				err := c.config.Store.DeleteKey(ctx, c.revocationKey(h))
				cancel()
				c.observe(err)
				if err != nil {
					failed.Store(true)
					return
				}
				c.r.config.Auth.forgetExpiredRevocation(h, now)
			}
		}()
	}
	wg.Wait()
	return !failed.Load() && c.ctx.Err() == nil
}

func (c *cluster) deleteExpiredTokens(ids []string, now time.Time) bool {
	if len(ids) == 0 {
		return true
	}
	workers := min(gcDeleteConcurrency, len(ids))
	if workers == 1 {
		ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
		err := c.config.Store.DeleteKey(ctx, c.tokenKey(ids[0]))
		cancel()
		c.observe(err)
		if err != nil {
			c.r.config.Auth.requeueClusterGCTokens(ids)
			return false
		}
		c.r.config.Auth.forgetExpiredGC(ids[0], now)
		return true
	}
	var nextIdx atomic.Int64
	var failed atomic.Bool
	var mu sync.Mutex
	var failedIDs []string
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if failed.Load() || c.ctx.Err() != nil {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(ids) {
					return
				}
				id := ids[i]
				ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
				err := c.config.Store.DeleteKey(ctx, c.tokenKey(id))
				cancel()
				c.observe(err)
				if err != nil {
					failed.Store(true)
					mu.Lock()
					failedIDs = append(failedIDs, id)
					mu.Unlock()
					return
				}
				c.r.config.Auth.forgetExpiredGC(id, now)
			}
		}()
	}
	wg.Wait()
	if failed.Load() || c.ctx.Err() != nil {
		claimed := int(nextIdx.Load())
		if claimed < len(ids) {
			failedIDs = append(failedIDs, ids[claimed:]...)
		}
		c.r.config.Auth.requeueClusterGCTokens(failedIDs)
		return false
	}
	return true
}

func (c *cluster) deleteExpiredTunnels(keys []string) bool {
	if len(keys) == 0 {
		return true
	}
	workers := min(gcDeleteConcurrency, len(keys))
	if workers == 1 {
		ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
		err := c.config.Store.DeleteKey(ctx, keys[0])
		cancel()
		c.observe(err)
		return err == nil
	}
	var nextIdx atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if failed.Load() || c.ctx.Err() != nil {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(keys) {
					return
				}
				ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
				err := c.config.Store.DeleteKey(ctx, keys[i])
				cancel()
				c.observe(err)
				if err != nil {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !failed.Load() && c.ctx.Err() == nil
}

// unclaimSync removes a local instance's directory entry synchronously before
// reclaiming the same instance_id on the same node after evicting a dead peer.
func (c *cluster) unclaimSync(id string) error {
	lease := c.lease.Load()
	if lease == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
	defer cancel()
	_, err := c.config.Store.Delete(ctx, c.instanceKey(id), lease)
	c.observe(err)
	return err
}

func (c *cluster) writer() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case op := <-c.ops:
			ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
			err := op.run(ctx)
			cancel()
			c.observe(err)
			if errors.Is(err, ErrLeaseLost) {
				c.requestRejoin()
			}
			if op.done != nil {
				op.done <- err
			}
		}
	}
}

func (c *cluster) requestRejoin() {
	select {
	case c.rejoin <- struct{}{}:
	default:
	}
}

// async queues a store write in order with the others; a full queue drops
// it, and reconcile repairs it later.
func (c *cluster) async(run func(context.Context) error) {
	select {
	case c.ops <- clusterOp{run: run}:
	default:
		slog.Warn("cluster store write queue full; the directory is repaired on the next lease renewal", "node", c.id)
	}
}

// claim writes a new local instance into the directory, failing if another
// node holds its id. Not called under r.mu.
func (c *cluster) claim(p *peer, f frame) error {
	if !c.storeUp.Load() || c.lease.Load() == 0 {
		return errStoreDown
	}
	entry := directoryEntry{Node: c.id, Owner: p.user.owner(), PeerID: p.id, Services: f.Services, MaxInflight: f.MaxInflight, Capabilities: p.capabilities}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if len(data) > maxDirectoryEntry {
		return errors.New("registration (with its contracts) exceeds the cluster directory's 1 MiB per instance")
	}
	held := false
	done := make(chan error, 1)
	op := clusterOp{done: done, run: func(ctx context.Context) error {
		lease := c.lease.Load()
		if lease == 0 {
			return ErrStoreUnavailable
		}
		created, err := c.config.Store.Create(ctx, c.instanceKey(f.InstanceID), data, lease)
		held = err == nil && !created
		return err
	}}
	timer := time.NewTimer(clusterOpTimeout)
	defer timer.Stop()
	select {
	case c.ops <- op:
	case <-timer.C:
		return errStoreDown
	case <-c.ctx.Done():
		return errStoreDown
	}
	select {
	case err = <-done:
	case <-c.ctx.Done():
		return errStoreDown
	}
	if err != nil {
		return errStoreDown
	}
	if held {
		return errInstanceHeld
	}
	return nil
}

// unclaim removes a local instance's directory entry, unless another node
// has taken the id over since.
func (c *cluster) unclaim(id string) {
	c.async(func(ctx context.Context) error {
		lease := c.lease.Load()
		if lease == 0 {
			return nil // the entry went with the lease
		}
		_, err := c.config.Store.Delete(ctx, c.instanceKey(id), lease)
		return err
	})
}

func (c *cluster) update(id string, entry directoryEntry) {
	data, _ := json.Marshal(entry)
	c.async(func(ctx context.Context) error {
		lease := c.lease.Load()
		if lease == 0 {
			return nil
		}
		_, err := c.config.Store.Update(ctx, c.instanceKey(id), data, lease)
		return err
	})
}

// --- Watching membership and the directory ------------------------------

func (c *cluster) watchLoop() {
	defer c.wg.Done()
	backoff := 100 * time.Millisecond
	for c.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
		kvs, revision, err := c.config.Store.List(ctx, c.prefix)
		cancel()
		c.observe(err)
		if err == nil {
			backoff = 100 * time.Millisecond
			c.applySnapshot(kvs)
			for batch := range c.config.Store.Watch(c.ctx, c.prefix, revision) {
				if batch.Err != nil {
					if c.ctx.Err() == nil {
						c.observe(batch.Err)
					}
					break
				}
				c.applyEvents(batch.Events)
			}
		}
		select {
		case <-c.ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}

func (c *cluster) applySnapshot(kvs []StoreKV) {
	r := c.r
	r.mu.Lock()
	defer r.mu.Unlock()
	nodes := make(map[string]bool)
	instances := make(map[string]bool)
	tokens := make(map[string]bool)
	revocations := make(map[string]bool)
	tunnels := make(map[string]bool)
	for _, kv := range kvs {
		if id, ok := strings.CutPrefix(kv.Key, c.prefix+"nodes/"); ok {
			nodes[id] = true
			c.nodePut(id, kv.Value)
		}
	}
	for id := range c.nodes {
		if !nodes[id] {
			c.nodeGone(id)
		}
	}
	c.own = make(map[string]directoryEntry)
	c.tunnelPins = make(map[string]map[string]bool)
	for _, kv := range kvs {
		if id, ok := strings.CutPrefix(kv.Key, c.prefix+"instances/"); ok {
			instances[id] = true
			c.instancePut(id, kv.Value)
		} else if id, ok := strings.CutPrefix(kv.Key, c.prefix+"tokens/"); ok {
			tokens[id] = true
			c.tokenPut(id, kv.Value)
		} else if hash, ok := strings.CutPrefix(kv.Key, c.prefix+"revocations/"); ok {
			revocations[hash] = true
			c.revocationPut(hash, kv.Value)
		} else if id, ok := strings.CutPrefix(kv.Key, c.prefix+"tunnels/"); ok {
			tunnels[id] = true
			c.tunnelPut(id, kv.Value)
		} else if rest, ok := strings.CutPrefix(kv.Key, c.prefix+"pins/tunnels/"); ok {
			if tid, nodeID, ok := strings.Cut(rest, "/"); ok && tid != "" && nodeID != "" {
				if c.tunnelPins[tid] == nil {
					c.tunnelPins[tid] = make(map[string]bool)
				}
				c.tunnelPins[tid][nodeID] = true
			}
		}
	}
	for id, p := range r.instances {
		if p.home != nil && !instances[id] {
			c.removeRemote(id, !nodes[p.home.id])
		}
	}
	if r.config.Auth != nil {
		var removedTokens []string
		var removedRevs []string
		r.config.Auth.mu.Lock()
		for id := range r.config.Auth.tokens {
			if !tokens[id] {
				removedTokens = append(removedTokens, id)
			}
		}
		for hash := range r.config.Auth.revocationsByHash {
			if !revocations[hash] {
				removedRevs = append(removedRevs, hash)
			}
		}
		r.config.Auth.mu.Unlock()
		for _, id := range removedTokens {
			c.tokenDelete(id)
		}
		for _, hash := range removedRevs {
			c.revocationDelete(hash)
		}
	}
	for id := range r.tunnels {
		if !tunnels[id] {
			c.tunnelDelete(id)
		}
	}
}

func (c *cluster) applyEvents(events []StoreEvent) {
	r := c.r
	r.mu.Lock()
	defer r.mu.Unlock()
	// A lost lease deletes a node and its instances in one revision; their
	// instances then go offline rather than unknown.
	gone := make(map[string]bool)
	for _, e := range events {
		if id, ok := strings.CutPrefix(e.Key, c.prefix+"nodes/"); ok && e.Delete {
			gone[id] = true
		}
	}
	for _, e := range events {
		if id, ok := strings.CutPrefix(e.Key, c.prefix+"nodes/"); ok {
			if e.Delete {
				c.nodeGone(id)
			} else {
				c.nodePut(id, e.Value)
			}
		} else if id, ok := strings.CutPrefix(e.Key, c.prefix+"instances/"); ok {
			if !e.Delete {
				c.instancePut(id, e.Value)
				continue
			}
			delete(c.own, id)
			if p := r.instances[id]; p != nil && p.home != nil {
				c.removeRemote(id, gone[p.home.id] || c.nodes[p.home.id] == nil)
			}
		} else if id, ok := strings.CutPrefix(e.Key, c.prefix+"tokens/"); ok {
			if e.Delete {
				c.tokenDelete(id)
			} else {
				c.tokenPut(id, e.Value)
			}
		} else if hash, ok := strings.CutPrefix(e.Key, c.prefix+"revocations/"); ok {
			if e.Delete {
				c.revocationDelete(hash)
			} else {
				c.revocationPut(hash, e.Value)
			}
		} else if id, ok := strings.CutPrefix(e.Key, c.prefix+"tunnels/"); ok {
			if e.Delete {
				c.tunnelDelete(id)
			} else {
				c.tunnelPut(id, e.Value)
			}
		} else if rest, ok := strings.CutPrefix(e.Key, c.prefix+"pins/tunnels/"); ok {
			if tid, nodeID, ok := strings.Cut(rest, "/"); ok && tid != "" && nodeID != "" {
				if e.Delete {
					if holders := c.tunnelPins[tid]; holders != nil {
						delete(holders, nodeID)
						if len(holders) == 0 {
							delete(c.tunnelPins, tid)
						}
					}
				} else {
					if c.tunnelPins[tid] == nil {
						c.tunnelPins[tid] = make(map[string]bool)
					}
					c.tunnelPins[tid][nodeID] = true
				}
			}
		}
	}
}

// node returns the entry for a node, creating it when a link or an instance
// arrives before the node's membership record. Called under r.mu.
func (c *cluster) node(id string) *clusterNode {
	n := c.nodes[id]
	if n == nil {
		n = &clusterNode{id: id}
		c.nodes[id] = n
	}
	return n
}

// Called under r.mu.
func (c *cluster) nodePut(id string, value []byte) {
	if id == c.id {
		return
	}
	var entry nodeEntry
	if json.Unmarshal(value, &entry) != nil {
		return
	}
	n := c.node(id)
	n.addr = entry.Address
	n.publicURLs = slices.Clone(entry.PublicURLs)
	if c.id < id && n.dialer == nil && c.ctx.Err() == nil {
		ctx, cancel := context.WithCancel(c.ctx)
		n.dialer = cancel
		c.wg.Add(1)
		go c.dialLoop(ctx, n)
	}
}

// Called under r.mu.
func (c *cluster) nodeGone(id string) {
	n := c.nodes[id]
	if n == nil || id == c.id {
		return
	}
	delete(c.nodes, id)
	if n.dialer != nil {
		n.dialer()
	}
	if n.link != nil {
		n.link.cancel()
	}
	for instanceID, p := range c.r.instances {
		if p.home == n {
			c.removeRemote(instanceID, true)
		}
	}
}

// Called under r.mu.
func (c *cluster) instancePut(id string, value []byte) {
	r := c.r
	var entry directoryEntry
	if json.Unmarshal(value, &entry) != nil || entry.Node == "" {
		return
	}
	if entry.Node == c.id {
		c.own[id] = entry
		return
	}
	delete(c.own, id)
	delete(c.tombstones, id)
	existing := r.instances[id]
	if existing != nil && existing.home == nil {
		slog.Warn("instance registered on another cluster node; closing it here", "instance", id, "node", entry.Node)
		delete(r.instances, id)
		r.leavePools(existing)
		closeFencedPeer(existing)
		existing = nil
	}
	n := c.node(entry.Node)
	if existing != nil {
		if existing.home == n && existing.maxInflight == entry.MaxInflight && registrationEqual(existing.services, entry.Services) {
			existing.remoteOwner = entry.Owner
			existing.remotePeerID = entry.PeerID
			if entry.Draining && !existing.draining {
				existing.draining = true
				r.leavePools(existing)
			}
			return
		}
		delete(r.instances, id)
		r.leavePools(existing)
	}
	p := &peer{role: "server", instanceID: id, services: entry.Services, maxInflight: entry.MaxInflight,
		capabilities: entry.Capabilities, home: n, remoteOwner: entry.Owner, remotePeerID: entry.PeerID, draining: entry.Draining}
	r.instances[id] = p
	if !p.draining {
		r.joinPools(p)
	}
}

func registrationEqual(a, b []service) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// removeRemote forgets another node's instance; offline keeps answering its
// targeted calls with the retryable instance_offline for OfflineGrace, while
// it reconnects to another node. Called under r.mu.
func (c *cluster) removeRemote(id string, offline bool) {
	p := c.r.instances[id]
	if p == nil || p.home == nil {
		return
	}
	delete(c.r.instances, id)
	c.r.leavePools(p)
	if offline && c.config.OfflineGrace > 0 {
		c.tombstones[id] = time.Now().Add(c.config.OfflineGrace)
	}
}

// offline reports that id belonged to a lost node recently. Called under r.mu.
func (c *cluster) offline(id string) bool {
	until, ok := c.tombstones[id]
	return ok && time.Now().Before(until)
}

func (c *cluster) expireTombstones() {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	now := time.Now()
	for id, until := range c.tombstones {
		if now.After(until) {
			delete(c.tombstones, id)
		}
	}
}

// stop leaves the cluster: revoking the lease removes this node and its
// instances from the directory at once, so other nodes answer their calls
// with instance_offline while they reconnect elsewhere.
func (c *cluster) stop() {
	c.stopOnce.Do(func() {
		if lease := c.lease.Swap(0); lease != 0 {
			ctx, cancel := context.WithTimeout(context.Background(), clusterOpTimeout)
			_ = c.config.Store.Revoke(ctx, lease)
			cancel()
		}
		c.cancel()
		_ = c.server.Close()
		c.r.mu.Lock()
		for _, n := range c.nodes {
			if n.link != nil {
				n.link.cancel()
			}
		}
		c.r.mu.Unlock()
		c.wg.Wait()
	})
}

// dedupOwner picks the rendezvous-hashed node responsible for an untargeted
// keyed call across connected cluster members. Returns nil when this node owns
// key. Called under r.mu.
func (c *cluster) dedupOwner(key string) *clusterNode {
	bestID := c.id
	digest := sha256.Sum256([]byte(c.id + "\x00" + key))
	bestScore := binary.BigEndian.Uint64(digest[:8])
	var best *clusterNode
	for id, n := range c.nodes {
		if n.link == nil {
			continue
		}
		d := sha256.Sum256([]byte(id + "\x00" + key))
		score := binary.BigEndian.Uint64(d[:8])
		if score > bestScore || (score == bestScore && id > bestID) {
			bestID, bestScore, best = id, score, n
		}
	}
	return best
}

// --- Views --------------------------------------------------------------

// ClusterStatus describes this node's view of its cluster.
type ClusterStatus struct {
	Node  string             `json:"node"`
	Store string             `json:"store"` // up | unavailable
	Nodes []ClusterNodeState `json:"nodes"`
}

// ClusterNodeState is another node as this one sees it. Addresses are not
// shown: the Registry is readable by callers, node links are internal.
type ClusterNodeState struct {
	ID        string `json:"id"`
	Connected bool   `json:"connected"`
}

// status is called under r.mu.
func (c *cluster) status() *ClusterStatus {
	status := &ClusterStatus{Node: c.id, Store: "up", Nodes: []ClusterNodeState{}}
	if !c.storeUp.Load() || c.lease.Load() == 0 {
		status.Store = "unavailable"
	}
	for id, n := range c.nodes {
		status.Nodes = append(status.Nodes, ClusterNodeState{ID: id, Connected: n.link != nil})
	}
	slices.SortFunc(status.Nodes, func(a, b ClusterNodeState) int { return strings.Compare(a.ID, b.ID) })
	return status
}
