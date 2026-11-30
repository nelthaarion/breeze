package observability

// hardening_test.go — regression tests for the second audit of the events bridge.
// Each one fails against the code it replaced.

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/nelthaarion/breeze/v2/events"
)

type guardEvent struct{ N int }

// TestWrappedStopIsControlFlowNotFailure: the bus decides a dispatch was stopped with
// errors.Is, so a listener returning a wrapped events.Stop is a guard clause. The
// bridge compared with == and reported the same listener as failed, with the wrapped
// message as its error.
func TestWrappedStopIsControlFlowNotFailure(t *testing.T) {
	bus := events.New()
	col := NewCollector(Config{Capacity: 10, Metrics: true})
	detach := AttachEvents(bus, col)
	defer func() { detach(); col.Close(); bus.Close() }()

	events.OnTypeBus[guardEvent](bus, func(*events.Context, guardEvent) error {
		return fmt.Errorf("not for this tenant: %w", events.Stop)
	})
	if err := events.EmitBus(bus, guardEvent{N: 1}); err != nil {
		t.Fatalf("a stop is not an error for the emitter: %v", err)
	}

	sigs := col.Snapshot()
	if len(sigs) == 0 {
		t.Fatal("no signal recorded")
	}
	sig := sigs[0]
	if sig.Failed {
		t.Errorf("the dispatch is marked failed (Err = %q) for a listener that only stopped propagation", sig.Err)
	}
	if len(sig.Spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(sig.Spans))
	}
	if sp := sig.Spans[0]; sp.Failed || sp.Err != "" || !sp.Stopped {
		t.Errorf("span = %+v, want a stopped span with no error", sp)
	}
}

// TestDetachLeavesALaterObserver: the detach function returned by AttachEvents used
// SetObserver(nil), which removes whatever is attached. A second dashboard attached
// after the first one was switched off when the first one detached.
func TestDetachLeavesALaterObserver(t *testing.T) {
	bus := events.New()
	defer bus.Close()
	first := NewCollector(Config{Capacity: 10})
	second := NewCollector(Config{Capacity: 10})
	defer first.Close()
	defer second.Close()

	detachFirst := AttachEvents(bus, first)
	detachSecond := AttachEvents(bus, second) // replaces the first
	defer detachSecond()

	events.OnTypeBus[guardEvent](bus, func(*events.Context, guardEvent) error { return nil })

	detachFirst() // stale: must not touch the second collector's observer
	_ = events.EmitBus(bus, guardEvent{})
	if got := len(second.Snapshot()); got != 1 {
		t.Fatalf("the later observer recorded %d signals after a stale detach, want 1", got)
	}

	detachSecond()
	_ = events.EmitBus(bus, guardEvent{})
	if got := len(second.Snapshot()); got != 1 {
		t.Fatalf("a detached observer recorded another signal: %d", got)
	}
}

// TestAttachEventsToNilBusIsHarmless: the nil check lived in the dashboard only.
func TestAttachEventsToNilBusIsHarmless(t *testing.T) {
	col := NewCollector(Config{Capacity: 10})
	defer col.Close()
	AttachEvents(nil, col)()
	AttachEventsWithPayload(nil, col)()
}

// TestPayloadTruncationKeepsValidUTF8: cutting a description at a byte offset split
// multi-byte characters, and the JSON encoder turned the remains into U+FFFD.
func TestPayloadTruncationKeepsValidUTF8(t *testing.T) {
	type note struct {
		Text string
	}
	// 3-byte characters, so most cut points fall inside one.
	long := strings.Repeat("é€", 200)

	for _, v := range []any{note{Text: long}, long} {
		got := describePayload(v)
		if !utf8.ValidString(got) {
			t.Fatalf("describePayload produced invalid UTF-8: %q", got)
		}
	}
	for _, n := range []int{0, 1, 2, 3, 4, 5, 63, 64, 65} {
		if got := truncateUTF8(long, n); !utf8.ValidString(got) || len(got) > n {
			t.Errorf("truncateUTF8(_, %d) = %q (len %d)", n, got, len(got))
		}
	}
	if got := truncateUTF8("short", 10); got != "short" {
		t.Errorf("a string under the limit changed: %q", got)
	}
}

// TestIsSensitiveMatchesKeyNames: the dashboard documents "key" among the field names
// it redacts, but only the api_key and access_key spellings were. A name that ends in
// "key" is a key.
func TestIsSensitiveMatchesKeyNames(t *testing.T) {
	for _, k := range []string{
		"EncryptionKey", "signing_key", "X-Api-Key", "Key", "masterKey",
		"passphrase", "Pwd", "ssn", "cvv", "IBAN",
	} {
		if !IsSensitive(k) {
			t.Errorf("IsSensitive(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"keyboard", "keyword", "monkeys", "user_id", "amount", "count"} {
		if IsSensitive(k) {
			t.Errorf("IsSensitive(%q) = true, want false", k)
		}
	}
}

type keyed struct {
	Name          string
	EncryptionKey string
}

// TestPayloadCaptureMasksKeyFields ties the two together at the level a user sees.
func TestPayloadCaptureMasksKeyFields(t *testing.T) {
	bus := events.New()
	col := NewCollector(Config{Capacity: 10})
	detach := AttachEventsWithPayload(bus, col)
	defer func() { detach(); col.Close(); bus.Close() }()

	events.OnTypeBus[keyed](bus, func(*events.Context, keyed) error { return nil })
	_ = events.EmitBus(bus, keyed{Name: "n", EncryptionKey: "k-live-123"})

	sigs := col.Snapshot()
	if len(sigs) == 0 {
		t.Fatal("no signal")
	}
	payload := sigs[0].Attrs["payload"]
	if strings.Contains(payload, "k-live-123") {
		t.Fatalf("the key reached the payload capture: %s", payload)
	}
	if !strings.Contains(payload, "Name") {
		t.Fatalf("payload lost its ordinary fields: %s", payload)
	}
}

// TestConcurrentAttachDetachDoesNotRace exercises attach/detach against live
// dispatches under the race detector.
func TestConcurrentAttachDetachDoesNotRace(t *testing.T) {
	bus := events.New()
	defer bus.Close()
	events.OnTypeBus[guardEvent](bus, func(*events.Context, guardEvent) error { return nil })

	col := NewCollector(Config{Capacity: 64})
	defer col.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = events.EmitBus(bus, guardEvent{})
				}
			}
		}()
	}
	for i := 0; i < 200; i++ {
		d := AttachEventsWithPayload(bus, col)
		d()
	}
	close(stop)
	wg.Wait()
}
