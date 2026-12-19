package middleware

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/gnetplus/v2"
)

// rlConn is a gnet connection double: OnTraffic reads its input and writes its output.
type rlConn struct {
	gnetplus.Conn
	in   []byte
	out  bytes.Buffer
	ctx  any
	addr net.Addr
}

func (c *rlConn) Next(int) ([]byte, error)    { b := c.in; c.in = nil; return b, nil }
func (c *rlConn) Write(b []byte) (int, error) { return c.out.Write(b) }
func (c *rlConn) Context() any                { return c.ctx }
func (c *rlConn) SetContext(v any)            { c.ctx = v }
func (c *rlConn) RemoteAddr() net.Addr        { return c.addr }
func (c *rlConn) Fd() int                     { return 7 }

func ctxFromIP(ip string) *breeze.Context {
	ctx := breeze.NewContext(breeze.GET, "/api")
	ctx.Conn = &rlConn{addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}}
	return ctx
}

func withPrincipal(ctx *breeze.Context, subject, tenant string) *breeze.Context {
	ctx.SetPrincipal(&Principal{Method: AuthMethodAPIKey, Subject: subject, Tenant: tenant})
	return ctx
}

func TestCompositeLimiterIPAndTenantWithRefund(t *testing.T) {
	clock := newFakeClock(fixedNow)
	l, err := NewCompositeRateLimiter(CompositeRateLimitOptions{
		Keys: []KeySpec{
			KeyClientIP().WithLimit(PerSecond(1, 10)),
			KeyTenant().WithLimit(PerSecond(1, 3)),
		},
		Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := func() *breeze.Context { return withPrincipal(ctxFromIP("198.51.100.7"), "u1", "acme") }
	for i := 0; i < 3; i++ {
		if d := l.Allow(ctx()); !d.Allowed {
			t.Fatalf("request %d refused: %+v", i, d)
		}
	}
	d := l.Allow(ctx())
	if d.Allowed || d.Dimension != "tenant" || d.RetryAfter != time.Second {
		t.Fatalf("4th request: %+v, want refused by tenant with Retry-After 1s", d)
	}
	// The tenant refusal refunded the IP token: the IP still has 10-3 = 7.
	d = l.Allow(withPrincipal(ctxFromIP("198.51.100.7"), "u2", "globex"))
	if !d.Allowed || d.Dimension != "tenant" && d.Remaining != 6 {
		t.Fatalf("other tenant from the same IP: %+v", d)
	}
	full := l.Allow(withPrincipal(ctxFromIP("198.51.100.7"), "u3", "initech"))
	if !full.Allowed {
		t.Fatalf("third tenant: %+v", full)
	}
	// A request without a principal is limited by IP only.
	if d := l.Allow(ctxFromIP("198.51.100.7")); !d.Allowed {
		t.Fatalf("anonymous request: %+v", d)
	}
	st := l.Stats()
	if st.Rejected != 1 || st.RejectedBy["tenant"] != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestCompositeLimiterPerKeyOverrideAndRouteClass(t *testing.T) {
	clock := newFakeClock(fixedNow)
	l, err := NewCompositeRateLimiter(CompositeRateLimitOptions{
		Keys: []KeySpec{
			KeyTenant().WithLimit(PerSecond(1, 2)).WithPerKeyLimit(func(tenant string, _ netip.Addr) (Limit, bool) {
				if tenant == "premium" {
					return PerSecond(100, 100), true
				}
				return Limit{}, false
			}),
			KeyRouteClass("search").WithLimit(PerSecond(1, 60)),
		},
		Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	allowedFor := func(tenant string, n int) int {
		ok := 0
		for i := 0; i < n; i++ {
			if l.Allow(withPrincipal(ctxFromIP("203.0.113.1"), "u", tenant)).Allowed {
				ok++
			}
		}
		return ok
	}
	if got := allowedFor("basic", 10); got != 2 {
		t.Fatalf("basic tenant admitted %d of 10, want 2", got)
	}
	if got := allowedFor("premium", 40); got != 40 {
		t.Fatalf("premium tenant admitted %d of 40, want 40", got)
	}
	// The route class is shared by everyone: 60 total, of which 42 are used.
	if got := allowedFor("premium", 40); got != 18 {
		t.Fatalf("route class admitted %d more, want 18", got)
	}
}

func TestCompositeLimiterMemoryBoundedUnderChurn(t *testing.T) {
	l, err := NewCompositeRateLimiter(CompositeRateLimitOptions{
		Keys:    []KeySpec{KeyClientIP().WithLimit(PerSecond(5, 5)).WithIPv6Prefix(128)},
		MaxKeys: 8192,
	})
	if err != nil {
		t.Fatal(err)
	}
	conn := &rlConn{}
	ctx := breeze.NewContext(breeze.GET, "/")
	ctx.Conn = conn
	addr := &net.TCPAddr{IP: make(net.IP, 16), Port: 1}
	conn.addr = addr
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < 1_000_000; i++ {
		addr.IP[0], addr.IP[1] = 0x20, 0x01
		addr.IP[12], addr.IP[13], addr.IP[14], addr.IP[15] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i)
		_ = l.Allow(ctx)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	st := l.Stats()
	if st.Tracked > st.Capacity || st.Capacity != 8192 || st.Evictions == 0 {
		t.Fatalf("after 1M distinct keys: %+v", st)
	}
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 1<<20 {
		t.Fatalf("heap grew by %d bytes across 1M distinct keys", grew)
	}
	allocs := testing.AllocsPerRun(2000, func() {
		addr.IP[15]++
		_ = l.Allow(ctx)
	})
	if allocs != 0 {
		t.Fatalf("%v allocations per request, want 0", allocs)
	}
}

func runLimited(mw breeze.HandlerFunc, ctx *breeze.Context) bool {
	reached := false
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { reached = true; return c.WriteString("ok") })
	_ = ctx.Next()
	return reached
}

func TestCompositeLimiterHeaders(t *testing.T) {
	clock := newFakeClock(fixedNow)
	mk := func(mode RateLimitHeaderMode) breeze.HandlerFunc {
		return CompositeRateLimit(CompositeRateLimitOptions{Limit: PerSecond(0.5, 2), Headers: mode, Now: clock.Now})
	}
	mw := mk(HeadersOnLimit)
	ctx := ctxFromIP("192.0.2.1")
	if !runLimited(mw, ctx) || ctx.GetHeader("RateLimit-Limit") != "" {
		t.Fatal("HeadersOnLimit sent headers on an admitted request")
	}
	_ = runLimited(mw, ctxFromIP("192.0.2.1"))
	ctx = ctxFromIP("192.0.2.1")
	if runLimited(mw, ctx) || ctx.Res.Status != 429 {
		t.Fatalf("third request: status %d", ctx.Res.Status)
	}
	if ctx.GetHeader("Retry-After") != "2" || ctx.GetHeader("RateLimit-Limit") != "2" ||
		ctx.GetHeader("RateLimit-Remaining") != "0" || ctx.GetHeader("RateLimit-Reset") != "4" {
		t.Fatalf("429 headers: Retry-After=%q Limit=%q Remaining=%q Reset=%q", ctx.GetHeader("Retry-After"),
			ctx.GetHeader("RateLimit-Limit"), ctx.GetHeader("RateLimit-Remaining"), ctx.GetHeader("RateLimit-Reset"))
	}
	always := mk(HeadersAlways)
	ctx = ctxFromIP("192.0.2.2")
	if !runLimited(always, ctx) || ctx.GetHeader("RateLimit-Remaining") != "1" || ctx.GetHeader("RateLimit-Limit") != "2" {
		t.Fatalf("HeadersAlways: Remaining=%q Limit=%q", ctx.GetHeader("RateLimit-Remaining"), ctx.GetHeader("RateLimit-Limit"))
	}
	none := mk(HeadersNone)
	for i := 0; i < 3; i++ {
		ctx = ctxFromIP("192.0.2.3")
		runLimited(none, ctx)
	}
	if ctx.Res.Status != 429 || ctx.GetHeader("Retry-After") != "" {
		t.Fatalf("HeadersNone: status=%d Retry-After=%q", ctx.Res.Status, ctx.GetHeader("Retry-After"))
	}
}

// TestCompositeLimiterUsesTrustedProxyResolver drives a real Breeze server's
// OnTraffic: behind a trusted proxy each forwarded client gets its own bucket, and a
// client that forges X-Forwarded-For from an untrusted address is keyed by its socket.
func TestCompositeLimiterUsesTrustedProxyResolver(t *testing.T) {
	router := breeze.NewRouter()
	router.Use(CompositeRateLimit(CompositeRateLimitOptions{Limit: PerSecond(0.001, 2)}))
	router.Handle(breeze.GET, "/", func(c *breeze.Context) error { return c.WriteString("ok") })
	app := breeze.New(router, breeze.NewEventLoopWorkerPool(1))
	if err := app.SetConnectionProtection(breeze.ConnectionProtectionConfig{TrustedProxies: []string{"10.0.0.0/8"}}); err != nil {
		t.Fatal(err)
	}
	status := func(peer, xff string) int {
		req := "GET / HTTP/1.1\r\nHost: x\r\n"
		if xff != "" {
			req += "X-Forwarded-For: " + xff + "\r\n"
		}
		c := &rlConn{in: []byte(req + "\r\n"), addr: &net.TCPAddr{IP: net.ParseIP(peer), Port: 5000}}
		app.OnTraffic(c)
		line, _, _ := strings.Cut(c.out.String(), "\r\n")
		code, _ := strconv.Atoi(strings.Fields(line + " 0 0")[1])
		return code
	}
	// Two clients behind the trusted proxy: independent buckets of 2.
	for _, client := range []string{"203.0.113.10", "203.0.113.11"} {
		for i := 0; i < 2; i++ {
			if got := status("10.0.0.5", client); got != 200 {
				t.Fatalf("%s request %d via proxy: %d", client, i, got)
			}
		}
		if got := status("10.0.0.5", client); got != 429 {
			t.Fatalf("%s third request via proxy: %d, want 429", client, got)
		}
	}
	// An untrusted peer forging XFF is limited by its own address, whatever it claims.
	for i := 0; i < 2; i++ {
		if got := status("198.51.100.9", "203.0.113."+strconv.Itoa(50+i)); got != 200 {
			t.Fatalf("untrusted request %d: %d", i, got)
		}
	}
	if got := status("198.51.100.9", "203.0.113.99"); got != 429 {
		t.Fatalf("untrusted peer rotating forged XFF: %d, want 429", got)
	}
}

func TestCompositeLimiterConcurrentCorrectness(t *testing.T) {
	const rate, burst = 2000.0, 100
	l, err := NewCompositeRateLimiter(CompositeRateLimitOptions{Limit: PerSecond(rate, burst)})
	if err != nil {
		t.Fatal(err)
	}
	var admitted atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	stop := start.Add(300 * time.Millisecond)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := ctxFromIP("192.0.2.200")
			for time.Now().Before(stop) {
				if l.Allow(ctx).Allowed {
					admitted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()
	max := float64(burst) + rate*elapsed*1.05 + 10
	if got := float64(admitted.Load()); got > max || got < float64(burst) {
		t.Fatalf("admitted %v in %.3fs, want between %d and %.0f", got, elapsed, burst, max)
	}
}

func TestRouteLimitsBodyAndTimeout(t *testing.T) {
	mw := RouteLimits(RouteLimitOptions{MaxBodyBytes: 8, Timeout: 30 * time.Millisecond})
	ctx := breeze.NewContext(breeze.POST, "/login")
	ctx.Req.Body = []byte("0123456789")
	if runLimited(mw, ctx) || ctx.Res.Status != 413 {
		t.Fatalf("oversized body: status %d", ctx.Res.Status)
	}

	ctx = breeze.NewContext(breeze.POST, "/slow")
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error {
		select {
		case <-RequestContext(c).Done():
			return RequestContext(c).Err()
		case <-time.After(2 * time.Second):
			return nil
		}
	})
	err := ctx.Next()
	var he *breeze.HTTPError
	if !errors.As(err, &he) || he.Status != 504 {
		t.Fatalf("cooperative timeout: err = %v, want 504", err)
	}
	// Without a deadline, RequestContext is Background and errors pass through.
	plain := RouteLimits(RouteLimitOptions{})
	ctx = breeze.NewContext(breeze.GET, "/x")
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{plain}, func(c *breeze.Context) error {
		if RequestContext(c) != context.Background() {
			t.Error("RequestContext without a timeout is not Background")
		}
		return errors.New("boom")
	})
	if err := ctx.Next(); err == nil || err.Error() != "boom" {
		t.Fatalf("error passthrough: %v", err)
	}
}

func TestCompositeLimiterOptionsValidation(t *testing.T) {
	if _, err := NewCompositeRateLimiter(CompositeRateLimitOptions{}); err == nil {
		t.Fatal("limiter without any limit accepted")
	}
	if _, err := NewCompositeRateLimiter(CompositeRateLimitOptions{Keys: []KeySpec{KeyFrom("x", nil).WithLimit(PerSecond(1, 1))}}); err == nil {
		t.Fatal("KeyFrom without a function accepted")
	}
	if l := LimitEvery(60, time.Minute); l.Rate != 1 || l.Burst != 60 {
		t.Fatalf("LimitEvery = %+v", l)
	}
}
