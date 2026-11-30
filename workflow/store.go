package workflow

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// WorkflowRecord is the durable state of one execution.
type WorkflowRecord struct {
	ExecutionID    string            `json:"execution_id"`
	Workflow       string            `json:"workflow"`
	Version        int               `json:"version"`
	State          State             `json:"state"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	CorrelationID  string            `json:"correlation_id,omitempty"`
	Payload        []byte            `json:"payload,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Err            string            `json:"error,omitempty"`
	StartedAt      time.Time         `json:"started_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	FinishedAt     time.Time         `json:"finished_at,omitempty"`
}

// StepRecord is the durable state of one step within an execution.
type StepRecord struct {
	ExecutionID string    `json:"execution_id"`
	Step        string    `json:"step"`
	State       State     `json:"state"`
	Attempt     int       `json:"attempt"`
	Err         string    `json:"error,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
	Compensated bool      `json:"compensated,omitempty"`
}

// Store persists workflow state so an execution can outlive the process
// that started it.
//
// It is an interface, and deliberately a small one, because Breeze does
// not choose a database for you: BreezeORM, database/sql, GORM, Ent,
// Bun or none at all are all valid, and none of them is imported here.
//
// Implementations must be safe for concurrent use. The engine never
// holds a lock across a call into a Store, so an implementation is free
// to block on I/O.
type Store interface {
	// CreateWorkflow persists a new execution. It must return an error
	// wrapping [ErrWorkflowAlreadyExist] when the ExecutionID is taken.
	//
	// It should return the same error when rec carries an IdempotencyKey that
	// another execution of the same workflow already holds. The engine looks a
	// key up before it creates an execution, but two starts in different
	// processes can both find nothing; only the store, which sees both inserts,
	// can make exactly one of them win. The engine treats the error as "someone
	// else has it" and returns that execution. A store that does not enforce
	// this keeps idempotency within one process, not across several.
	CreateWorkflow(ctx context.Context, rec WorkflowRecord) error

	// GetWorkflow returns an execution, or an error wrapping
	// [ErrWorkflowNotFound].
	GetWorkflow(ctx context.Context, executionID string) (WorkflowRecord, error)

	// UpdateWorkflow overwrites an existing execution.
	UpdateWorkflow(ctx context.Context, rec WorkflowRecord) error

	// DeleteWorkflow removes an execution and its steps.
	DeleteWorkflow(ctx context.Context, executionID string) error

	// SaveStep inserts or overwrites one step's state.
	SaveStep(ctx context.Context, rec StepRecord) error

	// GetStep returns one step, or an error wrapping
	// [ErrWorkflowNotFound].
	GetStep(ctx context.Context, executionID, step string) (StepRecord, error)

	// ListSteps returns every persisted step of an execution.
	ListSteps(ctx context.Context, executionID string) ([]StepRecord, error)

	// PendingWorkflows returns the executions that were not in a
	// terminal state when the process stopped, so [Engine.Resume] can
	// continue them.
	PendingWorkflows(ctx context.Context) ([]WorkflowRecord, error)

	// FindByIdempotencyKey returns the existing execution for a key,
	// which is what makes a repeated trigger a no-op.
	FindByIdempotencyKey(ctx context.Context, workflow, key string) (WorkflowRecord, bool, error)
}

// MemoryStore keeps workflow state in memory.
//
// It is enough for development, tests and workflows that do not need to survive a
// restart. Its durability is process-scoped: [Engine.Resume] will recover executions
// interrupted by an engine restart, but nothing survives the process exiting.
//
// # The bound is yours to choose
//
// A finished execution is kept — with its steps, its payload and its idempotency
// key — so a repeated start can be answered and a dashboard can read it back.
// Keeping every one for the life of the process is a memory leak for a service that
// triggers a workflow per request or per event, and a bound that is chosen for you
// is a decision nobody made. So [NewMemoryStore] has no default: it asks for the
// number of finished executions to keep, and forgets the oldest beyond it, with their
// steps and idempotency keys. Zero (or less) keeps them all, which is unbounded.
// Executions that have not finished are never dropped. An idempotency key is
// forgotten together with its execution, after which the same key starts a new one.
type MemoryStore struct {
	mu          sync.RWMutex
	flows       map[string]WorkflowRecord
	steps       map[string]map[string]StepRecord
	idempotency map[string]string
	pending     map[string]struct{}

	// maxFinished bounds the finished executions kept; zero or less is unbounded.
	maxFinished int
	// finished lists finished execution ids, oldest first, and finishedSet is the
	// same collection for membership tests. An id can linger in the slice after
	// its execution was deleted; eviction skips those and compaction drops them.
	finished    []string
	finishedSet map[string]struct{}
}

// NewMemoryStore returns an empty in-memory store that keeps the maxFinished most
// recently finished executions. The argument is required on purpose — see
// [MemoryStore]. Zero or a negative number means unlimited: every finished execution
// is kept for the life of the process.
func NewMemoryStore(maxFinished int) *MemoryStore {
	return &MemoryStore{
		flows:       make(map[string]WorkflowRecord),
		steps:       make(map[string]map[string]StepRecord),
		idempotency: make(map[string]string),
		pending:     make(map[string]struct{}),
		maxFinished: maxFinished,
		finishedSet: make(map[string]struct{}),
	}
}

// noteFinishedLocked records that id reached a terminal state and evicts the
// oldest finished executions beyond the bound. The caller must hold m.mu.
func (m *MemoryStore) noteFinishedLocked(id string) {
	if m.maxFinished <= 0 {
		return
	}
	if _, done := m.finishedSet[id]; done {
		return
	}
	m.finishedSet[id] = struct{}{}
	m.finished = append(m.finished, id)

	for len(m.finishedSet) > m.maxFinished && len(m.finished) > 0 {
		oldest := m.finished[0]
		m.finished[0] = ""
		m.finished = m.finished[1:]
		if _, live := m.finishedSet[oldest]; !live {
			continue // deleted since, or resurrected: nothing to evict
		}
		m.dropLocked(oldest)
	}

	// Deleting a finished execution by hand leaves its id behind in the queue.
	// Without this a store that is pruned externally and never reaches the bound
	// would grow the queue for ever.
	if n := len(m.finished); n > 64 && n > 2*len(m.finishedSet) {
		live := make([]string, 0, len(m.finishedSet))
		for _, fid := range m.finished {
			if _, ok := m.finishedSet[fid]; ok {
				live = append(live, fid)
			}
		}
		m.finished = live
	}
}

// dropLocked removes an execution and everything stored under it. The caller
// must hold m.mu.
func (m *MemoryStore) dropLocked(id string) {
	if rec, ok := m.flows[id]; ok && rec.IdempotencyKey != "" {
		k := workflowIdempotencyKey(rec.Workflow, rec.IdempotencyKey)
		// Only if the key is still this execution's.
		if m.idempotency[k] == id {
			delete(m.idempotency, k)
		}
	}
	delete(m.flows, id)
	delete(m.steps, id)
	delete(m.pending, id)
	delete(m.finishedSet, id)
}

// cloneWorkflow copies a record and its maps and slices, so neither
// side can mutate the other's state through a retained reference.
func cloneWorkflow(r WorkflowRecord) WorkflowRecord {
	if r.Metadata != nil {
		m := make(map[string]string, len(r.Metadata))
		for k, v := range r.Metadata {
			m[k] = v
		}
		r.Metadata = m
	}
	if r.Payload != nil {
		r.Payload = append([]byte(nil), r.Payload...)
	}
	return r
}

func (m *MemoryStore) CreateWorkflow(_ context.Context, rec WorkflowRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.flows[rec.ExecutionID]; exists {
		return fmt.Errorf("%w: %s", ErrWorkflowAlreadyExist, rec.ExecutionID)
	}
	if rec.IdempotencyKey != "" {
		// The engine looks the key up first, but that read and this write are two
		// steps; two starts can both miss. Refusing the second here is what makes
		// "at most one execution per key" true instead of likely.
		k := workflowIdempotencyKey(rec.Workflow, rec.IdempotencyKey)
		if holder, taken := m.idempotency[k]; taken {
			if _, live := m.flows[holder]; live {
				return fmt.Errorf("%w: idempotency key %q is held by %s", ErrWorkflowAlreadyExist, rec.IdempotencyKey, holder)
			}
		}
		m.idempotency[k] = rec.ExecutionID
	}
	m.flows[rec.ExecutionID] = cloneWorkflow(rec)
	if rec.State.Terminal() {
		m.noteFinishedLocked(rec.ExecutionID)
	} else {
		m.pending[rec.ExecutionID] = struct{}{}
	}
	return nil
}

func (m *MemoryStore) GetWorkflow(_ context.Context, executionID string) (WorkflowRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.flows[executionID]
	if !ok {
		return WorkflowRecord{}, fmt.Errorf("%w: %s", ErrWorkflowNotFound, executionID)
	}
	return cloneWorkflow(rec), nil
}

func (m *MemoryStore) UpdateWorkflow(_ context.Context, rec WorkflowRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.flows[rec.ExecutionID]; !ok {
		return fmt.Errorf("%w: %s", ErrWorkflowNotFound, rec.ExecutionID)
	}
	old := m.flows[rec.ExecutionID]
	if old.IdempotencyKey != "" {
		delete(m.idempotency, workflowIdempotencyKey(old.Workflow, old.IdempotencyKey))
	}
	m.flows[rec.ExecutionID] = cloneWorkflow(rec)
	if rec.IdempotencyKey != "" {
		m.idempotency[workflowIdempotencyKey(rec.Workflow, rec.IdempotencyKey)] = rec.ExecutionID
	}
	if rec.State.Terminal() {
		delete(m.pending, rec.ExecutionID)
		m.noteFinishedLocked(rec.ExecutionID)
	} else {
		m.pending[rec.ExecutionID] = struct{}{}
		delete(m.finishedSet, rec.ExecutionID)
	}
	return nil
}

func (m *MemoryStore) DeleteWorkflow(_ context.Context, executionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropLocked(executionID)
	return nil
}

func (m *MemoryStore) SaveStep(_ context.Context, rec StepRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	byStep, ok := m.steps[rec.ExecutionID]
	if !ok {
		byStep = make(map[string]StepRecord, 4)
		m.steps[rec.ExecutionID] = byStep
	}
	byStep[rec.Step] = rec
	return nil
}

func (m *MemoryStore) GetStep(_ context.Context, executionID, step string) (StepRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.steps[executionID][step]
	if !ok {
		return StepRecord{}, fmt.Errorf("%w: %s/%s", ErrWorkflowNotFound, executionID, step)
	}
	return rec, nil
}

func (m *MemoryStore) ListSteps(_ context.Context, executionID string) ([]StepRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	byStep := m.steps[executionID]
	out := make([]StepRecord, 0, len(byStep))
	for _, rec := range byStep {
		out = append(out, rec)
	}
	// Map order is random, and a caller listing steps — a dashboard, a test —
	// would see them shuffled on every read. Order by when they started, then by
	// name, so the same state always reads the same way.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].Step < out[j].Step
	})
	return out, nil
}

func (m *MemoryStore) PendingWorkflows(_ context.Context) ([]WorkflowRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkflowRecord, 0, len(m.pending))
	for id := range m.pending {
		if rec, ok := m.flows[id]; ok && !rec.State.Terminal() {
			out = append(out, cloneWorkflow(rec))
		}
	}
	// Oldest first, so Resume picks executions up in the order they were started
	// instead of in whatever order the map happened to iterate.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].ExecutionID < out[j].ExecutionID
	})
	return out, nil
}

func (m *MemoryStore) FindByIdempotencyKey(_ context.Context, workflow, key string) (WorkflowRecord, bool, error) {
	if key == "" {
		return WorkflowRecord{}, false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.idempotency[workflowIdempotencyKey(workflow, key)]
	if !ok {
		return WorkflowRecord{}, false, nil
	}
	rec, ok := m.flows[id]
	if !ok {
		return WorkflowRecord{}, false, nil
	}
	return cloneWorkflow(rec), true, nil
}

func workflowIdempotencyKey(workflow, key string) string {
	return workflow + "\x00" + key
}

// Len returns the number of stored executions.
func (m *MemoryStore) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.flows)
}

// Reset discards everything. It exists for tests.
func (m *MemoryStore) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.flows = make(map[string]WorkflowRecord)
	m.steps = make(map[string]map[string]StepRecord)
	m.idempotency = make(map[string]string)
	m.pending = make(map[string]struct{})
	m.finished = nil
	m.finishedSet = make(map[string]struct{})
}
