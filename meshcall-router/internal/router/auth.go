package router

import (
	"bytes"
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const passwordIterations = 600000

type User struct {
	Username     string   `json:"username"`
	PasswordHash string   `json:"password_hash"`
	Roles        []string `json:"roles"`
	Register     []string `json:"register,omitempty"`
	Call         []string `json:"call,omitempty"`
	// InstanceIDs, when set, are the only instance ids this identity may
	// register under, so it cannot impersonate another instance.
	InstanceIDs []string `json:"instance_ids,omitempty"`
	salt        []byte
	key         []byte
	expires     time.Time
	tokenID     string
	tokenDigest [32]byte
	// principal is an optional issuer-chosen caller identity for a temporary
	// token, injected by the Router as meshcall-token-principal on routed calls.
	principal string
	// connections counts the live connections (and HTTP requests) on a
	// token, so an expired token holding some is kept for revoke_token.
	connections int
	expiredGC   bool // deleted from cluster store after expiry while connections stayed live
	// Heap positions (1-based; 0 means absent) for Auth's expiry and cluster GC
	// min-heaps, protected by Auth.mu.
	expiryPos   int
	gcPos       int
	expiredIdle bool // expired with connections == 0 in cluster mode; excluded from active capacity
	// Stateless JWT fields (set when kind == identityJWT).
	jwtIssuer   string
	jwtID       string
	jwtIssuedAt int64 // iat in integer Unix seconds
	kind        identityKind
	// registerInstances restricts a token's registration per service.
	registerInstances map[string][]string
	tunnel            *tunnel // set for the identity of a tunnel connection
}

// identityKind says how a caller authenticated. Only accounts may issue
// temporary tokens; every other kind is already a delegated or public identity.
type identityKind int

const (
	identityAccount identityKind = iota
	identityToken
	identityJWT
	identityAPIKey
	identityAnonymous
	identityTunnel
)

// AnonymousUser is the reserved username for callers without credentials.
const AnonymousUser = "anonymous"

// APIKey is a long-lived credential for machine callers, configured in the
// auth file. Keys are 256-bit random strings, so a SHA-256 digest is enough
// (PBKDF2 exists to slow guessing of human passwords).
type APIKey struct {
	ID       string   `json:"id"`
	KeyHash  string   `json:"key_hash"`
	Roles    []string `json:"roles"`
	Register []string `json:"register,omitempty"`
	Call     []string `json:"call,omitempty"`
	// InstanceIDs restricts registration as for accounts.
	InstanceIDs []string `json:"instance_ids,omitempty"`
}

const (
	apiKeyPrefix = "mk_"
	tokenPrefix  = "mt_"
)

// mayIssueTokens: tokens, API keys and anonymous callers cannot delegate.
func (u *User) mayIssueTokens() bool { return u != nil && u.kind == identityAccount }

// tokenPrincipal returns the issuer-chosen principal of a temporary token or
// stateless JWT (sub), or "".
func (u *User) tokenPrincipal() string {
	if u == nil || (u.kind != identityToken && u.kind != identityJWT) {
		return ""
	}
	return u.principal
}

// Accounts are immutable after startup; temporary tokens are synchronized separately.
type Auth struct {
	users      map[string]*User
	apiKeys    map[string]apiKeyEntry
	jwtIssuers map[string]*jwtIssuerEntry
	anonymous  *User
	slots      chan struct{}
	dummy      *User
	mu         sync.Mutex
	tokens     map[string]*User // by token id
	// tokenDigests finds a token's id from its secret's digest.
	tokenDigests map[[32]byte]string
	// expiryHeap orders potentially unexpired tokens by earliest expiry so
	// capacity checks and expiration pruning avoid O(N) scans.
	expiryHeap tokenExpiryHeap
	// clusterGCHeap orders cluster-managed expired idle tokens by oldest expiry
	// so leader GC deletes entries past gcGrace without scanning active tokens.
	clusterGCHeap tokenGCHeap
	// expiredIdle counts tokens in tokens currently marked expiredIdle (excluded
	// from maxTokens capacity even while cluster GC deletes them from the store).
	expiredIdle       int
	verified          map[[32]byte]verifiedBasic // successful Basic checks, a cache
	verifiedJWT       map[[32]byte]verifiedJWT   // successful Ed25519 JWT checks, a bounded cache
	revocations       map[revocationKey]*revocationState
	revocationsByHash map[string]revocationKey
	// Token limits, set by the Router (Config.TokenMaxTTL, MaxTokens).
	tokenMaxTTL    time.Duration
	maxTokens      int
	clusterManaged bool
}

// tokenExpiryHeap orders temporary tokens by expires (earliest first).
// Mutated only under Auth.mu.
type tokenExpiryHeap []*User

func (h tokenExpiryHeap) Len() int           { return len(h) }
func (h tokenExpiryHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h tokenExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].expiryPos, h[j].expiryPos = i+1, j+1
}

func (h *tokenExpiryHeap) Push(x any) {
	u := x.(*User)
	*h = append(*h, u)
	u.expiryPos = len(*h)
}

func (h *tokenExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	u := old[n-1]
	old[n-1] = nil
	u.expiryPos = 0
	*h = old[:n-1]
	return u
}

// tokenGCHeap orders cluster-managed expired idle tokens by expires (oldest
// first). Mutated only under Auth.mu.
type tokenGCHeap []*User

func (h tokenGCHeap) Len() int           { return len(h) }
func (h tokenGCHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h tokenGCHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].gcPos, h[j].gcPos = i+1, j+1
}

func (h *tokenGCHeap) Push(x any) {
	u := x.(*User)
	*h = append(*h, u)
	u.gcPos = len(*h)
}

func (h *tokenGCHeap) Pop() any {
	old := *h
	n := len(old)
	u := old[n-1]
	old[n-1] = nil
	u.gcPos = 0
	*h = old[:n-1]
	return u
}

func (a *Auth) setTokenLimits(maxTTL time.Duration, maxTokens int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokenMaxTTL, a.maxTokens = maxTTL, maxTokens
}

func (a *Auth) setClusterManaged(enabled bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.clusterManaged == enabled {
		return
	}
	a.clusterManaged = enabled
	if !enabled {
		now := time.Now()
		for len(a.clusterGCHeap) > 0 {
			a.reindexTokenLocked(a.clusterGCHeap[0], now)
		}
	}
}

type apiKeyEntry struct {
	digest [32]byte
	user   *User
}

type verifiedBasic struct {
	user    *User
	expires time.Time
}

const (
	basicCacheTTL  = time.Minute
	basicCacheSize = 1024
)

func HashPassword(password string) (string, error) {
	if len(password) == 0 || len(password) > 1024 {
		return "", errors.New("password must contain 1 to 1024 UTF-8 bytes")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, passwordIterations, 32)
	if err != nil {
		return "", err
	}
	return "pbkdf2-sha256$600000$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(key), nil
}

func LoadAuth(path string) (*Auth, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read auth file: %w", err)
	}
	return ParseAuth(data)
}

// ParseAuth reads an auth document (the contents of an auth file), for
// deployments that pass it inline, e.g. through MESHCALL_ROUTER_AUTH.
func ParseAuth(data []byte) (*Auth, error) {
	var config struct {
		Users      []User      `json:"users"`
		APIKeys    []APIKey    `json:"api_keys"`
		JWTIssuers []JWTIssuer `json:"jwt_issuers"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&config); err != nil {
		return nil, errors.New("invalid auth file")
	}
	if d.Decode(new(any)) != io.EOF || len(config.Users)+len(config.APIKeys)+len(config.JWTIssuers) == 0 {
		return nil, errors.New("auth file must contain at least one user, API key, or JWT issuer")
	}
	auth := &Auth{
		users:             make(map[string]*User),
		apiKeys:           make(map[string]apiKeyEntry),
		jwtIssuers:        make(map[string]*jwtIssuerEntry),
		slots:             make(chan struct{}, 8),
		tokens:            make(map[string]*User),
		tokenDigests:      make(map[[32]byte]string),
		verified:          make(map[[32]byte]verifiedBasic),
		verifiedJWT:       make(map[[32]byte]verifiedJWT),
		revocations:       make(map[revocationKey]*revocationState),
		revocationsByHash: make(map[string]revocationKey),
		// Without an "anonymous" entry, callers without credentials may connect but call nothing.
		anonymous: &User{Username: AnonymousUser, Roles: []string{"client"}, kind: identityAnonymous},
	}
	for i := range config.Users {
		u := &config.Users[i]
		if u.Username == "" || strings.ContainsAny(u.Username, ":\r\n") || len(u.Roles) == 0 {
			return nil, errors.New("auth user requires a username and roles")
		}
		if _, exists := auth.users[u.Username]; exists || (u.Username == AnonymousUser && auth.anonymous.Call != nil) {
			return nil, errors.New("duplicate auth username")
		}
		if err := validatePermissions(u.Roles, u.Register, u.Call); err != nil {
			return nil, err
		}
		if err := validateInstanceIDs(u.InstanceIDs); err != nil {
			return nil, err
		}
		if u.Username == AnonymousUser {
			// Reserved: no password, client only, never registers or issues.
			if u.PasswordHash != "" || len(u.Register) > 0 || !slices.Equal(u.Roles, []string{"client"}) {
				return nil, errors.New(`the "anonymous" user takes no password_hash, no register list, and roles ["client"] only`)
			}
			auth.anonymous = &User{Username: AnonymousUser, Roles: u.Roles, Call: nonNilRules(u.Call), kind: identityAnonymous}
			continue
		}
		parts := strings.Split(u.PasswordHash, "$")
		if len(parts) != 4 || parts[0] != "pbkdf2-sha256" || parts[1] != "600000" {
			return nil, errors.New("unsupported password hash; use hash-password")
		}
		var err error
		u.salt, err = hex.DecodeString(parts[2])
		if err != nil || len(u.salt) != 16 {
			return nil, errors.New("invalid password hash salt")
		}
		u.key, err = hex.DecodeString(parts[3])
		if err != nil || len(u.key) != 32 {
			return nil, errors.New("invalid password hash key")
		}
		auth.users[u.Username] = u
		auth.dummy = u
	}
	if auth.dummy == nil { // equal-cost rejection needs some password to compare
		hash, err := HashPassword("unused-dummy-password")
		if err != nil {
			return nil, err
		}
		parts := strings.Split(hash, "$")
		salt, _ := hex.DecodeString(parts[2])
		key, _ := hex.DecodeString(parts[3])
		auth.dummy = &User{salt: salt, key: key}
	}
	for _, k := range config.APIKeys {
		if k.ID == "" || strings.ContainsAny(k.ID, "_:\r\n ") || len(k.Roles) == 0 {
			return nil, errors.New("API key requires an id (no '_' or spaces) and roles")
		}
		if _, exists := auth.apiKeys[k.ID]; exists {
			return nil, errors.New("duplicate API key id")
		}
		digest, err := hex.DecodeString(k.KeyHash)
		if err != nil || len(digest) != 32 {
			return nil, errors.New("API key key_hash must be a SHA-256 hex digest; use new-api-key")
		}
		if err := validatePermissions(k.Roles, k.Register, k.Call); err != nil {
			return nil, err
		}
		if err := validateInstanceIDs(k.InstanceIDs); err != nil {
			return nil, err
		}
		entry := apiKeyEntry{user: &User{Username: "api-key:" + k.ID, Roles: k.Roles, Register: k.Register, Call: k.Call, InstanceIDs: k.InstanceIDs, kind: identityAPIKey}}
		copy(entry.digest[:], digest)
		auth.apiKeys[k.ID] = entry
	}
	for _, ji := range config.JWTIssuers {
		if ji.Issuer == "" || strings.ContainsAny(ji.Issuer, ":\r\n") {
			return nil, errors.New("JWT issuer name must be non-empty without ':', CR, or LF")
		}
		if _, exists := auth.jwtIssuers[ji.Issuer]; exists {
			return nil, errors.New("duplicate JWT issuer")
		}
		if len(ji.Roles) == 0 {
			return nil, errors.New("JWT issuer requires roles")
		}
		if err := validatePermissions(ji.Roles, ji.Register, ji.Call); err != nil {
			return nil, err
		}
		if err := validateInstanceIDs(ji.InstanceIDs); err != nil {
			return nil, err
		}
		maxTTLSec := defaultJWTMaxTTLSeconds
		if ji.MaxTTLSeconds != nil {
			if *ji.MaxTTLSeconds < 1 {
				return nil, errors.New("JWT issuer max_ttl_seconds must be at least 1")
			}
			maxTTLSec = *ji.MaxTTLSeconds
		}
		if len(ji.Keys) == 0 {
			return nil, errors.New("JWT issuer requires at least one key")
		}
		keys := make(map[string]ed25519.PublicKey, len(ji.Keys))
		for _, k := range ji.Keys {
			if k.KID == "" || strings.ContainsAny(k.KID, "\r\n") {
				return nil, errors.New("JWT key requires a non-empty kid")
			}
			if _, dup := keys[k.KID]; dup {
				return nil, errors.New("duplicate JWT key id")
			}
			pub, err := parseEd25519PublicKey(k.PublicKey)
			if err != nil {
				return nil, err
			}
			keys[k.KID] = pub
		}
		auth.jwtIssuers[ji.Issuer] = &jwtIssuerEntry{
			issuer:   ji.Issuer,
			audience: ji.Audience,
			maxTTL:   time.Duration(maxTTLSec) * time.Second,
			ceiling: &User{
				Username:    "jwt:" + ji.Issuer,
				Roles:       slices.Clone(ji.Roles),
				Register:    slices.Clone(ji.Register),
				Call:        slices.Clone(ji.Call),
				InstanceIDs: slices.Clone(ji.InstanceIDs),
			},
			keys: keys,
		}
	}
	return auth, nil
}

func nonNilRules(rules []string) []string {
	if rules == nil {
		return []string{}
	}
	return rules
}

func validatePermissions(roles, register, call []string) error {
	for _, role := range roles {
		if role != "client" && role != "server" {
			return errors.New("auth role must be client or server")
		}
	}
	for _, rule := range register {
		if rule != "*" && (rule == "" || strings.ContainsAny(rule, "*/")) {
			return errors.New("register ACL requires exact service names or *")
		}
	}
	for _, rule := range call {
		if rule == "*" {
			continue
		}
		service, method, ok := strings.Cut(rule, "/")
		if !ok || service == "" || strings.Contains(service, "*") || method == "" ||
			strings.Contains(method, "/") || (strings.Contains(method, "*") && method != "*") {
			return errors.New("call ACL requires service/method, service/*, or *")
		}
	}
	return nil
}

// validateInstanceIDs accepts an absent list or a non-empty one of non-empty ids.
func validateInstanceIDs(ids []string) error {
	if ids != nil && len(ids) == 0 {
		return errors.New("instance_ids must list at least one id; omit it to allow any")
	}
	for _, id := range ids {
		if id == "" || strings.ContainsAny(id, "*\r\n") {
			return errors.New("instance_ids requires exact, non-empty instance ids")
		}
	}
	return nil
}

// NewAPIKey generates a key for id and the digest to put in the auth file.
func NewAPIKey(id string) (key, keyHash string, err error) {
	if id == "" || strings.ContainsAny(id, "_:\r\n ") {
		return "", "", errors.New("API key id must be non-empty without '_', ':' or spaces")
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", "", err
	}
	key = apiKeyPrefix + id + "_" + hex.EncodeToString(secret)
	digest := sha256.Sum256([]byte(key))
	return key, hex.EncodeToString(digest[:]), nil
}

// authFailure says why a request was not authenticated; challenge asks the
// caller to send Basic credentials.
type authFailure struct {
	status    int
	message   string
	challenge bool
}

// check authenticates an HTTP request (a WebSocket upgrade or an HTTP call).
// It never writes a response, so each entry point answers in its own format.
func (a *Auth) check(r *http.Request) (*User, *authFailure) {
	return a.checkHeader(r.Header.Get("Authorization"))
}

// checkHeader authenticates an Authorization value, from a request header or
// a hello frame.
func (a *Auth) checkHeader(header string) (*User, *authFailure) {
	if a == nil {
		return nil, nil
	}
	if header == "" {
		// No credentials at all: the anonymous user. Presented credentials
		// that fail are refused below, never downgraded to anonymous.
		return a.anonymous, nil
	}
	if scheme, token, ok := strings.Cut(header, " "); ok && strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, apiKeyPrefix) {
		rest := strings.TrimPrefix(token, apiKeyPrefix)
		id, _, _ := strings.Cut(rest, "_")
		entry, exists := a.apiKeys[id]
		digest := sha256.Sum256([]byte(token))
		if exists && subtle.ConstantTimeCompare(digest[:], entry.digest[:]) == 1 {
			return entry.user, nil
		}
		return nil, &authFailure{status: http.StatusUnauthorized, message: "authentication failed"}
	}
	if scheme, token, ok := strings.Cut(header, " "); ok && strings.EqualFold(scheme, "Bearer") {
		if isJWTString(token) {
			return a.checkJWT(token)
		}
		a.mu.Lock()
		user := a.tokens[a.tokenDigests[sha256.Sum256([]byte(token))]]
		valid := user != nil && time.Now().Before(user.expires)
		a.mu.Unlock()
		if valid {
			return user, nil
		}
		return nil, &authFailure{status: http.StatusUnauthorized, message: "authentication failed"}
	}
	// A recent successful check is reused: the cache key is a digest of the
	// credentials, never the credentials themselves.
	cacheKey := sha256.Sum256([]byte(header))
	a.mu.Lock()
	cached, hit := a.verified[cacheKey]
	a.mu.Unlock()
	if hit && time.Now().Before(cached.expires) {
		return cached.user, nil
	}
	// Bound expensive password checks. Do not retain credentials or log headers.
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		return nil, &authFailure{status: http.StatusServiceUnavailable, message: "authentication busy"}
	}
	username, password, ok := (&http.Request{Header: http.Header{"Authorization": {header}}}).BasicAuth()
	if !ok || len(password) > 1024 {
		return nil, &authFailure{status: http.StatusUnauthorized, message: "authentication required", challenge: true}
	}
	u, exists := a.users[username]
	if !exists {
		u = a.dummy // Equal-cost rejection for unknown usernames.
	}
	key, err := pbkdf2.Key(sha256.New, password, u.salt, passwordIterations, 32)
	if err != nil || subtle.ConstantTimeCompare(key, u.key) != 1 || !exists {
		return nil, &authFailure{status: http.StatusUnauthorized, message: "authentication failed", challenge: true}
	}
	a.mu.Lock()
	if len(a.verified) >= basicCacheSize {
		clear(a.verified) // bounded; refilled by the next checks
	}
	a.verified[cacheKey] = verifiedBasic{user: u, expires: time.Now().Add(basicCacheTTL)}
	a.mu.Unlock()
	return u, nil
}

// authenticate is check for WebSocket upgrades: failures are plain-text HTTP
// errors before the upgrade.
func authenticate(w http.ResponseWriter, user *User, failure *authFailure) (*User, bool) {
	if failure == nil {
		return user, true
	}
	if failure.challenge {
		w.Header().Set("WWW-Authenticate", `Basic realm="meshcall", charset="UTF-8"`)
	}
	http.Error(w, failure.message, failure.status)
	return nil, false
}

// admits: a new connection or HTTP request may use this identity. An
// expired token or revoked JWT admits nothing new.
func (a *Auth) admits(user *User) bool {
	if a == nil || user == nil {
		return true
	}
	if user.kind == identityJWT {
		now := time.Now()
		if !now.Before(user.expires) {
			return false
		}
		a.mu.Lock()
		revoked := a.isJWTRevokedLocked(user.jwtIssuer, user.principal, user.jwtIssuedAt, now)
		a.mu.Unlock()
		return !revoked
	}
	if user.tokenID == "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tokens[user.tokenID] == user && time.Now().Before(user.expires)
}

// admitConnection atomically verifies that user is an unexpired live token and
// increments its connection count under one lock acquisition so expiration
// pruning cannot race between admission and counting.
func (a *Auth) admitConnection(user *User) bool {
	if a == nil || user == nil || user.tokenID == "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tokens[user.tokenID] != user || !time.Now().Before(user.expires) {
		return false
	}
	user.connections++
	return true
}

// live: a connection already admitted may go on. Only revocation ends it;
// expiry does not (docs/protocol.md → Temporary tokens).
func (a *Auth) live(user *User) bool {
	if a == nil || user == nil {
		return true
	}
	if user.kind == identityJWT {
		a.mu.Lock()
		revoked := a.isJWTRevokedLocked(user.jwtIssuer, user.principal, user.jwtIssuedAt, time.Now())
		a.mu.Unlock()
		return !revoked
	}
	if user.tokenID == "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tokens[user.tokenID] == user
}

// countConnection adjusts a token's live connections by delta.
func (a *Auth) countConnection(user *User, delta int) {
	if a == nil || user == nil || user.tokenID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	user.connections += delta
	if user.connections < 0 {
		user.connections = 0
	}
	if a.tokens[user.tokenID] != user {
		return
	}
	if user.connections == 0 {
		if user.expiredGC {
			a.forgetLocked(user.tokenID, user)
			return
		}
		now := time.Now()
		if !now.Before(user.expires) {
			if a.clusterManaged {
				a.reindexTokenLocked(user, now)
			} else {
				a.forgetLocked(user.tokenID, user)
			}
		}
		return
	}
	if user.expiredIdle {
		a.clearExpiredIdleLocked(user)
	}
}

func (u *User) allowsRole(role string) bool {
	return u == nil || slices.Contains(u.Roles, role)
}

func (u *User) allowsRegistration(name string) bool {
	return u == nil || slices.Contains(u.Register, "*") || slices.Contains(u.Register, name)
}

// allowsInstance reports whether u may register service under instanceID.
func (u *User) allowsInstance(service, instanceID string) bool {
	if u == nil {
		return true
	}
	if ids, ok := u.registerInstances[service]; ok {
		return slices.Contains(ids, instanceID)
	}
	return u.InstanceIDs == nil || slices.Contains(u.InstanceIDs, instanceID)
}

func (u *User) allowsCall(service, method string) bool {
	return u == nil || slices.Contains(u.Call, "*") || slices.Contains(u.Call, service+"/*") || slices.Contains(u.Call, service+"/"+method)
}
