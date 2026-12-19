package middleware

// ratelimit_bench_test.go — the limiter hot path, existing NewRateLimiter (A) against
// CompositeRateLimit (B), on identical requests with a limit that never refuses.
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkLimiter' -benchmem -count 10

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

func limiterUnderTest(b *testing.B, which string) breeze.HandlerFunc {
	b.Helper()
	switch which {
	case "old":
		return NewRateLimiter(RateLimiterOptions{Requests: 1 << 30, Per: time.Hour})
	case "new":
		return CompositeRateLimit(CompositeRateLimitOptions{Limit: PerSecond(1e9, 1<<30)})
	}
	b.Fatal("unknown limiter")
	return nil
}

func limiterRun(mw breeze.HandlerFunc, ctx *breeze.Context, chain []breeze.HandlerFunc, last breeze.HandlerFunc) {
	chain[0] = mw
	ctx.SetMiddlewareChain(chain, last)
	_ = ctx.Next()
}

// BenchmarkLimiterSingleKey: one client, one goroutine.
func BenchmarkLimiterSingleKey(b *testing.B) {
	for _, which := range []string{"old", "new"} {
		b.Run(which, func(b *testing.B) {
			mw := limiterUnderTest(b, which)
			ctx := ctxFromIP("198.51.100.20")
			chain, last := make([]breeze.HandlerFunc, 1, 2), func(*breeze.Context) error { return nil }
			b.ReportAllocs()
			for b.Loop() {
				limiterRun(mw, ctx, chain, last)
			}
		})
	}
}

// BenchmarkLimiterParallel: every goroutine is its own client.
func BenchmarkLimiterParallel(b *testing.B) {
	for _, which := range []string{"old", "new"} {
		b.Run(which, func(b *testing.B) {
			mw := limiterUnderTest(b, which)
			var next atomic.Uint32
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				n := next.Add(1)
				ctx := ctxFromIP(net.IPv4(10, byte(n>>16), byte(n>>8), byte(n)).String())
				chain, last := make([]breeze.HandlerFunc, 1, 2), func(*breeze.Context) error { return nil }
				for pb.Next() {
					limiterRun(mw, ctx, chain, last)
				}
			})
		})
	}
}

// BenchmarkLimiterKeyChurn: every request is a client never seen before. The existing
// limiter refuses new clients once its map holds 100000 (fail-closed at capacity); the
// composite limiter evicts and keeps admitting.
func BenchmarkLimiterKeyChurn(b *testing.B) {
	for _, which := range []string{"old", "new"} {
		b.Run(which, func(b *testing.B) {
			mw := limiterUnderTest(b, which)
			conn := &rlConn{}
			addr := &net.TCPAddr{IP: make(net.IP, 16), Port: 1}
			addr.IP[0], addr.IP[1] = 0x20, 0x01
			conn.addr = addr
			ctx := breeze.NewContext(breeze.GET, "/api")
			ctx.Conn = conn
			chain, last := make([]breeze.HandlerFunc, 1, 2), func(*breeze.Context) error { return nil }
			i := uint32(0)
			b.ReportAllocs()
			for b.Loop() {
				i++
				// Vary the /64 so both limiters see a new client.
				addr.IP[4], addr.IP[5], addr.IP[6], addr.IP[7] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i)
				ctx.Res = nil
				limiterRun(mw, ctx, chain, last)
			}
		})
	}
}
