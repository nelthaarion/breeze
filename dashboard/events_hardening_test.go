package dashboard

// events_hardening_test.go — regression tests for the second audit of the dashboard's
// events and workflow integration. Each one fails against the code it replaced.

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
	"github.com/nelthaarion/breeze/v2/workflow"
)

type attachProbe struct{ N int }

func newBareCollector(t *testing.T) *Collector {
	t.Helper()
	cfg := DefaultConfig()
	cfg.DisableAuth = true
	return Install(nil, breeze.NewRouter(), cfg)
}

// TestCompensatedExecutionIsFinishedOnTheLivePage: a failure that was rolled back
// successfully is reported by the engine as compensated, and the only event it emits is
// WorkflowCompensationCompleted — no WorkflowFailed. The live tracker only closed an
// execution on a Completed/Failed/TimedOut/Cancelled event, so every compensated run stayed
// on the page as a run in progress, was never swept, and was only pushed out by newer ones.
func TestCompensatedExecutionIsFinishedOnTheLivePage(t *testing.T) {
	router, engine, cleanup := newWorkflowDashboard(t)
	defer cleanup()

	def := workflow.New("trip").
		Step("reserve", func(*workflow.Context) error { return nil },
			workflow.WithCompensation(func(*workflow.Context) error { return nil })).
		Step("charge", func(*workflow.Context) error { return errors.New("card declined") },
			workflow.WithDependsOn("reserve"))
	if err := engine.Register(def); err != nil {
		t.Fatalf("Register: %v", err)
	}

	res, err := engine.Run(context.Background(), "trip", nil)
	if err == nil {
		t.Fatal("the workflow was expected to fail")
	}
	if res.State != workflow.StateCompensated {
		t.Fatalf("state = %s, want compensated", res.State)
	}

	got := decodeEvents(t, invokeAPI(t, router, "/dashboard/api/events"))
	var live *liveExecution
	for i := range got.Live {
		if got.Live[i].ExecutionID == res.ExecutionID {
			live = &got.Live[i]
		}
	}
	if live == nil {
		t.Fatal("the execution is not on the live page")
	}
	if !live.Done {
		t.Fatal("a compensated execution is still shown as running: nothing marked it finished")
	}
	states := map[string]string{}
	for _, s := range live.Steps {
		states[s.Name] = string(s.State)
	}
	if states["reserve"] != string(liveStepRolled) || states["charge"] != string(liveStepFailed) {
		t.Fatalf("step states = %v, want reserve rolled back and charge failed", states)
	}
}

// TestAttachEventsTwiceReplacesTheFirstAttach: attaching twice stacked a second collector,
// a second set of listeners and a second forwarding goroutine on the first and overwrote the
// only references to it; and the first attach's detach function, called later, cleared the
// collector's references unconditionally and so switched the second attach off.
func TestAttachEventsTwiceReplacesTheFirstAttach(t *testing.T) {
	coll := newBareCollector(t)
	bus := events.New()
	defer bus.Close()
	events.OnTypeBus[attachProbe](bus, func(*events.Context, attachProbe) error { return nil })

	detach1 := coll.AttachEvents(bus)
	col1 := coll.Observability()
	detach2 := coll.AttachEvents(bus)
	col2 := coll.Observability()
	if col1 == nil || col2 == nil || col1 == col2 {
		t.Fatalf("collectors after two attaches: %p, %p; want two distinct ones", col1, col2)
	}

	// The first attach was replaced, so it is no longer receiving.
	_ = events.EmitBus(bus, attachProbe{})
	if n := len(col2.Snapshot()); n != 1 {
		t.Fatalf("the current collector recorded %d signals, want 1 (events must not be handled twice)", n)
	}
	if n := len(col1.Snapshot()); n != 0 {
		t.Fatalf("the replaced collector still recorded %d signals", n)
	}

	// A stale detach must leave the current attach alone.
	detach1()
	if coll.Observability() != col2 {
		t.Fatal("detaching the replaced attach switched the current one off")
	}
	_ = events.EmitBus(bus, attachProbe{})
	if n := len(col2.Snapshot()); n != 2 {
		t.Fatalf("the current collector recorded %d signals after a stale detach, want 2", n)
	}

	// The real detach works, and is idempotent.
	detach2()
	detach2()
	if coll.Observability() != nil {
		t.Fatal("Observability() is not nil after the last detach")
	}
}

// TestEventDetachIsSafeToCallConcurrently: the stop flag behind the forwarding goroutine was
// a plain bool, so two callers of the detach function — a deferred call and a shutdown hook —
// could both reach close(done) and panic.
func TestEventDetachIsSafeToCallConcurrently(t *testing.T) {
	for round := 0; round < 20; round++ {
		coll := newBareCollector(t)
		bus := events.New()
		detach := coll.AttachEvents(bus)

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				detach()
			}()
		}
		wg.Wait()
		bus.Close()
	}
}

// TestAttachEventsDetachLeavesAnotherObserverOnTheBus: the observer the dashboard installs is
// removed on detach only if it is still the one installed.
func TestAttachEventsDetachLeavesAnotherObserverOnTheBus(t *testing.T) {
	coll := newBareCollector(t)
	bus := events.New()
	defer bus.Close()

	detach := coll.AttachEvents(bus)
	other := &countingObserver{}
	bus.SetObserver(other) // something else takes over the bus's single observer slot

	detach()
	if !bus.ObserverEnabled() {
		t.Fatal("detaching the dashboard removed an observer it did not install")
	}
	events.OnTypeBus[attachProbe](bus, func(*events.Context, attachProbe) error { return nil })
	_ = events.EmitBus(bus, attachProbe{})
	if other.ends.Load() == 0 {
		t.Fatal("the other observer stopped receiving")
	}
}

type countingObserver struct{ ends countingInt }

type countingInt struct {
	mu sync.Mutex
	n  int
}

func (c *countingInt) Add(d int) { c.mu.Lock(); c.n += d; c.mu.Unlock() }
func (c *countingInt) Load() int { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

func (o *countingObserver) OnEventStart(events.DispatchInfo)     {}
func (o *countingObserver) OnEventEnd(events.DispatchResult)     { o.ends.Add(1) }
func (o *countingObserver) OnListenerStart(events.ListenerCall)  {}
func (o *countingObserver) OnListenerEnd(events.ListenerOutcome) {}

// TestErrorTextIsMaskedOnThePage: an error is arbitrary text built by application code and by
// the drivers it calls — a failed query repeats its DSN, a failed HTTP call its URL — and no
// struct-field name can vouch for it. It reached the Events page and the live view verbatim.
func TestErrorTextIsMaskedOnThePage(t *testing.T) {
	router, engine, cleanup := newWorkflowDashboard(t)
	defer cleanup()

	def := workflow.New("pay").
		Step("charge", func(*workflow.Context) error {
			return errors.New("gateway refused: token=tok-live-123 via postgres://app:hunter2@db.internal/orders")
		})
	if err := engine.Register(def); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := engine.Run(context.Background(), "pay", nil); err == nil {
		t.Fatal("the workflow was expected to fail")
	}

	ctx := invokeAPI(t, router, "/dashboard/api/events")
	body := ctx.Res.Body
	for _, secret := range []string{"tok-live-123", "hunter2"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("the secret %q reached the Events API response:\n%s", secret, body)
		}
	}
	if !bytes.Contains(body, []byte("gateway refused")) {
		t.Fatalf("masking removed the whole message, not just the secrets:\n%s", body)
	}
}

// TestLiveTrackerMasksStepErrors covers the in-flight view on its own, where the error text
// arrives from WorkflowStepFailed rather than from a finished signal.
func TestLiveTrackerMasksStepErrors(t *testing.T) {
	bus := events.New()
	defer bus.Close()
	w := newWorkflowLive()
	w.mask = func(s string) string {
		if s == "secret-bearing" {
			return "[masked]"
		}
		return s
	}
	defer w.attach(bus)()

	_ = events.EmitBus(bus, events.WorkflowStarted{Workflow: "w", ExecutionID: "e1", Steps: 1, StepNames: []string{"s"}})
	_ = events.EmitBus(bus, events.WorkflowStepStarted{Workflow: "w", ExecutionID: "e1", Step: "s", Attempt: 1})
	_ = events.EmitBus(bus, events.WorkflowStepFailed{
		Workflow: "w", ExecutionID: "e1", Step: "s", Attempt: 1, Err: "secret-bearing",
	})

	snap := w.Snapshot()
	if len(snap) != 1 || len(snap[0].Steps) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if got := snap[0].Steps[0].Err; got != "[masked]" {
		t.Fatalf("step error = %q, want it masked", got)
	}
}

// TestMaskTextHandlesAnEmptyAndAnOrdinaryString keeps the helper honest about what it leaves
// alone.
func TestMaskTextHandlesAnEmptyAndAnOrdinaryString(t *testing.T) {
	coll := newBareCollector(t)
	if got := coll.maskText(""); got != "" {
		t.Fatalf("maskText(\"\") = %q", got)
	}
	const plain = "dial tcp 10.0.0.1:5432: connect: connection refused"
	if got := coll.maskText(plain); got != plain {
		t.Fatalf("an ordinary error was altered: %q", got)
	}
}
