package mcp_test

// diag_audit_test.go — the embedded endpoint's probe tells the truth about its own state.

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/breeze/v2/mcp"
)

// TestProbeFollowsTheEndpointFromBoundToServingToClosed: the probe reported a closed endpoint
// as reachable, with its address and "N of N tools" — it holds the server for the life of the
// process, so nothing ever corrected it — and a bound endpoint nobody was serving as healthy,
// although every client of it would time out.
func TestProbeFollowsTheEndpointFromBoundToServingToClosed(t *testing.T) {
	app := breeze.New(breeze.NewRouter(), breeze.NewEventLoopWorkerPool(runtime.NumCPU()))
	port := freePort(t)
	server, _, err := mcp.StartInProcess(app, mcp.InProcessConfig{Port: port, Mode: mcp.ModeAppRuntime, Token: testToken})
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = server.Close()
		}
	})

	// 1. Bound, Serve not called.
	r, found := diag.Get("mcp")
	if !found {
		t.Fatal("no mcp probe is registered")
	}
	if r.Status != diag.StatusDegraded || !strings.Contains(r.Summary, "Serve has not been called") {
		t.Errorf("a bound endpoint nobody serves reported %q: %s", r.Status, r.Summary)
	}

	// 2. Serving.
	go func() { _ = server.Serve() }()
	waitForPort(t, port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, _ = diag.Get("mcp")
		if r.Status == diag.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the serving endpoint never reported ok: %+v", r)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 3. Closed.
	if err := server.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
	r, _ = diag.Get("mcp")
	if r.Status != diag.StatusOff || !strings.Contains(r.Summary, "stopped serving") {
		t.Errorf("a closed endpoint reported %q: %s", r.Status, r.Summary)
	}
	if _, stale := r.Detail["address"]; stale {
		t.Errorf("a closed endpoint still reports an address: %v", r.Detail)
	}
}
