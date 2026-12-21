package fleet

// Regression tests for the audit findings in the fleet/dashboard category:
//
//   - a handler that returns an error was traced as a success, because the
//     middleware read ctx.Res.Status before handleChainError had written it;
//   - heartbeat rps/error-rate were derived from *sampled* spans, so at a low
//     sample rate a healthy service reported a wildly inflated error rate;
//   - payload redaction matched a dozen exact key spellings only.

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

func TestMiddlewareTracesAReturnedErrorAsAFailure(t *testing.T) {
	spans, _ := traced(t, sampledConfig(), newRequest(breeze.GET, "/boom", nil),
		func(ctx *breeze.Context) error { return errors.New("db exploded") })
	s := exactlyOne(t, spans)
	if s.Status != 500 {
		t.Fatalf("span status = %d, want 500 for a handler that returned an error", s.Status)
	}
	if s.Error == "" || !s.Failed() {
		t.Fatalf("span must be marked failed, got Error=%q", s.Error)
	}
}

func TestMiddlewareTracesAnHTTPErrorWithItsOwnStatus(t *testing.T) {
	spans, _ := traced(t, sampledConfig(), newRequest(breeze.GET, "/missing", nil),
		func(ctx *breeze.Context) error { return breeze.NewHTTPError(404, "nope") })
	s := exactlyOne(t, spans)
	if s.Status != 404 {
		t.Fatalf("span status = %d, want 404", s.Status)
	}
	if s.Failed() {
		t.Fatalf("a 404 is a client error, not a failed span")
	}
}

// §7: errors are always exported even when the request was not sampled. Before
// the fix a `return err` looked like a 0 → success and was silently dropped.
func TestUnsampledReturnedErrorIsStillExported(t *testing.T) {
	cfg := TracerConfig{Enabled: true, SampleRate: 0}
	spans, _ := traced(t, cfg, newRequest(breeze.GET, "/boom", nil),
		func(ctx *breeze.Context) error { return errors.New("kaput") })
	if len(spans) != 1 || spans[0].Status != 500 {
		t.Fatalf("an unsampled failing request must still be exported with 500, got %+v", spans)
	}
}

func TestHeartbeatErrorRateIsNotSkewedBySampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newRecordingTransport()
		tr := New(TracerConfig{
			Enabled: true, SampleRate: 0, ServiceName: "svc",
			AggregatorURL: "http://aggregator", Transport: rt,
			HeartbeatInterval: time.Hour,
		})
		defer closeTracer(t, tr)

		run := func(h breeze.HandlerFunc) {
			ctx := breeze.NewContext(breeze.GET, "/x")
			ctx.Req = newRequest(breeze.GET, "/x", nil)
			ctx.SetMiddlewareChain([]breeze.HandlerFunc{Middleware(tr)}, h)
			_ = ctx.Next()
		}
		for i := 0; i < 99; i++ {
			run(ok)
		}
		run(func(ctx *breeze.Context) error { return errors.New("one real failure") })

		// Advance virtual time without touching the heartbeat goroutine's state.
		time.Sleep(time.Second)
		tr.sendHeartbeat(t.Context())
		hbs := rt.exportedHeartbeats()
		if len(hbs) != 1 {
			t.Fatalf("got %d heartbeats, want 1", len(hbs))
		}
		// Only the failure is exported, but all 100 requests count toward both rates.
		if hb := hbs[0]; hb.ErrorRate != 0.01 || hb.RPS != 100 {
			t.Fatalf("ErrorRate = %v, RPS = %v; want 0.01 and 100", hb.ErrorRate, hb.RPS)
		}
	})
}

func TestHeartbeatErrorRateDoesNotDependOnTheClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newRecordingTransport()
		tr := &Tracer{enabled: true, transport: rt, lastHeartbeatAt: time.Now()}

		// No time passes between the start of the window and the first heartbeat.
		tr.noteRequest(false)
		tr.noteRequest(true)
		tr.sendHeartbeat(t.Context())

		// The next window must not include either of the previous requests.
		time.Sleep(time.Second)
		tr.noteRequest(false)
		tr.sendHeartbeat(t.Context())

		// With no new requests, neither rate should carry over or become NaN.
		time.Sleep(time.Second)
		tr.sendHeartbeat(t.Context())

		hbs := rt.exportedHeartbeats()
		want := []Heartbeat{{ErrorRate: 0.5}, {RPS: 1}, {}}
		if len(hbs) != len(want) {
			t.Fatalf("got %d heartbeats, want %d", len(hbs), len(want))
		}
		for i, hb := range hbs {
			if hb.ErrorRate != want[i].ErrorRate || hb.RPS != want[i].RPS {
				t.Errorf("window %d: ErrorRate = %v, RPS = %v; want %v and %v",
					i, hb.ErrorRate, hb.RPS, want[i].ErrorRate, want[i].RPS)
			}
		}
	})
}

func TestPayloadRedactionCoversKeyVariants(t *testing.T) {
	body := []byte(`{
		"accessToken":"a","new_password":"b","clientSecret":"c","idToken":"d",
		"X-Api-Key":"e","cvv":"123","Authorization":"f","credit_card":"g",
		"profile":{"refreshToken":"h","name":"visible","shipping":"visible"},
		"list":[{"passwd":"i"}]
	}`)
	out := string(CaptureJSONPayload(body))
	for _, leaked := range []string{`"a"`, `"b"`, `"c"`, `"d"`, `"e"`, `"123"`, `"f"`, `"g"`, `"h"`, `"i"`} {
		if contains(out, ":"+leaked) {
			t.Errorf("secret value %s survived redaction: %s", leaked, out)
		}
	}
	if !contains(out, `"name":"visible"`) || !contains(out, `"shipping":"visible"`) {
		t.Errorf("non-sensitive fields must stay readable: %s", out)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
