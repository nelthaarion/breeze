package workflow

// persist_test.go — what an execution carries (its payload and metadata) is persisted with it and
// handed back by Resume; and the bounds the application has to choose are not defaulted for it.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/events"
)

type persistOrder struct {
	ID      string
	Total   float64
	Express bool
}

// dropTerminalStore is a MemoryStore that never learns an execution finished: writes of a
// terminal state are ignored, which is what the store looks like when the process died before it
// could make them. The execution is then left unfinished, exactly as a crash would leave it.
type dropTerminalStore struct{ *MemoryStore }

func (s dropTerminalStore) UpdateWorkflow(ctx context.Context, rec WorkflowRecord) error {
	if rec.State.Terminal() {
		return nil
	}
	return s.MemoryStore.UpdateWorkflow(ctx, rec)
}

// crash runs def on a first engine, lets the step named "die" be reached, and then ends the
// process's work as a crash would: the context is cancelled and the store never hears the outcome.
// It returns the store, as the restarted process would find it.
func crash(t *testing.T, store *MemoryStore, def *Definition, payload any, opts ...RunOption) {
	t.Helper()
	engine := hardEngine(Config{Store: dropTerminalStore{store}})
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = engine.Run(ctx, def.name, payload, opts...)
	}()
	// The definition's "die" step announces itself through the channel registered by the caller.
	time.Sleep(10 * time.Millisecond)
	waitFor(t, func() bool {
		recs, _ := store.PendingWorkflows(context.Background())
		if len(recs) != 1 {
			return false
		}
		steps, _ := store.ListSteps(context.Background(), recs[0].ExecutionID)
		for _, s := range steps {
			if s.Step == "die" && s.State == StateRunning {
				return true
			}
		}
		return false
	})
	cancel()
	<-done
}

// TestResumeRestoresPayloadAndMetadata is the claim the README and Resume's godoc made and the engine
// did not keep: a resumed execution has what the original had.
func TestResumeRestoresPayloadAndMetadata(t *testing.T) {
	store := NewMemoryStore(0)

	build := func(afterResume func(c *Context)) *Definition {
		return New("persist").
			Step("first", func(c *Context) error {
				c.Set("token", "tok-1")
				c.Set("attempts", 3)
				c.Set("flags", map[string]any{"vip": true})
				return nil
			}).
			Step("die", func(c *Context) error {
				if afterResume == nil {
					<-c.Ctx.Done() // the first process never gets past here
					return c.Ctx.Err()
				}
				afterResume(c)
				return nil
			}, WithDependsOn("first"))
	}

	crash(t, store, build(nil), persistOrder{ID: "o-1", Total: 12.5, Express: true},
		WithMetadata(map[string]any{"tenant": "acme"}))

	// What the crashed run left behind, on disk.
	recs, _ := store.PendingWorkflows(context.Background())
	if len(recs) != 1 {
		t.Fatalf("pending = %d, want the one interrupted execution", len(recs))
	}
	if len(recs[0].Payload) == 0 {
		t.Fatal("the payload was not persisted")
	}
	for _, key := range []string{"token", "attempts", "flags", "tenant"} {
		if recs[0].Metadata[key] == "" {
			t.Errorf("metadata %q was not persisted: %v", key, recs[0].Metadata)
		}
	}

	// The restarted process: a fresh engine on the same store.
	var (
		mu                sync.Mutex
		gotOrder          persistOrder
		gotOrderOK        bool
		gotAny            any
		gotWrongTypeOK    bool
		gotToken, gotTen  any
		gotAttempts       any
		gotFlags          any
		stepsAfterResumed int
	)
	engine := hardEngine(Config{Store: store})
	def := build(func(c *Context) {
		mu.Lock()
		defer mu.Unlock()
		stepsAfterResumed++
		gotOrder, gotOrderOK = Payload[persistOrder](c)
		gotAny, _ = Payload[any](c)
		_, gotWrongTypeOK = Payload[int](c)
		gotToken, _ = c.Get("token")
		gotAttempts, _ = c.Get("attempts")
		gotFlags, _ = c.Get("flags")
		gotTen, _ = c.Get("tenant")
	})
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	if n, err := engine.Resume(context.Background()); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v; want 1, nil", n, err)
	}
	if err := engine.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if stepsAfterResumed != 1 {
		t.Fatalf("the resumed step ran %d times, want 1 (and the completed step not at all)", stepsAfterResumed)
	}
	if !gotOrderOK || gotOrder != (persistOrder{ID: "o-1", Total: 12.5, Express: true}) {
		t.Fatalf("Payload[persistOrder] after resume = %+v, %v", gotOrder, gotOrderOK)
	}
	if m, ok := gotAny.(map[string]any); !ok || m["ID"] != "o-1" {
		t.Fatalf("Payload[any] after resume = %#v", gotAny)
	}
	if gotWrongTypeOK {
		t.Error("Payload[int] succeeded for an object payload")
	}
	if gotToken != "tok-1" || gotTen != "acme" {
		t.Errorf("string metadata after resume: token=%v tenant=%v", gotToken, gotTen)
	}
	if gotAttempts != float64(3) {
		t.Errorf("a number comes back as float64 under the JSON codec, got %#v", gotAttempts)
	}
	if m, ok := gotFlags.(map[string]any); !ok || m["vip"] != true {
		t.Errorf("structured metadata after resume = %#v", gotFlags)
	}

	// Rewriting the record on resume did not erase what it held.
	rec := store.flows[recs[0].ExecutionID]
	if rec.State != StateCompleted {
		t.Fatalf("state = %s, want completed", rec.State)
	}
	if len(rec.Payload) == 0 || rec.Metadata["token"] == "" {
		t.Fatalf("the resumed execution's record lost its payload or metadata: %+v", rec)
	}
}

// TestConditionAfterResumeSeesThePayload: a step's condition used to be evaluated against no payload
// after a resume, so one that read it silently skipped the step it guarded.
func TestConditionAfterResumeSeesThePayload(t *testing.T) {
	store := NewMemoryStore(0)
	var expressRan atomic.Int32
	build := func(resumed bool) *Definition {
		return New("cond-resume").
			Step("first", noopStep).
			Step("die", func(c *Context) error {
				if !resumed {
					<-c.Ctx.Done()
					return c.Ctx.Err()
				}
				return nil
			}, WithDependsOn("first")).
			Step("express", func(*Context) error { expressRan.Add(1); return nil },
				WithDependsOn("die"),
				WithCondition(func(c *Context) bool {
					o, ok := Payload[persistOrder](c)
					return ok && o.Express
				}))
	}
	crash(t, store, build(false), persistOrder{ID: "o-2", Express: true})

	engine := hardEngine(Config{Store: store})
	if err := engine.Register(build(true)); err != nil {
		t.Fatal(err)
	}
	if n, err := engine.Resume(context.Background()); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	_ = engine.Shutdown(context.Background())
	if expressRan.Load() != 1 {
		t.Fatalf("the payload-conditioned step ran %d times after resume, want 1", expressRan.Load())
	}
}

// orderingStore records, whenever a step is saved as completed, what the execution's record held.
type orderingStore struct {
	*MemoryStore
	mu   sync.Mutex
	seen map[string]map[string]string // step -> metadata on the record at that moment
}

func (s *orderingStore) SaveStep(ctx context.Context, rec StepRecord) error {
	if rec.State == StateCompleted {
		cur, err := s.MemoryStore.GetWorkflow(ctx, rec.ExecutionID)
		if err == nil {
			s.mu.Lock()
			if s.seen == nil {
				s.seen = map[string]map[string]string{}
			}
			s.seen[rec.Step] = cur.Metadata
			s.mu.Unlock()
		}
	}
	return s.MemoryStore.SaveStep(ctx, rec)
}

// TestMetadataIsOnTheRecordBeforeTheStepIsMarkedCompleted: a step recorded as completed is never run
// again, so a crash must not be able to leave "done" without what the step computed.
func TestMetadataIsOnTheRecordBeforeTheStepIsMarkedCompleted(t *testing.T) {
	store := &orderingStore{MemoryStore: NewMemoryStore(0)}
	engine := hardEngine(Config{Store: store})
	def := New("order").
		Step("one", func(c *Context) error { c.Set("k1", "v1"); return nil }).
		Step("two", func(c *Context) error { c.Set("k2", "v2"); return nil }, WithDependsOn("one"))
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	if res, err := engine.Run(context.Background(), "order", nil); err != nil || res.State != StateCompleted {
		t.Fatalf("Run: %v (%s)", err, res.State)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.seen["one"]["k1"] == "" {
		t.Errorf("when step one was recorded as completed the record held %v, want k1", store.seen["one"])
	}
	if store.seen["two"]["k2"] == "" || store.seen["two"]["k1"] == "" {
		t.Errorf("when step two was recorded as completed the record held %v, want k1 and k2", store.seen["two"])
	}
}

// TestParallelStepsMetadataIsAllPersisted: steps in one level set values at the same time; the last
// write must not be a stale snapshot.
func TestParallelStepsMetadataIsAllPersisted(t *testing.T) {
	store := NewMemoryStore(0)
	engine := hardEngine(Config{Store: store, MaxWorkers: 8})
	def := New("par").Step("root", noopStep)
	for _, k := range []string{"a", "b", "c", "d"} {
		def.Step(k, func(c *Context) error { c.Set("key-"+k, k); return nil }, WithDependsOn("root"))
	}
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	res, err := engine.Run(context.Background(), "par", nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := store.GetWorkflow(context.Background(), res.ExecutionID)
	for _, k := range []string{"a", "b", "c", "d"} {
		if rec.Metadata["key-"+k] == "" {
			t.Fatalf("metadata %q missing from the record: %v", "key-"+k, rec.Metadata)
		}
	}
}

// countingStore counts the writes the engine makes to the execution record.
type countingStore struct {
	*MemoryStore
	updates atomic.Int32
}

func (s *countingStore) UpdateWorkflow(ctx context.Context, rec WorkflowRecord) error {
	s.updates.Add(1)
	return s.MemoryStore.UpdateWorkflow(ctx, rec)
}

// TestMetadataCostsNothingUnlessAStepSetsIt: persisting metadata must not add a write per step to a
// workflow that does not use it.
func TestMetadataCostsNothingUnlessAStepSetsIt(t *testing.T) {
	run := func(set bool) int32 {
		store := &countingStore{MemoryStore: NewMemoryStore(0)}
		engine := hardEngine(Config{Store: store})
		def := New("cost").
			Step("a", func(c *Context) error {
				if set {
					c.Set("k", "v")
				}
				return nil
			}).
			Step("b", noopStep, WithDependsOn("a")).
			Step("c", noopStep, WithDependsOn("b")).
			Step("d", noopStep, WithDependsOn("c"))
		if err := engine.Register(def); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Run(context.Background(), "cost", nil); err != nil {
			t.Fatal(err)
		}
		return store.updates.Load()
	}
	without, with := run(false), run(true)
	if with != without+1 {
		t.Fatalf("record writes: %d without Set, %d with one Set — want exactly one more", without, with)
	}
}

// xorCodec stores everything obscured, so a test can tell the codec was used on the way in and out.
type xorCodec struct{ calls atomic.Int32 }

func (c *xorCodec) Encode(v any) ([]byte, error) {
	c.calls.Add(1)
	b, err := JSONCodec{}.Encode(v)
	if err != nil {
		return nil, err
	}
	out := append([]byte("enc:"), b...)
	for i := 4; i < len(out); i++ {
		out[i] ^= 0x5a
	}
	return out, nil
}

func (c *xorCodec) Decode(data []byte, into any) error {
	if !bytes.HasPrefix(data, []byte("enc:")) {
		return errors.New("not encoded by this codec")
	}
	b := append([]byte(nil), data[4:]...)
	for i := range b {
		b[i] ^= 0x5a
	}
	return JSONCodec{}.Decode(b, into)
}

// TestPayloadCodecIsUsedForPayloadAndMetadata: what reaches the store is whatever the codec made of
// it — the hook an application uses to keep secrets out of the store in the clear — and a resumed
// execution gets it back through the same codec.
func TestPayloadCodecIsUsedForPayloadAndMetadata(t *testing.T) {
	store := NewMemoryStore(0)
	codec := &xorCodec{}
	mk := func(resumed bool, seen *persistOrder) *Definition {
		return New("coded").
			Step("first", func(c *Context) error { c.Set("secret", "hunter2"); return nil }).
			Step("die", func(c *Context) error {
				if !resumed {
					<-c.Ctx.Done()
					return c.Ctx.Err()
				}
				if o, ok := Payload[persistOrder](c); ok {
					*seen = o
				}
				if v, _ := c.Get("secret"); v != "hunter2" {
					t.Errorf("metadata through the codec = %v", v)
				}
				return nil
			}, WithDependsOn("first"))
	}

	engine1 := hardEngine(Config{Store: dropTerminalStore{store}, PayloadCodec: codec})
	if err := engine1.Register(mk(false, nil)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = engine1.Run(ctx, "coded", persistOrder{ID: "secret-order"}) }()
	waitFor(t, func() bool {
		recs, _ := store.PendingWorkflows(context.Background())
		if len(recs) != 1 {
			return false
		}
		steps, _ := store.ListSteps(context.Background(), recs[0].ExecutionID)
		for _, s := range steps {
			if s.Step == "die" && s.State == StateRunning {
				return true
			}
		}
		return false
	})
	cancel()
	<-done

	recs, _ := store.PendingWorkflows(context.Background())
	rec := recs[0]
	if !bytes.HasPrefix(rec.Payload, []byte("enc:")) || bytes.Contains(rec.Payload, []byte("secret-order")) {
		t.Fatalf("the stored payload is not the codec's output: %q", rec.Payload)
	}
	if v := rec.Metadata["secret"]; !strings.HasPrefix(v, "enc:") || strings.Contains(v, "hunter2") {
		t.Fatalf("the stored metadata is not the codec's output: %q", v)
	}

	var seen persistOrder
	engine2 := hardEngine(Config{Store: store, PayloadCodec: codec})
	if err := engine2.Register(mk(true, &seen)); err != nil {
		t.Fatal(err)
	}
	if n, err := engine2.Resume(context.Background()); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	_ = engine2.Shutdown(context.Background())
	if seen.ID != "secret-order" {
		t.Fatalf("payload through the codec after resume = %+v", seen)
	}
}

// TestUnencodablePayloadDoesNotStopTheExecution: a payload the codec cannot write is reported, not
// fatal — the execution has it in memory and carries on.
func TestUnencodablePayloadDoesNotStopTheExecution(t *testing.T) {
	var mu sync.Mutex
	var ops []string
	store := NewMemoryStore(0)
	engine := hardEngine(Config{Store: store, OnStoreError: func(op, id string, err error) {
		mu.Lock()
		ops = append(ops, op)
		mu.Unlock()
	}})
	var gotChan bool
	def := New("unencodable").Step("s", func(c *Context) error {
		p, ok := Payload[struct{ C chan int }](c)
		gotChan = ok && p.C != nil
		c.Set("fn", func() {}) // cannot be encoded either
		return nil
	})
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	res, err := engine.Run(context.Background(), "unencodable", struct{ C chan int }{C: make(chan int)})
	if err != nil || res.State != StateCompleted {
		t.Fatalf("Run: %v (%s)", err, res.State)
	}
	if !gotChan {
		t.Error("the in-memory payload was lost")
	}
	rec, _ := store.GetWorkflow(context.Background(), res.ExecutionID)
	if len(rec.Payload) != 0 {
		t.Errorf("an unencodable payload was persisted: %q", rec.Payload)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(ops, ",")
	if !strings.Contains(joined, "encode-payload") || !strings.Contains(joined, "encode-metadata") {
		t.Fatalf("OnStoreError saw %q, want encode-payload and encode-metadata", joined)
	}
}

type nothingCodec struct{}

func (nothingCodec) Encode(any) ([]byte, error) { return nil, nil }
func (nothingCodec) Decode([]byte, any) error   { return errors.New("never called") }

// TestCodecReturningNothingPersistsNothing is the opt-out: an application that must not write
// payloads to the store says so in its codec.
func TestCodecReturningNothingPersistsNothing(t *testing.T) {
	store := NewMemoryStore(0)
	engine := hardEngine(Config{Store: store, PayloadCodec: nothingCodec{}})
	def := New("nothing").Step("s", func(c *Context) error { c.Set("k", "v"); return nil })
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	res, err := engine.Run(context.Background(), "nothing", persistOrder{ID: "x"}, WithMetadata(map[string]any{"m": 1}))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := store.GetWorkflow(context.Background(), res.ExecutionID)
	if len(rec.Payload) != 0 || len(rec.Metadata) != 0 {
		t.Fatalf("the record holds %q / %v although the codec persists nothing", rec.Payload, rec.Metadata)
	}
}

type panickyCodec struct{}

func (panickyCodec) Encode(any) ([]byte, error) { panic("codec bug") }
func (panickyCodec) Decode([]byte, any) error   { panic("codec bug") }

// TestPanickingCodecIsContained: the codec is application code on the execution's path.
func TestPanickingCodecIsContained(t *testing.T) {
	engine := hardEngine(Config{PayloadCodec: panickyCodec{}})
	def := New("panicky").Step("s", func(c *Context) error { c.Set("k", "v"); return nil })
	if err := engine.Register(def); err != nil {
		t.Fatal(err)
	}
	res, err := engine.Run(context.Background(), "panicky", persistOrder{})
	if err != nil || res.State != StateCompleted {
		t.Fatalf("Run: %v (%s)", err, res.State)
	}
}

// ─── the bounds the application must choose ────────────────────────────────

// TestEngineRequiresAnExplicitStore: the engine used to make a MemoryStore for itself, so how much
// history it kept was a decision nobody made.
func TestEngineRequiresAnExplicitStore(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewEngine without a Store did not panic")
		}
		msg, _ := r.(string)
		if !strings.Contains(msg, "Config.Store") || !strings.Contains(msg, "NewMemoryStore") {
			t.Fatalf("the panic does not say what to do: %v", r)
		}
	}()
	NewEngine(Config{Bus: events.New()})
}

// TestTriggerBoundIsPerWorkflowAndZeroMeansUnlimited covers both ends of the required argument.
func TestTriggerBoundIsPerWorkflowAndZeroMeansUnlimited(t *testing.T) {
	bus := events.New()
	engine := hardEngine(Config{Bus: bus, MaxWorkers: 16})

	block := make(chan struct{})
	var started atomic.Int32
	step := func(*Context) error { started.Add(1); <-block; return nil }

	bounded := New("bounded").Step("s", step)
	OnType[hardPing](bounded, 1)
	unbounded := New("unbounded").Step("s", step)
	OnType[hardPing](unbounded, 0)
	for _, d := range []*Definition{bounded, unbounded} {
		if err := engine.Register(d); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 6; i++ {
		_ = events.EmitBus(bus, hardPing{})
	}
	// Six events: the unbounded workflow ran all six, the bounded one only the first.
	waitFor(t, func() bool { return started.Load() == 7 })
	if got := engine.triggerDropped.Load(); got != 5 {
		t.Fatalf("dropped = %d, want 5 (the bounded workflow refused five of six)", got)
	}
	close(block)
	_ = engine.Shutdown(context.Background())
}
