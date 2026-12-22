package middleware

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
	"unsafe"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// countingWriter records each Write separately, so a test can tell one write from
// many.
type countingWriter struct {
	mu     sync.Mutex
	writes [][]byte
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, append([]byte(nil), p...))
	return len(p), nil
}

func panicker(v any) breeze.HandlerFunc {
	return func(*breeze.Context) error { panic(v) }
}

func TestRecoveryReportGoesToOutputInOneWrite(t *testing.T) {
	out := &countingWriter{}
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: out})
	ctx, err := serve(mw, breeze.GET, "/boom", nil, panicker("kaboom"))
	if err != nil {
		t.Fatalf("a recovered panic must not surface as an error: %v", err)
	}
	if ctx.Res == nil || ctx.Res.Status != 500 || string(ctx.Res.Body) != "Internal Server Error" {
		t.Fatalf("response = %+v, want a 500 with the standard body", ctx.Res)
	}
	if len(out.writes) != 1 {
		t.Fatalf("the report was written in %d pieces, want 1", len(out.writes))
	}
	report := string(out.writes[0])
	if !strings.HasPrefix(report, "[Breeze][PANIC] kaboom\n") || !strings.Contains(report, "recovery_options_test.go") {
		t.Fatalf("report does not carry the value and a stack:\n%s", report)
	}
}

func TestRecoveryNeverCachesTheErrorResponse(t *testing.T) {
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: &countingWriter{}})

	// Panic before any response exists.
	ctx, _ := serve(mw, breeze.GET, "/a", nil, panicker("x"))
	if got := ctx.GetHeader("Cache-Control"); got != "no-store" {
		t.Errorf("fresh response: Cache-Control = %q, want no-store", got)
	}

	// Panic after the handler had marked the response cacheable.
	ctx, _ = serve(mw, breeze.GET, "/b", nil, func(c *breeze.Context) error {
		_ = c.WriteString("partial")
		c.SetHeader("Cache-Control", "public, max-age=3600")
		panic("after the handler built its response")
	})
	if got := ctx.GetHeader("Cache-Control"); got != "no-store" {
		t.Errorf("partial response: Cache-Control = %q, want no-store (a cached 500 for an hour is the bug)", got)
	}
	if ctx.Res.Status != 500 {
		t.Errorf("status = %d", ctx.Res.Status)
	}
}

func TestRecoveryPublishesRequestPanicked(t *testing.T) {
	bus := events.New()
	var mu sync.Mutex
	var got []events.RequestPanicked
	events.OnBus(bus, events.RequestPanicked{}, func(_ *events.Context, e events.RequestPanicked) error {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return nil
	})
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: &countingWriter{}, Events: bus})

	buf := []byte("/orders/7")
	ctx := breeze.NewContext(breeze.POST, unsafe.String(&buf[0], len(buf)))
	ctx.Req.Header["x-request-id"] = "req-3"
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, panicker(bytes.NewBufferString("a value that is not a string")))
	if err := ctx.Next(); err != nil {
		t.Fatal(err)
	}
	copy(buf, "/XXXXXX/X") // the framework reuses the buffer; the event must not follow it

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	e := got[0]
	if e.Method != "POST" || e.Path != "/orders/7" || e.RequestID != "req-3" {
		t.Fatalf("wrong request fields: %+v", e)
	}
	if v, ok := e.Value.(*bytes.Buffer); !ok || v.String() != "a value that is not a string" {
		t.Fatalf("Value = %#v, want the original panic value", e.Value)
	}
	if !bytes.Contains(e.Stack, []byte("recovery_options_test.go")) {
		t.Fatalf("the event carries no usable stack:\n%s", e.Stack)
	}
}

func TestRecoveryKeepsOriginalPanicWhenOutputPanics(t *testing.T) {
	before := logWriteFailures.Load()
	t.Cleanup(func() { logWriteFailures.Store(before) })
	bus := events.New()
	var panics []events.RequestPanicked
	events.OnBus(bus, events.RequestPanicked{}, func(_ *events.Context, e events.RequestPanicked) error {
		panics = append(panics, e)
		return nil
	})
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: failingWriter{panics: true}, Events: bus})
	ctx, err := serve(mw, breeze.GET, "/boom", nil, panicker("original"))
	if err != nil || ctx.Res == nil || ctx.Res.Status != 500 || string(ctx.Res.Body) != "Internal Server Error" {
		t.Fatalf("lost recovery response: err=%v res=%+v", err, ctx.Res)
	}
	if len(panics) != 1 || panics[0].Value != "original" || len(panics[0].Stack) == 0 {
		t.Fatalf("RequestPanicked after writer panic: %+v", panics)
	}
	if got := logWriteFailures.Load(); got != before+1 {
		t.Fatalf("write failures = %d, want %d", got, before+1)
	}
}

func TestRecoverySurvivesAPanickingListener(t *testing.T) {
	bus := events.New()
	events.OnBus(bus, events.RequestPanicked{}, func(*events.Context, events.RequestPanicked) error {
		panic("listener bug")
	})
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: &countingWriter{}, Events: bus})
	ctx, err := serve(mw, breeze.GET, "/x", nil, panicker("original"))
	if err != nil || ctx.Res == nil || ctx.Res.Status != 500 {
		t.Fatalf("the original panic was not answered with a 500: err=%v res=%+v", err, ctx.Res)
	}
}

func TestRecoveryAndLoggingWithBrokenOutputInEitherOrder(t *testing.T) {
	// With recovery outside, logging must let the handler panic through.
	// With logging outside, it writes the custom response after recovery.
	out := failingWriter{panics: true}
	for _, tc := range []struct {
		name           string
		loggingOutside bool
		failedWrites   uint64
	}{
		{"recovery first", false, 1},
		{"logging first", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := logWriteFailures.Load()
			t.Cleanup(func() { logWriteFailures.Store(before) })
			var seen any
			recovery := RecoveryMiddlewareWith(RecoveryOptions{
				Output: out,
				Handler: func(ctx *breeze.Context, value any, stack []byte) {
					seen = value
					ctx.Status(503)
					_ = ctx.WriteString("unavailable")
				},
			})
			logger := LoggingMiddlewareWith(LoggingOptions{Output: out})
			chain := []breeze.HandlerFunc{recovery, logger}
			if tc.loggingOutside {
				chain[0], chain[1] = logger, recovery
			}
			ctx := breeze.NewContext(breeze.GET, "/status")
			ctx.SetMiddlewareChain(chain, panicker("handler failed"))
			if err := ctx.Next(); err != nil {
				t.Fatal(err)
			}
			if seen != "handler failed" || ctx.Res == nil || ctx.Res.Status != 503 || string(ctx.Res.Body) != "unavailable" {
				t.Fatalf("recovered %v, response %+v", seen, ctx.Res)
			}
			if got := logWriteFailures.Load() - before; got != tc.failedWrites {
				t.Errorf("failed writes = %d, want %d", got, tc.failedWrites)
			}
		})
	}
}

func TestRecoveryCustomHandler(t *testing.T) {
	var seen any
	var seenStack []byte
	mw := RecoveryMiddlewareWith(RecoveryOptions{
		Output: &countingWriter{},
		Handler: func(c *breeze.Context, recovered any, stack []byte) {
			seen, seenStack = recovered, stack
			c.Status(503)
			_ = c.WriteString(`{"error":"unavailable"}`)
		},
	})
	ctx, err := serve(mw, breeze.GET, "/x", nil, panicker("oops"))
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Res.Status != 503 || string(ctx.Res.Body) != `{"error":"unavailable"}` {
		t.Fatalf("the custom response was not used: %d %q", ctx.Res.Status, ctx.Res.Body)
	}
	if seen != "oops" || !bytes.Contains(seenStack, []byte("recovery_options_test.go")) {
		t.Fatalf("handler got value %v and stack %q", seen, seenStack)
	}
}

func TestRecoveryFallsBackWhenTheHandlerFails(t *testing.T) {
	for name, h := range map[string]func(*breeze.Context, any, []byte){
		"panics":         func(*breeze.Context, any, []byte) { panic("handler bug") },
		"writes nothing": func(*breeze.Context, any, []byte) {},
	} {
		mw := RecoveryMiddlewareWith(RecoveryOptions{Output: &countingWriter{}, Handler: h})
		ctx, err := serve(mw, breeze.GET, "/x", nil, panicker("oops"))
		if err != nil || ctx.Res == nil || ctx.Res.Status != 500 || string(ctx.Res.Body) != "Internal Server Error" {
			t.Errorf("handler that %s: err=%v res=%+v, want the default 500", name, err, ctx.Res)
		}
	}
}

func TestRecoveryStillCountsAndRecordsThePanic(t *testing.T) {
	before := recoveredPanics.Load()
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: &countingWriter{}})
	_, _ = serve(mw, breeze.GET, "/x", nil, panicker("count me"))
	if recoveredPanics.Load() != before+1 {
		t.Fatalf("panics recovered = %d, want %d", recoveredPanics.Load(), before+1)
	}
	if last := lastPanic.Load(); last == nil || *last != "count me" {
		t.Fatalf("last panic = %v", last)
	}
}

func TestStoreLastPanicKeepsValidUTF8(t *testing.T) {
	// 150 two-byte characters, so a cut at 300 lands exactly on a boundary, and with
	// a leading ASCII byte every boundary shifts by one: the cut falls mid-character.
	storeLastPanic("a" + strings.Repeat("é", 200))
	got := *lastPanic.Load()
	if !utf8.ValidString(got) {
		t.Fatalf("the stored panic text is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("a truncated value should end with the ellipsis: %q", got)
	}
}

func TestRecoveryWithoutPanicIsTransparent(t *testing.T) {
	mw := RecoveryMiddlewareWith(RecoveryOptions{Output: &countingWriter{}})
	ctx, err := serve(mw, breeze.GET, "/fine", nil, nil)
	if err != nil || ctx.Res == nil || ctx.Res.Status != 200 || string(ctx.Res.Body) != "ok" {
		t.Fatalf("a request that did not panic was changed: err=%v res=%+v", err, ctx.Res)
	}
}
