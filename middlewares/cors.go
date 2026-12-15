package middleware

import (
	"strings"

	"github.com/nelthaarion/breeze/v2"
)

// CORSOptions defines CORS headers.
type CORSOptions struct {
	// AllowOrigins is the origins allowed to read responses: a single origin
	// ("https://app.example.com"), "*" for any, or a comma-separated list. An entry
	// of the form "https://*.example.com" allows any subdomain (at any depth, never
	// the bare domain) over that scheme.
	//
	// With a list, the request's own origin is echoed back when it matches, and the
	// response carries "Vary: Origin" so a shared cache does not serve one origin's
	// answer to another. "*" is only meaningful on its own: inside a list it matches
	// nothing, because echoing back whatever origin asks is the classic CORS hole
	// and must be said by writing AllowOriginFunc, not implied by a punctuation mark.
	AllowOrigins string

	AllowMethods  string
	AllowHeaders  string
	ExposeHeaders string

	// AllowCredentials is "true" to let the page send and read cookies and
	// Authorization. Browsers refuse it together with AllowOrigins "*"; name the
	// origins instead.
	AllowCredentials string

	MaxAge string

	// AllowOriginFunc, when set, is asked about every origin AllowOrigins did not
	// allow, and may allow it: origins that live in a database, say. An allowed
	// origin is echoed back exactly as a listed one is. It is called on the request
	// path, so it must be fast and safe for concurrent use.
	AllowOriginFunc func(origin string) bool
}

// CORSMiddleware returns a HandlerFunc that applies CORS headers and answers
// preflights.
//
// Headers that only a preflight response needs (Allow-Methods, Allow-Headers, Max-Age)
// are sent on the answer to OPTIONS and not on every response: the browser reads them
// only there, and on a small JSON API they were a third of the response's header bytes.
func CORSMiddleware(opts CORSOptions) breeze.HandlerFunc {
	corsInstalled.Store(true)
	corsConfig.Store(&opts)
	return newCORS(opts).handle
}

type corsMode uint8

const (
	// corsNone: no origin is allowed, so no Access-Control-Allow-Origin is sent.
	corsNone corsMode = iota
	// corsFixed: one origin (or "*"), the same on every response.
	corsFixed
	// corsList: the answer depends on the request's Origin.
	corsList
)

// corsBlock is one fixed set of response headers, rendered once at registration.
type corsBlock struct {
	block  []byte
	lookup map[string]string
}

func renderCORS(kv ...string) corsBlock {
	if len(kv) == 0 {
		return corsBlock{}
	}
	b, l := breeze.RenderStaticHeaders(kv...)
	return corsBlock{block: b, lookup: l}
}

// corsPair is what an origin gets: the headers for an ordinary response and for the
// answer to a preflight.
type corsPair struct{ simple, preflight corsBlock }

func (p corsPair) pick(preflight bool) corsBlock {
	if preflight {
		return p.preflight
	}
	return p.simple
}

type corsHandler struct {
	mode  corsMode
	fixed corsPair // corsNone and corsFixed

	// corsList. Origins named exactly have their headers rendered up front, so the
	// common case — a handful of known front ends — takes the same allocation-free
	// path a single origin does.
	listed   map[string]corsPair
	patterns []corsPattern
	allow    func(string) bool
	varyOnly corsBlock // an origin that is absent or not allowed: Vary: Origin and nothing else

	// Headers for the origins decided per request (patterns and AllowOriginFunc), whose
	// number is unbounded and so cannot be rendered ahead.
	simpleKV, preflightKV []string
}

func newCORS(opts CORSOptions) *corsHandler {
	c := &corsHandler{allow: opts.AllowOriginFunc}

	// Everything except Allow-Origin and Vary, which depend on the origin.
	var simple, preflight []string
	if opts.AllowCredentials != "" {
		simple = append(simple, "Access-Control-Allow-Credentials", opts.AllowCredentials)
		preflight = append(preflight, "Access-Control-Allow-Credentials", opts.AllowCredentials)
	}
	if opts.ExposeHeaders != "" {
		simple = append(simple, "Access-Control-Expose-Headers", opts.ExposeHeaders)
	}
	if opts.AllowMethods != "" {
		preflight = append(preflight, "Access-Control-Allow-Methods", opts.AllowMethods)
	}
	if opts.AllowHeaders != "" {
		preflight = append(preflight, "Access-Control-Allow-Headers", opts.AllowHeaders)
	}
	if opts.MaxAge != "" {
		preflight = append(preflight, "Access-Control-Max-Age", opts.MaxAge)
	}
	c.simpleKV, c.preflightKV = simple, preflight

	var exact []string
	for _, entry := range strings.Split(opts.AllowOrigins, ",") {
		entry = strings.TrimSpace(entry)
		switch {
		case entry == "":
		case strings.Contains(entry, "*") && entry != "*":
			if p, ok := parseCORSPattern(entry); ok {
				c.patterns = append(c.patterns, p)
			}
			// A malformed pattern allows nothing: failing closed is the safe way to
			// get a typo wrong, and the probe lists the entries it could not use.
		default:
			exact = append(exact, entry)
		}
	}

	with := func(prefix []string, rest []string) []string {
		return append(append([]string(nil), prefix...), rest...)
	}

	switch {
	case len(exact) == 0 && len(c.patterns) == 0 && c.allow == nil:
		c.mode = corsNone
		c.fixed = corsPair{simple: corsBlock{}, preflight: renderCORS(preflight...)}

	case len(exact) == 1 && len(c.patterns) == 0 && c.allow == nil && !strings.Contains(opts.AllowOrigins, ","):
		c.mode = corsFixed
		acao := []string{"Access-Control-Allow-Origin", exact[0]}
		c.fixed = corsPair{
			simple:    renderCORS(with(acao, simple)...),
			preflight: renderCORS(with(acao, preflight)...),
		}

	default:
		c.mode = corsList
		c.listed = make(map[string]corsPair, len(exact))
		for _, origin := range exact {
			head := []string{"Access-Control-Allow-Origin", origin, "Vary", "Origin"}
			c.listed[origin] = corsPair{
				simple:    renderCORS(with(head, simple)...),
				preflight: renderCORS(with(head, preflight)...),
			}
		}
		c.varyOnly = renderCORS("Vary", "Origin")
	}
	return c
}

func (c *corsHandler) handle(ctx *breeze.Context) error {
	// Every OPTIONS request is answered here, as this middleware always has: a
	// browser's preflight is one, and a router with no OPTIONS routes would 404 it.
	preflight := ctx.Req.Method == breeze.OPTIONS

	if c.mode == corsList {
		c.applyList(ctx, preflight)
	} else if b := c.fixed.pick(preflight); b.block != nil {
		ctx.SetHeaderStatic(b.block, b.lookup)
	}

	if preflight {
		corsCounter.Hit()
		ctx.Status(204)
		ctx.Abort()
		return nil
	}
	corsCounter.Miss()
	return ctx.Next()
}

func (c *corsHandler) applyList(ctx *breeze.Context, preflight bool) {
	origin := ctx.Req.Header["origin"]
	if origin != "" {
		if p, ok := c.listed[origin]; ok {
			b := p.pick(preflight)
			ctx.SetHeaderStatic(b.block, b.lookup)
			return
		}
		if c.dynamicallyAllowed(origin) {
			ctx.SetHeader("Access-Control-Allow-Origin", origin)
			addVary(ctx, "Origin")
			kv := c.simpleKV
			if preflight {
				kv = c.preflightKV
			}
			for i := 0; i+1 < len(kv); i += 2 {
				ctx.SetHeader(kv[i], kv[i+1])
			}
			return
		}
	}
	ctx.SetHeaderStatic(c.varyOnly.block, c.varyOnly.lookup)
}

func (c *corsHandler) dynamicallyAllowed(origin string) bool {
	for i := range c.patterns {
		if c.patterns[i].matches(origin) {
			return true
		}
	}
	return c.allow != nil && c.allow(origin)
}

// corsPattern is an AllowOrigins entry like "https://*.example.com": a scheme, and a
// host suffix (with the port, if the entry has one) that the origin must end with.
type corsPattern struct {
	scheme string // "https://"
	suffix string // ".example.com" or ".example.com:8443"
}

// parseCORSPattern accepts exactly one wildcard, as the first host label.
func parseCORSPattern(entry string) (corsPattern, bool) {
	i := strings.Index(entry, "://*.")
	if i <= 0 {
		return corsPattern{}, false
	}
	p := corsPattern{scheme: entry[:i+3], suffix: entry[i+4:]}
	if len(p.suffix) < 3 || strings.ContainsAny(p.suffix, "*/@?# \t") {
		return corsPattern{}, false
	}
	return p, true
}

// matches reports whether origin is the scheme, one or more dot-separated labels, and the
// suffix. The labels are checked character by character: the origin header is only
// trustworthy coming from a browser, and a pattern must not be satisfiable by a value
// such as "https://evil.com/.example.com" that merely ends the right way.
func (p corsPattern) matches(origin string) bool {
	if len(origin) <= len(p.scheme)+len(p.suffix) ||
		!strings.HasPrefix(origin, p.scheme) || !strings.HasSuffix(origin, p.suffix) {
		return false
	}
	labels := origin[len(p.scheme) : len(origin)-len(p.suffix)]
	prev := byte('.')
	for i := 0; i < len(labels); i++ {
		c := labels[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
		case c == '.':
			if prev == '.' {
				return false // an empty label
			}
		default:
			return false
		}
		prev = c
	}
	return prev != '.'
}
