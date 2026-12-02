package observability

// audit_test.go — regression tests for the defects fixed in the diag/observability
// audit. Each one names the behaviour that was wrong, because most of them were
// invisible: nothing failed, a number was quietly wrong or memory quietly grew.

import (
	"strings"
	"testing"
	"time"
)

// TestPublishAllocatesNothingWithoutSubscribers pins two fixes at once: the metric and
// index keys are no longer built as strings on every signal, and the subscriber copy
// of the spans and attributes is no longer made when nobody is subscribed.
func TestPublishAllocatesNothingWithoutSubscribers(t *testing.T) {
	col := NewCollector(Config{Capacity: 64, Metrics: true})
	sig := Signal{
		Source:   SourceEvents,
		Kind:     KindDispatch,
		Name:     "user.created",
		Time:     time.Now(),
		Duration: time.Millisecond,
		Attrs:    map[string]string{"k": "v"},
		Spans:    []Span{{Name: "a", Duration: time.Microsecond, DurationMS: 0.001}},
	}
	col.Publish(sig) // the first publish of a name creates its entries

	if allocs := testing.AllocsPerRun(200, func() { col.Publish(sig) }); allocs != 0 {
		t.Errorf("Publish allocated %v time(s) per signal with no subscriber, want 0", allocs)
	}
}

// TestStatsCountEverySignalWithoutMetrics: Stats is documented as the totals over
// every signal, but they were only counted when per-name metrics were on, so a
// collector built with Metrics false reported zero for everything while its buffer
// filled — and its own diagnostic probe said the counts were "still accurate".
func TestStatsCountEverySignalWithoutMetrics(t *testing.T) {
	col := NewCollector(Config{Capacity: 8, Metrics: false})
	col.Publish(Signal{Source: SourceEvents, Name: "a", Children: 2, Executed: 2})
	col.Publish(Signal{Source: SourceEvents, Name: "a", Failed: true, Err: "x", Async: true})
	col.Publish(Signal{Source: SourceEvents, Name: "b", Cancelled: true})

	st := col.Stats()
	if st.Signals != 3 || st.Failed != 1 || st.Cancelled != 1 || st.Async != 1 || st.Children != 2 || st.Executed != 2 {
		t.Errorf("Stats = %+v, want 3 signals, 1 failed, 1 cancelled, 1 async, 2 children, 2 executed", st)
	}
	if col.Metrics() != nil && len(col.Metrics()) != 0 {
		t.Errorf("Metrics returned %d rows with Metrics disabled", len(col.Metrics()))
	}

	col.Reset()
	if got := col.Stats(); got != (Stats{}) {
		t.Errorf("Stats after Reset = %+v, want zero", got)
	}
}

// TestRateCountsSignalsByWhenTheyFinished: a unit of work that began long ago and has
// only just finished is published now. The rate walked back from the newest signal
// and stopped at the first one whose *start* was outside the window, so one slow
// workflow finishing hid every faster signal published before it.
func TestRateCountsSignalsByWhenTheyFinished(t *testing.T) {
	col := NewCollector(Config{Capacity: 16})
	now := time.Now()

	col.Publish(Signal{Source: SourceEvents, Name: "quick", Time: now.Add(-time.Second), Duration: time.Millisecond})
	col.Publish(Signal{Source: SourceWorkflow, Name: "slow", Time: now.Add(-10 * time.Minute), Duration: 10 * time.Minute})
	col.Publish(Signal{Source: SourceEvents, Name: "quick", Time: now.Add(-500 * time.Millisecond), Duration: time.Millisecond})

	got := col.Rate(30 * time.Second)
	want := 3.0 / 30.0
	if got < want-1e-9 || got > want+1e-9 {
		t.Errorf("Rate(30s) = %v, want %v: all three finished inside the window", got, want)
	}

	// And a signal that finished before the window is still left out.
	col.Publish(Signal{Source: SourceEvents, Name: "old", Time: now.Add(-time.Hour), Duration: time.Second})
	if got := col.Rate(30 * time.Second); got < want-1e-9 || got > want+1e-9 {
		t.Errorf("Rate(30s) = %v after an old signal, want still %v", got, want)
	}
}

// TestMetricForIsTheSameOnEveryCall: with two sources publishing one name, the answer
// was whichever the map iteration reached first, so two reads of one collector could
// name different subsystems.
func TestMetricForIsTheSameOnEveryCall(t *testing.T) {
	col := NewCollector(Config{Capacity: 64, Metrics: true})
	for i := 0; i < 3; i++ {
		col.Publish(Signal{Source: SourceRouter, Name: "user.created"})
	}
	col.Publish(Signal{Source: SourceEvents, Name: "user.created"})

	for i := 0; i < 100; i++ {
		m := col.MetricFor("user.created")
		if m == nil || m.Source != SourceRouter || m.Count != 3 {
			t.Fatalf("call %d: MetricFor = %+v, want the busiest source (router, 3)", i, m)
		}
	}

	// A tie goes to the source that sorts first.
	col.Publish(Signal{Source: SourceEvents, Name: "user.created"})
	col.Publish(Signal{Source: SourceEvents, Name: "user.created"})
	for i := 0; i < 100; i++ {
		if m := col.MetricFor("user.created"); m.Source != SourceEvents {
			t.Fatalf("call %d: tie went to %q, want events", i, m.Source)
		}
	}
}

// TestLastErrorSurvivesEviction: the counters say a name fails; the signal that says
// why is gone as soon as the ring buffer wraps. The metric keeps the last reason.
func TestLastErrorSurvivesEviction(t *testing.T) {
	col := NewCollector(Config{Capacity: 2, Metrics: true})
	failedAt := time.Now().Add(-time.Minute)
	col.Publish(Signal{Source: SourceWorkflow, Name: "checkout", Time: failedAt, Failed: true, Err: "card declined"})
	for i := 0; i < 5; i++ {
		col.Publish(Signal{Source: SourceEvents, Name: "ping"})
	}

	if _, ok := col.ByID(1); ok {
		t.Fatal("the failing signal should have been evicted from a 2-slot buffer")
	}
	m := col.MetricForSource(SourceWorkflow, "checkout")
	if m == nil || m.LastError != "card declined" {
		t.Fatalf("metric = %+v, want LastError to outlive the signal", m)
	}
	if m.LastFailed == nil || !m.LastFailed.Equal(failedAt) {
		t.Errorf("LastFailed = %v, want %v", m.LastFailed, failedAt)
	}
	if ok := col.MetricForSource(SourceEvents, "ping"); ok.LastError != "" || ok.LastFailed != nil {
		t.Errorf("a name that never failed reports a failure: %+v", ok)
	}

	col.Publish(Signal{Source: SourceWorkflow, Name: "checkout", Failed: true, Err: strings.Repeat("é", 600)})
	long := col.MetricForSource(SourceWorkflow, "checkout").LastError
	if len(long) > maxErrorChars {
		t.Errorf("LastError is %d bytes, want at most %d", len(long), maxErrorChars)
	}
	if strings.ContainsRune(long, '\uFFFD') {
		t.Error("LastError was cut inside a multi-byte character")
	}
}

// TestFailingIsNotLimitedToTheBusiestNames: a list of failing names built from the top
// fifty by count hides a rarely-called operation that always fails.
func TestFailingIsNotLimitedToTheBusiestNames(t *testing.T) {
	col := NewCollector(Config{Capacity: 4096, Metrics: true})
	for i := 0; i < 60; i++ {
		name := "busy." + string(rune('a'+i%26)) + string(rune('a'+i/26))
		for j := 0; j < 10; j++ {
			col.Publish(Signal{Source: SourceEvents, Name: name})
		}
	}
	col.Publish(Signal{Source: SourceWorkflow, Name: "rare.broken", Failed: true, Err: "always"})

	for _, m := range col.TopNames(50) {
		if m.Name == "rare.broken" {
			t.Fatal("the test setup is wrong: the rare name is already in the top fifty")
		}
	}
	failing := col.Failing(0)
	if len(failing) != 1 || failing[0].Name != "rare.broken" {
		t.Fatalf("Failing = %+v, want just rare.broken", failing)
	}
	if len(col.Failing(0)) != 1 || col.Failing(1)[0].Name != "rare.broken" {
		t.Error("Failing(n) should cap the list, not change it")
	}
}

func TestFailingOrdersWorstFirst(t *testing.T) {
	col := NewCollector(Config{Capacity: 64, Metrics: true})
	// a: 1 of 10 failed; b: 2 of 2 failed; c: 1 of 1 failed.
	for i := 0; i < 9; i++ {
		col.Publish(Signal{Source: SourceEvents, Name: "a"})
	}
	col.Publish(Signal{Source: SourceEvents, Name: "a", Failed: true})
	col.Publish(Signal{Source: SourceEvents, Name: "b", Failed: true})
	col.Publish(Signal{Source: SourceEvents, Name: "b", Failed: true})
	col.Publish(Signal{Source: SourceEvents, Name: "c", Failed: true})

	var names []string
	for _, m := range col.Failing(0) {
		names = append(names, m.Name)
	}
	if got := strings.Join(names, ","); got != "b,c,a" {
		t.Errorf("order = %s, want b,c,a (rate, then count)", got)
	}
}

// TestPublishFillsWhatProducersLeaveOut: the video handler published Duration without
// DurationMS, so every video request showed 0 ms on the dashboard and in the MCP tools.
func TestPublishFillsWhatProducersLeaveOut(t *testing.T) {
	col := NewCollector(Config{Capacity: 4})
	spans := []Span{{Name: "step", Duration: 2500 * time.Microsecond}, {Name: "done", Duration: time.Millisecond, DurationMS: 1}}
	before := time.Now()
	col.Publish(Signal{Source: SourceHTTP, Name: "video.stream", Duration: 1500 * time.Microsecond, Spans: spans})

	got := col.Snapshot()[0]
	if got.DurationMS != 1.5 {
		t.Errorf("DurationMS = %v, want 1.5", got.DurationMS)
	}
	if got.Spans[0].DurationMS != 2.5 || got.Spans[1].DurationMS != 1 {
		t.Errorf("span DurationMS = %v, %v, want 2.5 and 1", got.Spans[0].DurationMS, got.Spans[1].DurationMS)
	}
	if spans[0].DurationMS != 0 {
		t.Error("Publish wrote into the producer's span slice")
	}
	if got.Time.IsZero() || got.Time.After(before) {
		t.Errorf("Time = %v, want the start of the work (just before now)", got.Time)
	}
}

// TestSubscribingWhileClosingNeverLeavesAnOpenChannel: subscribe checked "closed" before
// taking the lock close drains the map under, so a subscribe that lost the race
// inserted itself into a map nothing would ever close again.
func TestSubscribingWhileClosingNeverLeavesAnOpenChannel(t *testing.T) {
	for i := 0; i < 500; i++ {
		col := NewCollector(Config{Capacity: 2})
		done := make(chan struct{})
		go func() { col.Close(); close(done) }()
		ch, unsub := col.Stream()
		<-done

		select {
		case _, open := <-ch:
			if open {
				t.Fatalf("iteration %d: received a signal that was never published", i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: a stream subscribed during Close was never closed", i)
		}
		unsub()
	}
}

func TestHasSubscribersFollowsSubscribeAndUnsubscribe(t *testing.T) {
	col := NewCollector(Config{Capacity: 2})
	if col.stream.hasSubscribers() {
		t.Fatal("a new collector reports a subscriber")
	}
	_, unsubA := col.Stream()
	_, unsubB := col.Stream()
	unsubA()
	unsubA() // idempotent: a second call must not drive the count negative
	if !col.stream.hasSubscribers() {
		t.Fatal("one subscriber is left but hasSubscribers is false")
	}
	unsubB()
	if col.stream.hasSubscribers() {
		t.Error("hasSubscribers is true with none left")
	}
	_, _ = col.Stream()
	col.Close()
	if col.stream.hasSubscribers() {
		t.Error("hasSubscribers is true after Close")
	}
}

func TestSubscribersStillReceiveACopy(t *testing.T) {
	col := NewCollector(Config{Capacity: 4})
	ch, unsub := col.Stream()
	defer unsub()

	col.Publish(Signal{Source: SourceEvents, Name: "n", Attrs: map[string]string{"a": "1"}, Spans: []Span{{Name: "s"}}})
	got := <-ch
	got.Attrs["a"] = "changed"
	got.Spans[0].Name = "changed"

	stored := col.Snapshot()[0]
	if stored.Attrs["a"] != "1" || stored.Spans[0].Name != "s" {
		t.Error("a subscriber's edit reached the stored signal")
	}
}

// TestDescribePayloadSurvivesAPointerCycle: a pointer to an interface that holds the
// pointer costs no depth, so nothing stopped the walk and the goroutine's stack was
// exhausted — a fatal error Go does not let a program recover from.
func TestDescribePayloadSurvivesAPointerCycle(t *testing.T) {
	p := new(any)
	*p = p

	got := describePayload(p)
	if !strings.Contains(got, "…") {
		t.Errorf("describePayload = %q, want the chain cut off", got)
	}
}

func TestDescribePayloadRendersTimesAndDurationsReadably(t *testing.T) {
	type job struct {
		At   time.Time
		Took time.Duration
		Wait time.Duration
	}
	got := describePayload(job{
		At:   time.Date(2026, 11, 30, 12, 30, 0, 0, time.UTC),
		Took: 1500 * time.Millisecond,
		Wait: 125 * time.Second,
	})
	for _, want := range []string{"At:2026-11-30T12:30:00Z", "Took:1.5s", "Wait:2m05s"} {
		if !strings.Contains(got, want) {
			t.Errorf("describePayload = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "Time{}") || strings.Contains(got, "1500000000") {
		t.Errorf("describePayload still renders the raw form: %q", got)
	}
}

func TestGraphOrderIsStableForEqualNames(t *testing.T) {
	col := NewCollector(Config{Capacity: 16})
	for _, src := range []Source{SourceRouter, SourceEvents, SourceCache} {
		col.Publish(Signal{Source: src, Name: "same"})
	}
	for i := 0; i < 50; i++ {
		g := col.Graph()
		if len(g) != 3 || g[0].Source != SourceCache || g[1].Source != SourceEvents || g[2].Source != SourceRouter {
			t.Fatalf("call %d: sources = %v %v %v, want cache, events, router", i, g[0].Source, g[1].Source, g[2].Source)
		}
	}
}

func TestByIDFindsTheRetainedSignalAndOnlyThat(t *testing.T) {
	col := NewCollector(Config{Capacity: 3})
	for i := 0; i < 5; i++ {
		col.Publish(Signal{Source: SourceEvents, Name: "n"})
	}
	if s, ok := col.ByID(5); !ok || s.ID != 5 {
		t.Errorf("ByID(5) = %+v, %v", s, ok)
	}
	if _, ok := col.ByID(1); ok {
		t.Error("ByID found a signal the buffer evicted")
	}
	if _, ok := col.ByID(99); ok {
		t.Error("ByID found a signal that was never published")
	}
}

// ─── the collector's diagnostic probe ────────────────────────────────────────

func TestProbeSaysWhatFailedAndWhatTheBufferCovers(t *testing.T) {
	col := NewCollector(Config{Capacity: 4, Metrics: true})
	now := time.Now()
	col.Publish(Signal{Source: SourceEvents, Name: "ok", Time: now.Add(-3 * time.Minute), Duration: time.Millisecond})
	col.Publish(Signal{Source: SourceWorkflow, Name: "checkout", Time: now.Add(-time.Minute), Failed: true, Err: "declined"})
	col.Publish(Signal{Source: SourceWorkflow, Name: "checkout", Time: now, Failed: true, Err: "declined"})

	r := col.probe()
	if r.Status != "ok" {
		t.Fatalf("status = %q: a collector that observes failures is not itself degraded", r.Status)
	}
	for _, want := range []string{"3 signal(s)", "2 failed", "3 buffered of 4", "/s over the last minute"} {
		if !strings.Contains(r.Summary, want) {
			t.Errorf("summary %q is missing %q", r.Summary, want)
		}
	}
	if r.Detail["buffer_covers"] == nil || r.Detail["failing"] == nil {
		t.Errorf("detail lacks the buffer window or the failing names: %v", r.Detail)
	}
	notes := strings.Join(r.Notes, "\n")
	if !strings.Contains(notes, "2 of 3 signal(s) failed") || !strings.Contains(notes, "workflow/checkout ×2") {
		t.Errorf("notes do not say what failed:\n%s", notes)
	}
	if strings.Contains(notes, "declined") || strings.Contains(r.Summary, "declined") {
		t.Error("the probe carries an error message, which only the masked events endpoint may")
	}
}

func TestProbeWithMetricsOffStillReportsTotals(t *testing.T) {
	col := NewCollector(Config{Capacity: 2, Metrics: false})
	for i := 0; i < 5; i++ {
		col.Publish(Signal{Source: SourceEvents, Name: "n"})
	}
	r := col.probe()
	if r.Detail["signals"] != uint64(5) {
		t.Errorf("signals = %v, want 5", r.Detail["signals"])
	}
	notes := strings.Join(r.Notes, "\n")
	if !strings.Contains(notes, "Per-name metrics are disabled") || !strings.Contains(notes, "ring buffer is full at 2") {
		t.Errorf("notes = %s", notes)
	}
	if !strings.Contains(notes, "3 signal(s) are no longer readable") {
		t.Errorf("the evicted count is wrong: %s", notes)
	}
}
