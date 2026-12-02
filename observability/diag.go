package observability

// diag.go — the observability collector's diagnostic probe.
//
// Every number here is already held by the collector: the ring's length, the
// Stats it accumulates when Metrics is on, the stream's subscriber and drop
// counts. The probe reads them. Nothing is added to Publish, which is the one
// path in this package that runs per signal.
//
// The registration is done by NewCollector rather than by whoever holds the
// handle, so a project that builds a collector and forgets to wire it into a
// dashboard is still diagnosable — which is precisely the project most likely to
// need it.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
)

// diagName is the registry key. "observability" matches the feature name.
const diagName = "observability"

// RegisterDiagnostics publishes col as the process's observability diagnostic.
//
// Called by [NewCollector]. Exported for the same reason the events package
// exports its equivalent: a handle obtained from elsewhere can be made the
// reported one.
func RegisterDiagnostics(col *Collector) {
	if col == nil {
		return
	}
	diag.Register(diagName, col.probe)
}

// probe reports the collector's state.
func (c *Collector) probe() diag.Report {
	if c == nil {
		return diag.Off("no observability collector is registered")
	}
	if c.closed.Load() {
		return diag.Off("the observability collector is closed; signals are being discarded")
	}

	st := c.Stats()
	dropped := c.Dropped()
	names := len(c.Names())

	// One pass over one copy of the buffer answers every question below. The probe
	// used to copy it twice (sources, rate) and sort the name list twice.
	view := c.ring.Snapshot()
	const window = time.Minute
	cutoff := time.Now().Add(-window)
	sources := make(map[string]int, 4)
	recent := 0
	var oldest, newest time.Time
	for i := range view {
		s := &view[i]
		src := string(s.Source)
		if src == "" {
			src = "unspecified"
		}
		sources[src]++
		end := s.Time.Add(s.Duration)
		if !end.Before(cutoff) {
			recent++
		}
		if oldest.IsZero() || s.Time.Before(oldest) {
			oldest = s.Time
		}
		if end.After(newest) {
			newest = end
		}
	}
	buffered := len(view)
	rate := float64(recent) / window.Seconds()

	detail := map[string]any{
		"signals":         st.Signals,
		"failed":          st.Failed,
		"cancelled":       st.Cancelled,
		"async":           st.Async,
		"children":        st.Children,
		"listener_calls":  st.Executed,
		"buffered":        buffered,
		"capacity":        c.cfg.Capacity,
		"distinct_names":  names,
		"subscribers":     c.Subscribers(),
		"dropped_to_slow": dropped,
		"metrics_enabled": c.cfg.Metrics,
		"rate_per_sec":    rate,
		"rate_window":     "1m",
		"sources":         sources,
	}
	if st.Signals > 0 {
		detail["failure_rate"] = float64(st.Failed) / float64(st.Signals)
	}
	if buffered > 1 {
		// What the buffer can still answer about: a reader asking "what failed in the
		// last hour" needs to know it holds three minutes.
		detail["buffer_covers"] = diag.HumanDuration(newest.Sub(oldest))
		detail["oldest_buffered"] = oldest.UTC().Format(time.RFC3339)
	}

	var failing []Metric
	if c.cfg.Metrics && st.Failed > 0 {
		failing = c.Failing(5)
		rows := make([]map[string]any, 0, len(failing))
		for _, m := range failing {
			rows = append(rows, map[string]any{
				"source": string(m.Source),
				"name":   m.Name,
				"failed": m.Failed,
				"count":  m.Count,
			})
		}
		detail["failing"] = rows
	}

	summary := fmt.Sprintf("%s signal(s) from %d name(s), %s failed; %d buffered of %d; %.1f/s over the last minute",
		diag.Count(st.Signals), names, diag.Count(st.Failed), buffered, c.cfg.Capacity, rate)

	var notes []string
	degraded := false
	if dropped > 0 {
		degraded = true
		notes = append(notes, fmt.Sprintf("%d signal(s) were dropped rather than delivered to a "+
			"subscriber that could not keep up. The collector never blocks a producer, so the loss "+
			"is in the live stream only — the ring buffer is unaffected.", dropped))
	}
	if st.Failed > 0 {
		msg := fmt.Sprintf("%s of %s signal(s) failed (%.1f%%).", diag.Count(st.Failed), diag.Count(st.Signals),
			100*float64(st.Failed)/float64(st.Signals))
		if len(failing) > 0 {
			parts := make([]string, 0, len(failing))
			for _, m := range failing {
				parts = append(parts, fmt.Sprintf("%s/%s ×%d", m.Source, m.Name, m.Failed))
			}
			msg += " Most failures: " + strings.Join(parts, ", ") + "."
		}
		msg += " Read the failed signals with Collector.Find(Query{FailedOnly: true}) or the dashboard's Events page."
		notes = append(notes, msg)
	}
	if !c.cfg.Metrics {
		notes = append(notes, "Per-name metrics are disabled on this collector, so Metrics(), TopNames() and "+
			"Failing() return nothing. The signal totals above are still counted.")
	}
	if buffered == c.cfg.Capacity && st.Signals > uint64(c.cfg.Capacity) {
		notes = append(notes, fmt.Sprintf("The ring buffer is full at %d, so the oldest signals have "+
			"been evicted. Roughly %s signal(s) are no longer readable through Snapshot.",
			c.cfg.Capacity, diag.Count(st.Signals-uint64(c.cfg.Capacity))))
	}

	if degraded {
		return diag.Degraded(summary, detail).WithNotes(notes...)
	}
	return diag.OK(summary, detail).WithNotes(notes...)
}

// sourceCounts totals the buffered signals per source.
//
// Computed from the ring rather than kept as a running counter, because a running
// counter would mean another map update inside Publish and this question is only
// ever asked by a probe. The cost is one pass over a bounded buffer, at read time.
func (c *Collector) sourceCounts() map[string]int {
	counts := map[string]int{}
	for _, s := range c.ring.Snapshot() {
		src := string(s.Source)
		if src == "" {
			src = "unspecified"
		}
		counts[src]++
	}
	return counts
}

// TopSources reports the busiest sources in the buffer, most first.
//
// Exported because the dashboard's Events page and the MCP diagnostic both want
// it, and both would otherwise re-derive it from Snapshot with the same loop.
func (c *Collector) TopSources(n int) []SourceCount {
	if c == nil {
		return nil
	}

	counts := c.sourceCounts()
	out := make([]SourceCount, 0, len(counts))
	for src, count := range counts {
		out = append(out, SourceCount{Source: Source(src), Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Source < out[j].Source
	})
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

// SourceCount is one source's share of the buffer.
type SourceCount struct {
	Source Source `json:"source"`
	Count  int    `json:"count"`
}
