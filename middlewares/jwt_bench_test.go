package middleware

// jwt_bench_test.go — the JWT middleware on a request with a valid bearer token.
//
// Run:
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkJWT' -benchmem -count 6

import (
	"testing"
	"time"

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
)

func benchJWT(b *testing.B, opts JWTOptions) {
	const secret = "an-access-secret-that-is-at-least-32-bytes-long"
	opts.AccessSecret = secret
	token, err := GenerateJWT(secret, jwtlib.MapClaims{"user_id": "42", "role": "admin", "tenant": "acme"}, time.Hour, nil)
	if err != nil {
		b.Fatal(err)
	}
	mw := JWTAuthMiddleware(opts)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx := breeze.NewContext(breeze.GET, "/api/me")
		ctx.Req.Header["authorization"] = "Bearer " + token
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { return c.WriteString("ok") })
		if err := ctx.Next(); err != nil {
			b.Fatal(err)
		}
		if ctx.Res.Status != 200 {
			b.Fatalf("status %d", ctx.Res.Status)
		}
	}
}

func BenchmarkJWTVerify(b *testing.B) { benchJWT(b, JWTOptions{}) }

func BenchmarkJWTVerifyWithRoles(b *testing.B) {
	benchJWT(b, JWTOptions{RequiredRoles: []string{"admin", "editor"}})
}

func BenchmarkJWTVerifyCached(b *testing.B) { benchJWT(b, JWTOptions{CacheSize: 1024}) }
