package middleware

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

const testSecret = "an-access-secret-that-is-at-least-32-bytes-long"

// jwtServe runs one request carrying a bearer token through mw and reports the status
// (200 when the handler ran), the claims the handler saw, and the context.
func jwtServe(mw breeze.HandlerFunc, token string, extra map[string]string) (status int, claims jwtlib.MapClaims, ctx *breeze.Context) {
	hdr := map[string]string{}
	if token != "" {
		hdr["authorization"] = "Bearer " + token
	}
	for k, v := range extra {
		hdr[k] = v
	}
	ctx, _ = serve(mw, breeze.GET, "/x", hdr, func(c *breeze.Context) error {
		if v, ok := c.Get("user"); ok {
			claims, _ = v.(jwtlib.MapClaims)
		}
		return c.WriteString("ok")
	})
	if ctx.Res == nil {
		return 0, nil, ctx
	}
	return ctx.Res.Status, claims, ctx
}

func mustToken(t *testing.T, secret string, claims jwtlib.MapClaims, ttl time.Duration) string {
	t.Helper()
	tok, err := GenerateJWT(secret, claims, ttl, nil)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestUnauthorizedResponseCarriesAChallenge(t *testing.T) {
	mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, RequiredRoles: []string{"admin"}})
	good := mustToken(t, testSecret, jwtlib.MapClaims{"role": "user"}, time.Hour)

	cases := []struct {
		name      string
		token     string
		extra     map[string]string
		challenge string
	}{
		{"no credentials", "", nil, "Bearer"},
		{"malformed header", "", map[string]string{"authorization": "Basic abc"}, `Bearer error="invalid_request"`},
		{"bad token", "not.a.jwt", nil, `Bearer error="invalid_token"`},
		{"expired", mustToken(t, testSecret, jwtlib.MapClaims{"role": "admin"}, -time.Hour), nil, `Bearer error="invalid_token"`},
		{"valid but not permitted", good, nil, "Bearer"},
	}
	for _, c := range cases {
		status, _, ctx := jwtServe(mw, c.token, c.extra)
		if status != 401 {
			t.Errorf("%s: status %d, want 401", c.name, status)
		}
		if got := ctx.GetHeader("WWW-Authenticate"); got != c.challenge {
			t.Errorf("%s: WWW-Authenticate = %q, want %q", c.name, got, c.challenge)
		}
	}
}

func TestUnauthorizedErrorsCanBeToldApart(t *testing.T) {
	var got []error
	mw := JWTAuthMiddleware(JWTOptions{
		AccessSecret:    testSecret,
		RequiredRoles:   []string{"admin"},
		ClaimsValidator: func(c jwtlib.MapClaims) bool { return c["ok"] == true },
		OnUnauthorized: func(ctx *breeze.Context, err error) {
			got = append(got, err)
			DefaultUnauthorizedHandler(ctx, err)
		},
	})
	jwtServe(mw, "", nil)
	jwtServe(mw, "", map[string]string{"authorization": "Token x"})
	jwtServe(mw, "garbage", nil)
	jwtServe(mw, mustToken(t, testSecret, jwtlib.MapClaims{"role": "user"}, time.Hour), nil)
	jwtServe(mw, mustToken(t, testSecret, jwtlib.MapClaims{"role": "admin"}, time.Hour), nil)
	want := []error{ErrNoToken, ErrMalformedAuthorization, ErrInvalidToken, ErrInsufficientRole, ErrClaimsRejected}
	if len(got) != len(want) {
		t.Fatalf("got %d errors, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if !errors.Is(got[i], want[i]) {
			t.Errorf("error %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestRolesFromStringsAndArrays(t *testing.T) {
	roles := func(claim string, v any, required ...string) int {
		mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, RequiredRoles: required, RoleClaim: claim})
		status, _, _ := jwtServe(mw, mustToken(t, testSecret, jwtlib.MapClaims{claim: v}, time.Hour), nil)
		return status
	}
	for name, c := range map[string]struct {
		claim string
		value any
		req   []string
		want  int
	}{
		"string match":            {"role", "admin", []string{"admin"}, 200},
		"string no match":         {"role", "user", []string{"admin"}, 401},
		"array contains":          {"roles", []string{"user", "admin"}, []string{"admin"}, 200},
		"array lacks":             {"roles", []string{"user", "guest"}, []string{"admin"}, 401},
		"any of several required": {"roles", []string{"editor"}, []string{"admin", "editor"}, 200},
		"array of non-strings":    {"roles", []any{1, true}, []string{"admin"}, 401},
		"number claim":            {"role", 7, []string{"admin"}, 401},
		"empty array":             {"roles", []string{}, []string{"admin"}, 401},
		"custom claim name":       {"https://example.com/role", "admin", []string{"admin"}, 200},
	} {
		if got := roles(c.claim, c.value, c.req...); got != c.want {
			t.Errorf("%s: status %d, want %d", name, got, c.want)
		}
	}
	// A token with no role claim has no role: it must not match a required role of "".
	mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, RequiredRoles: []string{""}})
	if status, _, _ := jwtServe(mw, mustToken(t, testSecret, jwtlib.MapClaims{"user_id": "1"}, time.Hour), nil); status != 401 {
		t.Errorf("a token without a role matched a required empty role: status %d", status)
	}
}

func TestIssuerAudienceAndLeeway(t *testing.T) {
	sign := func(c jwtlib.MapClaims, ttl time.Duration) string { return mustToken(t, testSecret, c, ttl) }
	mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Issuer: "https://issuer.example", Audience: "my-api"})
	for name, c := range map[string]struct {
		claims jwtlib.MapClaims
		want   int
	}{
		"right issuer and audience": {jwtlib.MapClaims{"iss": "https://issuer.example", "aud": "my-api"}, 200},
		"audience among several":    {jwtlib.MapClaims{"iss": "https://issuer.example", "aud": []string{"other", "my-api"}}, 200},
		"wrong issuer":              {jwtlib.MapClaims{"iss": "https://evil.example", "aud": "my-api"}, 401},
		"missing issuer":            {jwtlib.MapClaims{"aud": "my-api"}, 401},
		"wrong audience":            {jwtlib.MapClaims{"iss": "https://issuer.example", "aud": "other-api"}, 401},
		"missing audience":          {jwtlib.MapClaims{"iss": "https://issuer.example"}, 401},
	} {
		if status, _, _ := jwtServe(mw, sign(c.claims, time.Hour), nil); status != c.want {
			t.Errorf("%s: status %d, want %d", name, status, c.want)
		}
	}

	// Without options nothing about iss or aud is checked.
	open := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret})
	if status, _, _ := jwtServe(open, sign(jwtlib.MapClaims{"iss": "anyone", "aud": "anything"}, time.Hour), nil); status != 200 {
		t.Errorf("unconfigured middleware rejected a token on iss/aud: %d", status)
	}

	expired := sign(jwtlib.MapClaims{}, -10*time.Second)
	if status, _, _ := jwtServe(JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret}), expired, nil); status != 401 {
		t.Errorf("without leeway an expired token was accepted: %d", status)
	}
	if status, _, _ := jwtServe(JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Leeway: 30 * time.Second}), expired, nil); status != 200 {
		t.Errorf("a token 10s past exp was refused with 30s of leeway: %d", status)
	}
	if status, _, _ := jwtServe(JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Leeway: 30 * time.Second}),
		sign(jwtlib.MapClaims{}, -5*time.Minute), nil); status != 401 {
		t.Errorf("leeway must not make long-expired tokens valid: %d", status)
	}
}

func TestTokensWithoutAnExpiryAreRefused(t *testing.T) {
	noExp, err := jwtlib.NewWithClaims(jwtlib.SigningMethodHS256, jwtlib.MapClaims{"user_id": "1"}).SignedString([]byte(testSecret))
	if err != nil {
		t.Fatal(err)
	}
	if status, _, _ := jwtServe(JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret}), noExp, nil); status != 401 {
		t.Fatalf("a token with no exp was accepted: %d", status)
	}
}

func TestAsymmetricAlgorithms(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherRSA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name   string
		method jwtlib.SigningMethod
		priv   any
		pub    any
	}{
		{"RS256", jwtlib.SigningMethodRS256, rsaKey, &rsaKey.PublicKey},
		{"PS256", jwtlib.SigningMethodPS256, rsaKey, &rsaKey.PublicKey},
		{"ES256", jwtlib.SigningMethodES256, ecKey, &ecKey.PublicKey},
		{"EdDSA", jwtlib.SigningMethodEdDSA, edPriv, edPub},
	} {
		mw := JWTAuthMiddleware(JWTOptions{AccessKey: c.pub, SigningMethod: c.method})
		good, err := GenerateJWTWithKey(c.priv, jwtlib.MapClaims{"user_id": "7"}, time.Hour, c.method)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		status, claims, _ := jwtServe(mw, good, nil)
		if status != 200 || claims["user_id"] != "7" {
			t.Errorf("%s: a token signed with the matching private key: status %d claims %v", c.name, status, claims)
		}
		// Signed by someone else.
		if c.name == "RS256" {
			forged, _ := GenerateJWTWithKey(otherRSA, jwtlib.MapClaims{"user_id": "7"}, time.Hour, c.method)
			if status, _, _ := jwtServe(mw, forged, nil); status != 401 {
				t.Errorf("%s: a token signed with a different key was accepted: %d", c.name, status)
			}
		}
	}

	// The classic attack: an HS256 token "signed" with the RSA public key's bytes, against a
	// middleware that expects RS256. The pinned algorithm must stop it.
	mw := JWTAuthMiddleware(JWTOptions{AccessKey: &rsaKey.PublicKey, SigningMethod: jwtlib.SigningMethodRS256})
	pubBytes := []byte(rsaKey.PublicKey.N.String())
	confused, _ := GenerateJWTWithKey(pubBytes, jwtlib.MapClaims{"role": "admin"}, time.Hour, jwtlib.SigningMethodHS256)
	if status, _, _ := jwtServe(mw, confused, nil); status != 401 {
		t.Errorf("algorithm confusion: an HS256 token was accepted by an RS256 middleware: %d", status)
	}
	// "none".
	none, err := jwtlib.NewWithClaims(jwtlib.SigningMethodNone, jwtlib.MapClaims{"role": "admin", "exp": time.Now().Add(time.Hour).Unix()}).
		SignedString(jwtlib.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if status, _, _ := jwtServe(mw, none, nil); status != 401 {
		t.Errorf("an unsigned token was accepted: %d", status)
	}
	// An RS256 token against an HS256 middleware, same secret-as-key trick the other way round.
	hs := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret})
	rs, _ := GenerateJWTWithKey(rsaKey, jwtlib.MapClaims{}, time.Hour, jwtlib.SigningMethodRS256)
	if status, _, _ := jwtServe(hs, rs, nil); status != 401 {
		t.Errorf("an RS256 token was accepted by an HS256 middleware: %d", status)
	}
}

func TestKeyfuncSelectsTheKeyPerToken(t *testing.T) {
	a, _ := rsa.GenerateKey(rand.Reader, 2048)
	b, _ := rsa.GenerateKey(rand.Reader, 2048)
	keys := map[string]*rsa.PublicKey{"a": &a.PublicKey, "b": &b.PublicKey}
	mw := JWTAuthMiddleware(JWTOptions{
		SigningMethod: jwtlib.SigningMethodRS256,
		Keyfunc: func(t *jwtlib.Token) (any, error) {
			kid, _ := t.Header["kid"].(string)
			if k, ok := keys[kid]; ok {
				return k, nil
			}
			return nil, errors.New("unknown key id")
		},
	})
	sign := func(priv *rsa.PrivateKey, kid string) string {
		tok := jwtlib.NewWithClaims(jwtlib.SigningMethodRS256, jwtlib.MapClaims{"exp": time.Now().Add(time.Hour).Unix()})
		tok.Header["kid"] = kid
		s, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, c := range map[string]struct {
		token string
		want  int
	}{
		"kid a, signed by a": {sign(a, "a"), 200},
		"kid b, signed by b": {sign(b, "b"), 200},
		"kid a, signed by b": {sign(b, "a"), 401},
		"unknown kid":        {sign(a, "zzz"), 401},
	} {
		if status, _, _ := jwtServe(mw, c.token, nil); status != c.want {
			t.Errorf("%s: status %d, want %d", name, status, c.want)
		}
	}
}

func TestJWTOptionContradictionsPanicAtConstruction(t *testing.T) {
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	for name, c := range map[string]struct {
		opts JWTOptions
		want string
	}{
		"secret and key": {JWTOptions{AccessSecret: testSecret, AccessKey: &rsaKey.PublicKey, SigningMethod: jwtlib.SigningMethodRS256}, "exactly one"},
		"key and keyfunc": {JWTOptions{AccessKey: &rsaKey.PublicKey, SigningMethod: jwtlib.SigningMethodRS256,
			Keyfunc: func(*jwtlib.Token) (any, error) { return nil, nil }}, "exactly one"},
		"key without a method":      {JWTOptions{AccessKey: &rsaKey.PublicKey}, "requires SigningMethod"},
		"keyfunc without a method":  {JWTOptions{Keyfunc: func(*jwtlib.Token) (any, error) { return nil, nil }}, "requires SigningMethod"},
		"private key for RS256":     {JWTOptions{AccessKey: rsaKey, SigningMethod: jwtlib.SigningMethodRS256}, "*rsa.PublicKey"},
		"secret bytes for RS256":    {JWTOptions{AccessKey: []byte("secret"), SigningMethod: jwtlib.SigningMethodRS256}, "*rsa.PublicKey"},
		"RSA key for HS256":         {JWTOptions{AccessKey: &rsaKey.PublicKey, SigningMethod: jwtlib.SigningMethodHS256}, "[]byte"},
		"refresh with a public key": {JWTOptions{AccessKey: &rsaKey.PublicKey, SigningMethod: jwtlib.SigningMethodRS256, EnableRefreshToken: true, RefreshSecret: testSecret}, "cannot refresh"},
		"nothing at all":            {JWTOptions{}, "non-empty AccessSecret"},
	} {
		func() {
			defer func() {
				r := recover()
				msg, _ := r.(string)
				if r == nil || !strings.Contains(msg, c.want) {
					t.Errorf("%s: recovered %v, want a panic mentioning %q", name, r, c.want)
				}
			}()
			JWTAuthMiddleware(c.opts)
		}()
	}
}

func TestRefreshKeepsTheRefreshTokensClaims(t *testing.T) {
	const refreshSecret = "a-different-refresh-secret-of-adequate-length"
	mw := JWTAuthMiddleware(JWTOptions{
		AccessSecret: testSecret, RefreshSecret: refreshSecret, EnableRefreshToken: true,
		RefreshedAccessTTL: 5 * time.Minute,
	})
	refresh, err := GenerateRefreshToken(refreshSecret, jwtlib.MapClaims{
		"user_id": "u1", "role": "editor", "tenant": "acme", "scopes": []string{"read", "write"}, "jti": "r-1",
	}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	expired := mustToken(t, testSecret, jwtlib.MapClaims{"user_id": "u1"}, -time.Hour)

	status, claims, ctx := jwtServe(mw, expired, map[string]string{"x-refresh-token": refresh})
	if status != 200 {
		t.Fatalf("status %d, want 200", status)
	}
	if claims["tenant"] != "acme" || claims["user_id"] != "u1" || claims["role"] != "editor" {
		t.Errorf("claims lost across the refresh: %v", claims)
	}
	if _, has := claims["type"]; has {
		t.Errorf("the handler saw the refresh token's type claim: %v", claims)
	}
	if _, has := claims["jti"]; has {
		t.Errorf("the refresh token's jti leaked into the access claims: %v", claims)
	}
	exp, ok := claims["exp"].(float64)
	if !ok || time.Until(time.Unix(int64(exp), 0)) > 5*time.Minute || time.Until(time.Unix(int64(exp), 0)) < 4*time.Minute {
		t.Errorf("exp = %v, want about five minutes from now", claims["exp"])
	}

	// The token handed back verifies, is an access token, and carries the same claims.
	fresh := ctx.GetHeader("X-New-Access-Token")
	got, ok := validateJWT(fresh, testSecret, jwtlib.SigningMethodHS256)
	if !ok || got["tenant"] != "acme" || got["role"] != "editor" {
		t.Fatalf("X-New-Access-Token does not verify as an access token with the claims: %v (%v)", got, ok)
	}
	if _, has := got["type"]; has {
		t.Errorf("the new access token carries a type claim: %v", got)
	}
	// And it works as a bearer token on the next request without any refresh token.
	if status, _, _ := jwtServe(mw, fresh, nil); status != 200 {
		t.Errorf("the refreshed access token was refused: %d", status)
	}
	// A refresh token still cannot be used as an access token.
	if status, _, _ := jwtServe(mw, refresh, nil); status != 401 {
		t.Errorf("a refresh token was accepted as an access token: %d", status)
	}
	// Default lifetime is fifteen minutes.
	mw = JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, RefreshSecret: refreshSecret, EnableRefreshToken: true})
	_, c2, _ := jwtServe(mw, expired, map[string]string{"x-refresh-token": refresh})
	if e, _ := c2["exp"].(float64); time.Until(time.Unix(int64(e), 0)) < 14*time.Minute || time.Until(time.Unix(int64(e), 0)) > 15*time.Minute+time.Second {
		t.Errorf("default refreshed lifetime wrong: exp %v", c2["exp"])
	}
}

func TestTokenLookupHelpers(t *testing.T) {
	good := mustToken(t, testSecret, jwtlib.MapClaims{"user_id": "1"}, time.Hour)

	cookie := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, TokenLookup: CookieTokenLookup("access")})
	if status, _, _ := jwtServe(cookie, "", map[string]string{"cookie": "theme=dark; access=" + good}); status != 200 {
		t.Errorf("cookie lookup: %d", status)
	}
	if status, _, ctx := jwtServe(cookie, "", nil); status != 401 || ctx.GetHeader("WWW-Authenticate") != "Bearer" {
		t.Errorf("cookie lookup without a cookie: %d", status)
	}

	query := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, TokenLookup: QueryTokenLookup("token")})
	ctx := breeze.NewContext(breeze.GET, "/x")
	ctx.Req.Query = map[string][]string{"token": {good}}
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{query}, func(c *breeze.Context) error { return c.WriteString("ok") })
	_ = ctx.Next()
	if ctx.Res.Status != 200 {
		t.Errorf("query lookup: %d", ctx.Res.Status)
	}

	chain := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, TokenLookup: ChainTokenLookup(
		func(c *breeze.Context) (string, string, error) { return DefaultTokenLookup(c) },
		CookieTokenLookup("access"),
	)})
	for name, c := range map[string]struct {
		token string
		extra map[string]string
		want  int
	}{
		"header":          {good, nil, 200},
		"cookie fallback": {"", map[string]string{"cookie": "access=" + good}, 200},
		"neither":         {"", nil, 401},
	} {
		if status, _, _ := jwtServe(chain, c.token, c.extra); status != c.want {
			t.Errorf("chain, %s: status %d, want %d", name, status, c.want)
		}
	}
	// With nothing to find, the error is the first lookup's: the header one.
	var seen error
	probe := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret,
		TokenLookup:    ChainTokenLookup(func(c *breeze.Context) (string, string, error) { return DefaultTokenLookup(c) }, CookieTokenLookup("access")),
		OnUnauthorized: func(c *breeze.Context, err error) { seen = err; DefaultUnauthorizedHandler(c, err) }})
	jwtServe(probe, "", map[string]string{"authorization": "Token x"})
	if !errors.Is(seen, ErrMalformedAuthorization) {
		t.Errorf("chain error = %v, want the first lookup's (malformed authorization)", seen)
	}
}

func TestJWTPublishesAuthenticationFailures(t *testing.T) {
	bus := events.New()
	var mu sync.Mutex
	var got []events.AuthenticationFailed
	events.OnBus(bus, events.AuthenticationFailed{}, func(_ *events.Context, e events.AuthenticationFailed) error {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return nil
	})
	mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Events: bus, RequiredRoles: []string{"admin"}})

	secretish := "eyJhbGciOiJIUzI1NiJ9.SECRETPAYLOAD.signature"
	jwtServe(mw, "", nil)
	jwtServe(mw, secretish, map[string]string{"x-request-id": "req-5"})
	jwtServe(mw, mustToken(t, testSecret, jwtlib.MapClaims{"role": "user"}, time.Hour), nil)
	jwtServe(mw, mustToken(t, testSecret, jwtlib.MapClaims{"role": "admin"}, time.Hour), nil) // succeeds: no event

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3 (one per rejection, none for the success): %+v", len(got), got)
	}
	reasons := []string{"no token presented", "invalid or expired token", "role not permitted"}
	for i, e := range got {
		if e.Reason != reasons[i] || e.Method != "jwt" || e.Time.IsZero() {
			t.Errorf("event %d = %+v, want reason %q", i, e, reasons[i])
		}
		if strings.Contains(e.Reason, "SECRETPAYLOAD") {
			t.Errorf("event %d leaks the token: %q", i, e.Reason)
		}
	}
	if got[1].RequestID != "req-5" {
		t.Errorf("request id not carried: %+v", got[1])
	}
}

func TestJWTEventListenerPanicDoesNotBreakTheRejection(t *testing.T) {
	bus := events.New()
	events.OnBus(bus, events.AuthenticationFailed{}, func(*events.Context, events.AuthenticationFailed) error { panic("listener bug") })
	mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Events: bus})
	status, _, _ := jwtServe(mw, "", nil)
	if status != 401 {
		t.Fatalf("a panicking listener changed the response: %d", status)
	}
}

func TestJWTCachedTokensStillHonourIssuerAndAudience(t *testing.T) {
	mw := JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Audience: "my-api", CacheSize: 64})
	good := mustToken(t, testSecret, jwtlib.MapClaims{"aud": "my-api"}, time.Hour)
	bad := mustToken(t, testSecret, jwtlib.MapClaims{"aud": "other"}, time.Hour)
	for i := 0; i < 3; i++ { // the second and third requests are answered from the cache
		if status, _, _ := jwtServe(mw, good, nil); status != 200 {
			t.Fatalf("good token, request %d: %d", i, status)
		}
		if status, _, _ := jwtServe(mw, bad, nil); status != 401 {
			t.Fatalf("wrong-audience token, request %d: %d", i, status)
		}
	}
}

func TestJWTProbeReportsTheNewOptions(t *testing.T) {
	JWTAuthMiddleware(JWTOptions{AccessSecret: testSecret, Issuer: "i", Audience: "a", Leeway: time.Second, RoleClaim: "roles"})
	rep := jwtProbe()
	if rep.Detail["issuer_checked"] != true || rep.Detail["audience_checked"] != true ||
		rep.Detail["role_claim"] != "roles" || rep.Detail["leeway"] != "1s" {
		t.Fatalf("probe detail missing the options: %v", rep.Detail)
	}

	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	JWTAuthMiddleware(JWTOptions{AccessKey: &rsaKey.PublicKey, SigningMethod: jwtlib.SigningMethodRS256})
	notes := strings.Join(jwtProbe().Notes, " ")
	if !strings.Contains(notes, "No Audience") {
		t.Errorf("an RS256 setup with no audience check should be flagged: %q", notes)
	}
}
