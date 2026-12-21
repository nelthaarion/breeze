package middleware

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"hash"
	"hash/maphash"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// apikey.go — API-key authentication.
//
// # Key format
//
// A key is "<id>.<secret>". The id is public: it names the key, is what a KeyStore
// looks up, appears in logs and is stored as Principal.KeyID. The secret is 32 random
// bytes, base64url-encoded, and is never stored — only its hash is.
//
// # Hashing
//
// The stored hash is HMAC-SHA256(pepper, secret), or SHA-256(secret) without a pepper.
// A fast hash is the right one here, unlike for passwords: the secret has 256 bits of
// entropy, so there is nothing for a slow hash to protect against, and a slow hash on
// the request path would be a denial-of-service lever. The pepper is a server-side key
// kept out of the key store, so a leaked store alone cannot be used to test guesses.
//
// # Timing
//
// The hash comparison is constant-time, and a request naming an id the store does not
// have still computes a hash and compares it against a dummy, so "unknown id" and
// "wrong secret" do the same work. (What the KeyStore itself does is its own business:
// an in-memory store answers both in the same time; a database may not.)
//
// # The store must be fast
//
// LookupAPIKey runs on the request path, which for a non-blocking route is a gnet event
// loop. Use MemoryAPIKeyStore (or another in-memory store), or put the routes behind
// Router.HandleBlocking when the store does I/O. NegativeCacheTTL and PositiveCacheTTL
// keep repeated lookups off the store.

// Errors passed to APIKeyOptions.OnUnauthorized.
var (
	ErrAPIKeyMissing   = errors.New("apikey: no API key presented")
	ErrAPIKeyMalformed = errors.New("apikey: malformed API key")
	ErrAPIKeyInvalid   = errors.New("apikey: invalid API key")
	ErrAPIKeyExpired   = errors.New("apikey: API key expired")
	ErrAPIKeyDisabled  = errors.New("apikey: API key disabled")
	ErrAPIKeyScope     = errors.New("apikey: API key lacks a required scope")
	ErrAPIKeyThrottled = errors.New("apikey: too many failed attempts")
	ErrAPIKeyNotFound  = errors.New("apikey: no such key")
	ErrAPIKeyStoreFull = errors.New("apikey: store is at capacity")
)

// APIKeyRecord is what a KeyStore holds for one key.
type APIKeyRecord struct {
	ID        string    // the public id, the part before the dot
	Hash      [32]byte  // HashAPIKeySecret(pepper, secret)
	Subject   string    // the owner: a user or service id
	Tenant    string    // optional tenant
	Scopes    []string  // granted scopes
	ExpiresAt time.Time // zero: never
	Disabled  bool
}

// APIKeyStore finds a key by its public id. It returns ErrAPIKeyNotFound for an id it
// does not know. It must be safe for concurrent use; see the file comment on speed.
// The record must not be modified after it is returned.
type APIKeyStore interface {
	LookupAPIKey(id string) (*APIKeyRecord, error)
}

// APIKeyOptions configures APIKeyMiddleware.
type APIKeyOptions struct {
	// Store finds keys. Required.
	Store APIKeyStore

	// Pepper is the server-side HMAC key mixed into every hash; at least 32 bytes when
	// set. Hashes must have been computed with the same pepper (HashAPIKeySecret).
	Pepper []byte

	// Header is the request header carrying the key. Default "X-API-Key". The
	// Authorization header is also read with the scheme "ApiKey" unless
	// DisableAuthorizationHeader is set.
	Header                     string
	DisableAuthorizationHeader bool

	// RequiredScopes must all be granted to the key; otherwise 403.
	RequiredScopes []string

	// NegativeCacheTTL is how long an unknown id is remembered, so a flood of made-up
	// ids does not reach the store. Default 30s; negative disables.
	NegativeCacheTTL time.Duration

	// PositiveCacheTTL is how long a found record is reused without asking the store.
	// Default 0 (always ask): revoking a key in the store then takes effect at once.
	PositiveCacheTTL time.Duration

	// CacheSize bounds each of the two caches. Default 10000.
	CacheSize int

	// Throttle limits failed attempts per client. Default: NewFailureThrottle with its
	// defaults (20 failures a minute per client IP, then a minute's block). Set
	// DisableThrottle to run without one.
	Throttle        AuthThrottle
	DisableThrottle bool

	// OnUnauthorized answers a rejected request. Default: 401 (403 for scope and
	// disabled keys, 429 with Retry-After when throttled).
	OnUnauthorized func(ctx *breeze.Context, err error)

	// ContextKey, when set, also stores the principal with ctx.Set.
	ContextKey string

	// Events receives events.AuthenticationFailed for each rejection.
	Events *events.Bus

	// Now is the clock; tests replace it.
	Now func() time.Time
}

const (
	apiKeyMaxLen       = 256
	apiKeyIDMaxLen     = 64
	apiKeySecretMinLen = 22 // 128 bits of base64url; GenerateAPIKey makes 43
)

var apiKeyInstalled atomic.Bool

// HashAPIKeySecret returns the hash an APIKeyRecord stores for secret.
func HashAPIKeySecret(pepper []byte, secret string) [32]byte {
	var out [32]byte
	if len(pepper) == 0 {
		return sha256.Sum256(stringBytes(secret))
	}
	m := hmac.New(sha256.New, pepper)
	m.Write(stringBytes(secret))
	m.Sum(out[:0])
	return out
}

// GenerateAPIKey creates a new key under prefix (letters, digits, '_' or '-', e.g.
// "live"): it returns the full key to hand to the client once, and the record to
// store. Only the hash of the secret is in the record.
func GenerateAPIKey(prefix string, pepper []byte) (key string, rec *APIKeyRecord, err error) {
	if !validKeyID(prefix) || len(prefix) > apiKeyIDMaxLen-17 {
		return "", nil, errors.New("apikey: prefix must be 1-47 characters of [A-Za-z0-9_-]")
	}
	var idRand [12]byte
	var secret [32]byte
	if _, err := rand.Read(idRand[:]); err != nil {
		return "", nil, err
	}
	if _, err := rand.Read(secret[:]); err != nil {
		return "", nil, err
	}
	id := prefix + "_" + base64.RawURLEncoding.EncodeToString(idRand[:])
	sec := base64.RawURLEncoding.EncodeToString(secret[:])
	return id + "." + sec, &APIKeyRecord{ID: id, Hash: HashAPIKeySecret(pepper, sec)}, nil
}

func validKeyID(s string) bool {
	if s == "" || len(s) > apiKeyIDMaxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validKeySecret(s string) bool {
	if len(s) < apiKeySecretMinLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isBase64URL(s[i]) {
			return false
		}
	}
	return true
}

// splitAPIKey splits "<id>.<secret>" and validates both halves' alphabets and sizes.
func splitAPIKey(key string) (id, secret string, ok bool) {
	if len(key) == 0 || len(key) > apiKeyMaxLen {
		return "", "", false
	}
	dot := strings.IndexByte(key, '.')
	if dot <= 0 {
		return "", "", false
	}
	id, secret = key[:dot], key[dot+1:]
	return id, secret, validKeyID(id) && validKeySecret(secret)
}

// apiKeyAuth is the compiled middleware.
type apiKeyAuth struct {
	store    APIKeyStore
	header   string
	authHdr  bool
	scopes   []string
	throttle AuthThrottle
	now      func() time.Time
	neg      *ttlCache[struct{}]
	pos      *ttlCache[*APIKeyRecord]
	negTTL   time.Duration
	posTTL   time.Duration
	hasher   sync.Pool // hash.Hash per goroutine: HMAC setup is most of its cost
	pepper   []byte
	dummy    [32]byte
}

func (a *apiKeyAuth) hash(secret string) [32]byte {
	var out [32]byte
	if len(a.pepper) == 0 {
		return sha256.Sum256(stringBytes(secret))
	}
	h := a.hasher.Get().(hash.Hash)
	h.Reset()
	h.Write(stringBytes(secret))
	h.Sum(out[:0])
	a.hasher.Put(h)
	return out
}

// APIKeyMiddleware authenticates requests with API keys. It panics on options that
// cannot work, at startup.
func APIKeyMiddleware(opts APIKeyOptions) breeze.HandlerFunc {
	a, err := newAPIKeyAuth(&opts)
	if err != nil {
		panic("breeze/middleware: APIKeyMiddleware: " + err.Error())
	}
	onUnauth := opts.OnUnauthorized
	if onUnauth == nil {
		onUnauth = defaultAPIKeyUnauthorized
	}
	ctxKey, bus := opts.ContextKey, opts.Events
	apiKeyInstalled.Store(true)

	reject := func(ctx *breeze.Context, err error) {
		onUnauth(ctx, err)
		apiKeyCounter.Miss()
		if bus != nil && events.HasAudienceBus[events.AuthenticationFailed](bus) {
			publishAuthFailureMethod(bus, ctx, "apikey", apiKeyFailureReason(err))
		}
	}

	return func(ctx *breeze.Context) error {
		if a.throttle != nil {
			if ok, retry := a.throttle.Allow(ctx); !ok {
				setRetryAfter(ctx, retry)
				reject(ctx, ErrAPIKeyThrottled)
				return nil
			}
		}
		p, err := a.authenticate(ctx)
		if err != nil {
			if a.throttle != nil && !errors.Is(err, ErrAPIKeyMissing) && !errors.Is(err, ErrAPIKeyScope) {
				a.throttle.Failure(ctx)
			}
			reject(ctx, err)
			return nil
		}
		if a.throttle != nil {
			a.throttle.Success(ctx)
		}
		ctx.SetPrincipal(p)
		if ctxKey != "" {
			ctx.Set(ctxKey, p)
		}
		apiKeyCounter.Hit()
		return ctx.Next()
	}
}

func newAPIKeyAuth(opts *APIKeyOptions) (*apiKeyAuth, error) {
	if opts.Store == nil {
		return nil, errors.New("APIKeyOptions.Store is required")
	}
	if len(opts.Pepper) > 0 && len(opts.Pepper) < 32 {
		return nil, errors.New("APIKeyOptions.Pepper must be at least 32 bytes when set")
	}
	a := &apiKeyAuth{
		store:   opts.Store,
		header:  strings.ToLower(opts.Header),
		authHdr: !opts.DisableAuthorizationHeader,
		scopes:  append([]string(nil), opts.RequiredScopes...),
		now:     opts.Now,
		negTTL:  opts.NegativeCacheTTL,
		posTTL:  opts.PositiveCacheTTL,
		pepper:  append([]byte(nil), opts.Pepper...),
	}
	if a.header == "" {
		a.header = "x-api-key"
	}
	if a.now == nil {
		a.now = time.Now
	}
	if a.negTTL == 0 {
		a.negTTL = 30 * time.Second
	}
	size := opts.CacheSize
	if size <= 0 {
		size = 10000
	}
	if a.negTTL > 0 {
		a.neg = newTTLCache[struct{}](size)
	}
	if a.posTTL > 0 {
		a.pos = newTTLCache[*APIKeyRecord](size)
	}
	if !opts.DisableThrottle {
		a.throttle = opts.Throttle
		if a.throttle == nil {
			a.throttle = NewFailureThrottle(FailureThrottleConfig{})
		}
	}
	pepper := a.pepper
	a.hasher.New = func() any { return hmac.New(sha256.New, pepper) }
	if _, err := rand.Read(a.dummy[:]); err != nil {
		return nil, err
	}
	return a, nil
}

// lookupKey reads the key from the configured header, then from
// "Authorization: ApiKey <key>".
func (a *apiKeyAuth) lookupKey(ctx *breeze.Context) string {
	if ctx.Req == nil {
		return ""
	}
	if v := ctx.Req.Header[a.header]; v != "" {
		return strings.TrimSpace(v)
	}
	if a.authHdr {
		const scheme = "ApiKey "
		if v := ctx.Req.Header["authorization"]; len(v) > len(scheme) && strings.EqualFold(v[:len(scheme)], scheme) {
			return strings.TrimSpace(v[len(scheme):])
		}
	}
	return ""
}

func (a *apiKeyAuth) authenticate(ctx *breeze.Context) (*Principal, error) {
	raw := a.lookupKey(ctx)
	if raw == "" {
		return nil, ErrAPIKeyMissing
	}
	id, secret, ok := splitAPIKey(raw)
	if !ok {
		return nil, ErrAPIKeyMalformed
	}
	now := a.now()
	rec, err := a.find(id, now)
	got := a.hash(secret)
	want := &a.dummy
	if err == nil {
		want = &rec.Hash
	}
	// Constant-time, and done whether or not the id exists: see the file comment.
	match := subtle.ConstantTimeCompare(got[:], want[:]) == 1
	if err != nil {
		if errors.Is(err, ErrAPIKeyNotFound) {
			return nil, ErrAPIKeyInvalid
		}
		return nil, err
	}
	if !match {
		return nil, ErrAPIKeyInvalid
	}
	// Status is checked only after the secret matched, so it is told only to the key's
	// holder.
	if rec.Disabled {
		return nil, ErrAPIKeyDisabled
	}
	if !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		return nil, ErrAPIKeyExpired
	}
	p := &Principal{
		Method:    AuthMethodAPIKey,
		Subject:   rec.Subject,
		KeyID:     rec.ID,
		Tenant:    rec.Tenant,
		ExpiresAt: rec.ExpiresAt,
		scopes:    rec.Scopes,
	}
	if p.scopes == nil {
		p.scopes = []string{}
	}
	if len(a.scopes) > 0 && !p.HasAllScopes(a.scopes) {
		return nil, ErrAPIKeyScope
	}
	return p, nil
}

// find asks the caches, then the store.
func (a *apiKeyAuth) find(id string, now time.Time) (*APIKeyRecord, error) {
	if a.neg != nil {
		if _, ok := a.neg.get(id, now); ok {
			return nil, ErrAPIKeyNotFound
		}
	}
	if a.pos != nil {
		if rec, ok := a.pos.get(id, now); ok {
			return rec, nil
		}
	}
	rec, err := a.store.LookupAPIKey(id)
	if err != nil || rec == nil {
		if err == nil || errors.Is(err, ErrAPIKeyNotFound) {
			if a.neg != nil {
				a.neg.put(id, struct{}{}, now.Add(a.negTTL))
			}
			return nil, ErrAPIKeyNotFound
		}
		return nil, err
	}
	if a.pos != nil {
		a.pos.put(id, rec, now.Add(a.posTTL))
	}
	return rec, nil
}

func setRetryAfter(ctx *breeze.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	secs := int64((d + time.Second - 1) / time.Second)
	ctx.SetHeader("Retry-After", strconv.FormatInt(secs, 10))
}

func defaultAPIKeyUnauthorized(ctx *breeze.Context, err error) {
	switch {
	case errors.Is(err, ErrAPIKeyThrottled):
		ctx.Status(429)
		_ = ctx.WriteString("Too Many Requests")
	case errors.Is(err, ErrAPIKeyScope), errors.Is(err, ErrAPIKeyDisabled):
		ctx.Status(403)
		_ = ctx.WriteString("Forbidden")
	default:
		ctx.Status(401)
		ctx.SetHeader("WWW-Authenticate", `ApiKey realm="api"`)
		_ = ctx.WriteString("Unauthorized")
	}
}

func apiKeyFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrAPIKeyMissing):
		return "no API key presented"
	case errors.Is(err, ErrAPIKeyMalformed):
		return "malformed API key"
	case errors.Is(err, ErrAPIKeyExpired):
		return "API key expired"
	case errors.Is(err, ErrAPIKeyDisabled):
		return "API key disabled"
	case errors.Is(err, ErrAPIKeyScope):
		return "insufficient scope"
	case errors.Is(err, ErrAPIKeyThrottled):
		return "throttled after failed attempts"
	}
	return "invalid API key"
}

// MemoryAPIKeyStore is an in-memory APIKeyStore. Put, Delete and Replace take effect
// for the next request — rotation and revocation without a restart. Lookups take a
// shard read lock and never block on I/O.
type MemoryAPIKeyStore struct {
	seed   maphash.Seed
	max    int
	count  atomic.Int64
	shards [32]struct {
		mu sync.RWMutex
		m  map[string]*APIKeyRecord
		_  [40]byte
	}
}

// NewMemoryAPIKeyStore returns an empty store holding at most maxKeys keys (0: no cap).
func NewMemoryAPIKeyStore(maxKeys int) *MemoryAPIKeyStore {
	s := &MemoryAPIKeyStore{seed: maphash.MakeSeed(), max: maxKeys}
	for i := range s.shards {
		s.shards[i].m = make(map[string]*APIKeyRecord)
	}
	return s
}

func (s *MemoryAPIKeyStore) shard(id string) int {
	return int(maphash.String(s.seed, id) % uint64(len(s.shards)))
}

// LookupAPIKey implements APIKeyStore.
func (s *MemoryAPIKeyStore) LookupAPIKey(id string) (*APIKeyRecord, error) {
	sh := &s.shards[s.shard(id)]
	sh.mu.RLock()
	rec := sh.m[id]
	sh.mu.RUnlock()
	if rec == nil {
		return nil, ErrAPIKeyNotFound
	}
	return rec, nil
}

// Put stores rec (a copy), replacing any key with the same id.
func (s *MemoryAPIKeyStore) Put(rec APIKeyRecord) error {
	if !validKeyID(rec.ID) {
		return errors.New("apikey: invalid key id")
	}
	rec.Scopes = append([]string(nil), rec.Scopes...)
	cp := rec
	sh := &s.shards[s.shard(rec.ID)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if _, exists := sh.m[rec.ID]; !exists {
		if s.max > 0 && s.count.Load() >= int64(s.max) {
			return ErrAPIKeyStoreFull
		}
		s.count.Add(1)
	}
	sh.m[rec.ID] = &cp
	return nil
}

// Delete revokes the key with id.
func (s *MemoryAPIKeyStore) Delete(id string) {
	sh := &s.shards[s.shard(id)]
	sh.mu.Lock()
	if _, ok := sh.m[id]; ok {
		delete(sh.m, id)
		s.count.Add(-1)
	}
	sh.mu.Unlock()
}

// Len reports the number of keys.
func (s *MemoryAPIKeyStore) Len() int { return int(s.count.Load()) }
