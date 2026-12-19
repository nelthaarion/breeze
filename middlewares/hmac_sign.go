package middleware

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"hash/maphash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// hmac_sign.go — HMAC request signing for webhooks and service-to-service calls.
//
// # What a signature covers
//
// The signature is HMAC-SHA256, under a secret shared between caller and server, of
//
//	BREEZE-HMAC-SHA256-V1 \n key id \n timestamp \n nonce \n METHOD \n path \n
//	canonical query \n base64url(SHA-256(body))
//
// carried in five headers: X-Signature-Key, X-Signature-Timestamp (Unix seconds),
// X-Signature-Nonce (16-64 base64url characters), X-Content-SHA256 and X-Signature
// ("v1=" + base64url MAC). The path is the raw request path as sent; the canonical
// query is the parsed query re-encoded with sorted keys, so parameter order and
// equivalent escapings do not matter. Every byte of the body is covered through its
// hash, and the method, target, time and nonce are covered directly.
//
// # Replay
//
// A request is accepted only within Window of its timestamp, and a nonce is accepted
// once per key within that time. The nonce is recorded only after the signature has
// verified, so unsigned traffic cannot fill the replay cache; and when the cache is
// full of live nonces new requests are refused (503) rather than older nonces
// forgotten, because forgetting one would reopen it to replay.

// Header names (lowercase as Breeze stores request headers).
const (
	SignatureKeyHeader       = "X-Signature-Key"
	SignatureTimestampHeader = "X-Signature-Timestamp"
	SignatureNonceHeader     = "X-Signature-Nonce"
	SignatureBodyHashHeader  = "X-Content-SHA256"
	SignatureHeader          = "X-Signature"
	signatureVersionPrefix   = "v1="
	signatureScheme          = "BREEZE-HMAC-SHA256-V1"
)

// Errors passed to HMACSignatureOptions.OnUnauthorized.
var (
	ErrSignatureMissing    = errors.New("hmac: request is not signed")
	ErrSignatureMalformed  = errors.New("hmac: malformed signature headers")
	ErrSignatureStale      = errors.New("hmac: timestamp outside the accepted window")
	ErrSignatureUnknownKey = errors.New("hmac: unknown signing key")
	ErrSignatureBodyHash   = errors.New("hmac: body does not match its hash")
	ErrSignatureInvalid    = errors.New("hmac: signature does not verify")
	ErrSignatureReplay     = errors.New("hmac: nonce already used")
	ErrSignatureCacheFull  = errors.New("hmac: replay cache full")
	ErrSigningKeyNotFound  = errors.New("hmac: no such signing key")
)

// SigningKeyStore returns the secrets currently valid for a key id: during a rotation
// both the new and the old secret, so callers can switch over without a flag day. It
// returns ErrSigningKeyNotFound for an unknown id. It must be fast and non-blocking.
type SigningKeyStore interface {
	SigningSecrets(keyID string) ([][]byte, error)
}

// HMACSignatureOptions configures HMACSignatureMiddleware.
type HMACSignatureOptions struct {
	// Keys returns the secrets for a key id. Required.
	Keys SigningKeyStore

	// Window is how far a timestamp may be from the server's clock, either way.
	// Default 5 minutes.
	Window time.Duration

	// MaxNonces bounds the replay cache. Default 100000.
	MaxNonces int

	// OnUnauthorized answers a rejected request. Default: 401 (503 when the replay
	// cache is full).
	OnUnauthorized func(ctx *breeze.Context, err error)

	// ContextKey, when set, also stores the principal with ctx.Set.
	ContextKey string

	// Events receives events.AuthenticationFailed for each rejection.
	Events *events.Bus

	// Now is the clock; tests replace it.
	Now func() time.Time
}

var hmacSigInstalled atomic.Bool

type hmacVerifier struct {
	keys   SigningKeyStore
	window int64 // seconds
	now    func() time.Time
	nonces *nonceCache
}

// HMACSignatureMiddleware authenticates signed requests. It panics on options that
// cannot work, at startup.
func HMACSignatureMiddleware(opts HMACSignatureOptions) breeze.HandlerFunc {
	if opts.Keys == nil {
		panic("breeze/middleware: HMACSignatureMiddleware: Keys is required")
	}
	if opts.Window <= 0 {
		opts.Window = 5 * time.Minute
	}
	if opts.MaxNonces <= 0 {
		opts.MaxNonces = 100000
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	v := &hmacVerifier{
		keys:   opts.Keys,
		window: int64((opts.Window + time.Second - 1) / time.Second),
		now:    opts.Now,
		nonces: newNonceCache(opts.MaxNonces),
	}
	onUnauth := opts.OnUnauthorized
	if onUnauth == nil {
		onUnauth = defaultSignatureUnauthorized
	}
	ctxKey, bus := opts.ContextKey, opts.Events
	hmacSigInstalled.Store(true)
	hmacNonceHandle.Store(v.nonces)

	return func(ctx *breeze.Context) error {
		p, err := v.verify(ctx)
		if err != nil {
			onUnauth(ctx, err)
			hmacSigCounter.Miss()
			if bus != nil && events.HasAudienceBus[events.AuthenticationFailed](bus) {
				publishAuthFailureMethod(bus, ctx, "hmac", signatureFailureReason(err))
			}
			return nil
		}
		ctx.SetPrincipal(p)
		if ctxKey != "" {
			ctx.Set(ctxKey, p)
		}
		hmacSigCounter.Hit()
		return ctx.Next()
	}
}

func (v *hmacVerifier) verify(ctx *breeze.Context) (*Principal, error) {
	if ctx.Req == nil {
		return nil, ErrSignatureMissing
	}
	h := ctx.Req.Header
	keyID := h["x-signature-key"]
	tsRaw := h["x-signature-timestamp"]
	nonce := h["x-signature-nonce"]
	bodyHash := h["x-content-sha256"]
	sig := h["x-signature"]
	if keyID == "" && sig == "" {
		return nil, ErrSignatureMissing
	}
	if !validKeyID(keyID) || len(nonce) < 16 || len(nonce) > 64 || !allBase64URL(nonce) ||
		len(bodyHash) != 43 || !strings.HasPrefix(sig, signatureVersionPrefix) || len(sig) != len(signatureVersionPrefix)+43 {
		return nil, ErrSignatureMalformed
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil || ts <= 0 || len(tsRaw) > 12 {
		return nil, ErrSignatureMalformed
	}
	now := v.now().Unix()
	if ts < now-v.window || ts > now+v.window {
		return nil, ErrSignatureStale
	}

	var gotHash, gotMAC [32]byte
	if n, err := b64Strict.Decode(gotHash[:], stringBytes(bodyHash)); err != nil || n != 32 {
		return nil, ErrSignatureMalformed
	}
	if n, err := b64Strict.Decode(gotMAC[:], stringBytes(sig[len(signatureVersionPrefix):])); err != nil || n != 32 {
		return nil, ErrSignatureMalformed
	}
	secrets, err := v.keys.SigningSecrets(keyID)
	if err != nil || len(secrets) == 0 {
		return nil, ErrSignatureUnknownKey
	}
	bodySum := sha256.Sum256(ctx.Req.Body)
	if subtle.ConstantTimeCompare(bodySum[:], gotHash[:]) != 1 {
		return nil, ErrSignatureBodyHash
	}
	var query string
	if len(ctx.Req.Query) > 0 {
		query = ctx.Req.Query.Encode()
	}
	matched := false
	for _, secret := range secrets {
		want := signatureMAC(secret, keyID, tsRaw, nonce, string(ctx.Req.Method), ctx.Req.Path, query, bodyHash)
		if hmac.Equal(want[:], gotMAC[:]) {
			matched = true
		}
	}
	if !matched {
		return nil, ErrSignatureInvalid
	}
	switch v.nonces.add(keyID, nonce, now, ts+v.window+1) {
	case nonceReplay:
		return nil, ErrSignatureReplay
	case nonceFull:
		return nil, ErrSignatureCacheFull
	}
	return &Principal{Method: AuthMethodHMAC, Subject: strings.Clone(keyID), KeyID: strings.Clone(keyID)}, nil
}

// signatureMAC computes the v1 MAC.
func signatureMAC(secret []byte, keyID, ts, nonce, method, path, query, bodyHash string) [32]byte {
	m := hmac.New(sha256.New, secret)
	for _, part := range [...]string{signatureScheme, keyID, ts, nonce, method, path, query} {
		_, _ = io.WriteString(m, part)
		_, _ = m.Write([]byte{'\n'})
	}
	_, _ = io.WriteString(m, bodyHash)
	var out [32]byte
	m.Sum(out[:0])
	return out
}

func allBase64URL(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isBase64URL(s[i]) {
			return false
		}
	}
	return true
}

func defaultSignatureUnauthorized(ctx *breeze.Context, err error) {
	if errors.Is(err, ErrSignatureCacheFull) {
		ctx.Status(503)
		ctx.SetHeader("Retry-After", "1")
		_ = ctx.WriteString("Service Unavailable")
		return
	}
	ctx.Status(401)
	_ = ctx.WriteString("Unauthorized")
}

func signatureFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrSignatureMissing):
		return "request not signed"
	case errors.Is(err, ErrSignatureStale):
		return "signature timestamp outside window"
	case errors.Is(err, ErrSignatureReplay):
		return "replayed request"
	case errors.Is(err, ErrSignatureUnknownKey):
		return "unknown signing key"
	case errors.Is(err, ErrSignatureBodyHash):
		return "body hash mismatch"
	case errors.Is(err, ErrSignatureCacheFull):
		return "replay cache full"
	}
	return "invalid signature"
}

// SignedRequestHeaders are the headers a signed request carries.
type SignedRequestHeaders struct {
	KeyID, Timestamp, Nonce, ContentSHA256, Signature string
}

// Apply sets the headers through set (http.Header.Set, a breeze client request's
// SetHeader, ...).
func (h SignedRequestHeaders) Apply(set func(name, value string)) {
	set(SignatureKeyHeader, h.KeyID)
	set(SignatureTimestampHeader, h.Timestamp)
	set(SignatureNonceHeader, h.Nonce)
	set(SignatureBodyHashHeader, h.ContentSHA256)
	set(SignatureHeader, h.Signature)
}

// SignRequest signs a request. target is the request target as it will be sent: the
// raw (escaped) path, optionally followed by "?" and the raw query.
func SignRequest(method, target string, body []byte, keyID string, secret []byte, now time.Time) (SignedRequestHeaders, error) {
	if !validKeyID(keyID) {
		return SignedRequestHeaders{}, errors.New("hmac: key id must be 1-64 characters of [A-Za-z0-9_-]")
	}
	if len(secret) < 32 {
		return SignedRequestHeaders{}, errors.New("hmac: secret must be at least 32 bytes")
	}
	path, rawQuery, _ := strings.Cut(target, "?")
	if path == "" {
		path = "/"
	}
	var query string
	if rawQuery != "" {
		vals, _ := url.ParseQuery(rawQuery)
		query = vals.Encode()
	}
	var nb [24]byte
	if _, err := rand.Read(nb[:]); err != nil {
		return SignedRequestHeaders{}, err
	}
	nonce := base64.RawURLEncoding.EncodeToString(nb[:])
	sum := sha256.Sum256(body)
	bodyHash := base64.RawURLEncoding.EncodeToString(sum[:])
	ts := strconv.FormatInt(now.Unix(), 10)
	mac := signatureMAC(secret, keyID, ts, nonce, strings.ToUpper(method), path, query, bodyHash)
	return SignedRequestHeaders{
		KeyID:         keyID,
		Timestamp:     ts,
		Nonce:         nonce,
		ContentSHA256: bodyHash,
		Signature:     signatureVersionPrefix + base64.RawURLEncoding.EncodeToString(mac[:]),
	}, nil
}

// SignHTTPRequest signs a net/http request in place. The body is read and replaced
// with an equivalent reader.
func SignHTTPRequest(r *http.Request, keyID string, secret []byte) error {
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		b, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return err
		}
		body = b
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
		r.ContentLength = int64(len(b))
	}
	target := r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	h, err := SignRequest(r.Method, target, body, keyID, secret, time.Now())
	if err != nil {
		return err
	}
	h.Apply(r.Header.Set)
	return nil
}

// MemorySigningKeyStore is an in-memory SigningKeyStore. Set replaces a key's secrets
// for the next request, which is how secrets rotate: Set(id, newSecret, oldSecret),
// then later Set(id, newSecret).
type MemorySigningKeyStore struct {
	mu   sync.RWMutex
	keys map[string][][]byte
}

// NewMemorySigningKeyStore returns an empty store.
func NewMemorySigningKeyStore() *MemorySigningKeyStore {
	return &MemorySigningKeyStore{keys: make(map[string][][]byte)}
}

// Set installs the secrets for keyID (each at least 32 bytes), newest first.
func (s *MemorySigningKeyStore) Set(keyID string, secrets ...[]byte) error {
	if !validKeyID(keyID) || len(secrets) == 0 {
		return errors.New("hmac: invalid key id or no secrets")
	}
	cp := make([][]byte, len(secrets))
	for i, sec := range secrets {
		if len(sec) < 32 {
			return errors.New("hmac: secrets must be at least 32 bytes")
		}
		cp[i] = append([]byte(nil), sec...)
	}
	s.mu.Lock()
	s.keys[keyID] = cp
	s.mu.Unlock()
	return nil
}

// Delete revokes keyID.
func (s *MemorySigningKeyStore) Delete(keyID string) {
	s.mu.Lock()
	delete(s.keys, keyID)
	s.mu.Unlock()
}

// SigningSecrets implements SigningKeyStore.
func (s *MemorySigningKeyStore) SigningSecrets(keyID string) ([][]byte, error) {
	s.mu.RLock()
	v := s.keys[keyID]
	s.mu.RUnlock()
	if v == nil {
		return nil, ErrSigningKeyNotFound
	}
	return v, nil
}

// nonceCache remembers (key, nonce) pairs until their timestamp leaves the window.
//
// Each shard is capped, and expired entries are swept from the shard being written
// and, round-robin, from one other shard per insert (with TryLock, so the sweep never
// waits on a busy shard). Every shard is therefore swept within a few dozen inserts of
// its entries expiring, whichever shards the traffic happens to hash to.
type nonceCache struct {
	seed1, seed2 maphash.Seed
	perShard     int
	cursor       atomic.Uint32
	shards       [32]struct {
		mu        sync.Mutex
		m         map[[2]uint64]int64 // -> expiry, unix seconds
		lastSweep int64
		_         [32]byte
	}
}

type nonceResult uint8

const (
	nonceFresh nonceResult = iota
	nonceReplay
	nonceFull
)

func newNonceCache(max int) *nonceCache {
	c := &nonceCache{seed1: maphash.MakeSeed(), seed2: maphash.MakeSeed()}
	c.perShard = (max + len(c.shards) - 1) / len(c.shards)
	for i := range c.shards {
		c.shards[i].m = make(map[[2]uint64]int64)
	}
	return c
}

func (c *nonceCache) key(keyID, nonce string) [2]uint64 {
	var h1, h2 maphash.Hash
	h1.SetSeed(c.seed1)
	h2.SetSeed(c.seed2)
	for _, h := range [...]*maphash.Hash{&h1, &h2} {
		_, _ = h.WriteString(keyID)
		_ = h.WriteByte(0)
		_, _ = h.WriteString(nonce)
	}
	return [2]uint64{h1.Sum64(), h2.Sum64()}
}

// add records the nonce unless it is already live.
func (c *nonceCache) add(keyID, nonce string, now, expires int64) nonceResult {
	k := c.key(keyID, nonce)
	idx := int(k[0] % uint64(len(c.shards)))
	res := c.addShard(idx, k, now, expires)
	// Sweep one other shard, round-robin, if nobody holds it.
	if other := int(c.cursor.Add(1) % uint32(len(c.shards))); other != idx {
		sh := &c.shards[other]
		if sh.mu.TryLock() {
			if now-sh.lastSweep >= 1 {
				sweepNonces(sh.m, now)
				sh.lastSweep = now
			}
			sh.mu.Unlock()
		}
	}
	return res
}

func (c *nonceCache) addShard(idx int, k [2]uint64, now, expires int64) nonceResult {
	sh := &c.shards[idx]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if exp, ok := sh.m[k]; ok && exp > now {
		return nonceReplay
	}
	if len(sh.m) >= c.perShard || now-sh.lastSweep >= 1 {
		sh.lastSweep = now
		sweepNonces(sh.m, now)
		if len(sh.m) >= c.perShard {
			return nonceFull
		}
	}
	sh.m[k] = expires
	return nonceFresh
}

func sweepNonces(m map[[2]uint64]int64, now int64) {
	for key, exp := range m {
		if exp <= now {
			delete(m, key)
		}
	}
}

func (c *nonceCache) len() int {
	n := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		n += len(sh.m)
		sh.mu.Unlock()
	}
	return n
}
