// Package aggregator assembles spans from many services into traces and serves
// them to the dashboard's Fleet View (§8).
//
// # What this package is, and what it deliberately is not
//
// It is a live, in-memory, bounded view of recent traffic — the same model as the
// rest of the dashboard. Traces older than the retention window are gone. There
// is no disk, no database, and no durability: this is not a trace archive, and
// nothing here should be read as implying otherwise. A fleet that needs
// months-retained traces wants a Kafka-backed pipeline into something built for
// storage, not this.
//
// # Single process, on purpose, for now
//
// v1 runs one aggregator. Two instances would each hold a partial view, so a
// trace whose spans landed on different instances would render incomplete on
// both. Rather than hide that, storage sits behind the SpanStore interface below
// so a shared-backend implementation can be added later without touching the
// API, assembly, or topology code.
package aggregator

import (
	"encoding/base64"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/fleet"
)

// SpanStore is the storage seam (§17.2).
//
// Defined in v1 even though only memStore implements it, because the alternative
// — reaching into a concrete type from the API handlers, assembly, and topology
// code — is what makes a later multi-instance backend a rewrite instead of a new
// file. The interface is deliberately narrow: everything the read side needs is
// expressible as "give me a trace" or "give me recent trace summaries", so a
// Redis or NATS-backed version has a small surface to satisfy.
type SpanStore interface {
	// Add records one span, evicting as needed to stay inside configured
	// bounds. Never blocks on a full store and never returns an error: a
	// storage layer that could fail an ingest would push that failure back
	// to a service whose only recourse is to drop the span anyway.
	Add(span fleet.Span, now time.Time)

	// Trace returns the assembled trace for id.
	Trace(id string) (Trace, bool)

	// Recent returns summaries of the most recent traces, newest first,
	// filtered by q. Summaries rather than whole traces because the trace
	// list renders thousands of rows and needs none of the span detail.
	Recent(q TraceQuery) []TraceSummary

	// RecentPage is the cursor-paginated form used by Fleet View. Recent is
	// retained for callers that only need a bounded snapshot.
	RecentPage(q TraceQuery) TracePage

	// Sweep evicts traces idle longer than the TTL, returning how many went.
	// Called on a ticker rather than from Add so a burst of ingest does not
	// pay for eviction.
	Sweep(now time.Time) int

	// Stats reports counters for the Overview page (§8.2).
	Stats() StoreStats
}

// spanAdder is implemented by stores that can say whether Add stored a new span or
// recognised one it already held.
//
// A tracer whose export timed out re-sends a batch the aggregator had already
// accepted. Storing those spans twice and counting them twice inflates the
// topology's call and error figures, and under overload it feeds itself: a slow
// aggregator times the exports out, the retries add load, and the figures drift
// further from the truth.
type spanAdder interface {
	AddSpan(span fleet.Span, now time.Time) (added bool)
}

// traceReader is implemented by stores that can answer the questions ingestion asks
// about a trace without assembling it. Assembly sorts the spans and builds a tree,
// which is right for a dashboard request and wasteful for "which service owns span
// X?" asked on every batch: for a 512-span trace it is about 200 microseconds and
// 300 KB of garbage per call, twice per batch.
type traceReader interface {
	// SpanServices maps each stored span id of the trace to its service.
	SpanServices(id string) (map[string]string, bool)
	// TraceDigests returns the part of each stored span that edge reconciliation
	// needs, in no particular order.
	TraceDigests(id string) ([]spanDigest, bool)
}

// spanDigest is what edge reconciliation reads from a stored span.
type spanDigest struct {
	TraceID      string
	SpanID       string
	ParentSpanID string
	Service      string
	DurationMs   float64
	Failed       bool
}

// TraceQuery filters the trace list (§8.1.5).
type TraceQuery struct {
	Service       string
	Status        int
	MinDurationMs float64
	TagKey        string
	TagValue      string
	Limit         int
	OnlyErrors    bool
	MinServices   int
	Cursor        string
}

// TracePage is a stable, newest-first page of trace summaries.
type TracePage struct {
	Traces     []TraceSummary `json:"traces"`
	NextCursor string         `json:"next_cursor,omitempty"`
	HasMore    bool           `json:"has_more"`
}

type traceCursor struct {
	Start int64  `json:"start"`
	ID    string `json:"id"`
}

// StoreStats are the store's own counters.
type StoreStats struct {
	Traces        int    `json:"traces"`
	Spans         int    `json:"spans"`
	TracesEvicted uint64 `json:"traces_evicted"`
	SpansDropped  uint64 `json:"spans_dropped"`
	SpansRejected uint64 `json:"spans_rejected"`

	// SpansDuplicate counts spans that arrived again after being stored: a retried
	// batch whose first attempt the aggregator had in fact accepted.
	SpansDuplicate uint64 `json:"spans_duplicate"`
}

// shardCount is the number of independently-locked partitions.
//
// Ingest is the concurrent path here: every service in the fleet POSTs batches at
// once, and one mutex over all traces would serialize the whole fleet through a
// single lock. 32 is chosen to match the sharding factor the framework already
// uses for its own concurrent maps, and because it comfortably exceeds the core
// count of the machines this runs on, which is the point past which more shards
// stop buying anything.
const shardCount = 32

// memStore is the in-memory SpanStore: sharded map of trace id to spans, plus a
// global insertion order for eviction.
type memStore struct {
	cfg    Config
	shards [shardCount]*shard

	// order is the eviction queue: trace ids in first-seen order, so
	// MaxTraces eviction is O(1) amortized. Separate from the shards and
	// separately locked, because it is the one structure every shard touches
	// and holding a shard lock while taking this one would reintroduce the
	// global serialization the shards exist to avoid.
	orderMu sync.Mutex
	order   []string

	// tagIndex maps "key:value" to trace ids, for §9C.1's tag search. Bounded
	// by the same retention as traces: entries are removed on eviction, so it
	// cannot outgrow the trace set it points into.
	tagMu    sync.Mutex
	tagIndex map[string]map[string]struct{}

	stats struct {
		mu             sync.Mutex
		tracesEvicted  uint64
		spansDropped   uint64
		spansRejected  uint64
		spansDuplicate uint64
	}
}

type shard struct {
	mu     sync.RWMutex
	traces map[string]*traceEntry
}

// traceEntry is one trace's accumulated spans plus the bookkeeping eviction and
// assembly need.
type traceEntry struct {
	id        string
	spans     []fleet.Span
	firstSeen time.Time
	lastSeen  time.Time

	// next is the write cursor once spans has reached MaxSpansPerTrace, at
	// which point the slice is used as a circular buffer.
	//
	// This exists because the obvious implementation — shift everything down
	// one and append — is O(MaxSpansPerTrace) per span, and §12.7 requires
	// that adding to an already-large trace not cost more than adding to a
	// small one. It measurably did: appending to a full 512-span trace ran 3x
	// slower than appending to a growing one, because every single span
	// triggered a ~100KB memmove. A cursor makes it one indexed store.
	//
	// Spans therefore come out of the buffer rotated rather than in arrival
	// order. That is harmless here because Assemble sorts by StartNanoUTC
	// before building the tree — arrival order was never load-bearing.
	next int

	// dropped counts spans discarded by MaxSpansPerTrace, so the UI can say
	// "this trace is incomplete" rather than showing a truncated tree as if
	// it were whole. A trace that lost spans is misleading precisely when it
	// matters most — a fan-out storm is both the cause of the overflow and
	// the thing someone is trying to debug.
	dropped int

	// ids is the set of stored span ids, for duplicate detection. Nil while the
	// trace is small enough that comparing against every span is cheaper than a
	// map, which is nearly every trace.
	ids map[uint64]struct{}

	// indexed lists the tag-index keys this trace occupies, so that deleting the
	// trace removes exactly those. Rebuilding the list from the stored spans
	// misses tags of spans the circular buffer has since overwritten, which left
	// index entries pointing at traces that no longer existed.
	indexed []string

	// sum caches the trace's list row. summarize allocates and walks every span, and
	// the trace list asks for every trace on every poll; most traces have not changed
	// since the last one. Cleared under the shard's write lock whenever a span is
	// appended, so a reader holding the read lock never sees a stale one.
	sum atomic.Pointer[TraceSummary]
}

const (
	// linearDedupeMax is the trace size up to which duplicate detection compares
	// span ids directly instead of maintaining a set.
	linearDedupeMax = 8

	// maxIndexedTagsPerTrace bounds the tag-index entries one trace can hold, so
	// the index stays proportional to the trace count whatever the tags are.
	maxIndexedTagsPerTrace = 256
)

// spanKey packs a 16-digit span id into the integer used for duplicate detection.
// Ids reaching the store have passed Span.Valid, so the mapping is one-to-one.
func spanKey(id string) uint64 {
	var v uint64
	for i := 0; i < len(id) && i < 16; i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9':
			v = v<<4 | uint64(c-'0')
		case c >= 'a' && c <= 'f':
			v = v<<4 | uint64(c-'a'+10)
		default:
			v <<= 4
		}
	}
	return v
}

// has reports whether the trace already stores a span with this id.
func (e *traceEntry) has(key uint64, id string) bool {
	if e.ids != nil {
		_, ok := e.ids[key]
		return ok
	}
	for i := range e.spans {
		if e.spans[i].SpanID == id {
			return true
		}
	}
	return false
}

// NewMemStore returns the in-memory store.
func NewMemStore(cfg Config) SpanStore {
	s := &memStore{
		cfg:      cfg,
		tagIndex: make(map[string]map[string]struct{}),
	}
	for i := range s.shards {
		s.shards[i] = &shard{traces: make(map[string]*traceEntry)}
	}
	return s
}

// shardFor picks a shard from a trace id.
//
// FNV-1a over the id's bytes rather than Go's map hash, because the id is
// already uniformly-distributed random hex — any cheap mixing function spreads
// it evenly, and this one has no per-process seed, which keeps a trace's shard
// assignment reproducible while debugging.
func (s *memStore) shardFor(traceID string) *shard {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(traceID); i++ {
		h ^= uint64(traceID[i])
		h *= prime64
	}
	return s.shards[h%shardCount]
}

// Add records one span.
//
// # Locking
//
// Two paths, deliberately. A span for a trace that already exists takes only
// that trace's shard lock, which is the common case and the one that has to
// scale — most spans join a trace some earlier span created.
//
// Creating a *new* trace additionally serializes on orderMu, because admission
// and eviction have to be atomic with respect to each other. Without that, two
// goroutines can each observe room for one more trace, both insert, and the live
// set exceeds MaxTraces — the exact bound this store exists to enforce. The
// concurrency test caught this: the count settled at 101 with a cap of 100.
//
// Lock order is always orderMu → shard → tagMu/stats. Nothing acquires them in
// the opposite direction, so there is no cycle: Recent and Sweep both release
// orderMu before touching a shard, and deleteTrace is only ever called with no
// shard lock held.
func (s *memStore) Add(span fleet.Span, now time.Time) {
	s.AddSpan(span, now)
}

// AddSpan is Add that reports whether the span was stored. It returns false for
// an invalid span and for one this trace already holds.
func (s *memStore) AddSpan(span fleet.Span, now time.Time) bool {
	// Validation happens here, not only at the HTTP boundary, because every
	// transport funnels into this method and each one would otherwise need to
	// remember to validate. An invalid trace id is not a cosmetic problem: an
	// empty or malformed one becomes its own bucket, and an all-zero one
	// merges unrelated requests into a single fictional trace.
	if !span.Valid() {
		s.stats.mu.Lock()
		s.stats.spansRejected++
		s.stats.mu.Unlock()
		return false
	}

	sh := s.shardFor(span.TraceID)

	// Fast path: the trace is already known.
	sh.mu.Lock()
	if e, ok := sh.traces[span.TraceID]; ok {
		added := s.appendLocked(e, span, now)
		sh.mu.Unlock()
		if !added {
			s.noteDuplicate()
		}
		return added
	}
	sh.mu.Unlock()

	// Slow path: a new trace, admitted under orderMu so the cap holds exactly.
	s.orderMu.Lock()
	sh.mu.Lock()
	// Re-check: another goroutine may have created this trace while this one
	// waited for orderMu.
	e, exists := sh.traces[span.TraceID]
	if !exists {
		e = &traceEntry{
			id:        span.TraceID,
			spans:     make([]fleet.Span, 0, 4),
			firstSeen: now,
		}
		sh.traces[span.TraceID] = e
		s.order = append(s.order, span.TraceID)
	}
	added := s.appendLocked(e, span, now)
	sh.mu.Unlock()

	var evicted int
	for len(s.order) > s.cfg.MaxTraces {
		id := s.order[0]
		// Re-slicing rather than copying: the slice header advances and
		// the backing array is reclaimed when it eventually grows, which
		// avoids an O(n) shift on every single eviction at steady state.
		s.order = s.order[1:]
		s.deleteTrace(id)
		evicted++
	}
	s.orderMu.Unlock()

	if evicted > 0 {
		s.stats.mu.Lock()
		s.stats.tracesEvicted += uint64(evicted)
		s.stats.mu.Unlock()
	}
	if !added {
		s.noteDuplicate()
	}
	return added
}

func (s *memStore) noteDuplicate() {
	s.stats.mu.Lock()
	s.stats.spansDuplicate++
	s.stats.mu.Unlock()
}

// appendLocked adds one span to a trace, honouring MaxSpansPerTrace, and reports
// whether it was new.
//
// Caller holds the trace's shard lock. The tag index is updated here, under that
// lock, and not after releasing it: indexing afterwards left a window in which
// the trace could be evicted between the append and the indexing, and the late
// index entry then pointed at a trace nothing would ever remove.
func (s *memStore) appendLocked(e *traceEntry, span fleet.Span, now time.Time) bool {
	key := spanKey(span.SpanID)
	if e.has(key, span.SpanID) {
		// A retried batch. Deliberately does not refresh lastSeen: replaying old
		// spans must not keep a finished trace alive.
		return false
	}

	if len(e.spans) >= s.cfg.MaxSpansPerTrace {
		// Overwrite the oldest span in place, advancing a cursor: O(1),
		// versus the O(MaxSpansPerTrace) memmove a shift-and-append costs
		// on *every* span once a trace is full. See traceEntry.next.
		//
		// Dropping the oldest rather than the newest is the deliberate
		// half of this: the later spans of a trace are where the failure
		// usually is, and a runaway trace is typically a retry loop whose
		// first hundred spans are identical.
		if e.ids != nil {
			delete(e.ids, spanKey(e.spans[e.next].SpanID))
		}
		e.spans[e.next] = span
		e.next = (e.next + 1) % len(e.spans)
		e.dropped++

		s.stats.mu.Lock()
		s.stats.spansDropped++
		s.stats.mu.Unlock()
	} else {
		e.spans = append(e.spans, span)
	}

	if e.ids != nil {
		e.ids[key] = struct{}{}
	} else if len(e.spans) > linearDedupeMax {
		e.ids = make(map[uint64]struct{}, len(e.spans)*2)
		for i := range e.spans {
			e.ids[spanKey(e.spans[i].SpanID)] = struct{}{}
		}
	}

	e.sum.Store(nil)

	// lastSeen drives TTL eviction, and is deliberately the arrival time of
	// the most recent span: a long-running trace must not be swept while its
	// later hops are still reporting.
	e.lastSeen = now

	s.indexTagsLocked(e, span)
	return true
}

// deleteTrace removes a trace and its tag-index entries unconditionally.
func (s *memStore) deleteTrace(id string) { s.deleteTraceIf(id, nil) }

// deleteTraceIf removes the trace unless cond is non-nil and reports false for it.
// cond runs under the shard's write lock, so it sees the trace as no other goroutine
// can change it: the sweeper decides a trace is idle, and an ingest arriving a
// moment later must win rather than lose its freshly appended span.
func (s *memStore) deleteTraceIf(id string, cond func(*traceEntry) bool) bool {
	sh := s.shardFor(id)
	sh.mu.Lock()
	e := sh.traces[id]
	if e == nil || (cond != nil && !cond(e)) {
		sh.mu.Unlock()
		return false
	}
	delete(sh.traces, id)
	sh.mu.Unlock()

	// Tag index entries must go with the trace, or the index becomes the one
	// unbounded structure in a system whose whole storage story is "bounded". The
	// trace is out of the map, so nothing appends to e any more and its indexed
	// list can be read without the shard lock.
	if len(e.indexed) > 0 {
		s.tagMu.Lock()
		for _, key := range e.indexed {
			if set, ok := s.tagIndex[key]; ok {
				delete(set, id)
				if len(set) == 0 {
					delete(s.tagIndex, key)
				}
			}
		}
		s.tagMu.Unlock()
	}
	return true
}

// indexTagsLocked records this span's tags for tag search (§9C.1). Caller holds the
// trace's shard lock; the lock order shard → tagMu is the documented one.
func (s *memStore) indexTagsLocked(e *traceEntry, span fleet.Span) {
	if len(span.Tags) == 0 {
		return
	}
	s.tagMu.Lock()
	defer s.tagMu.Unlock()
	for k, v := range span.Tags {
		key := k + ":" + v
		set := s.tagIndex[key]
		if set != nil {
			if _, ok := set[e.id]; ok {
				continue
			}
		}
		if len(e.indexed) >= maxIndexedTagsPerTrace {
			// This trace has used its share of the index. Its other spans stay
			// searchable by the tags already recorded.
			continue
		}
		if set == nil {
			set = make(map[string]struct{}, 1)
			s.tagIndex[key] = set
		}
		set[e.id] = struct{}{}
		e.indexed = append(e.indexed, key)
	}
}

// SpanServices maps each span id stored for the trace to its service, without
// assembling the trace.
func (s *memStore) SpanServices(id string) (map[string]string, bool) {
	sh := s.shardFor(id)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	e, ok := sh.traces[id]
	if !ok {
		return nil, false
	}
	out := make(map[string]string, len(e.spans))
	for i := range e.spans {
		out[e.spans[i].SpanID] = e.spans[i].Service
	}
	return out, true
}

// TraceDigests returns the reconciliation-relevant part of every stored span.
func (s *memStore) TraceDigests(id string) ([]spanDigest, bool) {
	sh := s.shardFor(id)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	e, ok := sh.traces[id]
	if !ok {
		return nil, false
	}
	out := make([]spanDigest, len(e.spans))
	for i := range e.spans {
		sp := &e.spans[i]
		out[i] = spanDigest{
			TraceID: sp.TraceID, SpanID: sp.SpanID, ParentSpanID: sp.ParentSpanID,
			Service: sp.Service, DurationMs: sp.DurationMs, Failed: sp.Failed(),
		}
	}
	return out, true
}

// cachedSummary returns the trace's list row, computing it only when a span has
// been appended since the last time. Caller holds the shard's read lock, which is
// what makes storing the result safe: an append needs the write lock to clear it.
func cachedSummary(e *traceEntry) TraceSummary {
	if p := e.sum.Load(); p != nil {
		return *p
	}
	sum := summarize(e)
	e.sum.Store(&sum)
	return sum
}

// Trace assembles and returns one trace.
func (s *memStore) Trace(id string) (Trace, bool) {
	sh := s.shardFor(id)
	sh.mu.RLock()
	e, ok := sh.traces[id]
	if !ok {
		sh.mu.RUnlock()
		return Trace{}, false
	}
	// Copy under the read lock and assemble outside it. Assembly sorts,
	// builds a tree, and walks it for root-cause marking; doing that while
	// holding the lock would block every concurrent ingest for this shard on
	// one dashboard request.
	spans := make([]fleet.Span, len(e.spans))
	copy(spans, e.spans)
	dropped := e.dropped
	firstSeen := e.firstSeen
	sh.mu.RUnlock()

	tr := Assemble(id, spans)
	tr.SpansDropped = dropped
	tr.FirstSeenUnixNano = firstSeen.UnixNano()
	return tr, true
}

// Recent returns matching trace summaries, newest first.
func (s *memStore) Recent(q TraceQuery) []TraceSummary {
	return s.RecentPage(q).Traces
}

// RecentPage returns matching summaries in descending start-time order.
// The cursor is opaque to callers and identifies the last row in the previous
// page, so traces arriving after a page was fetched do not shift its boundary.
func (s *memStore) RecentPage(q TraceQuery) TracePage {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		// Capped because this is a live view feeding a table, and an
		// unbounded limit lets one request copy the entire store.
		limit = 100
	}

	// A tag query is answered from the index rather than by scanning, which is the
	// is the entire reason the index exists: "find everything that touched
	// order 123" must not be O(traces).
	var candidates []string
	if q.TagKey != "" && q.TagValue != "" {
		s.tagMu.Lock()
		for id := range s.tagIndex[q.TagKey+":"+q.TagValue] {
			candidates = append(candidates, id)
		}
		s.tagMu.Unlock()
	} else {
		s.orderMu.Lock()
		candidates = make([]string, len(s.order))
		copy(candidates, s.order)
		s.orderMu.Unlock()
	}

	all := make([]TraceSummary, 0, len(candidates))
	for i := len(candidates) - 1; i >= 0; i-- {
		id := candidates[i]
		sh := s.shardFor(id)
		sh.mu.RLock()
		e, ok := sh.traces[id]
		if !ok {
			// Evicted between snapshotting the queue and reading it.
			// Normal under load, not an error.
			sh.mu.RUnlock()
			continue
		}
		sum := cachedSummary(e)
		sh.mu.RUnlock()

		if matches(sum, q) {
			all = append(all, sum)
		}
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].StartNanoUTC != all[j].StartNanoUTC {
			return all[i].StartNanoUTC > all[j].StartNanoUTC
		}
		return all[i].TraceID > all[j].TraceID
	})
	if q.Cursor != "" {
		if cursor, ok := decodeTraceCursor(q.Cursor); ok {
			start := 0
			for start < len(all) && !beforeCursor(all[start], cursor) {
				start++
			}
			all = all[start:]
		}
	}
	page := TracePage{HasMore: len(all) > limit}
	if len(all) > limit {
		all = all[:limit]
	}
	page.Traces = all
	if page.HasMore && len(all) > 0 {
		page.NextCursor = encodeTraceCursor(traceCursor{Start: all[len(all)-1].StartNanoUTC, ID: all[len(all)-1].TraceID})
	}
	return page
}

func matches(sum TraceSummary, q TraceQuery) bool {
	if q.Service != "" && !sum.hasService(q.Service) {
		return false
	}
	if q.MinServices > 0 && len(sum.Services) < q.MinServices {
		return false
	}
	if q.Status != 0 && sum.Status != q.Status {
		return false
	}
	if q.MinDurationMs > 0 && sum.DurationMs < q.MinDurationMs {
		return false
	}
	if q.OnlyErrors && !sum.HasError {
		return false
	}
	return true
}

func beforeCursor(sum TraceSummary, c traceCursor) bool {
	return sum.StartNanoUTC < c.Start || (sum.StartNanoUTC == c.Start && sum.TraceID < c.ID)
}

func encodeTraceCursor(c traceCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeTraceCursor(s string) (traceCursor, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return traceCursor{}, false
	}
	var c traceCursor
	if err := json.Unmarshal(b, &c); err != nil || c.ID == "" {
		return traceCursor{}, false
	}
	return c, true
}

// Sweep evicts traces idle longer than TraceTTL.
func (s *memStore) Sweep(now time.Time) int {
	cutoff := now.Add(-s.cfg.TraceTTL)

	var expired []string
	for _, sh := range s.shards {
		sh.mu.RLock()
		for id, e := range sh.traces {
			if e.lastSeen.Before(cutoff) {
				expired = append(expired, id)
			}
		}
		sh.mu.RUnlock()
	}
	// The idle test is repeated under the write lock: a span may have arrived
	// between collecting the candidates and deleting them, and a trace that just
	// received a span is not idle.
	removed := expired[:0]
	for _, id := range expired {
		if s.deleteTraceIf(id, func(e *traceEntry) bool { return e.lastSeen.Before(cutoff) }) {
			removed = append(removed, id)
		}
	}
	if len(removed) > 0 {
		s.removeFromOrder(removed)
		s.stats.mu.Lock()
		s.stats.tracesEvicted += uint64(len(removed))
		s.stats.mu.Unlock()
	}
	return len(removed)
}

// removeFromOrder drops swept ids from the eviction queue.
//
// One pass building a fresh slice rather than n removals, so a sweep that expires
// a thousand traces is O(order) rather than O(order × expired).
func (s *memStore) removeFromOrder(ids []string) {
	gone := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		gone[id] = struct{}{}
	}
	s.orderMu.Lock()
	kept := s.order[:0]
	for _, id := range s.order {
		if _, dead := gone[id]; !dead {
			kept = append(kept, id)
		}
	}
	s.order = kept
	s.orderMu.Unlock()
}

// Stats reports store counters.
func (s *memStore) Stats() StoreStats {
	var traces, spans int
	for _, sh := range s.shards {
		sh.mu.RLock()
		traces += len(sh.traces)
		for _, e := range sh.traces {
			spans += len(e.spans)
		}
		sh.mu.RUnlock()
	}
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	return StoreStats{
		Traces:         traces,
		Spans:          spans,
		TracesEvicted:  s.stats.tracesEvicted,
		SpansDropped:   s.stats.spansDropped,
		SpansRejected:  s.stats.spansRejected,
		SpansDuplicate: s.stats.spansDuplicate,
	}
}
