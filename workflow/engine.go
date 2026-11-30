package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/breeze/v2/events"
	"github.com/nelthaarion/breeze/v2/observability"
)

// Config configures an [Engine]. Store is required; every other field has
// the default documented on it, so callers set only what they care about.
type Config struct {
	// Store persists execution state. It is required: NewEngine panics
	// without one, because the store decides what survives a restart and,
	// for [NewMemoryStore], how much history is kept — choices that belong to
	// the application. NewMemoryStore(n) is the in-memory store (n finished
	// executions kept; 0 = unlimited) and does not survive the process;
	// anything else implements [Store].
	Store Store

	// Bus is the event bus workflow events are published on. Defaults
	// to [events.Default]. The engine never creates a bus of its own.
	Bus *events.Bus

	// Collector receives observability signals. Defaults to
	// [observability.Default]. Set DisableObservability to opt out.
	Collector *observability.Collector

	// DisableObservability stops the engine publishing signals. It
	// exists because the zero value of Collector must mean "use the
	// default", not "publish nothing".
	DisableObservability bool

	// MaxWorkers bounds how many steps run concurrently across all
	// executions. Defaults to runtime.NumCPU(). Parallel steps are
	// scheduled through this pool, so a workflow can never spawn an
	// unbounded number of goroutines.
	MaxWorkers int

	// ShutdownTimeout bounds how long [Engine.Shutdown] waits for
	// running executions. Defaults to 30s.
	ShutdownTimeout time.Duration

	// OnPanic receives a step's recovered panic. Defaults to nil; the
	// panic is converted into a step failure either way. A panic inside the
	// callback itself is recovered and dropped: it must not take down the
	// execution it is reporting on.
	OnPanic func(workflow, step string, v any, stack []byte)

	// PayloadCodec turns an execution's payload and metadata into bytes for the
	// Store, and back when the execution is resumed. Defaults to [JSONCodec], which
	// writes them as plain JSON; supply one that encrypts or redacts if the store
	// should not see them in the clear. See [PayloadCodec].
	PayloadCodec PayloadCodec

	// OnStoreError receives every error the Store returns from a call the engine
	// cannot act on: persisting a state change or a step record. The execution
	// carries on regardless — a flaky store must not abort work that already
	// happened — which meant a durable engine whose store was failing looked
	// healthy while recording nothing. op names the call: "create-workflow",
	// "update-workflow", "save-step", "list-steps", "pending-workflows" or
	// "find-idempotency-key". Defaults to nil; the failures are counted either
	// way and reported by the diagnostic probe as store_errors. A panic inside
	// the callback is recovered and dropped.
	OnStoreError func(op, executionID string, err error)
}

// Result is the outcome of one execution.
type Result struct {
	ExecutionID string
	Workflow    string
	State       State
	Steps       []StepResult
	Duration    time.Duration
	Err         error
}

// StepResult is the outcome of one step within an execution.
type StepResult struct {
	Name        string
	State       State
	Attempts    int
	Duration    time.Duration
	Err         error
	Skipped     bool
	Compensated bool
}

// Engine runs workflows. It is safe for concurrent use, and a process
// normally has one, though nothing prevents several.
type Engine struct {
	cfg   Config
	store Store
	bus   *events.Bus
	col   *observability.Collector

	mu     sync.RWMutex
	defs   map[string]*Definition
	unsubs []func()
	closed atomic.Bool

	// running counts the executions in progress, for Shutdown to wait on. It is
	// only ever incremented through beginRun, under runMu, so that an Add can never
	// race the Wait Shutdown starts once the engine is closed.
	runMu   sync.Mutex
	running sync.WaitGroup

	// active holds the ids of the executions this engine is running right now. It
	// is what stops Resume — which asks the store for everything that is not
	// finished, and that includes what is running — from starting a second copy of
	// an execution that is already in progress. A mutex and a map rather than a
	// sync.Map: this is written twice per execution, and sync.Map allocates an
	// entry and a boxed key for every new one.
	activeMu sync.Mutex
	active   map[string]struct{}

	// salt is random, fixed for the life of the engine, and part of every execution
	// id it mints. See nextID.
	salt string

	// triggerSlots holds, per workflow name, the slots that bound how many executions
	// its event trigger may have in flight (see On). A workflow with no entry is
	// unbounded. Written by Register, under mu.
	triggerSlots   map[string]chan struct{}
	triggerDropped atomic.Uint64

	// codec turns payloads and metadata into bytes for the Store, and back.
	codec PayloadCodec

	// storeErrors counts the Store failures reported to OnStoreError.
	storeErrors atomic.Uint64

	// sem bounds concurrent step execution across every execution.
	sem chan struct{}

	// Counters for the diagnostic probe.
	//
	// Unconditional atomics rather than diag.Counter's gated ones, and the
	// reason is the unit of work: one increment happens per *execution* or per
	// *step*, each of which already writes to a Store, emits an event and
	// publishes an observability signal. An atomic add is not measurable against
	// that, and gating it would mean a workflow engine that cannot say how many
	// workflows it ran unless someone thought to enable counting first — which
	// is the exact question this subsystem exists to answer.
	started      atomic.Uint64
	completed    atomic.Uint64
	failed       atomic.Uint64
	compensated  atomic.Uint64
	stepsRun     atomic.Uint64
	stepRetries  atomic.Uint64
	lastRunNanos atomic.Int64

	// inflight guards idempotent starts within the process, covering
	// the window before the store has the record.
	inflight sync.Map // key -> *sync.Once-guarded executionID

	seq atomic.Uint64
}

// NewEngine returns an engine configured by cfg.
func NewEngine(cfg ...Config) *Engine {
	var c Config
	if len(cfg) > 0 {
		c = cfg[0]
	}
	if c.Store == nil {
		panic("workflow: Config.Store is required — pass workflow.NewMemoryStore(n) to keep the n most recent " +
			"finished executions in memory (0 = unlimited), or your own Store")
	}
	if c.PayloadCodec == nil {
		c.PayloadCodec = JSONCodec{}
	}
	if c.Bus == nil {
		c.Bus = events.Default
	}
	if c.MaxWorkers <= 0 {
		c.MaxWorkers = runtime.NumCPU()
	}
	if c.ShutdownTimeout <= 0 {
		c.ShutdownTimeout = 30 * time.Second
	}
	col := c.Collector
	if col == nil && !c.DisableObservability {
		col = observability.Default()
	}
	if c.DisableObservability {
		col = nil
	}
	e := &Engine{
		cfg:   c,
		store: c.Store,
		bus:   c.Bus,
		col:   col,
		defs:  make(map[string]*Definition),
		sem:   make(chan struct{}, c.MaxWorkers),

		active: make(map[string]struct{}),

		triggerSlots: make(map[string]chan struct{}),
		codec:        c.PayloadCodec,
	}
	var salt [4]byte
	_, _ = rand.Read(salt[:])
	e.salt = hex.EncodeToString(salt[:])
	RegisterDiagnostics(e)
	return e
}

// beginRun registers one execution with the engine, and reports false when the
// engine is closed and cannot take it. Every execution goes through it and ends
// with e.running.Done.
//
// The check and the Add happen under runMu, and Shutdown closes the engine under
// the same lock. That ordering is the point: sync.WaitGroup forbids an Add that
// starts from zero while another goroutine is in Wait, and a trigger that fired
// just as Shutdown began could do exactly that — a panic in the best case, an
// execution Shutdown never waited for in the worst.
func (e *Engine) beginRun() bool {
	e.runMu.Lock()
	defer e.runMu.Unlock()
	if e.closed.Load() {
		return false
	}
	e.running.Add(1)
	return true
}

// Register validates a definition and adds it to the engine. A
// definition with an event trigger is subscribed to the bus here, so
// registration is the single point where a workflow becomes live.
func (e *Engine) Register(d *Definition) error {
	if d == nil {
		return fmt.Errorf("%w: nil definition", ErrInvalidWorkflow)
	}
	if err := d.Validate(); err != nil {
		return err
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}

	e.mu.Lock()
	if _, exists := e.defs[d.name]; exists {
		e.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrDuplicateWorkflow, d.name)
	}
	e.defs[d.name] = d
	if d.trig != nil && d.trig.maxInFlight > 0 {
		e.triggerSlots[d.name] = make(chan struct{}, d.trig.maxInFlight)
	}
	e.mu.Unlock()

	if d.trig != nil {
		name := d.name
		trigger := d.trig.name
		unsub := d.trig.subscribe(e.bus, func(payload any) {
			// A trigger starts the execution asynchronously: the
			// emitter of an event must not wait for a workflow, and
			// blocking here would make Emit as slow as the slowest
			// workflow listening to it.
			e.startAsync(name, payload, trigger)
		})
		e.mu.Lock()
		e.unsubs = append(e.unsubs, unsub)
		closed := e.closed.Load()
		e.mu.Unlock()
		if closed {
			// Shutdown ran between the check above and the subscription. It has
			// already taken the list of subscriptions to cancel, so this one would
			// never be, and the bus would keep delivering to an engine that is gone.
			unsub()
			return ErrEngineClosed
		}
	}
	return nil
}

// Definitions returns the names of every registered workflow.
func (e *Engine) Definitions() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, 0, len(e.defs))
	for name := range e.defs {
		out = append(out, name)
	}
	return out
}

// Definition returns a registered definition for inspection.
func (e *Engine) Definition(name string) (*Definition, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	d, ok := e.defs[name]
	return d, ok
}

// RunOption configures a single execution.
type RunOption func(*runOptions)

type runOptions struct {
	idempotencyKey string
	correlationID  string
	executionID    string
	trigger        string
	meta           map[string]any
	resume         *WorkflowRecord
}

// WithIdempotencyKey makes a start a no-op when an execution with the
// same key already exists for the workflow, which is what makes an
// at-least-once event delivery safe.
func WithIdempotencyKey(key string) RunOption {
	return func(o *runOptions) { o.idempotencyKey = key }
}

// WithCorrelationID ties the execution to a wider operation.
func WithCorrelationID(id string) RunOption {
	return func(o *runOptions) { o.correlationID = id }
}

// WithExecutionID sets the execution's identifier instead of letting
// the engine generate one.
func WithExecutionID(id string) RunOption {
	return func(o *runOptions) { o.executionID = id }
}

// WithMetadata seeds the execution context's metadata.
func WithMetadata(meta map[string]any) RunOption {
	return func(o *runOptions) { o.meta = meta }
}

// Run executes a workflow and waits for it to finish.
//
// The returned error is nil only when the execution completed; a failed,
// cancelled, timed-out or compensated execution returns the failure that
// caused it, and Result carries the per-step detail either way.
func (e *Engine) Run(ctx context.Context, name string, payload any, opts ...RunOption) (Result, error) {
	if e.closed.Load() {
		return Result{}, ErrEngineClosed
	}
	e.mu.RLock()
	def, ok := e.defs[name]
	e.mu.RUnlock()
	if !ok {
		return Result{}, fmt.Errorf("%w: %s", ErrWorkflowNotFound, name)
	}

	var o runOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	if !e.beginRun() {
		return Result{}, ErrEngineClosed
	}
	defer e.running.Done()
	return e.execute(ctx, def, payload, o)
}

// startAsync runs a workflow in the background, for event triggers.
func (e *Engine) startAsync(name string, payload any, triggerName string) {
	if e.closed.Load() {
		return
	}
	e.mu.RLock()
	def, ok := e.defs[name]
	slots := e.triggerSlots[name]
	e.mu.RUnlock()
	if !ok {
		return
	}

	// Take a slot before anything is started: a trigger that cannot get one is
	// dropped here, on the emitter's goroutine, without a goroutine, a store
	// record or a reference to the payload having been created for it.
	if slots != nil {
		select {
		case slots <- struct{}{}:
		default:
			e.triggerDropped.Add(1)
			return
		}
	}
	if !e.beginRun() {
		if slots != nil {
			<-slots
		}
		return
	}
	go func() {
		defer e.running.Done()
		if slots != nil {
			defer func() { <-slots }()
		}
		// A triggered execution is not bound to the emitter's context:
		// the emitter has moved on, and cancelling the workflow when
		// its trigger's dispatch ended would defeat the point.
		_, _ = e.execute(context.Background(), def, payload, runOptions{trigger: triggerName})
	}()
}

// nextID returns an execution identifier.
//
// The clock and the counter make it unique within a process. The engine's random
// salt makes it unique across them: the Store interface exists so that several
// instances can share a database, and two of them that started together would
// otherwise both produce "<workflow>-<same nanosecond>-1" — one execution would
// then be refused as already existing, or worse, be taken for the other's. The
// salt is drawn once per engine rather than once per id, so minting one costs no
// system call.
func (e *Engine) nextID(workflow string) string {
	b := make([]byte, 0, len(workflow)+48)
	b = append(b, workflow...)
	b = append(b, '-')
	b = strconv.AppendInt(b, time.Now().UnixNano(), 10)
	b = append(b, '-')
	b = strconv.AppendUint(b, e.seq.Add(1), 10)
	b = append(b, '-')
	b = append(b, e.salt...)
	return string(b)
}

// markActive records that this engine is now running the execution, and reports
// false if it already was.
func (e *Engine) markActive(id string) bool {
	e.activeMu.Lock()
	_, running := e.active[id]
	if !running {
		e.active[id] = struct{}{}
	}
	e.activeMu.Unlock()
	return !running
}

func (e *Engine) unmarkActive(id string) {
	e.activeMu.Lock()
	delete(e.active, id)
	e.activeMu.Unlock()
}

func (e *Engine) isActive(id string) bool {
	e.activeMu.Lock()
	_, running := e.active[id]
	e.activeMu.Unlock()
	return running
}

// execute is the whole lifecycle of one execution.
func (e *Engine) execute(ctx context.Context, def *Definition, payload any, o runOptions) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	execID := o.executionID
	if execID == "" {
		execID = e.nextID(def.name)
	}

	// An execution this engine is already running is not started again. Resume
	// asks the store for everything that is not finished, which includes what is
	// running right now, so a second Resume — or the first one, after triggers have
	// already fired — would otherwise run the same execution twice, in parallel,
	// with every side effect doubled. A fresh start that reuses a running id is
	// left to CreateWorkflow, which refuses it with the error callers know.
	if e.markActive(execID) {
		defer e.unmarkActive(execID)
	} else if o.resume != nil {
		return Result{ExecutionID: execID, Workflow: def.name, State: StateRunning}, nil
	}

	// Idempotency: an existing execution for the key wins, and the caller gets
	// its outcome rather than a second run. A resumed execution already holds its
	// key, so it skips this.
	//
	// The in-process gate is taken BEFORE the lookup. It used to come after: a
	// start could read the store, find nothing, and then take the gate in the
	// instant after a concurrent start with the same key had finished, released it
	// and gone — two executions for one key. With the gate first, the lookup and
	// the create happen with every other start of this key held out.
	if o.idempotencyKey != "" && o.resume == nil {
		gate := def.name + "\x00" + o.idempotencyKey
		if holder, loaded := e.inflight.LoadOrStore(gate, execID); loaded {
			// Another start with this key is running right now. Name its execution
			// instead of returning a Result with no id, which gave the caller
			// nothing to look up.
			id, _ := holder.(string)
			return Result{ExecutionID: id, Workflow: def.name, State: StateRunning}, nil
		}
		defer e.inflight.Delete(gate)

		rec, found, err := e.store.FindByIdempotencyKey(ctx, def.name, o.idempotencyKey)
		switch {
		case err != nil:
			// A lookup that fails does not stop the start: if the key cannot be
			// checked, running is the safer default, because a duplicate execution
			// is recoverable and a silently dropped one is not. What changed is that
			// the failure is no longer invisible — it is counted, and reported to
			// Config.OnStoreError.
			e.storeFailed("find-idempotency-key", execID, err)
		case found:
			return Result{
				ExecutionID: rec.ExecutionID,
				Workflow:    def.name,
				State:       rec.State,
				Err:         recErr(rec.Err),
			}, nil
		}
	}

	start := time.Now()

	// A workflow timeout governs the whole execution; individual step
	// timeouts nest inside it.
	if def.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, def.timeout)
		defer cancel()
	}

	// A resumed execution gets back what was persisted for it. The payload stays as bytes
	// until a step asks for it as a particular type (see Payload); the metadata, whose types
	// were not recorded, is decoded now.
	if o.resume != nil {
		if len(o.resume.Payload) > 0 {
			payload = &restoredPayload{data: o.resume.Payload, codec: e.codec}
		}
		if len(o.resume.Metadata) > 0 {
			o.meta = e.decodeMeta(execID, o.resume.Metadata)
		}
	}
	wctx := newContext(ctx, def.name, execID, o.correlationID, payload, o.meta)

	rec := WorkflowRecord{
		ExecutionID:    execID,
		Workflow:       def.name,
		Version:        def.version,
		State:          StatePending,
		IdempotencyKey: o.idempotencyKey,
		CorrelationID:  o.correlationID,
		StartedAt:      start,
		UpdatedAt:      start,
	}
	if o.resume != nil {
		// Rewriting the record must not erase what it held.
		rec.Payload, rec.Metadata = o.resume.Payload, o.resume.Metadata
	} else {
		rec.Payload = e.encodePayload(execID, payload)
		rec.Metadata = e.encodeMeta(execID, wctx.metaSnapshot())
	}
	// Steps call this as they finish, before they are recorded as completed.
	wctx.persist = func(c context.Context) { e.persistMetadata(c, wctx, &rec) }

	// completed carries the steps already done by a previous run that
	// is being resumed. It must be read before the record is rewritten.
	completed := map[string]bool{}
	if o.resume != nil {
		// The record Resume was handed is a snapshot. The execution may have ended in
		// the moment since — the original run finishing as Resume looked — and
		// rewriting a finished record as pending would reopen it.
		if cur, gerr := e.store.GetWorkflow(ctx, execID); gerr == nil && cur.State.Terminal() {
			return Result{ExecutionID: execID, Workflow: def.name, State: cur.State, Err: recErr(cur.Err)}, nil
		}
		steps, err := e.store.ListSteps(ctx, execID)
		if err != nil {
			// Without the step history there is no telling which steps already ran,
			// and guessing "none" re-runs them all: their side effects a second time,
			// which is the one thing a resume promises not to do. The record is left
			// as it is, so the next Resume tries again.
			e.storeFailed("list-steps", execID, err)
			return Result{ExecutionID: execID, Workflow: def.name, State: StateFailed},
				fmt.Errorf("%w: %w", ErrPersistenceFailure, err)
		}
		for _, s := range steps {
			if s.State == StateCompleted {
				completed[s.Step] = true
			}
		}
		// A resumed execution already has a record; overwriting it
		// keeps the step history that says where to pick up, which
		// deleting and recreating would destroy.
		//
		// The version is the one the execution started under, not the current
		// definition's: Version exists so that a resumed execution can be told apart
		// from one of the shape now registered, and stamping it with the new number
		// erased exactly that.
		rec.StartedAt = o.resume.StartedAt
		if o.resume.Version != 0 {
			rec.Version = o.resume.Version
		}
		if err := e.store.UpdateWorkflow(ctx, rec); err != nil {
			e.storeFailed("update-workflow", execID, err)
			return Result{ExecutionID: execID, Workflow: def.name, State: StateFailed},
				fmt.Errorf("%w: %w", ErrPersistenceFailure, err)
		}
	} else if err := e.store.CreateWorkflow(ctx, rec); err != nil {
		// Another process won the key between our lookup and our insert. The store is
		// the only place that can see both, and it said no: hand back the execution
		// that won, as a lookup that had found it would have.
		if o.idempotencyKey != "" && errors.Is(err, ErrWorkflowAlreadyExist) {
			if won, found, ferr := e.store.FindByIdempotencyKey(ctx, def.name, o.idempotencyKey); ferr == nil && found && won.ExecutionID != execID {
				return Result{
					ExecutionID: won.ExecutionID,
					Workflow:    def.name,
					State:       won.State,
					Err:         recErr(won.Err),
				}, nil
			}
		}
		e.storeFailed("create-workflow", execID, err)
		return Result{ExecutionID: execID, Workflow: def.name, State: StateFailed},
			fmt.Errorf("%w: %w", ErrPersistenceFailure, err)
	}

	e.emit(events.WorkflowStarted{
		Workflow:    def.name,
		ExecutionID: execID,
		Trigger:     o.trigger,
		Steps:       def.Len(),
		StepNames:   def.StepNames(),
		Time:        start,
	})
	e.started.Add(1)
	e.lastRunNanos.Store(start.UnixNano())
	e.setState(ctx, &rec, StateRunning, nil)

	res, spans := e.runSteps(ctx, def, wctx, execID, completed)
	res.ExecutionID = execID
	res.Workflow = def.name
	res.Duration = time.Since(start)

	// The terminal state is derived by stateFor, the same classifier
	// the steps use, so a step timeout and an execution timeout cannot
	// be categorised differently. Compensation may change it again
	// below.
	if res.Err == nil {
		res.State = StateCompleted
		e.completed.Add(1)
		e.emit(events.WorkflowCompleted{
			Workflow: def.name, ExecutionID: execID,
			Steps: len(res.Steps), Duration: res.Duration,
		})
	} else {
		res.State = stateFor(res.Err)
		e.failed.Add(1)
		switch res.State {
		case StateTimedOut:
			// WorkflowTimedOut documents Step as empty when the whole execution ran
			// out of time, and Timeout as the deadline that was exceeded. The event
			// used to name whichever step was running and always carry the workflow's
			// timeout — zero, when it was the step's own deadline that fired.
			step, timeout := "", def.timeout
			if errors.Is(res.Err, ErrStepTimeout) {
				step = failedStep(res)
				if s := def.stepNamed(step); s != nil && s.timeout > 0 {
					timeout = s.timeout
				}
			}
			e.emit(events.WorkflowTimedOut{
				Workflow: def.name, ExecutionID: execID,
				Step: step, Timeout: timeout,
			})
		case StateCancelled:
			e.emit(events.WorkflowCancelled{
				Workflow: def.name, ExecutionID: execID,
				Step: failedStep(res), Reason: res.Err.Error(),
			})
		}
	}

	if res.Err != nil {
		// Compensate whatever succeeded, in reverse order.
		failedState := res.State
		e.refreshMetadata(wctx, &rec)
		if compensated := e.compensate(def, wctx, execID, res, &rec); compensated {
			res.State = StateCompensated
			e.compensated.Add(1)
		}
		if failedState == StateFailed && res.State == StateFailed {
			e.emit(events.WorkflowFailed{
				Workflow: def.name, ExecutionID: execID,
				Step: failedStep(res), Duration: res.Duration, Err: res.Err.Error(),
			})
		}
	}

	e.refreshMetadata(wctx, &rec)
	e.setState(context.WithoutCancel(ctx), &rec, res.State, res.Err)
	e.publishSignal(def, res, spans, o)
	return res, res.Err
}

// runSteps walks the plan level by level, running each level with
// bounded parallelism and stopping at the first failure.
func (e *Engine) runSteps(ctx context.Context, def *Definition, wctx *Context, execID string, completed map[string]bool) (Result, []observability.Span) {
	var (
		res   Result
		spans []observability.Span
		mu    sync.Mutex
	)
	layers, err := def.plan()
	if err != nil {
		res.Err = err
		return res, spans
	}

	for level, layer := range layers {
		// A cancelled or expired context ends the walk before starting
		// more work.
		if err := ctx.Err(); err != nil {
			res.Err = translateCtxErr(err, def.timeout)
			return res, spans
		}

		var wg sync.WaitGroup
		for _, step := range layer {
			step := step

			if completed[step.name] {
				// Durable resume: a step that already succeeded is
				// never re-executed.
				mu.Lock()
				res.Steps = append(res.Steps, StepResult{Name: step.name, State: StateCompleted})
				spans = append(spans, observability.Span{
					Name: step.name, Phase: levelLabel(level),
					Index: step.index, Skipped: true,
				})
				mu.Unlock()
				continue
			}

			wg.Add(1)
			if !e.acquire(ctx) {
				// The execution was cancelled, or ran out of time, while every worker
				// slot was busy. Stop launching rather than queue behind other
				// executions for a slot this one has no use for.
				wg.Done()
				mu.Lock()
				if res.Err == nil {
					res.Err = translateCtxErr(ctx.Err(), def.timeout)
				}
				mu.Unlock()
				break
			}
			go func() {
				defer wg.Done()
				defer e.release()

				sr, span := e.runStep(ctx, def, step, wctx, execID)
				// The span's phase carries the DAG level. Steps that
				// share a level ran concurrently, which is what lets
				// the dashboard draw parallel branches without the
				// workflow package knowing anything about rendering.
				span.Phase = levelLabel(level)
				mu.Lock()
				res.Steps = append(res.Steps, sr)
				spans = append(spans, span)
				if sr.Err != nil && res.Err == nil {
					res.Err = sr.Err
				}
				mu.Unlock()
			}()
		}
		wg.Wait()

		if res.Err != nil {
			return res, spans
		}
	}
	return res, spans
}

// acquire takes a worker slot, bounding total concurrency, and reports false if
// ctx ended before one came free.
//
// It used to be a bare channel send. With every slot held by long steps — or by an
// execution waiting on a slow dependency — an execution whose context had already
// been cancelled, or whose workflow timeout had passed, sat in the send until some
// other execution let go, so Run(ctx) did not return when ctx did and the timeout
// was not a timeout for anything queued.
func (e *Engine) acquire(ctx context.Context) bool {
	select {
	case e.sem <- struct{}{}:
		return true
	default:
	}
	select {
	case e.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *Engine) release() { <-e.sem }

// runStep executes one step with its condition, timeout and retries.
func (e *Engine) runStep(ctx context.Context, def *Definition, step *Step, wctx *Context, execID string) (StepResult, observability.Span) {
	sr := StepResult{Name: step.name, State: StateRunning}
	started := time.Now()

	if step.cond != nil {
		run, cerr := e.evalCondition(ctx, def, step, wctx)
		if cerr != nil {
			// The condition panicked. It is application code like the step it guards,
			// and it runs on a goroutine of its own: nothing above here recovers, so an
			// unguarded panic ended the process, where the same panic inside the step
			// would have failed one step. It fails this one, without a retry: a
			// condition that panics on this input will panic again.
			sr.Duration = time.Since(started)
			sr.State = StateFailed
			sr.Err = e.stepError(def, execID, step, 0, cerr)
			e.emit(events.WorkflowStepFailed{
				Workflow: def.name, ExecutionID: execID, Step: step.name,
				Duration: sr.Duration, Err: cerr.Error(),
			})
			e.saveStep(ctx, StepRecord{
				ExecutionID: execID, Step: step.name, State: StateFailed, Err: cerr.Error(),
				StartedAt: started, UpdatedAt: time.Now(), FinishedAt: time.Now(),
			})
			return sr, observability.Span{
				Name: step.name, Duration: sr.Duration, DurationMS: msOf(sr.Duration),
				Err: cerr.Error(), Failed: true, Index: step.index,
			}
		}
		if !run {
			sr.State, sr.Skipped = StateCompleted, true
			return sr, observability.Span{Name: step.name, Skipped: true, Index: step.index, Priority: 0}
		}
	}

	policy := def.policyFor(step)
	maxAttempts := policy.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		sr.Attempts = attempt
		e.stepsRun.Add(1)
		if attempt > 1 {
			e.stepRetries.Add(1)
		}

		e.emit(events.WorkflowStepStarted{
			Workflow: def.name, ExecutionID: execID, Step: step.name, Attempt: attempt,
		})
		e.saveStep(ctx, StepRecord{
			ExecutionID: execID, Step: step.name, State: StateRunning,
			Attempt: attempt, StartedAt: started, UpdatedAt: time.Now(),
		})

		attemptStart := time.Now()
		err = e.invoke(ctx, def, step, wctx, step.timeout, attempt, step.fn)
		dur := time.Since(attemptStart)

		if err == nil {
			sr.State = StateCompleted
			sr.Duration = time.Since(started)
			e.emit(events.WorkflowStepCompleted{
				Workflow: def.name, ExecutionID: execID,
				Step: step.name, Attempt: attempt, Duration: dur,
			})
			// What the step put in the context goes to the Store first. A step recorded as
			// completed is never run again, so it must not be possible for a crash to leave
			// the record saying "done" and the metadata it computed missing.
			if wctx.persist != nil {
				wctx.persist(ctx)
			}
			e.saveStep(ctx, StepRecord{
				ExecutionID: execID, Step: step.name, State: StateCompleted,
				Attempt: attempt, StartedAt: started, UpdatedAt: time.Now(), FinishedAt: time.Now(),
			})
			return sr, observability.Span{
				Name: step.name, Duration: dur, DurationMS: msOf(dur), Index: step.index,
			}
		}

		retrying := policy.ShouldRetry(attempt, err)
		e.emit(events.WorkflowStepFailed{
			Workflow: def.name, ExecutionID: execID, Step: step.name,
			Attempt: attempt, Duration: dur, Err: err.Error(), Retryable: retrying,
		})
		if !retrying {
			break
		}

		delay := policy.Delay(attempt)
		e.emit(events.WorkflowRetrying{
			Workflow: def.name, ExecutionID: execID, Step: step.name,
			Attempt: attempt + 1, Delay: delay,
		})
		e.saveStep(ctx, StepRecord{
			ExecutionID: execID, Step: step.name, State: StateWaiting,
			Attempt: attempt, Err: err.Error(), StartedAt: started, UpdatedAt: time.Now(),
		})

		// Waiting must remain cancellable: a shutdown should not have
		// to outlast a 30s backoff.
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			err = translateCtxErr(ctx.Err(), def.timeout)
			sr.State, sr.Err = stateFor(err), e.stepError(def, execID, step, attempt, err)
			sr.Duration = time.Since(started)
			return sr, observability.Span{
				Name: step.name, Duration: sr.Duration, DurationMS: msOf(sr.Duration),
				Err: err.Error(), Failed: true, Index: step.index,
			}
		}
	}

	sr.Duration = time.Since(started)
	sr.State = stateFor(err)
	sr.Err = e.stepError(def, execID, step, sr.Attempts, err)
	e.saveStep(ctx, StepRecord{
		ExecutionID: execID, Step: step.name, State: sr.State, Attempt: sr.Attempts,
		Err: err.Error(), StartedAt: started, UpdatedAt: time.Now(), FinishedAt: time.Now(),
	})
	return sr, observability.Span{
		Name: step.name, Duration: sr.Duration, DurationMS: msOf(sr.Duration),
		Err: err.Error(), Failed: true, Index: step.index,
	}
}

// invoke runs a step function under its timeout, converting a panic into
// an error so that one bad step cannot take the process down.
func (e *Engine) invoke(ctx context.Context, def *Definition, step *Step, wctx *Context, timeout time.Duration, attempt int, fn StepFunc) (err error) {
	stepCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		stepCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	defer func() {
		if r := recover(); r != nil {
			err = e.recovered(def, step, r)
		}
	}()

	// The step gets a Context of its own, carrying its own name and attempt. It
	// used to be the execution's shared one, whose step and attempt were rewritten
	// by every step as it started.
	err = fn(wctx.forStep(stepCtx, step.name, attempt))

	// A step that returns its context's error, or none at all, after
	// its deadline passed has timed out; report that rather than the
	// generic cancellation.
	if stepCtx.Err() != nil && ctx.Err() == nil {
		if errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %s after %s", ErrStepTimeout, step.name, timeout)
		}
	}
	if err != nil {
		// A step that surfaces its context's own error did not fail on
		// its own terms — the execution's deadline or cancellation did.
		// Translating here keeps context sentinels from leaking out in
		// place of the package's vocabulary, which is what decides
		// whether the run is classified as timed out or merely failed.
		if ctx.Err() != nil &&
			(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return translateCtxErr(ctx.Err(), def.timeout)
		}
		return err
	}
	if ctx.Err() != nil {
		return translateCtxErr(ctx.Err(), def.timeout)
	}
	return nil
}

// recovered turns a recovered panic into the error the step fails with, after
// reporting it to Config.OnPanic. A panic inside OnPanic is swallowed: the callback
// runs in the deferred function that is already containing one panic, and one that
// escaped it would end the process — the thing the recovery is there to prevent.
func (e *Engine) recovered(def *Definition, step *Step, r any) error {
	if e.cfg.OnPanic != nil {
		stack := debug.Stack()
		func() {
			defer func() { _ = recover() }()
			e.cfg.OnPanic(def.name, step.name, r, stack)
		}()
	}
	return fmt.Errorf("%w: %v", ErrStepPanicked, r)
}

// evalCondition runs a step's condition with the same containment as the step.
// It reports the verdict, or the error a panic was converted into.
func (e *Engine) evalCondition(ctx context.Context, def *Definition, step *Step, wctx *Context) (run bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			run, err = false, e.recovered(def, step, r)
		}
	}()
	return step.cond(wctx.forStep(ctx, step.name, 0)), nil
}

// compensate rolls back the completed steps in reverse order. It
// reports whether rollback finished cleanly.
func (e *Engine) compensate(def *Definition, wctx *Context, execID string, res Result, rec *WorkflowRecord) bool {
	// Compensation runs on a context detached from the failure: the
	// execution's context may already be cancelled or expired, and
	// rollback still has to happen.
	ctx := context.WithoutCancel(wctx.Ctx)

	done := make([]*Step, 0, len(res.Steps))
	byName := make(map[string]StepResult, len(res.Steps))
	for _, sr := range res.Steps {
		byName[sr.Name] = sr
	}
	for _, s := range def.steps {
		sr, ok := byName[s.name]
		if ok && sr.State == StateCompleted && !sr.Skipped && s.compensate != nil {
			done = append(done, s)
		}
	}
	if len(done) == 0 {
		return false
	}

	start := time.Now()
	e.emit(events.WorkflowCompensationStarted{
		Workflow: def.name, ExecutionID: execID, Steps: len(done), Cause: res.Err.Error(),
	})
	e.setState(ctx, rec, StateCompensating, res.Err)

	ok := true
	for i := len(done) - 1; i >= 0; i-- {
		s := done[i]
		policy := s.compRetry
		attempts := policy.MaxAttempts
		if attempts < 1 {
			attempts = 1
		}

		var err error
		for attempt := 1; attempt <= attempts; attempt++ {
			err = e.invoke(ctx, def, s, wctx, s.compTimeout, attempt, StepFunc(s.compensate))
			if err == nil || !policy.ShouldRetry(attempt, err) {
				break
			}
			timer := time.NewTimer(policy.Delay(attempt))
			<-timer.C
		}

		if err != nil {
			ok = false
			e.emit(events.WorkflowCompensationFailed{
				Workflow: def.name, ExecutionID: execID, Step: s.name, Err: err.Error(),
			})
			// A failed rollback does not stop the remaining ones: the
			// other side effects still need undoing, and stopping
			// would leave strictly more damage behind.
			continue
		}
		e.saveStep(ctx, StepRecord{
			ExecutionID: execID, Step: s.name, State: StateCompensated,
			UpdatedAt: time.Now(), FinishedAt: time.Now(), Compensated: true,
		})
	}

	if ok {
		e.emit(events.WorkflowCompensationCompleted{
			Workflow: def.name, ExecutionID: execID, Steps: len(done), Duration: time.Since(start),
		})
	}
	return ok
}

// Resume continues the executions that were interrupted by a restart.
// Steps that already completed are not run again.
//
// # What a resumed execution has
//
// The store persists, with the execution, everything a step can see: which steps
// finished and on which attempt, the idempotency key, the version the execution
// started under — and the payload it was started with and the metadata steps have put
// in the context with [Context.Set]. A resumed execution gets the payload and the
// metadata back.
//
// The payload is encoded when the execution starts and the metadata when a step that
// changed it completes (before the step is recorded as completed, so the record can
// never say "done" without what the step computed). After a resume [Payload] decodes
// the payload into the type the step asks for, so it works for any type the codec can
// read; metadata values, whose types were not recorded, come back in the codec's
// generic form — under the default [JSONCodec] a number is a float64.
//
// Two things follow. A payload or metadata value the codec cannot encode — a channel,
// a function — is not persisted, is reported through [Config.OnStoreError], and is
// simply missing after a resume. And everything persisted is written in the clear:
// the payload is usually the event that started the workflow, and metadata is whatever
// steps chose to share, so either can hold a token or a card number. Supply a
// [Config.PayloadCodec] that encrypts or redacts if the store should not see them;
// one that returns no bytes persists nothing.
//
// An execution this engine is already running is skipped, so calling Resume
// while earlier work is still in flight — or twice — does not start a second copy
// of anything. The count returned is the number of executions started.
//
// Resume is a no-op for workflows that are no longer registered, so
// removing a definition cannot resurrect its executions.
func (e *Engine) Resume(ctx context.Context) (int, error) {
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	pending, err := e.store.PendingWorkflows(ctx)
	if err != nil {
		e.storeFailed("pending-workflows", "", err)
		return 0, fmt.Errorf("%w: %w", ErrPersistenceFailure, err)
	}

	var resumed int
	for _, rec := range pending {
		e.mu.RLock()
		def, ok := e.defs[rec.Workflow]
		e.mu.RUnlock()
		if !ok {
			continue
		}
		// Not finished is not the same as not running: the store lists both. An
		// execution this engine has in hand — started a moment ago, or by an earlier
		// call to Resume — is left alone, not started a second time.
		if e.isActive(rec.ExecutionID) {
			continue
		}
		if !e.beginRun() {
			break // the engine was shut down while we were listing
		}

		// The record is reused rather than recreated: its step history
		// is what tells the engine which steps are already done, so
		// deleting it would forget exactly what resume needs.
		old := rec
		go func(d *Definition, r WorkflowRecord) {
			defer e.running.Done()
			_, _ = e.execute(context.Background(), d, nil, runOptions{
				executionID:    r.ExecutionID,
				correlationID:  r.CorrelationID,
				idempotencyKey: r.IdempotencyKey, // kept on the record, not erased by the rewrite
				resume:         &old,
			})
		}(def, rec)
		resumed++
	}
	return resumed, nil
}

// Shutdown stops accepting work and waits for running executions,
// bounded by the configured timeout.
func (e *Engine) Shutdown(ctx context.Context) error {
	// Closed under runMu, the lock beginRun takes: every execution that was admitted
	// has already counted itself in e.running by the time the Wait below starts.
	e.runMu.Lock()
	already := e.closed.Swap(true)
	e.runMu.Unlock()
	if already {
		return nil
	}

	// Unsubscribing first means no new execution can be triggered
	// while the running ones drain.
	e.mu.Lock()
	unsubs := e.unsubs
	e.unsubs = nil
	e.mu.Unlock()
	for _, unsub := range unsubs {
		unsub()
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.cfg.ShutdownTimeout)
		defer cancel()
	}

	done := make(chan struct{})
	go func() {
		e.running.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("workflow: shutdown timed out: %w", ctx.Err())
	}
}

// --- helpers ---

// emit publishes a framework event, ignoring listener errors: a
// listener's failure is its own business and must not fail a workflow.
func (e *Engine) emit(event any) {
	if e.bus == nil {
		return
	}
	switch ev := event.(type) {
	case events.WorkflowStarted:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowStepStarted:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowStepCompleted:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowStepFailed:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowRetrying:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowTimedOut:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowCancelled:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowCompleted:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowFailed:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowCompensationStarted:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowCompensationCompleted:
		_ = events.EmitBus(e.bus, ev)
	case events.WorkflowCompensationFailed:
		_ = events.EmitBus(e.bus, ev)
	}
}

// setState persists a state transition, refusing illegal ones so a late
// update cannot resurrect a terminal execution.
func (e *Engine) setState(ctx context.Context, rec *WorkflowRecord, next State, err error) {
	if !rec.State.CanTransitionTo(next) {
		return
	}
	rec.State = next
	rec.UpdatedAt = time.Now()
	if err != nil {
		rec.Err = err.Error()
	}
	if next.Terminal() {
		rec.FinishedAt = rec.UpdatedAt
	}
	// Persisting a state change does not depend on the execution's context: the
	// context is cancelled precisely when the execution is ending, and that is the
	// state that has to be written. Only the final update used to be detached, so a
	// start that raced a cancellation could leave the record pending for good.
	if err := e.store.UpdateWorkflow(context.WithoutCancel(ctx), *rec); err != nil {
		e.storeFailed("update-workflow", rec.ExecutionID, err)
	}
}

func (e *Engine) saveStep(ctx context.Context, rec StepRecord) {
	if err := e.store.SaveStep(context.WithoutCancel(ctx), rec); err != nil {
		e.storeFailed("save-step", rec.ExecutionID, err)
	}
}

// storeFailed counts a Store error the engine could not act on and reports it to
// Config.OnStoreError. These calls used to discard the error, so an engine whose
// durable store was down carried on, recorded nothing, and said so nowhere.
func (e *Engine) storeFailed(op, executionID string, err error) {
	if err == nil {
		return
	}
	e.storeErrors.Add(1)
	if e.cfg.OnStoreError == nil {
		return
	}
	defer func() { _ = recover() }() // a broken hook must not break the execution
	e.cfg.OnStoreError(op, executionID, err)
}

func (e *Engine) stepError(def *Definition, execID string, step *Step, attempt int, err error) error {
	if err == nil {
		return nil
	}
	return &StepError{
		Workflow: def.name, ExecutionID: execID,
		Step: step.name, Attempt: attempt, Err: err,
	}
}

// publishSignal records the execution as one observability signal, with
// its steps as spans — the same shape the event bus publishes, so the
// dashboard renders workflows with no new code.
func (e *Engine) publishSignal(def *Definition, res Result, spans []observability.Span, o runOptions) {
	if e.col == nil {
		return
	}
	attrs := map[string]string{
		"state":        res.State.String(),
		"version":      fmt.Sprintf("%d", def.version),
		"execution_id": res.ExecutionID,
		"steps_total":  fmt.Sprintf("%d", def.Len()),
		"attempts":     fmt.Sprintf("%d", totalAttempts(res)),
	}
	if o.trigger != "" {
		attrs["trigger"] = o.trigger
	}
	if n := compensatedCount(res); n > 0 {
		attrs["compensated"] = fmt.Sprintf("%d", n)
	}
	if s := failedStep(res); s != "" {
		attrs["failed_step"] = s
	}
	sig := observability.Signal{
		SourceID:      e.seq.Add(1),
		Source:        observability.SourceWorkflow,
		Kind:          observability.KindWorkflow,
		Name:          def.name,
		Time:          time.Now().Add(-res.Duration),
		Duration:      res.Duration,
		DurationMS:    msOf(res.Duration),
		Failed:        res.Err != nil,
		Cancelled:     res.State == StateCancelled,
		CorrelationID: o.correlationID,
		Children:      def.Len(),
		Executed:      len(spans),
		Attrs:         observability.MaskAttrs(attrs),
		Spans:         spans,
	}
	if res.Err != nil {
		sig.Err = res.Err.Error()
	}
	e.col.Publish(sig)
}

// translateCtxErr converts a context error into the package's own
// vocabulary, so callers match on ErrWorkflowTimeout rather than having
// to know that a deadline was involved.
func translateCtxErr(err error, timeout time.Duration) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		if timeout > 0 {
			return fmt.Errorf("%w after %s", ErrWorkflowTimeout, timeout)
		}
		return ErrWorkflowTimeout
	default:
		return fmt.Errorf("%w: %v", ErrWorkflowCancelled, err)
	}
}

// stateFor maps a failure to the state it puts a step in.
func stateFor(err error) State {
	switch {
	case err == nil:
		return StateCompleted
	case errors.Is(err, ErrWorkflowTimeout), errors.Is(err, ErrStepTimeout):
		return StateTimedOut
	case errors.Is(err, ErrWorkflowCancelled), errors.Is(err, context.Canceled):
		return StateCancelled
	default:
		return StateFailed
	}
}

// levelLabel names a DAG level for display. Steps sharing a label ran
// in the same parallel batch.
func levelLabel(level int) string { return "L" + fmt.Sprintf("%d", level) }

// totalAttempts sums every attempt across steps, so a retry is visible
// in the execution summary without opening each step.
func totalAttempts(res Result) int {
	var n int
	for _, s := range res.Steps {
		n += s.Attempts
	}
	return n
}

func compensatedCount(res Result) int {
	var n int
	for _, s := range res.Steps {
		if s.Compensated {
			n++
		}
	}
	return n
}

func failedStep(res Result) string {
	for _, s := range res.Steps {
		if s.Err != nil {
			return s.Name
		}
	}
	return ""
}

func recErr(s string) error {
	if s == "" {
		return nil
	}
	return errors.New(s)
}

// msOf renders a step or execution duration as fractional milliseconds for the
// DurationMS fields the dashboard reads.
//
// Delegates to [diag.Milliseconds] so this package and events/diag.go round the
// same way. They did not before: this one divided by float64(time.Millisecond),
// keeping nanosecond noise in a field rendered next to values that had been
// truncated to microseconds.
func msOf(d time.Duration) float64 { return diag.Milliseconds(d) }
