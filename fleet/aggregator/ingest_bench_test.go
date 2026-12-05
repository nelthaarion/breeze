package aggregator

import (
	"context"
	"fmt"
	"testing"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/fleet"
)

// chainBatch builds n spans forming chains of four services across n/4 traces.
// Every call yields ids never seen before, so a benchmark measures new work, not
// retries.
func chainBatch(seq *int, n int) []fleet.Span {
	svcs := []string{"gateway", "orders", "payments", "db"}
	out := make([]fleet.Span, 0, n)
	for t := 0; t < n/4; t++ {
		*seq++
		tid := fmt.Sprintf("%032x", *seq)
		for h := 3; h >= 0; h-- { // leaf first: parents arrive after their children
			sp := fleet.Span{TraceID: tid, SpanID: fmt.Sprintf("%016x", *seq*10+h+1), Service: svcs[h],
				Route: "/orders/:id", Method: "POST", Status: 200, StartNanoUTC: int64(*seq)*1000 + int64(h), DurationMs: float64(10 - h)}
			if h > 0 {
				sp.ParentSpanID = fmt.Sprintf("%016x", *seq*10+h)
			}
			out = append(out, sp)
		}
	}
	return out
}

func BenchmarkAcceptSpansBatch200(b *testing.B) {
	a := InstallAggregator(nil, breeze.NewRouter(), Config{ContractValidation: false})
	defer a.Close(context.Background())
	seq := 0
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		batch := chainBatch(&seq, 200)
		b.StartTimer()
		if err := a.AcceptSpans(batch); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkAcceptSpansIntoLargeTrace appends 50-span batches to one trace that
// already holds hundreds of spans: the case where each batch used to assemble the
// whole trace twice.
func BenchmarkAcceptSpansIntoLargeTrace(b *testing.B) {
	a := InstallAggregator(nil, breeze.NewRouter(), Config{ContractValidation: false})
	defer a.Close(context.Background())
	tid := fmt.Sprintf("%032x", 7)
	next := 1
	mk := func(n int) []fleet.Span {
		out := make([]fleet.Span, n)
		for i := range out {
			next++
			out[i] = fleet.Span{TraceID: tid, SpanID: fmt.Sprintf("%016x", next), ParentSpanID: fmt.Sprintf("%016x", 1),
				Service: []string{"orders", "payments", "db", "cache"}[next%4], Route: "/x", Method: "GET", Status: 200, StartNanoUTC: int64(next), DurationMs: 2}
		}
		return out
	}
	root := fleet.Span{TraceID: tid, SpanID: fmt.Sprintf("%016x", 1), Service: "gateway", Route: "/x", Method: "GET", Status: 200, StartNanoUTC: 1, DurationMs: 50}
	if err := a.AcceptSpans(append(mk(400), root)); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		batch := mk(50)
		b.StartTimer()
		if err := a.AcceptSpans(batch); err != nil {
			b.Fatal(err)
		}
	}
}
