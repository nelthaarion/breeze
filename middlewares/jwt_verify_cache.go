package middleware

import (
	"hash/maphash"
	"strings"
	"sync"
	"sync/atomic"
)

// jwt_verify_cache.go — the two caches behind JWTVerifyMiddleware.
//
// tokenCache remembers verified tokens so a client that sends the same token on every
// request pays for one signature check, not one per request. Its entries are trusted
// only while (a) the token's own exp has not passed and (b) the key source still
// answers the token's (kid, alg) with the very key that verified it — so rotating a
// key out, or removing it, revokes every cached token it signed on the next request.
//
// headerCache maps a protected-header segment, byte for byte, to its parsed form.
// Every token one issuer key signs carries the same header, so after the first token
// the header costs a map lookup instead of a base64 decode and a JSON parse. A header
// is cached only after a signature over it verified, so unauthenticated traffic
// cannot fill it, and it is capped regardless.

// tokenEntry is a verified token and the default principal built from it. Both are
// immutable and shared by every request that presents the token.
type tokenEntry struct {
	tok       *VerifiedToken
	principal *Principal
}

const tokenCacheShards = 64

type tokenCacheShard struct {
	mu  sync.RWMutex
	m   map[string]*tokenEntry
	max int
	_   [40]byte // keep neighbouring shards off one cache line
}

type tokenCache struct {
	seed   maphash.Seed
	shards [tokenCacheShards]tokenCacheShard
}

func newTokenCache(size int) *tokenCache {
	c := &tokenCache{seed: maphash.MakeSeed()}
	per := (size + tokenCacheShards - 1) / tokenCacheShards
	if per < 1 {
		per = 1
	}
	for i := range c.shards {
		c.shards[i].m = make(map[string]*tokenEntry)
		c.shards[i].max = per
	}
	return c
}

func (c *tokenCache) shard(token string) *tokenCacheShard {
	return &c.shards[maphash.String(c.seed, token)%tokenCacheShards]
}

func (c *tokenCache) get(token string) *tokenEntry {
	sh := c.shard(token)
	sh.mu.RLock()
	e := sh.m[token]
	sh.mu.RUnlock()
	return e
}

func (c *tokenCache) put(token string, e *tokenEntry) {
	sh := c.shard(token)
	sh.mu.Lock()
	if _, ok := sh.m[token]; !ok && len(sh.m) >= sh.max {
		for k := range sh.m { // bounded: drop an arbitrary entry to make room
			delete(sh.m, k)
			break
		}
	}
	sh.m[strings.Clone(token)] = e
	sh.mu.Unlock()
}

func (c *tokenCache) remove(token string) {
	sh := c.shard(token)
	sh.mu.Lock()
	delete(sh.m, token)
	sh.mu.Unlock()
}

func (c *tokenCache) entries() int {
	n := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.RLock()
		n += len(sh.m)
		sh.mu.RUnlock()
	}
	return n
}

// parsedHeader is the part of a protected header verification acts on.
type parsedHeader struct {
	alg algID
	kid string
	typ string
}

// maxCachedHeaders caps the header cache. An issuer has a handful of keys, and so a
// handful of distinct headers; the cap is for an issuer that varies its headers.
const maxCachedHeaders = 64

// headerCache is copy-on-write: lookups are one atomic load and a map read, which
// is the right trade for a map that is written a few times in a process lifetime.
type headerCache struct {
	mu sync.Mutex
	m  atomic.Pointer[map[string]*parsedHeader]
}

func (h *headerCache) get(seg string) *parsedHeader {
	if m := h.m.Load(); m != nil {
		return (*m)[seg]
	}
	return nil
}

func (h *headerCache) put(seg string, ph *parsedHeader) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var old map[string]*parsedHeader
	if p := h.m.Load(); p != nil {
		old = *p
	}
	if _, ok := old[seg]; ok || len(old) >= maxCachedHeaders {
		return
	}
	next := make(map[string]*parsedHeader, len(old)+1)
	for k, v := range old {
		next[k] = v
	}
	next[strings.Clone(seg)] = ph
	h.m.Store(&next)
}

func (h *headerCache) entries() int {
	if m := h.m.Load(); m != nil {
		return len(*m)
	}
	return 0
}
