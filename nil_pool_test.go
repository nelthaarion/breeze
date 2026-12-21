package breeze

// nil_pool_test.go — a server built without a worker pool.
//
// New(router, nil) is a supported shape: dispatch runs a blocking route on a bare
// goroutine when there is no pool, the WebSocket hub and the pool probe both check
// for nil, and an API that only registers inline routes has no use for workers at
// all. The engine options were the one place that did not agree, and it is the one
// place every server goes through: gnetOptions asked the pool for its worker count
// on the way into Run, so the server died before it bound the port.

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
)

// TestNilWorkerPoolMetricsIsTheZeroSnapshot: a nil pool has no workers and has run
// nothing. Metrics is called by code that only has the *Breeze (the engine options,
// the diagnostics probe), so it answers rather than making each caller guard it.
func TestNilWorkerPoolMetricsIsTheZeroSnapshot(t *testing.T) {
	var p *WorkerPool
	if got := p.Metrics(); got != (WorkerPoolMetrics{}) {
		t.Fatalf("Metrics on a nil pool = %+v, want the zero snapshot", got)
	}
}

func TestPoolProbeWithoutWorkersReportsGoroutineDispatch(t *testing.T) {
	report := New(NewRouter(), nil).poolProbe()
	if report.Status != diag.StatusOff || !strings.Contains(report.Summary, "goroutine") {
		t.Fatalf("expected a disabled pool with goroutine dispatch, got %+v", report)
	}
}

// TestRunWithoutAWorkerPoolLeavesTheLoopCountToMultiCore: with no pool there is no
// worker count to mirror, so Run asks gnet for zero loops, which is gnet's "decide
// from Multicore": one loop, or one per core.
func TestRunWithoutAWorkerPoolLeavesTheLoopCountToMultiCore(t *testing.T) {
	for _, multiCore := range []bool{false, true} {
		seen := captureGnet(t)
		app := New(NewRouter(), nil)
		if err := app.RunOn("127.0.0.1", 8080, multiCore); err != nil {
			t.Fatalf("multiCore=%v: RunOn: %v", multiCore, err)
		}
		_, got, _ := seen()
		if got.NumEventLoop != 0 {
			t.Errorf("multiCore=%v: NumEventLoop = %d, want 0 so that gnet sizes the loops itself",
				multiCore, got.NumEventLoop)
		}
		if got.Multicore != multiCore {
			t.Errorf("Multicore = %v, want %v", got.Multicore, multiCore)
		}
		if !got.Ticker {
			t.Errorf("multiCore=%v: the ticker is off, so the idle and read-header timeouts are too", multiCore)
		}
	}
}

// TestRunWithoutAWorkerPoolHonoursAnExplicitLoopCount: the nil pool only removes the
// default. A loop count set through the EngineConfig is still what gnet is given.
func TestRunWithoutAWorkerPoolHonoursAnExplicitLoopCount(t *testing.T) {
	seen := captureGnet(t)
	app := New(NewRouter(), nil)
	cfg := app.EngineConfig()
	cfg.EventLoops = 3
	app.SetEngineConfig(cfg)
	if err := app.RunOn("127.0.0.1", 8080, true); err != nil {
		t.Fatal(err)
	}
	if _, got, _ := seen(); got.NumEventLoop != 3 {
		t.Fatalf("NumEventLoop = %d, want the configured 3", got.NumEventLoop)
	}
}

// TestServerWithoutAWorkerPoolServesInlineAndBlockingRoutes is the reproduction from
// the report, taken to the end: the server binds, an inline route answers on its
// event loop, a blocking route answers from the bare goroutine dispatch falls back
// to, and Stop still brings it all down.
func TestServerWithoutAWorkerPoolServesInlineAndBlockingRoutes(t *testing.T) {
	port := wsTestPort(t)

	router := NewRouter()
	router.Handle(GET, "/inline", func(ctx *Context) error { return ctx.WriteString("inline") })
	router.HandleBlocking(GET, "/blocking", func(ctx *Context) error { return ctx.WriteString("blocking") })

	app := New(router, nil)
	runErr := make(chan error, 1)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := app.Stop(ctx); err != nil {
			t.Errorf("Stop: %v", err)
		}
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("RunOn returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("RunOn did not return after Stop")
		}
	})
	go func() { runErr <- app.RunOn("127.0.0.1", port, false) }()
	wsWaitForListener(t, port)

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	baseURL := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for _, tc := range []struct {
		path string
		want string
	}{
		{path: "/inline", want: "inline"},
		{path: "/blocking", want: "blocking"},
	} {
		response, err := client.Get(baseURL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		if readErr != nil {
			t.Fatalf("GET %s: read body: %v", tc.path, readErr)
		}
		if closeErr != nil {
			t.Fatalf("GET %s: close body: %v", tc.path, closeErr)
		}
		if response.StatusCode != http.StatusOK || string(body) != tc.want {
			t.Errorf("GET %s: status %d, body %q; want status 200, body %q",
				tc.path, response.StatusCode, body, tc.want)
		}
	}
}
