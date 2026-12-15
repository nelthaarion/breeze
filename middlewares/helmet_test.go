package middleware

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/nelthaarion/breeze/v2"
)

// permissionsPolicyOK is the shape of a Permissions-Policy value: a comma-separated
// list of "feature=(allowlist)" members, where the allowlist holds origins, `self`, or
// `*`, never the quoted keywords of the Feature-Policy header.
var permissionsPolicyOK = regexp.MustCompile(`^[a-z][a-z0-9-]*=(\*|\(([^()']*)\))(, [a-z][a-z0-9-]*=(\*|\(([^()']*)\)))*$`)

func headerOf(t *testing.T, mw breeze.HandlerFunc, name string) string {
	t.Helper()
	ctx, err := serve(mw, breeze.GET, "/x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ctx.GetHeader(name)
}

func TestDefaultPermissionsPolicyIsValidSyntax(t *testing.T) {
	got := headerOf(t, DefaultSecurityMiddleware(), "Permissions-Policy")
	if !permissionsPolicyOK.MatchString(got) {
		t.Fatalf("Permissions-Policy %q is not valid Permissions-Policy syntax; a browser would ignore it", got)
	}
	// The value this replaces, to prove the check can tell them apart.
	if permissionsPolicyOK.MatchString("geolocation 'none'; microphone 'none'; camera 'none'") {
		t.Fatal("the validity check accepts Feature-Policy syntax")
	}
}

func TestDefaultSecurityHeaders(t *testing.T) {
	mw := DefaultSecurityMiddleware()
	want := map[string]string{
		"Content-Security-Policy":      "default-src 'self'",
		"X-Frame-Options":              "DENY",
		"X-Content-Type-Options":       "nosniff",
		"Referrer-Policy":              "no-referrer",
		"Strict-Transport-Security":    "max-age=63072000; includeSubDomains; preload",
		"X-XSS-Protection":             "0",
		"Cross-Origin-Embedder-Policy": "require-corp",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "no-store, no-cache, must-revalidate",
	}
	for name, v := range want {
		if got := headerOf(t, mw, name); got != v {
			t.Errorf("%s = %q, want %q", name, got, v)
		}
	}
	// Obsolete, and not sent by default any more.
	for _, name := range []string{"Expect-CT", "X-Download-Options", "X-DNS-Prefetch-Control", "Origin-Agent-Cluster"} {
		if got := headerOf(t, mw, name); got != "" {
			t.Errorf("%s = %q by default, want it absent", name, got)
		}
	}
}

func TestFeaturePolicyStillWorksAsAnAlias(t *testing.T) {
	if got := headerOf(t, SecurityMiddleware(SecurityOptions{FeaturePolicy: "camera=()"}), "Permissions-Policy"); got != "camera=()" {
		t.Errorf("FeaturePolicy alone: Permissions-Policy = %q, want camera=()", got)
	}
	both := SecurityOptions{FeaturePolicy: "camera=()", PermissionsPolicy: "geolocation=(self)"}
	if got := headerOf(t, SecurityMiddleware(both), "Permissions-Policy"); got != "geolocation=(self)" {
		t.Errorf("both set: Permissions-Policy = %q, want the new field to win", got)
	}
}

func TestSecurityMiddlewareSendsExactlyWhatItIsGiven(t *testing.T) {
	mw := SecurityMiddleware(WithContentSecurityPolicy("default-src 'none'"))
	if got := headerOf(t, mw, "Content-Security-Policy"); got != "default-src 'none'" {
		t.Errorf("CSP = %q", got)
	}
	if got := headerOf(t, mw, "X-Frame-Options"); got != "" {
		t.Errorf("a header that was not configured was sent: X-Frame-Options = %q", got)
	}
}

func TestSecurityOffSuppressesAHeader(t *testing.T) {
	mw := SecurityMiddleware(SecurityOptions{XFrameOptions: SecurityOff, XContentTypeOptions: "nosniff"})
	if got := headerOf(t, mw, "X-Frame-Options"); got != "" {
		t.Errorf("X-Frame-Options = %q, want it absent", got)
	}
	if got := headerOf(t, mw, "X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
}

func TestMergeOverridesOnlyWhatIsNonEmpty(t *testing.T) {
	merged := DefaultSecurityOptions().Merge(
		WithContentSecurityPolicy("default-src 'self'; img-src *"),
		SecurityOptions{CrossOriginEmbedderPolicy: SecurityOff},
		SecurityOptions{}, // an empty override changes nothing
		WithXFrameOptions("SAMEORIGIN"),
	)
	def := DefaultSecurityOptions()
	if merged.ContentSecurityPolicy != "default-src 'self'; img-src *" || merged.XFrameOptions != "SAMEORIGIN" ||
		merged.CrossOriginEmbedderPolicy != SecurityOff {
		t.Fatalf("overrides not applied: %+v", merged)
	}
	if merged.ReferrerPolicy != def.ReferrerPolicy || merged.StrictTransportSecurity != def.StrictTransportSecurity ||
		merged.PermissionsPolicy != def.PermissionsPolicy || merged.CacheControl != def.CacheControl {
		t.Fatalf("a default was lost in the merge: %+v", merged)
	}
	// Merge must not modify its receiver.
	if def.ContentSecurityPolicy != "default-src 'self'" {
		t.Fatalf("Merge changed the defaults it started from: %+v", def)
	}
}

func TestMergeLaterOverridesWin(t *testing.T) {
	m := SecurityOptions{}.Merge(WithReferrerPolicy("origin"), WithReferrerPolicy("same-origin"))
	if m.ReferrerPolicy != "same-origin" {
		t.Fatalf("ReferrerPolicy = %q, want the last override", m.ReferrerPolicy)
	}
}

func TestMergeFoldsFeaturePolicyOnBothSides(t *testing.T) {
	m := SecurityOptions{FeaturePolicy: "camera=()"}.Merge(SecurityOptions{FeaturePolicy: "microphone=()"})
	if m.PermissionsPolicy != "microphone=()" || m.FeaturePolicy != "" {
		t.Fatalf("got %+v", m)
	}
	if m = DefaultSecurityOptions().Merge(SecurityOptions{FeaturePolicy: "camera=(self)"}); m.PermissionsPolicy != "camera=(self)" {
		t.Fatalf("a FeaturePolicy override did not replace the default Permissions-Policy: %+v", m)
	}
}

func TestDefaultSecurityMiddlewareWithKeepsTheRest(t *testing.T) {
	mw := DefaultSecurityMiddlewareWith(
		WithContentSecurityPolicy("default-src 'self'; img-src *"),
		WithXFrameOptions("SAMEORIGIN"),
		WithCacheControl("public, max-age=60"),
	)
	checks := map[string]string{
		"Content-Security-Policy": "default-src 'self'; img-src *",
		"X-Frame-Options":         "SAMEORIGIN",
		"Cache-Control":           "public, max-age=60",
		"X-Content-Type-Options":  "nosniff", // untouched default
		"Referrer-Policy":         "no-referrer",
	}
	for name, want := range checks {
		if got := headerOf(t, mw, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestEveryOptionHasAHeader(t *testing.T) {
	// The table that builds the response and merges option sets must cover every
	// field: a field added to the struct and forgotten in the table would be silently
	// ignored. FeaturePolicy is the one deliberate exception, folded into
	// PermissionsPolicy.
	if got, want := reflect.TypeOf(SecurityOptions{}).NumField(), len(securityHeaders)+1; got != want {
		t.Fatalf("SecurityOptions has %d fields but securityHeaders lists %d headers (+1 for FeaturePolicy)", got, len(securityHeaders))
	}
	var o SecurityOptions
	seen := map[*string]bool{}
	for _, h := range securityHeaders {
		p := h.field(&o)
		if seen[p] {
			t.Fatalf("two headers share a field: %s", h.name)
		}
		seen[p] = true
	}
}

func TestOptionalHeadersWhenAsked(t *testing.T) {
	mw := SecurityMiddleware(SecurityOptions{
		XDNSPrefetchControl: "off", XPermittedCrossDomainPolicies: "none",
		OriginAgentCluster: "?1", XDownloadOptions: "noopen",
	})
	for name, want := range map[string]string{
		"X-DNS-Prefetch-Control":            "off",
		"X-Permitted-Cross-Domain-Policies": "none",
		"Origin-Agent-Cluster":              "?1",
		"X-Download-Options":                "noopen",
	} {
		if got := headerOf(t, mw, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestSecurityProbeFlagsValuesThatDoNothing(t *testing.T) {
	SecurityMiddleware(SecurityOptions{
		PermissionsPolicy: "geolocation 'none'; camera 'none'", // Feature-Policy syntax
		XXSSProtection:    "1; mode=block",
		ExpectCT:          "max-age=86400, enforce",
		XFrameOptions:     "DENY", ContentSecurityPolicy: "default-src 'self'",
		StrictTransportSecurity: "max-age=1", XContentTypeOptions: "nosniff",
	})
	notes := strings.Join(securityProbe().Notes, "\n")
	for _, want := range []string{"Feature-Policy syntax", "X-XSS-Protection", "Expect-CT"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the probe did not mention %q:\n%s", want, notes)
		}
	}

	DefaultSecurityMiddleware()
	for _, n := range securityProbe().Notes {
		if strings.Contains(n, "Feature-Policy") || strings.Contains(n, "X-XSS-Protection") || strings.Contains(n, "Expect-CT") {
			t.Errorf("the default configuration was flagged: %s", n)
		}
	}
}
