package diag

// report.go — the small vocabulary probes are written in.
//
// Every probe in the framework builds its answer with these, for one reason: a
// consumer must be able to rely on the shapes. "off" has to mean the same thing
// in the events report and the fleet report, or a dashboard cannot render them
// in one table and an agent cannot compare them. Hand-rolling each Report would
// make that a matter of thirteen authors' discipline; these constructors make it
// a matter of one file.

import (
	"fmt"
	"strings"
)

// OK builds a healthy report.
func OK(summary string, detail map[string]any) Report {
	return Report{Status: StatusOK, Summary: summary, Detail: detail}
}

// Degraded builds a report for a subsystem that is running and unhappy.
//
// The summary is required to say what is wrong — a degraded report with a
// summary of "degraded" tells a reader only that they now have to go and look
// somewhere else, which is the failure mode this whole package exists to remove.
func Degraded(summary string, detail map[string]any) Report {
	return Report{Status: StatusDegraded, Summary: summary, Detail: detail}
}

// Off builds the not-installed report.
//
// reason is what the reader needs next, not an apology: "no event bus is
// attached; call coll.AttachEvents(events.Default)" is useful, "events are off"
// is not. Every Off in the framework names the call that would turn it on.
func Off(reason string) Report {
	return Report{Status: StatusOff, Summary: reason}
}

// WithNotes attaches notes to a report, returning it.
//
// Chained onto a constructor rather than passed to one, because notes are the
// exception: most reports have none, and threading an always-nil argument
// through every call site would make the common case read worse.
//
// The notes are copied into a slice of their own, so two reports derived from the
// same base — a probe that builds one report and branches on it — can never
// overwrite each other's last note through a shared backing array.
func (r Report) WithNotes(notes ...string) Report {
	out := make([]string, 0, len(r.Notes)+len(notes))
	out = append(out, r.Notes...)
	for _, n := range notes {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return r
	}
	r.Notes = out
	return r
}

// WithDetail sets one detail key, returning the report.
//
// For the case where a fact is conditional — a signing secret's presence, a
// configured but unreachable endpoint — and building the whole map in one
// literal would need an if either side of it.
//
// The map is copied before the key is set. Writing into the one the report arrived
// with mutated the caller's map — and a probe that keeps a prebuilt map and adds a
// conditional key to it on every read would then write to it from two goroutines
// the moment two diagnostics reads overlapped, which the runtime does not recover
// from ("fatal error: concurrent map writes").
func (r Report) WithDetail(key string, value any) Report {
	next := make(map[string]any, len(r.Detail)+1)
	for k, v := range r.Detail {
		next[k] = v
	}
	next[key] = value
	r.Detail = next
	return r
}

// panicText renders a recovered value for a note.
//
// %v rather than %#v: a panic value is usually an error or a string, and the Go
// syntax representation of a large struct would bury the message in a field
// dump. The type is named because a bare "runtime error: index out of range"
// with no indication it came from a panic reads like a finding rather than a
// broken probe.
//
// The text is passed through [Redact]: a panic value is very often an error, and an
// error from a driver or an HTTP client carries the address it was given.
func panicText(r any) string {
	return Redact(fmt.Sprintf("the probe panicked with %T: %v", r, r))
}
