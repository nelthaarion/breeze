package observability

import "sync"

// ringBuffer is a fixed-capacity, thread-safe buffer of ordered values.
//
// It mirrors the shape the dashboard already uses for requests and logs:
// append-only, oldest entry evicted at capacity, and a snapshot that
// returns a copy in insertion order. A mutex rather than a lock-free
// scheme keeps it trivially correct, and the contention is low because
// reads happen on the dashboard's broadcast tick rather than per signal.
type ringBuffer[T any] struct {
	mu       sync.Mutex
	entries  []T
	head     int // index of the oldest entry
	count    int // number of valid entries
	capacity int
}

func newRingBuffer[T any](capacity int) *ringBuffer[T] {
	if capacity < 1 {
		capacity = 1
	}
	return &ringBuffer[T]{
		entries:  make([]T, capacity),
		capacity: capacity,
	}
}

// Push appends v, evicting the oldest entry if the buffer is full.
func (r *ringBuffer[T]) Push(v T) {
	r.mu.Lock()
	if r.count < r.capacity {
		r.entries[(r.head+r.count)%r.capacity] = v
		r.count++
	} else {
		r.entries[r.head] = v
		r.head = (r.head + 1) % r.capacity
	}
	r.mu.Unlock()
}

// Snapshot returns a copy of all entries in insertion order (oldest
// first).
func (r *ringBuffer[T]) Snapshot() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]T, r.count)
	for i := 0; i < r.count; i++ {
		out[i] = r.entries[(r.head+i)%r.capacity]
	}
	return out
}

// Count returns how many entries satisfy match, without copying the buffer.
//
// match runs under the buffer's lock, so it must be a cheap predicate and must not
// call back into the collector. The copy it saves is the point: a rate or a lookup
// that took a Snapshot first allocated the whole buffer to read a few fields of it.
func (r *ringBuffer[T]) Count(match func(*T) bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for i := 0; i < r.count; i++ {
		if match(&r.entries[(r.head+i)%r.capacity]) {
			n++
		}
	}
	return n
}

// Oldest returns the oldest retained entry, without copying the buffer.
func (r *ringBuffer[T]) Oldest() (T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == 0 {
		var zero T
		return zero, false
	}
	return r.entries[r.head], true
}

// FindLast returns the newest entry satisfying match, without copying the buffer.
// The same rules as [ringBuffer.Count] apply to match.
func (r *ringBuffer[T]) FindLast(match func(*T) bool) (T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := r.count - 1; i >= 0; i-- {
		if e := &r.entries[(r.head+i)%r.capacity]; match(e) {
			return *e, true
		}
	}
	var zero T
	return zero, false
}

// Len returns the current number of entries.
func (r *ringBuffer[T]) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// Cap returns the buffer's fixed capacity.
func (r *ringBuffer[T]) Cap() int { return r.capacity }

// Clear removes all entries.
func (r *ringBuffer[T]) Clear() {
	r.mu.Lock()
	r.head = 0
	r.count = 0
	r.mu.Unlock()
}
