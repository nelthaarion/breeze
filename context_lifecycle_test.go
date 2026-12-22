package breeze

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// synctest also checks that every worker in the bubble exits. Counting
// goroutines in the whole process after a sleep can miss a leaking worker.
func TestWorkerPool_NoGoroutineLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewEventLoopWorkerPool(4)
		var completed atomic.Int64
		for range 100 {
			p.Submit(func() { completed.Add(1) })
		}
		p.Shutdown(context.Background())
		if got := completed.Load(); got != 100 {
			t.Fatalf("Shutdown returned after %d tasks, want 100", got)
		}
	})
}

func TestWorkerPool_PanicDoesNotLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// With a single worker and no spawn fallback, the second task can
		// run only if the first one released its slot and the worker survived.
		p := NewWorkerPoolWithConfig(WorkerPoolConfig{Workers: 1})
		var ran bool
		p.Submit(func() { panic("test panic") })
		p.Submit(func() { ran = true })
		p.Shutdown(context.Background())
		if !ran || p.Metrics().Panicked != 1 || p.Metrics().InFlight != 0 {
			t.Fatalf("after panic: next task ran = %t, metrics = %+v", ran, p.Metrics())
		}
	})
}

func TestWorkerPool_SubmitAfterShutdown(t *testing.T) {
	p := NewEventLoopWorkerPool(2)
	p.Shutdown(context.Background())
	mustNotRun := func() { t.Error("task executed after Shutdown") }
	p.Submit(mustNotRun)
	if err := p.SubmitErr(mustNotRun); err != ErrPoolClosed {
		t.Fatalf("SubmitErr after Shutdown = %v, want ErrPoolClosed", err)
	}
}

func TestWorkerPool_SubmitDoesNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewWorkerPoolWithConfig(WorkerPoolConfig{Workers: 1, QueueSize: 1, Overflow: OverflowSpawn})
		defer p.Shutdown(context.Background())
		release := make(chan struct{})
		defer close(release)
		p.Submit(func() { <-release })
		synctest.Wait()     // the only worker is busy
		p.Submit(func() {}) // fill the only queue slot

		ran := make(chan struct{})
		p.Submit(func() { close(ran) })
		<-ran // the overflow task must run before we release the worker
		if got := p.Metrics().Spawned; got != 1 {
			t.Fatalf("Spawned = %d, want 1", got)
		}
	})
}

// A timed-out caller must not have to remember to call Shutdown again.
// In particular, the blocked producer must drop its reservation even
// though the running task hasn't released the worker yet.
func TestWorkerPool_CanceledShutdownStillDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewWorkerPoolWithConfig(WorkerPoolConfig{Workers: 1, QueueSize: 1})
		release := make(chan struct{})
		p.Submit(func() { <-release })
		synctest.Wait()
		var ran bool
		p.Submit(func() { ran = true })
		blocked := make(chan error, 1)
		go func() {
			blocked <- p.SubmitErr(func() { t.Error("blocked submit was not canceled") })
		}()
		synctest.Wait()

		if got := p.Metrics().InFlight; got != 3 {
			t.Errorf("blocked, running and queued: InFlight = %d, want 3", got)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		p.Shutdown(ctx)
		if err := <-blocked; err != ErrPoolClosed {
			t.Errorf("blocked SubmitErr = %v, want ErrPoolClosed", err)
		}
		if got := p.Metrics().InFlight; got != 2 {
			t.Errorf("after waking blocked submitter: InFlight = %d, want 2", got)
		}
		close(release)
		synctest.Wait()
		if !ran {
			t.Error("the task already in the queue did not run")
		}
		// The bubble would deadlock here if the worker were left waiting
		// on an open queue. Do not call Shutdown a second time.
	})
}

func TestWorkerPool_InFlightCountsUnfinishedWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  OverflowPolicy
		wantErr error
		want    int64
	}{
		{"reject", OverflowReject, ErrQueueFull, 2},
		{"spawn", OverflowSpawn, nil, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := NewWorkerPoolWithConfig(WorkerPoolConfig{Workers: 1, QueueSize: 1, Overflow: tc.policy})
				release := make(chan struct{})
				hold := func() { <-release }
				p.Submit(hold)
				synctest.Wait()
				p.Submit(hold)
				if err := p.SubmitErr(hold); err != tc.wantErr {
					t.Errorf("overflow error = %v, want %v", err, tc.wantErr)
				}
				if got := p.Metrics(); got.InFlight != tc.want || got.Queued != 2 || got.Submitted != 3 {
					t.Errorf("with work held: %+v, want %d in flight, 2 queued and 3 calls", got, tc.want)
				}
				close(release)
				synctest.Wait()
				if got := p.Metrics().InFlight; got != 0 {
					t.Errorf("idle open pool has %d tasks in flight", got)
				}
				p.Shutdown(context.Background())
				if err := p.SubmitErr(hold); err != ErrPoolClosed {
					t.Errorf("submission after shutdown = %v, want ErrPoolClosed", err)
				}
				if got := p.Metrics(); got.InFlight != 0 || got.Submitted != 4 || got.Queued != 2 {
					t.Errorf("after a closed submission: %+v, want 0 in flight, 2 queued and 4 calls", got)
				}
			})
		})
	}
}

func TestWorkerPool_ShutdownWaitsForSpawnedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewWorkerPoolWithConfig(WorkerPoolConfig{Workers: 1, QueueSize: 1, Overflow: OverflowSpawn})
		worker, spawned := make(chan struct{}), make(chan struct{})
		p.Submit(func() { <-worker })
		synctest.Wait()
		p.Submit(func() {})
		p.Submit(func() { <-spawned })
		close(worker)
		synctest.Wait() // only the spawned task is left

		var returned atomic.Int64
		for range 2 {
			go func() {
				p.Shutdown(context.Background())
				returned.Add(1)
			}()
		}
		synctest.Wait()
		if returned.Load() != 0 || p.Metrics().InFlight != 1 {
			t.Errorf("spawned task still held: %d callers returned, metrics = %+v", returned.Load(), p.Metrics())
		}
		close(spawned)
		synctest.Wait()
		if returned.Load() != 2 || p.Metrics().InFlight != 0 {
			t.Errorf("after drain: %d callers returned, metrics = %+v", returned.Load(), p.Metrics())
		}
	})
}

// Race admission against shutdown starting at zero outstanding work, the
// window in which a separate closed check and WaitGroup.Add were unsafe.
func TestWorkerPool_SubmitRacingShutdown(t *testing.T) {
	for _, policy := range []OverflowPolicy{OverflowBlock, OverflowReject, OverflowSpawn} {
		p := NewWorkerPoolWithConfig(WorkerPoolConfig{Workers: 2, QueueSize: 1, Overflow: policy})
		start := make(chan struct{})
		var accepted, completed atomic.Int64
		const senders = 16
		var ready, submitters sync.WaitGroup
		ready.Add(senders)
		for range senders {
			submitters.Go(func() {
				ready.Done()
				<-start
				err := p.SubmitErr(func() { completed.Add(1) })
				switch err {
				case nil:
					accepted.Add(1)
				case ErrQueueFull:
					if policy != OverflowReject {
						t.Errorf("policy %v returned ErrQueueFull", policy)
					}
				case ErrPoolClosed:
				default:
					t.Errorf("unexpected submission error: %v", err)
				}
			})
		}
		ready.Wait()
		close(start)
		p.Shutdown(context.Background())
		atShutdown := completed.Load()
		submitters.Wait()
		if got := accepted.Load(); got != atShutdown || p.Metrics().InFlight != 0 {
			t.Fatalf("policy %v: accepted %d, completed at shutdown %d, metrics = %+v", policy, got, atShutdown, p.Metrics())
		}
	}
}

// TestContextNextNoDoubleExecution verifies that Next() cannot execute
// the same middleware twice.
func TestContextNextNoDoubleExecution(t *testing.T) {
	execCount := 0
	mw1 := func(ctx *Context) error { execCount++; return ctx.Next() }
	mw2 := func(ctx *Context) error { execCount++; return ctx.Next() }
	handler := func(ctx *Context) error {
		execCount++ /* do not call Next */
		return nil
	}

	ctx := &Context{
		middlewares: []HandlerFunc{mw1, mw2, handler},
		index:       -1,
	}
	_ = ctx.Next()

	if execCount != 3 {
		t.Errorf("execCount = %d, want 3 (each middleware executed exactly once)", execCount)
	}
}

// TestContextNextDoesNotLoop verifies that calling Next() multiple times
// after the chain is exhausted is safe (no panic, no re-execution).
func TestContextNextDoesNotLoop(t *testing.T) {
	execCount := 0
	handler := func(ctx *Context) error {
		execCount++
		return nil
	}

	ctx := &Context{
		middlewares: []HandlerFunc{handler},
		index:       -1,
	}
	ctx.Next()
	ctx.Next() // should be a no-op
	ctx.Next() // should be a no-op

	if execCount != 1 {
		t.Errorf("execCount = %d, want 1 (handler should only run once)", execCount)
	}
}

// TestContextStoreNotRetainedAcrossRequests verifies that the store map
// is not shared between requests (would be a memory leak + data race).
func TestContextStoreNotRetainedAcrossRequests(t *testing.T) {
	ctx1 := &Context{}
	ctx1.Set("user", "alice")

	// Simulate a second request getting a "fresh" context.
	ctx2 := &Context{}
	if v, ok := ctx2.Get("user"); ok {
		t.Errorf("ctx2 leaked data from ctx1: got %v", v)
	}
}

// TestContextNewContext verifies the test helper creates a valid context.
func TestContextNewContext(t *testing.T) {
	ctx := NewContext(GET, "/test")
	if ctx.Req.Method != GET {
		t.Errorf("Method = %q, want GET", ctx.Req.Method)
	}
	if ctx.Req.Path != "/test" {
		t.Errorf("Path = %q, want /test", ctx.Req.Path)
	}
	if ctx.Req.Header == nil {
		t.Error("Header map is nil")
	}
}

// TestContextSetMiddlewareChain verifies the chain is set correctly.
func TestContextSetMiddlewareChain(t *testing.T) {
	execCount := 0
	mw := func(ctx *Context) error { execCount++; return ctx.Next() }
	handler := func(ctx *Context) error {
		execCount++
		return nil
	}

	ctx := NewContext(GET, "/test")
	ctx.SetMiddlewareChain([]HandlerFunc{mw}, handler)
	ctx.Next()

	if execCount != 2 {
		t.Errorf("execCount = %d, want 2 (mw + handler)", execCount)
	}
}
