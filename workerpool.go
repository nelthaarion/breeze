package breeze

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// defaultChannelMultiplier is how many queue slots each worker gets when
// WorkerPoolConfig.QueueSize is left at zero.
const defaultChannelMultiplier = 16

// OverflowPolicy controls WorkerPool behavior when the task queue is full.
type OverflowPolicy int

const (
	// OverflowBlock makes Submit block until a worker drains a queue slot.
	// This is the DEFAULT policy for NewWorkerPoolWithConfig.
	// Do NOT use from a gnet event-loop goroutine.
	OverflowBlock OverflowPolicy = iota

	// OverflowReject makes Submit drop the task immediately when the queue
	// is full. Submit silently drops; SubmitErr returns ErrQueueFull.
	OverflowReject

	// OverflowSpawn makes Submit spawn a new goroutine to run the task when
	// the queue is full. This is the policy used by NewEventLoopWorkerPool
	// for gnet event-loop callers. Under sustained overload it can create
	// unbounded goroutines.
	OverflowSpawn
)

// WorkerPoolConfig configures a WorkerPool.
//
// Zero-value defaults:
//
//   - Workers: runtime.NumCPU() (if <= 0)
//   - QueueSize: Workers * 16 (if <= 0)
//   - Overflow: OverflowBlock (the recommended default for new code)
type WorkerPoolConfig struct {
	Workers   int
	QueueSize int
	Overflow  OverflowPolicy
}

// PoolTask is a task handed to the pool as an object rather than a closure.
//
// Submit takes a func() value, and a func() value that captures anything is a
// heap allocation on every call. A caller that dispatches one task per request
// from an object it already owns — a per-connection dispatch state, say — can
// implement PoolTask on that object and pay nothing per submission.
type PoolTask interface {
	Run()
}

// poolTask is the value type enqueued on the tasks channel: one of fn or run,
// never both. The struct is copied into the channel, so Submit itself allocates
// nothing; the closure it is handed does.
type poolTask struct {
	fn  func()
	run PoolTask
}

// cacheLine is the coherency granule the CPU actually invalidates. 64 bytes on
// amd64 and arm64, which is what this runs on.
const cacheLine = 64

// paddedCounter is an atomic.Int64 that occupies a full cache line on its own.
//
// # Why this exists
//
// The five pool counters used to be declared as five adjacent atomic.Int64
// fields, which put all of them inside one 64-byte cache line. A cache line is
// the unit of coherency traffic, so an atomic increment of ANY of them stole
// the line from every core holding it — including cores about to bump a
// completely different counter. That is false sharing: the counters are
// logically independent but physically contend.
//
// It bites hardest exactly where it hurts most. submitted and queued are both
// incremented on every successful Submit, and Submit is called concurrently by
// every gnet event loop at once. So the common case was two guaranteed
// line-invalidating RMWs per submit, each one racing N-1 other cores for
// ownership of the same line. The atomic ops themselves are cheap; the
// cross-core line ping-pong around them is not.
//
// Giving each counter its own line makes the increments independent again. The
// cost is 5 × 64 B per pool, paid once at construction.
//
// atomic.Int64 is 8 bytes wide on every platform (its noCopy and align64
// members are zero-sized; align64 only constrains alignment), so 56 bytes of
// tail padding brings the struct to exactly one line.
type paddedCounter struct {
	v atomic.Int64
	_ [cacheLine - 8]byte
}

func (c *paddedCounter) Add(n int64) { c.v.Add(n) }

func (c *paddedCounter) Load() int64 { return c.v.Load() }

// Errors returned by SubmitErr.
var (
	ErrPoolClosed = errors.New("breeze: worker pool is closed")
	ErrQueueFull  = errors.New("breeze: worker pool queue is full")
)

// WorkerPool dispatches tasks to a fixed pool of goroutines.
//
// # Backpressure
//
// When the task queue is full, the pool's behavior is controlled by the
// OverflowPolicy configured at construction time:
//
//   - OverflowBlock (default): Submit blocks until a worker drains a slot.
//     Provides backpressure. WARNING: do NOT use from a gnet event-loop
//     goroutine — blocking the event loop stalls ALL connections on that
//     reactor. Use NewEventLoopWorkerPool for event-loop callers.
//
//   - OverflowReject: Submit returns immediately without executing the
//     task. The caller detects this via SubmitErr's error return.
//     Submit (the no-error API) silently drops the task.
//
//   - OverflowSpawn: Submit spawns a new goroutine to run the task. This
//     is the legacy behavior, now EXPLICIT — callers must use
//     NewEventLoopWorkerPool or NewWorkerPoolWithConfig with
//     Overflow: OverflowSpawn. Under sustained overload it can create
//     unbounded goroutines; use only when the caller cannot tolerate
//     blocking (e.g., a network event loop).
//
// # Allocation model
//
// Tasks are submitted as func() values. The pool does NOT wrap each task
// in a per-Submit closure — panic recovery lives in the worker loop, so
// the only per-Submit allocation is the func() value itself (which the
// caller creates).
//
// # Shutdown state machine
//
// Admission and the number of outstanding tasks share one atomic word.
// Shutdown stops admission and wakes blocked submitters. The last reservation
// closes the queue, so even a submitter that has not sent its task yet is safe.
// A caller timing out stops waiting, not the drain.
//
// # Safety
//
//   - Submit is safe to call concurrently from multiple goroutines.
//   - Submit after Shutdown returns ErrPoolClosed (SubmitErr) or is a
//     silent no-op (Submit).
//   - A panicking task is logged and recovered — the worker continues.
//   - Workers exit cleanly when the tasks channel is closed.
//   - Shutdown is idempotent (safe to call multiple times).
type WorkerPool struct {
	tasks    chan poolTask
	count    int
	overflow OverflowPolicy

	shutdownOnce sync.Once
	done         chan struct{} // wakes submitters waiting for a queue slot
	stopped      chan struct{} // closed by the last worker to exit
	workersLeft  atomic.Int64

	// Metrics for observability. All atomic for lock-free reads.
	//
	// Each counter sits on its own cache line — see paddedCounter for why.
	// They are declared last so the padding does not push the hot fields
	// (tasks, overflow) apart.
	submitted paddedCounter
	queued    paddedCounter
	spawned   paddedCounter
	rejected  paddedCounter
	panicked  paddedCounter

	// The preceding counter's padding keeps state off the metrics cache lines.
	// The sign bit stops admission; the other bits count reservations.
	state atomic.Int64
}

const poolClosedBit int64 = -1 << 63

// NewWorkerPoolWithConfig is the main constructor. It creates a pool with
// explicit configuration. Zero-value fields use the defaults documented on
// WorkerPoolConfig. The Overflow field defaults to OverflowBlock.
//
// This is the recommended constructor for all new code. For code that
// calls Submit from a gnet event-loop goroutine (e.g., inside OnTraffic),
// use NewEventLoopWorkerPool instead — OverflowBlock would stall the
// event loop.
func NewWorkerPoolWithConfig(cfg WorkerPoolConfig) *WorkerPool {
	if cfg.Workers <= 0 {
		cfg.Workers = runtime.NumCPU()
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = cfg.Workers * defaultChannelMultiplier
	}
	p := &WorkerPool{
		tasks:    make(chan poolTask, cfg.QueueSize),
		count:    cfg.Workers,
		overflow: cfg.Overflow,
		done:     make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	p.workersLeft.Store(int64(cfg.Workers))
	for i := 0; i < cfg.Workers; i++ {
		go p.worker()
	}
	return p
}

// NewEventLoopWorkerPool creates a pool with OverflowSpawn policy.
//
// Use this constructor when Submit will be called from a gnet event-loop
// goroutine (e.g., inside OnTraffic or OnTraffic-derived callbacks). The
// Spawn policy ensures Submit never blocks — if the queue is full, a
// goroutine is spawned to run the task. This prevents stalling the event
// loop, which would block ALL connections on that reactor.
//
// Trade-off: under sustained overload, Spawn can create unbounded
// goroutines. This is acceptable for event-loop callers because the
// alternative (blocking) is worse — a stalled event loop serves no one.
//
// For non-event-loop callers (worker-to-worker pipelines, background
// producers), use NewWorkerPoolWithConfig with OverflowBlock instead.
func NewEventLoopWorkerPool(concurrency int) *WorkerPool {
	if concurrency <= 0 {
		concurrency = runtime.NumCPU()
	}
	return NewWorkerPoolWithConfig(WorkerPoolConfig{
		Workers:  concurrency,
		Overflow: OverflowSpawn,
	})
}

// NewWorkerPool creates a pool with `concurrency` goroutines.
//
// Deprecated: This constructor uses OverflowSpawn for backward
// compatibility. New code should use either:
//
//   - NewEventLoopWorkerPool(n) — if Submit is called from a gnet
//     event-loop goroutine (equivalent to this constructor, but explicit)
//   - NewWorkerPoolWithConfig(cfg) — for all other callers (defaults to
//     OverflowBlock, the recommended policy)
//
// This function is retained so existing user code keeps compiling and
// behaving identically. It will not be removed.
func NewWorkerPool(concurrency int) *WorkerPool {
	return NewEventLoopWorkerPool(concurrency)
}

// worker is the goroutine that drains the tasks channel.
//
// Panic recovery lives HERE (not in a per-Submit wrapper) so that Submit
// does not allocate a closure on every call. The worker exits when the
// channel is closed and drained.
func (p *WorkerPool) worker() {
	defer func() {
		if p.workersLeft.Add(-1) == 0 {
			close(p.stopped)
		}
	}()
	for task := range p.tasks {
		p.runTask(task)
	}
}

// reserve pins the queue before a submitter can send. Either this increment
// wins and Shutdown sees the reservation, or Shutdown sets the sign bit and
// the submitter never touches the channel.
func (p *WorkerPool) reserve() bool {
	for {
		n := p.state.Load()
		if n < 0 {
			return false
		}
		if p.state.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// release pairs with reserve on both task completion and failed dispatch.
// Only one transition can reach closed with zero reservations: either this
// decrement or Shutdown setting the sign bit on an already idle pool.
func (p *WorkerPool) release() {
	if p.state.Add(-1) == poolClosedBit {
		close(p.tasks)
	}
}

// runTask releases the reservation even on panic, for queued and spawned work.
func (p *WorkerPool) runTask(task poolTask) {
	defer p.release()
	defer func() {
		if r := recover(); r != nil {
			p.panicked.Add(1)
			fmt.Printf("[Breeze][WorkerPool][PANIC] %v\n%s\n", r, debug.Stack())
		}
	}()
	if task.fn != nil {
		task.fn()
		return
	}
	if task.run != nil {
		task.run.Run()
	}
}

// Submit enqueues a task for execution by a worker goroutine.
//
// Behavior when the queue is full depends on the pool's OverflowPolicy:
//
//   - OverflowBlock:  Submit blocks until a slot is available.
//   - OverflowReject: Submit returns immediately; the task is dropped.
//   - OverflowSpawn:  Submit spawns a goroutine to run the task.
//
// After Shutdown has been called, Submit is a silent no-op.
//
// Submit does NOT return an error. Callers that need to detect rejected
// tasks should use SubmitErr.
func (p *WorkerPool) Submit(f func()) {
	_ = p.submit(poolTask{fn: f})
}

// SubmitErr enqueues a task and returns an error if the task was rejected
// or if the pool is shut down.
//
// Returns nil if the task was queued or spawned.
// Returns ErrPoolClosed if the pool is shut down.
// Returns ErrQueueFull if the queue is full and Overflow == OverflowReject.
func (p *WorkerPool) SubmitErr(f func()) error {
	return p.submit(poolTask{fn: f})
}

// SubmitTask is SubmitErr for a task object; see PoolTask. It allocates nothing
// per submission when the PoolTask is a pointer the caller already owns.
func (p *WorkerPool) SubmitTask(t PoolTask) error {
	return p.submit(poolTask{run: t})
}

// submit transfers the reservation to runTask on success. A blocked submit
// holds a reservation, not a lock: Shutdown can always wake it via done.
func (p *WorkerPool) submit(task poolTask) error {
	p.submitted.Add(1)
	if !p.reserve() {
		return ErrPoolClosed
	}

	switch p.overflow {
	case OverflowReject:
		select {
		case p.tasks <- task:
		default:
			p.rejected.Add(1)
			p.release()
			return ErrQueueFull
		}
	case OverflowSpawn:
		select {
		case p.tasks <- task:
		default:
			p.spawned.Add(1)
			go p.runTask(task)
			return nil
		}
	default: // OverflowBlock and unknown policies
		select {
		case p.tasks <- task:
		case <-p.done:
			p.release()
			return ErrPoolClosed
		}
	}
	p.queued.Add(1)
	return nil
}

// Shutdown stops admission, then waits for outstanding work and workers to
// finish or for ctx to expire. A submission already in progress may still
// succeed; a submitter waiting for space is woken when shutdown begins.
//
// Expiring ctx only ends this caller's wait. The pool finishes draining and
// releases its workers without a second call. Concurrent and repeated calls
// to Shutdown wait for the same drain.
func (p *WorkerPool) Shutdown(ctx context.Context) {
	p.shutdownOnce.Do(func() {
		previous := p.state.Or(poolClosedBit)
		close(p.done)
		if previous == 0 {
			close(p.tasks)
		}
	})
	select {
	case <-p.stopped:
	case <-ctx.Done():
	}
}

// WorkerPoolMetrics is a point-in-time snapshot of pool counters.
type WorkerPoolMetrics struct {
	Submitted int64 // total Submit calls (including rejected/spawned)
	Queued    int64 // tasks successfully enqueued to the channel
	Spawned   int64 // tasks run via `go` fallback (OverflowSpawn only)
	Rejected  int64 // tasks dropped (OverflowReject only)
	Panicked  int64 // tasks that panicked (recovered by worker)
	Workers   int   // configured worker count
	InFlight  int64 // submissions waiting for a slot, queued, or running (including spawned)
}

// Metrics returns a point-in-time snapshot of pool counters.
//
// A nil pool reports the zero snapshot: no workers, nothing submitted. Metrics is
// read by code that holds only the server (the engine options, the diagnostics
// probe), and a server may be built without a pool.
func (p *WorkerPool) Metrics() WorkerPoolMetrics {
	if p == nil {
		return WorkerPoolMetrics{}
	}
	// Queued and Spawned are cumulative, not completion counters. Read the
	// reservation count directly, including while the pool drains.
	return WorkerPoolMetrics{
		Submitted: p.submitted.Load(),
		Queued:    p.queued.Load(),
		Spawned:   p.spawned.Load(),
		Rejected:  p.rejected.Load(),
		Panicked:  p.panicked.Load(),
		Workers:   p.count,
		InFlight:  p.state.Load() &^ poolClosedBit,
	}
}
