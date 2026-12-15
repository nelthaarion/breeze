package dashboard

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// These tests share one installed dashboard. Breeze has no Stop, so every Install leaves
// a collector alive for the rest of the test binary, and TestGOMEMLIMIT_CausesMemoryReturnToOS
// asserts the heap of the whole package stays small: a dashboard per test here was enough
// to fail it. Each test gets a bus of its own and a path nothing else uses, and looks for
// its own entries in the shared log tabs.
var (
	requestLogOnce sync.Once
	requestLogColl *Collector
)

func requestLogFixture(t *testing.T) (*Collector, *events.Bus, func()) {
	t.Helper()
	requestLogOnce.Do(func() {
		cfg := DefaultConfig()
		cfg.DisableAuth = true
		requestLogColl = Install(nil, breeze.NewRouter(), cfg)
	})
	bus := events.New()
	detach := requestLogColl.AttachEvents(bus)
	t.Cleanup(detach)
	return requestLogColl, bus, detach
}

// entriesFor returns the log entries of a tab whose message mentions token.
func entriesFor(c *Collector, tab, token string) []LogEntry {
	var out []LogEntry
	for _, e := range c.Logs(tab, 10000) {
		if strings.Contains(e.Message, token) {
			out = append(out, e)
		}
	}
	return out
}

func TestRequestFinishedReachesTheHTTPLogTab(t *testing.T) {
	coll, bus, _ := requestLogFixture(t)

	err := events.EmitBus(bus, events.RequestFinished{
		RequestID: "req-9", Method: "GET", Path: "/rl-http/42", Route: "/rl-http/:id",
		Status: 200, Duration: 1500 * time.Microsecond, BytesWritten: 321,
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := entriesFor(coll, "http", "/rl-http/42")
	if len(logs) != 1 {
		t.Fatalf("http tab has %d entries for the request, want 1: %+v", len(logs), logs)
	}
	want := "GET /rl-http/42 -> 200 (1.5ms) route=/rl-http/:id bytes=321 id=req-9"
	if logs[0].Message != want || logs[0].Source != "http" {
		t.Fatalf("entry = %q (source %q), want %q", logs[0].Message, logs[0].Source, want)
	}
}

func TestRequestLogLineOmitsWhatItDoesNotHave(t *testing.T) {
	got := requestLogLine(events.RequestFinished{Method: "POST", Path: "/x", Route: "/x", Status: 500, Duration: time.Second})
	if got != "POST /x -> 500 (1s)" {
		t.Fatalf("got %q", got)
	}
}

func TestRequestPanickedReachesThePanicTab(t *testing.T) {
	coll, bus, _ := requestLogFixture(t)
	stack := []byte("goroutine 7 [running]:\nmain.handler()\n\t/app/main.go:10 +0x1d\n")
	if err := events.EmitBus(bus, events.RequestPanicked{Method: "POST", Path: "/rl-boom", Value: "kaboom", Stack: stack}); err != nil {
		t.Fatal(err)
	}
	logs := entriesFor(coll, "panic", "/rl-boom")
	if len(logs) != 1 {
		t.Fatalf("panic tab has %d entries for the request, want 1", len(logs))
	}
	msg := logs[0].Message
	if !strings.HasPrefix(msg, "POST /rl-boom: panic: kaboom\ngoroutine 7 [running]:") || !strings.Contains(msg, "main.go:10") {
		t.Fatalf("panic entry = %q", msg)
	}
	if strings.HasSuffix(msg, "\n") {
		t.Fatalf("the entry should not end with a newline: %q", msg)
	}
}

func TestPanicLogLineBoundsAndCutsTheStackAtALine(t *testing.T) {
	var sb strings.Builder
	for sb.Len() < 3*panicStackLogMax {
		sb.WriteString("pkg.function(0x1, 0x2, 0x3)\n\t/src/file.go:123 +0x45\n")
	}
	got := panicLogLine(events.RequestPanicked{Method: "GET", Path: "/", Value: "v", Stack: []byte(sb.String())})
	if len(got) > panicStackLogMax+64 {
		t.Fatalf("panic entry is %d bytes, want about %d at most", len(got), panicStackLogMax)
	}
	// The stack is built from two-line frames; a cut on a line boundary ends on one of
	// the two lines whole, never partway through one.
	if !strings.HasSuffix(got, "+0x45") && !strings.HasSuffix(got, "(0x1, 0x2, 0x3)") {
		t.Fatalf("the stack was cut in the middle of a line: ...%q", got[len(got)-30:])
	}
}

func TestPanicTabStillMasksSecrets(t *testing.T) {
	coll, bus, _ := requestLogFixture(t)
	_ = events.EmitBus(bus, events.RequestPanicked{
		Method: "GET", Path: "/rl-secret", Value: "db failed: password=hunter2 host=db",
		Stack: []byte("goroutine 1 [running]:\nmain.f()\n"),
	})
	logs := entriesFor(coll, "panic", "/rl-secret")
	if len(logs) != 1 || strings.Contains(logs[0].Message, "hunter2") {
		t.Fatalf("a secret reached the panic tab: %+v", logs)
	}
	if !strings.Contains(logs[0].Message, "\n") {
		t.Fatalf("the stack lost its line breaks: %q", logs[0].Message)
	}
}

func TestRequestLogDetachStopsTheBridge(t *testing.T) {
	coll, bus, detach := requestLogFixture(t)
	detach()
	_ = events.EmitBus(bus, events.RequestFinished{Method: "GET", Path: "/rl-gone", Status: 200})
	if n := len(entriesFor(coll, "http", "/rl-gone")); n != 0 {
		t.Fatalf("a detached dashboard still received %d request lines", n)
	}
}

func TestRequestLogDoesNotDuplicateOnReattach(t *testing.T) {
	coll, bus, _ := requestLogFixture(t)
	coll.AttachEvents(bus) // replaces the first attachment; must not stack a second listener
	_ = events.EmitBus(bus, events.RequestFinished{Method: "GET", Path: "/rl-once", Status: 200})
	if n := len(entriesFor(coll, "http", "/rl-once")); n != 1 {
		t.Fatalf("one request produced %d lines after a re-attach, want 1", n)
	}
}
