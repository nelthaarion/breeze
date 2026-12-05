package contracts

import (
	"sync"
	"time"
)

// Violation is one observed payload/schema mismatch (§9A.3).
type Violation struct {
	TraceID   string `json:"trace_id"`
	SpanID    string `json:"span_id"`
	Caller    string `json:"caller"`
	Callee    string `json:"callee"`
	Route     string `json:"route"`
	Direction string `json:"direction"`
	Path      string `json:"path"`
	Rule      string `json:"rule"`
	Expected  string `json:"expected"`
	Observed  string `json:"observed"`
	Severity  string `json:"severity"`
	Timestamp int64  `json:"timestamp"`
}

type Group struct {
	Violation
	Count     int   `json:"count"`
	FirstSeen int64 `json:"first_seen"`
	LastSeen  int64 `json:"last_seen"`
}

// ViolationStore is a bounded, deduplicating violation ring.
type ViolationStore struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	groups []Group
	byKey  map[violationID]int
	next   int
	full   bool
}

// violationID is what makes two violations "the same problem". A struct rather than a
// joined string, so building the key on every violation allocates nothing.
type violationID struct {
	caller, callee, route, direction, path, rule string
}

func NewViolationStore(max int, window time.Duration) *ViolationStore {
	if max <= 0 {
		max = 1000
	}
	if window <= 0 {
		window = time.Minute
	}
	return &ViolationStore{max: max, window: window, groups: make([]Group, max), byKey: make(map[violationID]int, max)}
}

func violationKey(v Violation) violationID {
	return violationID{v.Caller, v.Callee, v.Route, v.Direction, v.Path, v.Rule}
}

func (s *ViolationStore) Add(v Violation) Group {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := violationKey(v)
	if idx, ok := s.byKey[key]; ok && v.Timestamp-s.groups[idx].LastSeen <= s.window.Nanoseconds() {
		g := &s.groups[idx]
		g.Count++
		g.LastSeen = v.Timestamp
		g.Violation = v
		return *g
	}
	if s.full {
		// Forget the slot's old occupant — but only if the key still points here. When a
		// problem outlasts the dedupe window a second group is opened for it and the key
		// moves to that newer slot; deleting it by key when the older slot is recycled
		// cut the newer group off, and the next occurrence started a count from one.
		old := violationKey(s.groups[s.next].Violation)
		if idx, ok := s.byKey[old]; ok && idx == s.next {
			delete(s.byKey, old)
		}
	}
	g := Group{Violation: v, Count: 1, FirstSeen: v.Timestamp, LastSeen: v.Timestamp}
	s.groups[s.next] = g
	s.byKey[key] = s.next
	s.next++
	if s.next == s.max {
		s.next = 0
		s.full = true
	}
	return g
}

func (s *ViolationStore) Snapshot() []Group {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.next
	if s.full {
		n = s.max
	}
	out := make([]Group, 0, n)
	for i := 0; i < n; i++ {
		idx := i
		if s.full {
			idx = (s.next + i) % s.max
		}
		out = append(out, s.groups[idx])
	}
	return out
}
