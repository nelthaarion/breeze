package observability

import (
	"sort"
	"strings"
	"time"
)

// Query filters the retained signals. The zero Query matches everything.
//
// Filters combine with AND: a Query with both Name and Failed set matches
// signals that are both.
type Query struct {
	// Name matches the signal name exactly, when non-empty.
	Name string

	// Source matches the producing subsystem, when non-empty.
	Source Source

	// NameContains matches signal names containing this substring,
	// case-insensitively.
	NameContains string

	// Since and Until bound the time range. Zero values are open ends.
	Since time.Time
	Until time.Time

	// FailedOnly restricts results to failures.
	FailedOnly bool

	// SlowerThan restricts results to signals that took at least this
	// long. Zero means no lower bound.
	SlowerThan time.Duration

	// RequestID and CorrelationID match their respective fields exactly.
	RequestID     string
	CorrelationID string

	// Limit caps the number of results. Zero means no cap.
	Limit int

	// Newest returns the most recent matches rather than the oldest.
	Newest bool

	// needle is NameContains lower-cased once by Find, so matching a thousand
	// retained signals does not lower-case the query a thousand times.
	needle string
}

// matches reports whether s satisfies the query.
func (q Query) matches(s Signal) bool {
	if q.Name != "" && s.Name != q.Name {
		return false
	}
	if q.Source != "" && s.Source != q.Source {
		return false
	}
	if q.NameContains != "" {
		needle := q.needle
		if needle == "" {
			needle = strings.ToLower(q.NameContains)
		}
		if !strings.Contains(strings.ToLower(s.Name), needle) {
			return false
		}
	}
	if !q.Since.IsZero() && s.Time.Before(q.Since) {
		return false
	}
	if !q.Until.IsZero() && s.Time.After(q.Until) {
		return false
	}
	if q.FailedOnly && !s.Failed {
		return false
	}
	if q.SlowerThan > 0 && s.Duration < q.SlowerThan {
		return false
	}
	if q.RequestID != "" && s.RequestID != q.RequestID {
		return false
	}
	if q.CorrelationID != "" && s.CorrelationID != q.CorrelationID {
		return false
	}
	return true
}

// Find returns the retained signals matching q.
func (c *Collector) Find(q Query) []Signal {
	q.needle = strings.ToLower(q.NameContains)
	all := c.ring.Snapshot()

	out := make([]Signal, 0, min(len(all), max(q.Limit, 16)))
	if q.Newest {
		// Walk backwards so the limit keeps the most recent matches
		// rather than the oldest ones.
		for i := len(all) - 1; i >= 0; i-- {
			if !q.matches(all[i]) {
				continue
			}
			out = append(out, all[i])
			if q.Limit > 0 && len(out) >= q.Limit {
				break
			}
		}
		return out
	}

	for _, s := range all {
		if !q.matches(s) {
			continue
		}
		out = append(out, s)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}

// Oldest returns the oldest signal still retained. Together with [Collector.Len] it
// says how far back the buffer reaches, which is what a reader needs to know before
// treating "nothing failed" as an answer: the buffer holds a window, not a history.
func (c *Collector) Oldest() (Signal, bool) { return c.ring.Oldest() }

// Recent returns the n most recent signals, newest first.
func (c *Collector) Recent(n int) []Signal {
	return c.Find(Query{Limit: n, Newest: true})
}

// ByID returns the retained signal with the given observability id.
//
// It scans the buffer in place from the newest end. It used to copy the whole
// buffer first, so asking for one signal cost an allocation the size of every
// retained signal.
func (c *Collector) ByID(id uint64) (Signal, bool) {
	return c.ring.FindLast(func(s *Signal) bool { return s.ID == id })
}

// Slowest returns the n slowest retained signals, slowest first.
func (c *Collector) Slowest(n int) []Signal {
	all := c.ring.Snapshot()
	sort.Slice(all, func(i, j int) bool { return all[i].Duration > all[j].Duration })
	if n > 0 && len(all) > n {
		all = all[:n]
	}
	return all
}

// TopNames returns the n most frequent signal names, busiest first.
func (c *Collector) TopNames(n int) []Metric {
	all := c.Metrics()
	sort.Slice(all, func(i, j int) bool {
		if all[i].Count != all[j].Count {
			return all[i].Count > all[j].Count
		}
		return all[i].Name < all[j].Name
	})
	if n > 0 && len(all) > n {
		all = all[:n]
	}
	return all
}

// Rate returns the number of signals published in the trailing window,
// expressed per second.
//
// It is computed from the ring buffer, so a window longer than the
// retained history under-reports rather than misreports.
//
// A signal counts when it *finished* inside the window — its start plus its
// duration — because that is when it was published, and the buffer is ordered by
// publication. This used to compare the start time and stop at the first signal
// that began before the window. A long-running unit (a workflow that took five
// minutes) is published now but began long ago; walking back from the newest end,
// the first one of those ended the count, and every signal behind it, however
// recent, was left out. The rate dropped for exactly as long as slow work kept
// finishing.
func (c *Collector) Rate(window time.Duration) float64 {
	if window <= 0 {
		return 0
	}
	cutoff := time.Now().Add(-window)
	n := c.ring.Count(func(s *Signal) bool {
		return !s.Time.Add(s.Duration).Before(cutoff)
	})
	return float64(n) / window.Seconds()
}

// Failing returns every name that has failed at least once, worst first: highest
// failure rate, then most failures, then name. n > 0 caps the list.
//
// Unlike [Collector.TopNames] it is not limited to the busiest names. A page or a
// tool built from the top fifty by count shows a rarely-called operation that
// always fails only if fifty busier ones happen to be quieter, which is the wrong
// way round for a list that exists to say what is broken.
func (c *Collector) Failing(n int) []Metric {
	all := c.Metrics()
	out := all[:0]
	for _, m := range all {
		if m.Failed > 0 {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if ri, rj := out[i].FailureRate(), out[j].FailureRate(); ri != rj {
			return ri > rj
		}
		if out[i].Failed != out[j].Failed {
			return out[i].Failed > out[j].Failed
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Source < out[j].Source
	})
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

// Clear discards the retained signals. Metrics and the graph are kept, so
// clearing the view does not erase the statistics.
func (c *Collector) Clear() { c.ring.Clear() }

// Reset discards the retained signals, the metrics and the graph.
func (c *Collector) Reset() {
	c.ring.Clear()

	c.mu.Lock()
	c.metrics = make(map[nodeKey]*metric)
	c.mu.Unlock()

	c.totals.signals.Store(0)
	c.totals.failed.Store(0)
	c.totals.cancelled.Store(0)
	c.totals.async.Store(0)
	c.totals.children.Store(0)
	c.totals.executed.Store(0)

	c.idxMu.Lock()
	c.index = make(map[nodeKey]*indexedNode)
	c.idxMu.Unlock()
}
