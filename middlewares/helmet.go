package middleware

import (
	"github.com/nelthaarion/breeze/v2"
)

// SecurityOptions defines configurable HTTP security headers. An empty field means the
// header is not sent; the value SecurityOff means the same and exists for Merge, where an
// empty field means "leave as it was".
type SecurityOptions struct {
	ContentSecurityPolicy   string
	XFrameOptions           string
	XContentTypeOptions     string
	ReferrerPolicy          string
	StrictTransportSecurity string

	// PermissionsPolicy is the Permissions-Policy header. Its syntax is a structured
	// header, "geolocation=(), camera=(self)" — not the "geolocation 'none'" of the
	// Feature-Policy header it replaced. A browser that cannot parse the value ignores
	// the whole header, so an old-syntax value protects nothing.
	PermissionsPolicy string

	// FeaturePolicy is the old name of PermissionsPolicy, kept so existing code keeps
	// compiling and keeps sending the same header: it is sent as Permissions-Policy,
	// and only when PermissionsPolicy is empty.
	//
	// Deprecated: use PermissionsPolicy. Note that its value must be in
	// Permissions-Policy syntax, not the Feature-Policy syntax the name suggests.
	FeaturePolicy string

	// XXSSProtection is X-XSS-Protection. Modern guidance is "0": the browser XSS
	// auditors this header controlled were removed because they could themselves be
	// abused to leak data or break pages, and the header only matters to browsers old
	// enough to have one. "1; mode=block" still works as a value for those who want it.
	XXSSProtection string

	// ExpectCT is Expect-CT. Certificate Transparency is enforced by browsers now and
	// the header has been ignored since 2022; it is no longer in the defaults.
	ExpectCT string

	CrossOriginEmbedderPolicy string
	CrossOriginOpenerPolicy   string
	CrossOriginResourcePolicy string
	CacheControl              string

	// The headers below are not in the defaults: they are cheap, but each adds bytes
	// to every response, and none changes what a current browser does with a typical
	// application.

	// XDNSPrefetchControl is X-DNS-Prefetch-Control ("off" stops the browser resolving
	// the hosts of links on the page ahead of a click).
	XDNSPrefetchControl string
	// XPermittedCrossDomainPolicies is X-Permitted-Cross-Domain-Policies ("none" tells
	// Flash and PDF readers not to load cross-domain policy files from the site).
	XPermittedCrossDomainPolicies string
	// OriginAgentCluster is Origin-Agent-Cluster ("?1" asks the browser to keep the
	// origin in its own process-level agent cluster).
	OriginAgentCluster string
	// XDownloadOptions is X-Download-Options ("noopen"; Internet Explorer only).
	XDownloadOptions string
}

// SecurityOff is the value that, in a SecurityOptions field passed to Merge, removes
// that header from the result. No header has the single character "-" as a real value.
const SecurityOff = "-"

// securityHeaders lists every header SecurityOptions can set, in the order they are
// written. It is the one place that ties a field to its header name, so building the
// response block and merging option sets cannot drift apart.
var securityHeaders = [...]struct {
	name  string
	field func(*SecurityOptions) *string
}{
	{"Content-Security-Policy", func(o *SecurityOptions) *string { return &o.ContentSecurityPolicy }},
	{"X-Frame-Options", func(o *SecurityOptions) *string { return &o.XFrameOptions }},
	{"X-Content-Type-Options", func(o *SecurityOptions) *string { return &o.XContentTypeOptions }},
	{"Referrer-Policy", func(o *SecurityOptions) *string { return &o.ReferrerPolicy }},
	{"Strict-Transport-Security", func(o *SecurityOptions) *string { return &o.StrictTransportSecurity }},
	{"Permissions-Policy", func(o *SecurityOptions) *string { return &o.PermissionsPolicy }},
	{"X-XSS-Protection", func(o *SecurityOptions) *string { return &o.XXSSProtection }},
	{"Expect-CT", func(o *SecurityOptions) *string { return &o.ExpectCT }},
	{"Cross-Origin-Embedder-Policy", func(o *SecurityOptions) *string { return &o.CrossOriginEmbedderPolicy }},
	{"Cross-Origin-Opener-Policy", func(o *SecurityOptions) *string { return &o.CrossOriginOpenerPolicy }},
	{"Cross-Origin-Resource-Policy", func(o *SecurityOptions) *string { return &o.CrossOriginResourcePolicy }},
	{"Cache-Control", func(o *SecurityOptions) *string { return &o.CacheControl }},
	{"X-DNS-Prefetch-Control", func(o *SecurityOptions) *string { return &o.XDNSPrefetchControl }},
	{"X-Permitted-Cross-Domain-Policies", func(o *SecurityOptions) *string { return &o.XPermittedCrossDomainPolicies }},
	{"Origin-Agent-Cluster", func(o *SecurityOptions) *string { return &o.OriginAgentCluster }},
	{"X-Download-Options", func(o *SecurityOptions) *string { return &o.XDownloadOptions }},
}

// normalized folds the deprecated FeaturePolicy into PermissionsPolicy.
func (o SecurityOptions) normalized() SecurityOptions {
	if o.PermissionsPolicy == "" {
		o.PermissionsPolicy = o.FeaturePolicy
	}
	o.FeaturePolicy = ""
	return o
}

// Merge returns o with every non-empty field of each override applied on top, in
// order. An empty override field leaves the value alone; SecurityOff removes the header.
//
//	opts := middleware.DefaultSecurityOptions().Merge(
//	    middleware.WithContentSecurityPolicy("default-src 'self'; img-src *"),
//	    middleware.SecurityOptions{CrossOriginEmbedderPolicy: middleware.SecurityOff},
//	)
func (o SecurityOptions) Merge(overrides ...SecurityOptions) SecurityOptions {
	out := o.normalized()
	for _, ov := range overrides {
		ov = ov.normalized()
		for _, h := range securityHeaders {
			if v := *h.field(&ov); v != "" {
				*h.field(&out) = v
			}
		}
	}
	return out
}

// SecurityMiddleware returns a Breeze HandlerFunc that applies security headers.
//
// It sends exactly the headers opts names. To start from the defaults and change some,
// use DefaultSecurityMiddlewareWith or DefaultSecurityOptions().Merge(...).
func SecurityMiddleware(opts SecurityOptions) breeze.HandlerFunc {
	opts = opts.normalized()
	securityInstalled.Store(true)
	securityConfig.Store(&opts)

	// The security header set is fixed at registration, so its wire block and
	// lookup map are rendered once and replayed on every request. That keeps a
	// security-instrumented response on the serializer's allocation-free fast
	// path instead of building and ranging a twelve-entry map per request (see
	// Context.SetHeaderStatic for the measurement).
	var kv []string
	for _, h := range securityHeaders {
		if v := *h.field(&opts); v != "" && v != SecurityOff {
			kv = append(kv, h.name, v)
		}
	}
	block, lookup := breeze.RenderStaticHeaders(kv...)

	return func(ctx *breeze.Context) error {
		ctx.SetHeaderStatic(block, lookup)
		securityCounter.Hit()
		return ctx.Next()
	}
}

// DefaultSecurityOptions returns the header set DefaultSecurityMiddleware applies: the
// starting point for Merge.
func DefaultSecurityOptions() SecurityOptions {
	return SecurityOptions{
		ContentSecurityPolicy:   "default-src 'self'",
		XFrameOptions:           "DENY",
		XContentTypeOptions:     "nosniff",
		ReferrerPolicy:          "no-referrer",
		StrictTransportSecurity: "max-age=63072000; includeSubDomains; preload",
		// Permissions-Policy syntax. This used to be "geolocation 'none'; microphone
		// 'none'; camera 'none'", which is the Feature-Policy syntax: browsers could not
		// parse it as a Permissions-Policy and ignored the header.
		PermissionsPolicy: "geolocation=(), microphone=(), camera=()",
		// "0", not "1; mode=block": see SecurityOptions.XXSSProtection.
		XXSSProtection:            "0",
		CrossOriginEmbedderPolicy: "require-corp",
		CrossOriginOpenerPolicy:   "same-origin",
		CrossOriginResourcePolicy: "same-origin",
		CacheControl:              "no-store, no-cache, must-revalidate",
	}
}

// DefaultSecurityMiddleware returns a middleware with safe default headers
func DefaultSecurityMiddleware() breeze.HandlerFunc {
	return SecurityMiddleware(DefaultSecurityOptions())
}

// DefaultSecurityMiddlewareWith is DefaultSecurityMiddleware with some headers changed:
// the defaults, with each override merged on top (see SecurityOptions.Merge).
//
//	router.Use(middleware.DefaultSecurityMiddlewareWith(
//	    middleware.WithContentSecurityPolicy("default-src 'self'; img-src *"),
//	))
func DefaultSecurityMiddlewareWith(overrides ...SecurityOptions) breeze.HandlerFunc {
	return SecurityMiddleware(DefaultSecurityOptions().Merge(overrides...))
}

// Modifiable headers helper functions. Each returns a SecurityOptions with only one
// header set, to be passed to DefaultSecurityMiddlewareWith or Merge.

// WithContentSecurityPolicy returns a SecurityOptions with only the
// Content-Security-Policy header set, for merging with the defaults.
func WithContentSecurityPolicy(csp string) SecurityOptions {
	return SecurityOptions{ContentSecurityPolicy: csp}
}

func WithXFrameOptions(option string) SecurityOptions {
	return SecurityOptions{XFrameOptions: option}
}

func WithReferrerPolicy(policy string) SecurityOptions {
	return SecurityOptions{ReferrerPolicy: policy}
}

// WithPermissionsPolicy returns a SecurityOptions with only Permissions-Policy set.
func WithPermissionsPolicy(policy string) SecurityOptions {
	return SecurityOptions{PermissionsPolicy: policy}
}

// WithStrictTransportSecurity returns a SecurityOptions with only
// Strict-Transport-Security set.
func WithStrictTransportSecurity(value string) SecurityOptions {
	return SecurityOptions{StrictTransportSecurity: value}
}

// WithCacheControl returns a SecurityOptions with only the Cache-Control header the
// middleware sets on every response set. The default is "no-store, no-cache,
// must-revalidate", which is right for an API and wrong for static assets.
func WithCacheControl(value string) SecurityOptions {
	return SecurityOptions{CacheControl: value}
}
