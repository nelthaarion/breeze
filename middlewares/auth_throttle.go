package middleware

import (
	"hash/maphash"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

// auth_throttle.go — brute-force throttling for the authenticators, and the small
// bounded TTL cache the API-key middleware keeps its negative and positive lookups in.
//
// Both are bounded by construction: a client that churns through source addresses or
// made-up key ids can make them evict, never grow.

// AuthThrottle limits failed authentication attempts. Allow is asked before an
// attempt; Failure and Success report its outcome. Implementations choose their own
// key (the default uses the trusted client IP, ctx.ClientIP) and must be safe for
// concurrent use and non-blocking.
type AuthThrottle interface {
	Allow(ctx *breeze.Context) (ok bool, retryAfter time.Duration)
	Failure(ctx *breeze.Context)
	Success(ctx *breeze.Context)
}

// FailureThrottleConfig configures NewFailureThrottle. Zero fields take the defaults.
type FailureThrottleConfig struct {
	MaxFailures int           // failures allowed per Window; default 20
	Window      time.Duration // default 1 minute
	Block       time.Duration // how long a client is refused after MaxFailures; default 1 minute
	MaxClients  int           // clients tracked; default 65536
	// Key derives the throttling key; default the trusted client IP with IPv6
	// reduced to its /64, so one subscriber cannot rotate through its prefix.
	Key func(ctx *breeze.Context) netip.Addr
	Now func() time.Time
}

type failureEntry struct {
	windowStart  int64 // unix nanos
	failures     int32
	blockedUntil int64 // unix nanos
}

const throttleShards = 64

// FailureThrottle is the default AuthThrottle: MaxFailures failures within Window
// block the client for Block. Tracking is per client address, bounded by MaxClients.
type FailureThrottle struct {
	cfg      FailureThrottleConfig
	seed     maphash.Seed
	perShard int
	blocked  atomic.Uint64
	shards   [throttleShards]struct {
		mu sync.Mutex
		m  map[netip.Addr]*failureEntry
		_  [40]byte
	}
}

// NewFailureThrottle returns a FailureThrottle.
func NewFailureThrottle(cfg FailureThrottleConfig) *FailureThrottle {
	if cfg.MaxFailures <= 0 {
		cfg.MaxFailures = 20
	}
	if cfg.Window <= 0 {
		cfg.Window = time.Minute
	}
	if cfg.Block <= 0 {
		cfg.Block = time.Minute
	}
	if cfg.MaxClients <= 0 {
		cfg.MaxClients = 65536
	}
	if cfg.Key == nil {
		cfg.Key = clientPrefixKey
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	t := &FailureThrottle{cfg: cfg, seed: maphash.MakeSeed()}
	t.perShard = (cfg.MaxClients + throttleShards - 1) / throttleShards
	for i := range t.shards {
		t.shards[i].m = make(map[netip.Addr]*failureEntry)
	}
	return t
}

// clientPrefixKey is the trusted client IP, IPv6 reduced to /64.
func clientPrefixKey(ctx *breeze.Context) netip.Addr {
	ip := ctx.ClientIP().Unmap()
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.Addr()
		}
	}
	return ip
}

func (t *FailureThrottle) shard(a netip.Addr) int {
	b := a.As16()
	return int(maphash.Bytes(t.seed, b[:]) % throttleShards)
}

// Allow implements AuthThrottle.
func (t *FailureThrottle) Allow(ctx *breeze.Context) (bool, time.Duration) {
	key := t.cfg.Key(ctx)
	now := t.cfg.Now().UnixNano()
	sh := &t.shards[t.shard(key)]
	sh.mu.Lock()
	e := sh.m[key]
	var until int64
	if e != nil {
		until = e.blockedUntil
	}
	sh.mu.Unlock()
	if until > now {
		return false, time.Duration(until - now)
	}
	return true, 0
}

// Failure implements AuthThrottle.
func (t *FailureThrottle) Failure(ctx *breeze.Context) {
	key := t.cfg.Key(ctx)
	now := t.cfg.Now().UnixNano()
	window, block := int64(t.cfg.Window), int64(t.cfg.Block)
	sh := &t.shards[t.shard(key)]
	sh.mu.Lock()
	e := sh.m[key]
	if e == nil {
		if len(sh.m) >= t.perShard {
			t.evictLocked(sh.m, now)
		}
		e = &failureEntry{windowStart: now}
		sh.m[key] = e
	}
	if now-e.windowStart >= window {
		e.windowStart, e.failures = now, 0
	}
	e.failures++
	if int(e.failures) >= t.cfg.MaxFailures && e.blockedUntil <= now {
		e.blockedUntil = now + block
		t.blocked.Add(1)
	}
	sh.mu.Unlock()
}

// Success implements AuthThrottle. A success does not lift a block — that would let
// an attacker who holds one valid key reset the counter between guesses at another —
// but it does clear the failure count of a client that is not blocked.
func (t *FailureThrottle) Success(ctx *breeze.Context) {
	key := t.cfg.Key(ctx)
	now := t.cfg.Now().UnixNano()
	sh := &t.shards[t.shard(key)]
	sh.mu.Lock()
	if e := sh.m[key]; e != nil && e.blockedUntil <= now {
		delete(sh.m, key)
	}
	sh.mu.Unlock()
}

// evictLocked makes room: entries whose window and block have both ended first, then
// any entry. Evicting a live entry forgets its count, which errs toward letting a
// client through; growing without bound is not an option.
func (t *FailureThrottle) evictLocked(m map[netip.Addr]*failureEntry, now int64) {
	window := int64(t.cfg.Window)
	n := 0
	for k, e := range m {
		if e.blockedUntil <= now && now-e.windowStart >= window {
			delete(m, k)
			n++
			if n >= 8 {
				return
			}
		}
	}
	if n > 0 {
		return
	}
	for k := range m {
		delete(m, k)
		return
	}
}

// Tracked reports the number of clients with state.
func (t *FailureThrottle) Tracked() int {
	n := 0
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		n += len(sh.m)
		sh.mu.Unlock()
	}
	return n
}

// Blocks reports how many times a client has been blocked.
func (t *FailureThrottle) Blocks() uint64 { return t.blocked.Load() }

// ttlCache is a bounded, sharded map whose entries expire.
type ttlCache[V any] struct {
	seed     maphash.Seed
	perShard int
	shards   [32]struct {
		mu sync.Mutex
		m  map[string]ttlEntry[V]
		_  [40]byte
	}
}

type ttlEntry[V any] struct {
	v   V
	exp int64
}

func newTTLCache[V any](size int) *ttlCache[V] {
	c := &ttlCache[V]{seed: maphash.MakeSeed()}
	c.perShard = (size + len(c.shards) - 1) / len(c.shards)
	if c.perShard < 1 {
		c.perShard = 1
	}
	for i := range c.shards {
		c.shards[i].m = make(map[string]ttlEntry[V])
	}
	return c
}

func (c *ttlCache[V]) get(k string, now time.Time) (V, bool) {
	sh := &c.shards[maphash.String(c.seed, k)%uint64(len(c.shards))]
	sh.mu.Lock()
	e, ok := sh.m[k]
	if ok && now.UnixNano() >= e.exp {
		delete(sh.m, k)
		ok = false
	}
	sh.mu.Unlock()
	if !ok {
		var zero V
		return zero, false
	}
	return e.v, true
}

func (c *ttlCache[V]) put(k string, v V, exp time.Time) {
	sh := &c.shards[maphash.String(c.seed, k)%uint64(len(c.shards))]
	sh.mu.Lock()
	if _, ok := sh.m[k]; !ok && len(sh.m) >= c.perShard {
		now := time.Now().UnixNano()
		dropped := false
		for key, e := range sh.m {
			if now >= e.exp {
				delete(sh.m, key)
				dropped = true
				break
			}
		}
		if !dropped {
			for key := range sh.m {
				delete(sh.m, key)
				break
			}
		}
	}
	sh.m[cloneKey(k)] = ttlEntry[V]{v: v, exp: exp.UnixNano()}
	sh.mu.Unlock()
}

func (c *ttlCache[V]) len() int {
	n := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		n += len(sh.m)
		sh.mu.Unlock()
	}
	return n
}

// cloneKey copies a key that may be a view into a request buffer.
func cloneKey(k string) string { return string(append([]byte(nil), k...)) }
