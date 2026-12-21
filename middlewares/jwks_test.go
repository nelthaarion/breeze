package middleware

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// jwksServer serves a JWK Set that a test can swap or break.
type jwksServer struct {
	mu      sync.Mutex
	doc     []byte
	status  int
	maxAge  int
	etag    string
	hits    atomic.Int64
	srv     *httptest.Server
	slowFor time.Duration
}

func newJWKSServer(t *testing.T, keys ...*VerificationKey) *jwksServer {
	t.Helper()
	s := &jwksServer{status: 200, maxAge: 60}
	s.set(t, keys...)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.mu.Lock()
		doc, status, maxAge, etag, slow := s.doc, s.status, s.maxAge, s.etag, s.slowFor
		s.mu.Unlock()
		if slow > 0 {
			time.Sleep(slow)
		}
		if status != 200 {
			w.WriteHeader(status)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", maxAge))
		w.Header().Set("Content-Type", "application/jwk-set+json")
		_, _ = w.Write(doc)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *jwksServer) set(t *testing.T, keys ...*VerificationKey) {
	t.Helper()
	doc, err := JWKSDocument(keys...)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.doc = doc
	s.mu.Unlock()
}

func (s *jwksServer) setRaw(doc string) {
	s.mu.Lock()
	s.doc = []byte(doc)
	s.mu.Unlock()
}

func (s *jwksServer) setStatus(code int) {
	s.mu.Lock()
	s.status = code
	s.mu.Unlock()
}

// fakeClock is a settable clock safe for concurrent reads.
type fakeClock struct{ ns atomic.Int64 }

func newFakeClock(t time.Time) *fakeClock {
	c := &fakeClock{}
	c.ns.Store(t.UnixNano())
	return c
}
func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestJWKSFetchVerifyAndRotateWithoutRestart(t *testing.T) {
	a, b := keys(t)
	srv := newJWKSServer(t, a.verificationKeys("a")...)
	clock := newFakeClock(fixedNow)
	src, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true, Now: clock.Now, MinRefreshInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	v, err := newAsymVerifier(&JWTVerifyOptions{Keys: src, Audiences: []string{"orders-api"}, Now: clock.Now, CacheSize: 64})
	if err != nil {
		t.Fatal(err)
	}
	oldTok := signTest(t, a, AlgES256, "a-ec", baseClaims())
	if _, err := v.verifyCached(oldTok); err != nil {
		t.Fatalf("initial key: %v", err)
	}

	// The provider rotates: b's keys only.
	srv.set(t, b.verificationKeys("b")...)
	newTok := signTest(t, b, AlgES256, "b-ec", baseClaims())
	if _, err := v.verifyCached(newTok); !errors.Is(err, ErrUnknownKID) {
		t.Fatalf("first sight of a new kid: err = %v (the lookup must not block on the fetch)", err)
	}
	waitFor(t, "the refresh the unknown kid triggered", func() bool { return src.Stats().Refreshes >= 2 })
	if _, err := v.verifyCached(newTok); err != nil {
		t.Fatalf("rotated-in key after refresh: %v", err)
	}
	// The rotated-out key is gone, cached token included.
	if _, err := v.verifyCached(oldTok); !errors.Is(err, ErrUnknownKID) {
		t.Fatalf("rotated-out key still accepted: err = %v", err)
	}
}

func TestJWKSStaleIfErrorThenFailClosed(t *testing.T) {
	a, _ := keys(t)
	srv := newJWKSServer(t, a.verificationKeys("a")...)
	clock := newFakeClock(fixedNow)
	src, err := NewJWKSKeySource(JWKSOptions{
		URL: srv.srv.URL, AllowInsecureHTTP: true, Now: clock.Now,
		MinRefreshInterval: time.Second, StaleIfError: 10 * time.Minute, MaxBackoff: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	tok := signTest(t, a, AlgEdDSA, "a-ed", baseClaims())
	verify := func() error {
		_, err := VerifyJWT(tok, JWTVerifyOptions{Keys: src, Audiences: []string{"orders-api"}, Now: clock.Now})
		return err
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	srv.setStatus(500)

	// Past freshness (max-age 60): stale keys still verify while refreshes fail.
	clock.Advance(2 * time.Minute)
	if err := verify(); err != nil {
		t.Fatalf("stale-if-error: %v", err)
	}
	// Every lookup below that finds a retry due starts one on its own goroutine, and
	// that retry reads the clock and the provider when it gets to them, not when it
	// was started. So each one is waited for before the test moves either: a retry
	// still in flight when the provider recovers fails against the old answer, takes
	// its backoff from the new time, and leaves the source waiting for a moment this
	// clock never reaches.
	//
	// The waits look up again on every pass, because a lookup that arrives while a
	// fetch is finishing starts nothing; the next one does.
	failures := func(n uint64) func() bool {
		return func() bool {
			_ = verify()
			st := src.Stats()
			return st.Failures >= n && st.LastError != ""
		}
	}
	waitFor(t, "a failed refresh", failures(1))
	if st := src.Stats(); st.ConsecutiveFails < 1 || st.LastError == "" || st.Keys == 0 {
		t.Fatalf("stats after failure: %+v", st)
	}
	// Still inside StaleIfError.
	clock.Advance(7 * time.Minute)
	if err := verify(); err != nil {
		t.Fatalf("inside StaleIfError: %v", err)
	}
	waitFor(t, "the retry inside StaleIfError", failures(2))
	// Past fresh+StaleIfError: fail closed.
	clock.Advance(5 * time.Minute)
	if err := verify(); !errors.Is(err, ErrKeysUnavailable) {
		t.Fatalf("past StaleIfError: err = %v, want ErrKeysUnavailable", err)
	}
	waitFor(t, "the retry past StaleIfError", failures(3))
	// The provider recovers; after the backoff the next lookup refreshes.
	srv.setStatus(200)
	clock.Advance(5 * time.Second)
	waitFor(t, "recovery refresh", func() bool {
		_ = verify()
		return src.Stats().ConsecutiveFails == 0
	})
	if err := verify(); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

func TestJWKSUnknownKIDRefreshIsRateLimited(t *testing.T) {
	a, _ := keys(t)
	srv := newJWKSServer(t, a.verificationKeys("a")...)
	clock := newFakeClock(fixedNow)
	src, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true, Now: clock.Now, MinRefreshInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	before := srv.hits.Load()
	for i := 0; i < 1000; i++ {
		_, _ = src.LookupKey(fmt.Sprintf("made-up-%d", i), AlgEdDSA)
	}
	src.wg.Wait()
	if got := srv.hits.Load() - before; got > 1 {
		t.Fatalf("1000 unknown kids caused %d fetches, want at most 1 per MinRefreshInterval", got)
	}
	if src.Stats().UnknownKIDs != 1000 {
		t.Fatalf("unknown kid counter = %d", src.Stats().UnknownKIDs)
	}
}

func TestJWKSSkipsUnusableKeys(t *testing.T) {
	a, _ := keys(t)
	good, _ := JWKSDocument(MustVerificationKey("good", AlgEdDSA, a.edPriv.Public()))
	goodKey := strings.TrimSuffix(strings.TrimPrefix(string(good), `{"keys":[`), `]}`)
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	enc := base64.RawURLEncoding
	bad := []string{
		`{"kty":"OKP","crv":"Ed25519","x":"` + enc.EncodeToString([]byte(a.edPriv.Public().(ed25519.PublicKey))) + `","use":"enc","kid":"enc"}`,
		`{"kty":"OKP","crv":"Ed25519","x":"` + enc.EncodeToString([]byte(a.edPriv.Public().(ed25519.PublicKey))) + `","d":"` + enc.EncodeToString(a.edPriv.Seed()) + `","kid":"private"}`,
		`{"kty":"RSA","n":"` + enc.EncodeToString(small.N.Bytes()) + `","e":"AQAB","kid":"rsa1024"}`,
		`{"kty":"RSA","n":"` + enc.EncodeToString(a.rsPriv.N.Bytes()) + `","e":"AQAB","alg":"PS256","kid":"ps"}`,
		`{"kty":"EC","crv":"P-384","x":"` + enc.EncodeToString(p384.X.Bytes()) + `","y":"` + enc.EncodeToString(p384.Y.Bytes()) + `","kid":"p384"}`,
		`{"kty":"EC","crv":"P-256","x":"` + enc.EncodeToString(make([]byte, 32)) + `","y":"` + enc.EncodeToString(make([]byte, 32)) + `","kid":"offcurve"}`,
		`{"kty":"oct","k":"c2VjcmV0","kid":"hmac"}`,
		`{"kty":"OKP","crv":"X25519","x":"` + enc.EncodeToString(make([]byte, 32)) + `","kid":"x25519"}`,
		`"not-an-object"`,
	}
	srv := newJWKSServer(t)
	srv.setRaw(`{"keys":[` + strings.Join(append(bad, goodKey), ",") + `]}`)
	var last JWKSRefreshResult
	src, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true, OnRefresh: func(r JWKSRefreshResult) { last = r }})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if last.Keys != 1 || last.Skipped != len(bad) || last.Err != nil {
		t.Fatalf("refresh result = %+v, want 1 key and %d skipped", last, len(bad))
	}
	for _, kid := range []string{"enc", "private", "rsa1024", "ps", "p384", "offcurve", "hmac"} {
		for _, alg := range []string{AlgEdDSA, AlgES256, AlgRS256} {
			if k, _ := src.LookupKey(kid, alg); k != nil {
				t.Fatalf("unusable key %s/%s was loaded", kid, alg)
			}
		}
	}

	// A document with no usable key at all is an error and keeps the previous set.
	srv.setRaw(`{"keys":[` + strings.Join(bad, ",") + `]}`)
	if err := src.Refresh(context.Background()); err == nil {
		t.Fatal("document without usable keys accepted")
	}
	if k, _ := src.LookupKey("good", AlgEdDSA); k == nil {
		t.Fatal("previous set discarded after a bad document")
	}
}

func TestJWKSOptionsAndTransportHardening(t *testing.T) {
	if _, err := NewJWKSKeySource(JWKSOptions{URL: "http://idp.example/jwks"}); err == nil {
		t.Fatal("http URL accepted without AllowInsecureHTTP")
	}
	if _, err := NewJWKSKeySource(JWKSOptions{URL: "ftp://idp.example/jwks"}); err == nil {
		t.Fatal("ftp URL accepted")
	}
	srv := newJWKSServer(t)
	srv.setRaw(`{"keys":[` + strings.Repeat(" ", 2048) + `]}`)
	if _, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true, MaxResponseBytes: 1024, FailOnInitialError: true}); err == nil {
		t.Fatal("oversized document accepted")
	}
	srv.setStatus(503)
	if _, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true, FailOnInitialError: true}); err == nil {
		t.Fatal("FailOnInitialError ignored")
	}
	// Without FailOnInitialError: empty and failing closed, then recovering.
	clock := newFakeClock(fixedNow)
	src, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true, Now: clock.Now, MaxBackoff: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.LookupKey("a-ed", AlgEdDSA); !errors.Is(err, ErrKeysUnavailable) {
		t.Fatalf("empty source: err = %v", err)
	}
	a, _ := keys(t)
	srv.set(t, a.verificationKeys("a")...)
	srv.setStatus(200)
	clock.Advance(2 * time.Second)
	_, _ = src.LookupKey("a-ed", AlgEdDSA)
	waitFor(t, "retry after initial failure", func() bool { k, _ := src.LookupKey("a-ed", AlgEdDSA); return k != nil })
}

func TestJWKSNotModifiedKeepsKeysAndPointers(t *testing.T) {
	a, _ := keys(t)
	srv := newJWKSServer(t, a.verificationKeys("a")...)
	srv.etag = `"v1"`
	src, err := NewJWKSKeySource(JWKSOptions{URL: srv.srv.URL, AllowInsecureHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	k1, _ := src.LookupKey("a-rs", AlgRS256)
	if err := src.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if src.Stats().NotModified != 1 {
		t.Fatalf("stats = %+v, want one 304", src.Stats())
	}
	// A full refresh of an unchanged key keeps the same *VerificationKey, so tokens
	// cached against it stay cached.
	srv.etag = ""
	if err := src.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if k2, _ := src.LookupKey("a-rs", AlgRS256); k2 != k1 {
		t.Fatal("unchanged key got a new identity on refresh")
	}
}
