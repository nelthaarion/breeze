# Breeze Workflow

Durable orchestration for the Breeze Framework: multi-step business
processes with retries, timeouts, parallelism, rollback and crash
recovery — in-process, with no broker and no required database.

```go
def := workflow.New("order-processing").
    Step("validate", ValidateOrder).
    Step("charge", ChargeCard, workflow.WithCompensation(RefundCard)).
    Step("ship", CreateShipment)

engine := workflow.NewEngine(workflow.Config{Store: workflow.NewMemoryStore(1000)})
engine.Register(def)

res, err := engine.Run(ctx, "order-processing", order)
```

If `ship` fails, `RefundCard` runs automatically. That is the whole
idea: the failure path is declared next to the work, not scattered
through error handling.

---

## Why this exists

A step that charges a card and a step that ships a parcel are not the
same kind of failure. One must be undone, the other retried. Written by
hand, that logic becomes nested `if err != nil` blocks with rollback
code that is only exercised in production, at the worst possible moment.

This package makes the failure path declarative, testable and observable.

---

## Core concepts

### Steps and ordering

A step with no declared dependency runs after the one before it, so the
common case is sequential with no ceremony. Declaring dependencies opts
into a DAG:

```go
workflow.New("checkout").
    Step("validate", Validate).
    Step("charge", Charge,  workflow.WithDependsOn("validate")).
    Step("reserve", Reserve, workflow.WithDependsOn("validate")).
    Step("ship", Ship,       workflow.WithDependsOn("charge", "reserve"))
```

`charge` and `reserve` run concurrently; `ship` waits for both. The
graph is validated at registration: cycles, duplicate names, unknown
dependencies and nil handlers are rejected before anything runs.

### Passing data between steps

The payload is typed, and metadata is shared for everything computed
along the way:

```go
func Charge(ctx *workflow.Context) error {
    order, ok := workflow.Payload[Order](ctx)
    if !ok {
        return workflow.NonRetryable(errors.New("bad payload"))
    }
    id, err := billing.Charge(ctx.Ctx, order.Total)
    if err != nil {
        return err
    }
    ctx.Set("charge_id", id) // visible to every later step
    return nil
}
```

### Retries

```go
workflow.WithRetry(workflow.RetryPolicy{
    MaxAttempts:  5,
    Backoff:      workflow.BackoffExponential,
    InitialDelay: 500 * time.Millisecond,
    MaxDelay:     30 * time.Second,
    Jitter:       0.2,
})
```

Jitter is not decoration. When a dependency fails, every in-flight
execution fails at nearly the same instant; without jitter they all
retry at the same instant too, reproducing the spike that caused the
outage. Retries stop early for errors wrapped in `NonRetryable`, which
preserves the original error's identity:

```go
err := workflow.NonRetryable(ErrCardDeclined)
errors.Is(err, ErrCardDeclined)          // true
errors.Is(err, workflow.ErrNonRetryable) // true
```

### Compensation (Saga)

Rollback runs in reverse order over the steps that actually succeeded:

```go
Step("reserve", Reserve, workflow.WithCompensation(Release)).
Step("charge",  Charge,  workflow.WithCompensation(Refund)).
Step("ship",    Ship)
```

`ship` fails → `Refund`, then `Release`. A compensation handler that
itself fails does not stop the others: the remaining side effects still
need undoing, and stopping would leave strictly more damage behind. It
emits `WorkflowCompensationFailed`, which is a page-someone event.

### Timeouts and cancellation

`WithTimeout` bounds one attempt; `Definition.Timeout` bounds the whole
execution. Both cancel through `ctx.Ctx`, so a step that respects its
context stops promptly. Retry backoff is cancellable too: when the
context ends, a step waiting between attempts stops waiting. A step
queued behind `MaxWorkers` gives up when its context ends as well.

`Engine.Shutdown` does not cancel executions that are running — it stops
accepting new ones and waits for them, up to `ShutdownTimeout`. A step in
the middle of a 30-second backoff therefore holds shutdown for up to that
long; cancel the context you passed to `Run` if it has to stop sooner.

### Event triggers

```go
def := workflow.New("welcome").Step("email", SendWelcomeEmail)
workflow.OnType[UserRegistered](def, 100) // at most 100 in flight; 0 = unlimited
engine.Register(def)
```

Emitting `UserRegistered` now starts the workflow, asynchronously, with
the event as the payload. The emitter never blocks on it.

### Durability

```go
engine := workflow.NewEngine(workflow.Config{Store: myStore})
n, err := engine.Resume(ctx) // continue what a crash interrupted
```

`Resume` replays interrupted executions and **does not re-run steps
that already completed**. An execution the engine is already running is
skipped, so calling `Resume` while work is in flight — or twice — does
not start a second copy. `Store` is a nine-method interface with no
driver or ORM behind it; `NewMemoryStore(n)` is the in-memory one, and
the engine will not start without a store: `Config.Store` is required.

**A resumed execution has its payload and metadata.** They are persisted
with it — the payload when the execution starts, the metadata (what steps
`ctx.Set`) when a step completes, before that step is recorded as done — and
`workflow.Payload[T](ctx)` decodes the payload into whatever type the step
asks for. Metadata values come back in JSON's generic form (a number is a
`float64`). A value the codec cannot encode, such as a channel, is not
persisted and is reported through `Config.OnStoreError`.

**What is persisted is persisted in the clear.** The payload is usually the
event that started the workflow and metadata is whatever steps choose to
share, so either can hold a token or a card number. Pass a
`Config.PayloadCodec` that encrypts or redacts if the store should not see
them; a codec that returns no bytes persists nothing.

**The bounds are yours to choose.** `NewMemoryStore(n)` keeps the `n` most
recently finished executions (steps and idempotency keys included) and forgets
older ones, so a long-running process does not grow without bound; `0` keeps
them all. There is no default, because a number picked for you is a decision
nobody made. Executions that have not finished are never dropped. A durable
store has its own retention policy.

Store errors the engine cannot act on — a failed `UpdateWorkflow` or
`SaveStep` — do not abort the execution, but they are no longer silent:
they are counted (`store_errors` in the diagnostic probe) and passed to
`Config.OnStoreError`.

### Idempotency

```go
engine.Run(ctx, "order-processing", order,
    workflow.WithIdempotencyKey(order.ID))
```

The second call with the same key returns the first execution's outcome
instead of running again — which is what makes at-least-once event
delivery safe. Two calls with the same key at the same moment run once:
the one that arrives second gets the first's `ExecutionID` back (state
`running`) rather than starting its own.

Across several processes sharing one database, "once" is only as strong as
the store. `CreateWorkflow` must refuse a second record for a key that is
already held, by returning an error that wraps `ErrWorkflowAlreadyExist`;
`MemoryStore` does, and the engine then returns the winner. A store that
does not enforce it keeps the guarantee within one process. If the key
lookup itself fails, the engine runs the workflow anyway — a duplicate is
recoverable, a dropped execution is not — and counts the failure.

---

## Performance

`go test -bench=Run`, Intel i5-11400F, Go 1.25, `MemoryStore`,
observability disabled:

| Benchmark | ns/op | B/op | allocs/op |
|---|---|---|---|
| 1 step | 5,477 | 1,752 | 24 |
| 10 steps | 41,992 | 10,846 | 89 |
| 50 steps | 164,597 | 46,661 | 337 |
| 10 parallel steps | 35,636 | 11,188 | 86 |
| concurrent (4 cores) | 4,475 | 2,491 | 32 |

Roughly 3–4 µs per step, dominated by persistence calls and event
publication rather than orchestration. Throughput improves under
concurrency because executions overlap on the bounded worker pool.
For context, a step that does anything real — a query, an HTTP call —
costs hundreds of microseconds to milliseconds, so orchestration
overhead is not the thing to optimise.

Design choices behind those numbers:

- The DAG is topologically sorted **once**, at registration. Dispatch
  walks a precomputed plan.
- Definitions are immutable once registered, so execution reads them
  without a lock.
- No lock is ever held while user code runs.
- `MaxWorkers` bounds step concurrency across all executions, so a
  fan-out cannot spawn unbounded goroutines.
- The last argument of `workflow.On` / `OnType` bounds how many executions
  that trigger may have in flight. Each trigger runs on its own goroutine so
  the emitter never waits; without a bound a burst of events outpacing the
  workflow would grow the process until it died. Past the bound, triggers
  are dropped and counted as `triggers_dropped` in the diagnostic probe. It
  is required, not defaulted: `0` means unlimited, and picking a number is up
  to whoever knows the workflow.

---

## Observability

Every execution publishes framework events (`WorkflowStarted`,
`WorkflowStepFailed`, `WorkflowCompensationStarted`, …) and one
observability signal carrying each step as a span. The dashboard renders
finished workflows through the same pipeline as HTTP requests and event
dispatches, with no workflow-specific code.

```go
events.On(events.WorkflowFailed{}, func(_ *events.Context, e events.WorkflowFailed) error {
    alert.Page("workflow %s failed at step %s: %s", e.Workflow, e.Step, e.Err)
    return nil
})
```

### Watching an execution in flight

The observability signal is written when an execution *ends*, so it can
only ever describe history. A long workflow — one that retries with
backoff, or waits on a slow third party — is exactly the one you want to
look at while it is still running, and that is the case the signal
cannot serve.

The dashboard therefore also assembles a live view from the step events
as they arrive. It appears under `live` in the `/events` API payload and
needs no configuration: attaching the dashboard to a bus is enough.

```json
{
  "execution_id": "…", "workflow": "checkout", "trigger": "http",
  "steps": [
    {"name": "reserve", "state": "done",      "duration_ms": 12.4},
    {"name": "charge",  "state": "retrying",  "attempt": 2, "error": "timeout"},
    {"name": "ship",    "state": "pending"}
  ]
}
```

Every step of the plan is present from the first frame, so the whole
chain is visible immediately rather than materialising one node at a
time. A step is `pending`, `running`, `done`, `failed`, `retrying` or
`compensated`.

Two of those states carry a distinction worth stating, because getting
them wrong reports an outcome that is not true yet:

- A failure that will be retried is **`retrying`**, not `failed`. The
  step has no verdict until its last attempt.
- After a successful rollback, steps that had completed become
  **`compensated`** rather than staying `done` — the work was undone,
  and showing it green would claim an effect that no longer holds.

In-flight state is deliberately kept out of the observability ring
buffer, where a half-finished execution would masquerade as history.
Tracking is bounded (64 executions, finished ones evicted first) and
finished executions are swept ~30s after they end, so the final frame
reaches the browser and is then released.

---

## Best practices

**Make steps idempotent.** A step can run twice: retries, resumes and
at-least-once triggers all cause it. Key external calls on
`ctx.ExecutionID()` plus the step name.

**Mark permanent failures.** A declined card will be declined five
times. `NonRetryable` turns five doomed attempts into one.

**Compensate anything with an external side effect.** If a step charges
money, sends mail or provisions a resource, give it a compensation
handler. If it only writes to your own database inside a transaction,
you may not need one.

**Respect the context.** A step that ignores `ctx.Ctx` cannot be
cancelled or timed out: the engine calls it directly and has no way to
stop it, so it waits for the step to return.

**Keep payloads small.** The payload is carried in memory for the whole
execution and persisted with it, so a 2 MB struct is written to the store
and read back on every resume: pass an ID the steps can re-fetch from.

---

## Error reference

| Error | Meaning |
|---|---|
| `ErrWorkflowNotFound` | No workflow registered under that name |
| `ErrDuplicateWorkflow` | Name already registered |
| `ErrInvalidWorkflow` | Definition rejected by validation |
| `ErrWorkflowCycle` | Dependencies form a cycle |
| `ErrDuplicateStep` / `ErrUnknownDependency` | Bad step graph |
| `ErrStepTimeout` / `ErrWorkflowTimeout` | Deadline exceeded |
| `ErrWorkflowCancelled` | Context cancelled |
| `ErrStepPanicked` | Step panicked; recovered and converted |
| `ErrNonRetryable` | Failure marked final |
| `ErrEngineClosed` | Engine is shut down |
| `ErrPersistenceFailure` | Store returned an error |

Failures are wrapped in `*StepError` (workflow, step, attempt) and
validation problems in `*ValidationError`, both reachable with
`errors.As`.

---

## Testing workflows

Steps are plain functions — test them directly. For the orchestration
itself, run the engine with a `MemoryStore` and assert on `Result`:

```go
res, err := engine.Run(context.Background(), "order-processing", order)
if res.State != workflow.StateCompensated {
    t.Fatalf("state = %v", res.State)
}
```

`Result.Steps` reports each step's state, attempt count, duration and
whether it was skipped.
