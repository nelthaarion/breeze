package diag

// overview.go — the diagnostics document, built once.
//
// Two places answer "what is every subsystem doing": the dashboard's
// /diagnostics endpoint, which serves it over HTTP, and an embedded MCP endpoint,
// which reads the same registry from memory. Each used to count the statuses and
// write the notes itself, and the two copies drifted — one lost the dash from a
// sentence, one never reported subsystems whose status was "unknown" in its
// headline. They cannot import each other, but both can import this package, so
// the rules live here and each caller only decides how to deliver the result.

import (
	"fmt"
	"strings"
	"time"
)

// Overview is the document a diagnostics endpoint serves: every report, a count per
// status so a caller can decide whether to read the list, and what a reader needs
// to know about counted diagnostics.
//
// Deliberately not a bare array. A caller needs to know whether counting was on
// when this was read — without it every zero is ambiguous between "nothing
// happened" and "nothing was measured" — and a bare array has nowhere to say so.
type Overview struct {
	// Subsystems is every registered probe's report, sorted by name.
	Subsystems []Report `json:"subsystems"`

	// Counts summarise the statuses, so a caller can decide "is anything wrong"
	// without walking the list.
	Total     int `json:"total"`
	OK        int `json:"ok"`
	Degraded  int `json:"degraded"`
	Off       int `json:"off"`
	Unknown   int `json:"unknown"`
	WithNotes int `json:"with_notes"`

	// Counting reports whether counted diagnostics were enabled, and since when.
	Counting      bool   `json:"counting"`
	CountingSince string `json:"counting_since,omitempty"`

	// Notes are about the document itself, not about any one subsystem.
	Notes []string `json:"notes,omitempty"`
}

// Summarize builds the [Overview] of reports.
func Summarize(reports []Report) Overview {
	o := Overview{Subsystems: reports, Total: len(reports)}
	for _, r := range reports {
		switch r.Status {
		case StatusOK:
			o.OK++
		case StatusDegraded:
			o.Degraded++
		case StatusOff:
			o.Off++
		default:
			o.Unknown++
		}
		if len(r.Notes) > 0 {
			o.WithNotes++
		}
	}

	since, counting := CountersSince()
	o.Counting = counting
	if counting && !since.IsZero() {
		o.CountingSince = since.UTC().Format(time.RFC3339)
	}

	if !counting {
		o.Notes = append(o.Notes, "Counted diagnostics are off, so any hit/miss numbers below are not "+
			"measurements of an idle subsystem — nothing was counted. Call diag.EnableCounters() to "+
			"turn them on without a restart.")
	} else if first := CountersFirst(); !first.IsZero() && first.Before(since) {
		o.Notes = append(o.Notes, fmt.Sprintf("Counting was turned off and on again. Counters keep their "+
			"values across that, so the numbers below cover the time counting was on since %s, not "+
			"only since %s — a rate computed from counting_since alone is too high.",
			first.UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339)))
	}
	if o.Off > 0 {
		o.Notes = append(o.Notes, fmt.Sprintf("%d subsystem(s) report status \"off\". That is not a fault: "+
			"it means not installed, or installed and deliberately disabled. Each one's summary names "+
			"what would turn it on.", o.Off))
	}
	if o.Unknown > 0 {
		o.Notes = append(o.Notes, fmt.Sprintf("%d subsystem(s) report status \"unknown\": registered, but "+
			"unable to answer — a probe panicked, did not answer in time or returned no status. The "+
			"subsystem itself may be healthy; its notes say what went wrong with the probe.", o.Unknown))
	}
	return o
}

// Headline is the one line that opens a diagnostics answer: how many subsystems
// are in each state, and which ones to look at first.
func (o Overview) Headline() string {
	var attention []string
	for _, r := range o.Subsystems {
		if r.Status == StatusDegraded || r.Status == StatusUnknown {
			attention = append(attention, r.Subsystem)
		}
	}
	return Headline(o.Total, o.OK, o.Degraded, o.Off, o.Unknown, attention)
}

// Headline renders the counts of a diagnostics document as one line, for a caller
// that holds the numbers rather than the reports — an MCP tool reading another
// service's /diagnostics answer, say. Unknown is mentioned only when there is one:
// a headline whose parts do not add up to its total makes a reader doubt the
// parts that do.
func Headline(total, ok, degraded, off, unknown int, attention []string) string {
	line := fmt.Sprintf("%d subsystem(s): %d ok, %d degraded, %d off", total, ok, degraded, off)
	if unknown > 0 {
		line += fmt.Sprintf(", %d unknown", unknown)
	}
	if len(attention) > 0 {
		line += " — " + strings.Join(attention, ", ") + " need attention"
	}
	return line
}
