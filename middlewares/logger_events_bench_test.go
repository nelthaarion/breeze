package middleware

// logger_events_bench_test.go — the parts of the logger that did not exist before
// events and JSON: what publishing costs when nobody listens, when the dashboard's
// observer is attached, and when a listener is registered.
//
// Run:
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkLoggerEvents|BenchmarkLoggerJSON' -benchmem

import (
	"io"
	"testing"

	"github.com/nelthaarion/breeze/v2/events"
)

func BenchmarkLoggerJSON(b *testing.B) { benchLogger(b, LoggingOptions{Format: LogJSON}) }

func BenchmarkLoggerJSONBuffered(b *testing.B) {
	benchLogger(b, LoggingOptions{Format: LogJSON, Buffered: true})
}

// BenchmarkLoggerEventsNoAudience is the price of Events being set when nothing is
// subscribed: it should be indistinguishable from not setting it.
func BenchmarkLoggerEventsNoAudience(b *testing.B) {
	mw := LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Events: events.New()})
	r := newBenchRun()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.run(mw)
	}
}

// BenchmarkLoggerEventsObserver is the dashboard's configuration: an observer
// attached, no listeners, lines discarded.
func BenchmarkLoggerEventsObserver(b *testing.B) {
	bus := events.New()
	bus.SetObserver(&testObserver{})
	mw := LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Events: bus})
	r := newBenchRun()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.run(mw)
	}
}

// BenchmarkLoggerEventsListener has one cheap listener registered.
func BenchmarkLoggerEventsListener(b *testing.B) {
	bus := events.New()
	events.OnBus(bus, events.RequestFinished{}, func(*events.Context, events.RequestFinished) error { return nil })
	mw := LoggingMiddlewareWith(LoggingOptions{Output: io.Discard, Events: bus})
	r := newBenchRun()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.run(mw)
	}
}
