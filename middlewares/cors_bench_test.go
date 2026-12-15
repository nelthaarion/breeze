package middleware

// cors_bench_test.go — CORS with an Origin header present, which is the only case the
// per-origin work in the middleware shows up in.
//
// Run:
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkCORS' -benchmem -count 6

import (
	"testing"

	"github.com/nelthaarion/breeze/v2"
)

func benchCORS(b *testing.B, opts CORSOptions, method breeze.Method, origin string) {
	mw := CORSMiddleware(opts)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx := breeze.NewContext(method, "/api/users")
		ctx.Req.Header["origin"] = origin
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error {
			return c.WriteString("ok")
		})
		if err := ctx.Next(); err != nil {
			b.Fatal(err)
		}
	}
}

var benchCORSOpts = CORSOptions{
	AllowOrigins:     "https://a.example.com, https://b.example.com, https://c.example.com",
	AllowMethods:     "GET,POST,PUT,DELETE",
	AllowHeaders:     "Content-Type,Authorization",
	ExposeHeaders:    "X-Request-Id",
	AllowCredentials: "true",
	MaxAge:           "600",
}

func BenchmarkCORSListAllowed(b *testing.B) {
	benchCORS(b, benchCORSOpts, breeze.GET, "https://b.example.com")
}

func BenchmarkCORSListDenied(b *testing.B) {
	benchCORS(b, benchCORSOpts, breeze.GET, "https://evil.example.org")
}

func BenchmarkCORSListPreflight(b *testing.B) {
	benchCORS(b, benchCORSOpts, breeze.OPTIONS, "https://b.example.com")
}

func BenchmarkCORSSingleOrigin(b *testing.B) {
	o := benchCORSOpts
	o.AllowOrigins = "https://a.example.com"
	benchCORS(b, o, breeze.GET, "https://a.example.com")
}
