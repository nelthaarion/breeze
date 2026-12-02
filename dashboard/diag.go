package dashboard

// diag.go — the dashboard's own probe, and the endpoint that serves every
// subsystem's.
//
// # Two separate things
//
// The probe reports the dashboard: what it captured, whether persistence is
// working, whether anyone is watching. It is one entry in the registry like any
// other.
//
// The endpoint is the read side of the whole registry. GET
// /dashboard/api/diagnostics runs every registered probe and returns the reports,
// which is what makes "what is every subsystem of this process doing" a single
// HTTP call — and therefore a single MCP tool call, since internal/mcp reaches a
// running service through exactly these endpoints.
//
// It is registered under the dashboard's auth like every other API route. A
// diagnostics document names configuration, directory paths and traffic volumes;
// it is not secret, but it is not something to serve to the internet either.
//
// # Counters
//
// Install enables diag's counted diagnostics. A process that installed the
// dashboard has already accepted per-request instrumentation — that is what the
// dashboard is — so the middleware counters that are gated off by default are
// exactly the numbers its operator wants. A process without the dashboard pays
// nothing, and the reports say counting is off rather than showing zeroes.

import (
	"fmt"
	"strings"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
)

// diagName is the registry key, matching the `breeze add dashboard` feature name.
const diagName = "dashboard"

// registerDiagnostics publishes c as the process's dashboard diagnostic.
func (c *Collector) registerDiagnostics() {
	diag.Register(diagName, c.probe)
}

// probe reports the dashboard's state.
func (c *Collector) probe() diag.Report {
	if c == nil {
		return diag.Off("no dashboard collector is registered; call dashboard.Install(app, router, cfg)")
	}
	if !c.cfg.Enabled {
		return diag.Off("the dashboard is installed but Config.Enabled is false, so nothing is "+
			"being captured and the pages render empty").
			WithDetail("base_path", c.cfg.BasePath)
	}

	watchers := 0
	if c.hub != nil {
		watchers = c.hub.clientCount()
	}

	m := c.Metrics()
	traffic := c.trafficPayload()
	notKept := traffic.Unmatched.NotRecorded
	for _, r := range traffic.Routes {
		notKept += r.NotRecorded
	}
	detail := map[string]any{
		"base_path": strings.TrimSuffix(c.cfg.BasePath, "/"),
		// requests_captured is the same figure under the name it had before the count was exact: it is
		// every request counted, not only those kept in full.
		"requests_captured":    c.requestsTotal.Load(),
		"requests_counted":     traffic.Requests,
		"middleware_installed": traffic.Instrumented,
		"client_errors":        traffic.ClientErrors,
		"unmatched_requests":   traffic.Unmatched.Requests,
		"failures_not_kept":    notKept,
		"errors":               c.errorsTotal.Load(),
		"live_watchers":        watchers,
		"buffered_requests":    c.requests.Len(),
		"tracked_routes":       c.trackedRouteCount(),
		"timelines":            c.timelines.Len(),
		"events_attached":      c.EventsAttached(),
		"video_attached":       c.VideoAttached(),
		"db_inspector":         c.DBInspector() != nil,
		"storage_type":         c.cfg.StorageType,
		"auth_enabled":         c.cfg.Username != "",
		"service_token":        c.cfg.ServiceToken != "",
		"fleet_view":           c.cfg.FleetAggregatorURL != "",
		"timeline_enabled":     c.cfg.Timeline,
		"dev_mode":             c.cfg.DevMode,
		"health_checks":        c.HealthCheckCount(),
		"goroutines":           m.Goroutines,
	}
	if !m.Time.IsZero() {
		detail["last_sample"] = m.Time.UTC().Format(time.RFC3339)
	}

	summary := fmt.Sprintf("mounted at %s: %d request(s) counted, %d live watcher(s)",
		detail["base_path"], c.requestsTotal.Load(), watchers)

	var notes []string
	degraded := false
	if !m.Time.IsZero() && time.Since(m.Time) > 5*time.Second {
		degraded = true
		notes = append(notes, fmt.Sprintf("The metrics sampler last ran %s ago. The Performance "+
			"page is showing stale numbers.", time.Since(m.Time).Round(time.Second)))
	}
	if c.cfg.Username == "" {
		degraded = true
		notes = append(notes, "The dashboard has no username configured, so its pages and API are "+
			"unauthenticated. Anyone who can reach this service can read its request log, its "+
			"queries and — if a DB inspector is set — its data.")
	}
	// A dashboard whose middleware was never created counts nothing, and every route then reads
	// zero, which looks exactly like a service nobody has called. That is a fault, not a quiet
	// service, so it degrades the report.
	if !traffic.Instrumented {
		degraded = true
		notes = append(notes, "The dashboard's middleware has not been created, so no request is counted and every "+
			"route reports zero: that is 'not measured', not 'never called'. Add "+
			"router.Use(dashboard.Middleware(coll)) after dashboard.Install.")
	}
	// Every request is counted; a failure is kept in full only within a per-route sample. When the
	// sample has been spent, say so: it is the signature of a flood of one failure, and the reader
	// should know the records are not the whole of it.
	if notKept > 0 {
		notes = append(notes, fmt.Sprintf("%d failed request(s) were counted but not kept in full, because a route "+
			"used its sampling budget for the window (a client enumerating missing ids, a retry loop or a bad deploy produces this). The "+
			"counts are exact; the records are a sample. See the traffic endpoint for each route's counts.", notKept))
	}
	if c.cfg.DevMode {
		notes = append(notes, "DevMode serves the readable, unminified dashboard assets. Correct "+
			"while working on the dashboard itself, a larger download otherwise.")
	}

	if degraded {
		return diag.Degraded(summary, detail).WithNotes(notes...)
	}
	return diag.OK(summary, detail).WithNotes(notes...)
}

// ─── the diagnostics endpoint ────────────────────────────────────────────────

// handleDiagnostics serves every subsystem's report.
//
// The document is diag.Overview, which is also what an embedded MCP endpoint builds from
// the same registry. It is one type and one builder so the two cannot drift — they had:
// one copy lost the dash from a sentence, and the other never mentioned subsystems whose
// status is "unknown".
//
// One query parameter: subsystem=<name> runs a single probe, for a caller that
// knows what it wants and does not need thirteen reports to get it.
func (c *Collector) handleDiagnostics(ctx *breeze.Context) error {
	if name := strings.TrimSpace(ctx.Query("subsystem")); name != "" {
		report, found := diag.Get(name)
		if !found {
			ctx.Status(404)
			return ctx.JSON(map[string]any{
				"error":      fmt.Sprintf("no subsystem named %q is registered", name),
				"registered": diag.Registered(),
			})
		}
		return ctx.JSON(report)
	}

	return ctx.JSON(diag.Summarize(diag.Snapshot()))
}
