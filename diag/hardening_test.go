package diag

// hardening_test.go — the registry's behaviour when a probe is slow, hostile or
// wrong, and the helpers that keep what a report carries safe to publish.

import (
	"context"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

// isolate gives a test an empty registry and restores the defaults afterwards.
func isolate(t *testing.T) {
	t.Helper()
	reset()
	SetProbeTimeout(0)
	t.Cleanup(func() {
		reset()
		SetProbeTimeout(0)
	})
}

// TestWithDetailDoesNotWriteIntoTheCallersMap: a probe that keeps a prebuilt map
// and adds one conditional key per read used to mutate that map, and two reads
// that overlapped crashed the process with "concurrent map writes".
func TestWithDetailDoesNotWriteIntoTheCallersMap(t *testing.T) {
	base := map[string]any{"a": 1}
	r := OK("s", base).WithDetail("b", 2)

	if _, leaked := base["b"]; leaked {
		t.Fatal("WithDetail wrote its key into the map the report was built from")
	}
	if r.Detail["a"] != 1 || r.Detail["b"] != 2 {
		t.Errorf("Detail = %v, want both keys", r.Detail)
	}

	// The race detector is the assertion here: before the copy this was a
	// concurrent write to one map.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = OK("s", base).WithDetail("k", j)
			}
		}()
	}
	wg.Wait()
}

// TestWithNotesDoesNotShareABackingArray: two reports derived from one base must not
// overwrite each other's last note.
func TestWithNotesDoesNotShareABackingArray(t *testing.T) {
	base := Report{Notes: make([]string, 1, 8)}
	base.Notes[0] = "base"

	a := base.WithNotes("from a")
	b := base.WithNotes("from b")

	if a.Notes[1] != "from a" || b.Notes[1] != "from b" {
		t.Errorf("notes were shared: a=%v b=%v", a.Notes, b.Notes)
	}
	if len(base.Notes) != 1 {
		t.Errorf("the base report changed: %v", base.Notes)
	}
}

func TestHumanDuration(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{0, "0ns"},
		{850 * time.Nanosecond, "850ns"},
		{850 * time.Microsecond, "850µs"},
		{12400 * time.Microsecond, "12.4ms"},
		{3200 * time.Millisecond, "3.2s"},
		{125 * time.Second, "2m05s"},
		{67 * time.Minute, "1h07m"},
		{76 * time.Hour, "3d04h"},
		{-3 * time.Second, "-3.0s"},
	}
	for _, tt := range tests {
		if got := HumanDuration(tt.in); got != tt.want {
			t.Errorf("HumanDuration(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCount(t *testing.T) {
	tests := map[uint64]string{
		0: "0", 7: "7", 999: "999", 1000: "1,000", 12345: "12,345",
		123456: "123,456", 1234567: "1,234,567", 1000000000: "1,000,000,000",
	}
	for in, want := range tests {
		if got := Count(in); got != want {
			t.Errorf("Count(%d) = %q, want %q", in, got, want)
		}
	}
}

// ─── bounded reads ───────────────────────────────────────────────────────────

// TestAProbeThatBlocksCannotHoldTheReadHostage is the reason SetProbeTimeout exists:
// one subsystem waiting on a dead database must not make the endpoint that would
// explain it unanswerable.
func TestAProbeThatBlocksCannotHoldTheReadHostage(t *testing.T) {
	isolate(t)

	release := make(chan struct{})
	Register("stuck", func() Report { <-release; return OK("never reported", nil) })
	Register("fine", func() Report { return OK("fine", nil) })
	SetProbeTimeout(60 * time.Millisecond)

	start := time.Now()
	reports := Snapshot()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Snapshot took %v with a 60ms probe timeout", took)
	}

	byName := map[string]Report{}
	for _, r := range reports {
		byName[r.Subsystem] = r
	}
	if got := byName["fine"]; got.Status != StatusOK {
		t.Errorf("the healthy probe was lost: %+v", got)
	}
	stuck := byName["stuck"]
	if stuck.Status != StatusUnknown {
		t.Errorf("stuck status = %q, want unknown", stuck.Status)
	}
	if !strings.Contains(stuck.Summary, "did not answer within 60.0ms") {
		t.Errorf("summary does not say how long it waited: %q", stuck.Summary)
	}
	if len(stuck.Notes) == 0 {
		t.Error("a probe that did not answer carries no note")
	}

	// A second read must not start a second goroutine behind the first.
	second, _ := Get("stuck")
	if second.Status != StatusUnknown || !strings.Contains(second.Summary, "has not returned yet") {
		t.Errorf("second read of a stuck probe = %+v", second)
	}

	// Once the probe returns it is read normally again.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		r, _ := Get("stuck")
		if r.Status == StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe never recovered: %+v", r)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSnapshotContextStopsWhenTheCallerDoes(t *testing.T) {
	isolate(t)

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	Register("stuck", func() Report { <-release; return OK("x", nil) })

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	reports := SnapshotContext(ctx)
	if time.Since(start) > 2*time.Second {
		t.Fatal("SnapshotContext ignored its context")
	}
	if len(reports) != 1 || reports[0].Status != StatusUnknown {
		t.Fatalf("reports = %+v", reports)
	}
}

// TestUnboundedReadsStillRunOnTheCallingGoroutine pins the default: no timeout, no
// context deadline, probes one after another exactly as before.
func TestUnboundedReadsStillRunOnTheCallingGoroutine(t *testing.T) {
	isolate(t)

	var order []string
	Register("b", func() Report { order = append(order, "b"); return OK("b", nil) })
	Register("a", func() Report { order = append(order, "a"); return OK("a", nil) })

	if got := Snapshot(); len(got) != 2 || got[0].Subsystem != "a" {
		t.Fatalf("Snapshot = %+v", got)
	}
	if strings.Join(order, "") != "ab" {
		t.Errorf("probes ran in order %v, want sorted and sequential", order)
	}
}

func TestSetProbeTimeoutClampsNegative(t *testing.T) {
	t.Cleanup(func() { SetProbeTimeout(0) })
	SetProbeTimeout(-time.Second)
	if ProbeTimeout() != 0 {
		t.Errorf("ProbeTimeout = %v after a negative value", ProbeTimeout())
	}
}

// ─── reports that cannot be encoded ──────────────────────────────────────────

func TestAReportWithANaNIsStillPublishable(t *testing.T) {
	isolate(t)

	Register("rates", func() Report {
		return OK("rates", map[string]any{
			"ok_value":  1,
			"zero_div":  math.NaN(),
			"unbounded": math.Inf(1),
			"channel":   make(chan int),
		})
	})

	r, _ := Get("rates")
	if r.Detail["ok_value"] != 1 {
		t.Errorf("a good value was lost: %v", r.Detail)
	}
	if r.Detail["zero_div"] != "NaN" || r.Detail["unbounded"] != "+Inf" {
		t.Errorf("floats were not replaced by their text: %v", r.Detail)
	}
	if s, _ := r.Detail["channel"].(string); !strings.Contains(s, "chan int") {
		t.Errorf("channel = %v, want its type", r.Detail["channel"])
	}
	if len(r.Notes) != 1 || !strings.Contains(r.Notes[0], "channel") {
		t.Errorf("notes = %v, want one naming the bad keys", r.Notes)
	}
	if !canEncode(r) {
		t.Error("the scrubbed report still cannot be encoded")
	}
}

type badMarshaller struct{}

func (badMarshaller) MarshalJSON() ([]byte, error) { panic("boom") }

func TestAPanickingMarshallerDoesNotTakeTheRegistryDown(t *testing.T) {
	isolate(t)
	Register("m", func() Report { return OK("m", map[string]any{"x": badMarshaller{}, "y": 2}) })

	r, _ := Get("m")
	if r.Status != StatusOK || r.Detail["y"] != 2 {
		t.Errorf("report = %+v", r)
	}
	if _, isString := r.Detail["x"].(string); !isString {
		t.Errorf("x = %v, want replaced", r.Detail["x"])
	}
}

func TestAPanicNoteDoesNotCarryACredential(t *testing.T) {
	isolate(t)
	Register("p", func() Report { panic("connect failed: postgres://app:hunter2@db:5432/app") })

	r, _ := Get("p")
	if r.Status != StatusUnknown {
		t.Fatalf("status = %q", r.Status)
	}
	if strings.Contains(strings.Join(r.Notes, " "), "hunter2") {
		t.Errorf("the panic note carries the password: %v", r.Notes)
	}
}

// ─── redaction ───────────────────────────────────────────────────────────────

func TestRedact(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"plain text untouched", "dial tcp 10.0.0.5:5432: i/o timeout", "dial tcp 10.0.0.5:5432: i/o timeout"},
		{"userinfo password", `pq: failed for "postgres://app:s3cret@db:5432/app"`,
			`pq: failed for "postgres://app:xxxxx@db:5432/app"`},
		{"query token", `Get "https://api.example.com/v1?api_key=sk_live_9f2c&page=2": timeout`,
			`Get "https://api.example.com/v1?api_key=REDACTED&page=2": timeout`},
		{"query keeps ordinary params", "https://x.test/a?keyword=go&limit=5", "https://x.test/a?keyword=go&limit=5"},
		{"bare key param", "https://x.test/a?key=abc123", "https://x.test/a?key=REDACTED"},
		{"bearer", "got 401 for Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.e30.abc", "got 401 for Authorization: Bearer REDACTED"},
		{"prose about bearers is left alone", "a bearer token is required", "a bearer token is required"},
		{"dsn pairs", "host=db user=app password=s3cret dbname=x", "host=db user=app password=REDACTED dbname=x"},
		{"json secret", `body: {"password": "hunter2", "user": "bob"}`, `body: {"password": "REDACTED", "user": "bob"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Redact(tt.in); got != tt.want {
				t.Errorf("Redact(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRedactURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"https://agg.internal:9000/ingest", "https://agg.internal:9000/ingest"},
		{"https://svc:pa55@agg.internal/ingest", "https://svc:xxxxx@agg.internal/ingest"},
		{"https://agg.internal/ingest?token=abc&region=eu", "https://agg.internal/ingest?region=eu&token=REDACTED"},
		{"https://agg.internal/cb#access_token=abc", "https://agg.internal/cb"},
		{"not a url password=hunter2", "not a url password=REDACTED"},
	}
	for _, tt := range tests {
		if got := RedactURL(tt.in); got != tt.want {
			t.Errorf("RedactURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// ─── the shared overview ─────────────────────────────────────────────────────

func TestSummarizeCountsEveryStatusAndHeadlineAddsUp(t *testing.T) {
	DisableCounters()
	t.Cleanup(DisableCounters)

	reports := []Report{
		{Subsystem: "a", Status: StatusOK},
		{Subsystem: "b", Status: StatusDegraded, Notes: []string{"n"}},
		{Subsystem: "c", Status: StatusOff},
		{Subsystem: "d", Status: StatusUnknown},
		{Subsystem: "e", Status: Status("weird")},
	}
	o := Summarize(reports)

	if o.Total != 5 || o.OK != 1 || o.Degraded != 1 || o.Off != 1 || o.Unknown != 2 || o.WithNotes != 1 {
		t.Errorf("counts = %+v", o)
	}
	head := o.Headline()
	for _, want := range []string{"5 subsystem(s)", "1 ok", "1 degraded", "1 off", "2 unknown", "b, d need attention"} {
		if !strings.Contains(head, want) {
			t.Errorf("headline %q is missing %q", head, want)
		}
	}
	joined := strings.Join(o.Notes, "\n")
	for _, want := range []string{"Counted diagnostics are off", `"off"`, `"unknown"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes do not mention %q:\n%s", want, joined)
		}
	}
}

func TestHeadlineOmitsUnknownWhenThereIsNone(t *testing.T) {
	got := Headline(3, 2, 0, 1, 0, nil)
	if got != "3 subsystem(s): 2 ok, 0 degraded, 1 off" {
		t.Errorf("Headline = %q", got)
	}
}

// TestACycledCounterWindowIsExplained: counters keep their values across a disable,
// so counting_since alone overstates a rate. The overview must say so.
func TestACycledCounterWindowIsExplained(t *testing.T) {
	DisableCounters()
	EnableCounters()
	DisableCounters()
	time.Sleep(2 * time.Millisecond)
	EnableCounters()
	t.Cleanup(DisableCounters)

	first := CountersFirst()
	since, on := CountersSince()
	if !on || !first.Before(since) {
		t.Skipf("the window was not cycled in this process (first=%v since=%v)", first, since)
	}
	o := Summarize(nil)
	if !strings.Contains(strings.Join(o.Notes, " "), "turned off and on again") {
		t.Errorf("no note about the cycled window: %v", o.Notes)
	}
}
