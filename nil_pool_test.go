package breeze

// nil_pool_test.go — a server built without a worker pool.

import "testing"

// TestNilWorkerPoolMetricsIsTheZeroSnapshot: a nil pool has no workers and has run
// nothing. Metrics is called by code that only has the *Breeze (the engine options,
// the diagnostics probe), so it answers rather than making each caller guard it.
func TestNilWorkerPoolMetricsIsTheZeroSnapshot(t *testing.T) {
	var p *WorkerPool
	if got := p.Metrics(); got != (WorkerPoolMetrics{}) {
		t.Fatalf("Metrics on a nil pool = %+v, want the zero snapshot", got)
	}
}
