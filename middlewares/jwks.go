package middleware

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// jwks.go — a KeySource that follows an identity provider's JWKS endpoint.
//
// # Never blocking the request path
//
// LookupKey runs inside the middleware, and in Breeze the middleware usually runs on a
// gnet event loop. An HTTP fetch there would stall every connection on the loop for a
// network round trip. So LookupKey only ever reads the key set already in memory; when
// the set is due for a refresh, or a token names a kid the set does not have, it starts
// a refresh on its own goroutine (at most one at a time) and answers with what it has.
// A token signed with a brand-new key is therefore refused until the refresh lands —
// providers publish a key before they sign with it, so in practice this is the cost of
// a refresh racing a rotation, and the refresh is triggered by that very token.
//
// # Failure and staleness
//
// A failed refresh keeps the previous set and retries with exponential backoff and
// jitter. The previous set stays usable for StaleIfError past its freshness (the
// stale-if-error of RFC 5861): an identity provider's outage does not become an
// outage of every service that verifies its tokens, but it cannot keep a revoked key
// alive forever either. Past that, lookups fail closed with ErrKeysUnavailable.

// JWKSOptions configures NewJWKSKeySource.
type JWKSOptions struct {
	// URL of the JWK Set. Must be https unless AllowInsecureHTTP is set.
	URL string

	// AllowInsecureHTTP permits an http:// URL, for tests and loopback setups. Keys
	// fetched in clear can be replaced by anyone on the path.
	AllowInsecureHTTP bool

	// HTTPClient performs the fetch. Default: a client with a 10s timeout, TLS 1.2 as
	// the floor and at most 3 redirects, none of them to a non-https URL.
	HTTPClient *http.Client

	// RefreshInterval is how long a fetched set is fresh when the response has no
	// Cache-Control max-age. Default 15 minutes.
	RefreshInterval time.Duration

	// MinRefreshInterval floors a response's max-age and spaces the refreshes that
	// unknown kids trigger. Default 30 seconds.
	MinRefreshInterval time.Duration

	// MaxRefreshInterval caps a response's max-age. Default 24 hours.
	MaxRefreshInterval time.Duration

	// StaleIfError is how long past its freshness a set stays usable while refreshes
	// fail. Default 24 hours. A negative value keeps the last good set forever.
	StaleIfError time.Duration

	// MaxBackoff caps the delay between failed refresh attempts. Default 5 minutes.
	MaxBackoff time.Duration

	// MaxResponseBytes caps the JWKS document. Default 1 MiB.
	MaxResponseBytes int64

	// MaxKeys caps the keys taken from one document. Default 100.
	MaxKeys int

	// Algorithms are the algorithms keys may be bound to. Default EdDSA, ES256, RS256.
	Algorithms []string

	// FetchTimeout bounds one fetch. Default 10 seconds.
	FetchTimeout time.Duration

	// FailOnInitialError makes NewJWKSKeySource return the error of the first fetch
	// instead of starting empty and retrying in the background.
	FailOnInitialError bool

	// OnRefresh, when set, is told the outcome of every fetch, from the refresh
	// goroutine. Use it for logs and metrics; it must not block for long.
	OnRefresh func(JWKSRefreshResult)

	// Now is the clock; tests replace it. Default time.Now.
	Now func() time.Time
}

// JWKSRefreshResult describes one fetch.
type JWKSRefreshResult struct {
	Keys        int           // keys in the set after the fetch
	Skipped     int           // keys in the document that were not usable
	NotModified bool          // the server answered 304
	FreshFor    time.Duration // how long the set is fresh
	Err         error         // nil on success; the previous set is kept on error
}

// JWKSStats is a snapshot for diagnostics.
type JWKSStats struct {
	URL              string
	Keys             int
	FetchedAt        time.Time
	FreshUntil       time.Time
	UsableUntil      time.Time // zero when StaleIfError is negative
	Refreshes        uint64
	Failures         uint64
	NotModified      uint64
	UnknownKIDs      uint64
	ConsecutiveFails int32
	LastError        string
}

type jwksState struct {
	keys       *keySet
	fetchedAt  time.Time
	freshUntil time.Time
	etag       string
}

// JWKSKeySource is a KeySource backed by a JWKS URL. See the file comment.
type JWKSKeySource struct {
	opts    JWKSOptions
	allowed [algCount]bool
	client  *http.Client
	now     func() time.Time

	state      atomic.Pointer[jwksState]
	refreshing atomic.Bool
	closed     atomic.Bool
	wg         sync.WaitGroup

	nextAttempt atomic.Int64 // unix nanos: earliest scheduled refresh
	lastKIDMiss atomic.Int64 // unix nanos: last refresh an unknown kid started
	consecutive atomic.Int32
	lastErr     atomic.Pointer[string]
	refreshes   atomic.Uint64
	failures    atomic.Uint64
	notModified atomic.Uint64
	unknownKIDs atomic.Uint64
	fetchMu     sync.Mutex // serializes fetches (a forced Refresh and a background one)
}

// NewJWKSKeySource validates opts and fetches the set once, synchronously: call it at
// startup, not on the request path. When that first fetch fails it returns the error
// if FailOnInitialError is set, and otherwise returns a source that is empty — every
// lookup fails with ErrKeysUnavailable — and keeps retrying.
func NewJWKSKeySource(opts JWKSOptions) (*JWKSKeySource, error) {
	u, err := url.Parse(opts.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("jwks: invalid URL %q", opts.URL)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !opts.AllowInsecureHTTP {
			return nil, errors.New("jwks: refusing an http:// URL; keys fetched in clear can be replaced in transit (set AllowInsecureHTTP for tests)")
		}
	default:
		return nil, fmt.Errorf("jwks: unsupported URL scheme %q", u.Scheme)
	}
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = 15 * time.Minute
	}
	if opts.MinRefreshInterval <= 0 {
		opts.MinRefreshInterval = 30 * time.Second
	}
	if opts.MaxRefreshInterval <= 0 {
		opts.MaxRefreshInterval = 24 * time.Hour
	}
	if opts.MaxRefreshInterval < opts.MinRefreshInterval {
		opts.MaxRefreshInterval = opts.MinRefreshInterval
	}
	if opts.StaleIfError == 0 {
		opts.StaleIfError = 24 * time.Hour
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 5 * time.Minute
	}
	if opts.MaxResponseBytes <= 0 {
		opts.MaxResponseBytes = 1 << 20
	}
	if opts.MaxKeys <= 0 {
		opts.MaxKeys = 100
	}
	if opts.FetchTimeout <= 0 {
		opts.FetchTimeout = 10 * time.Second
	}
	s := &JWKSKeySource{opts: opts, client: opts.HTTPClient, now: opts.Now}
	if s.now == nil {
		s.now = time.Now
	}
	algs := opts.Algorithms
	if len(algs) == 0 {
		algs = defaultJWTAlgorithms
	}
	for _, a := range algs {
		id := parseAlgID(a)
		if id == algInvalid {
			return nil, fmt.Errorf("jwks: algorithm %q is not supported", a)
		}
		s.allowed[id] = true
	}
	if s.client == nil {
		s.client = defaultJWKSClient(opts.FetchTimeout, opts.AllowInsecureHTTP)
	}

	ctx, cancel := context.WithTimeout(context.Background(), opts.FetchTimeout)
	defer cancel()
	if err := s.Refresh(ctx); err != nil {
		if opts.FailOnInitialError {
			return nil, err
		}
		// Refresh has scheduled the retry with backoff; lookups trigger it.
	}
	return s, nil
}

func defaultJWKSClient(timeout time.Duration, allowHTTP bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("jwks: too many redirects")
			}
			if req.URL.Scheme != "https" && !allowHTTP {
				return errors.New("jwks: refusing a redirect to a non-https URL")
			}
			return nil
		},
	}
}

// LookupKey implements KeySource. It never blocks; see the file comment.
func (s *JWKSKeySource) LookupKey(kid, alg string) (*VerificationKey, error) {
	now := s.now()
	st := s.state.Load()
	if s.refreshDue(now, st) {
		s.startRefresh()
	}
	if st == nil {
		return nil, ErrKeysUnavailable
	}
	if s.opts.StaleIfError >= 0 && now.After(st.freshUntil.Add(s.opts.StaleIfError)) {
		return nil, ErrKeysUnavailable
	}
	k, err := st.keys.lookup(kid, parseAlgID(alg))
	if errors.Is(err, ErrUnknownKID) && kid != "" {
		s.unknownKIDs.Add(1)
		// A kid we do not know may be a key the provider just rotated in. Refresh, but
		// no more often than MinRefreshInterval: a stream of tokens with made-up kids
		// must not become a stream of fetches against the provider.
		last := s.lastKIDMiss.Load()
		if now.UnixNano()-last >= int64(s.opts.MinRefreshInterval) && s.lastKIDMiss.CompareAndSwap(last, now.UnixNano()) {
			s.startRefresh()
		}
	}
	return k, err
}

func (s *JWKSKeySource) refreshDue(now time.Time, st *jwksState) bool {
	next := s.nextAttempt.Load()
	if next != 0 && now.UnixNano() < next {
		return false
	}
	return st == nil || !now.Before(st.freshUntil) || next != 0
}

// startRefresh runs one fetch on its own goroutine unless one is already running.
func (s *JWKSKeySource) startRefresh() {
	if s.closed.Load() || !s.refreshing.CompareAndSwap(false, true) {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.refreshing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), s.opts.FetchTimeout)
		defer cancel()
		_ = s.Refresh(ctx)
	}()
}

// Refresh fetches the set now and waits for the result. It is for startup, tests
// and an operator's "rotate now"; lookups never wait on it.
func (s *JWKSKeySource) Refresh(ctx context.Context) error {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	res := s.fetch(ctx)
	now := s.now()
	if res.Err != nil {
		n := s.consecutive.Add(1)
		s.failures.Add(1)
		msg := res.Err.Error()
		s.lastErr.Store(&msg)
		s.nextAttempt.Store(now.Add(s.backoff(n)).UnixNano())
	} else {
		s.consecutive.Store(0)
		s.lastErr.Store(nil)
		s.nextAttempt.Store(0)
		if res.NotModified {
			s.notModified.Add(1)
		} else {
			s.refreshes.Add(1)
		}
	}
	if s.opts.OnRefresh != nil {
		func() {
			defer func() { _ = recover() }()
			s.opts.OnRefresh(res)
		}()
	}
	return res.Err
}

// backoff is the delay before attempt n+1 after n consecutive failures: one second
// doubling up to MaxBackoff, with ±20% jitter so a fleet that lost its provider at the
// same moment does not retry in lockstep.
func (s *JWKSKeySource) backoff(n int32) time.Duration {
	d := time.Second
	for i := int32(1); i < n && d < s.opts.MaxBackoff; i++ {
		d *= 2
	}
	if d > s.opts.MaxBackoff {
		d = s.opts.MaxBackoff
	}
	jitter := 0.8 + 0.4*rand.Float64()
	return time.Duration(float64(d) * jitter)
}

// Close stops future background refreshes and waits for one in flight. Lookups keep
// answering from the last set.
func (s *JWKSKeySource) Close() {
	s.closed.Store(true)
	s.wg.Wait()
}

// Stats returns a snapshot for diagnostics.
func (s *JWKSKeySource) Stats() JWKSStats {
	st := JWKSStats{
		URL:              s.opts.URL,
		Refreshes:        s.refreshes.Load(),
		Failures:         s.failures.Load(),
		NotModified:      s.notModified.Load(),
		UnknownKIDs:      s.unknownKIDs.Load(),
		ConsecutiveFails: s.consecutive.Load(),
	}
	if p := s.lastErr.Load(); p != nil {
		st.LastError = *p
	}
	if cur := s.state.Load(); cur != nil {
		st.Keys = len(cur.keys.list)
		st.FetchedAt = cur.fetchedAt
		st.FreshUntil = cur.freshUntil
		if s.opts.StaleIfError >= 0 {
			st.UsableUntil = cur.freshUntil.Add(s.opts.StaleIfError)
		}
	}
	return st
}

// Keys returns the keys of the current set.
func (s *JWKSKeySource) Keys() []*VerificationKey {
	if cur := s.state.Load(); cur != nil {
		return append([]*VerificationKey(nil), cur.keys.list...)
	}
	return nil
}

// fetch performs one HTTP round trip and installs the result.
func (s *JWKSKeySource) fetch(ctx context.Context) JWKSRefreshResult {
	prev := s.state.Load()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.opts.URL, nil)
	if err != nil {
		return JWKSRefreshResult{Err: err}
	}
	req.Header.Set("Accept", "application/jwk-set+json, application/json")
	if prev != nil && prev.etag != "" {
		req.Header.Set("If-None-Match", prev.etag)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return JWKSRefreshResult{Err: fmt.Errorf("jwks: fetch: %w", err)}
	}
	defer resp.Body.Close()
	now := s.now()
	fresh := s.freshness(resp.Header.Get("Cache-Control"))

	if resp.StatusCode == http.StatusNotModified && prev != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		next := *prev
		next.fetchedAt = now
		next.freshUntil = now.Add(fresh)
		s.state.Store(&next)
		return JWKSRefreshResult{Keys: len(prev.keys.list), NotModified: true, FreshFor: fresh}
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return JWKSRefreshResult{Err: fmt.Errorf("jwks: fetch: unexpected status %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, s.opts.MaxResponseBytes+1))
	if err != nil {
		return JWKSRefreshResult{Err: fmt.Errorf("jwks: read: %w", err)}
	}
	if int64(len(body)) > s.opts.MaxResponseBytes {
		return JWKSRefreshResult{Err: fmt.Errorf("jwks: document larger than %d bytes", s.opts.MaxResponseBytes)}
	}
	var prevSet *keySet
	if prev != nil {
		prevSet = prev.keys
	}
	keys, skipped, err := parseJWKS(body, s.allowed, s.opts.MaxKeys, prevSet)
	if err != nil {
		return JWKSRefreshResult{Skipped: skipped, Err: err}
	}
	set, dropped, _ := newKeySet(keys, false)
	skipped += dropped
	if len(set.list) == 0 {
		return JWKSRefreshResult{Skipped: skipped, Err: errors.New("jwks: document has no usable signing keys")}
	}
	s.state.Store(&jwksState{
		keys:       set,
		fetchedAt:  now,
		freshUntil: now.Add(fresh),
		etag:       resp.Header.Get("ETag"),
	})
	return JWKSRefreshResult{Keys: len(set.list), Skipped: skipped, FreshFor: fresh}
}

// freshness reads max-age from Cache-Control, clamped to the configured bounds.
func (s *JWKSKeySource) freshness(cc string) time.Duration {
	d := s.opts.RefreshInterval
	for _, part := range strings.Split(cc, ",") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(strings.ToLower(part), "max-age="); ok {
			if secs, err := strconv.ParseInt(strings.Trim(v, `"`), 10, 64); err == nil && secs >= 0 {
				d = time.Duration(secs) * time.Second
			}
		}
	}
	if d < s.opts.MinRefreshInterval {
		d = s.opts.MinRefreshInterval
	}
	if d > s.opts.MaxRefreshInterval {
		d = s.opts.MaxRefreshInterval
	}
	return d
}

// jwk is one key of a JWK Set (RFC 7517), restricted to the members used here.
type jwk struct {
	Kty    string   `json:"kty"`
	Kid    string   `json:"kid"`
	Use    string   `json:"use"`
	Alg    string   `json:"alg"`
	KeyOps []string `json:"key_ops"`
	Crv    string   `json:"crv"`
	X      string   `json:"x"`
	Y      string   `json:"y"`
	N      string   `json:"n"`
	E      string   `json:"e"`
	D      string   `json:"d"`
}

// parseJWKS turns a JWK Set into verification keys. A key that cannot be used — an
// unsupported type, an encryption key, a malformed or undersized one, one that
// carries private material — is skipped and counted rather than failing the set: a
// provider adding a key type this package does not support must not take down
// verification with the keys it does. A key that is unchanged from prev keeps its
// previous *VerificationKey, so tokens cached against it stay cached.
func parseJWKS(body []byte, allowed [algCount]bool, maxKeys int, prev *keySet) (keys []*VerificationKey, skipped int, err error) {
	var doc struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, 0, fmt.Errorf("jwks: invalid document: %w", err)
	}
	if doc.Keys == nil {
		return nil, 0, errors.New(`jwks: document has no "keys" member`)
	}
	for _, raw := range doc.Keys {
		if len(keys) >= maxKeys {
			skipped++
			continue
		}
		var j jwk
		if err := json.Unmarshal(raw, &j); err != nil {
			skipped++
			continue
		}
		k, err := j.verificationKey(allowed)
		if err != nil {
			skipped++
			continue
		}
		if prev != nil {
			if old, _ := prev.lookup(k.kid, k.alg); old != nil && old.kid == k.kid && old.sameMaterial(k) {
				k = old
			}
		}
		keys = append(keys, k)
	}
	return keys, skipped, nil
}

var errJWKUnusable = errors.New("jwks: unusable key")

func (j *jwk) verificationKey(allowed [algCount]bool) (*VerificationKey, error) {
	if j.Use != "" && j.Use != "sig" {
		return nil, errJWKUnusable
	}
	if len(j.KeyOps) > 0 && !inList("verify", j.KeyOps) {
		return nil, errJWKUnusable
	}
	if j.D != "" {
		// A published private key is a compromised key: do not trust what it signs.
		return nil, errJWKUnusable
	}
	var alg algID
	var pub any
	switch j.Kty {
	case "OKP":
		if j.Crv != "Ed25519" {
			return nil, errJWKUnusable
		}
		x, err := b64Strict.DecodeString(j.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return nil, errJWKUnusable
		}
		alg, pub = algEdDSA, ed25519.PublicKey(x)
	case "EC":
		if j.Crv != "P-256" {
			return nil, errJWKUnusable
		}
		x, errX := b64Strict.DecodeString(j.X)
		y, errY := b64Strict.DecodeString(j.Y)
		if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 {
			return nil, errJWKUnusable
		}
		// 0x04 || X || Y is the uncompressed SEC 1 point, which is what the standard
		// library parses. It refuses a point that is not on the curve here, before
		// the key exists, and nothing has to set the coordinates of a PublicKey by
		// hand, which crypto/ecdsa has deprecated because it can build a key that is
		// not one.
		var point [1 + 32 + 32]byte
		point[0] = 4
		copy(point[1:33], x)
		copy(point[33:], y)
		ec, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point[:])
		if err != nil {
			return nil, errJWKUnusable
		}
		alg, pub = algES256, ec
	case "RSA":
		n, errN := b64Strict.DecodeString(j.N)
		e, errE := b64Strict.DecodeString(j.E)
		e = trimLeadingZeros(e)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			return nil, errJWKUnusable
		}
		exp := 0
		for _, b := range e {
			exp = exp<<8 | int(b)
		}
		alg, pub = algRS256, &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
	default:
		return nil, errJWKUnusable
	}
	if j.Alg != "" && parseAlgID(j.Alg) != alg {
		// The key declares an algorithm other than the one its type implies here
		// (PS256 on an RSA key, say): it must not be used for RS256.
		return nil, errJWKUnusable
	}
	if !allowed[alg] {
		return nil, errJWKUnusable
	}
	return NewVerificationKey(strings.Clone(j.Kid), alg.String(), pub)
}

// base64URLUint encodes a big-endian unsigned integer as JWK does; used by tests and
// by JWKSDocument.
func base64URLUint(b []byte) string { return base64.RawURLEncoding.EncodeToString(trimLeadingZeros(b)) }

// JWKSDocument renders keys as a JWK Set, for serving your own keys (an issuer built
// on Breeze) and for tests.
func JWKSDocument(keys ...*VerificationKey) ([]byte, error) {
	type out struct {
		Kty string `json:"kty"`
		Kid string `json:"kid,omitempty"`
		Use string `json:"use"`
		Alg string `json:"alg"`
		Crv string `json:"crv,omitempty"`
		X   string `json:"x,omitempty"`
		Y   string `json:"y,omitempty"`
		N   string `json:"n,omitempty"`
		E   string `json:"e,omitempty"`
	}
	doc := struct {
		Keys []out `json:"keys"`
	}{Keys: make([]out, 0, len(keys))}
	for _, k := range keys {
		o := out{Kid: k.kid, Use: "sig", Alg: k.alg.String()}
		switch k.alg {
		case algEdDSA:
			o.Kty, o.Crv, o.X = "OKP", "Ed25519", base64.RawURLEncoding.EncodeToString(k.ed)
		case algES256:
			// The uncompressed point again: one 0x04 byte, then X and Y at their full
			// 32 bytes each, which is the fixed width RFC 7518 §6.2.1 asks of a JWK.
			point, err := k.ec.Bytes()
			if err != nil || len(point) != 1+32+32 {
				return nil, fmt.Errorf("jwks: key %q is not an encodable P-256 key", k.kid)
			}
			o.Kty, o.Crv = "EC", "P-256"
			o.X, o.Y = base64.RawURLEncoding.EncodeToString(point[1:33]), base64.RawURLEncoding.EncodeToString(point[33:])
		case algRS256:
			o.Kty = "RSA"
			o.N = base64URLUint(k.rs.N.Bytes())
			o.E = base64URLUint(big.NewInt(int64(k.rs.E)).Bytes())
		default:
			return nil, errors.New("jwks: invalid key")
		}
		doc.Keys = append(doc.Keys, o)
	}
	return json.Marshal(doc)
}
