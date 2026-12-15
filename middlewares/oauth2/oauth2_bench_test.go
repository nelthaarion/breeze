package oauth2

// oauth2_bench_test.go — what an authenticated request costs: the session cookie is
// read, opened (AES-GCM) and decoded on every one.
//
// Run:
//
//	go test ./middlewares/oauth2/ -run XXX -bench . -benchmem -count 6

import (
	"strings"
	"testing"

	"github.com/nelthaarion/breeze/v2"
)

func benchSession(b *testing.B, mode SessionMode) {
	mp := newMockProvider(&testing.T{})
	defer mp.Close()
	t := &testing.T{}
	cfg := testConfig(t, mp, mode)

	loginCtx := newCtx("", nil)
	Login(cfg)(loginCtx)
	cb := newCtx("code=abc&state="+extractQuery(location(loginCtx), "state"), respCookies(loginCtx))
	Callback(cfg)(cb)
	cookies := respCookies(cb)
	var header strings.Builder
	header.WriteString("theme=dark; _ga=GA1.2.123456789.1700000000")
	for k, v := range cookies {
		header.WriteString("; " + k + "=" + v)
	}
	auth := Auth(cfg)
	ok := func(*breeze.Context) error { return nil }

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx := breeze.NewContext(breeze.GET, "/dashboard")
		ctx.Req.Header["cookie"] = header.String()
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{auth}, ok)
		if err := ctx.Next(); err != nil {
			b.Fatal(err)
		}
		if ctx.Res != nil && ctx.Res.Status >= 300 {
			b.Fatalf("status %d", ctx.Res.Status)
		}
	}
}

func BenchmarkAuthCookieSession(b *testing.B) { benchSession(b, SessionModeCookie) }
func BenchmarkAuthJWTSession(b *testing.B)    { benchSession(b, SessionModeJWT) }
