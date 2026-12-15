package middleware

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
)

func corsReq(t *testing.T, mw breeze.HandlerFunc, method breeze.Method, origin string) *breeze.Context {
	t.Helper()
	hdr := map[string]string{}
	if origin != "" {
		hdr["origin"] = origin
	}
	ctx, err := serve(mw, method, "/api/x", hdr, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

var fullCORS = CORSOptions{
	AllowOrigins:     "https://app.example.com",
	AllowMethods:     "GET,POST,PUT",
	AllowHeaders:     "Content-Type,Authorization",
	ExposeHeaders:    "X-Request-Id",
	AllowCredentials: "true",
	MaxAge:           "600",
}

func TestCORSPreflightOnlyHeadersStayOffOrdinaryResponses(t *testing.T) {
	mw := CORSMiddleware(fullCORS)
	simple := corsReq(t, mw, breeze.GET, "https://app.example.com")
	for name, want := range map[string]string{
		"Access-Control-Allow-Origin":      "https://app.example.com",
		"Access-Control-Allow-Credentials": "true",
		"Access-Control-Expose-Headers":    "X-Request-Id",
	} {
		if got := simple.GetHeader(name); got != want {
			t.Errorf("ordinary response: %s = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"Access-Control-Allow-Methods", "Access-Control-Allow-Headers", "Access-Control-Max-Age"} {
		if got := simple.GetHeader(name); got != "" {
			t.Errorf("ordinary response carries the preflight-only %s: %q", name, got)
		}
	}

	pre := corsReq(t, mw, breeze.OPTIONS, "https://app.example.com")
	if pre.Res.Status != 204 {
		t.Errorf("preflight status = %d, want 204", pre.Res.Status)
	}
	for name, want := range map[string]string{
		"Access-Control-Allow-Origin":      "https://app.example.com",
		"Access-Control-Allow-Methods":     "GET,POST,PUT",
		"Access-Control-Allow-Headers":     "Content-Type,Authorization",
		"Access-Control-Allow-Credentials": "true",
		"Access-Control-Max-Age":           "600",
	} {
		if got := pre.GetHeader(name); got != want {
			t.Errorf("preflight: %s = %q, want %q", name, got, want)
		}
	}
	if got := pre.GetHeader("Access-Control-Expose-Headers"); got != "" {
		t.Errorf("a preflight response has no use for Expose-Headers, got %q", got)
	}
}

func TestCORSListEchoesOnlyAllowedOrigins(t *testing.T) {
	opts := fullCORS
	opts.AllowOrigins = "https://a.example.com, https://b.example.com"
	mw := CORSMiddleware(opts)

	for _, origin := range []string{"https://a.example.com", "https://b.example.com"} {
		ctx := corsReq(t, mw, breeze.GET, origin)
		if got := ctx.GetHeader("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %s: Allow-Origin = %q", origin, got)
		}
		if got := ctx.GetHeader("Vary"); got != "Origin" {
			t.Errorf("origin %s: Vary = %q, want Origin", origin, got)
		}
		if got := ctx.GetHeader("Access-Control-Allow-Credentials"); got != "true" {
			t.Errorf("origin %s: credentials = %q", origin, got)
		}
	}
	for _, origin := range []string{"", "https://evil.example.org", "https://a.example.com.evil.org", "HTTPS://A.EXAMPLE.COM"} {
		ctx := corsReq(t, mw, breeze.GET, origin)
		if got := ctx.GetHeader("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("origin %q was allowed: %q", origin, got)
		}
		if got := ctx.GetHeader("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("origin %q got the credentials header without being allowed: %q", origin, got)
		}
		if got := ctx.GetHeader("Vary"); got != "Origin" {
			t.Errorf("origin %q: Vary = %q — a cache must still be told the answer depends on Origin", origin, got)
		}
	}
	// A denied preflight is still answered, so the browser gets a definite no.
	if ctx := corsReq(t, mw, breeze.OPTIONS, "https://evil.example.org"); ctx.Res.Status != 204 ||
		ctx.GetHeader("Access-Control-Allow-Origin") != "" {
		t.Errorf("denied preflight: status %d, ACAO %q", ctx.Res.Status, ctx.GetHeader("Access-Control-Allow-Origin"))
	}
}

func TestCORSWildcardSubdomains(t *testing.T) {
	mw := CORSMiddleware(CORSOptions{AllowOrigins: "https://*.example.com, https://*.dev.example.org:8443, https://exact.example.net"})
	allowed := []string{
		"https://app.example.com",
		"https://a.b.example.com",
		"https://x-1.example.com",
		"https://pr-42.dev.example.org:8443",
		"https://exact.example.net",
	}
	denied := []string{
		"https://example.com",              // the bare domain is not a subdomain
		"http://app.example.com",           // another scheme
		"https://appexample.com",           // no dot before the suffix
		"https://app.example.com.evil.com", // the suffix is not at the end
		"https://evil.com/.example.com",    // ends the right way, is not a host
		"https://evil.com@x.example.com",   // userinfo trick
		"https://.example.com",             // empty label
		"https://a..example.com",           // empty label
		"https://app.example.com:8443",     // a port the pattern does not name
		"https://pr-42.dev.example.org",    // the pattern names a port
		"https://x y.example.com",
		"https://*.example.com",
	}
	for _, o := range allowed {
		if got := corsReq(t, mw, breeze.GET, o).GetHeader("Access-Control-Allow-Origin"); got != o {
			t.Errorf("%s should be allowed, Allow-Origin = %q", o, got)
		}
	}
	for _, o := range denied {
		if got := corsReq(t, mw, breeze.GET, o).GetHeader("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s must not be allowed, Allow-Origin = %q", o, got)
		}
	}
}

func TestCORSMalformedPatternsAllowNothing(t *testing.T) {
	for _, entry := range []string{"*.example.com", "https://*example.com", "https://a.*.example.com", "https://*.", "https://*./", "*://*.example.com"} {
		mw := CORSMiddleware(CORSOptions{AllowOrigins: entry + ", https://real.example.com"})
		for _, o := range []string{"https://x.example.com", "https://anything.org", "null"} {
			if got := corsReq(t, mw, breeze.GET, o).GetHeader("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("malformed entry %q allowed %s", entry, o)
			}
		}
		if got := corsReq(t, mw, breeze.GET, "https://real.example.com").GetHeader("Access-Control-Allow-Origin"); got != "https://real.example.com" {
			t.Errorf("a malformed entry %q spoiled the valid one beside it", entry)
		}
	}
}

func TestCORSAllowOriginFunc(t *testing.T) {
	var asked atomic.Int32
	opts := fullCORS
	opts.AllowOrigins = "https://listed.example.com"
	opts.AllowOriginFunc = func(origin string) bool {
		asked.Add(1)
		return strings.HasSuffix(origin, ".tenant.example.net")
	}
	mw := CORSMiddleware(opts)

	got := corsReq(t, mw, breeze.GET, "https://acme.tenant.example.net")
	if got.GetHeader("Access-Control-Allow-Origin") != "https://acme.tenant.example.net" || got.GetHeader("Vary") != "Origin" ||
		got.GetHeader("Access-Control-Allow-Credentials") != "true" {
		t.Errorf("function-allowed origin not served like a listed one: ACAO=%q Vary=%q",
			got.GetHeader("Access-Control-Allow-Origin"), got.GetHeader("Vary"))
	}
	if got.GetHeader("Access-Control-Allow-Methods") != "" {
		t.Error("a function-allowed ordinary response carries preflight-only headers")
	}
	pre := corsReq(t, mw, breeze.OPTIONS, "https://acme.tenant.example.net")
	if pre.GetHeader("Access-Control-Allow-Methods") != "GET,POST,PUT" || pre.GetHeader("Access-Control-Max-Age") != "600" {
		t.Error("a function-allowed preflight is missing its headers")
	}

	asked.Store(0)
	corsReq(t, mw, breeze.GET, "https://listed.example.com")
	if asked.Load() != 0 {
		t.Error("the function was asked about an origin the list already allowed")
	}
	if corsReq(t, mw, breeze.GET, "https://evil.example.org").GetHeader("Access-Control-Allow-Origin") != "" {
		t.Error("an origin the function refused was allowed")
	}
}

func TestCORSAllowOriginFuncAloneIsEnough(t *testing.T) {
	mw := CORSMiddleware(CORSOptions{AllowOriginFunc: func(o string) bool { return o == "https://only.example.com" }})
	if corsReq(t, mw, breeze.GET, "https://only.example.com").GetHeader("Access-Control-Allow-Origin") != "https://only.example.com" {
		t.Error("an AllowOriginFunc with no AllowOrigins did not allow its origin")
	}
}

func TestCORSStarInsideAListMatchesNothing(t *testing.T) {
	mw := CORSMiddleware(CORSOptions{AllowOrigins: "https://a.example.com, *"})
	if got := corsReq(t, mw, breeze.GET, "https://anything.example.org").GetHeader("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf(`"*" inside a list echoed an arbitrary origin: %q`, got)
	}
}

func TestCORSSingleOriginAndWildcardAreFixed(t *testing.T) {
	star := CORSMiddleware(CORSOptions{AllowOrigins: "*", AllowMethods: "GET"})
	ctx := corsReq(t, star, breeze.GET, "https://anyone.example.org")
	if ctx.GetHeader("Access-Control-Allow-Origin") != "*" || ctx.GetHeader("Vary") != "" {
		t.Errorf("wildcard: ACAO=%q Vary=%q, want * and no Vary", ctx.GetHeader("Access-Control-Allow-Origin"), ctx.GetHeader("Vary"))
	}
	// A fixed origin is sent whatever the request says: the browser does the refusing.
	one := CORSMiddleware(CORSOptions{AllowOrigins: " https://one.example.com "})
	if got := corsReq(t, one, breeze.GET, "https://other.example.org").GetHeader("Access-Control-Allow-Origin"); got != "https://one.example.com" {
		t.Errorf("single origin = %q (surrounding spaces must be trimmed)", got)
	}
}

func TestCORSWithNoOriginsSendsNoAllowOrigin(t *testing.T) {
	mw := CORSMiddleware(CORSOptions{AllowMethods: "GET,POST", MaxAge: "60"})
	ctx := corsReq(t, mw, breeze.GET, "https://x.example.org")
	if got := ctx.GetHeader("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q with nothing configured", got)
	}
	pre := corsReq(t, mw, breeze.OPTIONS, "https://x.example.org")
	if pre.Res.Status != 204 || pre.GetHeader("Access-Control-Allow-Methods") != "GET,POST" {
		t.Errorf("an unconfigured-origin preflight: status %d, methods %q", pre.Res.Status, pre.GetHeader("Access-Control-Allow-Methods"))
	}
}

func TestCORSKeepsAnExistingVary(t *testing.T) {
	opts := fullCORS
	opts.AllowOrigins = "https://a.example.com"
	opts.AllowOriginFunc = func(o string) bool { return o == "https://dyn.example.com" }
	mw := CORSMiddleware(opts)

	// A handler that already varies on something else, with an origin decided per request.
	ctx := breeze.NewContext(breeze.GET, "/x")
	ctx.Req.Header["origin"] = "https://dyn.example.com"
	ctx.SetHeader("Vary", "Accept-Language")
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(*breeze.Context) error { return nil })
	_ = ctx.Next()
	if got := ctx.GetHeader("Vary"); got != "Accept-Language, Origin" {
		t.Fatalf("Vary = %q, want the earlier field kept and Origin added", got)
	}
}

func TestCORSRunsTheHandlerOnlyForNonOptions(t *testing.T) {
	var ran atomic.Int32
	mw := CORSMiddleware(fullCORS)
	handler := func(c *breeze.Context) error { ran.Add(1); return c.WriteString("ok") }
	for _, m := range []breeze.Method{breeze.GET, breeze.POST, breeze.OPTIONS} {
		_, _ = serve(mw, m, "/x", map[string]string{"origin": "https://app.example.com"}, handler)
	}
	if ran.Load() != 2 {
		t.Fatalf("handler ran %d times for GET, POST, OPTIONS; want 2", ran.Load())
	}
}

func TestCORSProbeFlagsConfigurationsThatDoNothing(t *testing.T) {
	CORSMiddleware(CORSOptions{AllowOrigins: "https://a.example.com, *, *.bad.example.com, https://*.ok.example.com"})
	notes := strings.Join(corsProbe().Notes, "\n")
	for _, want := range []string{`"*" inside a list`, "*.bad.example.com"} {
		if !strings.Contains(notes, want) {
			t.Errorf("probe notes do not mention %q:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "https://*.ok.example.com") {
		t.Errorf("a valid wildcard-subdomain entry was reported as unusable:\n%s", notes)
	}

	CORSMiddleware(CORSOptions{AllowOrigins: "*", AllowCredentials: "true"})
	if rep := corsProbe(); rep.Status != diag.StatusDegraded {
		t.Errorf("wildcard with credentials should still be degraded, got %v", rep.Status)
	}
}

func TestCORSPatternMatcher(t *testing.T) {
	p, ok := parseCORSPattern("https://*.example.com")
	if !ok || p.scheme != "https://" || p.suffix != ".example.com" {
		t.Fatalf("parse = %+v, %v", p, ok)
	}
	if _, ok := parseCORSPattern("https://*.com/"); ok {
		t.Error("a pattern with a path was accepted")
	}
	if !p.matches("https://a.example.com") || p.matches("https://example.com") || p.matches("https://.example.com") {
		t.Error("matcher disagrees with the documented rules")
	}
}
