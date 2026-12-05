package contracts

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/fleet"
	"github.com/nelthaarion/breeze/v2/scalar"
)

// --- violation store --------------------------------------------------------

// When a problem outlasts the dedupe window a second group is opened and the key moves
// to it. Recycling the older group's ring slot used to delete that key, so the next
// occurrence started again from one.
func TestViolationStoreKeepsDedupingAfterTheOlderGroupIsRecycled(t *testing.T) {
	store := NewViolationStore(3, time.Second)
	at := func(ns int64) Violation {
		return Violation{Caller: "a", Callee: "b", Route: "/r", Direction: "request", Path: "/x", Rule: "type", Timestamp: ns}
	}
	other := func(i int) Violation {
		return Violation{Caller: "a", Callee: "b", Route: "/r", Direction: "request", Path: fmt.Sprint("/other", i), Rule: "type", Timestamp: int64(i)}
	}
	sec := int64(time.Second)

	store.Add(at(0))             // slot 0
	g := store.Add(at(5 * sec))  // window expired: slot 1, key now points here
	store.Add(other(1))          // slot 2: ring full
	store.Add(other(2))          // recycles slot 0, the OLD group for the key
	g = store.Add(at(5*sec + 1)) // must dedupe into slot 1
	if g.Count != 2 {
		t.Errorf("count = %d, want 2: the key was lost when the older group's slot was recycled", g.Count)
	}
}

func TestViolationStoreIdentifiesViolationsWithoutAllocating(t *testing.T) {
	store := NewViolationStore(10, time.Minute)
	v := Violation{Caller: "gateway", Callee: "orders", Route: "/orders/:id", Direction: "request", Path: "/items/0/sku", Rule: "type", Timestamp: 1}
	store.Add(v)
	if n := testing.AllocsPerRun(200, func() { v.Timestamp++; store.Add(v) }); n != 0 {
		t.Errorf("deduplicating a violation allocates %.1f times, want 0", n)
	}
}

// --- validation -------------------------------------------------------------

func objSchema(props map[string]*scalar.Schema, required ...string) *scalar.Schema {
	return &scalar.Schema{Type: "object", Properties: props, Required: required}
}

func validate(t *testing.T, payload string, schema *scalar.Schema) []Violation {
	t.Helper()
	span := fleet.Span{TraceID: "t", SpanID: "s", Service: "orders", Route: "/orders", Status: 200, RequestPayload: json.RawMessage(payload)}
	op := scalar.Operation{RequestBody: &scalar.RequestBody{Content: map[string]scalar.MediaType{"application/json": {Schema: schema}}}}
	return Validate(span, "gateway", op, 1)
}

func TestWholeNumbersWrittenAsFloatsAreIntegers(t *testing.T) {
	schema := objSchema(map[string]*scalar.Schema{"qty": {Type: "integer"}})
	for _, ok := range []string{`{"qty":3}`, `{"qty":3.0}`, `{"qty":3e0}`, `{"qty":-4.00}`} {
		if v := validate(t, ok, schema); len(v) != 0 {
			t.Errorf("%s reported %+v", ok, v)
		}
	}
	for _, bad := range []string{`{"qty":3.5}`, `{"qty":1e300}`, `{"qty":"3"}`} {
		if v := validate(t, bad, schema); len(v) != 1 || v[0].Rule != "type" {
			t.Errorf("%s reported %+v, want one type violation", bad, v)
		}
	}
}

func TestEnumsCompareNumbersAsNumbers(t *testing.T) {
	schema := objSchema(map[string]*scalar.Schema{
		"level":  {Type: "number", Enum: []any{1.0, 2.0}},
		"status": {Type: "string", Enum: []any{"open", "closed"}},
	})
	if v := validate(t, `{"level":1.0,"status":"open"}`, schema); len(v) != 0 {
		t.Errorf("1.0 against the enum value 1 reported %+v", v)
	}
	if v := validate(t, `{"level":3,"status":"archived"}`, schema); len(v) != 2 {
		t.Errorf("want two enum violations, got %+v", v)
	}
}

func TestOnePayloadCannotReportUnboundedViolations(t *testing.T) {
	schema := objSchema(map[string]*scalar.Schema{"id": {Type: "string"}}, "id")
	body := `{`
	for i := 0; i < 5000; i++ {
		body += fmt.Sprintf(`"unknown%d":1,`, i)
	}
	body += `"id":"x"}`
	if v := validate(t, body, schema); len(v) != maxViolationsPerPayload {
		t.Errorf("%d violations from one payload, want the cap of %d", len(v), maxViolationsPerPayload)
	}
}

func TestViolationTextIsClipped(t *testing.T) {
	long := make([]any, 200)
	for i := range long {
		long[i] = fmt.Sprintf("option-number-%d", i)
	}
	schema := objSchema(map[string]*scalar.Schema{"k": {Type: "string", Enum: long}})
	v := validate(t, `{"k":"nope"}`, schema)
	if len(v) != 1 || len(v[0].Expected) > maxViolationText+len("…") {
		t.Fatalf("violation = %+v", v)
	}
}

func TestPointerEscapesOnlyWhatNeedsIt(t *testing.T) {
	for in, want := range map[string]string{"plain": "/p/plain", "a/b": "/p/a~1b", "a~b": "/p/a~0b", "~/": "/p/~0~1"} {
		if got := pointer("/p", in); got != want {
			t.Errorf("pointer(%q) = %q, want %q", in, got, want)
		}
	}
	if n := testing.AllocsPerRun(100, func() { _ = pointer("", "customer") }); n > 1 {
		t.Errorf("pointer allocates %.0f times for a plain key, want only the joined result", n)
	}
}

// --- schema registry --------------------------------------------------------

type schemaServer struct {
	srv     *httptest.Server
	fetches atomic.Int32
	fail    atomic.Bool
}

func newSchemaServer(t *testing.T) *schemaServer {
	s := &schemaServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.fetches.Add(1)
		if s.fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"openapi":"3.1.0","paths":{"/x":{"get":{"summary":"x"}}}}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func TestFailedSchemaFetchesBackOffForTheSameHash(t *testing.T) {
	s := newSchemaServer(t)
	s.fail.Store(true)
	r := NewSchemaRegistry(nil)
	clock := time.Now()
	r.now = func() time.Time { return clock }

	if _, err := r.Refresh(context.Background(), "orders", "h1", s.srv.URL); err == nil {
		t.Fatal("expected the first fetch to fail")
	}
	// Heartbeats keep arriving every five seconds with the same hash.
	for i := 0; i < 5; i++ {
		clock = clock.Add(5 * time.Second)
		if _, err := r.Refresh(context.Background(), "orders", "h1", s.srv.URL); err != nil {
			t.Fatalf("a throttled attempt returned an error: %v", err)
		}
	}
	if got := s.fetches.Load(); got != 1 {
		t.Errorf("%d fetches inside the backoff, want 1", got)
	}
	// After the backoff it tries again, and a fix is picked up.
	s.fail.Store(false)
	clock = clock.Add(time.Minute)
	if updated, err := r.Refresh(context.Background(), "orders", "h1", s.srv.URL); err != nil || !updated {
		t.Fatalf("retry after backoff: updated=%v err=%v", updated, err)
	}
}

func TestANewHashIsNotHeldBackByEarlierFailures(t *testing.T) {
	s := newSchemaServer(t)
	s.fail.Store(true)
	r := NewSchemaRegistry(nil)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	_, _ = r.Refresh(context.Background(), "orders", "broken", s.srv.URL)

	s.fail.Store(false)
	clock = clock.Add(minRefreshInterval + time.Second) // only the minimum interval has passed
	updated, err := r.Refresh(context.Background(), "orders", "fixed", s.srv.URL)
	if err != nil || !updated {
		t.Errorf("a redeploy was held back by the failure of the previous hash: updated=%v err=%v", updated, err)
	}
}

func TestAHashThatChangesEveryHeartbeatIsFetchedAtMostOncePerInterval(t *testing.T) {
	s := newSchemaServer(t)
	r := NewSchemaRegistry(nil)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	for i := 0; i < 24; i++ { // two minutes of five-second heartbeats
		_, _ = r.Refresh(context.Background(), "orders", fmt.Sprint("hash-", i), s.srv.URL)
		clock = clock.Add(5 * time.Second)
	}
	if got := s.fetches.Load(); got > 12 {
		t.Errorf("%d fetches in two minutes, want at most one per %v", got, minRefreshInterval)
	}
}

func TestSchemaRegistryEvictsTheLeastRecentlyFetched(t *testing.T) {
	s := newSchemaServer(t)
	r := NewSchemaRegistry(nil)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	for i := 0; i < maxSchemaDocs+25; i++ {
		clock = clock.Add(time.Minute)
		if _, err := r.Refresh(context.Background(), fmt.Sprint("svc-", i), "h", s.srv.URL); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.docs) != maxSchemaDocs {
		t.Errorf("%d documents held, want the cap of %d", len(r.docs), maxSchemaDocs)
	}
	if _, ok := r.docs["svc-0"]; ok {
		t.Error("the least recently fetched document survived")
	}
	if _, ok := r.docs[fmt.Sprint("svc-", maxSchemaDocs+24)]; !ok {
		t.Error("the newest document was evicted")
	}
}

func TestSchemaRegistryBoundsBytes(t *testing.T) {
	r := NewSchemaRegistry(nil)
	now := time.Now()
	for i := 0; i < 5; i++ {
		r.mu.Lock()
		r.docs[fmt.Sprint("big-", i)] = schemaEntry{hash: "h", size: maxSchemaBytes / 2, fetched: now.Add(time.Duration(i) * time.Second)}
		r.bytes += maxSchemaBytes / 2
		r.evictLocked(fmt.Sprint("big-", i))
		r.mu.Unlock()
	}
	if r.bytes > maxSchemaBytes {
		t.Errorf("%d bytes held, limit %d", r.bytes, maxSchemaBytes)
	}
	if _, ok := r.docs["big-4"]; !ok {
		t.Error("the document just stored was evicted")
	}
}
