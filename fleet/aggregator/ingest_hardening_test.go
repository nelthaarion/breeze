package aggregator

// Tests for what the aggregator does with input it should not trust: retries,
// oversized or hostile spans, and unbounded names.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/dashboard"
	"github.com/nelthaarion/breeze/v2/fleet"
)

func newHardeningAggregator(t *testing.T, cfg Config) (*Aggregator, *breeze.Router) {
	t.Helper()
	router := breeze.NewRouter()
	a := InstallAggregator(nil, router, cfg)
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a, router
}

// The Tracer re-sends a batch whose export timed out, including the case where the
// aggregator had in fact accepted it. That must not count anything twice.
func TestAcceptSpansIsIdempotentForARetriedBatch(t *testing.T) {
	a, _ := newHardeningAggregator(t, Config{ContractValidation: false})
	spans := validAPISpans()
	for i := 0; i < 3; i++ { // the original and two retries
		if err := a.AcceptSpans(spans); err != nil {
			t.Fatal(err)
		}
	}
	st := a.Store().Stats()
	if st.Spans != 2 {
		t.Errorf("stored %d spans, want 2", st.Spans)
	}
	if st.SpansDuplicate != 4 {
		t.Errorf("duplicates = %d, want 4 (two spans, two retries)", st.SpansDuplicate)
	}
	top := a.Topology().Snapshot()
	if len(top.Edges) != 1 || top.Edges[0].Calls != 1 {
		t.Errorf("edges = %+v, want one edge counted once", top.Edges)
	}
	for _, n := range top.Nodes {
		if n.Calls != 1 {
			t.Errorf("node %s counted %d calls, want 1", n.Service, n.Calls)
		}
	}
}

func TestIngestResponseReportsDuplicates(t *testing.T) {
	_, router := newHardeningAggregator(t, Config{ContractValidation: false})
	body, _ := json.Marshal(validAPISpans())
	for i, want := range []string{`"accepted":2`, `"accepted":0`} {
		ctx := invoke(t, router, breeze.POST, "/fleet/api/spans", body, nil)
		if ctx.Res.Status != 202 || !strings.Contains(string(ctx.Res.Body), want) {
			t.Fatalf("post %d: status=%d body=%s, want 202 containing %s", i, ctx.Res.Status, ctx.Res.Body, want)
		}
	}
}

// 413, not 400, so the Tracer sends smaller batches instead of throwing this one away.
func TestOversizedBatchIsRefusedWithAStatusTheTracerCanActOn(t *testing.T) {
	a, router := newHardeningAggregator(t, Config{ContractValidation: false})
	spans := make([]fleet.Span, maxSpansPerBatch+1)
	for i := range spans {
		spans[i] = fleet.Span{TraceID: nthTID(i), SpanID: nthSID(i), Service: "s", StartNanoUTC: 1}
	}
	if err := a.AcceptSpans(spans); !errors.Is(err, ErrBatchTooLarge) {
		t.Fatalf("AcceptSpans: %v, want ErrBatchTooLarge", err)
	}
	if a.Store().Stats().Spans != 0 {
		t.Error("part of a refused batch was stored")
	}
	body, _ := json.Marshal(spans)
	ctx := invoke(t, router, breeze.POST, "/fleet/api/spans", body, nil)
	if ctx.Res.Status != 413 {
		t.Errorf("status = %d, want 413", ctx.Res.Status)
	}
}

// A duration of 1.7e308 made the topology's running sum +Inf, after which
// json.Marshal refused to encode the topology — for every viewer, until the
// service was swept ten minutes later.
func TestHostileSpanFieldsAreBoundedAndTheViewsStayEncodable(t *testing.T) {
	a, _ := newHardeningAggregator(t, Config{ContractValidation: false})
	traceID := strings.Repeat("c", 32)
	parent := fleet.Span{
		TraceID: traceID, SpanID: strings.Repeat("1", 16),
		Service: strings.Repeat("s", 5000), Route: strings.Repeat("r", 5000),
		Method: strings.Repeat("m", 100), Status: -5, StartNanoUTC: -1,
		DurationMs: 1.7e308, Error: strings.Repeat("e", 9000),
		Tags:            map[string]string{},
		RequestPayload:  json.RawMessage(`"` + strings.Repeat("x", maxPayloadBytes) + `"`),
		ResponsePayload: json.RawMessage(`1`),
	}
	for i := 0; i < 500; i++ {
		parent.Tags[fmt.Sprintf("key%03d", i)] = strings.Repeat("v", 1000)
	}
	child := parent
	child.SpanID = strings.Repeat("2", 16)
	child.ParentSpanID = parent.SpanID
	child.Service = "downstream"
	child.Tags = nil
	child.DurationMs = 1.7e308

	if err := a.AcceptSpans([]fleet.Span{parent, child}); err != nil {
		t.Fatal(err)
	}
	if err := a.AcceptSpans([]fleet.Span{child}); err != nil { // and a retry
		t.Fatal(err)
	}

	tr, ok := a.Store().Trace(traceID)
	if !ok || len(tr.Roots) != 1 {
		t.Fatalf("trace = %+v ok=%v", tr, ok)
	}
	root := tr.Roots[0]
	if len(root.Service) > maxServiceNameLen || len(root.Route) > maxRouteLen ||
		len(root.Method) > maxMethodLen || len(root.Error) > maxErrorLen {
		t.Errorf("a field was stored at full size: service=%d route=%d method=%d error=%d",
			len(root.Service), len(root.Route), len(root.Method), len(root.Error))
	}
	if len(root.Tags) > maxTagsIngested {
		t.Errorf("%d tags stored, want at most %d", len(root.Tags), maxTagsIngested)
	}
	for k, v := range root.Tags {
		if len(k) > maxTagKeyLen || len(v) > maxTagValueLen {
			t.Fatalf("tag stored at full size: %d/%d bytes", len(k), len(v))
		}
	}
	if len(root.RequestPayload) != 0 {
		t.Errorf("an oversized payload was kept: %d bytes", len(root.RequestPayload))
	}
	if root.Status != 0 || root.DurationMs != maxDurationMs || root.StartNanoUTC <= 0 {
		t.Errorf("numeric fields not clamped: status=%d duration=%v start=%d", root.Status, root.DurationMs, root.StartNanoUTC)
	}

	for name, v := range map[string]any{
		"topology":  a.Topology().Snapshot(),
		"trace":     tr,
		"summaries": a.Store().Recent(TraceQuery{}),
	} {
		if _, err := json.Marshal(v); err != nil {
			t.Errorf("%s no longer encodes after hostile input: %v", name, err)
		}
	}
}

func TestTimelineIsBoundedInSizeAndDepth(t *testing.T) {
	// Deep chain, then a wide fan.
	step := dashboard.TimelineStep{ID: "leaf", Name: "leaf"}
	for i := 0; i < 200; i++ {
		step = dashboard.TimelineStep{ID: fmt.Sprint(i), Name: strings.Repeat("n", 1000), Children: []dashboard.TimelineStep{step},
			Metadata: map[string]any{"nested": map[string]any{"a": 1}, "ok": "fine", "big": strings.Repeat("x", 5000)}}
	}
	wide := make([]dashboard.TimelineStep, 2000)
	for i := range wide {
		wide[i] = dashboard.TimelineStep{ID: fmt.Sprint(i), Duration: -4}
	}
	for name, steps := range map[string][]dashboard.TimelineStep{"deep": {step}, "wide": wide} {
		got := sanitizeTimeline(steps)
		count, depth := 0, 0
		var walk func([]dashboard.TimelineStep, int)
		walk = func(ss []dashboard.TimelineStep, d int) {
			if len(ss) > 0 && d > depth {
				depth = d
			}
			for _, s := range ss {
				count++
				if len(s.Name) > maxStepTextLen || s.Duration < 0 {
					t.Fatalf("%s: step not clamped: %d-byte name, duration %d", name, len(s.Name), s.Duration)
				}
				for k, v := range s.Metadata {
					if _, nested := v.(map[string]any); nested {
						t.Fatalf("%s: nested metadata %q survived", name, k)
					}
					if str, ok := v.(string); ok && len(str) > maxStepMetaText {
						t.Fatalf("%s: long metadata survived", name)
					}
				}
				walk(s.Children, d+1)
			}
		}
		walk(got, 1)
		if count > maxTimelineSteps || depth > maxTimelineDepth {
			t.Errorf("%s: %d steps at depth %d survived, limits %d and %d", name, count, depth, maxTimelineSteps, maxTimelineDepth)
		}
	}

	// An ordinary timeline must come back untouched, without a copy.
	ok := []dashboard.TimelineStep{{ID: "1", Name: "db", Duration: 10, Children: []dashboard.TimelineStep{{ID: "2", Name: "query"}}}}
	if got := sanitizeTimeline(ok); &got[0] != &ok[0] {
		t.Error("a timeline within limits was copied")
	}
}

func TestHeartbeatFieldsAreBounded(t *testing.T) {
	nan := func() float64 { var z float64; return z / z }()
	hb := sanitizeHeartbeat(fleet.Heartbeat{
		Service: strings.Repeat("s", 999), InstanceID: strings.Repeat("i", 999), Version: strings.Repeat("v", 999),
		OpenAPIHash: strings.Repeat("h", 999), OpenAPIURL: "http://x/" + strings.Repeat("a", maxURLLen),
		DashboardURL: "http://x/dash", RPS: nan, ErrorRate: 7,
	})
	if len(hb.Service) > maxServiceNameLen || len(hb.InstanceID) > maxInstanceIDLen ||
		len(hb.Version) > maxVersionLen || len(hb.OpenAPIHash) > maxHashLen {
		t.Errorf("a heartbeat field was kept at full size: %+v", hb)
	}
	if hb.OpenAPIURL != "" || hb.DashboardURL != "http://x/dash" {
		t.Errorf("urls: openapi=%q dashboard=%q", hb.OpenAPIURL, hb.DashboardURL)
	}
	if hb.RPS != 0 || hb.ErrorRate != 1 {
		t.Errorf("rates not clamped: rps=%v error_rate=%v", hb.RPS, hb.ErrorRate)
	}
}

// --- store ------------------------------------------------------------------

func newTestMemStore(t *testing.T, cfg Config) *memStore {
	t.Helper()
	return NewMemStore(cfg.withDefaults()).(*memStore)
}

// Tags of spans the circular buffer has overwritten used to stay in the index
// forever, because deletion only looked at the spans still stored.
func TestTagIndexIsEmptyOnceEveryTraceIsGone(t *testing.T) {
	s := newTestMemStore(t, Config{MaxSpansPerTrace: 4, TraceTTL: time.Minute})
	now := time.Now()
	for tr := 0; tr < 20; tr++ {
		for sp := 0; sp < 12; sp++ { // three times the per-trace cap
			span := fleet.Span{TraceID: nthTID(tr), SpanID: nthSID(tr*100 + sp), Service: "svc", Status: 200, StartNanoUTC: 1,
				Tags: map[string]string{"step": fmt.Sprintf("t%d-s%d", tr, sp), "shared": "yes"}}
			s.Add(span, now)
		}
	}
	if len(s.tagIndex) == 0 {
		t.Fatal("test setup indexed nothing")
	}
	if n := s.Sweep(now.Add(2 * time.Minute)); n != 20 {
		t.Fatalf("swept %d traces, want 20", n)
	}
	if len(s.tagIndex) != 0 {
		t.Errorf("%d tag-index entries outlived every trace", len(s.tagIndex))
	}
}

// Indexing used to happen after the shard lock was released, so a trace evicted in
// between left an index entry nothing would ever remove.
func TestTagIndexDoesNotLeakUnderConcurrentEviction(t *testing.T) {
	s := newTestMemStore(t, Config{MaxTraces: 8, MaxSpansPerTrace: 8, TraceTTL: time.Second})
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 1500; i++ {
				n := g*100000 + i
				span := fleet.Span{TraceID: nthTID(n % 64), SpanID: nthSID(n), Service: "s", StartNanoUTC: 1,
					Tags: map[string]string{"k": fmt.Sprint(n % 7), "u": fmt.Sprint(n)}}
				s.Add(span, time.Now())
				if i%50 == 0 {
					s.Sweep(time.Now().Add(time.Hour))
				}
			}
		}(g)
	}
	wg.Wait()
	s.Sweep(time.Now().Add(time.Hour))
	if st := s.Stats(); st.Traces != 0 {
		t.Fatalf("%d traces survived the final sweep", st.Traces)
	}
	s.tagMu.Lock()
	leaked := len(s.tagIndex)
	s.tagMu.Unlock()
	if leaked != 0 {
		t.Errorf("%d tag-index entries point at traces that no longer exist", leaked)
	}
}

func TestStoreRecognisesRetriedSpansAcrossTraceSizes(t *testing.T) {
	s := newTestMemStore(t, Config{MaxSpansPerTrace: 64})
	now := time.Now()
	add := func(i int) bool {
		return s.AddSpan(fleet.Span{TraceID: nthTID(0), SpanID: nthSID(i), Service: "svc", Status: 200, StartNanoUTC: 1}, now)
	}
	for i := 0; i < 40; i++ { // crosses linearDedupeMax into the set-based check
		if !add(i) {
			t.Fatalf("span %d was reported as a duplicate on first sight", i)
		}
	}
	for i := 0; i < 40; i++ {
		if add(i) {
			t.Fatalf("span %d was stored twice", i)
		}
	}
	if st := s.Stats(); st.Spans != 40 || st.SpansDuplicate != 40 {
		t.Errorf("stats = %+v, want 40 spans and 40 duplicates", st)
	}
}

// A retried span must not keep an otherwise finished trace alive.
func TestRetriedSpansDoNotRefreshATraceLifetime(t *testing.T) {
	s := newTestMemStore(t, Config{TraceTTL: time.Minute})
	t0 := time.Now()
	span := traceSpan("1", "1", "", "svc", 200)
	s.Add(span, t0)
	s.Add(span, t0.Add(50*time.Second)) // a late retry
	if n := s.Sweep(t0.Add(90 * time.Second)); n != 1 {
		t.Errorf("trace kept alive by a retry: swept %d", n)
	}
}

// The sweeper decides a trace is idle, then deletes it; a span arriving between the
// two must win.
func TestSweepDoesNotDeleteATraceThatJustReceivedASpan(t *testing.T) {
	s := newTestMemStore(t, Config{TraceTTL: time.Minute})
	t0 := time.Now()
	s.Add(traceSpan("1", "1", "", "svc", 200), t0)
	id := tid("1")
	cutoff := t0.Add(time.Hour).Add(-time.Minute)
	// The candidate was idle when collected; now a span lands.
	s.Add(traceSpan("1", "2", "", "svc", 200), t0.Add(2*time.Hour))
	if s.deleteTraceIf(id, func(e *traceEntry) bool { return e.lastSeen.Before(cutoff) }) {
		t.Error("a trace that had just received a span was deleted")
	}
	if _, ok := s.Trace(id); !ok {
		t.Error("trace is gone")
	}
}

func TestTraceListSeesSpansAppendedAfterItWasCached(t *testing.T) {
	s := newTestMemStore(t, Config{})
	now := time.Now()
	s.Add(traceSpan("1", "1", "", "gateway", 200), now)
	if got := s.Recent(TraceQuery{}); len(got) != 1 || got[0].SpanCount != 1 {
		t.Fatalf("first list = %+v", got)
	}
	s.Add(traceSpan("1", "2", "1", "orders", 500), now)
	got := s.Recent(TraceQuery{})
	if len(got) != 1 || got[0].SpanCount != 2 || !got[0].HasError || len(got[0].Services) != 2 {
		t.Errorf("a cached summary outlived an append: %+v", got)
	}
}

// --- topology ---------------------------------------------------------------

func TestTopologyRefusesServicesBeyondItsCap(t *testing.T) {
	g := NewTopologyGraph(Config{})
	now := time.Now()
	for i := 0; i < maxTopologyNodes+500; i++ {
		g.Observe(fleet.Span{Service: fmt.Sprintf("svc-%d", i), DurationMs: 1}, "", now)
	}
	if nodes, _ := g.Stats(); nodes > maxTopologyNodes {
		t.Errorf("%d nodes, cap is %d", nodes, maxTopologyNodes)
	}
	if g.Dropped() == 0 {
		t.Error("refusals were not counted")
	}
	before := g.Snapshot().Nodes
	g.Observe(fleet.Span{Service: "svc-0", DurationMs: 1}, "", now)
	after := g.Snapshot().Nodes
	var b, a uint64
	for _, n := range before {
		if n.Service == "svc-0" {
			b = n.Calls
		}
	}
	for _, n := range after {
		if n.Service == "svc-0" {
			a = n.Calls
		}
	}
	if a != b+1 {
		t.Errorf("a known service stopped counting once the graph was full: %d -> %d", b, a)
	}
}

func TestTopologyRefusesEdgesBeyondItsCap(t *testing.T) {
	g := NewTopologyGraph(Config{})
	now := time.Now()
	for c := 0; c < 100; c++ {
		for d := 0; d < 100; d++ { // 10,000 distinct pairs
			g.Observe(fleet.Span{Service: fmt.Sprintf("callee-%d", d), DurationMs: 1}, fmt.Sprintf("caller-%d", c), now)
		}
	}
	if _, edges := g.Stats(); edges > maxTopologyEdges {
		t.Errorf("%d edges, cap is %d", edges, maxTopologyEdges)
	}
	if g.Dropped() == 0 {
		t.Error("refused edges were not counted")
	}
}

// The seen-set used to hold every cross-service span for the whole TTL.
func TestSeenSetIsBoundedByGeneration(t *testing.T) {
	g := NewTopologyGraph(Config{})
	g.seenLimit = 100
	now := time.Now()
	for i := 0; i < 10000; i++ {
		g.MarkEdgeSeen(fleet.Span{TraceID: nthTID(i), SpanID: nthSID(i), Service: "b"}, "a", now)
	}
	g.mu.RLock()
	size := len(g.seenCur) + len(g.seenPrev)
	recent := g.seenLocked(spanIdent{nthTID(9999), nthSID(9999)})
	old := g.seenLocked(spanIdent{nthTID(0), nthSID(0)})
	g.mu.RUnlock()
	if size > 200 {
		t.Errorf("seen-set holds %d identities, want at most two generations of 100", size)
	}
	if !recent {
		t.Error("the most recent span was forgotten")
	}
	if old {
		t.Error("the oldest span is still remembered after many generations")
	}
}

// Three hops arriving leaf-first across three batches: every edge is counted
// exactly once, however many times the trace is reconciled.
func TestEdgesAreCountedOnceWhenParentsArriveLast(t *testing.T) {
	a, _ := newHardeningAggregator(t, Config{ContractValidation: false})
	traceID := strings.Repeat("d", 32)
	mk := func(span, parent, svc string) fleet.Span {
		sp := fleet.Span{TraceID: traceID, SpanID: strings.Repeat(span, 16),
			Service: svc, Route: "/r", Method: "GET", Status: 200, StartNanoUTC: 1, DurationMs: 3}
		if parent != "" {
			sp.ParentSpanID = strings.Repeat(parent, 16)
		}
		return sp
	}
	leaf := mk("3", "2", "db")
	mid := mk("2", "1", "orders")
	root := mk("1", "", "gateway")
	for _, batch := range [][]fleet.Span{{leaf}, {mid}, {root}, {leaf, mid, root}} {
		if err := a.AcceptSpans(batch); err != nil {
			t.Fatal(err)
		}
	}
	top := a.Topology().Snapshot()
	if len(top.Edges) != 2 {
		t.Fatalf("edges = %+v, want gateway→orders and orders→db", top.Edges)
	}
	for _, e := range top.Edges {
		if e.Calls != 1 {
			t.Errorf("edge %s→%s counted %d times, want 1", e.Caller, e.Callee, e.Calls)
		}
	}
}
