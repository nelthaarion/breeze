package httptransport

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/fleet"
)

func batch(n int) []fleet.Span {
	out := make([]fleet.Span, n)
	for i := range out {
		out[i] = fleet.Span{
			TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "00f067aa0ba902b7",
			Service: "orders-service", Route: "/orders/:id", Method: "POST",
			Status: 200, StartNanoUTC: 1700000000000000000, DurationMs: 12.5,
			Tags: map[string]string{"order_id": "123", "tenant": "acme"},
		}
	}
	return out
}

// The configured address is what people write in config files. A trailing slash
// used to produce "//api/spans", which the aggregator answers with a 404 that
// the tracer treats as a permanent failure.
func TestExportUsesTheNormalisedAddress(t *testing.T) {
	cases := map[string]func(base string) (addr, wantPath string){
		"trailing slash":     func(b string) (string, string) { return b + "/", "/api/spans" },
		"path with slash":    func(b string) (string, string) { return b + "/fleet/", "/fleet/api/spans" },
		"bare host and port": func(b string) (string, string) { return strings.TrimPrefix(b, "http://"), "/api/spans" },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			got := make(chan received, 1)
			srv := newTestServer(t, http.StatusOK, got)
			defer srv.Close()
			addr, want := mk(srv.URL)
			if err := New(Config{}).ExportSpans(context.Background(), addr, batch(1)); err != nil {
				t.Fatalf("ExportSpans(%q): %v", addr, err)
			}
			if r := <-got; r.path != want {
				t.Errorf("request path = %q, want %q", r.path, want)
			}
		})
	}
}

// Export errors are logged and shown in the dashboard, so they must not carry the
// credentials an operator put in the aggregator address.
func TestExportErrorsDoNotLeakCredentials(t *testing.T) {
	// A closed port: the request fails to connect.
	err := New(Config{}).ExportSpans(context.Background(), "http://svc-user:hunter2@127.0.0.1:1", batch(1))
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "svc-user") {
		t.Errorf("connection error leaks the address credentials: %v", err)
	}

	got := make(chan received, 1)
	srv := newTestServer(t, http.StatusInternalServerError, got)
	defer srv.Close()
	addr := strings.Replace(srv.URL, "http://", "http://svc-user:hunter2@", 1)
	err = New(Config{}).ExportSpans(context.Background(), addr, batch(1))
	var ee *ExportError
	if !errors.As(err, &ee) {
		t.Fatalf("want an ExportError, got %v", err)
	}
	if strings.Contains(ee.URL, "hunter2") || strings.Contains(ee.Error(), "hunter2") {
		t.Errorf("ExportError carries the credentials: %q", ee.Error())
	}
}

func TestPermanentAndTooLargeClassification(t *testing.T) {
	for status, want := range map[int]struct{ perm, big bool }{
		400: {true, false}, 401: {true, false}, 403: {true, false}, 404: {true, false},
		413: {true, true}, 429: {false, false}, 500: {false, false}, 503: {false, false},
	} {
		e := &ExportError{StatusCode: status}
		if e.Permanent() != want.perm || e.TooLarge() != want.big {
			t.Errorf("status %d: Permanent=%v TooLarge=%v, want %v/%v", status, e.Permanent(), e.TooLarge(), want.perm, want.big)
		}
	}
}

// A pooled compressor that kept state between uses would corrupt the second
// batch. Alternate sizes so both the gzip and plain paths run on reused buffers.
func TestGzipPoolReuseKeepsEveryBatchDecodable(t *testing.T) {
	got := make(chan received, 1)
	srv := newTestServer(t, http.StatusOK, got)
	defer srv.Close()
	tr := NewWithGzip(Config{})
	for i, n := range []int{50, 1, 80, 50, 2, 120} {
		if err := tr.ExportSpans(context.Background(), srv.URL, batch(n)); err != nil {
			t.Fatalf("export %d: %v", i, err)
		}
		r := <-got
		if n >= 20 && r.encoding != "gzip" {
			t.Errorf("export %d (%d spans) was not compressed", i, n)
		}
		var spans []fleet.Span
		if err := json.Unmarshal(r.body, &spans); err != nil || len(spans) != n {
			t.Fatalf("export %d: decoded %d spans (err %v), want %d", i, len(spans), err, n)
		}
	}
}

// Compressor state is about a megabyte. Without pooling, every export allocated
// it afresh (820 KB per 200-span export, measured). The server here only discards
// the body: one that decompressed it would put its own allocations in the count.
func TestGzipExportAllocatesLittleOnceWarm(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector, so allocation counts mean nothing")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	tr := NewWithGzip(Config{})
	spans := batch(200)
	export := func() {
		if err := tr.ExportSpans(context.Background(), srv.URL, spans); err != nil {
			t.Fatal(err)
		}
	}
	export() // warm the pools

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const n = 20
	for i := 0; i < n; i++ {
		export()
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / n; per > 128<<10 {
		t.Errorf("a warm gzip export allocates %d KiB, want far below the ~800 KiB a fresh compressor costs", per>>10)
	}
}

func BenchmarkExportSpansGzip(b *testing.B) {
	got := make(chan received, 1)
	srv := newBenchServer(b, got)
	defer srv.Close()
	tr := NewWithGzip(Config{})
	spans := batch(200)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := tr.ExportSpans(context.Background(), srv.URL, spans); err != nil {
			b.Fatal(err)
		}
		<-got
	}
}

// newBenchServer is newTestServer for benchmarks, which have no *testing.T.
func newBenchServer(b *testing.B, out chan<- received) *httptest.Server {
	b.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer zr.Close()
			body = zr
		}
		bb, _ := io.ReadAll(body)
		out <- received{path: r.URL.Path, encoding: r.Header.Get("Content-Encoding"), body: bb}
		w.WriteHeader(http.StatusOK)
	}))
}
