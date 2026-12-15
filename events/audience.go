package events

// HasAudienceBus reports whether emitting a T on b would reach anything: a listener
// registered for T, a bus middleware, or an attached observer.
//
// It asks the question EmitBus asks itself before doing any work, so a producer on a hot
// path can ask first and skip building an event nobody will see. For an event that costs
// nothing to build the call is not worth making — EmitBus already returns at once — but a
// producer that has to look something up to fill the event in (a route pattern, a
// request id) saves that lookup on every request nobody is watching.
//
// The answer can be stale by the time the event is emitted, because a listener may
// register or leave in between. That is harmless both ways: an event built for a
// listener that just left is dropped by EmitBus, and one skipped for a listener that just
// arrived is indistinguishable from the event having been emitted a moment earlier.
//
// A nil or closed bus has no audience.
func HasAudienceBus[T any](b *Bus) bool {
	if b == nil || b.closed.Load() {
		return false
	}
	if len(b.middlewares()) > 0 || b.obs.Load() != nil {
		return true
	}
	e := b.lookup(typeKey[T]())
	if e == nil {
		return false
	}
	return len(e.ch.(*channel[T]).load()) > 0
}

// HasAudience is [HasAudienceBus] on the [Default] bus.
func HasAudience[T any]() bool { return HasAudienceBus[T](Default) }
