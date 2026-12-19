package middleware

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

var testPepper = []byte("0123456789abcdef0123456789abcdef-pepper")

func newAPIKeyFixture(t testing.TB, opts APIKeyOptions) (*apiKeyAuth, *MemoryAPIKeyStore, string, *APIKeyRecord) {
	t.Helper()
	store := NewMemoryAPIKeyStore(0)
	key, rec, err := GenerateAPIKey("live", testPepper)
	if err != nil {
		t.Fatal(err)
	}
	rec.Subject, rec.Tenant, rec.Scopes = "svc-billing", "acme", []string{"orders:read"}
	if err := store.Put(*rec); err != nil {
		t.Fatal(err)
	}
	opts.Store, opts.Pepper = store, testPepper
	a, err := newAPIKeyAuth(&opts)
	if err != nil {
		t.Fatal(err)
	}
	return a, store, key, rec
}

func apiCtx(key, ip string) *breeze.Context {
	ctx := breeze.NewContext(breeze.GET, "/orders")
	if key != "" {
		ctx.Req.Header["x-api-key"] = key
	}
	if ip != "" {
		ctx.Req.Header["x-test-ip"] = ip
	}
	return ctx
}

func testIPKey(ctx *breeze.Context) netip.Addr {
	a, _ := netip.ParseAddr(ctx.Req.Header["x-test-ip"])
	return a
}

func TestAPIKeyAuthenticate(t *testing.T) {
	a, store, key, rec := newAPIKeyFixture(t, APIKeyOptions{DisableThrottle: true})
	p, err := a.authenticate(apiCtx(key, ""))
	if err != nil {
		t.Fatal(err)
	}
	if p.KeyID != rec.ID || p.Subject != "svc-billing" || p.Tenant != "acme" || !p.HasScope("orders:read") || p.Method != AuthMethodAPIKey {
		t.Fatalf("principal = %+v", p)
	}
	// Authorization: ApiKey <key> works too.
	ctx := breeze.NewContext(breeze.GET, "/")
	ctx.Req.Header["authorization"] = "ApiKey " + key
	if _, err := a.authenticate(ctx); err != nil {
		t.Fatalf("Authorization header: %v", err)
	}
	id, secret, _ := splitAPIKey(key)
	cases := map[string]struct {
		key  string
		want error
	}{
		"missing":        {"", ErrAPIKeyMissing},
		"no dot":         {id + secret, ErrAPIKeyMalformed},
		"short secret":   {id + ".abc", ErrAPIKeyMalformed},
		"bad characters": {id + "." + strings.Repeat("!", 43), ErrAPIKeyMalformed},
		"wrong secret":   {id + "." + strings.Repeat("A", 43), ErrAPIKeyInvalid},
		"unknown id":     {"live_unknown." + secret, ErrAPIKeyInvalid},
		"too long":       {id + "." + strings.Repeat("A", 300), ErrAPIKeyMalformed},
	}
	for name, tc := range cases {
		if _, err := a.authenticate(apiCtx(tc.key, "")); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	// Status checks happen after the secret matches.
	dis := *rec
	dis.Disabled = true
	_ = store.Put(dis)
	if _, err := a.authenticate(apiCtx(key, "")); !errors.Is(err, ErrAPIKeyDisabled) {
		t.Fatalf("disabled: err = %v", err)
	}
	exp := *rec
	exp.ExpiresAt = time.Now().Add(-time.Second)
	_ = store.Put(exp)
	if _, err := a.authenticate(apiCtx(key, "")); !errors.Is(err, ErrAPIKeyExpired) {
		t.Fatalf("expired: err = %v", err)
	}
	// Revocation without a restart.
	_ = store.Put(*rec)
	store.Delete(rec.ID)
	if _, err := a.authenticate(apiCtx(key, "")); !errors.Is(err, ErrAPIKeyInvalid) {
		t.Fatalf("deleted key: err = %v", err)
	}
}

func TestAPIKeyMiddlewareScopesAndStatus(t *testing.T) {
	store := NewMemoryAPIKeyStore(0)
	key, rec, _ := GenerateAPIKey("svc", nil)
	rec.Scopes = []string{"read"}
	_ = store.Put(*rec)
	run := func(mw breeze.HandlerFunc, k string) (*breeze.Context, bool) {
		ctx := apiCtx(k, "")
		reached := false
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { reached = true; return c.WriteString("ok") })
		_ = ctx.Next()
		return ctx, reached
	}
	ctx, reached := run(APIKeyMiddleware(APIKeyOptions{Store: store, ContextKey: "key"}), key)
	if !reached {
		t.Fatalf("valid key refused: %d", ctx.Res.Status)
	}
	if p, ok := PrincipalFrom(ctx); !ok || p.KeyID != rec.ID {
		t.Fatal("principal not stored")
	}
	if v, ok := ctx.Get("key"); !ok || v == nil {
		t.Fatal("ContextKey not stored")
	}
	ctx, reached = run(APIKeyMiddleware(APIKeyOptions{Store: store, RequiredScopes: []string{"write"}}), key)
	if reached || ctx.Res.Status != 403 {
		t.Fatalf("missing scope: reached=%v status=%d", reached, ctx.Res.Status)
	}
	ctx, reached = run(APIKeyMiddleware(APIKeyOptions{Store: store}), "")
	if reached || ctx.Res.Status != 401 || ctx.GetHeader("WWW-Authenticate") == "" {
		t.Fatalf("no key: reached=%v status=%d", reached, ctx.Res.Status)
	}
}

type countingStore struct {
	APIKeyStore
	lookups int
}

func (c *countingStore) LookupAPIKey(id string) (*APIKeyRecord, error) {
	c.lookups++
	return c.APIKeyStore.LookupAPIKey(id)
}

func TestAPIKeyNegativeCache(t *testing.T) {
	store := &countingStore{APIKeyStore: NewMemoryAPIKeyStore(0)}
	a, err := newAPIKeyAuth(&APIKeyOptions{Store: store, DisableThrottle: true})
	if err != nil {
		t.Fatal(err)
	}
	k := "live_nobody." + strings.Repeat("A", 43)
	for i := 0; i < 100; i++ {
		_, _ = a.authenticate(apiCtx(k, ""))
	}
	if store.lookups != 1 {
		t.Fatalf("100 lookups of one unknown id reached the store %d times, want 1", store.lookups)
	}
	// Bounded: many distinct unknown ids do not grow the cache past its size.
	a2, _ := newAPIKeyAuth(&APIKeyOptions{Store: store, DisableThrottle: true, CacheSize: 256})
	for i := 0; i < 20000; i++ {
		_, _ = a2.authenticate(apiCtx(fmt.Sprintf("x%d.%s", i, strings.Repeat("A", 43)), ""))
	}
	if n := a2.neg.len(); n > 256+32 {
		t.Fatalf("negative cache holds %d entries, cap 256", n)
	}
}

func TestAPIKeyBruteForceThrottle(t *testing.T) {
	clock := newFakeClock(fixedNow)
	thr := NewFailureThrottle(FailureThrottleConfig{MaxFailures: 5, Window: time.Minute, Block: time.Minute, Key: testIPKey, Now: clock.Now})
	store := NewMemoryAPIKeyStore(0)
	key, rec, _ := GenerateAPIKey("live", nil)
	_ = store.Put(*rec)
	mw := APIKeyMiddleware(APIKeyOptions{Store: store, Throttle: thr, Now: clock.Now})
	run := func(k, ip string) (int, bool) {
		ctx := apiCtx(k, ip)
		reached := false
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { reached = true; return c.WriteString("ok") })
		_ = ctx.Next()
		return ctx.Res.Status, reached
	}
	wrong := rec.ID + "." + strings.Repeat("A", 43)
	for i := 0; i < 5; i++ {
		if st, _ := run(wrong, "203.0.113.7"); st != 401 {
			t.Fatalf("attempt %d: status %d, want 401", i, st)
		}
	}
	// Blocked now — even with the right key.
	if st, reached := run(key, "203.0.113.7"); reached || st != 429 {
		t.Fatalf("blocked client: status=%d reached=%v", st, reached)
	}
	// Another client is unaffected.
	if _, reached := run(key, "198.51.100.1"); !reached {
		t.Fatal("unrelated client throttled")
	}
	// A success does not lift a block.
	clock.Advance(30 * time.Second)
	if st, _ := run(key, "203.0.113.7"); st != 429 {
		t.Fatalf("still inside the block: status %d", st)
	}
	clock.Advance(31 * time.Second)
	if _, reached := run(key, "203.0.113.7"); !reached {
		t.Fatal("block did not end")
	}
	if thr.Blocks() != 1 {
		t.Fatalf("blocks = %d", thr.Blocks())
	}
}

func TestFailureThrottleBoundedUnderChurn(t *testing.T) {
	thr := NewFailureThrottle(FailureThrottleConfig{MaxClients: 1024, Key: testIPKey})
	ctx := breeze.NewContext(breeze.GET, "/")
	for i := 0; i < 200000; i++ {
		ctx.Req.Header["x-test-ip"] = netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String()
		thr.Failure(ctx)
	}
	if n := thr.Tracked(); n > 1024+throttleShards {
		t.Fatalf("throttle tracks %d clients after churn, cap 1024", n)
	}
}

// TestAPIKeyTimingUniform checks that an unknown id, a known id with a wrong secret,
// and wrong secrets differing at the first or the last character take the same time.
// Timing tests are noisy: it interleaves the cases, compares medians of many batches,
// and allows generous slack. It is a regression guard, not a proof.
func TestAPIKeyTimingUniform(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("timing test: skipped in -short and under the race detector")
	}
	a, _, key, rec := newAPIKeyFixture(t, APIKeyOptions{DisableThrottle: true, NegativeCacheTTL: -1})
	_, secret, _ := splitAPIKey(key)
	flipFirst := []byte(secret)
	flipFirst[0] ^= 1
	if !isBase64URL(flipFirst[0]) {
		flipFirst[0] = 'Q'
	}
	flipLast := []byte(secret)
	flipLast[len(flipLast)-1] = 'Q'
	if string(flipLast) == secret {
		flipLast[len(flipLast)-1] = 'R'
	}
	cases := []*breeze.Context{
		apiCtx("live_unknownunknownun."+secret, ""), // unknown id
		apiCtx(rec.ID+"."+string(flipFirst), ""),    // wrong secret, first char
		apiCtx(rec.ID+"."+string(flipLast), ""),     // wrong secret, last char
	}
	// time.Now advances in steps of up to a millisecond on some platforms (measured
	// ~0.4-0.9 ms on Windows), so each batch is calibrated to last ~20 ms.
	per := 1000
	start := time.Now()
	for j := 0; j < per; j++ {
		_, _ = a.authenticate(cases[1])
	}
	if el := time.Since(start); el > 0 {
		per = int(float64(per) * float64(20*time.Millisecond) / float64(el))
	} else {
		per = 50000
	}
	if per < 1000 {
		per = 1000
	}
	const batches = 31
	samples := make([][]float64, len(cases))
	for b := 0; b < batches; b++ {
		for i, ctx := range cases {
			start := time.Now()
			for j := 0; j < per; j++ {
				_, _ = a.authenticate(ctx)
			}
			samples[i] = append(samples[i], float64(time.Since(start).Nanoseconds())/float64(per))
		}
	}
	med := make([]float64, len(cases))
	for i := range samples {
		sort.Float64s(samples[i])
		med[i] = samples[i][len(samples[i])/2]
	}
	t.Logf("median ns/op: unknown-id=%.0f wrong-first=%.0f wrong-last=%.0f", med[0], med[1], med[2])
	for i := 1; i < len(med); i++ {
		ratio := med[i] / med[0]
		if ratio < 0.75 || ratio > 1.33 {
			t.Fatalf("case %d takes %.2fx the unknown-id time (medians %v)", i, ratio, med)
		}
	}
}

// --- HMAC request signing ---

func signedCtx(t testing.TB, method, target string, body []byte, h SignedRequestHeaders) *breeze.Context {
	t.Helper()
	path, rawQuery, _ := strings.Cut(target, "?")
	ctx := breeze.NewContext(breeze.Method(method), path)
	if rawQuery != "" {
		ctx.Req.Query, _ = url.ParseQuery(rawQuery)
	}
	ctx.Req.Body = body
	h.Apply(func(k, v string) { ctx.Req.Header[strings.ToLower(k)] = v })
	return ctx
}

func newHMACFixture(t testing.TB, opts HMACSignatureOptions) (*hmacVerifier, *MemorySigningKeyStore, []byte) {
	t.Helper()
	store := NewMemorySigningKeyStore()
	secret := bytes.Repeat([]byte("s"), 32)
	if err := store.Set("partner-1", secret); err != nil {
		t.Fatal(err)
	}
	if opts.Window == 0 {
		opts.Window = 5 * time.Minute
	}
	if opts.MaxNonces == 0 {
		opts.MaxNonces = 1000
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return fixedNow }
	}
	v := &hmacVerifier{keys: store, window: int64(opts.Window / time.Second), now: opts.Now, nonces: newNonceCache(opts.MaxNonces)}
	return v, store, secret
}

func TestHMACSignatureRoundTripAndReplay(t *testing.T) {
	v, _, secret := newHMACFixture(t, HMACSignatureOptions{})
	body := []byte(`{"event":"order.paid","id":7}`)
	h, err := SignRequest("POST", "/hooks/orders?b=2&a=1", body, "partner-1", secret, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	p, err := v.verify(signedCtx(t, "POST", "/hooks/orders?b=2&a=1", body, h))
	if err != nil {
		t.Fatalf("valid signature: %v", err)
	}
	if p.Method != AuthMethodHMAC || p.KeyID != "partner-1" {
		t.Fatalf("principal = %+v", p)
	}
	// The same request again is a replay.
	if _, err := v.verify(signedCtx(t, "POST", "/hooks/orders?b=2&a=1", body, h)); !errors.Is(err, ErrSignatureReplay) {
		t.Fatalf("replay: err = %v", err)
	}
	// Query order does not matter (canonical query).
	h2, _ := SignRequest("POST", "/hooks/orders?b=2&a=1", body, "partner-1", secret, fixedNow)
	if _, err := v.verify(signedCtx(t, "POST", "/hooks/orders?a=1&b=2", body, h2)); err != nil {
		t.Fatalf("reordered query: %v", err)
	}
}

func TestHMACSignatureReplayWindow(t *testing.T) {
	v, _, secret := newHMACFixture(t, HMACSignatureOptions{Window: 5 * time.Minute})
	for _, tc := range []struct {
		offset time.Duration
		want   error
	}{
		{0, nil},
		{-5 * time.Minute, nil},
		{5 * time.Minute, nil},
		{-5*time.Minute - time.Second, ErrSignatureStale},
		{5*time.Minute + time.Second, ErrSignatureStale},
		{-time.Hour, ErrSignatureStale},
	} {
		h, _ := SignRequest("GET", "/x", nil, "partner-1", secret, fixedNow.Add(tc.offset))
		_, err := v.verify(signedCtx(t, "GET", "/x", nil, h))
		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("offset %v: err = %v, want %v", tc.offset, err, tc.want)
		}
	}
	// A nonce stays refused for as long as its timestamp is acceptable, and is
	// forgotten after that (bounded memory).
	now := fixedNow
	v.now = func() time.Time { return now }
	h, _ := SignRequest("GET", "/y", nil, "partner-1", secret, now)
	if _, err := v.verify(signedCtx(t, "GET", "/y", nil, h)); err != nil {
		t.Fatal(err)
	}
	now = fixedNow.Add(4 * time.Minute)
	if _, err := v.verify(signedCtx(t, "GET", "/y", nil, h)); !errors.Is(err, ErrSignatureReplay) {
		t.Fatalf("replay inside the window: err = %v", err)
	}
	now = fixedNow.Add(6 * time.Minute)
	if _, err := v.verify(signedCtx(t, "GET", "/y", nil, h)); !errors.Is(err, ErrSignatureStale) {
		t.Fatalf("replay after the window: err = %v, want ErrSignatureStale", err)
	}
	// New traffic sweeps every shard round-robin: after a few dozen requests only
	// their own nonces remain.
	for i := 0; i < 64; i++ {
		h3, _ := SignRequest("GET", "/z", nil, "partner-1", secret, now)
		if _, err := v.verify(signedCtx(t, "GET", "/z", nil, h3)); err != nil {
			t.Fatal(err)
		}
	}
	// Live: the 64 new nonces, plus the one signed at fixedNow+5m in the first part of
	// the test, whose timestamp is still inside the window at fixedNow+6m.
	if n := v.nonces.len(); n > 65 {
		t.Fatalf("%d nonces retained, want only the 65 live ones (expired ones swept)", n)
	}
}

func TestHMACSignatureTamperingAndKeys(t *testing.T) {
	v, store, secret := newHMACFixture(t, HMACSignatureOptions{})
	body := []byte("payload")
	sign := func() SignedRequestHeaders {
		h, err := SignRequest("PUT", "/items/1?x=1", body, "partner-1", secret, fixedNow)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	check := func(name string, ctx *breeze.Context, want error) {
		t.Helper()
		if _, err := v.verify(ctx); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Errorf("%s: err = %v, want %v", name, err, want)
		}
	}
	check("body changed", signedCtx(t, "PUT", "/items/1?x=1", []byte("PAYLOAD"), sign()), ErrSignatureBodyHash)
	check("path changed", signedCtx(t, "PUT", "/items/2?x=1", body, sign()), ErrSignatureInvalid)
	check("method changed", signedCtx(t, "POST", "/items/1?x=1", body, sign()), ErrSignatureInvalid)
	check("query changed", signedCtx(t, "PUT", "/items/1?x=2", body, sign()), ErrSignatureInvalid)
	check("query added", signedCtx(t, "PUT", "/items/1?x=1&admin=1", body, sign()), ErrSignatureInvalid)
	h := sign()
	h.Timestamp = strconv.FormatInt(fixedNow.Unix()+1, 10)
	check("timestamp changed", signedCtx(t, "PUT", "/items/1?x=1", body, h), ErrSignatureInvalid)
	h = sign()
	h.Nonce = strings.Repeat("n", 32)
	check("nonce changed", signedCtx(t, "PUT", "/items/1?x=1", body, h), ErrSignatureInvalid)
	h = sign()
	h.KeyID = "partner-2"
	check("unknown key", signedCtx(t, "PUT", "/items/1?x=1", body, h), ErrSignatureUnknownKey)
	h = sign()
	h.Signature = "v2=" + h.Signature[3:]
	check("unknown version", signedCtx(t, "PUT", "/items/1?x=1", body, h), ErrSignatureMalformed)
	check("unsigned", breeze.NewContext(breeze.GET, "/"), ErrSignatureMissing)

	// Rotation: old and new secrets both verify during the overlap, then only the new.
	newSecret := bytes.Repeat([]byte("n"), 32)
	_ = store.Set("partner-1", newSecret, secret)
	check("old secret during rotation", signedCtx(t, "PUT", "/items/1?x=1", body, sign()), nil)
	hNew, _ := SignRequest("PUT", "/items/1?x=1", body, "partner-1", newSecret, fixedNow)
	check("new secret during rotation", signedCtx(t, "PUT", "/items/1?x=1", body, hNew), nil)
	_ = store.Set("partner-1", newSecret)
	check("old secret after rotation", signedCtx(t, "PUT", "/items/1?x=1", body, sign()), ErrSignatureInvalid)
}

func TestHMACSignatureReplayCacheFailsClosed(t *testing.T) {
	v, _, secret := newHMACFixture(t, HMACSignatureOptions{MaxNonces: 32})
	full := false
	for i := 0; i < 200; i++ {
		h, _ := SignRequest("GET", "/x", nil, "partner-1", secret, fixedNow)
		_, err := v.verify(signedCtx(t, "GET", "/x", nil, h))
		if errors.Is(err, ErrSignatureCacheFull) {
			full = true
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !full {
		t.Fatal("a full replay cache did not refuse new requests")
	}
	if n := v.nonces.len(); n > 32 {
		t.Fatalf("replay cache grew to %d, cap 32", n)
	}
}

func TestSignHTTPRequestMatchesServer(t *testing.T) {
	v, _, secret := newHMACFixture(t, HMACSignatureOptions{Now: time.Now})
	body := []byte(`{"a":1}`)
	req, _ := http.NewRequest("POST", "https://api.example/hooks/a%20b?z=1&y=2", bytes.NewReader(body))
	if err := SignHTTPRequest(req, "partner-1", secret); err != nil {
		t.Fatal(err)
	}
	ctx := breeze.NewContext("POST", req.URL.EscapedPath())
	ctx.Req.Query = req.URL.Query()
	ctx.Req.Body = body
	for k := range req.Header {
		ctx.Req.Header[strings.ToLower(k)] = req.Header.Get(k)
	}
	if _, err := v.verify(ctx); err != nil {
		t.Fatalf("net/http-signed request: %v", err)
	}
	got, _ := req.GetBody()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(got)
	if !bytes.Equal(buf.Bytes(), body) {
		t.Fatal("body not restored after signing")
	}
}
