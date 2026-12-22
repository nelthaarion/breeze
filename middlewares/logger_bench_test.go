package middleware

// logger_bench_test.go — the cost of the request logger, one request at a time and
// under parallel load.
//
// The writer is a type the compiler cannot see through, so every benchmark pays the
// interface call a real destination costs, but not the write(2): that system call is
// the same before and after any change to the middleware and would only bury it.
//
// Run:
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkLogger' -benchmem -count 6

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

type benchWriter struct{ n *atomic.Uint64 }

func (w benchWriter) Write(p []byte) (int, error) { w.n.Add(uint64(len(p))); return len(p), nil }

// benchRun is one request replayed on one Context, so the benchmark measures the
// middleware and not the construction of a Context.
type benchRun struct {
	ctx   *breeze.Context
	chain []breeze.HandlerFunc
	last  breeze.HandlerFunc
}

func newBenchRun() *benchRun {
	ctx := breeze.NewContext(breeze.GET, "/api/v1/users/42")
	ctx.Res = &breeze.HTTPResponse{Status: 200, Body: []byte("ok")}
	return &benchRun{
		ctx:   ctx,
		chain: make([]breeze.HandlerFunc, 1, 2),
		last:  func(*breeze.Context) error { return nil },
	}
}

func (r *benchRun) run(mw breeze.HandlerFunc) {
	r.chain[0] = mw
	r.ctx.SetMiddlewareChain(r.chain, r.last)
	_ = r.ctx.Next()
}

func benchLogger(b *testing.B, opts LoggingOptions) {
	if opts.Buffered {
		cleanupBufferedLogs(b)
	}
	var sink atomic.Uint64
	opts.Output = benchWriter{&sink}
	mw := LoggingMiddlewareWith(opts)
	r := newBenchRun()
	r.run(mw)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.run(mw)
	}
}

func benchLoggerParallel(b *testing.B, opts LoggingOptions) {
	if opts.Buffered {
		cleanupBufferedLogs(b)
	}
	var sink atomic.Uint64
	opts.Output = benchWriter{&sink}
	mw := LoggingMiddlewareWith(opts)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := newBenchRun()
		for pb.Next() {
			r.run(mw)
		}
	})
}

func BenchmarkLoggerSync(b *testing.B) { benchLogger(b, LoggingOptions{}) }

func BenchmarkLoggerBuffered(b *testing.B) {
	benchLogger(b, LoggingOptions{Buffered: true, FlushInterval: 10 * time.Millisecond})
}

func BenchmarkLoggerSyncParallel(b *testing.B) { benchLoggerParallel(b, LoggingOptions{}) }

func BenchmarkLoggerBufferedParallel(b *testing.B) {
	benchLoggerParallel(b, LoggingOptions{Buffered: true, FlushInterval: 10 * time.Millisecond})
}
