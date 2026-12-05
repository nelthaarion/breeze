package aggregator

// End to end: a real Tracer exporting through the real httptransport, over real HTTP,
// into a real Aggregator. The pieces are tested one by one elsewhere; this is the test
// that fails if they stop fitting together — the address the transport builds, the
// encoding it sends, what the aggregator does with a retry, and what the Tracer does with
// the answers.

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/fleet"
	"github.com/nelthaarion/breeze/v2/fleet/transport/httptransport"
)

// serveAggregator exposes the aggregator's routes over a real listener. intercept sees
// each ingest request after it has been decoded and may answer it itself (returning a
// status) or let it through (returning 0). afterwards, if it returns a status, replaces
// the aggregator's answer once the aggregator has already processed the request — the
// "accepted, but the response was lost" case.
func serveAggregator(t *testing.T, router *breeze.Router, intercept func(r *http.Request, spans []fleet.Span) int, afterwards func(r *http.Request) int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		if intercept != nil && strings.HasSuffix(r.URL.Path, "/api/spans") {
			plain := body
			if r.Header.Get("Content-Encoding") == "gzip" {
				if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
					plain, _ = io.ReadAll(zr)
				}
			}
			var spans []fleet.Span
			_ = json.Unmarshal(plain, &spans)
			if status := intercept(r, spans); status != 0 {
				w.WriteHeader(status)
				return
			}
		}

		headers := make(map[string]string, len(r.Header))
		for k, v := range r.Header {
			headers[strings.ToLower(k)] = strings.Join(v, ",")
		}
		query, _ := url.ParseQuery(r.URL.RawQuery)
		req := &breeze.HTTPRequest{Method: breeze.Method(r.Method), Path: r.URL.Path, Query: query, Header: headers, Body: body}
		handler, middlewares, params := router.Find(req)
		if handler == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ctx := breeze.NewContext(req.Method, req.Path)
		ctx.Req = req
		ctx.SetParams(params)
		ctx.SetMiddlewareChain(middlewares, handler)
		_ = ctx.Next()

		if afterwards != nil {
			if status := afterwards(r); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		for k, v := range ctx.Res.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(ctx.Res.Status)
		_, _ = w.Write(ctx.Res.Body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func e2eAggregator(t *testing.T, token string) (*Aggregator, *breeze.Router) {
	t.Helper()
	router := breeze.NewRouter()
	cfg := DefaultConfig()
	cfg.ContractValidation = false
	cfg.IngestToken = token
	a := InstallAggregator(nil, router, cfg)
	t.Cleanup(func() { _ = a.Close(t.Context()) })
	return a, router
}

func e2eTracer(t *testing.T, addr, token string, mutate func(*fleet.TracerConfig)) *fleet.Tracer {
	t.Helper()
	cfg := fleet.TracerConfig{
		Enabled: true, ServiceName: "gateway", AggregatorURL: addr, SampleRate: 1,
		FlushInterval: 25 * time.Millisecond, MaxBatchSize: 100,
		Transport: httptransport.NewWithGzip(httptransport.Config{IngestToken: token, ServiceName: "gateway", Timeout: 2 * time.Second}),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	tr := fleet.New(cfg)
	t.Cleanup(func() { _ = tr.Close(t.Context()) })
	return tr
}

func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", d, what)
}

// The first attempt is accepted but its answer is lost; the Tracer, seeing a failure,
// sends the batch again. Counting it twice would put two calls on an edge that saw one.
func TestRetryAfterALostResponseIsCountedOnce(t *testing.T) {
	a, router := e2eAggregator(t, "tok")
	lost := 0
	srv := serveAggregator(t, router, nil, func(r *http.Request) int {
		if strings.HasSuffix(r.URL.Path, "/api/spans") && lost == 0 {
			lost++
			return http.StatusInternalServerError
		}
		return 0
	})
	tr := e2eTracer(t, srv.URL+"/fleet", "tok", nil)

	for _, s := range validAPISpans() {
		tr.RecordSpan(s)
	}
	eventually(t, 5*time.Second, "the retry to land", func() bool { return tr.Metrics().SpansExported == 2 })

	st := a.Store().Stats()
	if st.Spans != 2 || st.SpansDuplicate != 2 {
		t.Errorf("store = %+v, want 2 spans and 2 duplicates recognised", st)
	}
	top := a.Topology().Snapshot()
	if len(top.Edges) != 1 || top.Edges[0].Calls != 1 {
		t.Errorf("edges after a retried batch = %+v, want one edge counted once", top.Edges)
	}
}

// A trailing slash in the configured address, gzip on the wire, and more spans than one
// batch: all of it must arrive.
func TestTracerExportsManyBatchesToATrailingSlashAddress(t *testing.T) {
	a, router := e2eAggregator(t, "")
	srv := serveAggregator(t, router, nil, nil)
	tr := e2eTracer(t, srv.URL+"/fleet/", "", nil)

	const n = 450
	for i := 0; i < n; i++ {
		tr.RecordSpan(fleet.Span{TraceID: nthTID(i), SpanID: nthSID(i), Service: "gateway", Route: "/orders", Method: "POST",
			Status: 200, StartNanoUTC: int64(i + 1), DurationMs: 3, Tags: map[string]string{"order_id": strings.Repeat("x", 40)}})
	}
	eventually(t, 5*time.Second, "all spans to be stored", func() bool { return a.Store().Stats().Spans == n })
	if m := tr.Metrics(); m.SpansDropped != 0 || m.ExportFails != 0 {
		t.Errorf("metrics = %+v: nothing should have failed or been dropped", m)
	}
}

// A wrong token will never succeed. The Tracer must drop those batches, say so, and stay
// able to export — not requeue the same spans at the head of the ring for ever.
func TestTracerDropsBatchesTheAggregatorRefusesForGood(t *testing.T) {
	a, router := e2eAggregator(t, "right-token")
	srv := serveAggregator(t, router, nil, nil)
	tr := e2eTracer(t, srv.URL+"/fleet", "wrong-token", nil)

	for i := 0; i < 20; i++ {
		tr.RecordSpan(fleet.Span{TraceID: nthTID(i), SpanID: nthSID(i), Service: "gateway", Status: 200, StartNanoUTC: 1})
	}
	eventually(t, 5*time.Second, "the refused batch to be dropped", func() bool { return tr.Metrics().SpansDropped > 0 })
	if m := tr.Metrics(); m.SpansBuffered > 0 && m.SpansDropped == 0 {
		t.Errorf("refused spans are stuck in the buffer: %+v", m)
	}
	if got := a.Store().Stats().Spans; got != 0 {
		t.Errorf("%d spans were stored despite the wrong token", got)
	}
}

// The aggregator answers 413 to a batch it considers too big. The Tracer must send smaller
// ones and get every span through, not lose the lot.
func TestTracerSendsSmallerBatchesWhenTheAggregatorSaysTooLarge(t *testing.T) {
	a, router := e2eAggregator(t, "")
	srv := serveAggregator(t, router, func(r *http.Request, spans []fleet.Span) int {
		if len(spans) > 60 {
			return http.StatusRequestEntityTooLarge
		}
		return 0
	}, nil)
	tr := e2eTracer(t, srv.URL+"/fleet", "", func(c *fleet.TracerConfig) { c.MaxBatchSize = 200; c.FlushInterval = 100 * time.Millisecond })

	const n = 400
	for i := 0; i < n; i++ {
		tr.RecordSpan(fleet.Span{TraceID: nthTID(i), SpanID: nthSID(i), Service: "gateway", Status: 200, StartNanoUTC: 1})
	}
	// Two rejections (200 -> 100 -> 50 spans, with the back-off between them) and then
	// the rest goes through.
	eventually(t, 20*time.Second, "every span to arrive in smaller batches", func() bool { return a.Store().Stats().Spans == n })
	if m := tr.Metrics(); m.SpansDropped != 0 {
		t.Errorf("spans were dropped on a size rejection: %+v", m)
	}
}
