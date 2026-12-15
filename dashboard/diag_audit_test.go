package dashboard

// diag_audit_test.go — regression tests for the diag/observability audit of the
// dashboard: what its diagnostic probe is allowed to do, and what the Events API
// reports about failures and about the window it reads from.
//
// These share one installed dashboard. Breeze has no Stop, so every Install leaves a
// collector — its buffers and its sampler goroutine — alive for the rest of the test
// binary, and TestGOMEMLIMIT_CausesMemoryReturnToOS asserts the heap stays small. Five
// installs of this file's own were enough to push that test over its limit.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/breeze/v2/events"
	"github.com/nelthaarion/breeze/v2/observability"
)

var (
	auditOnce   sync.Once
	auditRouter *breeze.Router
	auditColl   *Collector
	auditSeq    atomic.Int64
)

// auditFixture returns the dashboard these tests share, with an events collector attached
// and emptied, so each test starts from nothing it did not publish itself.
func auditFixture(t *testing.T) (*breeze.Router, *Collector) {
	t.Helper()
	auditOnce.Do(func() {
		router := breeze.NewRouter()
		cfg := DefaultConfig()
		cfg.DisableAuth = true
		cfg.EventCapacity = 4
		coll := Install(nil, router, cfg)
		coll.AttachEvents(events.New())
		auditRouter, auditColl = router, coll
	})
	col := auditColl.Observability()
	if col == nil {
		t.Fatal("Observability() = nil after AttachEvents")
	}
	col.Reset()
	return auditRouter, auditColl
}

// TestDiagnosticProbeDoesNotRunHealthChecks: the probe wanted the number of registered
// health checks and got it by running RunHealthChecks and counting the results — every
// database ping and upstream request, on every read of /diagnostics, with the diagnostics
// waiting for the slowest. A probe is read when something is already wrong, which is when
// those checks are slowest.
func TestDiagnosticProbeDoesNotRunHealthChecks(t *testing.T) {
	_, c := auditFixture(t)
	before := c.HealthCheckCount()

	var runs atomic.Int32
	for _, name := range []string{"database", "upstream"} {
		c.RegisterHealthCheck(fmt.Sprintf("audit-%s-%d", name, auditSeq.Add(1)), func() (string, string) {
			runs.Add(1)
			return "healthy", ""
		})
	}

	report := c.probe()

	if n := runs.Load(); n != 0 {
		t.Fatalf("reading the diagnostic probe ran %d health check(s); it must only count them", n)
	}
	if got := report.Detail["health_checks"]; got != before+2 {
		t.Errorf("health_checks = %v, want %d", got, before+2)
	}
}

func TestHealthCheckCountAndTrackedRoutesNeedNoWork(t *testing.T) {
	_, c := auditFixture(t)
	base := c.HealthCheckCount()
	c.RegisterHealthCheck(fmt.Sprintf("audit-count-%d", auditSeq.Add(1)), func() (string, string) { return "healthy", "" })
	if got := c.HealthCheckCount(); got != base+1 {
		t.Errorf("HealthCheckCount = %d, want %d", got, base+1)
	}
	if n := c.trackedRouteCount(); n < 0 {
		t.Errorf("trackedRouteCount = %d", n)
	}
}

// TestDiagnosticsEndpointServesTheSharedOverview: the endpoint is diag.Overview, so the
// fields an MCP client decodes cannot drift from the ones this serves.
func TestDiagnosticsEndpointServesTheSharedOverview(t *testing.T) {
	router, _ := auditFixture(t)

	ctx := invokeAPI(t, router, "/dashboard/api/diagnostics")
	var got diag.Overview
	if err := json.Unmarshal(ctx.Res.Body, &got); err != nil {
		t.Fatalf("decode: %v; body=%s", err, ctx.Res.Body)
	}
	if got.Total == 0 || got.Total != got.OK+got.Degraded+got.Off+got.Unknown {
		t.Errorf("counts do not add up: %+v", got)
	}
	for _, key := range []string{`"subsystems"`, `"with_notes"`, `"counting"`, `"unknown"`} {
		if !strings.Contains(string(ctx.Res.Body), key) {
			t.Errorf("the wire format lost %s: %s", key, ctx.Res.Body)
		}
	}
}

// TestEventsListsEveryFailingNameNotOnlyTheBusiest: the metrics rows were the fifty busiest
// names, and every failing list built from them — the Events page, the MCP tool — was
// missing a rarely-called operation that always fails.
func TestEventsListsEveryFailingNameNotOnlyTheBusiest(t *testing.T) {
	router, c := auditFixture(t)

	col := c.Observability()
	for i := 0; i < 60; i++ {
		for j := 0; j < 5; j++ {
			col.Publish(observability.Signal{Source: observability.SourceEvents, Name: "busy." + strconv.Itoa(i)})
		}
	}
	col.Publish(observability.Signal{
		Source: observability.SourceWorkflow, Name: "rare.broken",
		Failed: true, Err: "charge failed: password=hunter2 rejected",
	})

	got := decodeEvents(t, invokeAPI(t, router, "/dashboard/api/events"))

	var rare *eventMetric
	for i := range got.Metrics {
		if got.Metrics[i].Name == "rare.broken" {
			rare = &got.Metrics[i]
		}
	}
	if rare == nil {
		t.Fatalf("a name that always fails is missing from %d metric rows", len(got.Metrics))
	}
	if rare.Source != "workflow" || rare.Failed != 1 {
		t.Errorf("row = %+v, want source workflow and 1 failure", rare)
	}
	if rare.LastError == "" || strings.Contains(rare.LastError, "hunter2") {
		t.Errorf("LastError = %q: want the reason, with the secret masked", rare.LastError)
	}
	if rare.LastFailed == "" {
		t.Error("LastFailed is empty for a name that failed")
	}
}

func TestEventsTotalsDescribeTheBufferWindow(t *testing.T) {
	router, c := auditFixture(t)

	col := c.Observability()
	for i := 0; i < 9; i++ {
		col.Publish(observability.Signal{Source: observability.SourceEvents, Name: "n"})
	}

	tot := decodeEvents(t, invokeAPI(t, router, "/dashboard/api/events")).Totals
	if tot.Capacity != 4 || tot.Buffered != 4 {
		t.Errorf("window = %d of %d, want 4 of 4", tot.Buffered, tot.Capacity)
	}
	if tot.Oldest == "" {
		t.Error("Oldest is empty although the buffer holds signals")
	}
	if tot.Signals != 9 {
		t.Errorf("Signals = %d, want 9: the totals count what the buffer has evicted too", tot.Signals)
	}
}
