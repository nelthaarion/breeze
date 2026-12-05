package fleet

// Tests for the export loop's throughput and failure handling: early flush when
// a batch fills, draining a whole backlog, Close flushing everything, and
// batches the aggregator rejects for good.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// rejectErr is an export failure the transport reports as permanent, the shape
// httptransport.ExportError has for 400/401/403/404/413.
type rejectErr struct{ tooLarge bool }

func (e *rejectErr) Error() string   { return "rejected by aggregator" }
func (e *rejectErr) Permanent() bool { return true }
func (e *rejectErr) TooLarge() bool  { return e.tooLarge }

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", d, what)
}

// With a flush interval of an hour only the early-flush wake-up can export, so
// this fails if throughput is capped at one batch per tick.
func TestTracerExportsWhenABatchFillsWithoutWaitingForTheTick(t *testing.T) {
	tr := newRecordingTransport()
	tc := New(TracerConfig{
		Enabled: true, ServiceName: "svc", AggregatorURL: "http://x",
		Transport: tr, FlushInterval: time.Hour, MaxBatchSize: 10, SampleRate: 1,
	})
	defer closeTracer(t, tc)

	for i := 0; i < 100; i++ {
		tc.RecordSpan(validSpan())
	}
	waitFor(t, 3*time.Second, "early flush", func() bool { return len(tr.exportedSpans()) >= 90 })
}

// A backlog larger than one batch must go out in one cycle, not one batch per
// tick: this is the 200 spans/s ceiling the original loop had.
func TestTracerDrainsAWholeBacklogPerCycle(t *testing.T) {
	tr := newRecordingTransport()
	tr.setFailure(errors.New("down"))
	tc := New(TracerConfig{
		Enabled: true, ServiceName: "svc", AggregatorURL: "http://x",
		Transport: tr, FlushInterval: 20 * time.Millisecond, MaxBatchSize: 5, SampleRate: 1,
	})
	defer closeTracer(t, tc)

	for i := 0; i < 40; i++ {
		tc.RecordSpan(validSpan())
	}
	waitFor(t, 2*time.Second, "first failed attempt", func() bool { return tc.Metrics().ExportFails > 0 })
	tr.setFailure(nil)

	// Backoff after the failure is one second; after that the 40 buffered spans
	// (eight batches) must all go in a single cycle.
	waitFor(t, 4*time.Second, "backlog export", func() bool { return len(tr.exportedSpans()) == 40 })
	tr.mu.Lock()
	calls := tr.calls
	tr.mu.Unlock()
	if calls > 1+1+8+1 { // failed attempt(s) plus eight batches, with a little slack
		t.Errorf("backlog took %d export calls, want about 8 batches", calls)
	}
}

// Close used to export a single batch and abandon the rest of the ring.
func TestTracerCloseFlushesEveryBufferedBatch(t *testing.T) {
	tr := newRecordingTransport()
	tr.setFailure(errors.New("down"))
	tc := New(TracerConfig{
		Enabled: true, ServiceName: "svc", AggregatorURL: "http://x",
		Transport: tr, FlushInterval: time.Hour, MaxBatchSize: 10, SampleRate: 1,
	})
	for i := 0; i < 47; i++ {
		tc.RecordSpan(validSpan())
	}
	waitFor(t, 2*time.Second, "failed attempt", func() bool { return tc.Metrics().ExportFails > 0 })
	tr.setFailure(nil)

	closeTracer(t, tc)
	if got := len(tr.exportedSpans()); got != 47 {
		t.Fatalf("Close exported %d spans, want all 47", got)
	}
	if m := tc.Metrics(); m.SpansBuffered != 0 {
		t.Errorf("%d spans left buffered after Close", m.SpansBuffered)
	}
}

// A batch the aggregator rejects for good must not be requeued: it would sit at
// the head of the ring and block every later batch behind it forever.
func TestTracerDropsAPermanentlyRejectedBatch(t *testing.T) {
	tr := newRecordingTransport()
	tr.setFailure(&rejectErr{})
	var logMu sync.Mutex
	var logs []string
	tc := New(TracerConfig{
		Enabled: true, ServiceName: "svc", AggregatorURL: "http://x",
		Transport: tr, FlushInterval: time.Hour, MaxBatchSize: 5, SampleRate: 1,
		Logger: func(level, msg, _ string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		},
	})
	defer closeTracer(t, tc)

	for i := 0; i < 5; i++ {
		tc.RecordSpan(validSpan())
	}
	waitFor(t, 2*time.Second, "rejected batch to be dropped", func() bool { return tc.Metrics().SpansDropped == 5 })
	if m := tc.Metrics(); m.SpansBuffered != 0 {
		t.Errorf("rejected spans were requeued: %d still buffered", m.SpansBuffered)
	}
	logMu.Lock()
	defer logMu.Unlock()
	found := false
	for _, l := range logs {
		if strings.HasPrefix(l, "error:") && strings.Contains(l, "dropped 5 span") {
			found = true
		}
	}
	if !found {
		t.Errorf("no error log naming the dropped spans: %q", logs)
	}
}

// A 413 means this batch was too big, not that its spans are bad: halve the
// batch and keep the spans, so one oversized payload cannot cost the others.
func TestTracerHalvesTheBatchWhenTheAggregatorSaysTooLarge(t *testing.T) {
	tr := &sizeLimitedTransport{max: 2}
	tc := New(TracerConfig{
		Enabled: true, ServiceName: "svc", AggregatorURL: "http://x",
		Transport: tr, FlushInterval: time.Hour, MaxBatchSize: 8, SampleRate: 1,
	})
	closeTracer(t, tc) // park the goroutine so the test drives the loop itself
	for i := 0; i < 8; i++ {
		tc.ring.push(validSpan())
	}

	ctx := context.Background()
	for _, wantLimit := range []int{4, 2} {
		if _, err := tc.flushBatch(ctx); err == nil {
			t.Fatal("an oversized batch was accepted")
		}
		if got := tc.batchSize(); got != wantLimit {
			t.Fatalf("batch size = %d, want %d", got, wantLimit)
		}
		if got := tc.ring.len(); got != 8 {
			t.Fatalf("spans lost on a size rejection: %d buffered, want 8", got)
		}
	}
	if m := tc.Metrics(); m.SpansDropped != 0 {
		t.Fatalf("spans were dropped on a size rejection: %d", m.SpansDropped)
	}

	// At the size the aggregator accepts, everything gets through.
	if err := tc.flushAll(ctx); err != nil {
		t.Fatalf("flushAll: %v", err)
	}
	if got := tr.accepted(); got != 8 {
		t.Fatalf("accepted %d spans, want 8", got)
	}

	// Once the aggregator accepts larger batches again, a run of accepted exports
	// grows the batch back instead of leaving it at two for the life of the process.
	tr.setMax(8)
	for i := 0; i < 100; i++ {
		tc.ring.push(validSpan())
	}
	if err := tc.flushAll(ctx); err != nil {
		t.Fatalf("flushAll after the limit was lifted: %v", err)
	}
	if got := tc.batchSize(); got <= 2 {
		t.Errorf("batch size did not recover after accepted exports: %d", got)
	}
}

type sizeLimitedTransport struct {
	mu  sync.Mutex
	max int
	n   int
}

func (s *sizeLimitedTransport) Name() string { return "size-limited" }
func (s *sizeLimitedTransport) Inject(tc TraceContext, b Baggage, c Carrier) {
	InjectInto(tc, b, "", c)
}
func (s *sizeLimitedTransport) Extract(c Carrier) (TraceContext, Baggage, bool) {
	return ExtractFrom(c)
}
func (s *sizeLimitedTransport) ExportSpans(_ context.Context, _ string, spans []Span) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(spans) > s.max {
		return &rejectErr{tooLarge: true}
	}
	s.n += len(spans)
	return nil
}
func (s *sizeLimitedTransport) ExportHeartbeat(context.Context, string, Heartbeat) error { return nil }
func (s *sizeLimitedTransport) setMax(n int) {
	s.mu.Lock()
	s.max = n
	s.mu.Unlock()
}
func (s *sizeLimitedTransport) accepted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// Spans buffered with no way to export them look exactly like a healthy tracer
// until the ring wraps. Say so at startup and in the diagnostics report.
func TestTracerWithoutTransportSaysSo(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	tc := New(TracerConfig{
		Enabled: true, ServiceName: "svc", AggregatorURL: "http://x", SampleRate: 1,
		Logger: func(level, msg, _ string) {
			mu.Lock()
			logs = append(logs, level+": "+msg)
			mu.Unlock()
		},
	})
	defer closeTracer(t, tc)

	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "without a Transport") {
		t.Errorf("no startup warning about the missing transport: %q", joined)
	}
	report := tc.probe()
	if report.Status == "ok" {
		t.Errorf("diagnostics report a tracer with no transport as ok: %+v", report)
	}
}
