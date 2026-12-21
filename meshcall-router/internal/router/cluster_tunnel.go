package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

type tunnelEntry struct {
	ID             string        `json:"tunnel_id"`
	Digest         string        `json:"digest"`
	Owner          string        `json:"owner,omitempty"`
	InstanceID     string        `json:"instance_id"`
	Principal      string        `json:"principal"`
	Scopes         []TunnelScope `json:"scopes"`
	ExpiresUnixMS  int64         `json:"expires_at_unix_ms"`
	MaxConnections int           `json:"max_connections,omitempty"`
	E2EKey         string        `json:"e2e_key,omitempty"`
	HostUser       string        `json:"host_user,omitempty"`
	HostNode       string        `json:"host_node,omitempty"`
	HostPeerID     string        `json:"host_peer_id,omitempty"`
	Online         bool          `json:"online"`
	ClosedReason   string        `json:"closed_reason,omitempty"`
}

func (c *cluster) tunnelKey(id string) string { return c.prefix + "tunnels/" + id }

func tunnelEntryFromTunnel(t *tunnel) tunnelEntry {
	return tunnelEntry{
		ID:             t.id,
		Digest:         hex.EncodeToString(t.digest[:]),
		Owner:          t.owner,
		InstanceID:     t.instanceID,
		Principal:      t.principal,
		Scopes:         slices.Clone(t.scopes),
		ExpiresUnixMS:  t.expires.UnixMilli(),
		MaxConnections: t.maxConnections,
		E2EKey:         t.e2eKey,
		HostUser:       t.hostUser,
		HostNode:       t.hostNode,
		HostPeerID:     t.hostPeerID,
		Online:         t.online,
	}
}

func buildTunnelUser(t *tunnel) *User {
	call := []string{RegistryService + "/list", RegistryService + "/describe", RegistryService + "/describe_instance"}
	if t.e2eKey != "" {
		call = append(call, TunnelHostService+"/handshake")
	}
	for _, scope := range t.scopes {
		for _, m := range scope.Methods {
			call = append(call, scope.Service+"/"+m)
		}
	}
	return &User{Username: "tunnel:" + t.id, Roles: []string{"client"}, Call: call, kind: identityTunnel, tunnel: t}
}

// Called under r.mu.
func (r *Router) installTunnelLocked(t *tunnel) {
	if existing := r.tunnels[t.id]; existing != nil {
		existing.hostUser = t.hostUser
		existing.hostNode = t.hostNode
		existing.hostPeerID = t.hostPeerID
		existing.online = t.online
		if len(t.rawEntry) > 0 {
			existing.rawEntry = t.rawEntry
		}
		if r.cluster != nil && existing.hostNode == r.cluster.id {
			if inst := r.instances[existing.instanceID]; inst != nil && inst.home == nil && inst.id == existing.hostPeerID {
				existing.host = inst
			} else {
				existing.host = nil
				if existing.online {
					expected := slices.Clone(existing.rawEntry)
					existing.online = false
					data, _ := json.Marshal(tunnelEntryFromTunnel(existing))
					existing.rawEntry = data
					key := r.cluster.tunnelKey(existing.id)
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
		} else if existing.host != nil && (r.cluster == nil || existing.hostNode != r.cluster.id) {
			existing.host = nil
		}
		return
	}
	if t.user == nil {
		t.user = buildTunnelUser(t)
	}
	if r.cluster != nil && t.hostNode == r.cluster.id && t.online {
		if inst := r.instances[t.instanceID]; inst != nil && inst.home == nil && inst.id == t.hostPeerID {
			t.host = inst
		} else {
			expected := slices.Clone(t.rawEntry)
			t.online = false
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
	r.tunnels[t.id], r.tunnelsByDigest[t.digest] = t, t
}

// Called under r.mu.
func (c *cluster) tunnelPut(id string, value []byte) {
	r := c.r
	var entry tunnelEntry
	if json.Unmarshal(value, &entry) != nil || entry.ID == "" {
		return
	}
	if entry.ClosedReason != "" {
		if t := r.tunnels[entry.ID]; t != nil {
			if entry.ClosedReason == "expired" && t.connections > 0 {
				t.expiredGC = true
				return
			}
			r.closeTunnelLocal(t, entry.ClosedReason)
		}
		return
	}
	digestBytes, err := hex.DecodeString(entry.Digest)
	if err != nil || len(digestBytes) != sha256.Size {
		return
	}
	var digest [32]byte
	copy(digest[:], digestBytes)
	t := &tunnel{
		id:             entry.ID,
		digest:         digest,
		owner:          entry.Owner,
		instanceID:     entry.InstanceID,
		principal:      entry.Principal,
		scopes:         entry.Scopes,
		expires:        time.UnixMilli(entry.ExpiresUnixMS),
		maxConnections: entry.MaxConnections,
		e2eKey:         entry.E2EKey,
		hostUser:       entry.HostUser,
		hostNode:       entry.HostNode,
		hostPeerID:     entry.HostPeerID,
		online:         entry.Online,
		rawEntry:       slices.Clone(value),
	}
	r.installTunnelLocked(t)
}

// Called under r.mu.
func (c *cluster) tunnelDelete(id string) {
	if t := c.r.tunnels[id]; t != nil {
		if !time.Now().Before(t.expires) && t.connections > 0 {
			// Cluster GC removed an expired tunnel; let live connections finish cleanly.
			t.expiredGC = true
			return
		}
		c.r.closeTunnelLocal(t, "revoked")
	}
}
