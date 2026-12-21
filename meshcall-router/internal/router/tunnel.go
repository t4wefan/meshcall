package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Tunnels (docs/protocol.md → Tunnels). An issuer opens a tunnel for one
// instance; once the instance accepts the offer, a client holding the tunnel
// credential connects and the Router behaves towards it like that instance's
// own Router: names resolve only to the target instance within the tunnel's
// scopes, the Registry and OpenAPI show only that view, and every call.open
// carries the tunnel's identity in reserved metadata the client cannot set.
//
// Tunnels live in this Router's memory only. After a Router restart clients
// ask the issuer again; instances rebuild their tunnel table from offers.

const (
	TunnelService     = "meshcall.router.v1.TunnelService"
	TunnelHostService = "meshcall.router.v1.TunnelHost" // served by instances
	tunnelPrefix      = "mtun_"
	// TunnelCapability in a server's hello says the instance answers offers.
	TunnelCapability   = "tunnels"
	tunnelIDKey        = "meshcall-tunnel-id"
	tunnelPrincipalKey = "meshcall-tunnel-principal"
	tunnelMetaPrefix   = "meshcall-tunnel-"
	offerTimeout       = 10 * time.Second
	maxTunnelTTL       = 86400
	maxPrincipal       = 512
)

// TunnelScope names one service of the target instance and the methods a
// tunnel allows on it ("*": every method the instance serves).
type TunnelScope struct {
	Service string   `json:"service"`
	Methods []string `json:"methods"`
}

type OpenTunnelRequest struct {
	InstanceID     string        `json:"instance_id"`
	Scopes         []TunnelScope `json:"scopes"`
	Principal      string        `json:"principal"`
	TTLSeconds     int           `json:"ttl_seconds"`
	MaxConnections int           `json:"max_connections,omitempty"`
	// E2EKey pins the instance's X25519 public key (base64url): calls on the
	// tunnel must then be sealed end to end (docs/protocol.md → End-to-end
	// encryption).
	E2EKey string `json:"e2e_key,omitempty"`
	// IntersectScopes intersects the requested scopes with the services and
	// methods registered by the target instance instead of rejecting scopes
	// the instance does not serve. Issuer permissions are still strictly
	// checked on every requested scope.
	IntersectScopes bool `json:"intersect_scopes,omitempty"`
}

type tunnel struct {
	id             string
	digest         [32]byte
	owner          string // the issuer's username; "" in development mode
	instanceID     string
	principal      string
	scopes         []TunnelScope
	expires        time.Time
	maxConnections int // 0: unlimited
	e2eKey         string
	connections    int // WebSocket connections and HTTP requests in progress
	host           *peer
	hostUser       string // identity that accepted; a re-registration must match
	hostNode       string
	hostPeerID     string
	online         bool
	closed         bool
	expiredGC      bool
	rawEntry       []byte // last serialized cluster store value for CAS updates
	expiry         *time.Timer
	user           *User // the identity of every connection on the tunnel
}

// TunnelInfo is a tunnel as TunnelService/list and Snapshot report it,
// without its credential.
type TunnelInfo struct {
	TunnelID       string        `json:"tunnel_id"`
	InstanceID     string        `json:"instance_id"`
	Principal      string        `json:"principal"`
	Scopes         []TunnelScope `json:"scopes"`
	ExpiresUnixMS  int64         `json:"expires_at_unix_ms"`
	MaxConnections int           `json:"max_connections,omitempty"`
	E2EKey         string        `json:"e2e_key,omitempty"`
	Connections    int           `json:"connections"`
	Online         bool          `json:"online"`
}

func (t *tunnel) isOnline(r *Router) bool {
	if r == nil {
		return t.host != nil
	}
	inst := r.instances[t.instanceID]
	if inst == nil {
		return false
	}
	if inst.home == nil {
		return t.host == inst
	}
	return t.online && inst.home.link != nil
}

func (t *tunnel) info(r *Router) TunnelInfo {
	return TunnelInfo{TunnelID: t.id, InstanceID: t.instanceID, Principal: t.principal, Scopes: t.scopes,
		ExpiresUnixMS: t.expires.UnixMilli(), MaxConnections: t.maxConnections, E2EKey: t.e2eKey, Connections: t.connections, Online: t.isOnline(r)}
}

// offer is a TunnelHost/offer call in flight to an instance. client is the
// issuer waiting on TunnelService/open; nil for a re-offer after the
// instance reconnected, or once the issuer gave up.
type offer struct {
	callID     string
	tunnel     *tunnel
	instance   *peer
	link       *peer
	client     *peer
	clientCall string
	credential string
	timer      *time.Timer
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func isTunnelCredential(header string) bool {
	scheme, token, ok := strings.Cut(header, " ")
	return ok && strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, tunnelPrefix)
}

// lookupTunnel finds the open, unexpired tunnel for an Authorization value.
// Called under r.mu.
func (r *Router) lookupTunnel(header string) *tunnel {
	_, token, _ := strings.Cut(header, " ")
	t := r.tunnelsByDigest[sha256.Sum256([]byte(token))]
	if t == nil || t.closed || !time.Now().Before(t.expires) {
		return nil
	}
	return t
}

// checkTunnel authenticates a tunnel credential without admitting a
// connection; admit counts it. Expiry bounds new connections only.
func (r *Router) checkTunnel(header string) (*User, *authFailure) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.lookupTunnel(header); t != nil {
		if t.maxConnections > 0 && t.connections >= t.maxConnections {
			return nil, &authFailure{status: http.StatusTooManyRequests, message: "tunnel connection limit reached"}
		}
		return t.user, nil
	}
	return nil, &authFailure{status: http.StatusUnauthorized, message: "authentication failed"}
}

func isTemporaryTokenHeader(header string) bool {
	scheme, token, ok := strings.Cut(header, " ")
	return ok && strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, tokenPrefix)
}

// authenticateRequest is Auth.check that also accepts tunnel credentials,
// which belong to the Router (they name live instances), not to the auth file.
func (r *Router) authenticateRequest(header string) (*User, *authFailure) {
	if isTunnelCredential(header) {
		if r.cluster != nil && r.cluster.authGraceExpired() {
			return nil, &authFailure{status: http.StatusServiceUnavailable, message: "cluster_store_unavailable"}
		}
		return r.checkTunnel(header)
	}
	if r.config.Auth != nil && isTemporaryTokenHeader(header) && r.cluster != nil && r.cluster.authGraceExpired() {
		return nil, &authFailure{status: http.StatusServiceUnavailable, message: "cluster_store_unavailable"}
	}
	return r.config.Auth.checkHeader(header)
}

func (u *User) tunnelOrNil() *tunnel {
	if u == nil {
		return nil
	}
	return u.tunnel
}

// admit counts a new connection (or HTTP request) against its identity.
// Called under r.mu; remove releases it.
func (r *Router) admit(p *peer) bool {
	if p.user == nil || p.user.tunnel == nil {
		if p.user != nil && p.user.tokenID != "" && !p.tokenCounted {
			if !r.config.Auth.admitConnection(p.user) {
				return false
			}
			p.tokenCounted = true
			return true
		}
		return r.config.Auth.admits(p.user)
	}
	if !r.config.Auth.admits(p.user) {
		return false
	}
	t := p.user.tunnel
	if t.closed || !time.Now().Before(t.expires) || (t.maxConnections > 0 && t.connections >= t.maxConnections) {
		return false
	}
	t.connections++
	p.admitted = true
	if r.cluster != nil && time.Until(t.expires) <= r.cluster.config.LeaseTTL*2 {
		r.cluster.pinTunnelLocked(t.id)
	}
	return true
}

// release undoes admit. A tunnel that has expired closes with its last
// connection: nothing can use it any more. Called under r.mu.
func (r *Router) release(p *peer) {
	if p.tokenCounted {
		r.config.Auth.countConnection(p.user, -1)
		p.tokenCounted = false
	}
	if p.user == nil || p.user.tunnel == nil || !p.admitted {
		return
	}
	p.admitted = false
	t := p.user.tunnel
	t.connections--
	if t.connections == 0 && r.cluster != nil {
		r.cluster.unpinTunnelLocked(t.id)
	}
	if !t.closed && t.connections == 0 && !time.Now().Before(t.expires) {
		if r.cluster == nil {
			r.closeTunnel(t, "expired")
		} else if t.expiredGC {
			r.closeTunnelLocal(t, "expired")
		}
	}
}

// mayOpenTunnels: accounts and API keys may issue; temporary tokens, the
// anonymous user and tunnel connections are delegated or public identities.
func (u *User) mayOpenTunnels() bool {
	return u == nil || u.kind == identityAccount || u.kind == identityAPIKey
}

func (u *User) tunnelOf() *tunnel {
	if u == nil {
		return nil
	}
	return u.tunnel
}

func (u *User) owner() string {
	if u == nil {
		return ""
	}
	return u.Username
}

// tunnelService serves meshcall.router.v1.TunnelService. Called under r.mu;
// returns a post-lock reply closure when marshaling and sending can run without r.mu.
func (r *Router) tunnelService(p *peer, f frame) func() {
	fail := func(code, message string) { p.send(sourcedError(f.CallID, code, message)) }
	if !p.user.mayOpenTunnels() {
		fail("permission_denied", "This identity cannot issue tunnels")
		return nil
	}
	var result any
	switch f.Method {
	case "open":
		var request OpenTunnelRequest
		if !readRequest(f.Payload, &request) {
			fail("invalid_argument", "Invalid open request")
			return nil
		}
		r.openTunnel(p, f, request)
		return nil
	case "revoke":
		var request struct {
			TunnelID string `json:"tunnel_id"`
		}
		if !readRequest(f.Payload, &request) || request.TunnelID == "" {
			fail("invalid_argument", "tunnel_id is required")
			return nil
		}
		t := r.tunnels[request.TunnelID]
		revoked := t != nil && t.owner == p.user.owner()
		if r.cluster != nil {
			if !r.cluster.storeReachable() {
				p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
				return nil
			}
			if !revoked {
				result = struct {
					Revoked bool `json:"revoked"`
				}{false}
				break
			}
			entry := tunnelEntryFromTunnel(t)
			entry.Online = false
			entry.ClosedReason = "revoked"
			data, _ := json.Marshal(entry)
			key := r.cluster.tunnelKey(t.id)
			go func() {
				ctx, cancel := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				err := r.cluster.config.Store.Put(ctx, key, data)
				cancel()
				r.cluster.observe(err)
				if err != nil {
					p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
					return
				}
				ctx2, cancel2 := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				_ = r.cluster.config.Store.DeleteKey(ctx2, key)
				cancel2()
				r.mu.Lock()
				r.closeTunnelLocal(t, "revoked")
				r.mu.Unlock()
				payload, _ := json.Marshal(struct {
					Revoked bool `json:"revoked"`
				}{true})
				p.send(frame{Kind: "call.result", CallID: f.CallID, Payload: payload})
			}()
			return nil
		}
		if revoked {
			r.closeTunnel(t, "revoked")
		}
		result = struct {
			Revoked bool `json:"revoked"`
		}{revoked}
	case "list":
		var request struct {
			InstanceID string `json:"instance_id,omitempty"`
			Principal  string `json:"principal,omitempty"`
		}
		if !readRequest(f.Payload, &request) {
			fail("invalid_argument", "Invalid list request")
			return nil
		}
		now := time.Now()
		tunnels := []TunnelInfo{}
		for _, t := range r.tunnels {
			if t.owner != p.user.owner() || (!now.Before(t.expires) && t.connections == 0) {
				continue
			}
			if request.InstanceID != "" && t.instanceID != request.InstanceID {
				continue
			}
			if request.Principal != "" && t.principal != request.Principal {
				continue
			}
			tunnels = append(tunnels, t.info(r))
		}
		return func() {
			slices.SortFunc(tunnels, func(a, b TunnelInfo) int { return strings.Compare(a.TunnelID, b.TunnelID) })
			sendManagementResult(p, f.CallID, struct {
				Tunnels []TunnelInfo `json:"tunnels"`
			}{tunnels})
		}
	default:
		fail("method_not_found", "Unknown TunnelService method "+f.Method)
		return nil
	}
	return func() {
		sendManagementResult(p, f.CallID, result)
	}
}

// openTunnel validates a request and offers the tunnel to its instance; the
// issuer's call is answered when the instance does. Called under r.mu.
func (r *Router) openTunnel(p *peer, f frame, request OpenTunnelRequest) {
	fail := func(code, message string) { p.send(sourcedError(f.CallID, code, message)) }
	if request.InstanceID == "" || request.Principal == "" || len(request.Principal) > maxPrincipal {
		fail("invalid_argument", "instance_id and a principal of 1..512 bytes are required")
		return
	}
	if request.TTLSeconds < 1 || request.TTLSeconds > maxTunnelTTL || request.MaxConnections < 0 ||
		len(request.Scopes) == 0 || len(request.Scopes) > 128 {
		fail("invalid_argument", "ttl_seconds must be 1..86400, max_connections non-negative and scopes 1..128 services")
		return
	}
	if request.E2EKey != "" {
		if key, err := base64.RawURLEncoding.DecodeString(request.E2EKey); err != nil || len(key) != 32 {
			fail("invalid_argument", "e2e_key must be a 32-byte X25519 public key, base64url without padding")
			return
		}
	}
	if r.cluster != nil && !r.cluster.storeReachable() {
		p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
		return
	}
	target := r.instances[request.InstanceID]
	if target == nil {
		if r.cluster != nil && r.cluster.offline(request.InstanceID) {
			p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" is offline: its Router node was lost", true, "instance_offline", request.InstanceID))
			return
		}
		p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" is not registered", false, "instance_unknown", request.InstanceID))
		return
	}
	if target.draining {
		p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" is draining", true, "instance_draining", request.InstanceID))
		return
	}
	if target.home != nil && target.home.link == nil {
		p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" is offline: its Router node cannot be reached", true, "instance_offline", request.InstanceID))
		return
	}
	var effectiveScopes []TunnelScope
	if request.IntersectScopes {
		seen := make(map[string]bool, len(request.Scopes))
		effectiveScopes = make([]TunnelScope, 0, len(request.Scopes))
		for _, scope := range request.Scopes {
			if scope.Service == "" || strings.ContainsAny(scope.Service, "*/") || strings.HasPrefix(scope.Service, reservedPrefix) || seen[scope.Service] || len(scope.Methods) == 0 {
				fail("invalid_argument", "scopes require unique, concrete service names, each with methods")
				return
			}
			seen[scope.Service] = true
			hasWildcard := false
			for _, m := range scope.Methods {
				if m == "" || strings.Contains(m, "/") || (strings.Contains(m, "*") && m != "*") {
					fail("invalid_argument", "invalid scope method "+scope.Service+"/"+m)
					return
				}
				// A tunnel delegates the issuer's own call permission, no more.
				// Checked before target lookup so unauthorized scopes are never
				// silently dropped and cannot probe hidden services on the target.
				if !p.user.allowsCall(scope.Service, m) {
					fail("permission_denied", "requested tunnel scope exceeds issuer permissions")
					return
				}
				if m == "*" {
					hasWildcard = true
				}
			}
			svcIdx := slices.IndexFunc(target.services, func(s service) bool { return s.Name == scope.Service })
			if svcIdx < 0 {
				continue
			}
			targetSvc := target.services[svcIdx]
			if hasWildcard {
				if len(targetSvc.Methods) > 0 {
					effectiveScopes = append(effectiveScopes, TunnelScope{Service: scope.Service, Methods: []string{"*"}})
				}
				continue
			}
			matched := make([]string, 0, len(scope.Methods))
			seenMethod := make(map[string]bool, len(scope.Methods))
			for _, m := range scope.Methods {
				if seenMethod[m] {
					continue
				}
				if slices.ContainsFunc(targetSvc.Methods, func(tm method) bool { return tm.Name == m }) {
					seenMethod[m] = true
					matched = append(matched, m)
				}
			}
			if len(matched) > 0 {
				effectiveScopes = append(effectiveScopes, TunnelScope{Service: scope.Service, Methods: matched})
			}
		}
		if len(effectiveScopes) == 0 {
			p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" serves none of the requested tunnel scopes", false, "no_matching_scopes", request.InstanceID))
			return
		}
	} else {
		seen := make(map[string]bool, len(request.Scopes))
		for _, scope := range request.Scopes {
			if scope.Service == "" || seen[scope.Service] || len(scope.Methods) == 0 ||
				!slices.ContainsFunc(target.services, func(s service) bool { return s.Name == scope.Service }) {
				fail("invalid_argument", "scopes require unique services the instance registers, each with methods")
				return
			}
			seen[scope.Service] = true
			for _, m := range scope.Methods {
				if m == "" || strings.Contains(m, "/") || (strings.Contains(m, "*") && m != "*") || (m != "*" && !target.serves(scope.Service, m)) {
					fail("invalid_argument", "scope method "+scope.Service+"/"+m+" is not served by the instance")
					return
				}
				// A tunnel delegates the issuer's own call permission, no more.
				if !p.user.allowsCall(scope.Service, m) {
					fail("permission_denied", "requested tunnel scope exceeds issuer permissions")
					return
				}
			}
		}
		effectiveScopes = request.Scopes
	}
	if !slices.Contains(target.capabilities, TunnelCapability) {
		p.send(routerError(f.CallID, "permission_denied", "Instance "+request.InstanceID+" does not accept tunnels", false, "tunnel_rejected", request.InstanceID))
		return
	}
	if len(r.tunnels)+len(r.offers) >= r.config.MaxTunnels {
		now := time.Now()
		activeTunnels := 0
		for _, existing := range r.tunnels {
			if !existing.closed && (now.Before(existing.expires) || existing.connections > 0) {
				activeTunnels++
			}
		}
		if activeTunnels+len(r.offers) >= r.config.MaxTunnels {
			p.send(routerError(f.CallID, "resource_exhausted", "Router tunnel capacity reached", true, "overloaded", ""))
			return
		}
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		fail("internal", "Could not create a tunnel credential")
		return
	}
	credential := tunnelPrefix + base64.RawURLEncoding.EncodeToString(secret)
	if request.E2EKey != "" {
		// Clients tell an end-to-end credential from a plain one before they
		// connect; "." never occurs in a plain one.
		credential = tunnelPrefix + "e2e." + base64.RawURLEncoding.EncodeToString(secret)
	}
	t := &tunnel{
		id: "tun_" + randomHex(12), digest: sha256.Sum256([]byte(credential)), owner: p.user.owner(),
		instanceID: request.InstanceID, principal: request.Principal, scopes: effectiveScopes,
		expires: time.Now().Add(time.Duration(request.TTLSeconds) * time.Second), maxConnections: request.MaxConnections,
		e2eKey: request.E2EKey,
	}
	t.user = buildTunnelUser(t)
	r.sendOffer(t, target, p, f.CallID, credential, false)
}

// sendOffer asks an instance to accept a tunnel. Called under r.mu.
func (r *Router) sendOffer(t *tunnel, instance *peer, client *peer, clientCall, credential string, resumed bool) {
	o := &offer{callID: "meshcall-router-offer-" + randomHex(16), tunnel: t, instance: instance, client: client, clientCall: clientCall, credential: credential}
	if instance.home != nil {
		o.link = instance.home.link
	}
	payload, _ := json.Marshal(struct {
		TunnelID      string        `json:"tunnel_id"`
		InstanceID    string        `json:"instance_id"`
		Principal     string        `json:"principal"`
		Scopes        []TunnelScope `json:"scopes"`
		ExpiresUnixMS int64         `json:"expires_at_unix_ms"`
		Resumed       bool          `json:"resumed"`
		E2EKey        string        `json:"e2e_key,omitempty"`
		// The handshake prologue binds a session to this credential; the
		// instance learns its digest, never the credential.
		CredentialDigest string `json:"credential_digest,omitempty"`
	}{t.id, t.instanceID, t.principal, t.scopes, t.expires.UnixMilli(), resumed, t.e2eKey, t.credentialDigest()})
	timeout := offerTimeout.Milliseconds()
	r.offers[o.callID] = o
	if client != nil {
		r.opening[clientCall] = o
	}
	o.timer = time.AfterFunc(offerTimeout, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.offers[o.callID] == o {
			r.endOffer(o)
			cancel := frame{Kind: "call.cancel", CallID: o.callID, Reason: "deadline_exceeded"}
			if o.link != nil {
				o.link.send(cancel)
			} else {
				o.instance.send(cancel)
			}
			r.offerRefused(o, deadlineError(o.clientCall), "offer_timeout")
		}
	})
	open := frame{Kind: "call.open", CallID: o.callID, Service: TunnelHostService, Method: "offer", Payload: payload, TimeoutMS: &timeout}
	if o.link != nil {
		open.InstanceID = instance.instanceID
		o.link.send(open)
		return
	}
	instance.send(open)
}

func (r *Router) endOffer(o *offer) {
	o.timer.Stop()
	delete(r.offers, o.callID)
	if o.client != nil && r.opening[o.clientCall] == o {
		delete(r.opening, o.clientCall)
	}
}

// answerOffer handles the instance's terminal frame for an offer. Called
// under r.mu.
func (r *Router) answerOffer(o *offer, f frame) {
	if f.Kind != "call.result" && f.Kind != "call.error" {
		return
	}
	r.endOffer(o)
	var answer struct {
		Accept bool   `json:"accept"`
		Reason string `json:"reason"`
	}
	accepted := f.Kind == "call.result" && json.Unmarshal(f.Payload, &answer) == nil && answer.Accept
	t := o.tunnel
	if !accepted {
		message, reason := "Instance "+t.instanceID+" refused the tunnel", "rejected"
		switch answer.Reason {
		case "e2e_key_mismatch":
			message, reason = message+": it does not hold the pinned e2e_key", "key_changed"
		case "e2e_required":
			message += ": it requires end-to-end tunnels (open with e2e_key)"
		}
		r.offerRefused(o, routerError(o.clientCall, "permission_denied", message, false, "tunnel_rejected", t.instanceID), reason)
		return
	}
	cur := r.instances[t.instanceID]
	sameHost := cur != nil && ((o.instance.home == nil && cur == o.instance) || (o.instance.home != nil && cur.home == o.instance.home))
	if t.closed || !sameHost {
		r.notifyClosed(o.instance, t, "revoked")
		return
	}
	if r.tunnels[t.id] == t { // a re-offer: the reconnected instance takes over
		t.host = o.instance
		t.hostUser = o.instance.user.owner()
		t.online = true
		if r.cluster != nil {
			t.hostNode = r.cluster.id
			t.hostPeerID = o.instance.id
			data, _ := json.Marshal(tunnelEntryFromTunnel(t))
			t.rawEntry = data
			key := r.cluster.tunnelKey(t.id)
			r.cluster.async(func(ctx context.Context) error {
				_, err := r.cluster.config.Store.PutIfExists(ctx, key, data)
				return err
			})
		}
		return
	}
	if o.client == nil { // the issuer gave up while the instance decided
		r.notifyClosed(o.instance, t, "abandoned")
		return
	}
	t.online = true
	if r.cluster != nil {
		if o.instance.home == nil {
			t.hostUser = o.instance.user.owner()
			t.hostNode = r.cluster.id
			t.hostPeerID = o.instance.id
		} else {
			t.hostUser = o.instance.remoteOwner
			t.hostNode = o.instance.home.id
			t.hostPeerID = o.instance.remotePeerID
		}
		data, _ := json.Marshal(tunnelEntryFromTunnel(t))
		key := r.cluster.tunnelKey(t.id)
		go func() {
			ctx, cancel := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
			err := r.cluster.config.Store.Put(ctx, key, data)
			cancel()
			r.cluster.observe(err)
			if err != nil {
				r.mu.Lock()
				r.notifyClosed(o.instance, t, "store_unavailable")
				r.mu.Unlock()
				o.client.send(routerError(o.clientCall, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
				return
			}
			r.mu.Lock()
			if t.closed {
				r.mu.Unlock()
				return
			}
			if o.client.ctx.Err() != nil {
				// Issuer disconnected while Store.Put was in flight: clean up the orphaned tunnel.
				r.notifyClosed(o.instance, t, "abandoned")
				r.mu.Unlock()
				ctx2, cancel2 := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				_ = r.cluster.config.Store.DeleteKey(ctx2, key)
				cancel2()
				return
			}
			t.rawEntry = data
			r.installTunnelLocked(t)
			payload, _ := json.Marshal(struct {
				Credential string `json:"credential"`
				TunnelInfo
			}{o.credential, t.info(r)})
			r.mu.Unlock()
			o.client.send(frame{Kind: "call.result", CallID: o.clientCall, Payload: payload})
		}()
		return
	}
	t.host, t.hostUser = o.instance, o.instance.user.owner()
	r.tunnels[t.id], r.tunnelsByDigest[t.digest] = t, t
	t.expiry = time.AfterFunc(time.Until(t.expires), func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !t.closed && t.connections == 0 {
			r.closeTunnel(t, "expired")
		}
	})
	payload, _ := json.Marshal(struct {
		Credential string `json:"credential"`
		TunnelInfo
	}{o.credential, t.info(r)})
	o.client.send(frame{Kind: "call.result", CallID: o.clientCall, Payload: payload})
}

// offerRefused ends an offer the instance refused, did not answer, or lost.
// A refused re-offer closes the tunnel. Called under r.mu.
func (r *Router) offerRefused(o *offer, issuerError frame, reason string) {
	t := o.tunnel
	if r.tunnels[t.id] == t {
		if reason != "instance_lost" {
			r.closeTunnel(t, reason)
		}
		return
	}
	if o.client != nil {
		o.client.send(issuerError)
	}
}

// abandonOffer: the issuer cancelled or disconnected before the instance
// answered. Keep the offer so an acceptance is followed by a close notice.
func (r *Router) abandonOffer(o *offer) {
	delete(r.opening, o.clientCall)
	o.client = nil
}

// refuse ends a connection whose credential is no longer valid, with 4401 and
// the reason, so its client can tell that from a network loss and does not
// reconnect. An HTTP request has no socket to close; its handler answers with
// the same reason. Close waits for the handshake, hence the goroutine: callers
// hold r.mu.
func (p *peer) refuse(reason string) {
	p.refusal.Store(&reason)
	if p.conn == nil {
		p.cancel()
		return
	}
	go func() {
		_ = p.conn.Close(StatusUnauthenticated, reason)
		p.cancel()
	}()
}

// closeTunnel ends a tunnel locally and, in cluster mode, propagates the close
// reason to the cluster store with bounded retries (never silently dropped by a full async queue).
// Called under r.mu.
func (r *Router) closeTunnel(t *tunnel, reason string) {
	if t.closed {
		return
	}
	r.closeTunnelLocal(t, reason)
	if r.cluster != nil {
		entry := tunnelEntryFromTunnel(t)
		entry.Online = false
		entry.ClosedReason = reason
		data, _ := json.Marshal(entry)
		key := r.cluster.tunnelKey(t.id)
		c := r.cluster
		go func() {
			for attempt := range 3 {
				ctx, cancel := context.WithTimeout(c.ctx, clusterOpTimeout)
				err := c.config.Store.Put(ctx, key, data)
				cancel()
				if err == nil {
					ctx2, cancel2 := context.WithTimeout(c.ctx, clusterOpTimeout)
					err = c.config.Store.DeleteKey(ctx2, key)
					cancel2()
				}
				c.observe(err)
				if err == nil || c.ctx.Err() != nil {
					return
				}
				select {
				case <-c.ctx.Done():
					return
				case <-time.After(time.Duration(100*(attempt+1)) * time.Millisecond):
				}
			}
		}()
	}
}

// closeTunnelLocal ends a tunnel on this node: its connections close, any offer
// in flight is cancelled, and a local host instance is told. Called under r.mu.
func (r *Router) closeTunnelLocal(t *tunnel, reason string) {
	if t.closed {
		return
	}
	t.closed = true
	t.online = false
	if t.expiry != nil {
		t.expiry.Stop()
	}
	if r.cluster != nil {
		r.cluster.unpinTunnelLocked(t.id)
	}
	delete(r.tunnels, t.id)
	delete(r.tunnelsByDigest, t.digest)
	for _, o := range r.offers {
		if o.tunnel == t {
			r.endOffer(o)
			cancel := frame{Kind: "call.cancel", CallID: o.callID, Reason: "tunnel_closed"}
			if o.link != nil {
				o.link.send(cancel)
			} else {
				o.instance.send(cancel)
			}
		}
	}
	// docs/protocol.md → Tunnels names these close reasons.
	closing := "tunnel_closed"
	switch reason {
	case "revoked":
		closing = "tunnel_revoked"
	case "key_changed":
		closing = "key_changed"
	}
	for candidate := range r.peers {
		if candidate.user != nil && candidate.user.tunnel == t {
			candidate.refuse(closing)
		}
	}
	if t.host != nil {
		r.notifyClosed(t.host, t, reason)
		t.host = nil
	}
}

// notifyClosed tells an instance a tunnel it accepted is gone. The answer is
// not awaited. Called under r.mu.
func (r *Router) notifyClosed(instance *peer, t *tunnel, reason string) {
	payload, _ := json.Marshal(map[string]string{"tunnel_id": t.id, "reason": reason})
	timeout := offerTimeout.Milliseconds()
	open := frame{Kind: "call.open", CallID: "meshcall-router-closed-" + randomHex(16), Service: TunnelHostService, Method: "closed", Payload: payload, TimeoutMS: &timeout}
	if instance.home != nil {
		if instance.home.link != nil {
			open.InstanceID = instance.instanceID
			instance.home.link.send(open)
		}
		return
	}
	instance.send(open)
}

// instanceRegistered re-offers the tunnels of a reconnected instance. The
// same identity must come back: a tunnel is never handed to whoever
// registers the id next. Called under r.mu.
func (r *Router) instanceRegistered(p *peer) {
	now := time.Now()
	for _, t := range r.tunnels {
		if t.instanceID != p.instanceID || t.host == p {
			continue
		}
		if !now.Before(t.expires) {
			if t.connections == 0 {
				r.closeTunnel(t, "expired")
			}
			continue
		}
		if !slices.Contains(p.capabilities, TunnelCapability) || p.user.owner() != t.hostUser {
			r.closeTunnel(t, "instance_changed")
			continue
		}
		r.sendOffer(t, p, nil, "", "", true)
	}
}

// tunnelPeerGone marks the tunnels of a disconnected instance offline, ends
// the offers it had not answered and abandons the opens p was waiting on.
// Called under r.mu.
func (r *Router) tunnelPeerGone(p *peer) {
	for _, t := range r.tunnels {
		if t.host == p {
			expected := slices.Clone(t.rawEntry)
			t.host = nil
			t.online = false
			if r.cluster != nil && !t.closed && t.hostNode == r.cluster.id && t.hostPeerID == p.id {
				data, _ := json.Marshal(tunnelEntryFromTunnel(t))
				t.rawEntry = data
				key := r.cluster.tunnelKey(t.id)
				r.cluster.async(func(ctx context.Context) error {
					if len(expected) > 0 {
						_, err := r.cluster.config.Store.CompareAndPut(ctx, key, expected, data)
						return err
					}
					_, err := r.cluster.config.Store.PutIfExists(ctx, key, data)
					return err
				})
			}
		}
	}
	for _, o := range r.offers {
		if o.instance == p {
			r.endOffer(o)
			r.offerRefused(o, routerError(o.clientCall, "unavailable", "Instance "+p.instanceID+" disconnected", true, "instance_lost", p.instanceID), "instance_lost")
		}
	}
	for _, o := range r.opening {
		if o.client == p {
			r.abandonOffer(o)
		}
	}
}

// tunnelCall applies a tunnel's scope to a call.open: the instance is
// implied, and the reserved identity metadata is set by the Router. It
// returns the frame to route, or the error to answer. Called under r.mu.
func (r *Router) tunnelCall(t *tunnel, f frame) (frame, *frame) {
	if f.InstanceID != "" && f.InstanceID != t.instanceID {
		// Other instances do not exist for this connection.
		e := tunnelScopeError(f.CallID, t)
		return f, &e
	}
	if t.e2eKey != "" && !isHandshake(f) && (f.E2ESession == "" || f.Sealed == "") {
		// Plain calls (HTTP ones included) would expose what the issuer asked
		// to keep end to end.
		e := routerError(f.CallID, "permission_denied", "This tunnel carries end-to-end sealed calls only", false, "tunnel_e2e_required", t.instanceID)
		return f, &e
	}
	if !t.isOnline(r) {
		e := routerError(f.CallID, "unavailable", "Instance "+t.instanceID+" is offline", true, "instance_offline", t.instanceID)
		return f, &e
	}
	rewritten, err := rewriteCallOpen(f, t, "")
	if err != nil {
		e := callError(f.CallID, "protocol_error", "Invalid call.open frame", false)
		return f, &e
	}
	return rewritten, nil
}

// tunnelScopeError refuses anything outside a tunnel's view. It names only
// the tunnel's own target, which the caller already knows, and reads the
// same whether or not what was asked for exists.
func tunnelScopeError(callID string, t *tunnel) frame {
	return routerError(callID, "permission_denied", "Outside this tunnel's scope (instance "+t.instanceID+")", false, "tunnel_scope", t.instanceID)
}

// credentialDigest is the hex SHA-256 of an end-to-end tunnel's credential,
// which the handshake prologue binds; empty for a plain tunnel.
func (t *tunnel) credentialDigest() string {
	if t.e2eKey == "" {
		return ""
	}
	return hex.EncodeToString(t.digest[:])
}

// isHandshake reports an end-to-end session handshake, the one TunnelHost
// method a tunnel connection may call: it is routed to the tunnel's target.
func isHandshake(f frame) bool { return f.Service == TunnelHostService && f.Method == "handshake" }

// reservedRouterMetaKey matches meshcall-tunnel-* and meshcall-token-* in any
// letter case: metadata lookups (meta() in the runtimes) may ignore case, so a
// mixed-case key must not survive to forge what only the Router sets.
func reservedRouterMetaKey(key string) bool {
	return hasFoldPrefix(key, tunnelMetaPrefix) || hasFoldPrefix(key, tokenMetaPrefix)
}

func hasFoldPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// applyRouterMetadata strips caller-supplied meshcall-tunnel-* and
// meshcall-token-* keys on an ordinary connection and, when the caller
// authenticated with a temporary token carrying a principal, injects
// meshcall-token-principal.
func applyRouterMetadata(f frame, tokenPrincipal string) frame {
	needsRewrite := tokenPrincipal != ""
	if !needsRewrite && f.Metadata != nil {
		var metadata map[string]string
		if json.Unmarshal(f.Metadata, &metadata) == nil {
			for key := range metadata {
				if reservedRouterMetaKey(key) {
					needsRewrite = true
					break
				}
			}
		}
	}
	if !needsRewrite {
		return f
	}
	if rewritten, err := rewriteCallOpen(f, nil, tokenPrincipal); err == nil {
		return rewritten
	}
	return f
}

// rewriteCallOpen re-encodes a call.open without caller-supplied Router-owned
// metadata and, for t or tokenPrincipal, with the Router's identity metadata
// (and target instance for tunnels). Every other field, known or not, is kept.
func rewriteCallOpen(f frame, t *tunnel, tokenPrincipal string) (frame, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(f.raw, &fields); err != nil {
		return f, err
	}
	var metadata map[string]string
	if f.Metadata != nil {
		if err := json.Unmarshal(f.Metadata, &metadata); err != nil {
			return f, err
		}
	}
	if metadata == nil { // absent, or "metadata": null
		metadata = map[string]string{}
	}
	for key := range metadata {
		if reservedRouterMetaKey(key) {
			delete(metadata, key)
		}
	}
	if t != nil {
		metadata[tunnelIDKey], metadata[tunnelPrincipalKey] = t.id, t.principal
		fields["instance_id"], _ = json.Marshal(t.instanceID)
	} else if tokenPrincipal != "" {
		metadata[tokenPrincipalKey] = tokenPrincipal
	}
	if len(metadata) == 0 {
		delete(fields, "metadata")
	} else {
		fields["metadata"], _ = json.Marshal(metadata)
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return f, err
	}
	return decode(data)
}

// sees reports whether u may call service/method and, on a tunnel, whether
// the target instance serves it: the view the Registry and OpenAPI show.
// Called under r.mu.
func (r *Router) sees(u *User, service, method string) bool {
	if !u.allowsCall(service, method) {
		return false
	}
	if u == nil || u.tunnel == nil {
		return true
	}
	host := r.instances[u.tunnel.instanceID]
	return host != nil && host.serves(service, method)
}

// seesAny reports whether u sees at least one method of the pool.
func (r *Router) seesAny(u *User, service string, pool *pool) bool {
	for name := range pool.methods {
		if r.sees(u, service, name) {
			return true
		}
	}
	return false
}

// seesInstance reports whether u's view includes the instance.
func seesInstance(u *User, instanceID string) bool {
	return u == nil || u.tunnel == nil || u.tunnel.instanceID == instanceID
}

// TunnelSnapshot lists every tunnel, for tooling and tests.
func (r *Router) tunnelSnapshot() []TunnelInfo {
	out := make([]TunnelInfo, 0, len(r.tunnels))
	for _, t := range r.tunnels {
		out = append(out, t.info(r))
	}
	slices.SortFunc(out, func(a, b TunnelInfo) int { return strings.Compare(a.TunnelID, b.TunnelID) })
	return out
}
