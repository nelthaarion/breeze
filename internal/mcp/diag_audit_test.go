package mcp_test

// diag_audit_test.go — end-to-end checks, through the real tools against a real service, of
// what the diag/observability audit changed on the MCP side. The fixtures are the ones the
// neighbouring tests use: a Breeze app with the dashboard installed and, for signals, an
// event bus with listeners that really fail.

import (
	"strings"
	"testing"

	"github.com/nelthaarion/breeze/v2/diag"
)

// TestDiagnoseServiceRejectsAStatusItDoesNotKnow: "healthy" matched nothing and came back as
// "0 of N shown", which reads as "none of them are in that state" — the answer to a
// different question than the one that was asked.
func TestDiagnoseServiceRejectsAStatusItDoesNotKnow(t *testing.T) {
	fx := startFixture(t)

	args := creds(fx.url)
	args["status"] = "healthy"
	_, summary, isErr := callLiveTool(t, "breeze_diagnose_service", args)
	if !isErr {
		t.Fatalf("an unknown status was accepted: %s", summary)
	}
	for _, valid := range []string{"ok", "degraded", "off", "unknown"} {
		if !strings.Contains(summary, valid) {
			t.Errorf("the error does not list %q as a valid status: %s", valid, summary)
		}
	}
}

// TestDiagnoseServiceEscapesTheSubsystemArgument: the name is something an agent typed.
// Appended to the URL raw, "router&x=1" was read by the service as the subsystem "router"
// plus a parameter, and the tool answered with the router's report for a name that is not
// one — the argument was able to change the request, not only fill it in.
func TestDiagnoseServiceEscapesTheSubsystemArgument(t *testing.T) {
	fx := startFixture(t)

	args := creds(fx.url)
	args["subsystem"] = "router&x=1"
	got, summary, isErr := callLiveTool(t, "breeze_diagnose_service", args)
	if !isErr {
		t.Fatalf("a name that is not a subsystem was answered with a report: %v", got)
	}
	if !strings.Contains(summary, "router&x=1") {
		t.Errorf("the not-found answer does not name what was asked for: %s", summary)
	}

	// The real name still works, so the escaping did not break the ordinary case.
	args["subsystem"] = "router"
	if _, summary, isErr := callLiveTool(t, "breeze_diagnose_service", args); isErr {
		t.Errorf("the router subsystem is no longer reachable: %s", summary)
	}
}

// TestDiagnoseServiceHeadlineCountsUnknownSubsystems: a subsystem whose probe returns no
// status is "unknown". The headline listed ok, degraded and off, so two broken probes
// vanished from a line whose parts no longer added up to its total.
func TestDiagnoseServiceHeadlineCountsUnknownSubsystems(t *testing.T) {
	fx := startFixture(t)

	const name = "audit-unknown-probe"
	diag.Register(name, func() diag.Report { return diag.Report{Summary: "returns no status"} })
	t.Cleanup(func() { diag.Unregister(name) })

	_, summary, isErr := callLiveTool(t, "breeze_diagnose_service", creds(fx.url))
	if isErr {
		t.Fatalf("breeze_diagnose_service failed: %s", summary)
	}
	// The text a tool returns is its headline followed by the JSON body, and the body
	// lists every subsystem. Only the first line is the headline.
	headline, _, _ := strings.Cut(summary, "\n")
	if !strings.Contains(headline, "1 unknown") || !strings.Contains(headline, name) {
		t.Errorf("the headline hides a subsystem that cannot answer: %q", headline)
	}
}

// TestGetSignalsReportsWhyANameFailsAndWhoPublishedIt is the observability half, end to
// end: the dashboard's metric rows now carry the publishing source and the last failure, and
// the tool passes them on instead of leaving the agent with a name and a count.
func TestGetSignalsReportsWhyANameFailsAndWhoPublishedIt(t *testing.T) {
	url := startWiredDashboard(t)

	got, summary, isErr := callLiveTool(t, "breeze_get_signals", creds(url))
	if isErr {
		t.Fatalf("breeze_get_signals failed: %s", summary)
	}

	failing := asRows(t, got["failing"])
	if len(failing) == 0 {
		t.Fatalf("nothing is reported as failing: %v", got)
	}
	f := failing[0]
	if f["source"] != "events" {
		t.Errorf("source = %v, want the subsystem that published the name", f["source"])
	}
	if msg, _ := f["last_error"].(string); !strings.Contains(msg, "charge declined") {
		t.Errorf("last_error = %q, want the reason this name last failed", msg)
	}
	if at, _ := f["last_failed"].(string); at == "" {
		t.Error("last_failed is empty for a name that failed")
	}
	if n, _ := got["failing_total"].(float64); int(n) != len(failing) {
		t.Errorf("failing_total = %v for %d listed name(s)", got["failing_total"], len(failing))
	}

	totals, _ := got["totals"].(map[string]any)
	if totals["capacity"].(float64) <= 0 || totals["buffered"].(float64) <= 0 {
		t.Errorf("totals do not describe the buffer window: %v", totals)
	}
	if !strings.Contains(summary, "1 name(s) failing") {
		t.Errorf("summary = %q", summary)
	}
}
