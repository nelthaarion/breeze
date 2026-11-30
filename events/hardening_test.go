package events

// hardening_test.go — regression tests for the second audit of the events
// package. Each test names the defect it pins and fails against the code it
// replaced.

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type hardEvent struct{ N int }

func hardNoop(*Context, hardEvent) error { return nil }

// ─── recorder accounting ──────────────────────────────────────────────────

// TestRecorderStatsAreConsistentWhileRecording pins the race between push and
// stats. push used to bump Total after releasing the lock that guards Size, so a
// reader landing in between saw Size one ahead of Total, and the diagnostic
// probe's Total-Size wrapped to a number near 2^64.
func TestRecorderStatsAreConsistentWhileRecording(t *testing.T) {
	r := newRecorder(8)
	r.enable(false)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				r.push(Record{Name: "x"})
			}
		}()
	}

	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		s := r.stats()
		if s.Total < uint64(s.Size) {
			close(stop)
			wg.Wait()
			t.Fatalf("Total = %d is below Size = %d", s.Total, s.Size)
		}
		// Nothing was cleared, so every record is either held or was evicted.
		if s.Evicted+uint64(s.Size) != s.Total {
			close(stop)
			wg.Wait()
			t.Fatalf("Evicted %d + Size %d != Total %d", s.Evicted, s.Size, s.Total)
		}
	}
	close(stop)
	wg.Wait()
}

// TestRecorderEvictedIgnoresClear: Total minus Size also counted what
// ClearHistory dropped, so the probe reported a cleared buffer as heavy eviction.
func TestRecorderEvictedIgnoresClear(t *testing.T) {
	b := New(Config{RecorderSize: 4})
	defer b.Close()
	b.EnableRecorder()
	OnTypeBus[hardEvent](b, hardNoop) // a dispatch with no listener is not recorded

	for i := 0; i < 7; i++ {
		_ = EmitBus(b, hardEvent{N: i})
	}
	s := b.RecorderStats()
	if s.Size != 4 || s.Total != 7 || s.Evicted != 3 {
		t.Fatalf("before clear: Size=%d Total=%d Evicted=%d, want 4/7/3", s.Size, s.Total, s.Evicted)
	}

	b.ClearRecorderHistory()
	s = b.RecorderStats()
	if s.Size != 0 || s.Total != 7 {
		t.Fatalf("after clear: Size=%d Total=%d, want 0/7", s.Size, s.Total)
	}
	if s.Evicted != 3 {
		t.Fatalf("after clear: Evicted = %d, want 3 — clearing is not eviction", s.Evicted)
	}
}

// ─── Name ─────────────────────────────────────────────────────────────────

// TestNameEmptyRestoresTheTypeName: an empty name used to be stored as given, so
// the event displayed as "" everywhere and "" became a resolvable name.
func TestNameEmptyRestoresTheTypeName(t *testing.T) {
	b := New()
	defer b.Close()
	OnTypeBus[hardEvent](b, hardNoop) // HasEvent only reports events that have a listener

	Name[hardEvent](b, "hard.event")
	if !b.HasEvent("hard.event") {
		t.Fatal("named event not found")
	}
	if got := Inspect[hardEvent](b).Name; got != "hard.event" {
		t.Fatalf("name = %q, want hard.event", got)
	}

	Name[hardEvent](b, "")
	if b.HasEvent("hard.event") {
		t.Error("the old name still resolves after it was removed")
	}
	if b.HasEvent("") {
		t.Error("the empty string resolves as an event name")
	}
	got := Inspect[hardEvent](b).Name
	if got == "" || !strings.Contains(got, "hardEvent") {
		t.Fatalf("name = %q, want the Go type name", got)
	}
}

// ─── channel.remove ───────────────────────────────────────────────────────

// TestUnsubscribeDoesNotRetainTheListener: remove shifted the tail down with
// append(s[:i], s[i+1:]...), which leaves the old last element in the backing
// array past the new length, so an unsubscribed listener (and everything its
// closure held) stayed reachable.
func TestUnsubscribeDoesNotRetainTheListener(t *testing.T) {
	b := New()
	defer b.Close()

	var subs []*Subscription[hardEvent]
	for i := 0; i < 4; i++ {
		subs = append(subs, OnTypeBus[hardEvent](b, hardNoop))
	}
	ch := busChannel[hardEvent](t, b)
	subs[1].Unsubscribe()

	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.master) != 3 {
		t.Fatalf("len(master) = %d, want 3", len(ch.master))
	}
	spare := ch.master[:cap(ch.master)][len(ch.master):]
	for i, l := range spare {
		if l != nil {
			t.Errorf("slot %d past the end still holds a listener", i)
		}
	}
}

// ─── observers ────────────────────────────────────────────────────────────

// nopObserver is an observer that does nothing. It carries an id so two of them
// are never the same pointer: a zero-size struct's address is not guaranteed
// distinct.
type nopObserver struct{ id int }

func (*nopObserver) OnEventStart(DispatchInfo)     {}
func (*nopObserver) OnEventEnd(DispatchResult)     {}
func (*nopObserver) OnListenerStart(ListenerCall)  {}
func (*nopObserver) OnListenerEnd(ListenerOutcome) {}

// TestDetachObserverLeavesALaterObserver: SetObserver(nil) detaches whatever is
// attached, so a component shutting down switched off an observer another
// component had attached after it.
func TestDetachObserverLeavesALaterObserver(t *testing.T) {
	b := New()
	defer b.Close()

	first, second := &nopObserver{id: 1}, &nopObserver{id: 2}
	b.SetObserver(first)
	b.SetObserver(second) // replaces first

	if b.DetachObserver(first) {
		t.Fatal("DetachObserver reported detaching an observer that was no longer attached")
	}
	if !b.ObserverEnabled() {
		t.Fatal("the later observer was removed by a stale detach")
	}
	if !b.DetachObserver(second) {
		t.Fatal("DetachObserver(second) = false for the attached observer")
	}
	if b.ObserverEnabled() {
		t.Fatal("observer still attached after DetachObserver")
	}
	if b.DetachObserver(nil) {
		t.Error("DetachObserver(nil) = true")
	}
}

// uncomparableObserver has a dynamic type that panics when compared with ==.
type uncomparableObserver struct{ f func() }

func (uncomparableObserver) OnEventStart(DispatchInfo)     {}
func (uncomparableObserver) OnEventEnd(DispatchResult)     {}
func (uncomparableObserver) OnListenerStart(ListenerCall)  {}
func (uncomparableObserver) OnListenerEnd(ListenerOutcome) {}

// TestDetachObserverToleratesUncomparableObservers: comparing two interface values
// whose dynamic type is not comparable panics; that must not escape.
func TestDetachObserverToleratesUncomparableObservers(t *testing.T) {
	b := New()
	defer b.Close()

	o := uncomparableObserver{f: func() {}}
	b.SetObserver(o)
	if b.DetachObserver(o) {
		t.Error("an uncomparable observer was reported as detached")
	}
}

// TestObserverPanicCarriesAStack: a panicking observer used to be reported with an
// empty stack, so the default handler printed a header and nothing else.
func TestObserverPanicCarriesAStack(t *testing.T) {
	var (
		mu    sync.Mutex
		stack []byte
	)
	b := New(Config{OnPanic: func(p *PanicError) {
		mu.Lock()
		defer mu.Unlock()
		if p.Listener == "<observer>" && stack == nil {
			stack = p.Stack
		}
	}})
	defer b.Close()

	b.SetObserver(brokenObserver{})
	OnTypeBus[hardEvent](b, hardNoop)
	_ = EmitBus(b, hardEvent{})

	mu.Lock()
	defer mu.Unlock()
	if len(stack) == 0 {
		t.Fatal("the observer's panic was reported without a stack")
	}
	if !strings.Contains(string(stack), "brokenObserver") {
		t.Errorf("stack does not mention the panicking observer:\n%s", stack)
	}
}

// payloadSpy records whether it was ever handed a payload. It keeps nothing else:
// the test drives it for a few hundred milliseconds at full speed.
type payloadSpy struct{ sawPayload atomic.Bool }

func (o *payloadSpy) OnEventStart(DispatchInfo) {}
func (o *payloadSpy) OnEventEnd(d DispatchResult) {
	if d.Payload != nil {
		o.sawPayload.Store(true)
	}
}
func (o *payloadSpy) OnListenerStart(ListenerCall)  {}
func (o *payloadSpy) OnListenerEnd(ListenerOutcome) {}

// TestObserverSwappedMidDispatchKeepsItsOwnPayloadPreference is the deterministic form of the test
// below. A listener swaps the observer while the dispatch is in flight, so the dispatch starts under
// one observer and finishes with another installed. The payload goes to the observer that was
// notified, only if that observer asked for it — however the two stores are ordered, a flag read
// at the end of the dispatch cannot get that right.
func TestObserverSwappedMidDispatchKeepsItsOwnPayloadPreference(t *testing.T) {
	// A plain observer replaced by a payload-wanting one during the dispatch.
	{
		b := New()
		plain, wanting := &payloadSpy{}, &payloadSpy{}
		b.SetObserver(plain)
		OnTypeBus[hardEvent](b, func(*Context, hardEvent) error {
			b.SetObserverWithPayload(wanting)
			return nil
		})
		_ = EmitBus(b, hardEvent{N: 1})
		if plain.sawPayload.Load() {
			t.Error("an observer that did not ask for payloads was handed one because another observer, which did, replaced it mid-dispatch")
		}
		b.Close()
	}
	// The reverse: a payload-wanting observer replaced by a plain one still gets the payload of the
	// dispatch it was notified about.
	{
		b := New()
		wanting, plain := &payloadSpy{}, &payloadSpy{}
		b.SetObserverWithPayload(wanting)
		OnTypeBus[hardEvent](b, func(*Context, hardEvent) error {
			b.SetObserver(plain)
			return nil
		})
		_ = EmitBus(b, hardEvent{N: 1})
		if !wanting.sawPayload.Load() {
			t.Error("an observer that asked for payloads lost the payload of a dispatch it was notified about")
		}
		if plain.sawPayload.Load() {
			t.Error("the replacement observer, which did not ask for payloads, was handed one")
		}
		b.Close()
	}
}

// TestObserverThatDidNotAskForPayloadsNeverGetsOne: the payload flag and the
// observer were two atomics written flag-first, so while a payload-wanting
// observer was replacing a plain one, a dispatch finishing at that moment handed
// the plain observer the event value.
func TestObserverThatDidNotAskForPayloadsNeverGetsOne(t *testing.T) {
	b := New()
	defer b.Close()
	OnTypeBus[hardEvent](b, hardNoop)

	plain := &payloadSpy{}
	wanting := &payloadSpy{}

	stop := make(chan struct{})
	var emitters sync.WaitGroup
	for i := 0; i < 3; i++ {
		emitters.Add(1)
		go func() {
			defer emitters.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = EmitBus(b, hardEvent{N: 1})
				}
			}
		}()
	}

	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		b.SetObserverWithPayload(wanting)
		b.SetObserver(plain)
	}
	close(stop)
	emitters.Wait()

	if plain.sawPayload.Load() {
		t.Fatal("an observer attached without payload capture was handed an event payload")
	}
}

// ─── PublishAsync ─────────────────────────────────────────────────────────

// TestPublishAsyncWithoutSubscribersDoesNotCopy: PublishAsyncBus copied the payload
// and cloned the metadata before finding out nobody was listening.
func TestPublishAsyncWithoutSubscribersDoesNotCopy(t *testing.T) {
	b := New()
	defer b.Close()

	payload := make([]byte, 64<<10)
	meta := Meta{"k": "v"}

	allocs := testing.AllocsPerRun(50, func() {
		if err := PublishAsyncBus(b, "t", payload, meta); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("PublishAsyncBus with no subscribers allocated %.0f times, want 0", allocs)
	}

	// It still delivers when there is somebody to deliver to, and still reports a
	// closed bus.
	got := make(chan []byte, 1)
	SubscribeBus(b, "t", func(ctx *Context, m RawMessage) error {
		got <- append([]byte(nil), m.Payload...)
		return nil
	})
	if err := PublishAsyncBus(b, "t", []byte("hello"), nil); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		if string(p) != "hello" {
			t.Fatalf("payload = %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber never received the message")
	}

	b.Close()
	if err := PublishAsyncBus(b, "t", payload, nil); !errors.Is(err, ErrBusClosed) {
		t.Fatalf("publish on a closed bus = %v, want ErrBusClosed", err)
	}
}

// TestDiagnosticProbeEvictedIgnoresClear is the deterministic form of the recorder test: the probe
// computed "evicted" as written minus held, so a buffer that was cleared by hand — nothing lost to its
// size — was reported as having evicted everything. The probe now reports the records the buffer
// actually overwrote.
func TestDiagnosticProbeEvictedIgnoresClear(t *testing.T) {
	b := New(Config{RecorderSize: 4})
	defer b.Close()
	b.EnableRecorder()
	OnTypeBus[hardEvent](b, hardNoop)
	for i := 0; i < 7; i++ {
		_ = EmitBus(b, hardEvent{N: i})
	}
	b.ClearRecorderHistory()

	rec, ok := b.probe().Detail["recorder"].(map[string]any)
	if !ok {
		t.Fatalf("probe has no recorder detail: %#v", b.probe().Detail)
	}
	if rec["written"] != uint64(7) {
		t.Fatalf("written = %v, want 7", rec["written"])
	}
	if rec["evicted"] != uint64(3) {
		t.Fatalf("evicted = %v, want 3: 7 written into a buffer of 4 overwrites 3; clearing is not eviction", rec["evicted"])
	}
}
