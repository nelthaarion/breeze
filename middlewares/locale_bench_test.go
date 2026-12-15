package middleware

// locale_bench_test.go — the locale middleware on the request a browser actually sends:
// a Cookie header full of other cookies and an Accept-Language header.
//
// Run:
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkLocale' -benchmem -count 6

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nelthaarion/breeze/v2"
)

func benchLocale(b *testing.B, headers map[string]string) {
	dir := b.TempDir()
	for _, l := range []string{"en", "da", "de"} {
		if err := os.WriteFile(filepath.Join(dir, l+".json"), []byte(`{"hello":"`+l+`"}`), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	i18n, err := breeze.NewI18n(breeze.I18nConfig{Dir: dir, DefaultLocale: "en", Fallback: true})
	if err != nil {
		b.Fatal(err)
	}
	mw := LocaleMiddleware(i18n)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx := breeze.NewContext(breeze.GET, "/")
		for k, v := range headers {
			ctx.Req.Header[k] = v
		}
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { return c.WriteString("ok") })
		if err := ctx.Next(); err != nil {
			b.Fatal(err)
		}
	}
}

// A visitor who has never switched language: no locale cookie, Accept-Language decides.
func BenchmarkLocaleBrowserAcceptLanguage(b *testing.B) {
	benchLocale(b, map[string]string{
		"cookie":          "session=0123456789abcdef; theme=dark; _ga=GA1.2.1234567890.1700000000",
		"accept-language": "da-DK,da;q=0.9,en-US;q=0.8,en;q=0.7",
	})
}

// A visitor who has: the cookie decides.
func BenchmarkLocaleBrowserCookie(b *testing.B) {
	benchLocale(b, map[string]string{
		"cookie":          "session=0123456789abcdef; breeze_locale=da; theme=dark",
		"accept-language": "en-US,en;q=0.9",
	})
}

// An API client with nothing to go on.
func BenchmarkLocaleNoSignals(b *testing.B) { benchLocale(b, nil) }
