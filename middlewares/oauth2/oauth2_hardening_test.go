package oauth2

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

func TestIsLocalRedirectRejectsBrowserNormalisedBypasses(t *testing.T) {
	accept := []string{
		"/", "/dashboard", "/a/b/c", "/search?q=1&r=2", "/page#section", "/path%2Fencoded", "/%09/x", "/%2F/evil.com",
		"/files/a.b-c_d~e", "/ü", "/a:b",
	}
	reject := []string{
		"", "dashboard", "http://evil.com", "https://evil.com/x", "//evil.com", "//evil.com/path", "///evil.com",
		`/\evil.com`, `/\\evil.com`, `/foo\bar`, `/\/evil.com`, "/\t/evil.com", "/\n/evil.com", "/\r/evil.com",
		"/ /evil.com", "/a b", "/\x00/x", "/\x1b/x", "/\x7f", "javascript:alert(1)", "\\\\evil.com", "\\evil.com",
		" /dashboard", "/\x01",
	}
	for _, p := range accept {
		if !isLocalRedirect(p) {
			t.Errorf("isLocalRedirect(%q) = false, want true", p)
		}
	}
	for _, p := range reject {
		if isLocalRedirect(p) {
			t.Errorf("isLocalRedirect(%q) = true, want false (open redirect)", p)
		}
	}
}

func TestLoginRefusesBackslashRedirects(t *testing.T) {
	mp := newMockProvider(t)
	defer mp.Close()
	cfg := testConfig(t, mp, SessionModeCookie)

	for _, redirect := range []string{`/\evil.com`, "/\t/evil.com", "//evil.com", "https://evil.com"} {
		loginCtx := newCtx("redirect="+urlQueryEscape(redirect), nil)
		Login(cfg)(loginCtx)
		state := extractQuery(location(loginCtx), "state")

		cbCtx := newCtx("code=abc&state="+state, respCookies(loginCtx))
		Callback(cfg)(cbCtx)
		if got := location(cbCtx); got != cfg.SuccessRedirect {
			t.Errorf("redirect %q: the user was sent to %q, want the configured %q", redirect, got, cfg.SuccessRedirect)
		}
	}

	// A real local path still works.
	loginCtx := newCtx("redirect=%2Fdashboard%3Ftab%3D2", nil)
	Login(cfg)(loginCtx)
	state := extractQuery(location(loginCtx), "state")
	cbCtx := newCtx("code=abc&state="+state, respCookies(loginCtx))
	Callback(cfg)(cbCtx)
	if got := location(cbCtx); got != "/dashboard?tab=2" {
		t.Errorf("a local redirect was lost: %q", got)
	}
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15])))
		}
	}
	return b.String()
}

func signIDToken(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("any-key-the-signature-is-not-checked"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerifyIDToken(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	ok := jwt.MapClaims{"nonce": "n1", "aud": "cid", "exp": now.Add(time.Hour).Unix()}
	with := func(over map[string]any) jwt.MapClaims {
		c := jwt.MapClaims{}
		for k, v := range ok {
			c[k] = v
		}
		for k, v := range over {
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
		return c
	}
	cases := []struct {
		name   string
		claims jwt.MapClaims
		want   error
	}{
		{"valid", ok, nil},
		{"audience as an array", with(map[string]any{"aud": []string{"other", "cid"}}), nil},
		{"within the clock skew past exp", with(map[string]any{"exp": now.Add(-30 * time.Second).Unix()}), nil},
		{"wrong nonce", with(map[string]any{"nonce": "n2"}), ErrNonceMismatch},
		{"no nonce", with(map[string]any{"nonce": nil}), ErrNonceMismatch},
		{"issued to another application", with(map[string]any{"aud": "someone-else"}), ErrIDTokenInvalid},
		{"no audience", with(map[string]any{"aud": nil}), ErrIDTokenInvalid},
		{"audience array without us", with(map[string]any{"aud": []string{"a", "b"}}), ErrIDTokenInvalid},
		{"expired", with(map[string]any{"exp": now.Add(-time.Hour).Unix()}), ErrIDTokenInvalid},
		{"no expiry", with(map[string]any{"exp": nil}), ErrIDTokenInvalid},
	}
	for _, c := range cases {
		err := verifyIDToken(signIDToken(t, c.claims), "n1", "cid", time.Minute, now)
		if !errors.Is(err, c.want) && !(c.want == nil && err == nil) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if err := verifyIDToken("not-a-jwt", "n1", "cid", time.Minute, now); !errors.Is(err, ErrIDTokenInvalid) {
		t.Errorf("garbage: err = %v", err)
	}
}

// idDriver is the stub driver plus an id_token in the token response, built from the
// nonce the flow issued.
type idDriver struct {
	*stubDriver
	mu    sync.Mutex
	nonce string
	claim func(nonce string) jwt.MapClaims
}

func (d *idDriver) AuthURL(cfg *Config, state, nonce, challenge string) string {
	d.mu.Lock()
	d.nonce = nonce
	d.mu.Unlock()
	return d.stubDriver.AuthURL(cfg, state, nonce, challenge)
}

func (d *idDriver) Exchange(ctx context.Context, cfg *Config, code, verifier string) (*Token, error) {
	tok, err := d.stubDriver.Exchange(ctx, cfg, code, verifier)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	n := d.nonce
	d.mu.Unlock()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, d.claim(n)).SignedString([]byte("k"))
	tok.IDToken = s
	return tok, err
}

func TestCallbackValidatesTheIDTokenAudienceAndExpiry(t *testing.T) {
	mp := newMockProvider(t)
	defer mp.Close()
	defer restoreGoogle()

	run := func(claim func(nonce string) jwt.MapClaims) int {
		drv := &idDriver{stubDriver: &stubDriver{tokenURL: mp.tokenURL, userURL: mp.userURL}, claim: claim}
		RegisterDriver(drv)
		cfg := Config{Provider: testProvider, ClientID: "cid", ClientSecret: "secret", BaseURL: "https://app.test",
			CookieSecret: "test-cookie-secret-0000000000000000"}
		if err := cfg.normalize(); err != nil {
			t.Fatal(err)
		}
		loginCtx := newCtx("", nil)
		Login(cfg)(loginCtx)
		state := extractQuery(location(loginCtx), "state")
		cbCtx := newCtx("code=abc&state="+state, respCookies(loginCtx))
		Callback(cfg)(cbCtx)
		return status(cbCtx)
	}
	future := func() int64 { return time.Now().Add(time.Hour).Unix() }

	if got := run(func(n string) jwt.MapClaims { return jwt.MapClaims{"nonce": n, "aud": "cid", "exp": future()} }); got != 302 {
		t.Errorf("a valid id_token: status %d, want 302", got)
	}
	if got := run(func(n string) jwt.MapClaims { return jwt.MapClaims{"nonce": n, "aud": "another-app", "exp": future()} }); got != 401 {
		t.Errorf("an id_token issued to another application: status %d, want 401", got)
	}
	if got := run(func(n string) jwt.MapClaims {
		return jwt.MapClaims{"nonce": n, "aud": "cid", "exp": time.Now().Add(-time.Hour).Unix()}
	}); got != 401 {
		t.Errorf("an expired id_token: status %d, want 401", got)
	}
	if got := run(func(string) jwt.MapClaims { return jwt.MapClaims{"nonce": "forged", "aud": "cid", "exp": future()} }); got != 401 {
		t.Errorf("an id_token with another flow's nonce: status %d, want 401", got)
	}
}

func TestReadCookieAgreesWithTheSplitImplementation(t *testing.T) {
	old := func(header, name string) (string, bool) {
		for _, part := range strings.Split(header, ";") {
			part = strings.TrimSpace(part)
			if eq := strings.IndexByte(part, '='); eq > 0 && part[:eq] == name {
				return part[eq+1:], true
			}
		}
		return "", false
	}
	headers := []string{"", ";", "a=1", "a=1; b=2", " a=1 ;b=2", "b=2;a=1;a=3", "=a", "a", "a=", "x=a=1", "aa=1; a=2", "A=1", "a =1", "\ta=1\t"}
	for _, h := range headers {
		ctx := newCtx("", nil)
		ctx.Req.Header["cookie"] = h
		got, gok := readCookie(ctx, "a")
		want, wok := old(h, "a")
		if got != want || gok != wok {
			t.Errorf("readCookie(%q) = %q,%v; the Split version says %q,%v", h, got, gok, want, wok)
		}
	}
	ctx := newCtx("", nil)
	ctx.Req.Header["cookie"] = "session=abcdef0123456789; theme=dark; breeze_oauth_session=payload"
	if n := testing.AllocsPerRun(1000, func() { readCookie(ctx, "breeze_oauth_session") }); n != 0 {
		t.Errorf("readCookie allocates %v times per call", n)
	}
}

func TestAEADIsBuiltOncePerSecret(t *testing.T) {
	a1, err := aeadFor("secret-one")
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := aeadFor("secret-one")
	b, _ := aeadFor("secret-two")
	if a1 != a2 {
		t.Error("the same secret produced two different AEAD instances")
	}
	if a1 == b {
		t.Error("different secrets share an AEAD")
	}
	if _, err := aeadFor("secret-one"); err != nil {
		t.Fatal(err)
	}
	// Alternating between secrets (two providers in one process) must keep answering
	// correctly, not just fast.
	for i := 0; i < 50; i++ {
		for _, s := range []string{"secret-one", "secret-two"} {
			sealed, err := sealSession(s, "payload-"+s)
			if err != nil {
				t.Fatal(err)
			}
			got, err := openSession(s, sealed)
			if err != nil || got != "payload-"+s {
				t.Fatalf("round trip with %s: %q, %v", s, got, err)
			}
			other := "secret-one"
			if s == other {
				other = "secret-two"
			}
			if _, err := openSession(other, sealed); err == nil {
				t.Fatalf("a session sealed with %s opened with %s", s, other)
			}
		}
	}
}

func TestSessionOpenIsConcurrencySafeAndCheap(t *testing.T) {
	const secret = "concurrency-secret"
	sealed, err := sealSession(secret, strings.Repeat("x", 300))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				if got, err := openSession(secret, sealed); err != nil || len(got) != 300 {
					t.Errorf("open failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	if n := testing.AllocsPerRun(500, func() { _, _ = openSession(secret, sealed) }); n > 6 {
		t.Errorf("openSession allocates %v times per call; with the cipher cached it should be a handful (decode buffer, plaintext)", n)
	}
	tampered := sealed[:len(sealed)-2] + "AA"
	if _, err := openSession(secret, tampered); err == nil {
		t.Error("a tampered session opened")
	}
}

// refreshDriver counts Refresh calls and lets a test hold them open.
type refreshDriver struct {
	*stubDriver
	calls   atomic.Int32
	release chan struct{} // when non-nil, Refresh blocks until it is closed
	err     error
}

func (d *refreshDriver) Refresh(_ context.Context, _ *Config, rt string) (*Token, error) {
	n := d.calls.Add(1)
	if d.release != nil {
		<-d.release
	}
	if d.err != nil {
		return nil, d.err
	}
	return &Token{AccessToken: "at-" + rt, RefreshToken: "rotated-" + rt + "-" + string(rune('0'+n)), Expiry: time.Now().Add(time.Hour)}, nil
}

func TestRefreshOnceSharesOneProviderCall(t *testing.T) {
	drv := &refreshDriver{stubDriver: &stubDriver{}, release: make(chan struct{})}
	cfg := &Config{driver: drv}

	const callers = 12
	results := make([]*Token, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = refreshOnce(context.Background(), cfg, "rt-concurrent")
		}(i)
	}
	// Let every caller reach refreshOnce before the provider answers.
	for deadline := time.Now().Add(2 * time.Second); drv.calls.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(drv.release)
	wg.Wait()

	if got := drv.calls.Load(); got != 1 {
		t.Fatalf("the provider was asked to refresh %d times for one token, want 1", got)
	}
	for i := range results {
		if errs[i] != nil || results[i] == nil || results[i].AccessToken != "at-rt-concurrent" {
			t.Fatalf("caller %d got %+v, %v", i, results[i], errs[i])
		}
		for j := i + 1; j < callers; j++ {
			if results[i] == results[j] {
				t.Fatal("two callers share one *Token; they modify it afterwards")
			}
		}
	}

	// A late request with the token that was just replaced gets the same answer, not a
	// second use of a rotated token.
	late, err := refreshOnce(context.Background(), cfg, "rt-concurrent")
	if err != nil || late.RefreshToken != results[0].RefreshToken || drv.calls.Load() != 1 {
		t.Errorf("a request within the grace period triggered another refresh: calls=%d err=%v", drv.calls.Load(), err)
	}
}

func TestRefreshOnceDoesNotKeepFailures(t *testing.T) {
	drv := &refreshDriver{stubDriver: &stubDriver{}, err: errors.New("provider unavailable")}
	cfg := &Config{driver: drv}
	if _, err := refreshOnce(context.Background(), cfg, "rt-failing"); err == nil {
		t.Fatal("want the provider's error")
	}
	// The provider recovers: the very next request must be free to try again.
	drv.err = nil
	tok, err := refreshOnce(context.Background(), cfg, "rt-failing")
	if err != nil || tok == nil || drv.calls.Load() != 2 {
		t.Fatalf("after a failure: tok=%v err=%v calls=%d, want a fresh attempt", tok, err, drv.calls.Load())
	}
}

func TestRefreshOnceKeysByToken(t *testing.T) {
	drv := &refreshDriver{stubDriver: &stubDriver{}}
	cfg := &Config{driver: drv}
	a, _ := refreshOnce(context.Background(), cfg, "rt-a")
	b, _ := refreshOnce(context.Background(), cfg, "rt-b")
	if drv.calls.Load() != 2 || a.AccessToken == b.AccessToken {
		t.Fatalf("two different refresh tokens must each reach the provider: calls=%d %v %v", drv.calls.Load(), a, b)
	}
}

func TestRefreshOnceWaiterHonoursItsOwnDeadline(t *testing.T) {
	drv := &refreshDriver{stubDriver: &stubDriver{}, release: make(chan struct{})}
	cfg := &Config{driver: drv}
	go func() { _, _ = refreshOnce(context.Background(), cfg, "rt-slow") }()
	for deadline := time.Now().Add(2 * time.Second); drv.calls.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := refreshOnce(ctx, cfg, "rt-slow"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a waiter outlived its own deadline: %v", err)
	}
	close(drv.release)
}

func TestOAuthEventsAreHonestAboutTheFlow(t *testing.T) {
	mp := newMockProvider(t)
	defer mp.Close()
	cfg := testConfig(t, mp, SessionModeCookie)
	bus := events.New()
	cfg.Events = bus

	var mu sync.Mutex
	var started []events.OAuthStarted
	var succeeded []events.OAuthSucceeded
	var failed []events.OAuthFailed
	events.OnBus(bus, events.OAuthStarted{}, func(_ *events.Context, e events.OAuthStarted) error {
		mu.Lock()
		started = append(started, e)
		mu.Unlock()
		return nil
	})
	events.OnBus(bus, events.OAuthSucceeded{}, func(_ *events.Context, e events.OAuthSucceeded) error {
		mu.Lock()
		succeeded = append(succeeded, e)
		mu.Unlock()
		return nil
	})
	events.OnBus(bus, events.OAuthFailed{}, func(_ *events.Context, e events.OAuthFailed) error {
		mu.Lock()
		failed = append(failed, e)
		mu.Unlock()
		return nil
	})

	loginCtx := newCtx("", nil)
	Login(cfg)(loginCtx)
	state := extractQuery(location(loginCtx), "state")
	Callback(cfg)(newCtx("code=abc&state="+state, respCookies(loginCtx)))

	// A second flow that fails: the state does not match.
	loginCtx = newCtx("", nil)
	Login(cfg)(loginCtx)
	Callback(cfg)(newCtx("code=abc&state=forged", respCookies(loginCtx)))

	mu.Lock()
	defer mu.Unlock()
	if len(started) != 2 || started[0].Provider != testProvider.String() || len(started[0].Scopes) == 0 {
		t.Fatalf("started = %+v", started)
	}
	if started[0].State != "" {
		t.Errorf("the flow's CSRF state was published: %q", started[0].State)
	}
	if len(succeeded) != 1 || succeeded[0].UserID != "user-1" || succeeded[0].Email != "u@example.com" {
		t.Fatalf("succeeded = %+v", succeeded)
	}
	if len(failed) != 1 || !errors.Is(failed[0].Err, ErrStateMismatch) || failed[0].Reason == "" {
		t.Fatalf("failed = %+v", failed)
	}
}

func TestOAuthEventListenerPanicsDoNotBreakLogin(t *testing.T) {
	mp := newMockProvider(t)
	defer mp.Close()
	cfg := testConfig(t, mp, SessionModeCookie)
	bus := events.New()
	cfg.Events = bus
	events.OnBus(bus, events.OAuthStarted{}, func(*events.Context, events.OAuthStarted) error { panic("listener bug") })
	events.OnBus(bus, events.OAuthSucceeded{}, func(*events.Context, events.OAuthSucceeded) error { panic("listener bug") })

	loginCtx := newCtx("", nil)
	Login(cfg)(loginCtx)
	if status(loginCtx) != 302 {
		t.Fatalf("login status %d", status(loginCtx))
	}
	cb := newCtx("code=abc&state="+extractQuery(location(loginCtx), "state"), respCookies(loginCtx))
	Callback(cfg)(cb)
	if status(cb) != 302 || CurrentUser(cb) == nil {
		t.Fatalf("a listener's panic broke the callback: status %d", status(cb))
	}
}

func TestRefreshMiddlewarePublishesTokenRefreshed(t *testing.T) {
	mp := newMockProvider(t)
	defer mp.Close()
	cfg := testConfig(t, mp, SessionModeCookie)
	bus := events.New()
	cfg.Events = bus
	var got atomic.Int32
	events.OnBus(bus, events.TokenRefreshed{}, func(_ *events.Context, e events.TokenRefreshed) error {
		if e.UserID == "user-1" && !e.ExpiresAt.IsZero() {
			got.Add(1)
		}
		return nil
	})

	// A session whose access token has expired.
	loginCtx := newCtx("", nil)
	Login(cfg)(loginCtx)
	cb := newCtx("code=abc&state="+extractQuery(location(loginCtx), "state"), respCookies(loginCtx))
	Callback(cfg)(cb)
	user := CurrentUser(cb)
	expired := &Token{AccessToken: "old", RefreshToken: "rt-events", Expiry: time.Now().Add(-time.Hour)}
	probe := newCtx("", nil)
	if err := writeSession(probe, &cfg, user, expired); err != nil {
		t.Fatal(err)
	}
	protected := newCtx("", respCookies(probe))
	protected.SetMiddlewareChain([]breeze.HandlerFunc{Refresh(cfg)}, func(*breeze.Context) error { return nil })
	if err := protected.Next(); err != nil {
		t.Fatal(err)
	}
	if got.Load() != 1 {
		t.Fatalf("TokenRefreshed was published %d times, want 1", got.Load())
	}
}
