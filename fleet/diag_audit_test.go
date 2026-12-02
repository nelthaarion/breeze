package fleet

// diag_audit_test.go — regression tests for the diag audit of the fleet probe.

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// TestProbeDoesNotReportAggregatorCredentials: the aggregator address is configuration an
// operator wrote, and an address often carries a login — userinfo, or a token in the query
// string. The probe printed it three times (detail, summary, a note) into a report that the
// dashboard serves and an MCP client reads.
func TestProbeDoesNotReportAggregatorCredentials(t *testing.T) {
	const addr = "https://svc:pa55word@agg.internal:9000/ingest?token=abc123&region=eu"
	rt := newRecordingTransport()
	tr := New(TracerConfig{Enabled: true, SampleRate: 1, ServiceName: "svc", AggregatorURL: addr, Transport: rt})
	defer closeTracer(t, tr)

	// Force the export-failure note, which names the address a third time.
	tr.exportFails.Add(1)

	r := tr.probe()
	text := r.Summary + " " + strings.Join(r.Notes, " ")
	for k, v := range r.Detail {
		if s, ok := v.(string); ok {
			text += " " + k + "=" + s
		}
	}
	for _, secret := range []string{"pa55word", "abc123"} {
		if strings.Contains(text, secret) {
			t.Errorf("the fleet probe reports %q:\n%s", secret, text)
		}
	}
	if !strings.Contains(text, "agg.internal:9000") {
		t.Errorf("the redaction removed where the aggregator is, not only how to log in:\n%s", text)
	}
	if got, _ := r.Detail["aggregator_url"].(string); !strings.Contains(got, "region=eu") {
		t.Errorf("aggregator_url = %q: an ordinary parameter should survive", got)
	}
}

func TestProbeReportsAHeartbeatOnlyOnceOneWasSent(t *testing.T) {
	rt := newRecordingTransport()
	tr := New(TracerConfig{Enabled: true, SampleRate: 1, ServiceName: "svc", AggregatorURL: "http://aggregator", Transport: rt})
	defer closeTracer(t, tr)

	// The tracer's own loop may have sent one already; start from the state this test controls.
	tr.lastHeartbeatNanos.Store(0)
	if _, present := tr.probe().Detail["last_heartbeat"]; present {
		t.Error("last_heartbeat is reported before any heartbeat was sent")
	}
	tr.sendHeartbeat(context.Background())
	if _, present := tr.probe().Detail["last_heartbeat"]; !present {
		t.Error("last_heartbeat is missing after a heartbeat was sent")
	}
}

// TestProbeAndHeartbeatDoNotRace is the assertion the race detector makes: the probe used
// to read the heartbeat goroutine's time.Time field directly.
func TestProbeAndHeartbeatDoNotRace(t *testing.T) {
	rt := newRecordingTransport()
	tr := New(TracerConfig{Enabled: true, SampleRate: 1, ServiceName: "svc", AggregatorURL: "http://aggregator", Transport: rt})
	defer closeTracer(t, tr)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			tr.sendHeartbeat(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = tr.probe()
		}
	}()
	wg.Wait()
}
