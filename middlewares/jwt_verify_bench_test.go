package middleware

// jwt_verify_bench_test.go — verification cost per algorithm, and an A/B against a
// golang-jwt parse of the same token with the same key.
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkJWTVerifyAlg|BenchmarkGolangJWTParse|BenchmarkJWTVerifyMiddleware|BenchmarkAPIKey|BenchmarkHMACSignature' -benchmem -count 10

import (
	"bytes"
	"testing"
	"time"

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
)

var benchAlgs = []struct{ alg, kid string }{
	{AlgEdDSA, "a-ed"}, {AlgES256, "a-ec"}, {AlgRS256, "a-rs"},
}

func benchClaims() jwtlib.MapClaims {
	c := baseClaims()
	c["exp"] = time.Now().Add(24 * time.Hour).Unix()
	c["iat"] = time.Now().Add(-time.Minute).Unix()
	return c
}

// BenchmarkJWTVerifyAlg is a full verification (no cache): header (cached after the
// first token), key lookup, signature, claims.
func BenchmarkJWTVerifyAlg(b *testing.B) {
	a, _ := keys(b)
	src, _ := NewStaticKeySource(a.verificationKeys("a")...)
	v, err := newAsymVerifier(&JWTVerifyOptions{Keys: src, Issuers: []string{"https://idp.example"}, Audiences: []string{"orders-api"}})
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range benchAlgs {
		tok := signTest(b, a, tc.alg, tc.kid, benchClaims())
		b.Run(tc.alg, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := v.verify(tok); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkGolangJWTParse is the baseline: golang-jwt with a pinned method, required
// exp, issuer and audience, MapClaims — what JWTAuthMiddleware does per request.
func BenchmarkGolangJWTParse(b *testing.B) {
	a, _ := keys(b)
	for _, tc := range benchAlgs {
		tok := signTest(b, a, tc.alg, tc.kid, benchClaims())
		var pub any
		switch tc.alg {
		case AlgEdDSA:
			pub = a.edPriv.Public()
		case AlgES256:
			pub = &a.ecPriv.PublicKey
		case AlgRS256:
			pub = &a.rsPriv.PublicKey
		}
		p := jwtlib.NewParser(jwtlib.WithValidMethods([]string{tc.alg}), jwtlib.WithExpirationRequired(),
			jwtlib.WithIssuer("https://idp.example"), jwtlib.WithAudience("orders-api"))
		kf := func(*jwtlib.Token) (any, error) { return pub, nil }
		b.Run(tc.alg, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				t, err := p.Parse(tok, kf)
				if err != nil || !t.Valid {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkJWTVerifyMiddleware runs the middleware on a request, uncached and with
// the verified-token cache (the steady state of a client that reuses its token).
func BenchmarkJWTVerifyMiddleware(b *testing.B) {
	a, _ := keys(b)
	src, _ := NewStaticKeySource(a.verificationKeys("a")...)
	for _, cached := range []bool{false, true} {
		for _, tc := range benchAlgs {
			name := tc.alg
			if cached {
				name += "/cached"
			}
			opts := JWTVerifyOptions{Keys: src, Audiences: []string{"orders-api"}}
			if cached {
				opts.CacheSize = 1024
			}
			mw := JWTVerifyMiddleware(opts)
			hdr := "Bearer " + signTest(b, a, tc.alg, tc.kid, benchClaims())
			ctx := breeze.NewContext(breeze.GET, "/orders")
			ctx.Req.Header["authorization"] = hdr
			chain := make([]breeze.HandlerFunc, 1, 2)
			chain[0] = mw
			last := func(*breeze.Context) error { return nil }
			b.Run(name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					ctx.SetMiddlewareChain(chain, last)
					_ = ctx.Next()
					if ctx.Principal() == nil {
						b.Fatal("not authenticated")
					}
					ctx.SetPrincipal(nil)
				}
			})
		}
	}
}

func BenchmarkAPIKeyAuth(b *testing.B) {
	a, _, key, _ := newAPIKeyFixture(b, APIKeyOptions{DisableThrottle: true})
	ctx := apiCtx(key, "")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := a.authenticate(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHMACSignatureVerify(b *testing.B) {
	v, _, secret := newHMACFixture(b, HMACSignatureOptions{Now: time.Now, MaxNonces: 1 << 22})
	body := bytes.Repeat([]byte("x"), 512)
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		h, _ := SignRequest("POST", "/hooks/orders?a=1", body, "partner-1", secret, time.Now())
		ctx := signedCtx(b, "POST", "/hooks/orders?a=1", body, h)
		b.StartTimer()
		if _, err := v.verify(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
