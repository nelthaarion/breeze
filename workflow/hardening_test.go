package workflow

// hardening_test.go — regression tests for the audit of the workflow engine. Each
// test names the defect it pins and fails against the code it replaced.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/breeze/v2/events"
)

func hardEngine(cfg Config) *Engine {
	if cfg.Bus == nil {
		cfg.Bus = events.New()
	}
	if cfg.Store == nil {
		cfg.Store = NewMemoryStore(0)
	}
	cfg.DisableObservability = true
	return NewEngine(cfg)
}

// within fails the test if fn does not return in d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %s", what, d)
	}
}

// ─── Context ──────────────────────────────────────────────────────────────

// TestParallelStepsSeeTheirOwnNameAndAttempt: step and attempt were pointers shared by
// every copy of the execution's Context, and each step overwrote them as it started,
// so a step running beside another could be told it was that one, on that one's attempt.
func TestParallelStepsSeeTheirOwnNameAndAttempt(t *testing.T) {
	engine := hardEngine(Config{MaxWorkers: 8})

	// Names: all three steps have started (and so announced themselves) before any
	// of them looks at what it was told.
	var started sync.WaitGroup
	started.Add(3)
	var mu sync.Mutex
	var wrong []string
	named := func(name string) StepFunc {
		return func(c *Context) error {
			started.Done()
			started.Wait()
			if got := c.Step(); got != name {
				mu.Lock()
				wrong = append(wrong, fmt.Sprintf("step %q was told it is %q", name, got))
				mu.Unlock()
			}
			return nil
		}
	}
	names := New("names").
		Step("root", noopStep).
		Step("a", named("a"), WithDependsOn("root")).
		Step("b", named("b"), WithDependsOn("root")).
		Step("c", named("c"), WithDependsOn("root"))
	if err := engine.Register(names); err != nil {
		t.Fatal(err)
	}
	if res, err := engine.Run(context.Background(), "names", nil); err != nil || res.State != StateCompleted {
		t.Fatalf("Run: %v (state %s)", err, res.State)
	}
	if len(wrong) > 0 {
		t.Fatalf("parallel steps read each other's identity: %v", wrong)
	}

	// Attempts: "a" is on its second attempt while "b" is still on its first.
	bStarted := make(chan struct{})
	aOnSecond := make(chan struct{})
	bDone := make(chan struct{})
	var aSaw, bSaw int
	a := func(c *Context) error {
		if c.Attempt() == 1 {
			return errors.New("try again")
		}
		aSaw = c.Attempt()
		<-bStarted
		close(aOnSecond)
		<-bDone
		return nil
	}
	b := func(c *Context) error {
		close(bStarted)
		<-aOnSecond
		bSaw = c.Attempt()
		close(bDone)
		return nil
	}
	attempts := New("attempts").
		Step("root", noopStep).
		Step("a", a, WithDependsOn("root"),
			WithRetry(RetryPolicy{MaxAttempts: 3, Backoff: BackoffFixed, InitialDelay: time.Millisecond})).
		Step("b", b, WithDependsOn("root"))
	if err := engine.Register(attempts); err != nil {
		t.Fatal(err)
	}
	within(t, 5*time.Second, "the attempts workflow", func() {
		if res, err := engine.Run(context.Background(), "attempts", nil); err != nil || res.State != StateCompleted {
			t.Errorf("Run: %v (state %s)", err, res.State)
		}
	})
	if aSaw != 2 || bSaw != 1 {
		t.Fatalf("Attempt(): a saw %d (want 2), b saw %d (want 1)", aSaw, bSaw)
	}
}

// ─── panics ───────────────────────────────────────────────────────────────

// TestConditionPanicFailsTheStepInsteadOfEndingTheProcess: a step's condition ran
// outside the recovery the step itself had, on a goroutine of its own, so a panic in it
// — a type assertion on a payload a resumed execution does not have — ended the whole
// process. If this test regresses the test binary dies rather than reports.
func TestConditionPanicFailsTheStepInsteadOfEndingTheProcess(t *testing.T) {
	var reported atomic.Int32
	engine := hardEngine(Config{OnPanic: func(wf, step string, v any, stack []byte) {
		if wf == "cond" && step == "guarded" && len(stack) > 0 {
			reported.Add(1)
		}
	}})
	var ran atomic.Int32
	def := New("cond").
		Step("guarded", func(*Context) error { ran.Add(1); return nil },
			WithCondition(func(*Context) bool { panic("no payload") }))
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}

	res, err := engine.Run(context.Background(), "cond", nil)
	if !errors.Is(err, ErrStepPanicked) {
		t.Fatalf("err = %v, want ErrStepPanicked", err)
	}
	if res.State != StateFailed {
		t.Fatalf("state = %s, want failed", res.State)
	}
	if ran.Load() != 0 {
		t.Fatal("the step ran although its condition panicked")
	}
	if reported.Load() != 1 {
		t.Fatalf("OnPanic called %d times with a stack, want 1", reported.Load())
	}
	// A condition that panics will panic again: no retries.
	if len(res.Steps) != 1 || res.Steps[0].Attempts != 0 {
		t.Fatalf("steps = %+v, want one step, never attempted", res.Steps)
	}
}

// TestPanickingOnPanicHookIsContained: OnPanic runs inside the deferred recovery that is
// already containing a panic, so one that panics itself ended the process.
func TestPanickingOnPanicHookIsContained(t *testing.T) {
	engine := hardEngine(Config{OnPanic: func(string, string, any, []byte) { panic("the hook is broken too") }})
	def := New("hook").Step("boom", func(*Context) error { panic("step") })
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Run(context.Background(), "hook", nil); !errors.Is(err, ErrStepPanicked) {
		t.Fatalf("err = %v, want ErrStepPanicked", err)
	}
}

// ─── Resume ───────────────────────────────────────────────────────────────

// slowCreateStore delays CreateWorkflow so the window between a start's key lookup and its insert
// is wide on any machine, not just on a busy one.
type slowCreateStore struct {
	*MemoryStore
	delay time.Duration
}

func (s slowCreateStore) CreateWorkflow(ctx context.Context, rec WorkflowRecord) error {
	time.Sleep(s.delay)
	return s.MemoryStore.CreateWorkflow(ctx, rec)
}

// listFailStore is a MemoryStore whose step history cannot be read.
type listFailStore struct{ *MemoryStore }

func (listFailStore) ListSteps(context.Context, string) ([]StepRecord, error) {
	return nil, errors.New("database is down")
}

func seedPending(t *testing.T, store Store, id, wf string, version int, key string) {
	t.Helper()
	now := time.Now()
	if err := store.CreateWorkflow(context.Background(), WorkflowRecord{
		ExecutionID: id, Workflow: wf, State: StateRunning, Version: version,
		IdempotencyKey: key, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestResumeKeepsIdempotencyKeyAndVersion: resuming rewrote the record from scratch, with
// no idempotency key — so a duplicate of the original request, arriving after a restart,
// was no longer recognised and ran the workflow again — and stamped it with the current
// definition's version, erasing the one fact Version is recorded to preserve.
func TestResumeKeepsIdempotencyKeyAndVersion(t *testing.T) {
	store := NewMemoryStore(0)
	engine := hardEngine(Config{Store: store})

	var ran atomic.Int32
	def := New("wf").Version(2).Step("s", func(*Context) error { ran.Add(1); return nil })
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	seedPending(t, store, "exec-1", "wf", 1, "order-77")

	n, err := engine.Resume(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v; want 1, nil", n, err)
	}
	if err := engine.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	rec, err := store.GetWorkflow(context.Background(), "exec-1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != StateCompleted {
		t.Fatalf("state = %s, want completed", rec.State)
	}
	if rec.IdempotencyKey != "order-77" {
		t.Errorf("IdempotencyKey = %q after resume, want order-77", rec.IdempotencyKey)
	}
	if rec.Version != 1 {
		t.Errorf("Version = %d after resume, want 1: the version the execution started under", rec.Version)
	}
	if found, ok := mustFind(t, store, "wf", "order-77"); !ok || found.ExecutionID != "exec-1" {
		t.Errorf("the key no longer finds the execution: %+v, %v", found, ok)
	}
}

func mustFind(t *testing.T, s Store, wf, key string) (WorkflowRecord, bool) {
	t.Helper()
	rec, ok, err := s.FindByIdempotencyKey(context.Background(), wf, key)
	if err != nil {
		t.Fatal(err)
	}
	return rec, ok
}

// TestResumeDoesNotStartAnExecutionThatIsAlreadyRunning: the store lists everything that
// has not finished, running executions included, so Resume started a second copy of one
// in progress — every remaining step twice, in parallel.
func TestResumeDoesNotStartAnExecutionThatIsAlreadyRunning(t *testing.T) {
	engine := hardEngine(Config{})

	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var runs atomic.Int32
	def := New("slow").Step("s", func(*Context) error {
		runs.Add(1)
		entered <- struct{}{}
		<-release
		return nil
	})
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_, _ = engine.Run(context.Background(), "slow", nil)
	}()
	<-entered

	n, err := engine.Resume(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("Resume started %d execution(s) while the only one was already running", n)
	}
	// Give a wrongly started duplicate time to reach the step.
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-runDone
	if got := runs.Load(); got != 1 {
		t.Fatalf("the step ran %d times, want 1", got)
	}
}

// TestResumeLeavesAFinishedExecutionFinished: Resume works from a snapshot, and the
// execution can end in the moment between the snapshot and the resumed run starting.
// Rewriting its record as pending reopened it.
func TestResumeLeavesAFinishedExecutionFinished(t *testing.T) {
	store := NewMemoryStore(0)
	engine := hardEngine(Config{Store: store})
	var ran atomic.Int32
	def := New("wf").Step("s", func(*Context) error { ran.Add(1); return errors.New("failed before") })
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	seedPending(t, store, "e1", "wf", 0, "")
	snapshot, _ := store.GetWorkflow(context.Background(), "e1")

	// The execution finishes after the snapshot was taken.
	done := snapshot
	done.State = StateFailed
	done.Err = "failed before"
	if err := store.UpdateWorkflow(context.Background(), done); err != nil {
		t.Fatal(err)
	}

	res, err := engine.execute(context.Background(), engine.defs["wf"], nil, runOptions{
		executionID: "e1", resume: &snapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateFailed {
		t.Fatalf("state = %s, want failed", res.State)
	}
	if ran.Load() != 0 {
		t.Fatal("a finished execution was run again")
	}
	rec, _ := store.GetWorkflow(context.Background(), "e1")
	if rec.State != StateFailed {
		t.Fatalf("stored state = %s, want failed", rec.State)
	}
}

// TestResumeDoesNotGuessWhenTheStepHistoryCannotBeRead: with ListSteps failing, "no steps
// completed" re-ran every step — their side effects a second time, the one thing a resume
// promises not to do.
func TestResumeDoesNotGuessWhenTheStepHistoryCannotBeRead(t *testing.T) {
	store := listFailStore{NewMemoryStore(0)}
	var hooked atomic.Int32
	engine := hardEngine(Config{Store: store, OnStoreError: func(op, id string, err error) {
		if op == "list-steps" && id == "e1" {
			hooked.Add(1)
		}
	}})
	var ran atomic.Int32
	def := New("wf").Step("charge", func(*Context) error { ran.Add(1); return nil })
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	seedPending(t, store, "e1", "wf", 0, "")

	if n, err := engine.Resume(context.Background()); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	_ = engine.Shutdown(context.Background())

	if ran.Load() != 0 {
		t.Fatal("steps ran although the history of which had completed could not be read")
	}
	if hooked.Load() != 1 {
		t.Fatalf("OnStoreError saw the failure %d times, want 1", hooked.Load())
	}
	rec, _ := store.GetWorkflow(context.Background(), "e1")
	if rec.State.Terminal() {
		t.Fatalf("state = %s: the execution must stay resumable", rec.State)
	}
}

// ─── state machine ────────────────────────────────────────────────────────

// TestTimedOutExecutionWhoseRollbackFailsIsRecordedAsTimedOut: Compensating could move to
// Failed and Cancelled but not TimedOut, so the final update was refused and the record
// stayed in StateCompensating — not terminal, so Resume ran the whole workflow again.
func TestTimedOutExecutionWhoseRollbackFailsIsRecordedAsTimedOut(t *testing.T) {
	store := NewMemoryStore(0)
	engine := hardEngine(Config{Store: store})

	def := New("rollback").
		Step("reserve", noopStep,
			WithCompensation(func(*Context) error { return errors.New("cannot undo") })).
		Step("wait", func(c *Context) error { <-c.Ctx.Done(); return c.Ctx.Err() }, WithDependsOn("reserve")).
		Timeout(40 * time.Millisecond)
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}

	res, err := engine.Run(context.Background(), "rollback", nil)
	if err == nil || !errors.Is(err, ErrWorkflowTimeout) {
		t.Fatalf("err = %v, want a workflow timeout", err)
	}
	if res.State != StateTimedOut {
		t.Fatalf("result state = %s, want timed_out", res.State)
	}
	rec, err := store.GetWorkflow(context.Background(), res.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != StateTimedOut {
		t.Fatalf("stored state = %s, want timed_out (it was left in compensating)", rec.State)
	}
	pending, _ := store.PendingWorkflows(context.Background())
	if len(pending) != 0 {
		t.Fatalf("%d execution(s) still pending: Resume would run them again", len(pending))
	}
}

// ─── worker slots ─────────────────────────────────────────────────────────

// TestCancelledContextDoesNotWaitForAWorkerSlot: acquiring a worker slot was a bare channel
// send, so with every slot held an execution whose context had ended waited for one anyway
// — Run(ctx) did not return when ctx did, and a workflow timeout bounded nothing queued.
func TestCancelledContextDoesNotWaitForAWorkerSlot(t *testing.T) {
	engine := hardEngine(Config{MaxWorkers: 1})

	hold := make(chan struct{})
	holding := make(chan struct{})
	blocker := New("blocker").Step("s", func(*Context) error { close(holding); <-hold; return nil })
	queued := New("queued").Step("s", noopStep)
	for _, d := range []*Definition{blocker, queued} {
		if err := engine.Register(d); err != nil {
			t.Fatal(err)
		}
	}

	blockerDone := make(chan struct{})
	go func() { defer close(blockerDone); _, _ = engine.Run(context.Background(), "blocker", nil) }()
	<-holding

	var res Result
	var err error
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	within(t, 3*time.Second, "Run with an expired context while every worker slot is busy", func() {
		res, err = engine.Run(ctx, "queued", nil)
	})
	close(hold)
	<-blockerDone

	if err == nil {
		t.Fatal("Run succeeded although its context expired before a slot came free")
	}
	if res.State == StateCompleted {
		t.Fatalf("state = %s", res.State)
	}
}

// ─── idempotency ──────────────────────────────────────────────────────────

// TestConcurrentIdempotentStartsRunOnceAndNameTheExecution: the second of two simultaneous
// starts with one key got a Result with no ExecutionID — nothing to look up — and the gate
// that kept it out was taken after the store lookup rather than before it.
func TestConcurrentIdempotentStartsRunOnceAndNameTheExecution(t *testing.T) {
	// Creating the record takes a while, so the starts that lose find the key in flight with
	// nothing in the store yet — the case that returned a Result with no id.
	engine := hardEngine(Config{Store: slowCreateStore{NewMemoryStore(0), 40 * time.Millisecond}})
	var runs atomic.Int32
	def := New("wf").Step("s", func(*Context) error {
		runs.Add(1)
		time.Sleep(30 * time.Millisecond)
		return nil
	})
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}

	const n = 12
	results := make([]Result, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = engine.Run(context.Background(), "wf", nil, WithIdempotencyKey("same"))
		}()
	}
	close(start)
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("the workflow ran %d times for one idempotency key, want 1", got)
	}
	first := ""
	for i, res := range results {
		if errs[i] != nil {
			t.Fatalf("start %d: %v", i, errs[i])
		}
		if res.ExecutionID == "" {
			t.Fatalf("start %d returned no ExecutionID (state %s)", i, res.State)
		}
		if first == "" {
			first = res.ExecutionID
		}
		if res.ExecutionID != first {
			t.Fatalf("start %d returned execution %q, others returned %q", i, res.ExecutionID, first)
		}
	}
}

// TestTwoEnginesSharingAStoreRunAKeyOnce: the in-process gate cannot see another process.
// Only the store can, and CreateWorkflow now refuses a second execution for a held key;
// the engine that loses returns the winner.
func TestTwoEnginesSharingAStoreRunAKeyOnce(t *testing.T) {
	// Both engines look the key up, both find nothing, and only then does either insert: the
	// slow create makes that interleaving the rule instead of the exception.
	store := slowCreateStore{NewMemoryStore(0), 15 * time.Millisecond}
	var runs [40]atomic.Int32

	mk := func() *Engine {
		e := hardEngine(Config{Store: store})
		def := New("wf").Step("s", func(c *Context) error {
			slot, _ := c.MetaString("slot")
			var i int
			_, _ = fmt.Sscanf(slot, "%d", &i)
			runs[i].Add(1)
			return nil
		})
		if err := e.Register(def); err != nil {
			t.Fatal(err)
		}
		return e
	}
	a, b := mk(), mk()

	for i := range runs {
		key := fmt.Sprintf("k-%d", i)
		meta := map[string]any{"slot": fmt.Sprint(i)}
		var wg sync.WaitGroup
		ids := make([]string, 2)
		for j, e := range []*Engine{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := e.Run(context.Background(), "wf", nil, WithIdempotencyKey(key), WithMetadata(meta))
				if err != nil {
					t.Errorf("Run: %v", err)
				}
				ids[j] = res.ExecutionID
			}()
		}
		wg.Wait()
		if got := runs[i].Load(); got != 1 {
			t.Fatalf("key %s ran %d times across two engines, want 1", key, got)
		}
		if ids[0] != ids[1] {
			t.Fatalf("key %s: the engines report different executions %q and %q", key, ids[0], ids[1])
		}
	}
}

// ─── MemoryStore ──────────────────────────────────────────────────────────

func finishedRecord(id, key string, at time.Time) WorkflowRecord {
	return WorkflowRecord{
		ExecutionID: id, Workflow: "wf", State: StateCompleted, IdempotencyKey: key,
		StartedAt: at, UpdatedAt: at, FinishedAt: at,
	}
}

func TestMemoryStoreRefusesASecondExecutionForAHeldKey(t *testing.T) {
	s := NewMemoryStore(0)
	ctx := context.Background()
	now := time.Now()
	if err := s.CreateWorkflow(ctx, finishedRecord("a", "k", now)); err != nil {
		t.Fatal(err)
	}
	err := s.CreateWorkflow(ctx, finishedRecord("b", "k", now))
	if !errors.Is(err, ErrWorkflowAlreadyExist) {
		t.Fatalf("second create for a held key = %v, want ErrWorkflowAlreadyExist", err)
	}
	if rec, ok := mustFind(t, s, "wf", "k"); !ok || rec.ExecutionID != "a" {
		t.Fatalf("the key now resolves to %+v, want execution a", rec)
	}
	// The same key on another workflow is a different key.
	other := finishedRecord("c", "k", now)
	other.Workflow = "other"
	if err := s.CreateWorkflow(ctx, other); err != nil {
		t.Fatalf("same key, other workflow: %v", err)
	}
	// Once the holder is gone the key is free.
	if err := s.DeleteWorkflow(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateWorkflow(ctx, finishedRecord("b", "k", now)); err != nil {
		t.Fatalf("create after the holder was deleted: %v", err)
	}
}

// TestMemoryStoreBoundsFinishedExecutions: the default store kept every execution it was
// ever given — steps, payload bytes and idempotency key included — for the life of the
// process, so a service that triggers a workflow per request grew until it was killed.
func TestMemoryStoreBoundsFinishedExecutions(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore(3)
	base := time.Now()

	// One that is still running goes in first; it must survive everything below.
	seedPending(t, s, "running", "wf", 0, "run-key")

	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("e%d", i)
		at := base.Add(time.Duration(i) * time.Second)
		if err := s.CreateWorkflow(ctx, finishedRecord(id, "key-"+id, at)); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveStep(ctx, StepRecord{ExecutionID: id, Step: "s", State: StateCompleted, StartedAt: at}); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("e%d", i)
		if _, err := s.GetWorkflow(ctx, id); !errors.Is(err, ErrWorkflowNotFound) {
			t.Errorf("%s: GetWorkflow = %v, want it evicted", id, err)
		}
		if steps, _ := s.ListSteps(ctx, id); len(steps) != 0 {
			t.Errorf("%s: %d steps left behind by an evicted execution", id, len(steps))
		}
		if _, ok := mustFind(t, s, "wf", "key-"+id); ok {
			t.Errorf("%s: its idempotency key outlived it", id)
		}
	}
	for i := 7; i < 10; i++ {
		id := fmt.Sprintf("e%d", i)
		if _, err := s.GetWorkflow(ctx, id); err != nil {
			t.Errorf("%s: %v, want it kept", id, err)
		}
		if _, ok := mustFind(t, s, "wf", "key-"+id); !ok {
			t.Errorf("%s: its idempotency key was dropped", id)
		}
	}
	if _, err := s.GetWorkflow(ctx, "running"); err != nil {
		t.Fatalf("an unfinished execution was evicted: %v", err)
	}
	if pending, _ := s.PendingWorkflows(ctx); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}

	// An execution that finishes later counts too.
	rec, _ := s.GetWorkflow(ctx, "running")
	rec.State, rec.FinishedAt = StateCompleted, base.Add(time.Hour)
	if err := s.UpdateWorkflow(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorkflow(ctx, "e7"); !errors.Is(err, ErrWorkflowNotFound) {
		t.Fatalf("e7 should have been evicted to make room, got %v", err)
	}

	// Zero, and anything below it, is unbounded: the bound is an argument, not a default.
	for _, limit := range []int{0, -1} {
		u := NewMemoryStore(limit)
		for i := 0; i < 50; i++ {
			if err := u.CreateWorkflow(ctx, finishedRecord(fmt.Sprint("u", i), "", base)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := u.GetWorkflow(ctx, "u0"); err != nil {
			t.Fatalf("NewMemoryStore(%d) dropped an execution: %v", limit, err)
		}
	}
}

// TestMemoryStoreQueueDoesNotGrowWhenExecutionsAreDeletedByHand: deleting a finished
// execution leaves its id in the eviction queue; a store pruned from outside and never
// reaching its bound would otherwise grow that queue for ever.
func TestMemoryStoreQueueDoesNotGrowWhenExecutionsAreDeletedByHand(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore(1000)
	now := time.Now()
	for i := 0; i < 5000; i++ {
		id := fmt.Sprint("x", i)
		if err := s.CreateWorkflow(ctx, finishedRecord(id, "", now)); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteWorkflow(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if n := len(s.finished); n > 200 {
		t.Fatalf("the eviction queue holds %d stale ids", n)
	}
}

func TestMemoryStoreListingsAreOrdered(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore(0)
	base := time.Now()

	// Written out of order, many times over, because Go's map order is random per run.
	for _, i := range []int{4, 1, 3, 0, 2, 7, 5, 6} {
		at := base.Add(time.Duration(i) * time.Second)
		id := fmt.Sprint("e", i)
		seedAt(t, s, id, at)
		if err := s.SaveStep(ctx, StepRecord{ExecutionID: "e0", Step: fmt.Sprint("step", i), State: StateCompleted, StartedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 20; round++ {
		steps, _ := s.ListSteps(ctx, "e0")
		for i, st := range steps {
			if want := fmt.Sprint("step", i); st.Step != want {
				t.Fatalf("round %d: step %d is %s, want %s", round, i, st.Step, want)
			}
		}
		pending, _ := s.PendingWorkflows(ctx)
		for i, p := range pending {
			if want := fmt.Sprint("e", i); p.ExecutionID != want {
				t.Fatalf("round %d: pending %d is %s, want %s (oldest first)", round, i, p.ExecutionID, want)
			}
		}
	}
}

func seedAt(t *testing.T, s Store, id string, at time.Time) {
	t.Helper()
	if err := s.CreateWorkflow(context.Background(), WorkflowRecord{
		ExecutionID: id, Workflow: "wf", State: StateRunning, StartedAt: at, UpdatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
}

// ─── Definition ───────────────────────────────────────────────────────────

// TestStepsViewMasksAndCopiesMeta: WithMeta promises masking, and Steps() handed out the
// step's own map with the secret in it.
func TestStepsViewMasksAndCopiesMeta(t *testing.T) {
	def := New("meta").Step("s", noopStep,
		WithMeta("api_token", "tok-live-123"),
		WithMeta("region", "eu-west"))

	view := def.Steps()[0].Meta
	if view["api_token"] == "tok-live-123" {
		t.Fatal("a sensitive metadata value was returned in the clear")
	}
	if view["region"] != "eu-west" {
		t.Fatalf("an ordinary value was changed: %q", view["region"])
	}
	view["region"] = "tampered"
	if def.Steps()[0].Meta["region"] != "eu-west" {
		t.Fatal("the returned map is the step's own: a caller could rewrite it")
	}
}

// TestNegativeWorkflowTimeoutIsRejected: it was accepted, and context.WithTimeout treats a
// negative duration as already expired, so every execution timed out before its first step.
func TestNegativeWorkflowTimeoutIsRejected(t *testing.T) {
	def := New("t").Step("s", noopStep)
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	def.Timeout(-time.Second)
	if err := def.Validate(); !errors.Is(err, ErrInvalidWorkflow) {
		t.Fatalf("Validate with a negative timeout = %v, want ErrInvalidWorkflow", err)
	}
	def.Timeout(time.Second)
	if err := def.Validate(); err != nil {
		t.Fatalf("Validate after fixing the timeout = %v (a stale verdict was cached)", err)
	}
}

// ─── triggers ─────────────────────────────────────────────────────────────

type hardPing struct{}

// TestTriggersAreBoundedAndTheDropsAreCounted: every trigger started an execution on a
// goroutine of its own with nothing limiting how many, so events arriving faster than the
// workflows finished grew the process until it died.
func TestTriggersAreBoundedAndTheDropsAreCounted(t *testing.T) {
	bus := events.New()
	// MaxWorkers well above the trigger bound: on a one-CPU machine the default is 1, and the second
	// execution's step would wait for the first one's worker slot instead of starting.
	engine := hardEngine(Config{Bus: bus, MaxWorkers: 8})

	block := make(chan struct{})
	var started atomic.Int32
	def := New("hook").Step("s", func(*Context) error { started.Add(1); <-block; return nil })
	OnType[hardPing](def, 2)
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		_ = events.EmitBus(bus, hardPing{})
	}
	if got := engine.triggerDropped.Load(); got != 3 {
		t.Fatalf("dropped = %d, want 3 (5 events, 2 slots)", got)
	}
	waitFor(t, func() bool { return started.Load() == 2 })

	rep := engine.probe()
	if rep.Status != diag.StatusDegraded {
		t.Fatalf("probe status = %s, want degraded while triggers are being dropped", rep.Status)
	}
	if got := rep.Detail["triggers_dropped"]; got != uint64(3) {
		t.Fatalf("probe triggers_dropped = %v, want 3", got)
	}

	close(block)
	if err := engine.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := started.Load(); got != 2 {
		t.Fatalf("%d executions started, want 2", got)
	}

	// The slots come back when executions finish: a bound, not a quota.
	e2 := hardEngine(Config{Bus: events.New()})
	var ran atomic.Int32
	d2 := New("hook2").Step("s", func(*Context) error { ran.Add(1); return nil })
	OnType[hardPing](d2, 1)
	if err := e2.Register(d2); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		_ = events.EmitBus(e2.bus, hardPing{})
		// The step having run is not the slot having come back: the slot is released when
		// the execution returns, a moment after its last step.
		waitFor(t, func() bool { return int(ran.Load()) == i+1 && len(e2.triggerSlots["hook2"]) == 0 })
	}
	if e2.triggerDropped.Load() != 0 {
		t.Fatalf("dropped %d triggers although each finished before the next arrived", e2.triggerDropped.Load())
	}
	_ = e2.Shutdown(context.Background())
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestShutdownRacingTriggersDoesNotPanic: a trigger that fired as Shutdown began could
// Add to the engine's WaitGroup from zero while Shutdown was in Wait — "WaitGroup misuse",
// a panic, or an execution Shutdown never waited for.
func TestShutdownRacingTriggersDoesNotPanic(t *testing.T) {
	for round := 0; round < 25; round++ {
		bus := events.New()
		// A small bound: the point is the race, not how many executions pile up while it runs.
		engine := hardEngine(Config{Bus: bus, MaxWorkers: 4})
		def := New("race").Step("s", noopStep)
		OnType[hardPing](def, 16)
		if err := engine.Register(def); err != nil {
			t.Fatal(err)
		}

		var emitters sync.WaitGroup
		for i := 0; i < 4; i++ {
			emitters.Add(1)
			go func() {
				defer emitters.Done()
				for n := 0; n < 300; n++ {
					_ = events.EmitBus(bus, hardPing{})
					if n%16 == 0 {
						runtime.Gosched()
					}
				}
			}()
		}
		runtime.Gosched()
		if err := engine.Shutdown(context.Background()); err != nil {
			t.Fatalf("round %d: Shutdown: %v", round, err)
		}
		emitters.Wait()
		bus.Close()
	}
}

// TestRegisterRacingShutdownDoesNotLeakTheTrigger: a definition registered while the engine
// shut down could subscribe after Shutdown had collected the subscriptions to cancel.
func TestRegisterRacingShutdownDoesNotLeakTheTrigger(t *testing.T) {
	for round := 0; round < 50; round++ {
		bus := events.New()
		engine := hardEngine(Config{Bus: bus})
		def := New("late").Step("s", noopStep)
		OnType[hardPing](def, 0)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = engine.Register(def) }()
		go func() { defer wg.Done(); _ = engine.Shutdown(context.Background()) }()
		wg.Wait()

		if n := events.Count[hardPing](bus); n != 0 {
			t.Fatalf("round %d: %d listener(s) left on the bus by an engine that is shut down", round, n)
		}
		bus.Close()
	}
}

// ─── store errors ─────────────────────────────────────────────────────────

// TestStoreErrorsAreCountedAndReported: the engine discarded what UpdateWorkflow and
// SaveStep returned, so a durable engine whose store was down recorded nothing and said
// so nowhere.
func TestStoreErrorsAreCountedAndReported(t *testing.T) {
	store := newFaultyStore("SaveStep", errors.New("disk full"))
	var mu sync.Mutex
	ops := map[string]int{}
	engine := hardEngine(Config{Store: store, OnStoreError: func(op, id string, err error) {
		mu.Lock()
		ops[op]++
		mu.Unlock()
		if id == "" || err == nil {
			t.Errorf("OnStoreError(%q, %q, %v)", op, id, err)
		}
	}})
	def := New("wf").Step("s", noopStep)
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}

	res, err := engine.Run(context.Background(), "wf", nil)
	if err != nil || res.State != StateCompleted {
		t.Fatalf("the execution must carry on past a failing store: %v (%s)", err, res.State)
	}

	mu.Lock()
	defer mu.Unlock()
	if ops["save-step"] == 0 {
		t.Fatalf("OnStoreError never saw the failing SaveStep; saw %v", ops)
	}
	if engine.storeErrors.Load() == 0 {
		t.Fatal("store failures were not counted")
	}
	rep := engine.probe()
	if rep.Status != diag.StatusDegraded {
		t.Fatalf("probe status = %s, want degraded", rep.Status)
	}
}

// TestPanickingStoreErrorHookIsContained: a hook that panics must not break the execution
// it is reporting on.
func TestPanickingStoreErrorHookIsContained(t *testing.T) {
	store := newFaultyStore("UpdateWorkflow", errors.New("nope"))
	engine := hardEngine(Config{Store: store, OnStoreError: func(string, string, error) { panic("hook") }})
	def := New("wf").Step("s", noopStep)
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Run(context.Background(), "wf", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// ─── events ───────────────────────────────────────────────────────────────

// TestTimedOutEventCarriesTheDeadlineThatFired: the event always carried the workflow's
// timeout — zero when it was a step's own deadline that fired — and named whichever step
// was running even when the whole execution had run out of time, which its documentation
// says leaves Step empty.
func TestTimedOutEventCarriesTheDeadlineThatFired(t *testing.T) {
	bus := events.New()
	engine := hardEngine(Config{Bus: bus})

	var mu sync.Mutex
	var got []events.WorkflowTimedOut
	events.OnTypeBus(bus, func(_ *events.Context, e events.WorkflowTimedOut) error {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return nil
	})

	wait := func(c *Context) error { <-c.Ctx.Done(); return c.Ctx.Err() }
	stepDef := New("step-deadline").Step("slow", wait, WithTimeout(30*time.Millisecond))
	wfDef := New("workflow-deadline").Step("slow", wait).Timeout(30 * time.Millisecond)
	for _, d := range []*Definition{stepDef, wfDef} {
		if err := engine.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"step-deadline", "workflow-deadline"} {
		if res, _ := engine.Run(context.Background(), name, nil); res.State != StateTimedOut {
			t.Fatalf("%s: state = %s, want timed_out", name, res.State)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("%d WorkflowTimedOut events, want 2", len(got))
	}
	for _, e := range got {
		switch e.Workflow {
		case "step-deadline":
			if e.Step != "slow" || e.Timeout != 30*time.Millisecond {
				t.Errorf("step deadline: Step=%q Timeout=%v, want slow / 30ms", e.Step, e.Timeout)
			}
		case "workflow-deadline":
			if e.Step != "" || e.Timeout != 30*time.Millisecond {
				t.Errorf("workflow deadline: Step=%q Timeout=%v, want empty / 30ms", e.Step, e.Timeout)
			}
		}
	}
}

var idShape = regexp.MustCompile(`^wf-\d+-\d+-[0-9a-f]{8}$`)

// TestExecutionIDsAreUniqueAcrossEngines: the clock and a per-process counter make an id
// unique within one process, but the Store interface exists so several can share one
// database.
func TestExecutionIDsAreUniqueAcrossEngines(t *testing.T) {
	a, b := hardEngine(Config{}), hardEngine(Config{})
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		for _, e := range []*Engine{a, b} {
			id := e.nextID("wf")
			if !idShape.MatchString(id) {
				t.Fatalf("id %q does not have the expected shape", id)
			}
			if seen[id] {
				t.Fatalf("duplicate execution id %q", id)
			}
			seen[id] = true
		}
	}
}
