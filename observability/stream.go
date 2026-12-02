package observability

import (
	"sync"
	"sync/atomic"
)

// subscriberBuffer is how many signals a subscriber may fall behind
// before it starts losing them. It is small on purpose: the dashboard
// coalesces on a broadcast tick anyway, so a deep queue would only serve
// to deliver stale data late.
const subscriberBuffer = 256

// signalStream fans signals out to live subscribers.
//
// The critical property is that publishing never blocks. A subscriber
// that stops reading — a browser tab that froze, a WebSocket that stalled
// — must not be able to apply backpressure to the goroutine that is
// dispatching an event. Signals for a full subscriber are dropped and
// counted instead.
type signalStream struct {
	mu   sync.RWMutex
	subs map[uint64]*subscriber
	seq  atomic.Uint64

	// live mirrors len(subs) so Publish can learn that nobody is listening with one
	// atomic load, before it spends an allocation on a copy nobody will read.
	live atomic.Int32

	dropped atomic.Uint64
	closed  atomic.Bool
}

type subscriber struct {
	ch   chan Signal
	once sync.Once
}

func newSignalStream() *signalStream {
	return &signalStream{subs: make(map[uint64]*subscriber)}
}

// subscribe registers a new listener and returns its channel plus the
// function that removes it. Calling unsubscribe twice is safe.
func (s *signalStream) subscribe() (<-chan Signal, func()) {
	sub := &subscriber{ch: make(chan Signal, subscriberBuffer)}

	// The closed check is made under the lock that close takes to drain the map.
	// Made before it, a subscribe that raced a close could pass the check, lose the
	// lock to close, and then insert itself into the map close had already emptied:
	// a channel nothing would ever close, and a reader blocked on it for good.
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		close(sub.ch)
		return sub.ch, func() {}
	}
	id := s.seq.Add(1)
	s.subs[id] = sub
	s.live.Add(1)
	s.mu.Unlock()

	return sub.ch, func() { s.remove(id) }
}

// remove detaches a subscriber and closes its channel.
func (s *signalStream) remove(id uint64) {
	s.mu.Lock()
	sub := s.subs[id]
	if sub != nil {
		delete(s.subs, id)
		s.live.Add(-1)
	}
	s.mu.Unlock()

	if sub != nil {
		sub.once.Do(func() { close(sub.ch) })
	}
}

// hasSubscribers reports whether anything is listening, without taking the lock.
func (s *signalStream) hasSubscribers() bool { return s.live.Load() > 0 }

// publish delivers sig to every subscriber, skipping any that is full.
func (s *signalStream) publish(sig Signal) {
	if s.closed.Load() {
		return
	}
	s.mu.RLock()
	for _, sub := range s.subs {
		select {
		case sub.ch <- sig:
		default:
			// Subscriber is behind. Dropping is the only option that
			// keeps the emitting goroutine free.
			s.dropped.Add(1)
		}
	}
	s.mu.RUnlock()
}

// close detaches every subscriber and closes their channels.
func (s *signalStream) close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	subs := s.subs
	s.subs = make(map[uint64]*subscriber)
	s.live.Store(0)
	s.mu.Unlock()

	for _, sub := range subs {
		sub.once.Do(func() { close(sub.ch) })
	}
}

// count returns the number of live subscribers.
func (s *signalStream) count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs)
}

// Subscribers returns the number of live stream subscribers.
func (c *Collector) Subscribers() int { return c.stream.count() }

// Dropped returns how many signal deliveries were dropped because a
// subscriber could not keep up. A non-zero value means the dashboard is
// showing an incomplete live stream — the stored history in the ring
// buffer is unaffected.
func (c *Collector) Dropped() uint64 { return c.stream.dropped.Load() }
