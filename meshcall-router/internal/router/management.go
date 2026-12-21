package router

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/t4wefan/meshcall/meshcall-router/internal/contract"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

const AuthService = "meshcall.router.v1.AuthService"
const RegistryService = "meshcall.router.v1.Registry"
const reservedPrefix = "meshcall.router."

const (
	tokenPrincipalKey = "meshcall-token-principal"
	tokenMetaPrefix   = "meshcall-token-"
)

type Scope struct {
	Service  string   `json:"service"`
	Methods  []string `json:"methods,omitempty"`
	Register bool     `json:"register,omitempty"`
	// InstanceIDs restricts a registration scope to these instance ids. An
	// issuer restricted to instance ids must name a subset; omitted, the
	// token inherits the issuer's restriction.
	InstanceIDs []string `json:"instance_ids,omitempty"`
}

type IssueTokenRequest struct {
	TTLSeconds int     `json:"ttl_seconds"`
	Scopes     []Scope `json:"scopes"`
	// Principal is an optional issuer-chosen caller identity (up to 512 UTF-8
	// bytes) the Router injects as meshcall-token-principal on routed calls.
	Principal string `json:"principal,omitempty"`
}

type IssueTokenResult struct {
	Token         string  `json:"token"`
	TokenID       string  `json:"token_id"`
	ExpiresUnixMS int64   `json:"expires_at_unix_ms"`
	Scopes        []Scope `json:"scopes"`
	Principal     string  `json:"principal,omitempty"`
}

// ttlError: ttl_seconds below 1 (tooShort) or above the Router's maximum,
// which the answer then names.
type ttlError struct {
	max      time.Duration
	tooShort bool
}

func (e *ttlError) Error() string {
	if e.tooShort {
		return "ttl_seconds must be at least 1"
	}
	return "ttl_seconds must be at most " + strconv.Itoa(int(e.max/time.Second)) + " (the Router's --token-max-ttl)"
}

// capacityError: the Router holds its maximum of outstanding tokens.
type capacityError struct{}

func (capacityError) Error() string { return "temporary token capacity reached" }

func (a *Auth) checkTTL(seconds int) error {
	a.mu.Lock()
	limit := a.tokenMaxTTL
	a.mu.Unlock()
	if seconds < 1 {
		return &ttlError{tooShort: true}
	}
	if time.Duration(seconds)*time.Second > limit {
		return &ttlError{max: limit}
	}
	return nil
}

type scopeError struct{ message string }

func (e *scopeError) Error() string { return e.message }

const (
	issueOpportunisticPrune = 8
	issueAtCapEvictBatch    = 16
	tokenReapInterval       = 5 * time.Second
	tokenReapBatch          = 1024
)

func (a *Auth) issue(issuer *User, request IssueTokenRequest) (IssueTokenResult, error) {
	user, result, err := a.buildIssue(issuer, request)
	if err != nil {
		return result, err
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ensureCapacityLocked(now) {
		return IssueTokenResult{}, capacityError{}
	}
	a.upsertTokenLocked(user, now)
	return result, nil
}

func (a *Auth) prepareIssue(issuer *User, request IssueTokenRequest) (*User, IssueTokenResult, error) {
	user, result, err := a.buildIssue(issuer, request)
	if err != nil {
		return nil, result, err
	}
	now := time.Now()
	a.mu.Lock()
	ok := a.ensureCapacityLocked(now)
	a.mu.Unlock()
	if !ok {
		return nil, IssueTokenResult{}, capacityError{}
	}
	return user, result, nil
}

func (a *Auth) buildIssue(issuer *User, request IssueTokenRequest) (*User, IssueTokenResult, error) {
	var result IssueTokenResult
	if issuer.tokenID != "" {
		return nil, result, errors.New("temporary tokens cannot issue tokens")
	}
	if err := a.checkTTL(request.TTLSeconds); err != nil {
		return nil, result, err
	}
	if len(request.Principal) > maxPrincipal {
		return nil, result, errors.New("principal must be at most 512 bytes")
	}
	user := &User{Username: issuer.Username, principal: request.Principal}
	effective, err := applyDelegatedScopes(issuer, request.Scopes, user)
	if err != nil {
		return nil, result, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, result, err
	}
	// The prefix keeps temporary tokens and API keys (mk_) apart by format.
	token := tokenPrefix + base64.RawURLEncoding.EncodeToString(secret)
	// The id is shown and logged; it must not be derived from the secret.
	user.tokenID = "tok_" + randomHex(12)
	user.tokenDigest = sha256.Sum256([]byte(token))
	user.kind = identityToken
	user.expires = time.Now().Add(time.Duration(request.TTLSeconds) * time.Second)
	return user, IssueTokenResult{Token: token, TokenID: user.tokenID, ExpiresUnixMS: user.expires.UnixMilli(), Scopes: effective, Principal: user.principal}, nil
}

// applyDelegatedScopes validates delegated scopes (used by both issue_token and
// stateless Ed25519 JWTs) against issuer's permission ceiling and populates
// target's Call, Register, registerInstances, and Roles.
func applyDelegatedScopes(issuer *User, scopes []Scope, target *User) ([]Scope, error) {
	if len(scopes) == 0 || len(scopes) > 128 {
		return nil, errors.New("scopes must contain 1..128 services")
	}
	seen := make(map[string]bool, len(scopes))
	// The result reports the effective scopes: inherited instance_ids included.
	effective := slices.Clone(scopes)
	for i, scope := range scopes {
		// Require concrete services. A token cannot grant a namespace wildcard
		// that might later include new services or the router's management API.
		if scope.Service == "" || strings.ContainsAny(scope.Service, "*/") || strings.HasPrefix(scope.Service, reservedPrefix) || seen[scope.Service] {
			return nil, errors.New("scopes require unique, concrete business service names")
		}
		seen[scope.Service] = true
		if len(scope.Methods) == 0 && !scope.Register {
			return nil, errors.New("scope grants no permissions")
		}
		for _, method := range scope.Methods {
			if method == "" || strings.Contains(method, "/") || (strings.Contains(method, "*") && method != "*") {
				return nil, errors.New("invalid method scope")
			}
			if !issuer.allowsRole("client") || !issuer.allowsCall(scope.Service, method) {
				return nil, &scopeError{"requested call scope exceeds issuer permissions"}
			}
			target.Call = append(target.Call, scope.Service+"/"+method)
		}
		if scope.Register {
			if !issuer.allowsRole("server") || !issuer.allowsRegistration(scope.Service) {
				return nil, &scopeError{"requested registration scope exceeds issuer permissions"}
			}
			target.Register = append(target.Register, scope.Service)
			ids := scope.InstanceIDs
			if err := validateInstanceIDs(ids); err != nil {
				return nil, err
			}
			if ids == nil {
				ids = issuer.InstanceIDs
				effective[i].InstanceIDs = slices.Clone(ids)
			}
			for _, id := range ids {
				if !issuer.allowsInstance(scope.Service, id) {
					return nil, &scopeError{"requested instance_ids exceed issuer permissions"}
				}
			}
			if ids != nil {
				if target.registerInstances == nil {
					target.registerInstances = map[string][]string{}
				}
				target.registerInstances[scope.Service] = slices.Clone(ids)
			}
		} else if scope.InstanceIDs != nil {
			return nil, errors.New("instance_ids applies to registration scopes only")
		}
	}
	if len(target.Call) > 0 {
		target.Roles = append(target.Roles, "client")
	}
	if len(target.Register) > 0 {
		target.Roles = append(target.Roles, "server")
	}
	return effective, nil
}

func (a *Auth) markExpiredIdleLocked(u *User) {
	if !u.expiredIdle {
		u.expiredIdle = true
		a.expiredIdle++
	}
	if u.gcPos > 0 {
		heap.Fix(&a.clusterGCHeap, u.gcPos-1)
	} else {
		heap.Push(&a.clusterGCHeap, u)
	}
}

func (a *Auth) clearExpiredIdleLocked(u *User) {
	if u.gcPos > 0 {
		heap.Remove(&a.clusterGCHeap, u.gcPos-1)
	}
	if u.expiredIdle {
		u.expiredIdle = false
		a.expiredIdle--
	}
}

// reindexTokenLocked places u in the right heap (or forgets it in standalone
// mode when already expired and idle) after insertion, expiry change, or
// connection count change. Called under a.mu.
func (a *Auth) reindexTokenLocked(u *User, now time.Time) {
	if now.Before(u.expires) {
		a.clearExpiredIdleLocked(u)
		if u.expiryPos > 0 {
			heap.Fix(&a.expiryHeap, u.expiryPos-1)
		} else {
			heap.Push(&a.expiryHeap, u)
		}
		return
	}
	if u.expiryPos > 0 {
		heap.Remove(&a.expiryHeap, u.expiryPos-1)
	}
	if u.connections > 0 {
		a.clearExpiredIdleLocked(u)
		return
	}
	if a.clusterManaged {
		a.markExpiredIdleLocked(u)
		return
	}
	a.forgetLocked(u.tokenID, u)
}

// advanceExpiryLocked pops up to maxPops expired entries from expiryHeap
// (unlimited when maxPops <= 0). Expired idle entries are forgotten in
// standalone mode or moved to clusterGCHeap in cluster mode. Reports whether
// additional expired entries remain at the top of expiryHeap. Called under a.mu.
func (a *Auth) advanceExpiryLocked(now time.Time, maxPops int) bool {
	popped := 0
	for len(a.expiryHeap) > 0 && !now.Before(a.expiryHeap[0].expires) {
		if maxPops > 0 && popped >= maxPops {
			return true
		}
		u := heap.Pop(&a.expiryHeap).(*User)
		popped++
		if u.connections > 0 {
			continue
		}
		if a.clusterManaged {
			a.markExpiredIdleLocked(u)
		} else {
			a.forgetLocked(u.tokenID, u)
		}
	}
	return false
}

// ensureCapacityLocked reports whether another temporary token fits under
// maxTokens. Fast path is O(1) when below cap; at cap it pops expired entries
// from expiryHeap until capacity opens or no expired entries remain, so an
// expired idle token never causes a false capacity error. Called under a.mu.
func (a *Auth) ensureCapacityLocked(now time.Time) bool {
	if len(a.tokens)-a.expiredIdle < a.maxTokens {
		a.advanceExpiryLocked(now, issueOpportunisticPrune)
		return true
	}
	freed := 0
	for len(a.expiryHeap) > 0 && !now.Before(a.expiryHeap[0].expires) {
		u := heap.Pop(&a.expiryHeap).(*User)
		if u.connections > 0 {
			continue
		}
		freed++
		if a.clusterManaged {
			a.markExpiredIdleLocked(u)
		} else {
			a.forgetLocked(u.tokenID, u)
		}
		if len(a.tokens)-a.expiredIdle < a.maxTokens && freed >= issueAtCapEvictBatch {
			break
		}
	}
	return len(a.tokens)-a.expiredIdle < a.maxTokens
}

// reapExpired advances up to batch expired tokens out of expiryHeap without
// holding a.mu for long. Reports whether more expired entries remain.
func (a *Auth) reapExpired(now time.Time, batch int) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	more := a.advanceExpiryLocked(now, batch)
	a.mu.Unlock()
	return more
}

// tokenReapLoop periodically drains expired idle tokens in bounded batches so
// memory stays bounded even when no issue_token calls arrive and a.mu is never
// held for long when many tokens expire together.
func (r *Router) tokenReapLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(tokenReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case now := <-ticker.C:
			for r.ctx.Err() == nil && r.config.Auth.reapExpired(now, tokenReapBatch) {
			}
			r.config.Auth.reapExpiredRevocations(now)
		}
	}
}

// collectClusterGCTokens pops up to limit expired idle token IDs whose expiry
// is at least gcGrace old, without scanning active tokens. Reports whether
// additional GC-ready tokens remain.
func (a *Auth) collectClusterGCTokens(now time.Time, gcGrace time.Duration, limit int) (ids []string, more bool) {
	if a == nil || limit <= 0 {
		return nil, false
	}
	cutoff := now.Add(-gcGrace)
	a.mu.Lock()
	defer a.mu.Unlock()
	advanceBudget := limit * 4
	popped := 0
	for len(a.expiryHeap) > 0 && !a.expiryHeap[0].expires.After(cutoff) {
		if popped >= advanceBudget {
			more = true
			break
		}
		u := heap.Pop(&a.expiryHeap).(*User)
		popped++
		if u.connections == 0 {
			a.markExpiredIdleLocked(u)
		}
	}
	for len(ids) < limit && len(a.clusterGCHeap) > 0 && !a.clusterGCHeap[0].expires.After(cutoff) {
		u := heap.Pop(&a.clusterGCHeap).(*User)
		ids = append(ids, u.tokenID)
	}
	if len(a.clusterGCHeap) > 0 && !a.clusterGCHeap[0].expires.After(cutoff) {
		more = true
	}
	return ids, more
}

// forgetExpiredGC removes a token locally after the cluster GC leader deleted
// it from the store. If live connections remain, it marks expiredGC instead.
func (a *Auth) forgetExpiredGC(id string, now time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if u := a.tokens[id]; u != nil && !now.Before(u.expires) {
		if u.connections == 0 {
			a.forgetLocked(id, u)
		} else {
			u.expiredGC = true
		}
	}
	a.mu.Unlock()
}

// requeueClusterGCTokens returns expired idle tokens whose store deletion did
// not complete back into clusterGCHeap for a future GC pass.
func (a *Auth) requeueClusterGCTokens(ids []string) {
	if a == nil || len(ids) == 0 {
		return
	}
	a.mu.Lock()
	for _, id := range ids {
		if u := a.tokens[id]; u != nil && u.expiredIdle && u.connections == 0 && u.gcPos == 0 {
			heap.Push(&a.clusterGCHeap, u)
		}
	}
	a.mu.Unlock()
}

func (a *Auth) upsertToken(user *User) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.upsertTokenLocked(user, now)
}

func (a *Auth) upsertTokenLocked(user *User, now time.Time) {
	if existing := a.tokens[user.tokenID]; existing != nil {
		existing.expires = user.expires
		existing.expiredGC = false
		a.tokenDigests[existing.tokenDigest] = existing.tokenID
		a.reindexTokenLocked(existing, now)
		return
	}
	user.expiryPos = 0
	user.gcPos = 0
	user.expiredIdle = false
	a.tokens[user.tokenID] = user
	a.tokenDigests[user.tokenDigest] = user.tokenID
	a.reindexTokenLocked(user, now)
}

func (a *Auth) forgetLocked(id string, user *User) {
	if user.expiryPos > 0 {
		heap.Remove(&a.expiryHeap, user.expiryPos-1)
	}
	a.clearExpiredIdleLocked(user)
	delete(a.tokens, id)
	delete(a.tokenDigests, user.tokenDigest)
}

// TokenInfo describes an outstanding temporary token, never its secret.
type TokenInfo struct {
	TokenID       string   `json:"token_id"`
	Issuer        string   `json:"issuer"`
	Principal     string   `json:"principal,omitempty"`
	InstanceIDs   []string `json:"instance_ids,omitempty"`
	ExpiresUnixMS int64    `json:"expires_at_unix_ms"`
	Expired       bool     `json:"expired"`
	Connections   int      `json:"connections"`
}

// boundInstances: the instance ids registration is restricted to, whether by
// the account or by a token's scopes.
func (u *User) boundInstances() []string {
	ids := slices.Clone(u.InstanceIDs)
	for _, list := range u.registerInstances {
		for _, id := range list {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

func (u *User) tokenInfo(now time.Time) TokenInfo {
	return TokenInfo{TokenID: u.tokenID, Issuer: u.Username, Principal: u.principal, InstanceIDs: u.boundInstances(), ExpiresUnixMS: u.expires.UnixMilli(),
		Expired: !now.Before(u.expires), Connections: u.connections}
}

// renew moves a token's expiry; the secret, scopes and instance ids stay.
func (a *Auth) renew(issuer *User, tokenID string, seconds int) (TokenInfo, error) {
	info, _, err := a.prepareRenew(issuer, tokenID, seconds)
	if err != nil {
		return TokenInfo{}, err
	}
	a.applyRenew(tokenID, time.UnixMilli(info.ExpiresUnixMS))
	return info, nil
}

func (a *Auth) prepareRenew(issuer *User, tokenID string, seconds int) (TokenInfo, tokenEntry, error) {
	if err := a.checkTTL(seconds); err != nil {
		return TokenInfo{}, tokenEntry{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	user := a.tokens[tokenID]
	now := time.Now()
	// Unknown, someone else's, revoked (forgotten) or expired: one answer, so
	// an issuer learns nothing about other issuers' tokens.
	if user == nil || user.Username != issuer.Username || !now.Before(user.expires) {
		return TokenInfo{}, tokenEntry{}, errTokenExpired
	}
	newExpires := now.Add(time.Duration(seconds) * time.Second)
	entry := tokenEntryFromUser(user)
	entry.ExpiresUnixMS = newExpires.UnixMilli()
	info := user.tokenInfo(now)
	info.ExpiresUnixMS = entry.ExpiresUnixMS
	info.Expired = false
	return info, entry, nil
}

func (a *Auth) applyRenew(tokenID string, newExpires time.Time) {
	now := time.Now()
	a.mu.Lock()
	if user := a.tokens[tokenID]; user != nil {
		user.expires = newExpires
		a.reindexTokenLocked(user, now)
	}
	a.mu.Unlock()
}

func (a *Auth) canRevoke(issuer *User, tokenID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	user := a.tokens[tokenID]
	return user != nil && user.Username == issuer.Username
}

var errTokenExpired = errors.New("Token is unknown, expired or revoked; issue a new one")

// tokenRefusal answers issue_token / renew_token failures.
func tokenRefusal(id string, err error) frame {
	var tooLong *ttlError
	var denied *scopeError
	switch {
	case errors.As(err, &tooLong) && tooLong.tooShort:
		return routerError(id, "invalid_argument", err.Error(), false, "ttl_invalid", "")
	case errors.As(err, &tooLong):
		f := callError(id, "invalid_argument", err.Error(), false)
		f.Error.Details, _ = json.Marshal(map[string]any{"source": "router", "reason": "ttl_too_long",
			"max_ttl_seconds": int(tooLong.max / time.Second)})
		return f
	case errors.Is(err, errTokenExpired):
		return routerError(id, "invalid_argument", err.Error(), false, "token_expired", "")
	case errors.As(err, &denied):
		return callError(id, "permission_denied", err.Error(), false)
	case errors.As(err, new(capacityError)):
		return routerError(id, "resource_exhausted", "Router temporary token capacity reached", true, "overloaded", "")
	}
	return callError(id, "invalid_argument", err.Error(), false)
}

func sendManagementResult(p *peer, callID string, result any) {
	payload, err := json.Marshal(result)
	if err != nil {
		p.send(callError(callID, "internal", "Could not encode router result", false))
		return
	}
	p.send(frame{Kind: "call.result", CallID: callID, Payload: payload})
}

// Called under Router.mu, as are all forwarding and registration mutations.
// Returns an optional post-lock closure so large responses (sorting, contract
// parsing, json.Marshal, and outbox encoding) do not hold Router.mu.
func (r *Router) management(p *peer, f frame) func() {
	fail := func(code, message string) { p.send(callError(f.CallID, code, message, false)) }
	if f.Service == RegistryService {
		return r.registry(p, f)
	}
	if f.Service == EndpointsService {
		return r.endpoints(p, f)
	}
	if f.Service == TunnelService {
		return r.tunnelService(p, f)
	}
	if p.user == nil {
		fail("unauthenticated", "Router accounts are not configured")
		return nil
	}
	if f.Service != AuthService {
		fail("method_not_found", "Unknown router service")
		return nil
	}
	var result any
	switch f.Method {
	case "whoami":
		var request struct{}
		if !readRequest(f.Payload, &request) {
			fail("invalid_argument", "whoami expects an empty object")
			return nil
		}
		var expires *int64
		if !p.user.expires.IsZero() {
			value := p.user.expires.UnixMilli()
			expires = &value
		}
		var tunnel *TunnelInfo
		if p.user.tunnel != nil {
			info := p.user.tunnel.info(r)
			tunnel = &info
		}
		result = struct {
			Username    string      `json:"username"`
			Roles       []string    `json:"roles"`
			Register    []string    `json:"register"`
			Call        []string    `json:"call"`
			InstanceIDs []string    `json:"instance_ids,omitempty"`
			Principal   string      `json:"principal,omitempty"`
			Expires     *int64      `json:"expires_at_unix_ms"`
			Tunnel      *TunnelInfo `json:"tunnel,omitempty"`
		}{p.user.Username, p.user.Roles, nonNil(p.user.Register), nonNil(p.user.Call), p.user.boundInstances(), p.user.tokenPrincipal(), expires, tunnel}
	case "issue_token":
		if !p.user.mayIssueTokens() {
			fail("permission_denied", "Only accounts may issue temporary tokens")
			return nil
		}
		var request IssueTokenRequest
		if !readRequest(f.Payload, &request) {
			fail("invalid_argument", "Invalid issue_token request")
			return nil
		}
		if r.cluster != nil {
			if !r.cluster.storeReachable() {
				p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
				return nil
			}
			user, issued, err := r.config.Auth.prepareIssue(p.user, request)
			if err != nil {
				p.send(tokenRefusal(f.CallID, err))
				return nil
			}
			data, _ := json.Marshal(tokenEntryFromUser(user))
			go func() {
				ctx, cancel := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				err := r.cluster.config.Store.Put(ctx, r.cluster.tokenKey(user.tokenID), data)
				cancel()
				r.cluster.observe(err)
				if err != nil {
					p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
					return
				}
				r.mu.Lock()
				r.config.Auth.upsertToken(user)
				r.mu.Unlock()
				payload, _ := json.Marshal(issued)
				p.send(frame{Kind: "call.result", CallID: f.CallID, Payload: payload})
			}()
			return nil
		}
		issued, err := r.config.Auth.issue(p.user, request)
		if err != nil {
			p.send(tokenRefusal(f.CallID, err))
			return nil
		}
		result = issued
	case "renew_token":
		if !p.user.mayIssueTokens() {
			fail("permission_denied", "Only accounts may renew temporary tokens")
			return nil
		}
		var request struct {
			TokenID    string `json:"token_id"`
			TTLSeconds int    `json:"ttl_seconds"`
		}
		if !readRequest(f.Payload, &request) || request.TokenID == "" {
			fail("invalid_argument", "token_id and ttl_seconds are required")
			return nil
		}
		if r.cluster != nil {
			if !r.cluster.storeReachable() {
				p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
				return nil
			}
			renewed, entry, err := r.config.Auth.prepareRenew(p.user, request.TokenID, request.TTLSeconds)
			if err != nil {
				p.send(tokenRefusal(f.CallID, err))
				return nil
			}
			data, _ := json.Marshal(entry)
			newExpires := time.UnixMilli(entry.ExpiresUnixMS)
			go func() {
				ctx, cancel := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				updated, err := r.cluster.config.Store.PutIfExists(ctx, r.cluster.tokenKey(request.TokenID), data)
				cancel()
				r.cluster.observe(err)
				if err != nil {
					p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
					return
				}
				if !updated {
					// Token was concurrently revoked or expired-GC'd; never resurrect it.
					p.send(tokenRefusal(f.CallID, errTokenExpired))
					return
				}
				r.mu.Lock()
				r.config.Auth.applyRenew(request.TokenID, newExpires)
				r.mu.Unlock()
				payload, _ := json.Marshal(struct {
					TokenID       string `json:"token_id"`
					ExpiresUnixMS int64  `json:"expires_at_unix_ms"`
				}{renewed.TokenID, renewed.ExpiresUnixMS})
				p.send(frame{Kind: "call.result", CallID: f.CallID, Payload: payload})
			}()
			return nil
		}
		// Under r.mu and a.mu: every reader of a token's expiry holds one.
		renewed, err := r.config.Auth.renew(p.user, request.TokenID, request.TTLSeconds)
		if err != nil {
			p.send(tokenRefusal(f.CallID, err))
			return nil
		}
		result = struct {
			TokenID       string `json:"token_id"`
			ExpiresUnixMS int64  `json:"expires_at_unix_ms"`
		}{renewed.TokenID, renewed.ExpiresUnixMS}
	case "list_tokens":
		if !p.user.mayIssueTokens() {
			fail("permission_denied", "Only accounts may list temporary tokens")
			return nil
		}
		var request struct{}
		if !readRequest(f.Payload, &request) {
			fail("invalid_argument", "list_tokens expects an empty object")
			return nil
		}
		a := r.config.Auth
		a.mu.Lock()
		now := time.Now()
		a.advanceExpiryLocked(now, issueAtCapEvictBatch)
		tokens := []TokenInfo{}
		for _, user := range a.tokens {
			if user.Username == p.user.Username && (now.Before(user.expires) || user.connections > 0) {
				tokens = append(tokens, user.tokenInfo(now))
			}
		}
		a.mu.Unlock()
		return func() {
			slices.SortFunc(tokens, func(x, y TokenInfo) int { return cmp.Compare(x.ExpiresUnixMS, y.ExpiresUnixMS) })
			sendManagementResult(p, f.CallID, struct {
				Tokens []TokenInfo `json:"tokens"`
			}{tokens})
		}
	case "revoke_token":
		if !p.user.mayIssueTokens() {
			fail("permission_denied", "Only accounts may revoke temporary tokens")
			return nil
		}
		var request struct {
			TokenID string `json:"token_id"`
		}
		if !readRequest(f.Payload, &request) || request.TokenID == "" {
			fail("invalid_argument", "token_id is required")
			return nil
		}
		if r.cluster != nil {
			if !r.cluster.storeReachable() {
				p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
				return nil
			}
			if !r.config.Auth.canRevoke(p.user, request.TokenID) {
				result = struct {
					Revoked bool `json:"revoked"`
				}{false}
				break
			}
			go func() {
				key := r.cluster.tokenKey(request.TokenID)
				revokedEntry, _ := json.Marshal(tokenEntry{TokenID: request.TokenID, Revoked: true})
				ctx, cancel := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				_, err := r.cluster.config.Store.PutIfExists(ctx, key, revokedEntry)
				cancel()
				r.cluster.observe(err)
				if err != nil {
					p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
					return
				}
				ctx2, cancel2 := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				err = r.cluster.config.Store.DeleteKey(ctx2, key)
				cancel2()
				r.cluster.observe(err)
				if err != nil {
					p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
					return
				}
				r.mu.Lock()
				r.revokeTokenLocal(request.TokenID)
				r.mu.Unlock()
				payload, _ := json.Marshal(struct {
					Revoked bool `json:"revoked"`
				}{true})
				p.send(frame{Kind: "call.result", CallID: f.CallID, Payload: payload})
			}()
			return nil
		}
		r.config.Auth.mu.Lock()
		user := r.config.Auth.tokens[request.TokenID]
		revoked := user != nil && user.Username == p.user.Username
		if revoked {
			r.config.Auth.forgetLocked(request.TokenID, user)
		}
		r.config.Auth.mu.Unlock()
		if revoked {
			for candidate := range r.peers {
				if candidate.user != nil && candidate.user.tokenID == request.TokenID {
					candidate.refuse("token_revoked")
				}
			}
		}
		result = struct {
			Revoked bool `json:"revoked"`
		}{revoked}
	case "revoke_principal":
		if !p.user.mayIssueTokens() {
			fail("permission_denied", "Only accounts may revoke principals")
			return nil
		}
		var request struct {
			Principal  string `json:"principal"`
			TTLSeconds *int   `json:"ttl_seconds,omitempty"`
			Issuer     string `json:"issuer,omitempty"`
		}
		if !readRequest(f.Payload, &request) || request.Principal == "" {
			fail("invalid_argument", "principal is required")
			return nil
		}
		entry, err := r.config.Auth.prepareRevocation(request.Issuer, request.Principal, request.TTLSeconds)
		if err != nil {
			p.send(tokenRefusal(f.CallID, err))
			return nil
		}
		expires := time.UnixMilli(entry.ExpiresMS)
		if r.cluster != nil {
			if !r.cluster.storeReachable() {
				p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
				return nil
			}
			data, _ := json.Marshal(entry)
			key := r.cluster.revocationKey(revocationHash(entry.Issuer, entry.Principal))
			go func() {
				ctx, cancel := context.WithTimeout(r.cluster.ctx, clusterOpTimeout)
				err := r.cluster.config.Store.Put(ctx, key, data)
				cancel()
				r.cluster.observe(err)
				if err != nil {
					p.send(routerError(f.CallID, "unavailable", "Cluster store is unavailable", true, "cluster_store_unavailable", ""))
					return
				}
				r.mu.Lock()
				disconnected := r.applyRevocationLocal(entry.Issuer, entry.Principal, entry.NotBeforeSec, expires)
				r.mu.Unlock()
				payload, _ := json.Marshal(struct {
					Revoked       bool  `json:"revoked"`
					Disconnected  int   `json:"disconnected"`
					ExpiresUnixMS int64 `json:"expires_at_unix_ms"`
				}{true, disconnected, entry.ExpiresMS})
				p.send(frame{Kind: "call.result", CallID: f.CallID, Payload: payload})
			}()
			return nil
		}
		disconnected := r.applyRevocationLocal(entry.Issuer, entry.Principal, entry.NotBeforeSec, expires)
		result = struct {
			Revoked       bool  `json:"revoked"`
			Disconnected  int   `json:"disconnected"`
			ExpiresUnixMS int64 `json:"expires_at_unix_ms"`
		}{true, disconnected, entry.ExpiresMS}
	default:
		fail("method_not_found", "Unknown router method")
		return nil
	}
	return func() {
		sendManagementResult(p, f.CallID, result)
	}
}

func readRequest(payload []byte, value any) bool {
	if !bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(payload))
	d.DisallowUnknownFields()
	return d.Decode(value) == nil && d.Decode(new(any)) == io.EOF
}

func nonNil(values []string) []string {
	return append([]string{}, slices.Clone(values)...)
}

// --- Registry: what is registered, in what shape, and how healthy --------

// RegistryInstance is one instance as reported by the Registry service.
type RegistryInstance struct {
	ID          string `json:"id"`
	Inflight    int    `json:"inflight"`
	MaxInflight int    `json:"max_inflight,omitempty"`
	Breaker     string `json:"breaker"`
	Draining    bool   `json:"draining"`
	// Node is the cluster node the instance is connected to, in a cluster.
	// For another node's instance, inflight and breaker are this node's view
	// of the calls it forwarded there.
	Node string `json:"node,omitempty"`
}

type registryMethod struct {
	Name        string          `json:"name"`
	Stream      string          `json:"stream"`
	Balance     balance         `json:"balance"`
	Description *string         `json:"description,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
	Deprecated  *string         `json:"deprecated,omitempty"`
	Parameters  []string        `json:"parameters,omitempty"`
	// DuplexReason is why a duplex method needs the shape (from the contract).
	DuplexReason *string `json:"duplex_reason,omitempty"`
	// Instances lists the ids serving this method; during a rolling upgrade
	// a new method is served by a subset of the service's instances.
	Instances []string `json:"instances"`
}

type registryService struct {
	Name        string             `json:"name"`
	Version     string             `json:"version,omitempty"`
	Description *string            `json:"description,omitempty"`
	Targeted    bool               `json:"targeted"`
	Instances   []RegistryInstance `json:"instances"`
	Methods     []registryMethod   `json:"methods"`
}

// contractEntry is the subset of a portable contract entry the Registry reads.
type contractEntry struct {
	Version     string  `json:"version"`
	Description *string `json:"description"`
	Methods     []struct {
		Name         string          `json:"name"`
		Description  *string         `json:"description"`
		Annotations  json.RawMessage `json:"annotations"`
		Deprecated   *string         `json:"deprecated"`
		Parameters   []string        `json:"parameters"`
		DuplexReason *string         `json:"duplex_reason"`
	} `json:"methods"`
}

// RegistryInstanceMethod is one method registered by an instance as reported
// by Registry/describe_instance.
type RegistryInstanceMethod struct {
	Name    string  `json:"name"`
	Stream  string  `json:"stream"`
	Balance balance `json:"balance"`
}

// RegistryInstanceService is one service registered by an instance as reported
// by Registry/describe_instance.
type RegistryInstanceService struct {
	Name     string                   `json:"name"`
	Targeted bool                     `json:"targeted"`
	Methods  []RegistryInstanceMethod `json:"methods"`
}

// RegistryInstanceDetail is returned by Registry/describe_instance.
type RegistryInstanceDetail struct {
	ID           string                    `json:"id"`
	Inflight     int                       `json:"inflight"`
	MaxInflight  int                       `json:"max_inflight,omitempty"`
	Breaker      string                    `json:"breaker"`
	Draining     bool                      `json:"draining"`
	Node         string                    `json:"node,omitempty"`
	Capabilities []string                  `json:"capabilities,omitempty"`
	Services     []RegistryInstanceService `json:"services"`
}

type serviceSnapshot struct {
	service  registryService
	contract json.RawMessage
}

// Called under Router.mu. Readable without an account so that tooling works in
// development mode; with accounts configured it needs a call permission on
// meshcall.router.v1.Registry like any other service.
//
// Results are filtered by the caller's call permissions: a service appears
// only if the caller may call at least one of its methods, and only those
// methods (and their contract entries) are shown. Describing a service or
// instance the caller may not call is answered identically to describing one
// that does not exist, so the Registry cannot be used to probe hidden targets.
//
// Returns a post-lock reply closure so contract parsing, sorting, json.Marshal,
// and outbox frame encoding run without holding Router.mu.
func (r *Router) registry(p *peer, f frame) func() {
	fail := func(code, message string) { p.send(callError(f.CallID, code, message, false)) }
	switch f.Method {
	case "list":
		var request struct{}
		if !readRequest(f.Payload, &request) {
			fail("invalid_argument", "list expects an empty object")
			return nil
		}
		names := make([]string, 0, len(r.services))
		for name := range r.services {
			if r.seesAny(p.user, name, r.services[name]) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		snapshots := make([]serviceSnapshot, 0, len(names))
		for _, name := range names {
			snapshots = append(snapshots, r.snapshotService(name, p.user))
		}
		var status *ClusterStatus
		if r.cluster != nil {
			status = r.cluster.status()
		}
		return func() {
			services := make([]registryService, 0, len(snapshots))
			for _, snap := range snapshots {
				services = append(services, enrichServiceFromContract(snap))
			}
			sendManagementResult(p, f.CallID, struct {
				Services []registryService `json:"services"`
				Cluster  *ClusterStatus    `json:"cluster,omitempty"`
			}{services, status})
		}
	case "describe":
		var request struct {
			Service string `json:"service"`
		}
		if !readRequest(f.Payload, &request) || request.Service == "" {
			fail("invalid_argument", "describe expects {\"service\": name}")
			return nil
		}
		pool := r.services[request.Service]
		if pool == nil || !r.seesAny(p.user, request.Service, pool) {
			fail("method_not_found", "No instances registered for "+request.Service)
			return nil
		}
		snap := r.snapshotService(request.Service, p.user)
		filterContract := p.user != nil
		return func() {
			described := enrichServiceFromContract(snap)
			var filteredContract json.RawMessage
			if !filterContract {
				filteredContract = snap.contract
			} else if snap.contract != nil {
				allowed := make(map[string]bool, len(described.Methods))
				for _, m := range described.Methods {
					allowed[m.Name] = true
				}
				filteredContract = filterContractByMethods(snap.contract, allowed)
			}
			sendManagementResult(p, f.CallID, struct {
				registryService
				Contract json.RawMessage `json:"contract,omitempty"`
			}{described, filteredContract})
		}
	case "describe_instance":
		var request struct {
			InstanceID string `json:"instance_id"`
		}
		if !readRequest(f.Payload, &request) || request.InstanceID == "" {
			fail("invalid_argument", "describe_instance expects {\"instance_id\": id}")
			return nil
		}
		inst := r.instances[request.InstanceID]
		if inst == nil || !seesInstance(p.user, request.InstanceID) {
			p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" is not registered", false, "instance_unknown", request.InstanceID))
			return nil
		}
		services := make([]RegistryInstanceService, 0, len(inst.services))
		for _, s := range inst.services {
			methods := make([]RegistryInstanceMethod, 0, len(s.Methods))
			for _, m := range s.Methods {
				if r.sees(p.user, s.Name, m.Name) {
					methods = append(methods, RegistryInstanceMethod{
						Name:    m.Name,
						Stream:  m.Stream,
						Balance: m.Balance,
					})
				}
			}
			if len(methods) > 0 {
				services = append(services, RegistryInstanceService{
					Name:     s.Name,
					Targeted: s.Targeted,
					Methods:  methods,
				})
			}
		}
		if len(services) == 0 {
			// Indistinguishable from an unregistered instance so callers cannot probe hidden instances.
			p.send(routerError(f.CallID, "unavailable", "Instance "+request.InstanceID+" is not registered", false, "instance_unknown", request.InstanceID))
			return nil
		}
		now := time.Now()
		detail := RegistryInstanceDetail{
			ID:           inst.instanceID,
			Inflight:     inst.inflight,
			MaxInflight:  inst.maxInflight,
			Breaker:      string(inst.health.state(now)),
			Draining:     inst.draining,
			Node:         r.nodeOf(inst),
			Capabilities: slices.Clone(inst.capabilities),
			Services:     services,
		}
		return func() {
			slices.SortFunc(detail.Services, func(a, b RegistryInstanceService) int { return strings.Compare(a.Name, b.Name) })
			for i := range detail.Services {
				slices.SortFunc(detail.Services[i].Methods, func(a, b RegistryInstanceMethod) int { return strings.Compare(a.Name, b.Name) })
			}
			sendManagementResult(p, f.CallID, detail)
		}
	default:
		fail("method_not_found", "Unknown Registry method "+f.Method)
		return nil
	}
}

func filterContractByMethods(raw json.RawMessage, allowed map[string]bool) json.RawMessage {
	if raw == nil {
		return nil
	}
	decoded, err := contract.DecodeOrdered(raw)
	doc, ok := decoded.(*contract.Object)
	if err != nil || !ok {
		return nil
	}
	methods, _ := doc.Values["methods"].([]any)
	kept := make([]any, 0, len(methods))
	for _, m := range methods {
		if entry, ok := m.(*contract.Object); ok && allowed[entry.Str("name")] {
			kept = append(kept, m)
		}
	}
	doc.Set("methods", kept)
	return contract.Encode(doc)
}

// visibleContract keeps only the method entries u sees, preserving the
// document's key order so schemas read the same as the service registered them.
func (r *Router) visibleContract(raw json.RawMessage, service string, u *User) json.RawMessage {
	if raw == nil || u == nil {
		return raw
	}
	decoded, err := contract.DecodeOrdered(raw)
	doc, ok := decoded.(*contract.Object)
	if err != nil || !ok {
		return nil
	}
	methods, _ := doc.Values["methods"].([]any)
	kept := make([]any, 0, len(methods))
	for _, m := range methods {
		if entry, ok := m.(*contract.Object); ok && r.sees(u, service, entry.Str("name")) {
			kept = append(kept, m)
		}
	}
	doc.Set("methods", kept)
	return contract.Encode(doc)
}

func (r *Router) snapshotService(name string, u *User) serviceSnapshot {
	pool := r.services[name]
	out := registryService{Name: name, Targeted: pool.targeted, Instances: []RegistryInstance{}, Methods: []registryMethod{}}
	now := time.Now()
	for _, inst := range pool.instances {
		if !seesInstance(u, inst.instanceID) {
			continue
		}
		out.Instances = append(out.Instances, RegistryInstance{
			ID: inst.instanceID, Inflight: inst.inflight, MaxInflight: inst.maxInflight,
			Breaker: string(inst.health.state(now)), Draining: inst.draining, Node: r.nodeOf(inst),
		})
	}
	// Draining instances have left the pool but still hold the id.
	for id, inst := range r.instances {
		if inst.draining && seesInstance(u, id) && slices.ContainsFunc(inst.services, func(s service) bool { return s.Name == name }) {
			out.Instances = append(out.Instances, RegistryInstance{ID: id, Inflight: inst.inflight, MaxInflight: inst.maxInflight,
				Breaker: string(inst.health.state(now)), Draining: true, Node: r.nodeOf(inst)})
		}
	}
	for _, m := range sortedMethods(pool.methods) {
		if !r.sees(u, name, m.Name) {
			continue
		}
		rm := registryMethod{Name: m.Name, Stream: m.Stream, Balance: m.Balance, Instances: []string{}}
		for _, inst := range pool.instances {
			if inst.serves(name, m.Name) && seesInstance(u, inst.instanceID) {
				rm.Instances = append(rm.Instances, inst.instanceID)
			}
		}
		out.Methods = append(out.Methods, rm)
	}
	return serviceSnapshot{service: out, contract: pool.contract}
}

func enrichServiceFromContract(snap serviceSnapshot) registryService {
	out := snap.service
	if snap.contract == nil {
		return out
	}
	var entry contractEntry
	if json.Unmarshal(snap.contract, &entry) != nil {
		return out
	}
	out.Version, out.Description = entry.Version, entry.Description
	if len(entry.Methods) > 0 && len(out.Methods) > 0 {
		byName := make(map[string]int, len(entry.Methods))
		for i, cm := range entry.Methods {
			byName[cm.Name] = i
		}
		for i := range out.Methods {
			if idx, ok := byName[out.Methods[i].Name]; ok {
				cm := entry.Methods[idx]
				out.Methods[i].Description = cm.Description
				out.Methods[i].Annotations = cm.Annotations
				out.Methods[i].Deprecated = cm.Deprecated
				out.Methods[i].Parameters = cm.Parameters
				out.Methods[i].DuplexReason = cm.DuplexReason
			}
		}
	}
	return out
}

func sortedMethods(methods map[string]method) []method {
	out := make([]method, 0, len(methods))
	for _, m := range methods {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b method) int { return strings.Compare(a.Name, b.Name) })
	return out
}
