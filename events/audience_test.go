package events

import "testing"

type audienceEvent struct{ N int }

// audienceObserver is the smallest Observer: it only has to exist for the bus to count it.
type audienceObserver struct{}

func (audienceObserver) OnEventStart(DispatchInfo)     {}
func (audienceObserver) OnEventEnd(DispatchResult)     {}
func (audienceObserver) OnListenerStart(ListenerCall)  {}
func (audienceObserver) OnListenerEnd(ListenerOutcome) {}

func TestHasAudienceBusFollowsListeners(t *testing.T) {
	b := New()
	if HasAudienceBus[audienceEvent](b) {
		t.Fatal("a bus nobody listens on has an audience")
	}
	sub := OnBus(b, audienceEvent{}, func(*Context, audienceEvent) error { return nil })
	if !HasAudienceBus[audienceEvent](b) {
		t.Fatal("a registered listener is not an audience")
	}
	if HasAudienceBus[testEvent](b) {
		t.Fatal("a listener for one event type is an audience for another")
	}
	sub.Unsubscribe()
	if HasAudienceBus[audienceEvent](b) {
		t.Fatal("the audience outlived its only listener")
	}
}

func TestHasAudienceBusCountsObserverAndMiddleware(t *testing.T) {
	b := New()
	b.SetObserver(audienceObserver{})
	if !HasAudienceBus[audienceEvent](b) {
		t.Fatal("an attached observer sees every dispatch, so it is an audience")
	}
	if !b.DetachObserver(audienceObserver{}) || HasAudienceBus[audienceEvent](b) {
		t.Fatal("detaching the observer should end the audience")
	}

	b.Use(func(_ *Context, next Next) error { return next() })
	if !HasAudienceBus[audienceEvent](b) {
		t.Fatal("bus middleware runs for every dispatch, so it is an audience")
	}
}

func TestHasAudienceBusNilAndClosed(t *testing.T) {
	if HasAudienceBus[audienceEvent](nil) {
		t.Fatal("a nil bus has an audience")
	}
	b := New()
	OnBus(b, audienceEvent{}, func(*Context, audienceEvent) error { return nil })
	b.Close()
	if HasAudienceBus[audienceEvent](b) {
		t.Fatal("a closed bus has an audience")
	}
}

func TestHasAudienceMatchesEmit(t *testing.T) {
	// The helper is only useful if it agrees with what EmitBus does.
	b := New()
	var ran int
	if HasAudienceBus[audienceEvent](b) {
		t.Fatal("unexpected audience")
	}
	OnBus(b, audienceEvent{}, func(*Context, audienceEvent) error { ran++; return nil })
	if !HasAudienceBus[audienceEvent](b) {
		t.Fatal("expected an audience")
	}
	if err := EmitBus(b, audienceEvent{N: 1}); err != nil || ran != 1 {
		t.Fatalf("emit reached %d listeners (err %v), want 1", ran, err)
	}
}

func TestHasAudienceIsAllocationFree(t *testing.T) {
	b := New()
	OnBus(b, audienceEvent{}, func(*Context, audienceEvent) error { return nil })
	if n := testing.AllocsPerRun(1000, func() { _ = HasAudienceBus[audienceEvent](b) }); n != 0 {
		t.Fatalf("HasAudienceBus allocates %v times per call", n)
	}
}
