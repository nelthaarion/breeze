package fleet

// Tests for the per-request hardening: spans for panicking handlers, tags and
// baggage that arrive from concurrent goroutines or from untrusted input, and the
// size bounds on inbound baggage.

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
	"unsafe"

	"github.com/nelthaarion/breeze/v2"
)

func runThrough(tr *Tracer, req *breeze.HTTPRequest, handler breeze.HandlerFunc) *breeze.Context {
	ctx := breeze.NewContext(req.Method, req.Path)
	ctx.Req = req
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{Middleware(tr)}, handler)
	return ctx
}

func newRecordedTracer(sampleRate float64) (*Tracer, *recordingTransport) {
	rt := newRecordingTransport()
	tr := New(TracerConfig{
		Enabled: true, SampleRate: sampleRate,
		ServiceName: "svc", AggregatorURL: "http://aggregator", Transport: rt,
	})
	return tr, rt
}

// A handler that panics is the request most worth a trace. Whether anything
// between the middleware and the engine's recover turns the panic into a
// response depends on where the application installed its recovery middleware,
// so the span is recorded as the panic passes through, and the panic itself must
// continue unchanged.
func TestMiddlewareRecordsAPanickingRequest(t *testing.T) {
	for _, rate := range []float64{1, 0} { // sampled, and errors-only
		t.Run(fmt.Sprintf("rate=%v", rate), func(t *testing.T) {
			tr, rt := newRecordedTracer(rate)
			req := newRequest(breeze.POST, "/orders/9", nil)
			ctx := runThrough(tr, req, func(c *breeze.Context) error {
				Tag(c, "order_id", "9")
				panic("boom: secret-token-123")
			})

			var got any
			func() {
				defer func() { got = recover() }()
				_ = ctx.Next()
			}()
			if got != "boom: secret-token-123" {
				t.Fatalf("the panic was altered on its way through the middleware: %v", got)
			}

			closeTracer(t, tr)
			s := exactlyOne(t, rt.exportedSpans())
			if s.Status != 500 {
				t.Errorf("Status = %d, want 500", s.Status)
			}
			if !strings.Contains(s.Error, "panic") {
				t.Errorf("Error = %q, want it to say the handler panicked", s.Error)
			}
			if strings.Contains(s.Error, "secret") {
				t.Errorf("the panic value leaked into the span: %q", s.Error)
			}
			if s.Tags["order_id"] != "9" {
				t.Errorf("tags set before the panic were lost: %v", s.Tags)
			}
			if got := tr.errorsObserved.Load(); got != 1 {
				t.Errorf("the panic was not counted in the heartbeat's error rate: %d", got)
			}
		})
	}
}

// Handlers fan out. A map written from two goroutines is a fatal error that no
// recover catches, so Tag and Inject from handler goroutines must be safe.
func TestTagAndInjectAreSafeFromHandlerGoroutines(t *testing.T) {
	tr, rt := newRecordedTracer(1)
	req := newRequest(breeze.GET, "/fanout", nil)
	ctx := runThrough(tr, req, func(c *breeze.Context) error {
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				h := http.Header{}
				for i := 0; i < 200; i++ {
					Tag(c, fmt.Sprintf("k%d", (g*7+i)%20), fmt.Sprint(i))
					Inject(c, HTTPHeaderCarrier(h))
				}
			}(g)
		}
		wg.Wait()
		c.Status(200)
		return nil
	})
	if err := ctx.Next(); err != nil {
		t.Fatal(err)
	}
	closeTracer(t, tr)
	s := exactlyOne(t, rt.exportedSpans())
	if len(s.Tags) == 0 || len(s.Tags) > MaxTagsPerSpan {
		t.Errorf("unexpected tag count %d", len(s.Tags))
	}
}

// A tag value is whatever the handler passed in, which is often ctx.Param or a
// header: a view into the connection's read buffer. The span outlives the request,
// so the snapshot has to own its strings.
func TestSpanTagsOwnTheirStrings(t *testing.T) {
	tr, rt := newRecordedTracer(1)
	buf := []byte("order-123")
	view := unsafe.String(&buf[0], len(buf)) // what ctx.Param hands out under zero-copy parsing

	req := newRequest(breeze.GET, "/orders/123", nil)
	ctx := runThrough(tr, req, func(c *breeze.Context) error {
		Tag(c, "order_id", view)
		c.Status(200)
		return nil
	})
	_ = ctx.Next()

	// The connection is recycled: the buffer now holds the next request.
	copy(buf, "XXXXXXXXX")

	closeTracer(t, tr)
	s := exactlyOne(t, rt.exportedSpans())
	if s.Tags["order_id"] != "order-123" {
		t.Errorf("Tags[order_id] = %q: the span kept a view into the recycled read buffer", s.Tags["order_id"])
	}
}

func TestTagTruncationKeepsValidUTF8(t *testing.T) {
	st := &requestState{}
	st.tag("k", strings.Repeat("é", 200)) // two bytes per rune
	v := st.tags["k"]
	if len(v) > MaxTagValueBytes {
		t.Fatalf("value not truncated: %d bytes", len(v))
	}
	if !utf8.ValidString(v) {
		t.Errorf("truncation split a rune: %q", v)
	}
	st.tag(strings.Repeat("é", 100), "v")
	for k := range st.tags {
		if !utf8.ValidString(k) || len(k) > MaxTagKeyBytes {
			t.Errorf("bad truncated key %q (%d bytes)", k, len(k))
		}
	}
}

// --- baggage ----------------------------------------------------------------

func TestBaggageRoundTripsOrdinaryValuesUnchanged(t *testing.T) {
	b := Baggage{"order_id": "123", "tenant": "acme", "plan": "pro-2024.1"}
	s := b.String()
	if s != "order_id=123,plan=pro-2024.1,tenant=acme" {
		t.Fatalf("an ordinary baggage header changed shape: %q", s)
	}
	got, ok := ParseBaggage(s)
	if !ok || len(got) != 3 || got["order_id"] != "123" || got["plan"] != "pro-2024.1" {
		t.Errorf("round trip lost data: %v", got)
	}
}

// Application data ends up in the baggage header. A newline there makes net/http
// refuse to send the request at all, and a comma or '=' makes the receiver read
// one tag as two.
func TestBaggageEncodesUnsafeBytesAndRoundTrips(t *testing.T) {
	hostile := map[string]string{
		"newline":         "line1\r\nInjected-Header: yes",
		"comma_equals":    "a,b=c;d",
		"space_unicode":   "héllo wörld",
		"percent":         "100%",
		"quote_backslash": `say "hi" \o/`,
		"key:colon/slash": "v",
	}
	b := Baggage{}
	for k, v := range hostile {
		b[k] = v
	}
	s := b.String()
	if strings.ContainsAny(s, "\r\n") {
		t.Fatalf("a control character reached the header: %q", s)
	}
	h := http.Header{}
	h.Set(HeaderBaggage, s)
	var sink strings.Builder
	if err := h.Write(&sink); err != nil || strings.Count(sink.String(), "\n") != 1 {
		t.Fatalf("header does not serialise to one line: err=%v %q", err, sink.String())
	}

	got, ok := ParseBaggage(s)
	if !ok {
		t.Fatalf("nothing parsed from %q", s)
	}
	for k, v := range hostile {
		if got[k] != v {
			t.Errorf("round trip of %q: got %q, want %q", k, got[k], v)
		}
	}
}

func TestParseBaggageLeavesInvalidEscapesAlone(t *testing.T) {
	got, _ := ParseBaggage("a=100%,b=x%zzy,c=%4")
	if got["a"] != "100%" || got["b"] != "x%zzy" || got["c"] != "%4" {
		t.Errorf("a sender that never encoded anything must be read as written: %v", got)
	}
}

// The header is attacker-controlled, so what it can make this service build per
// request has to be bounded.
func TestParseBaggageIsBounded(t *testing.T) {
	var many strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&many, "k%d=v,", i)
	}
	got, _ := ParseBaggage(many.String())
	if len(got) > maxBaggageEntries {
		t.Errorf("parsed %d entries, want at most %d", len(got), maxBaggageEntries)
	}

	long := "a=1,b=" + strings.Repeat("x", 20000) + ",c=3"
	got, _ = ParseBaggage(long)
	if _, ok := got["b"]; ok {
		t.Errorf("a value cut off by the size limit was half-accepted")
	}
	if got["a"] != "1" {
		t.Errorf("entries before the limit were lost: %v", got)
	}

	if got, ok := ParseBaggage(strings.Repeat("y", 10000)); ok || got != nil {
		t.Errorf("a single oversized entry produced %v", got)
	}
}

// End to end: a tag that came from user input must not stop this service's own
// outgoing call from being sent.
func TestInjectSurvivesATagFromUserInput(t *testing.T) {
	tr, _ := newRecordedTracer(1)
	defer closeTracer(t, tr)
	req := newRequest(breeze.GET, "/x", nil)
	var hdr http.Header
	ctx := runThrough(tr, req, func(c *breeze.Context) error {
		Tag(c, "q", "evil\r\nX-Injected: 1")
		hdr = http.Header{}
		Inject(c, HTTPHeaderCarrier(hdr))
		c.Status(200)
		return nil
	})
	_ = ctx.Next()

	outReq, err := http.NewRequest("GET", "http://downstream.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	outReq.Header = hdr
	var sink strings.Builder
	if err := outReq.Header.Write(&sink); err != nil {
		t.Fatalf("outgoing headers are not writable: %v", err)
	}
	if strings.Contains(sink.String(), "\nX-Injected") {
		t.Errorf("injected header reached the wire: %q", sink.String())
	}
	// The control characters and the space are percent-encoded; ':' is a legal
	// value character and stays as written.
	if got := hdr.Get(HeaderBaggage); got != "q=evil%0D%0AX-Injected:%201" {
		t.Errorf("unexpected baggage rendering: %q", got)
	}
}
