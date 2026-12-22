package middleware

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nelthaarion/breeze/v2"
)

// oldCookieValue is the implementation cookieValue replaced, kept as the reference the new
// one must agree with on every header.
func oldCookieValue(header, name string) string {
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, name+"=") {
			return part[len(name)+1:]
		}
	}
	return ""
}

func TestCookieValueAgreesWithTheSplitImplementation(t *testing.T) {
	headers := []string{
		"", ";", ";;", "breeze_locale=da", " breeze_locale=da ", "a=1; breeze_locale=da; b=2",
		"a=1;breeze_locale=da", "xbreeze_locale=da; breeze_locale=en", "breeze_locale=; breeze_locale=da",
		"breeze_locale", "breeze_locale;", "breeze_locale =da", "BREEZE_LOCALE=da", "breeze_locale=da;breeze_locale=en",
		"a=1;\tbreeze_locale=da\t", "breeze_locale=\"da\"", "breeze_locale==da", "x=breeze_locale=da",
		"breeze_locale_extra=da; breeze_locale=en", "a=1; b=2; c=3", "\u00a0breeze_locale=da", "breeze_locale=d\u00e5",
	}
	for _, h := range headers {
		if got, want := cookieValue(h, LocaleCookieName), oldCookieValue(h, LocaleCookieName); got != want {
			t.Errorf("cookieValue(%q) = %q, the Split version says %q", h, got, want)
		}
	}
}

func TestCookieValueDoesNotAllocate(t *testing.T) {
	h := "session=abcdef0123456789; theme=dark; breeze_locale=da; tracking=1"
	if n := testing.AllocsPerRun(1000, func() { _ = cookieValue(h, LocaleCookieName) }); n != 0 {
		t.Fatalf("cookieValue allocates %v times per call", n)
	}
}

// localeFixture writes locale files and loads them.
func localeFixture(t *testing.T, locales ...string) (*breeze.I18n, string) {
	t.Helper()
	dir := t.TempDir()
	for _, l := range locales {
		if err := os.WriteFile(filepath.Join(dir, l+".json"), []byte(`{"hello":"`+l+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	i18n, err := breeze.NewI18n(breeze.I18nConfig{Dir: dir, DefaultLocale: locales[0], Fallback: true})
	if err != nil {
		t.Fatal(err)
	}
	return i18n, dir
}

func localeRun(t *testing.T, mw breeze.HandlerFunc, hdr map[string]string, query url.Values, handler breeze.HandlerFunc) *breeze.Context {
	t.Helper()
	ctx := breeze.NewContext(breeze.GET, "/")
	for k, v := range hdr {
		ctx.Req.Header[k] = v
	}
	ctx.Req.Query = query
	if handler == nil {
		handler = func(c *breeze.Context) error { return c.WriteString("ok") }
	}
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, handler)
	if err := ctx.Next(); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestLocaleKeepsAHandlersContentLanguage(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	mw := LocaleMiddleware(i18n)
	ctx := localeRun(t, mw, map[string]string{"accept-language": "da"}, nil, func(c *breeze.Context) error {
		c.SetHeader("Content-Language", "de")
		return c.WriteString("ok")
	})
	if got := ctx.GetHeader("Content-Language"); got != "de" {
		t.Fatalf("Content-Language = %q: the handler's own value was overwritten", got)
	}
	ctx = localeRun(t, mw, map[string]string{"accept-language": "da"}, nil, nil)
	if got := ctx.GetHeader("Content-Language"); got != "da" {
		t.Fatalf("Content-Language = %q, want the negotiated locale when the handler said nothing", got)
	}
}

func TestLocaleVary(t *testing.T) {
	multi, _ := localeFixture(t, "en", "da")
	single, _ := localeFixture(t, "en")

	cases := []struct {
		name string
		mw   breeze.HandlerFunc
		hdr  map[string]string
		q    url.Values
		want string
	}{
		{"negotiated", LocaleMiddleware(multi), map[string]string{"accept-language": "da"}, nil, "Accept-Language, Cookie"},
		{"default", LocaleMiddleware(multi), nil, nil, "Accept-Language, Cookie"},
		{"cookie", LocaleMiddleware(multi), map[string]string{"cookie": "breeze_locale=da"}, nil, "Accept-Language, Cookie"},
		{"query is part of the URL", LocaleMiddleware(multi), nil, url.Values{"lang": {"da"}}, ""},
		{"one locale cannot vary", LocaleMiddleware(single), map[string]string{"accept-language": "en"}, nil, ""},
		{"no cookie, no Cookie in Vary", LocaleMiddlewareWith(multi, LocaleOptions{DisableCookie: true}), map[string]string{"accept-language": "da"}, nil, "Accept-Language"},
		{"Vary switched off", LocaleMiddlewareWith(multi, LocaleOptions{DisableVary: true}), map[string]string{"accept-language": "da"}, nil, ""},
	}
	for _, c := range cases {
		ctx := localeRun(t, c.mw, c.hdr, c.q, nil)
		if got := ctx.GetHeader("Vary"); got != c.want {
			t.Errorf("%s: Vary = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLocaleVaryKeepsEarlierFields(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	ctx := localeRun(t, LocaleMiddleware(i18n), map[string]string{"accept-language": "da"}, nil, func(c *breeze.Context) error {
		c.SetHeader("Vary", "Origin")
		return c.WriteString("ok")
	})
	if got := ctx.GetHeader("Vary"); got != "Origin, Accept-Language, Cookie" {
		t.Fatalf("Vary = %q", got)
	}
}

func TestLocaleCookiePersistence(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	mw := LocaleMiddleware(i18n)

	ctx := localeRun(t, mw, nil, url.Values{"lang": {"da"}}, nil)
	if got := ctx.GetHeader("Set-Cookie"); got != "breeze_locale=da; Path=/; Max-Age=31536000; SameSite=Lax" {
		t.Errorf("Set-Cookie = %q", got)
	}
	// Already stored: nothing to send.
	ctx = localeRun(t, mw, map[string]string{"cookie": "x=1; breeze_locale=da"}, url.Values{"lang": {"da"}}, nil)
	if got := ctx.GetHeader("Set-Cookie"); got != "" {
		t.Errorf("the cookie was re-sent although it already holds da: %q", got)
	}
	// Stored but different.
	ctx = localeRun(t, mw, map[string]string{"cookie": "breeze_locale=en"}, url.Values{"lang": {"da"}}, nil)
	if got := ctx.GetHeader("Set-Cookie"); !strings.HasPrefix(got, "breeze_locale=da;") {
		t.Errorf("a changed choice was not persisted: %q", got)
	}
}

func TestLocaleOptions(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	mw := LocaleMiddlewareWith(i18n, LocaleOptions{QueryParam: "l", CookieName: "lng", CookieMaxAge: 60, CookieSecure: true})

	ctx := localeRun(t, mw, nil, url.Values{"l": {"da"}}, nil)
	if got := ctx.GetHeader("Set-Cookie"); got != "lng=da; Path=/; Max-Age=60; SameSite=Lax; Secure" {
		t.Errorf("Set-Cookie = %q", got)
	}
	if got := ctx.Locale(); got != "da" {
		t.Errorf("custom query parameter ignored: locale %q", got)
	}
	if got := localeRun(t, mw, nil, url.Values{"lang": {"da"}}, nil).Locale(); got != "en" {
		t.Errorf("the default query parameter still selected a language: %q", got)
	}
	if got := localeRun(t, mw, map[string]string{"cookie": "lng=da"}, nil, nil).Locale(); got != "da" {
		t.Errorf("custom cookie name ignored: locale %q", got)
	}
	if got := localeRun(t, mw, map[string]string{"cookie": "breeze_locale=da"}, nil, nil).Locale(); got != "en" {
		t.Errorf("the default cookie name was still read: %q", got)
	}
}

func TestLocaleDisableCookie(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	mw := LocaleMiddlewareWith(i18n, LocaleOptions{DisableCookie: true})
	if got := localeRun(t, mw, map[string]string{"cookie": "breeze_locale=da"}, nil, nil).Locale(); got != "en" {
		t.Errorf("a disabled cookie was read: locale %q", got)
	}
	ctx := localeRun(t, mw, nil, url.Values{"lang": {"da"}}, nil)
	if ctx.Locale() != "da" || ctx.GetHeader("Set-Cookie") != "" {
		t.Errorf("?lang= should still select but not persist: locale %q, Set-Cookie %q", ctx.Locale(), ctx.GetHeader("Set-Cookie"))
	}
}

var acceptLanguageCorpus = []string{
	"", "en", "da", "fr", "da, en;q=0.5", "fr, da;q=0.9, en;q=0.5", "en-US,en;q=0.9", "da-DK,da;q=0.9,en-US;q=0.8,en;q=0.7",
	"*", "fr, *;q=0.1", "de, fr;q=0.9", "EN-gb", "en;q=0", "da;q=0, en", "en;q=abc", "en;q=2", "  da  ,  en ;  q=0.5 ",
	"da;q=0.1, en;q=0.9", ";q=1", ",,,", "xx-yy-zz", "pt-BR,pt;q=0.9", "da;Q=0.1,en;q=0.2", "en;q=NaN, da",
}

func TestMemoisedNegotiationMatchesTheBundle(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	l := &localeResolver{i18n: i18n}
	for pass := 0; pass < 2; pass++ { // the second pass is answered from the memo
		for _, h := range acceptLanguageCorpus {
			if got, want := l.negotiate(l.snapshot(), h), i18n.NegotiateLocale(h); got != want {
				t.Errorf("pass %d: negotiate(%q) = %q, the bundle says %q", pass, h, got, want)
			}
		}
	}
}

func TestMemoisedNegotiationDoesNotAllocateOnceWarm(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	l := &localeResolver{i18n: i18n}
	h := "da-DK,da;q=0.9,en-US;q=0.8,en;q=0.7"
	l.negotiate(l.snapshot(), h)
	if n := testing.AllocsPerRun(1000, func() { l.negotiate(l.snapshot(), h) }); n != 0 {
		t.Fatalf("a repeated Accept-Language allocates %v times per request", n)
	}
}

func TestNegotiationMemoIsBounded(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	l := &localeResolver{i18n: i18n}
	for i := 0; i < memoMaxEntries*3; i++ {
		l.negotiate(l.snapshot(), fmt.Sprintf("x%d-y,da;q=0.5", i))
	}
	if n := len(l.memo.Load().byHeader); n > memoMaxEntries {
		t.Fatalf("memo holds %d entries, limit %d", n, memoMaxEntries)
	}
	long := "da;q=0.1," + strings.Repeat("x", memoMaxKey) + ";q=0.2"
	l2 := &localeResolver{i18n: i18n}
	if got, want := l2.negotiate(l2.snapshot(), long), i18n.NegotiateLocale(long); got != want {
		t.Fatalf("a long header negotiated to %q, want %q", got, want)
	}
	if len(l2.memo.Load().byHeader) != 0 {
		t.Fatal("a header longer than memoMaxKey was stored")
	}
}

func TestNegotiationMemoFollowsReloads(t *testing.T) {
	i18n, dir := localeFixture(t, "en", "da")
	l := &localeResolver{i18n: i18n}
	if got := l.negotiate(l.snapshot(), "de"); got != "" {
		t.Fatalf("de negotiated to %q before it exists", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "de.json"), []byte(`{"hello":"de"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := i18n.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := l.negotiate(l.snapshot(), "de"); got != "de" {
		t.Fatalf("after a reload added de, negotiate = %q: the memo served a stale answer", got)
	}
	if err := os.Remove(filepath.Join(dir, "de.json")); err != nil {
		t.Fatal(err)
	}
	_ = i18n.Reload()
	if got := l.negotiate(l.snapshot(), "de"); got != "" {
		t.Fatalf("after a reload removed de, negotiate = %q", got)
	}
}

func TestLocaleRegionalMatchFollowsReloads(t *testing.T) {
	bundle, dir := localeFixture(t, "en", "pt")
	mw := LocaleMiddleware(bundle)
	header := map[string]string{"accept-language": "PT-br, en;q=0.7"}
	check := func(want string) {
		t.Helper()
		ctx := localeRun(t, mw, header, nil, func(c *breeze.Context) error {
			return c.WriteString(c.T("hello"))
		})
		if got := ctx.GetHeader("Content-Language"); got != want {
			t.Errorf("Content-Language = %q, want %q", got, want)
		}
		if got := string(ctx.Res.Body); got != want {
			t.Errorf("translated body = %q, want %q", got, want)
		}
	}

	check("pt") // only the primary subtag is available
	regional := filepath.Join(dir, "pt-BR.json")
	if err := os.WriteFile(regional, []byte(`{"hello":"pt-BR"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := bundle.Reload(); err != nil {
		t.Fatal(err)
	}
	check("pt-BR")
	check("pt-BR") // same header served by the memo
	if err := os.Remove(regional); err != nil {
		t.Fatal(err)
	}
	if err := bundle.Reload(); err != nil {
		t.Fatal(err)
	}
	check("pt")
}

func TestLocaleMiddlewareIsRaceFreeUnderReloads(t *testing.T) {
	i18n, _ := localeFixture(t, "en", "da")
	mw := LocaleMiddleware(i18n)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				ctx := breeze.NewContext(breeze.GET, "/")
				ctx.Req.Header["accept-language"] = acceptLanguageCorpus[(g+i)%len(acceptLanguageCorpus)]
				ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { return nil })
				_ = ctx.Next()
				if g == 0 && i%50 == 0 {
					_ = i18n.Reload()
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestI18nGenerationCountsLoads(t *testing.T) {
	i18n, _ := localeFixture(t, "en")
	g := i18n.Generation()
	if g == 0 {
		t.Fatal("a freshly loaded bundle has generation 0")
	}
	if err := i18n.Reload(); err != nil {
		t.Fatal(err)
	}
	if i18n.Generation() != g+1 {
		t.Fatalf("generation = %d after a reload, want %d", i18n.Generation(), g+1)
	}
}
