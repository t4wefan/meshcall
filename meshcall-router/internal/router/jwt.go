package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	defaultJWTMaxTTLSeconds = 3600
	jwtClockSkewSeconds     = 60
	maxJWTBytes             = 64 * 1024
	jwtCacheTTL             = 30 * time.Second
	jwtCacheSize            = 4096
)

// JWTKey configures one Ed25519 verification key for a JWTIssuer.
type JWTKey struct {
	KID       string `json:"kid"`
	PublicKey string `json:"public_key"`
}

// JWTIssuer configures an offline Ed25519 JWT issuer in the auth document.
// Roles, Register, Call, and InstanceIDs act as the hard permission ceiling
// that no JWT issued by this issuer may exceed.
type JWTIssuer struct {
	Issuer        string   `json:"issuer"`
	Audience      string   `json:"audience,omitempty"`
	MaxTTLSeconds *int     `json:"max_ttl_seconds,omitempty"`
	Roles         []string `json:"roles"`
	Register      []string `json:"register,omitempty"`
	Call          []string `json:"call,omitempty"`
	InstanceIDs   []string `json:"instance_ids,omitempty"`
	Keys          []JWTKey `json:"keys"`
}

type jwtIssuerEntry struct {
	issuer   string
	audience string
	maxTTL   time.Duration
	ceiling  *User
	keys     map[string]ed25519.PublicKey
}

type verifiedJWT struct {
	user         *User
	cacheExpires time.Time
}

type revocationKey struct {
	issuer    string
	principal string
}

type revocationState struct {
	issuer       string
	principal    string
	hash         string
	notBeforeSec int64
	expires      time.Time
}

type revocationEntry struct {
	Issuer       string `json:"issuer,omitempty"`
	Principal    string `json:"principal"`
	NotBeforeSec int64  `json:"not_before_unix_s"`
	ExpiresMS    int64  `json:"expires_at_unix_ms"`
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	KID string `json:"kid"`
}

type jwtAudience []string

func (a *jwtAudience) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*a = nil
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*a = []string{single}
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err == nil {
		*a = list
		return nil
	}
	return errors.New("aud must be a string or array of strings")
}

type jwtClaims struct {
	Iss    string      `json:"iss"`
	Sub    string      `json:"sub"`
	Aud    jwtAudience `json:"aud"`
	JTI    string      `json:"jti"`
	IAT    *int64      `json:"iat"`
	NBF    *int64      `json:"nbf"`
	EXP    *int64      `json:"exp"`
	Scopes []Scope     `json:"scopes"`
}

// NewJWTKey generates a fresh Ed25519 key pair for offline JWT issuance.
// It returns the 32-byte private key seed and 32-byte public key, both encoded
// as unpadded base64url.
func NewJWTKey() (privateSeedB64, publicKeyB64 string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return base64.RawURLEncoding.EncodeToString(priv.Seed()),
		base64.RawURLEncoding.EncodeToString(pub), nil
}

// parseEd25519PublicKey accepts a 32-byte raw Ed25519 public key in base64url
// (unpadded or padded), standard base64 (padded or unpadded), or a PKIX PEM
// PUBLIC KEY block.
func parseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("JWT public_key is empty")
	}
	if strings.HasPrefix(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("JWT public_key has invalid PEM encoding")
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, errors.New("JWT public_key PEM is not a valid PKIX public key")
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok || len(pub) != ed25519.PublicKeySize {
			return nil, errors.New("JWT public_key PEM must be an Ed25519 public key")
		}
		return pub, nil
	}
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		decoded, err := enc.DecodeString(trimmed)
		if err == nil && len(decoded) == ed25519.PublicKeySize {
			return ed25519.PublicKey(decoded), nil
		}
	}
	return nil, errors.New("JWT public_key must be a 32-byte Ed25519 public key (base64url, base64, or PEM PUBLIC KEY)")
}

// isJWTString reports whether a Bearer token uses the three-segment compact JWT
// shape without colliding with API keys (mk_), temporary tokens (mt_), or
// tunnel credentials (mtun_).
func isJWTString(token string) bool {
	return !strings.HasPrefix(token, apiKeyPrefix) &&
		!strings.HasPrefix(token, tokenPrefix) &&
		!strings.HasPrefix(token, tunnelPrefix) &&
		strings.Count(token, ".") == 2
}

func revocationHash(issuer, principal string) string {
	sum := sha256.Sum256([]byte(issuer + "\x00" + principal))
	return hex.EncodeToString(sum[:])
}

func (a *Auth) checkJWT(token string) (*User, *authFailure) {
	fail := &authFailure{status: http.StatusUnauthorized, message: "authentication failed"}
	if len(a.jwtIssuers) == 0 || len(token) == 0 || len(token) > maxJWTBytes {
		return nil, fail
	}
	now := time.Now()
	cacheKey := sha256.Sum256([]byte(token))

	a.mu.Lock()
	if cached, hit := a.verifiedJWT[cacheKey]; hit {
		if now.Before(cached.cacheExpires) && now.Before(cached.user.expires) &&
			!a.isJWTRevokedLocked(cached.user.jwtIssuer, cached.user.principal, cached.user.jwtIssuedAt, now) {
			a.mu.Unlock()
			return cached.user, nil
		}
		delete(a.verifiedJWT, cacheKey)
	}
	a.mu.Unlock()

	p1, rest, ok := strings.Cut(token, ".")
	if !ok || p1 == "" {
		return nil, fail
	}
	p2, p3, ok := strings.Cut(rest, ".")
	if !ok || p2 == "" || p3 == "" || strings.Contains(p3, ".") {
		return nil, fail
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(p1)
	if err != nil {
		return nil, fail
	}
	var hdr jwtHeader
	if json.Unmarshal(headerBytes, &hdr) != nil {
		return nil, fail
	}
	if hdr.Alg != "EdDSA" || (hdr.Typ != "" && hdr.Typ != "JWT") || hdr.KID == "" {
		return nil, fail
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(p3)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, fail
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(p2)
	if err != nil {
		return nil, fail
	}
	var claims jwtClaims
	if json.Unmarshal(payloadBytes, &claims) != nil {
		return nil, fail
	}

	issuerEntry, ok := a.jwtIssuers[claims.Iss]
	if !ok {
		return nil, fail
	}
	pubKey, ok := issuerEntry.keys[hdr.KID]
	if !ok {
		return nil, fail
	}

	signingInput := token[:len(p1)+1+len(p2)]
	if !ed25519.Verify(pubKey, []byte(signingInput), sigBytes) {
		return nil, fail
	}

	if claims.EXP == nil || claims.IAT == nil {
		return nil, fail
	}
	expSec, iatSec := *claims.EXP, *claims.IAT
	exp := time.Unix(expSec, 0)
	if !now.Before(exp) || expSec <= iatSec {
		return nil, fail
	}
	nowSec := now.Unix()
	if iatSec > nowSec+jwtClockSkewSeconds {
		return nil, fail
	}
	if claims.NBF != nil && *claims.NBF > nowSec+jwtClockSkewSeconds {
		return nil, fail
	}

	a.mu.Lock()
	maxTTL := a.tokenMaxTTL
	a.mu.Unlock()
	if maxTTL <= 0 || issuerEntry.maxTTL < maxTTL {
		maxTTL = issuerEntry.maxTTL
	}
	maxTTLSec := int64(maxTTL / time.Second)
	if maxTTLSec < 1 {
		maxTTLSec = 1
	}
	if uint64(expSec)-uint64(iatSec) > uint64(maxTTLSec) {
		return nil, fail
	}

	if issuerEntry.audience != "" && !slices.Contains(claims.Aud, issuerEntry.audience) {
		return nil, fail
	}
	if len(claims.Sub) > maxPrincipal {
		return nil, fail
	}

	user := &User{
		Username:    "jwt:" + issuerEntry.issuer,
		principal:   claims.Sub,
		expires:     exp,
		kind:        identityJWT,
		jwtIssuer:   issuerEntry.issuer,
		jwtID:       claims.JTI,
		jwtIssuedAt: iatSec,
	}
	if _, err := applyDelegatedScopes(issuerEntry.ceiling, claims.Scopes, user); err != nil {
		return nil, fail
	}

	cacheExpires := now.Add(jwtCacheTTL)
	if exp.Before(cacheExpires) {
		cacheExpires = exp
	}

	a.mu.Lock()
	if a.isJWTRevokedLocked(user.jwtIssuer, user.principal, user.jwtIssuedAt, now) {
		a.mu.Unlock()
		return nil, fail
	}
	if len(a.verifiedJWT) >= jwtCacheSize {
		clear(a.verifiedJWT)
	}
	a.verifiedJWT[cacheKey] = verifiedJWT{user: user, cacheExpires: cacheExpires}
	a.mu.Unlock()

	return user, nil
}

// isJWTRevokedLocked reports whether a JWT for (issuer, principal) issued at
// iatSec is covered by an active global or issuer-specific revocation.
// Called under a.mu.
func (a *Auth) isJWTRevokedLocked(issuer, principal string, iatSec int64, now time.Time) bool {
	if principal == "" || len(a.revocations) == 0 {
		return false
	}
	for _, key := range [2]revocationKey{{issuer: "", principal: principal}, {issuer: issuer, principal: principal}} {
		entry := a.revocations[key]
		if entry == nil {
			continue
		}
		if !now.Before(entry.expires) {
			if !a.clusterManaged {
				delete(a.revocations, key)
				delete(a.revocationsByHash, entry.hash)
			}
			continue
		}
		if iatSec <= entry.notBeforeSec {
			return true
		}
	}
	return false
}

func (a *Auth) defaultRevocationTTLSeconds() int {
	a.mu.Lock()
	maxTTL := a.tokenMaxTTL
	a.mu.Unlock()

	def := defaultJWTMaxTTLSeconds
	for _, ji := range a.jwtIssuers {
		if sec := int(ji.maxTTL / time.Second); sec > def {
			def = sec
		}
	}
	if maxTTL > 0 {
		if capSec := int(maxTTL / time.Second); capSec > 0 && def > capSec {
			def = capSec
		}
	}
	if def < 1 {
		def = 1
	}
	return def
}

func (a *Auth) prepareRevocation(issuer, principal string, ttlSeconds *int) (revocationEntry, error) {
	if principal == "" || len(principal) > maxPrincipal {
		return revocationEntry{}, errors.New("principal must be 1..512 bytes")
	}
	if strings.ContainsAny(issuer, ":\r\n") || len(issuer) > maxPrincipal {
		return revocationEntry{}, errors.New("invalid issuer")
	}
	ttl := a.defaultRevocationTTLSeconds()
	if ttlSeconds != nil {
		if err := a.checkTTL(*ttlSeconds); err != nil {
			return revocationEntry{}, err
		}
		ttl = *ttlSeconds
	}
	now := time.Now()
	notBeforeSec := now.Unix()
	expires := now.Add(time.Duration(ttl) * time.Second)

	a.mu.Lock()
	if existing := a.revocations[revocationKey{issuer: issuer, principal: principal}]; existing != nil && now.Before(existing.expires) {
		if existing.notBeforeSec > notBeforeSec {
			notBeforeSec = existing.notBeforeSec
		}
		if existing.expires.After(expires) {
			expires = existing.expires
		}
	}
	a.mu.Unlock()

	return revocationEntry{
		Issuer:       issuer,
		Principal:    principal,
		NotBeforeSec: notBeforeSec,
		ExpiresMS:    expires.UnixMilli(),
	}, nil
}

func (a *Auth) upsertRevocation(issuer, principal string, notBeforeSec int64, expires time.Time) {
	if a == nil || principal == "" {
		return
	}
	now := time.Now()
	key := revocationKey{issuer: issuer, principal: principal}
	hash := revocationHash(issuer, principal)

	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.clusterManaged && !now.Before(expires) {
		return
	}
	if existing := a.revocations[key]; existing != nil {
		if notBeforeSec > existing.notBeforeSec {
			existing.notBeforeSec = notBeforeSec
		}
		if expires.After(existing.expires) {
			existing.expires = expires
		}
		return
	}
	a.revocations[key] = &revocationState{
		issuer:       issuer,
		principal:    principal,
		hash:         hash,
		notBeforeSec: notBeforeSec,
		expires:      expires,
	}
	a.revocationsByHash[hash] = key
}

func (a *Auth) deleteRevocationByHash(hash string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if key, ok := a.revocationsByHash[hash]; ok {
		delete(a.revocations, key)
		delete(a.revocationsByHash, hash)
	}
	a.mu.Unlock()
}

func (a *Auth) reapExpiredRevocations(now time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if !a.clusterManaged {
		for key, entry := range a.revocations {
			if !now.Before(entry.expires) {
				delete(a.revocations, key)
				delete(a.revocationsByHash, entry.hash)
			}
		}
	}
	a.mu.Unlock()
}

func (a *Auth) collectExpiredRevocations(now time.Time, gcGrace time.Duration, limit int) (hashes []string, more bool) {
	if a == nil || limit <= 0 {
		return nil, false
	}
	cutoff := now.Add(-gcGrace)
	a.mu.Lock()
	for _, entry := range a.revocations {
		if !entry.expires.After(cutoff) {
			if len(hashes) >= limit {
				more = true
				break
			}
			hashes = append(hashes, entry.hash)
		}
	}
	a.mu.Unlock()
	return hashes, more
}

func (a *Auth) forgetExpiredRevocation(hash string, now time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if key, ok := a.revocationsByHash[hash]; ok {
		if entry := a.revocations[key]; entry != nil && !now.Before(entry.expires) {
			delete(a.revocations, key)
			delete(a.revocationsByHash, hash)
		}
	}
	a.mu.Unlock()
}
