package ratelimit

import (
	"testing"
	"time"
)

func TestGCRABurstRefillAndRetryAfter(t *testing.T) {
	tbl := NewTable(1024)
	p, ok := NewParams(10, 5) // 10/s, burst 5
	if !ok || p.T != int64(100*time.Millisecond) || p.Tau != 4*p.T {
		t.Fatalf("params = %+v", p)
	}
	now := int64(time.Hour)
	for i := 0; i < 5; i++ {
		allowed, remaining, _, _, _ := tbl.Take(42, now, p)
		if !allowed || remaining != 4-i {
			t.Fatalf("request %d: allowed=%v remaining=%d", i, allowed, remaining)
		}
	}
	allowed, _, retry, reset, _ := tbl.Take(42, now, p)
	if allowed || retry != p.T || reset != 5*p.T {
		t.Fatalf("6th: allowed=%v retry=%v reset=%v", allowed, retry, reset)
	}
	// One token refills per 100ms.
	if allowed, _, _, _, _ := tbl.Take(42, now+p.T-1, p); allowed {
		t.Fatal("admitted before the token refilled")
	}
	if allowed, _, _, _, _ := tbl.Take(42, now+p.T, p); !allowed {
		t.Fatal("refused after the token refilled")
	}
	// Idle for a long time: the bucket is full again, not over-full.
	later := now + int64(time.Minute)
	for i := 0; i < 5; i++ {
		if allowed, _, _, _, _ := tbl.Take(42, later, p); !allowed {
			t.Fatalf("after idling, request %d refused", i)
		}
	}
	if allowed, _, _, _, _ := tbl.Take(42, later, p); allowed {
		t.Fatal("bucket over-filled while idle")
	}
}

func TestGCRARefund(t *testing.T) {
	tbl := NewTable(1024)
	p, _ := NewParams(1, 1)
	ok, _, _, _, prev := tbl.Take(7, 1000, p)
	if !ok {
		t.Fatal("first request refused")
	}
	tbl.Refund(7, prev, p)
	if ok, _, _, _, _ := tbl.Take(7, 1000, p); !ok {
		t.Fatal("refunded token not available")
	}
}

func TestTableBoundedUnderChurn(t *testing.T) {
	tbl := NewTable(4096)
	p, _ := NewParams(1, 10)
	now := int64(0)
	for i := uint64(1); i <= 1_000_000; i++ {
		tbl.Take(i*0x9E3779B97F4A7C15, now, p)
		now += 10
	}
	used, ev := tbl.Occupancy()
	if used > tbl.Capacity() || tbl.Capacity() != 4096 {
		t.Fatalf("used %d of capacity %d", used, tbl.Capacity())
	}
	if ev == 0 {
		t.Fatal("no evictions after 1M distinct keys in a 4096-key table")
	}
	allocs := testing.AllocsPerRun(1000, func() {
		now += 10
		tbl.Take(uint64(now)*0x9E3779B97F4A7C15, now, p)
	})
	if allocs != 0 {
		t.Fatalf("%v allocations per new key, want 0", allocs)
	}
}

func TestEvictionPrefersRefilledEntries(t *testing.T) {
	tbl := NewTable(1024) // 8 slots per shard: one group
	p, _ := NewParams(1, 1)
	// Fill one group of shard 0 with busy keys (top 7 bits 0, low bits 0..7 hashed to group 0).
	busy := []uint64{8, 16, 24, 32, 40, 48, 56}
	now := int64(time.Hour)
	for _, h := range busy {
		tbl.Take(h, now, p) // tat = now+1s: still draining
	}
	idle := uint64(64)
	tbl.Take(idle, now-int64(10*time.Second), p) // refilled long ago
	tbl.Take(72, now, p)                         // a new key must evict the idle one
	for _, h := range busy {
		if ok, _, _, _, _ := tbl.Take(h, now, p); ok {
			t.Fatalf("busy key %d was evicted (got a fresh bucket)", h)
		}
	}
}
