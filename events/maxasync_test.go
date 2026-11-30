package events

// maxasync_test.go — Config.MaxAsync, the hard ceiling on in-flight async listener
// invocations.

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newAsyncBus returns a bus that is closed when the test ends.
func newAsyncBus(t *testing.T, cfg Config) *Bus {
	t.Helper()
	cfg.DisableDiagnostics = true
	b := New(cfg)
	t.Cleanup(b.Close)
	return b
}

// newRelease returns a gate for blocked listeners and the function that opens it. It is opened when
// the test ends, before the bus is closed (cleanups run last-in first-out): Close waits for running
// listeners, so a test that fails while one is blocked would otherwise hang instead of reporting.
func newRelease(t *testing.T) (gate chan struct{}, open func()) {
	t.Helper()
	gate = make(chan struct{})
	var once sync.Once
	open = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	return gate, open
}

func settled(t *testing.T, b *Bus) {
	t.Helper()
	waitFor(t, "every async slot to come back", func() bool { return b.AsyncStats().InFlight == 0 })
}

func TestMaxAsyncDropsInvocationsBeyondTheCap(t *testing.T) {
	for name, cfg := range map[string]Config{
		"goroutine": {MaxAsync: 2},
		"pool":      {MaxAsync: 2, Async: AsyncWorkerPool, Workers: 4, QueueSize: 16},
	} {
		t.Run(name, func(t *testing.T) {
			b := newAsyncBus(t, cfg)
			release, open := newRelease(t)
			var started atomic.Int32
			OnTypeBus[hardEvent](b, func(*Context, hardEvent) error {
				started.Add(1)
				<-release
				return nil
			})

			for i := 0; i < 5; i++ {
				_ = EmitAsyncBus(b, hardEvent{N: i})
			}
			waitFor(t, "two invocations to start", func() bool { return started.Load() == 2 })
			st := b.AsyncStats()
			if st.Limit != 2 || st.InFlight != 2 || st.Dropped != 3 {
				t.Fatalf("AsyncStats = %+v, want limit 2, in-flight 2, dropped 3", st)
			}

			open()
			settled(t, b)

			// The slots came back: a bound, not a quota.
			for i := 0; i < 3; i++ {
				before := started.Load()
				_ = EmitAsyncBus(b, hardEvent{N: i})
				waitFor(t, "the invocation to run", func() bool { return started.Load() == before+1 })
				settled(t, b)
			}
			if got := b.AsyncStats().Dropped; got != 3 {
				t.Fatalf("dropped = %d after the slots were free again, want it to stay 3", got)
			}
		})
	}
}

func TestMaxAsyncZeroIsUnlimited(t *testing.T) {
	b := newAsyncBus(t, Config{})
	release, _ := newRelease(t)
	var started atomic.Int32
	OnTypeBus[hardEvent](b, func(*Context, hardEvent) error { started.Add(1); <-release; return nil })

	for i := 0; i < 200; i++ {
		_ = EmitAsyncBus(b, hardEvent{N: i})
	}
	waitFor(t, "all invocations to start", func() bool { return started.Load() == 200 })
	if st := b.AsyncStats(); st.Limit != 0 || st.Dropped != 0 {
		t.Fatalf("AsyncStats = %+v, want an unlimited bus that dropped nothing", st)
	}
}

func TestMaxAsyncNegativeMeansUnlimited(t *testing.T) {
	b := newAsyncBus(t, Config{MaxAsync: -5})
	if b.Config().MaxAsync != 0 || b.asyncSlots != nil {
		t.Fatalf("MaxAsync -5 was kept: %d", b.Config().MaxAsync)
	}
}

// TestMaxAsyncBlockPolicyMakesTheEmitterWait: with OverflowBlock the cap slows the emitter down
// instead of dropping, and the emitter that was waiting goes on once a slot frees.
func TestMaxAsyncBlockPolicyMakesTheEmitterWait(t *testing.T) {
	b := newAsyncBus(t, Config{MaxAsync: 1, AsyncOverflow: OverflowBlock})
	release, open := newRelease(t)
	var ran atomic.Int32
	OnTypeBus[hardEvent](b, func(*Context, hardEvent) error {
		ran.Add(1)
		<-release
		return nil
	})

	_ = EmitAsyncBus(b, hardEvent{N: 1})
	waitFor(t, "the first invocation to hold the only slot", func() bool { return ran.Load() == 1 })

	emitted := make(chan struct{})
	go func() {
		defer close(emitted)
		_ = EmitAsyncBus(b, hardEvent{N: 2}) // has to wait for the slot
	}()
	select {
	case <-emitted:
		t.Fatal("the emitter did not wait although every slot was taken")
	case <-time.After(100 * time.Millisecond):
	}

	release <- struct{}{} // exactly one listener is waiting on it: the first invocation finishes, freeing the slot
	select {
	case <-emitted:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting emitter was never let through")
	}
	waitFor(t, "the second invocation to run", func() bool { return ran.Load() == 2 })
	open()
	if got := b.AsyncStats().Dropped; got != 0 {
		t.Fatalf("dropped = %d; blocking must not drop", got)
	}
}

// TestMaxAsyncCloseWakesABlockedEmitter: an emitter parked waiting for a slot must not outlive the bus.
func TestMaxAsyncCloseWakesABlockedEmitter(t *testing.T) {
	b := newAsyncBus(t, Config{MaxAsync: 1, AsyncOverflow: OverflowBlock})
	release, open := newRelease(t)
	var ran atomic.Int32
	OnTypeBus[hardEvent](b, func(*Context, hardEvent) error { ran.Add(1); <-release; return nil })

	_ = EmitAsyncBus(b, hardEvent{})
	waitFor(t, "the slot to be taken", func() bool { return ran.Load() == 1 })

	emitted := make(chan struct{})
	go func() { defer close(emitted); _ = EmitAsyncBus(b, hardEvent{}) }()
	time.Sleep(50 * time.Millisecond)
	// Close waits for running listeners, so the gate is opened shortly after; what is under test is
	// that the emitter parked for a slot is released by Close and not left waiting for one.
	go func() { time.Sleep(20 * time.Millisecond); open() }()
	b.Close()
	select {
	case <-emitted:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not wake the emitter blocked on MaxAsync")
	}
}

// TestMaxAsyncDropDoesNotConsumeAOnceListener: a once-listener is claimed before it is scheduled, so a
// cap that refuses it has to give the claim back, or one burst would silently delete it.
func TestMaxAsyncDropDoesNotConsumeAOnceListener(t *testing.T) {
	b := newAsyncBus(t, Config{MaxAsync: 1})
	release, open := newRelease(t)

	var held atomic.Int32
	holder := OnTypeBus[hardEvent](b, func(*Context, hardEvent) error { held.Add(1); <-release; return nil })
	var onceRan atomic.Int32
	once := OnceTypeBus[hardEvent](b, func(*Context, hardEvent) error { onceRan.Add(1); return nil })

	// The holder takes the only slot, so the once-listener, offered the same emit, is refused.
	_ = EmitAsyncBus(b, hardEvent{})
	waitFor(t, "the holder to take the slot", func() bool { return held.Load() == 1 })
	if onceRan.Load() != 0 {
		t.Fatal("the once-listener ran although every slot was taken")
	}
	if !once.Active() {
		t.Fatal("a once-listener refused by the cap was consumed: it is no longer registered")
	}
	if got := b.AsyncStats().Dropped; got != 1 {
		t.Fatalf("dropped = %d, want 1", got)
	}

	// With the slot free and nothing else competing for it, the once-listener runs — exactly once.
	open()
	settled(t, b)
	holder.Unsubscribe()
	_ = EmitAsyncBus(b, hardEvent{})
	waitFor(t, "the once-listener to run", func() bool { return onceRan.Load() == 1 })
	settled(t, b)
	_ = EmitAsyncBus(b, hardEvent{})
	time.Sleep(20 * time.Millisecond)
	if onceRan.Load() != 1 {
		t.Fatalf("the once-listener ran %d times, want exactly 1", onceRan.Load())
	}
}

func TestMaxAsyncIsReportedByTheDiagnosticProbe(t *testing.T) {
	b := newAsyncBus(t, Config{MaxAsync: 1})
	release, _ := newRelease(t)
	var ran atomic.Int32
	OnTypeBus[hardEvent](b, func(*Context, hardEvent) error { ran.Add(1); <-release; return nil })

	_ = EmitAsyncBus(b, hardEvent{})
	waitFor(t, "the slot to be taken", func() bool { return ran.Load() == 1 })
	_ = EmitAsyncBus(b, hardEvent{}) // dropped

	rep := b.probe()
	if string(rep.Status) != "degraded" {
		t.Fatalf("probe status = %s, want degraded while invocations are being dropped", rep.Status)
	}
	detail, ok := rep.Detail["max_async"].(map[string]any)
	if !ok || detail["limit"] != 1 || detail["dropped"] != uint64(1) {
		t.Fatalf("probe detail = %#v", rep.Detail["max_async"])
	}
}

// TestAsyncOverflowDefaultsToSpawn pins the behaviour the documented default has to have: a pool bus
// that does not set AsyncOverflow never blocks its emitters when the queue fills — it spawns. (The
// zero value is OverflowDefault, which New normalizes to OverflowSpawn.)
func TestAsyncOverflowDefaultsToSpawn(t *testing.T) {
	b := newAsyncBus(t, Config{Async: AsyncWorkerPool, Workers: 1, QueueSize: 1})
	if got := b.Config().AsyncOverflow; got != OverflowSpawn {
		t.Fatalf("an unset AsyncOverflow became %s, want spawn", got)
	}

	release, open := newRelease(t)
	var ran atomic.Int32
	OnTypeBus[hardEvent](b, func(*Context, hardEvent) error { ran.Add(1); <-release; return nil })

	done := make(chan struct{})
	go func() {
		defer close(done)
		// One for the worker, one for the queue, one that overflows — and must not wait.
		for i := 0; i < 3; i++ {
			_ = EmitAsyncBus(b, hardEvent{N: i})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an emitter blocked on a full queue although the default policy is to spawn")
	}
	// A worker, a queue slot, and at least one task past both: how many depends on whether the worker
	// had picked up the first task by the time the second arrived.
	waitFor(t, "an overflowing task to be spawned", func() bool { return b.PoolStats().Spawned >= 1 })
	open()
}
