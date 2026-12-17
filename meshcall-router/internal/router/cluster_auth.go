package router

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

type tokenEntry struct {
	TokenID           string              `json:"token_id"`
	Digest            string              `json:"digest"`
	Issuer            string              `json:"issuer"`
	Principal         string              `json:"principal,omitempty"`
	Roles             []string            `json:"roles"`
	Call              []string            `json:"call,omitempty"`
	Register          []string            `json:"register,omitempty"`
	InstanceIDs       []string            `json:"instance_ids,omitempty"`
	RegisterInstances map[string][]string `json:"register_instances,omitempty"`
	ExpiresUnixMS     int64               `json:"expires_at_unix_ms"`
	Revoked           bool                `json:"revoked,omitempty"`
}

func (c *cluster) tokenKey(id string) string        { return c.prefix + "tokens/" + id }
func (c *cluster) revocationKey(hash string) string { return c.prefix + "revocations/" + hash }

func tokenEntryFromUser(u *User) tokenEntry {
	return tokenEntry{
		TokenID:           u.tokenID,
		Digest:            hex.EncodeToString(u.tokenDigest[:]),
		Issuer:            u.Username,
		Principal:         u.principal,
		Roles:             slices.Clone(u.Roles),
		Call:              slices.Clone(u.Call),
		Register:          slices.Clone(u.Register),
		InstanceIDs:       slices.Clone(u.InstanceIDs),
		RegisterInstances: cloneStringSliceMap(u.registerInstances),
		ExpiresUnixMS:     u.expires.UnixMilli(),
	}
}

func cloneStringSliceMap(m map[string][]string) map[string][]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

func userFromTokenEntry(e tokenEntry) (*User, bool) {
	if e.TokenID == "" || e.Issuer == "" {
		return nil, false
	}
	digestBytes, err := hex.DecodeString(e.Digest)
	if err != nil || len(digestBytes) != sha256.Size {
		return nil, false
	}
	var digest [32]byte
	copy(digest[:], digestBytes)
	return &User{
		Username:          e.Issuer,
		Roles:             e.Roles,
		Register:          e.Register,
		Call:              e.Call,
		InstanceIDs:       e.InstanceIDs,
		expires:           time.UnixMilli(e.ExpiresUnixMS),
		tokenID:           e.TokenID,
		tokenDigest:       digest,
		principal:         e.Principal,
		kind:              identityToken,
		registerInstances: e.RegisterInstances,
	}, true
}

// Called under r.mu.
func (c *cluster) tokenPut(id string, value []byte) {
	if c.r.config.Auth == nil {
		return
	}
	var entry tokenEntry
	if json.Unmarshal(value, &entry) != nil {
		return
	}
	if entry.TokenID == "" {
		entry.TokenID = id
	}
	if entry.Revoked {
		c.r.revokeTokenLocal(entry.TokenID)
		return
	}
	u, ok := userFromTokenEntry(entry)
	if !ok {
		return
	}
	c.r.config.Auth.upsertToken(u)
}

// Called under r.mu.
func (c *cluster) tokenDelete(id string) {
	if c.r.config.Auth != nil {
		c.r.config.Auth.mu.Lock()
		u := c.r.config.Auth.tokens[id]
		if u != nil && !time.Now().Before(u.expires) && u.connections > 0 {
			// Cluster GC removed an expired token from the store; do not kick live peers.
			u.expiredGC = true
			if u.expiryPos > 0 {
				heap.Remove(&c.r.config.Auth.expiryHeap, u.expiryPos-1)
			}
			c.r.config.Auth.mu.Unlock()
			return
		}
		c.r.config.Auth.mu.Unlock()
	}
	c.r.revokeTokenLocal(id)
}

// revokeTokenLocal forgets tokenID and closes any live peer using it with 4401.
// Called under r.mu.
func (r *Router) revokeTokenLocal(tokenID string) {
	if r.config.Auth == nil {
		return
	}
	r.config.Auth.mu.Lock()
	user := r.config.Auth.tokens[tokenID]
	if user != nil {
		r.config.Auth.forgetLocked(tokenID, user)
	}
	r.config.Auth.mu.Unlock()
	if user != nil {
		for candidate := range r.peers {
			if candidate.user != nil && candidate.user.tokenID == tokenID {
				candidate.refuse("token_revoked")
			}
		}
	}
}

// applyRevocationLocal records a JWT principal revocation and immediately
// closes all matching live JWT peers issued at or before notBeforeSec with
// 4401 token_revoked. Called under r.mu.
func (r *Router) applyRevocationLocal(issuer, principal string, notBeforeSec int64, expires time.Time) int {
	if r.config.Auth == nil || principal == "" {
		return 0
	}
	r.config.Auth.upsertRevocation(issuer, principal, notBeforeSec, expires)
	if !time.Now().Before(expires) {
		return 0
	}
	disconnected := 0
	for candidate := range r.peers {
		u := candidate.user
		if u == nil || u.kind != identityJWT || u.principal != principal {
			continue
		}
		if issuer != "" && u.jwtIssuer != issuer {
			continue
		}
		if u.jwtIssuedAt <= notBeforeSec {
			candidate.refuse("token_revoked")
			disconnected++
		}
	}
	return disconnected
}

// Called under r.mu.
func (c *cluster) revocationPut(_ string, value []byte) {
	if c.r.config.Auth == nil {
		return
	}
	var entry revocationEntry
	if json.Unmarshal(value, &entry) != nil || entry.Principal == "" {
		return
	}
	c.r.applyRevocationLocal(entry.Issuer, entry.Principal, entry.NotBeforeSec, time.UnixMilli(entry.ExpiresMS))
}

// Called under r.mu.
func (c *cluster) revocationDelete(hash string) {
	if c.r.config.Auth == nil {
		return
	}
	c.r.config.Auth.deleteRevocationByHash(hash)
}
