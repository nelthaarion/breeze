// Package ratelimit is the bounded GCRA store behind Breeze's rate limiters: the
// composite HTTP limiter in middlewares and the TLS handshake limiter in the server.
//
// Each key is a GCRA token bucket (the Generic Cell Rate Algorithm: a token bucket
// expressed as one "theoretical arrival time"), so a key's whole state is one int64.
// Keys live in a table allocated once: 128 shards of an open-addressing array searched
// in groups of 8. A new key takes an empty slot in its group or evicts the group's most
// idle entry; nothing is allocated afterwards and memory never grows with the number of
// distinct keys. Only a 64-bit keyed hash of each key is stored.
package ratelimit

import (
	"hash/maphash"
	"math"
	"sync"
)

// Params are a limit in the units the algorithm uses.
type Params struct {
	T     int64 // emission interval: ns per token
	Tau   int64 // burst tolerance: (Burst-1) × T
	Burst int
}

// NewParams converts rate (per second) and burst. ok is false for an unlimited rate.
func NewParams(rate float64, burst int) (Params, bool) {
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return Params{}, false
	}
	if burst < 1 {
		burst = 1
	}
	t := int64(1e9 / rate)
	if t < 1 {
		t = 1
	}
	return Params{T: t, Tau: t * int64(burst-1), Burst: burst}, true
}

const (
	shards    = 128
	group     = 8
	shardBits = 7 // log2(shards)
)

type entry struct {
	h   uint64 // keyed hash; 0 = empty
	tat int64  // theoretical arrival time, ns on the caller's monotonic clock
}

type shard struct {
	mu        sync.Mutex
	slots     []entry
	evictions uint64
	_         [24]byte // keep neighbouring shards' locks off one cache line
}

// Table is a fixed-capacity GCRA store. It is safe for concurrent use; each operation
// takes one shard lock.
type Table struct {
	seed   maphash.Seed
	mask   int
	shards [shards]shard
}

// NewTable allocates a table for at least maxKeys keys (default 65536), rounded up so
// every shard holds a power of two of slots.
func NewTable(maxKeys int) *Table {
	if maxKeys <= 0 {
		maxKeys = 1 << 16
	}
	per := (maxKeys + shards - 1) / shards
	if per < group {
		per = group
	}
	p := 1
	for p < per {
		p <<= 1
	}
	t := &Table{seed: maphash.MakeSeed(), mask: p - 1}
	for i := range t.shards {
		t.shards[i].slots = make([]entry, p)
	}
	return t
}

// Seed is the hash seed keys must be hashed with (maphash), so that clients cannot
// choose keys that collide.
func (t *Table) Seed() maphash.Seed { return t.seed }

// Capacity is the number of keys the table can hold.
func (t *Table) Capacity() int { return (t.mask + 1) * shards }

// Take applies one request at time now (ns) to the bucket of key hash h. For an
// admitted request it returns the previous state for Refund.
func (t *Table) Take(h uint64, now int64, p Params) (allowed bool, remaining int, retryAfter, reset, prev int64) {
	if h == 0 {
		h = 1
	}
	sh := &t.shards[h>>(64-shardBits)]
	sh.mu.Lock()
	e := sh.find(h, t.mask)
	tat := e.tat
	prev = tat
	if tat < now {
		tat = now
	}
	if tat-now > p.Tau {
		sh.mu.Unlock()
		return false, 0, tat - p.Tau - now, tat - now, 0
	}
	newTAT := tat + p.T
	e.tat = newTAT
	sh.mu.Unlock()
	return true, int((p.Tau + p.T - (newTAT - now)) / p.T), 0, newTAT - now, prev
}

// Refund gives back a token Take admitted: the bucket returns to prev unless it has
// moved on since, in which case one interval is given back.
func (t *Table) Refund(h uint64, prev int64, p Params) {
	if h == 0 {
		h = 1
	}
	sh := &t.shards[h>>(64-shardBits)]
	sh.mu.Lock()
	e := sh.find(h, t.mask)
	if e.tat-p.T >= prev {
		e.tat -= p.T
	}
	sh.mu.Unlock()
}

// find returns the entry for h, claiming an empty slot or evicting the most idle entry
// of its group when h is absent. An entry whose bucket has refilled (tat in the past)
// carries no information, and the most idle entry is the one with the smallest tat,
// so eviction loses nothing until every entry of a group is still draining. Caller
// holds sh.mu.
func (sh *shard) find(h uint64, mask int) *entry {
	start := int(h) & mask &^ (group - 1)
	slots := sh.slots[start : start+group : start+group]
	victim := 0
	for i := range slots {
		e := &slots[i]
		if e.h == h {
			return e
		}
		if e.h == 0 {
			// Keys are only written into the first empty slot of their group or over a
			// victim, never removed, so an empty slot ends the search.
			e.h, e.tat = h, 0
			return e
		}
		if e.tat < slots[victim].tat {
			victim = i
		}
	}
	sh.evictions++
	e := &slots[victim]
	e.h, e.tat = h, 0
	return e
}

// Occupancy walks the table: slots in use and evictions so far. For diagnostics.
func (t *Table) Occupancy() (used int, evictions uint64) {
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		for _, e := range sh.slots {
			if e.h != 0 {
				used++
			}
		}
		evictions += sh.evictions
		sh.mu.Unlock()
	}
	return used, evictions
}
