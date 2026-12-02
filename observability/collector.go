package observability

import (
	"sync"
	"sync/atomic"
	"time"
)

// Config configures a Collector.
type Config struct {
	// Capacity is the number of Signals retained in the ring buffer.
	// Zero selects the default of 1000. The buffer is bounded by design:
	// a runaway subsystem can flood the dashboard, but it cannot grow the
	// process heap without limit.
	Capacity int

	// Metrics enables per-name statistics. This costs a small map update
	// per signal; disable it for maximum throughput when the dashboard is
	// the only consumer and it computes its own aggregates.
	Metrics bool

	// ErrSink receives failures produced by the observability layer
	// itself, so a bug in an observer can never take down the emitter.
	// When nil, internal errors are dropped.
	ErrSink func(error)
}

// Collector is the hub of the observability layer.
//
// Producers emit Signals through it; the dashboard reads them back
// through Snapshot, Stream, Metrics and Stats. It owns no goroutines —
// nothing is spawned by construction — and every method is safe for
// concurrent use.
type Collector struct {
	cfg Config

	seq atomic.Uint64

	ring *ringBuffer[Signal]

	// totals are the lifetime counters behind Stats. They are atomics, counted for
	// every signal whether or not per-name metrics are on: Stats says it counts
	// every signal a collector has seen, and with the counters under the metrics
	// lock a collector built with Metrics false reported zero for everything while
	// its ring buffer filled.
	totals struct {
		signals, failed, cancelled, async, children, executed atomic.Uint64
	}

	// mu guards metrics. It is taken per signal, and only when Metrics is on; the
	// critical section is one map lookup and a few increments.
	mu      sync.Mutex
	metrics map[nodeKey]*metric

	// index records every (Source, Name) a signal has carried, and the child units
	// seen running under each, so the Events page can answer "what runs, and what
	// runs inside it?".
	idxMu sync.RWMutex
	index map[nodeKey]*indexedNode

	// stream wakes subscribers when a Signal is pushed.
	stream *signalStream

	closed atomic.Bool
}

// NewCollector builds a Collector with the given configuration, applying
// defaults for zero fields.
func NewCollector(cfg Config) *Collector {
	if cfg.Capacity <= 0 {
		cfg.Capacity = 1000
	}
	c := &Collector{
		cfg:     cfg,
		ring:    newRingBuffer[Signal](cfg.Capacity),
		metrics: make(map[nodeKey]*metric),
		index:   make(map[nodeKey]*indexedNode),
		stream:  newSignalStream(),
	}
	// One registry append, at construction. Publish is untouched.
	RegisterDiagnostics(c)
	return c
}

// defaultCollector is the package-level collector used by the top-level
// functions. Creating it lazily keeps the zero import cost at zero.
var defaultCollector struct {
	once sync.Once
	c    *Collector
}

// Default returns the process-wide collector. Applications that want an
// isolated observability domain can construct their own.
func Default() *Collector {
	defaultCollector.once.Do(func() {
		defaultCollector.c = NewCollector(Config{})
	})
	return defaultCollector.c
}

// Publish records one completed signal. It is the only entry point
// producers need, and it never blocks: subscribers are handed a copy on
// their own goroutine.
func (c *Collector) Publish(s Signal) {
	if c.closed.Load() {
		return
	}
	s.ID = c.seq.Add(1)
	normalize(&s)

	c.count(s)

	// One key for both maps. It used to be built twice — a string concatenation
	// each time — which was every allocation Publish made.
	key := keyOf(s.Source, s.Name)
	if c.cfg.Metrics {
		c.observe(key, s)
	}

	c.ring.Push(s)

	c.indexSignal(key, s)

	// The copy is for subscribers, and with none there is nobody to copy for. A
	// collector nothing is streaming from — the common case until someone opens the
	// Events page — no longer allocates a slice and a map per signal to throw away.
	if c.stream.hasSubscribers() {
		c.stream.publish(c.cloneForSubscriber(s))
	}
}

// normalize fills in what a producer may reasonably leave out, so that every
// consumer can rely on it being there.
//
// DurationMS exists "so the browser does not have to convert", which makes it the
// producer's job to set it — and the video handler did not, so every video request
// showed 0 ms on the dashboard and in the MCP tools beside a Duration that was
// right. Deriving it once, here, makes the omission impossible instead of
// something each producer has to remember.
func normalize(s *Signal) {
	if s.DurationMS == 0 && s.Duration > 0 {
		s.DurationMS = ms(s.Duration)
	}
	if s.Time.IsZero() {
		// "When the unit of work started": it ended just now.
		s.Time = time.Now().Add(-s.Duration)
	}
	for i := range s.Spans {
		if s.Spans[i].DurationMS == 0 && s.Spans[i].Duration > 0 {
			// The slice belongs to the producer. Copy before writing into it.
			fixed := make([]Span, len(s.Spans))
			copy(fixed, s.Spans)
			for j := i; j < len(fixed); j++ {
				if fixed[j].DurationMS == 0 && fixed[j].Duration > 0 {
					fixed[j].DurationMS = ms(fixed[j].Duration)
				}
			}
			s.Spans = fixed
			return
		}
	}
}

// count adds a signal to the lifetime totals.
func (c *Collector) count(s Signal) {
	c.totals.signals.Add(1)
	if s.Failed {
		c.totals.failed.Add(1)
	}
	if s.Cancelled {
		c.totals.cancelled.Add(1)
	}
	if s.Async {
		c.totals.async.Add(1)
	}
	if s.Children > 0 {
		c.totals.children.Add(uint64(s.Children))
	}
	if s.Executed > 0 {
		c.totals.executed.Add(uint64(s.Executed))
	}
}

// cloneForSubscriber copies the parts of s that could be mutated by a
// slow subscriber. The slice and map are copied shallowly — a subscriber
// that mutates element contents misbehaves only for itself.
func (c *Collector) cloneForSubscriber(s Signal) Signal {
	out := s
	if len(s.Spans) > 0 {
		out.Spans = append([]Span(nil), s.Spans...)
	}
	if len(s.Attrs) > 0 {
		out.Attrs = make(map[string]string, len(s.Attrs))
		for k, v := range s.Attrs {
			out.Attrs[k] = v
		}
	}
	return out
}

// observe folds a signal into the per-name statistics.
//
// Metrics are keyed by (Source, Name), not by Name alone: two subsystems
// are free to publish the same name — a route and an event may both be
// called "user.created" — and their statistics must not merge.
func (c *Collector) observe(key nodeKey, s Signal) {
	c.mu.Lock()
	m := c.metrics[key]
	if m == nil {
		m = newMetric(s.Name, s.Source)
		c.metrics[key] = m
	}
	m.observe(s)
	c.mu.Unlock()
}

// indexSignal registers the signal's name and the child units seen under it.
//
// There used to be a second map here, ParentID to a count of observed children. It
// was written on every signal that had a parent and read by nothing, and it was
// never pruned: one entry per parent, forever. An application with asynchronous
// listeners adds a parent for every event it emits, so the leak grew with traffic —
// roughly half a megabyte a second at ten thousand events a second. The count it
// held is already carried by Signal.Children.
func (c *Collector) indexSignal(key nodeKey, s Signal) {
	c.idxMu.Lock()
	n := c.index[key]
	if n == nil {
		n = &indexedNode{Source: s.Source, Name: s.Name}
		c.index[key] = n
	}
	n.observe(s)
	c.idxMu.Unlock()
}

// Close stops the collector. Subscribers stop receiving signals, and
// further Publish calls are no-ops.
func (c *Collector) Close() {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}
	c.stream.close()
}

// Config returns the effective configuration.
func (c *Collector) Config() Config { return c.cfg }

// ─── Reader API ──────────────────────────────────────────────────────────

// Snapshot returns a copy of the retained signals, oldest first.
func (c *Collector) Snapshot() []Signal { return c.ring.Snapshot() }

// Len returns the number of retained signals.
func (c *Collector) Len() int { return c.ring.Len() }

// Metrics returns a snapshot of the per-name statistics.
func (c *Collector) Metrics() []Metric { return c.metricsSnapshot() }

// MetricFor returns the statistics for one signal name, or nil.
//
// When several subsystems publish the same name, the busiest one is returned — and
// on a tie the one whose Source sorts first — so the answer is the same on every
// call. It used to be whichever the map iteration reached first, which differs from
// one call to the next: two reads of the same collector could name different
// subsystems. Use [Collector.MetricForSource] when the source is known.
func (c *Collector) MetricFor(name string) *Metric {
	c.mu.Lock()
	defer c.mu.Unlock()
	var best *metric
	for _, m := range c.metrics {
		if m.Name != name {
			continue
		}
		if best == nil || m.Count > best.Count || (m.Count == best.Count && m.Source < best.Source) {
			best = m
		}
	}
	if best == nil {
		return nil
	}
	cp := best.snapshot()
	return &cp
}

// MetricForSource returns the statistics for one name within one
// subsystem, or nil. This is the unambiguous lookup: names are only
// guaranteed unique within a Source.
func (c *Collector) MetricForSource(src Source, name string) *Metric {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.metrics[keyOf(src, name)]
	if m == nil {
		return nil
	}
	cp := m.snapshot()
	return &cp
}

// Stats returns the aggregate counters. They count every signal published,
// whether or not [Config.Metrics] is on.
func (c *Collector) Stats() Stats {
	return Stats{
		Signals:   c.totals.signals.Load(),
		Failed:    c.totals.failed.Load(),
		Cancelled: c.totals.cancelled.Load(),
		Async:     c.totals.async.Load(),
		Children:  c.totals.children.Load(),
		Executed:  c.totals.executed.Load(),
	}
}

// Stream returns a live stream of signals published after the call.
//
// The returned channel is closed when the collector is closed or when
// Unsubscribe is called.
func (c *Collector) Stream() (ch <-chan Signal, unsubscribe func()) {
	return c.stream.subscribe()
}

// ─── Internal helpers ────────────────────────────────────────────────────

func (c *Collector) metricsSnapshot() []Metric {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Metric, 0, len(c.metrics))
	for _, m := range c.metrics {
		out = append(out, m.snapshot())
	}
	return out
}

// report delivers an internal error to the configured sink, if any.
func (c *Collector) report(err error) {
	if c.cfg.ErrSink != nil {
		c.cfg.ErrSink(err)
	}
}
