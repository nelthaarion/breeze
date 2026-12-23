package middleware

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/breeze/v2/events"
)

// serve runs one request through mw and then handler, the way the router would.
func serve(mw breeze.HandlerFunc, method breeze.Method, path string, hdr map[string]string, handler breeze.HandlerFunc) (*breeze.Context, error) {
	ctx := breeze.NewContext(method, path)
	for k, v := range hdr {
		ctx.Req.Header[k] = v
	}
	if handler == nil {
		handler = func(c *breeze.Context) error { return c.WriteString("ok") }
	}
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, handler)
	err := ctx.Next()
	return ctx, err
}

func TestAppendLogLineJSONIsAlwaysOneValidLine(t *testing.T) {
	paths := []string{
		"/",
		"/plain/path",
		`/quote"inside`,
		`/back\slash`,
		"/caf\xc3\xa9",
		"/invalid\xff\xfeutf8",
		"/control\x01\x1f\x7f",
		"/tab\tnewline\nreturn\r",
		"/forged\n{\"status\":200}",
		"/" + strings.Repeat("long/", 400),
		"/\u2028\u2029",
	}
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for _, p := range paths {
		line := appendLogLineJSON(nil, start, breeze.GET, p, 200, 42, 1500*time.Microsecond,
			`id"with\quotes`, errors.New("boom \"quoted\"\nsecond line \xff"))
		if line[len(line)-1] != '\n' || strings.Contains(string(line[:len(line)-1]), "\n") {
			t.Fatalf("path %q: the record is not exactly one line: %q", p, line)
		}
		var got struct {
			Time       string `json:"time"`
			Method     string `json:"method"`
			Path       string `json:"path"`
			Status     int    `json:"status"`
			DurationNS int64  `json:"duration_ns"`
			Bytes      int    `json:"bytes"`
			RequestID  string `json:"request_id"`
			Error      string `json:"error"`
		}
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatalf("path %q: not valid JSON: %v\n%s", p, err, line)
		}
		// github.com/nelthaarion/go-json-plus substitutes U+FFFD for every invalid byte, which is the
		// behaviour appendJSONString promises.
		var wantPath string
		quoted, _ := json.Marshal(p)
		_ = json.Unmarshal(quoted, &wantPath)
		if got.Path != wantPath {
			t.Errorf("path %q round-tripped to %q, want %q", p, got.Path, wantPath)
		}
		if got.Method != "GET" || got.Status != 200 || got.Bytes != 42 || got.DurationNS != 1_500_000 {
			t.Errorf("path %q: wrong scalar fields: %+v", p, got)
		}
		if got.Time != "2026-12-07T12:00:00Z" || got.RequestID != `id"with\quotes` {
			t.Errorf("path %q: wrong time/request id: %+v", p, got)
		}
		if !strings.HasPrefix(got.Error, "boom \"quoted\"\nsecond line ") {
			t.Errorf("path %q: wrong error text %q", p, got.Error)
		}
	}
}

func TestAppendJSONStringMatchesEncodingJSON(t *testing.T) {
	// Bytes that are valid on their own must come out exactly as github.com/nelthaarion/go-json-plus
	// writes them, apart from the HTML escapes github.com/nelthaarion/go-json-plus adds and this does not.
	for _, s := range []string{"", "a", "héllo wörld", `"\`, "\x00\x01\x02", "日本語", "\u2028"} {
		got := string(appendJSONString(nil, s))
		var back string
		if err := json.Unmarshal([]byte(got), &back); err != nil || back != s {
			t.Errorf("appendJSONString(%q) = %s, which decodes to %q (%v)", s, got, back, err)
		}
	}
}

func TestTruncateUTF8NeverSplitsACharacter(t *testing.T) {
	s := strings.Repeat("é", 400) // two bytes each
	for n := 0; n < 20; n++ {
		out := truncateUTF8(s, n)
		if len(out) > n {
			t.Fatalf("truncateUTF8(_, %d) returned %d bytes", n, len(out))
		}
		if strings.ToValidUTF8(out, "?") != out {
			t.Fatalf("truncateUTF8(_, %d) split a character: %q", n, out)
		}
	}
}

func TestLoggingJSONThroughTheMiddleware(t *testing.T) {
	out := &lockedBuf{}
	mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Format: LogJSON})

	_, err := serve(mw, breeze.POST, "/orders", map[string]string{"x-request-id": "req-42"},
		func(c *breeze.Context) error { c.Status(201); return c.WriteString("hello") })
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(out.String()), &rec); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	if rec["method"] != "POST" || rec["path"] != "/orders" || rec["status"] != float64(201) ||
		rec["bytes"] != float64(5) || rec["request_id"] != "req-42" {
		t.Fatalf("wrong record: %v", rec)
	}
	if _, has := rec["error"]; has {
		t.Fatalf("an error key appeared for a request that did not fail: %v", rec)
	}
}

func TestLoggingJSONReportsTheChainError(t *testing.T) {
	out := &lockedBuf{}
	mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Format: LogJSON})
	boom := errors.New("upstream said \"no\"")
	_, err := serve(mw, breeze.GET, "/x", nil, func(*breeze.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("the middleware swallowed the chain's error: %v", err)
	}
	var rec map[string]any
	if jerr := json.Unmarshal([]byte(out.String()), &rec); jerr != nil || rec["error"] != boom.Error() {
		t.Fatalf("want the error in the record, got %v (%v)", rec, jerr)
	}
}

func TestLoggingJSONDropsUntrustworthyRequestIDs(t *testing.T) {
	for _, id := range []string{"has space", "tab\there", strings.Repeat("x", requestIDMax+1), "caf\xc3\xa9"} {
		out := &lockedBuf{}
		mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Format: LogJSON})
		if _, err := serve(mw, breeze.GET, "/x", map[string]string{"x-request-id": id}, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "request_id") {
			t.Errorf("request id %q was logged: %s", id, out.String())
		}
	}
}

func TestLoggingSkip(t *testing.T) {
	out := &lockedBuf{}
	var ran atomic.Int32
	mw := LoggingMiddlewareWith(LoggingOptions{
		Output:    out,
		SkipPaths: []string{"/healthz", "/metrics"},
		Skip:      func(c *breeze.Context) bool { return c.Req.Method == breeze.OPTIONS },
	})
	handler := func(c *breeze.Context) error { ran.Add(1); return c.WriteString("ok") }

	for _, r := range []struct {
		method breeze.Method
		path   string
	}{{breeze.GET, "/healthz"}, {breeze.GET, "/metrics"}, {breeze.OPTIONS, "/anything"}} {
		if _, err := serve(mw, r.method, r.path, nil, handler); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != "" {
		t.Fatalf("skipped requests were logged:\n%s", out.String())
	}
	if ran.Load() != 3 {
		t.Fatalf("a skipped request must still reach the handler: ran %d of 3", ran.Load())
	}

	if _, err := serve(mw, breeze.GET, "/api/users", nil, handler); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "GET /api/users -> 200") {
		t.Fatalf("the request that was not skipped was not logged: %q", out.String())
	}
}

func TestLoggingSkippedRequestsPublishNoEvent(t *testing.T) {
	bus := events.New()
	var got atomic.Int32
	events.OnBus(bus, events.RequestFinished{}, func(*events.Context, events.RequestFinished) error {
		got.Add(1)
		return nil
	})
	mw := LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Events: bus, SkipPaths: []string{"/healthz"}})
	_, _ = serve(mw, breeze.GET, "/healthz", nil, nil)
	_, _ = serve(mw, breeze.GET, "/real", nil, nil)
	if got.Load() != 1 {
		t.Fatalf("got %d events, want 1 (the skipped path must publish nothing)", got.Load())
	}
}

func TestLoggingPublishesRequestFinished(t *testing.T) {
	bus := events.New()
	var mu sync.Mutex
	var got []events.RequestFinished
	events.OnBus(bus, events.RequestFinished{}, func(_ *events.Context, e events.RequestFinished) error {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return nil
	})

	router := breeze.NewRouter()
	router.Handle(breeze.GET, "/users/:id", func(c *breeze.Context) error { return c.WriteString("ok") })

	out := &lockedBuf{}
	mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Events: bus, Router: router})

	// The framework's request strings are views into a buffer it reuses. Build the
	// path the same way, then overwrite the buffer after the request: the event must
	// not change with it.
	buf := []byte("/users/42")
	ctx := breeze.NewContext(breeze.GET, unsafe.String(&buf[0], len(buf)))
	ctx.Req.Header["x-request-id"] = "req-7"
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error { return c.WriteString("ok") })
	if err := ctx.Next(); err != nil {
		t.Fatal(err)
	}
	copy(buf, "/XXXXX/XX")

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	e := got[0]
	if e.Method != "GET" || e.Path != "/users/42" || e.Route != "/users/:id" || e.Status != 200 ||
		e.BytesWritten != 2 || e.RequestID != "req-7" || e.Duration < 0 {
		t.Fatalf("wrong event: %+v", e)
	}
	if !strings.Contains(out.String(), "GET /users/42 -> 200") {
		t.Fatalf("the line was not written alongside the event: %q", out.String())
	}
}

func TestLoggingEventsOnlyMode(t *testing.T) {
	// Output: io.Discard with an Events bus is the "dashboard only" configuration:
	// nothing is formatted, the event is still published.
	bus := events.New()
	var got atomic.Int32
	events.OnBus(bus, events.RequestFinished{}, func(*events.Context, events.RequestFinished) error {
		got.Add(1)
		return nil
	})
	mw := LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Events: bus})
	if _, err := serve(mw, breeze.GET, "/x", nil, nil); err != nil || got.Load() != 1 {
		t.Fatalf("err=%v events=%d, want nil and 1", err, got.Load())
	}
}

// testObserver is an events.Observer that only counts dispatches by event name.
type testObserver struct {
	mu    sync.Mutex
	names map[string]int
}

func (o *testObserver) OnEventStart(i events.DispatchInfo) {
	o.mu.Lock()
	if o.names == nil {
		o.names = map[string]int{}
	}
	o.names[i.EventName]++
	o.mu.Unlock()
}
func (o *testObserver) OnEventEnd(events.DispatchResult)     {}
func (o *testObserver) OnListenerStart(events.ListenerCall)  {}
func (o *testObserver) OnListenerEnd(events.ListenerOutcome) {}

func TestLoggingEventsReachAnObserverWithoutListeners(t *testing.T) {
	// The dashboard attaches an observer, not a listener. It must see requests.
	bus := events.New()
	obs := &testObserver{}
	bus.SetObserver(obs)
	mw := LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Events: bus})
	for i := 0; i < 3; i++ {
		if _, err := serve(mw, breeze.GET, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	total := 0
	for name, n := range obs.names {
		if strings.Contains(name, "RequestFinished") {
			total += n
		}
	}
	if total != 3 {
		t.Fatalf("observer saw %d RequestFinished dispatches, want 3 (all names: %v)", total, obs.names)
	}
}

type shortLogWriter struct {
	calls int
	err   error
}

func (w *shortLogWriter) Write(p []byte) (int, error) {
	w.calls++
	return len(p) / 2, w.err
}

func TestLoggingCountsAnIncompleteWriteOnce(t *testing.T) {
	before := logWriteFailures.Load()
	t.Cleanup(func() { logWriteFailures.Store(before) })
	for _, writeErr := range []error{nil, io.ErrShortWrite} {
		out := &shortLogWriter{err: writeErr}
		mw := LoggingMiddlewareWith(LoggingOptions{Output: out})
		prev := logWriteFailures.Load()
		ctx, err := serve(mw, breeze.GET, "/ok", nil, nil)
		if err != nil || ctx.Res == nil || ctx.Res.Status != http.StatusOK {
			t.Fatalf("short writer lost response: err=%v res=%+v", err, ctx.Res)
		}
		if out.calls != 1 || logWriteFailures.Load() != prev+1 {
			t.Errorf("short write with error %v: %d writes and %d failures, want one of each",
				writeErr, out.calls, logWriteFailures.Load()-prev)
		}
	}
}

func TestLoggingKeepsTheResultWhenOutputPanics(t *testing.T) {
	before := logWriteFailures.Load()
	t.Cleanup(func() { logWriteFailures.Store(before) })
	bus := events.New()
	var finished []events.RequestFinished
	events.OnBus(bus, events.RequestFinished{}, func(_ *events.Context, e events.RequestFinished) error {
		finished = append(finished, e)
		return nil
	})
	mw := LoggingMiddlewareWith(LoggingOptions{Output: failingWriter{panics: true}, Events: bus})
	handlerErr := errors.New("from handler")
	ctx, err := serve(mw, breeze.GET, "/status", nil, func(c *breeze.Context) error {
		c.Status(http.StatusAccepted)
		if err := c.WriteString("queued"); err != nil {
			return err
		}
		return handlerErr
	})
	if err != handlerErr || ctx.Res == nil || ctx.Res.Status != http.StatusAccepted || string(ctx.Res.Body) != "queued" {
		t.Fatalf("lost handler result: err=%v res=%+v", err, ctx.Res)
	}
	if len(finished) != 1 || finished[0].Status != http.StatusAccepted || finished[0].BytesWritten != int64(len("queued")) {
		t.Fatalf("RequestFinished after writer panic: %+v", finished)
	}
	if got := logWriteFailures.Load(); got != before+1 {
		t.Fatalf("write failures = %d, want %d", got, before+1)
	}
}

func TestLoggingSurvivesAPanickingListener(t *testing.T) {
	bus := events.New()
	events.OnBus(bus, events.RequestFinished{}, func(*events.Context, events.RequestFinished) error {
		panic("listener bug")
	})
	out := &lockedBuf{}
	mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Events: bus})
	ctx, err := serve(mw, breeze.GET, "/x", nil, nil)
	if err != nil {
		t.Fatalf("a listener's panic failed the request: %v", err)
	}
	if ctx.Res == nil || ctx.Res.Status != http.StatusOK {
		t.Fatalf("the response was lost: %+v", ctx.Res)
	}
	if !strings.Contains(out.String(), "GET /x -> 200") {
		t.Fatalf("the line was lost: %q", out.String())
	}
}

// chainRunner replays one handler chain on one Context without allocating, so the
// allocation tests measure the middleware and not the harness.
type chainRunner struct {
	ctx   *breeze.Context
	chain []breeze.HandlerFunc
	last  breeze.HandlerFunc
}

func newChainRunner(mw breeze.HandlerFunc) *chainRunner {
	ctx := breeze.NewContext(breeze.GET, "/api/v1/users/42")
	ctx.Req.Header["x-request-id"] = "req-1"
	ctx.Res = &breeze.HTTPResponse{Status: 200, Body: []byte("ok")}
	return &chainRunner{
		ctx:   ctx,
		chain: make([]breeze.HandlerFunc, 1, 2), // room for the handler, so SetMiddlewareChain appends in place
		last:  func(*breeze.Context) error { return nil },
	}
}

func (r *chainRunner) run(mw breeze.HandlerFunc) {
	r.chain[0] = mw
	r.ctx.SetMiddlewareChain(r.chain, r.last)
	_ = r.ctx.Next()
}

// discardWriter is a writer the compiler cannot see through, so a test using it pays
// the same interface call a real destination would, without the syscall.
type discardWriter struct{ n *atomic.Uint64 }

func (d discardWriter) Write(p []byte) (int, error) { d.n.Add(uint64(len(p))); return len(p), nil }

func TestLoggingHotPathAllocations(t *testing.T) {
	// Allow a full stack-sized line per request plus our own warmup and
	// the AllocsPerRun warmup. Stay below the flush threshold: the logger
	// preallocates two buffers of twice that size even before the first log.
	const runs = 2000
	const threshold = (runs + 3) * lineStack
	var sink atomic.Uint64
	cases := []struct {
		name string
		opts LoggingOptions
	}{
		{"sync text", LoggingOptions{Output: discardWriter{&sink}}},
		{"sync json", LoggingOptions{Output: discardWriter{&sink}, Format: LogJSON}},
		{"buffered text", LoggingOptions{Output: discardWriter{&sink}, Buffered: true, FlushInterval: time.Hour, BufferSize: threshold}},
		{"buffered json", LoggingOptions{Output: discardWriter{&sink}, Buffered: true, Format: LogJSON, FlushInterval: time.Hour, BufferSize: threshold}},
		{"discard", LoggingOptions{Output: io.Discard}},
		{"events with no audience", LoggingOptions{Output: io.Discard, Events: events.New()}},
		{"skipped", LoggingOptions{Output: discardWriter{&sink}, SkipPaths: []string{"/api/v1/users/42"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if raceEnabled && c.opts.Output != nil && !c.opts.Buffered && c.opts.Output != io.Discard {
				t.Skip("the synchronous path takes its line buffer from a sync.Pool, which drops items at random under the race detector")
			}
			if c.opts.Buffered {
				cleanupBufferedLogs(t)
			}
			before := sink.Load()
			mw := LoggingMiddlewareWith(c.opts)
			r := newChainRunner(mw)
			r.run(mw) // warm the timestamp cache and pools
			if n := testing.AllocsPerRun(runs, func() { r.run(mw) }); n != 0 {
				t.Fatalf("%v allocations per request, want 0", n)
			}
			if c.opts.Buffered && sink.Load() != before {
				t.Fatal("buffer flushed during the allocation measurement")
			}
		})
	}
}

func TestLoggingBufferedFlushesOnApplicationStopping(t *testing.T) {
	cleanupBufferedLogs(t)
	out := &lockedBuf{}
	// One line fits below the default threshold. With the timer an hour
	// away, only the shutdown hook should flush it during this test.
	mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Buffered: true, FlushInterval: time.Hour})
	if _, err := serve(mw, breeze.GET, "/last/words", nil, nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "" {
		t.Fatalf("the line was written before any flush: %q", out.String())
	}
	if err := events.Emit(events.ApplicationStopping{Reason: "test", Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "GET /last/words -> 200") {
		t.Fatalf("a graceful shutdown did not flush the buffered logger: %q", out.String())
	}
}

// Shutdown and an explicit flush can overlap. Both must visit every
// registered logger, without duplicating a batch or swapping destinations.
func TestFlushLogsDrainsEachDestinationOnce(t *testing.T) {
	cleanupBufferedLogs(t)
	var a, b lockedBuf
	logOne := func(out *lockedBuf, path string) {
		t.Helper()
		mw := LoggingMiddlewareWith(LoggingOptions{Output: out, Buffered: true, FlushInterval: time.Hour})
		if _, err := serve(mw, breeze.GET, path, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	logOne(&a, "/first")
	logOne(&b, "/second")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(FlushLogs)
	}
	wg.Wait()
	for path, got := range map[string]string{"/first": a.String(), "/second": b.String()} {
		if strings.Count(got, "\n") != 1 || !strings.Contains(got, "GET "+path+" -> 200") {
			t.Errorf("writer for %s received %q, want just its own line", path, got)
		}
	}
}

type failingWriter struct{ panics bool }

func (f failingWriter) Write(p []byte) (int, error) {
	if f.panics {
		panic("writer bug")
	}
	return 0, errors.New("disk full")
}

func TestLoggingWriteFailuresAreCountedNotFatal(t *testing.T) {
	loggingInstalled.Store(true)
	before := logWriteFailures.Load()
	t.Cleanup(func() { logWriteFailures.Store(before) })
	cleanupBufferedLogs(t)

	// Synchronous: the request must still succeed.
	mw := LoggingMiddlewareWith(LoggingOptions{Output: failingWriter{}})
	if _, err := serve(mw, breeze.GET, "/x", nil, nil); err != nil {
		t.Fatalf("a failing log writer failed the request: %v", err)
	}
	if logWriteFailures.Load() != before+1 {
		t.Fatalf("failures = %d, want %d", logWriteFailures.Load(), before+1)
	}

	// Buffered with a writer that panics: the background flush must not take the
	// process down, and the loss must be counted.
	mw = LoggingMiddlewareWith(LoggingOptions{Output: failingWriter{panics: true}, Buffered: true, FlushInterval: time.Hour})
	if _, err := serve(mw, breeze.GET, "/y", nil, nil); err != nil {
		t.Fatal(err)
	}
	FlushLogs()
	FlushLogs() // an empty flush must not retry or count a failed batch again
	if got := logWriteFailures.Load(); got != before+2 {
		t.Fatalf("failures = %d, want %d after one error and one panic", got, before+2)
	}

	rep := loggingProbe()
	if rep.Status != diag.StatusDegraded || rep.Detail["write_failures"] != before+2 {
		t.Fatalf("the probe should report the failed writes as degraded: %+v", rep)
	}
}

func TestLoggingProbeReportsConfiguration(t *testing.T) {
	LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Format: LogJSON, Events: events.New(), SkipPaths: []string{"/a", "/b"}})
	previous := logWriteFailures.Swap(0)
	t.Cleanup(func() { logWriteFailures.Store(previous) })
	rep := loggingProbe()
	if rep.Status != diag.StatusOK {
		t.Fatalf("status = %v: %+v", rep.Status, rep)
	}
	if rep.Detail["format"] != "json" || rep.Detail["publishes_events"] != true || rep.Detail["skip_rules"] != 2 ||
		rep.Detail["lines_discarded"] != true {
		t.Fatalf("configuration missing from the report: %v", rep.Detail)
	}
	if !strings.Contains(strings.ToLower(rep.Summary), "installed") {
		t.Fatalf("summary: %q", rep.Summary)
	}

	LoggingMiddlewareWith(LoggingOptions{Output: io.Discard})
	rep = loggingProbe()
	if len(rep.Notes) == 0 || !strings.Contains(strings.Join(rep.Notes, " "), "no output at all") {
		t.Fatalf("a logger with no output and no events should say so: %+v", rep.Notes)
	}
}

func TestLoggingProbeNamesTheRealConstructor(t *testing.T) {
	was := loggingInstalled.Swap(false)
	defer loggingInstalled.Store(was)
	rep := loggingProbe()
	if rep.Status != diag.StatusOff || !strings.Contains(rep.Summary, "LoggingMiddleware()") {
		t.Fatalf("the not-installed hint must name the function that exists: %+v", rep)
	}
}
