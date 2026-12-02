package observability

import (
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
)

// Stats holds the aggregate counters across every signal a Collector has
// seen. Unlike the ring buffer, these are lifetime totals: they are not
// affected by eviction.
type Stats struct {
	Signals   uint64 `json:"signals"`
	Failed    uint64 `json:"failed"`
	Cancelled uint64 `json:"cancelled"`
	Async     uint64 `json:"async"`
	Children  uint64 `json:"children"`
	Executed  uint64 `json:"executed"`
}

// Metric holds the statistics accumulated for one signal name.
//
// Durations are kept both as time.Duration and as milliseconds: the
// former is what Go callers expect, the latter is what the dashboard
// renders without having to divide.
type Metric struct {
	Name   string `json:"name"`
	Source Source `json:"source"`

	Count     uint64 `json:"count"`
	Failed    uint64 `json:"failed"`
	Cancelled uint64 `json:"cancelled"`
	Async     uint64 `json:"async"`

	// Children is the total number of child units considered across all
	// occurrences; Executed is how many actually ran.
	Children uint64 `json:"children"`
	Executed uint64 `json:"executed"`

	Total time.Duration `json:"total"`
	Min   time.Duration `json:"min"`
	Max   time.Duration `json:"max"`
	Avg   time.Duration `json:"avg"`

	TotalMS float64 `json:"total_ms"`
	MinMS   float64 `json:"min_ms"`
	MaxMS   float64 `json:"max_ms"`
	AvgMS   float64 `json:"avg_ms"`

	First time.Time `json:"first"`
	Last  time.Time `json:"last"`

	// LastError is the message of the most recent failure, and LastFailed is when
	// that unit of work started. They are what is left of a failure after the ring
	// buffer has evicted its signal: the counters say how often a name fails, these
	// say why — so an operator reading long after the fact still has the reason,
	// not only the tally. Both are empty for a name that has never failed.
	LastError  string     `json:"last_error,omitempty"`
	LastFailed *time.Time `json:"last_failed,omitempty"`
}

// FailureRate returns the share of occurrences that failed, in [0,1].
func (m Metric) FailureRate() float64 {
	if m.Count == 0 {
		return 0
	}
	return float64(m.Failed) / float64(m.Count)
}

// metric is the mutable accumulator behind a Metric. It is guarded by the
// Collector's mutex rather than carrying its own.
//
// It leaves Avg and the millisecond figures unset: they are derived, and only
// [Metric.snapshot] fills them in for a reader.
type metric = Metric

// maxErrorChars bounds the failure message a Metric remembers. A name that fails
// with a very long message — a wrapped chain, a body echoed back — must not make
// every Metrics() read carry it.
const maxErrorChars = 512

// newMetric starts an accumulator for a signal name.
func newMetric(name string, src Source) *metric {
	return &Metric{Name: name, Source: src}
}

// observe folds one signal into the accumulator.
func (m *Metric) observe(s Signal) {
	m.Count++
	if s.Failed {
		m.Failed++
		if s.Err != "" {
			m.LastError = truncateUTF8(s.Err, maxErrorChars)
		}
		failedAt := s.Time
		m.LastFailed = &failedAt
	}
	if s.Cancelled {
		m.Cancelled++
	}
	if s.Async {
		m.Async++
	}
	m.Children += uint64(s.Children)
	m.Executed += uint64(s.Executed)

	d := s.Duration
	m.Total += d
	if m.Count == 1 || d < m.Min {
		m.Min = d
	}
	if d > m.Max {
		m.Max = d
	}

	if m.First.IsZero() || s.Time.Before(m.First) {
		m.First = s.Time
	}
	if s.Time.After(m.Last) {
		m.Last = s.Time
	}
	if m.Source == "" {
		m.Source = s.Source
	}
}

// snapshot returns a copy of m with its derived fields filled in.
//
// Avg and the millisecond figures used to be recomputed on every signal, under the
// collector's lock: a division and four float conversions on the one path that runs
// per signal, to serve a reader that asks a few times a second. They are derived
// from the totals, so they are derived when someone asks.
func (m *Metric) snapshot() Metric {
	cp := *m
	if cp.Count > 0 {
		cp.Avg = cp.Total / time.Duration(cp.Count)
	}
	cp.TotalMS = ms(cp.Total)
	cp.MinMS = ms(cp.Min)
	cp.MaxMS = ms(cp.Max)
	cp.AvgMS = ms(cp.Avg)
	return cp
}

// ms converts a duration to fractional milliseconds.
//
// It is [diag.Milliseconds], so a latency here reads the same as the same latency
// in a diag report, a dashboard row and an MCP result. This used to divide the
// nanosecond count directly, which put six decimal places of noise into every
// *_ms field the dashboard and the MCP tools compare by eye.
func ms(d time.Duration) float64 { return diag.Milliseconds(d) }
