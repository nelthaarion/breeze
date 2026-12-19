package middleware

import (
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/internal/ratelimit"
)

// ratelimit_composite.go — a composite, memory-bounded rate limiter.
//
// # Model
//
// A request is identified along several dimensions at once — the client IP, the
// tenant and principal an authenticator established, a route class — and each
// dimension has its own limit. The request is admitted only if every dimension
// admits it. A dimension that refuses refunds the tokens the dimensions before it
// took, so a request one limit rejects is not charged against the others.
//
// Each key is a GCRA token bucket (the Generic Cell Rate Algorithm: a token bucket
// expressed as one "theoretical arrival time"), so the whole state of a key is a single
// int64, and a burst of Burst requests followed by Rate per second is exact rather than
// approximated by windows.
//
// # Bounded memory
//
// Keys live in a fixed-size table allocated at construction: 128 shards of an
// open-addressing array searched in groups of 8 slots. A new key takes an empty slot
// in its group or evicts the group's most idle entry. An entry whose bucket has
// refilled carries no information (a fresh key starts full), so under normal load
// evictions lose nothing; under extreme key churn they make the evicted key briefly
// more lenient — never the table larger. Nothing is allocated per request or per key,
// and memory does not move with the number of distinct clients: MaxKeys × 16 bytes.
// The table stores only a 64-bit keyed hash of each key, never the key itself.
//
// # No global lock
//
// Each key costs one uncontended lock of its shard for a probe and an add; there is
// no lock spanning shards or keys. The clock is read once per request, and it is the
// monotonic clock, so a wall-clock step cannot block or release everyone.

// Limit is a sustained rate with a burst.
type Limit struct {
	// Rate is the sustained number of requests per second. Zero or less means the
	// key is not limited.
	Rate float64
	// Burst is how many requests may arrive at once; values below 1 count as 1.
	Burst int
}

// PerSecond is a limit of rate requests per second with the given burst.
func PerSecond(rate float64, burst int) Limit { return Limit{Rate: rate, Burst: burst} }

// LimitEvery allows n requests per period, all of which may arrive at once (burst n),
// refilling smoothly at n/period.
func LimitEvery(n int, per time.Duration) Limit {
	if n <= 0 || per <= 0 {
		return Limit{}
	}
	return Limit{Rate: float64(n) / per.Seconds(), Burst: n}
}

func (l Limit) params() (ratelimit.Params, bool) { return ratelimit.NewParams(l.Rate, l.Burst) }

type keyKind uint8

const (
	keyClientIP keyKind = iota
	keyPrincipal
	keyTenant
	keyRouteClass
	keyHeader
	keyFunc
)

// KeySpec is one dimension of a composite limit: how to derive the key from a request,
// and the limit that applies to it. Build one with KeyClientIP, KeyPrincipal,
// KeyTenant, KeyRouteClass, KeyHeader or KeyFrom, then set its limit with WithLimit.
type KeySpec struct {
	kind       keyKind
	dim        string
	header     string
	value      string
	ipv6Prefix int
	fn         func(*breeze.Context) (string, bool)
	limit      Limit
	perKey     func(value string, ip netip.Addr) (Limit, bool)
}

// KeyClientIP keys by the trusted client IP (ctx.ClientIP: the socket peer, or the
// address a trusted proxy reported — see breeze.ConnectionProtectionConfig). IPv6
// addresses are reduced to their /64, so a subscriber cannot rotate through its
// prefix to multiply its limit.
func KeyClientIP() KeySpec { return KeySpec{kind: keyClientIP, dim: "ip", ipv6Prefix: 64} }

// KeyPrincipal keys by the authenticated principal (Principal.Subject, or its KeyID
// when there is no subject). Requests without a principal are not limited by it.
func KeyPrincipal() KeySpec { return KeySpec{kind: keyPrincipal, dim: "principal"} }

// KeyTenant keys by the authenticated principal's Tenant. Requests without one are
// not limited by it.
func KeyTenant() KeySpec { return KeySpec{kind: keyTenant, dim: "tenant"} }

// KeyRouteClass keys every request through this middleware instance by one constant
// class ("login", "search"), so the class shares one budget across all clients.
func KeyRouteClass(class string) KeySpec {
	return KeySpec{kind: keyRouteClass, dim: "route:" + class, value: class}
}

// KeyHeader keys by a request header. Use it only for a header a trusted proxy sets
// and clients cannot forge; a client-supplied header is a key the client chooses.
func KeyHeader(dimension, header string) KeySpec {
	return KeySpec{kind: keyHeader, dim: dimension, header: lowerASCII(header)}
}

// KeyFrom keys by a value fn derives from the request; fn returns false when the
// request has no key in this dimension.
func KeyFrom(dimension string, fn func(*breeze.Context) (string, bool)) KeySpec {
	return KeySpec{kind: keyFunc, dim: dimension, fn: fn}
}

// WithLimit sets the limit of every key in the dimension.
func (k KeySpec) WithLimit(l Limit) KeySpec { k.limit = l; return k }

// WithPerKeyLimit sets a per-key override: fn may return a different limit for a key
// (a premium tenant) or false to use the dimension's limit. It runs on every request.
func (k KeySpec) WithPerKeyLimit(fn func(value string, ip netip.Addr) (Limit, bool)) KeySpec {
	k.perKey = fn
	return k
}

// WithIPv6Prefix changes the IPv6 aggregation of KeyClientIP (default /64; 128 keys
// every address separately).
func (k KeySpec) WithIPv6Prefix(bits int) KeySpec { k.ipv6Prefix = bits; return k }

// RateLimitHeaderMode selects when RateLimit-* headers are sent.
type RateLimitHeaderMode uint8

const (
	// HeadersOnLimit sends Retry-After and RateLimit-* on 429 responses only. Default:
	// it keeps admitted requests on the allocation-free path.
	HeadersOnLimit RateLimitHeaderMode = iota
	// HeadersAlways also sends RateLimit-Limit, -Remaining and -Reset on admitted
	// requests (a few allocations each).
	HeadersAlways
	// HeadersNone sends none, not even Retry-After.
	HeadersNone
)

// CompositeRateLimitOptions configures NewCompositeRateLimiter.
type CompositeRateLimitOptions struct {
	// Keys are the dimensions, all of which must admit a request. Default: one
	// KeyClientIP dimension with Limit.
	Keys []KeySpec
	// Limit is the limit of the default client-IP dimension when Keys is empty.
	Limit Limit
	// MaxKeys bounds the keys tracked at once (rounded up to a power of two, at least
	// 1024). Default 65536 — 1 MiB of state.
	MaxKeys int
	// Headers selects the response headers. Default HeadersOnLimit.
	Headers RateLimitHeaderMode
	// OnLimited writes the response for a refused request. Default: 429 "Too Many
	// Requests" with the headers above.
	OnLimited func(ctx *breeze.Context, d RateLimitDecision)
	// Now is the clock; tests replace it.
	Now func() time.Time
}

// RateLimitDecision describes a decision, from the most constraining dimension.
type RateLimitDecision struct {
	Allowed    bool
	Dimension  string        // the dimension that refused, or the one closest to refusing
	Limit      Limit         // its limit
	Remaining  int           // requests it would still admit right now
	RetryAfter time.Duration // until a refused request would be admitted
	Reset      time.Duration // until its bucket is full again
}

// compiledSpec is a KeySpec with its limit converted and its dimension hashed.
type compiledSpec struct {
	KeySpec
	params  ratelimit.Params
	limited bool
	salt    uint64
}

// CompositeRateLimiter is a compiled composite limiter. Middleware returns the HTTP
// middleware; Allow decides for a request without writing a response.
type CompositeRateLimiter struct {
	specs     []compiledSpec
	table     *ratelimit.Table
	headers   RateLimitHeaderMode
	onLimited func(*breeze.Context, RateLimitDecision)
	now       func() time.Time
	base      time.Time
	// Only refusals are counted here, ungated: they are the rare path. Admitted
	// requests are counted by the gated diag counter (compositeCounter), because an
	// atomic every core increments on every request is a contended cache line — it
	// more than doubled the parallel cost of this limiter when it was here.
	rejected atomic.Uint64
	perDim   []atomic.Uint64 // rejections per spec
}

// NewCompositeRateLimiter validates opts and allocates the key table.
func NewCompositeRateLimiter(opts CompositeRateLimitOptions) (*CompositeRateLimiter, error) {
	specs := opts.Keys
	if len(specs) == 0 {
		specs = []KeySpec{KeyClientIP().WithLimit(opts.Limit)}
	}
	if len(specs) > 16 {
		return nil, errors.New("ratelimit: at most 16 key dimensions")
	}
	l := &CompositeRateLimiter{
		table:     ratelimit.NewTable(opts.MaxKeys),
		headers:   opts.Headers,
		onLimited: opts.OnLimited,
		now:       opts.Now,
		perDim:    make([]atomic.Uint64, len(specs)),
	}
	if l.now == nil {
		l.now = time.Now
	}
	l.base = l.now()
	if l.onLimited == nil {
		l.onLimited = l.defaultLimited
	}
	anyLimit := false
	for i, s := range specs {
		if s.kind == keyFunc && s.fn == nil {
			return nil, fmt.Errorf("ratelimit: dimension %q has no key function", s.dim)
		}
		if s.kind == keyClientIP && (s.ipv6Prefix < 0 || s.ipv6Prefix > 128) {
			return nil, fmt.Errorf("ratelimit: invalid IPv6 prefix %d", s.ipv6Prefix)
		}
		p, ok := s.limit.params()
		if ok || s.perKey != nil {
			anyLimit = true
		}
		l.specs = append(l.specs, compiledSpec{KeySpec: s, params: p, limited: ok,
			salt: (uint64(i) + 1) * 0x9E3779B97F4A7C15})
	}
	if !anyLimit {
		return nil, errors.New("ratelimit: no dimension has a limit (set Limit or KeySpec.WithLimit)")
	}
	return l, nil
}

// CompositeRateLimit returns the middleware for opts. It panics on invalid options,
// at startup.
func CompositeRateLimit(opts CompositeRateLimitOptions) breeze.HandlerFunc {
	l, err := NewCompositeRateLimiter(opts)
	if err != nil {
		panic("breeze/middleware: CompositeRateLimit: " + err.Error())
	}
	return l.Middleware()
}

// Middleware returns the HTTP middleware.
func (l *CompositeRateLimiter) Middleware() breeze.HandlerFunc {
	compositeInstalled.Store(true)
	compositeHandle.Store(l)
	return func(ctx *breeze.Context) error {
		d := l.decide(ctx, l.headers == HeadersAlways)
		if !d.Allowed {
			l.onLimited(ctx, d)
			compositeCounter.Miss()
			return nil
		}
		if l.headers == HeadersAlways && d.Dimension != "" {
			writeRateLimitHeaders(ctx, d)
		}
		compositeCounter.Hit()
		return ctx.Next()
	}
}

// Allow decides for ctx and consumes a token when it admits.
func (l *CompositeRateLimiter) Allow(ctx *breeze.Context) RateLimitDecision {
	return l.decide(ctx, true)
}

func (l *CompositeRateLimiter) nowNanos() int64 { return int64(l.now().Sub(l.base)) }

// keyHash derives the key of spec s for ctx. ok is false when the request has no key
// in that dimension.
func (l *CompositeRateLimiter) keyHash(s *compiledSpec, ctx *breeze.Context) (h uint64, value string, ip netip.Addr, ok bool) {
	switch s.kind {
	case keyClientIP:
		ip = ctx.ClientIP().Unmap()
		if !ip.IsValid() {
			// No socket (an Auto-MCP tool call): one shared bucket, as NewRateLimiter does.
			return maphash.String(l.table.Seed(), "local") ^ s.salt, "", ip, true
		}
		if ip.Is6() && s.ipv6Prefix < 128 {
			if p, err := ip.Prefix(s.ipv6Prefix); err == nil {
				ip = p.Addr()
			}
		}
		b := ip.As16()
		return maphash.Bytes(l.table.Seed(), b[:]) ^ s.salt, "", ip, true
	case keyPrincipal:
		p, have := PrincipalFrom(ctx)
		if !have {
			return 0, "", ip, false
		}
		value = p.Subject
		if value == "" {
			value = p.KeyID
		}
	case keyTenant:
		p, have := PrincipalFrom(ctx)
		if !have || p.Tenant == "" {
			return 0, "", ip, false
		}
		value = p.Tenant
	case keyRouteClass:
		value = s.value
	case keyHeader:
		if ctx.Req != nil {
			value = ctx.Req.Header[s.header]
		}
	case keyFunc:
		var have bool
		value, have = s.fn(ctx)
		if !have {
			return 0, "", ip, false
		}
	}
	if value == "" {
		return 0, "", ip, false
	}
	return maphash.String(l.table.Seed(), value) ^ s.salt, value, ip, true
}

// decide runs every dimension. full asks for the complete decision (remaining and
// reset of the tightest dimension) even when admitted.
func (l *CompositeRateLimiter) decide(ctx *breeze.Context, full bool) RateLimitDecision {
	now := l.nowNanos()
	var taken [16]struct {
		h    uint64
		prev int64
		p    ratelimit.Params
	}
	n := 0
	best := RateLimitDecision{Allowed: true, Remaining: math.MaxInt}
	for i := range l.specs {
		s := &l.specs[i]
		h, value, ip, ok := l.keyHash(s, ctx)
		if !ok {
			continue
		}
		p, limit, limited := s.params, s.limit, s.limited
		if s.perKey != nil {
			if lim, override := s.perKey(value, ip); override {
				p, limited = lim.params()
				limit = lim
			}
		}
		if !limited {
			continue
		}
		allowed, remaining, retry, reset, prev := l.table.Take(h, now, p)
		if !allowed {
			// Refund what the earlier dimensions took for this request.
			for j := 0; j < n; j++ {
				l.table.Refund(taken[j].h, taken[j].prev, taken[j].p)
			}
			l.rejected.Add(1)
			l.perDim[i].Add(1)
			return RateLimitDecision{Dimension: s.dim, Limit: limit, RetryAfter: time.Duration(retry), Reset: time.Duration(reset)}
		}
		taken[n].h, taken[n].prev, taken[n].p = h, prev, p
		n++
		if full && remaining < best.Remaining {
			best = RateLimitDecision{Allowed: true, Dimension: s.dim, Limit: limit, Remaining: remaining, Reset: time.Duration(reset)}
		}
	}
	if best.Remaining == math.MaxInt {
		best.Remaining = 0
	}
	return best
}

func (l *CompositeRateLimiter) defaultLimited(ctx *breeze.Context, d RateLimitDecision) {
	ctx.Status(429)
	if l.headers != HeadersNone {
		setRetryAfter(ctx, d.RetryAfter)
		writeRateLimitHeaders(ctx, d)
	}
	_ = ctx.WriteString("Too Many Requests")
}

// writeRateLimitHeaders writes the RateLimit-Limit/-Remaining/-Reset fields of
// draft-ietf-httpapi-ratelimit-headers for the decision's dimension.
func writeRateLimitHeaders(ctx *breeze.Context, d RateLimitDecision) {
	burst := d.Limit.Burst
	if burst < 1 {
		burst = 1
	}
	ctx.SetHeader("RateLimit-Limit", strconv.Itoa(burst))
	ctx.SetHeader("RateLimit-Remaining", strconv.Itoa(d.Remaining))
	secs := int64((d.Reset + time.Second - 1) / time.Second)
	ctx.SetHeader("RateLimit-Reset", strconv.FormatInt(secs, 10))
}

// CompositeRateLimitStats is a snapshot for diagnostics. Admitted requests are
// counted by the "ratelimit_composite" diag probe (gated, see package diag).
type CompositeRateLimitStats struct {
	Capacity   int
	Tracked    int
	Evictions  uint64
	Rejected   uint64
	RejectedBy map[string]uint64
}

// Stats walks the table; it is for diagnostics, not the request path.
func (l *CompositeRateLimiter) Stats() CompositeRateLimitStats {
	used, ev := l.table.Occupancy()
	st := CompositeRateLimitStats{Capacity: l.table.Capacity(), Tracked: used, Evictions: ev,
		Rejected: l.rejected.Load(), RejectedBy: map[string]uint64{}}
	for i := range l.specs {
		st.RejectedBy[l.specs[i].dim] += l.perDim[i].Load()
	}
	return st
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
