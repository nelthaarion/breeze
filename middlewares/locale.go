package middleware

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nelthaarion/breeze/v2"
)

// LocaleCookieName is the cookie used to persist an explicit language choice.
const LocaleCookieName = "breeze_locale"

// LocaleOptions configures LocaleMiddlewareWith. The zero value is exactly
// LocaleMiddleware.
type LocaleOptions struct {
	// QueryParam is the query parameter that selects, and persists, a language.
	// Default "lang".
	QueryParam string

	// CookieName is the cookie that persists the choice. Default LocaleCookieName.
	CookieName string

	// CookieMaxAge is the cookie's lifetime in seconds. Default one year.
	CookieMaxAge int

	// CookieSecure adds the Secure attribute, so the cookie is only sent over HTTPS.
	// Set it when the site is served over HTTPS only; it cannot be inferred here,
	// because behind a TLS-terminating proxy the request this process sees is plain.
	CookieSecure bool

	// DisableCookie stops the middleware reading or writing the cookie, for an API
	// that selects the language per request (?lang= or Accept-Language) and has no use
	// for state in the client. It also keeps "Cookie" out of the Vary header.
	DisableCookie bool

	// DisableVary stops the middleware adding the Vary header described on
	// LocaleMiddleware. It saves a header on every response and one map write per
	// request, and it is only safe when no shared cache (a CDN, a reverse proxy) can
	// store the responses — which is also what the default security headers' no-store
	// already arranges.
	DisableVary bool
}

// LocaleMiddleware resolves the request locale and attaches it (and the
// bundle) to the context so templates and ctx.T translate correctly.
//
// Resolution order:
//  1. ?lang= query parameter — also persists the choice as a cookie, so a
//     plain <a href="?lang=da"> works as a language switcher
//  2. breeze_locale cookie
//  3. Accept-Language header (q-value aware, primary-subtag fallback)
//  4. the bundle's default locale
//
// A locale from steps 1–2 is only honored when it is actually loaded, so a
// forged cookie or query value cannot select a nonexistent language.
//
// The middleware sets Content-Language (and Set-Cookie when persisting)
// after ctx.Next(): handler body methods (JSON/HTML/WriteString) replace
// ctx.Res entirely, so headers set before the handler would be lost. A
// Content-Language the handler set itself is left alone.
//
// When the bundle has more than one locale the response also carries
// "Vary: Accept-Language, Cookie" (unless the locale came from the query string, which
// is part of the URL and so of any cache's key): the body depends on both, and a shared
// cache that was not told so would serve one visitor's language to the next.
// LocaleOptions.DisableVary turns this off.
func LocaleMiddleware(i18n *breeze.I18n) breeze.HandlerFunc {
	return LocaleMiddlewareWith(i18n, LocaleOptions{})
}

// LocaleMiddlewareWith is LocaleMiddleware with options.
func LocaleMiddlewareWith(i18n *breeze.I18n, opts LocaleOptions) breeze.HandlerFunc {
	localeInstalled.Store(true)
	l := &localeResolver{i18n: i18n, opts: opts}
	if l.opts.QueryParam == "" {
		l.opts.QueryParam = "lang"
	}
	if l.opts.CookieName == "" {
		l.opts.CookieName = LocaleCookieName
	}
	if l.opts.CookieMaxAge <= 0 {
		l.opts.CookieMaxAge = 31536000
	}
	l.varyFields = []string{"Accept-Language"}
	l.varyValue = "Accept-Language"
	if !l.opts.DisableCookie {
		l.varyFields = append(l.varyFields, "Cookie")
		l.varyValue += ", Cookie"
	}
	l.cookieAttrs = "; Path=/; Max-Age=" + strconv.Itoa(l.opts.CookieMaxAge) + "; SameSite=Lax"
	if l.opts.CookieSecure {
		l.cookieAttrs += "; Secure"
	}
	return l.handle
}

// localeSource is where a request's locale came from.
type localeSource uint8

const (
	fromDefault localeSource = iota // nothing in the request selected one
	fromQuery
	fromCookie
	fromHeader
)

type localeResolver struct {
	i18n        *breeze.I18n
	opts        LocaleOptions
	cookieAttrs string
	varyFields  []string // what the body depends on, for merging into an existing Vary
	varyValue   string   // the same, as one header value

	// memo remembers what Accept-Language values negotiate to. Browsers send the same
	// header on every request, and negotiating it — splitting, parsing the q-values,
	// lower-casing, sorting — costs several allocations, so the answer is computed once
	// per distinct header and reused until the locale files are reloaded.
	memo atomic.Pointer[localeMemo]
	mu   sync.Mutex // serialises inserts into memo
}

type localeMemo struct {
	gen      uint64            // I18n.Generation() this memo was built for
	multi    bool              // more than one locale is loaded
	byHeader map[string]string // Accept-Language value → locale ("" when none matched)
}

const (
	// memoMaxEntries bounds the distinct Accept-Language values remembered. The header
	// is the client's to choose, so an unbounded memo would be a way to make the server
	// hold arbitrary strings; real traffic has a few dozen distinct values.
	memoMaxEntries = 256
	// memoMaxKey is the longest header remembered; anything longer is negotiated each
	// time rather than stored.
	memoMaxKey = 256
)

func (l *localeResolver) handle(ctx *breeze.Context) error {
	locale := ""
	source := fromDefault

	if lang := ctx.Query(l.opts.QueryParam); lang != "" && l.i18n.HasLocale(lang) {
		locale, source = lang, fromQuery
	}

	if locale == "" && !l.opts.DisableCookie {
		if c := cookieValue(ctx.Req.Header["cookie"], l.opts.CookieName); c != "" && l.i18n.HasLocale(c) {
			locale, source = c, fromCookie
		}
	}

	memo := l.snapshot()
	if locale == "" {
		if locale = l.negotiate(memo, ctx.Req.Header["accept-language"]); locale != "" {
			source = fromHeader
		}
	}

	if locale == "" {
		locale = l.i18n.DefaultLocale()
	}

	// Hit means a locale was actually chosen from the request; miss means the
	// default was used because nothing in the request selected one. That is
	// the distinction someone debugging "why is everyone getting English"
	// needs, and it is invisible from the response.
	if source != fromDefault {
		localeCounter.Hit()
	} else {
		localeCounter.Miss()
	}

	ctx.SetLocale(locale)
	ctx.SetI18n(l.i18n)

	// Held, not returned: the Content-Language header below describes the
	// negotiated locale and belongs on an error response as much as a successful
	// one, so the header is set either way and the error goes on afterwards.
	err := ctx.Next()

	// A handler that serves a document in a particular language says so itself, and
	// that is more specific than the language the visitor's interface is in.
	if ctx.GetHeader("Content-Language") == "" {
		ctx.SetHeader("Content-Language", locale)
	}

	if source == fromQuery && !l.opts.DisableCookie {
		// Persist the choice, unless the cookie already says so: re-sending it on every
		// request that carries ?lang= buys nothing.
		if cookieValue(ctx.Req.Header["cookie"], l.opts.CookieName) != locale {
			ctx.SetHeader("Set-Cookie", l.opts.CookieName+"="+locale+l.cookieAttrs)
		}
	}

	// The body depends on the language, so say what it depended on. A locale chosen
	// by the query string is selected by the URL itself and needs no Vary.
	if memo.multi && source != fromQuery && !l.opts.DisableVary {
		if ctx.GetHeader("Vary") == "" {
			ctx.SetHeader("Vary", l.varyValue) // the usual case: one write, no string building
		} else {
			for _, f := range l.varyFields {
				addVary(ctx, f)
			}
		}
	}

	return err
}

// snapshot returns the memo for the locale files as they are now, building a fresh one
// if they were reloaded since the last request.
func (l *localeResolver) snapshot() *localeMemo {
	gen := l.i18n.Generation()
	if m := l.memo.Load(); m != nil && m.gen == gen {
		return m
	}
	fresh := &localeMemo{gen: gen, multi: len(l.i18n.Locales()) > 1, byHeader: map[string]string{}}
	l.mu.Lock()
	defer l.mu.Unlock()
	if m := l.memo.Load(); m != nil && m.gen == gen {
		return m // another request got there first
	}
	l.memo.Store(fresh)
	return fresh
}

// negotiate is I18n.NegotiateLocale with the answer remembered per header value.
func (l *localeResolver) negotiate(m *localeMemo, acceptLanguage string) string {
	if acceptLanguage == "" {
		return ""
	}
	if v, ok := m.byHeader[acceptLanguage]; ok {
		return v
	}
	locale := l.i18n.NegotiateLocale(acceptLanguage)
	if len(acceptLanguage) <= memoMaxKey {
		l.remember(m.gen, acceptLanguage, locale)
	}
	return locale
}

// remember adds one answer to the memo. The memo is replaced rather than modified, so
// readers need no lock: they hold a map nobody will write to again.
func (l *localeResolver) remember(gen uint64, header, locale string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur := l.memo.Load()
	if cur == nil || cur.gen != gen || len(cur.byHeader) >= memoMaxEntries {
		return
	}
	if _, ok := cur.byHeader[header]; ok {
		return
	}
	next := &localeMemo{gen: cur.gen, multi: cur.multi, byHeader: make(map[string]string, len(cur.byHeader)+1)}
	for k, v := range cur.byHeader {
		next.byHeader[k] = v
	}
	// The header is a view into the request's buffer, which is reused: keep a copy.
	next.byHeader[strings.Clone(header)] = locale
	l.memo.Store(next)
}

// cookieValue extracts a single cookie value from a raw Cookie header. It scans in
// place: the previous strings.Split cost an allocation on every request that carried a
// Cookie header, which is nearly all of them.
func cookieValue(header, name string) string {
	for len(header) > 0 {
		var part string
		if i := strings.IndexByte(header, ';'); i >= 0 {
			part, header = header[:i], header[i+1:]
		} else {
			part, header = header, ""
		}
		part = strings.TrimSpace(part)
		if len(part) > len(name) && part[len(name)] == '=' && part[:len(name)] == name {
			return part[len(name)+1:]
		}
	}
	return ""
}
