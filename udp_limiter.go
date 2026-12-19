package breeze

import (
	"errors"
	"net/netip"
	"sync"
	"time"
)

const udpLimiterShards = 64

type udpBucket struct {
	tokens float64
	last   time.Time
}

type udpLimiterShard struct {
	mu      sync.Mutex
	buckets map[netip.Addr]udpBucket
	lastGC  time.Time
}

// SourceTokenBucket is a sharded, concurrency-safe token bucket per source IP
// (the UDP source port is deliberately ignored). Idle entries are pruned during
// Allow; construction starts no goroutine.
type SourceTokenBucket struct {
	rate, burst float64
	shards      [udpLimiterShards]udpLimiterShard
}

func NewSourceTokenBucket(rate float64, burst int) (*SourceTokenBucket, error) {
	if rate <= 0 || burst <= 0 {
		return nil, errors.New("breeze: UDP token-bucket rate and burst must be positive")
	}
	b := &SourceTokenBucket{rate: rate, burst: float64(burst)}
	for i := range b.shards {
		b.shards[i].buckets = make(map[netip.Addr]udpBucket)
	}
	return b, nil
}

func (b *SourceTokenBucket) Allow(src netip.AddrPort) bool {
	addr := src.Addr().Unmap()
	// FNV-1a over the full 16-byte representation spreads IPv6 sources across
	// every shard. Using only the last two bytes would let an attacker choose
	// many sources that collide on one limiter lock.
	addressBytes := addr.As16()
	h := uint64(14695981039346656037)
	for _, value := range addressBytes {
		h = (h ^ uint64(value)) * 1099511628211
	}
	idx := int(h) & (udpLimiterShards - 1)
	shard := &b.shards[idx]
	now := time.Now()
	shard.mu.Lock()
	entry, ok := shard.buckets[addr]
	if !ok {
		entry = udpBucket{tokens: b.burst, last: now}
	} else {
		elapsed := now.Sub(entry.last).Seconds()
		entry.tokens += elapsed * b.rate
		if entry.tokens > b.burst {
			entry.tokens = b.burst
		}
		entry.last = now
	}
	allowed := entry.tokens >= 1
	if allowed {
		entry.tokens--
	}
	shard.buckets[addr] = entry
	if now.Sub(shard.lastGC) >= time.Minute {
		cutoff := now.Add(-10 * time.Minute)
		for ip, bucket := range shard.buckets {
			if bucket.last.Before(cutoff) {
				delete(shard.buckets, ip)
			}
		}
		shard.lastGC = now
	}
	shard.mu.Unlock()
	return allowed
}
