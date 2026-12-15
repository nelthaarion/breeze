package dashboard

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
	"github.com/nelthaarion/breeze/v2/observability"
)

// This file is the dashboard's bridge to the observability layer.
//
// It is deliberately the only place in the dashboard that imports
// observability. The Collector holds a nilable pointer, every read path
// tolerates nil, and nothing here runs unless the application opted in by
// calling AttachEvents. A dashboard without the event system attached
// behaves exactly as it did before.

// eventStreamBuffer bounds the observability signals the dashboard keeps
// for its own page. It is independent of the collector's own capacity:
// the dashboard only ever renders the most recent page of activity.
const eventStreamDefaultCapacity = 500

// AttachEvents connects a Breeze event bus to the dashboard.
//
// It creates an observability collector, attaches it to the bus, and wires
// its live stream into the dashboard's WebSocket hub so the Events page
// updates in real time. The returned function detaches everything and
// restores the bus's untouched fast path.
//
// Call it after Install:
//
//	coll := dashboard.Install(app, router, dashboard.DefaultConfig())
//	detach := coll.AttachEvents(events.Default)
//	defer detach()
//
// Until this is called the Events page reports that the event system is
// not attached, rather than showing an empty timeline that looks like a
// silent application.
//
// Payload capture is off. Use [Collector.AttachEventsWithPayload] to
// record event field values, which costs an extra allocation per dispatch
// and stores masked payload text.
//
// A bus carries one observer, so a dashboard attaches to one bus at a time:
// calling AttachEvents (or AttachEventsWithPayload) again replaces the previous
// attachment, and the earlier detach function then does nothing. The detach
// function is safe to call more than once and from several goroutines, and it
// removes only what this attachment installed — an observer someone else has put
// on the bus since is left alone.
//
// Free text the events carry — an error message, mainly — is shown with
// secret-looking values masked, as on the Logs page.
func (c *Collector) AttachEvents(bus *events.Bus) (detach func()) {
	return c.attachEvents(bus, false)
}

// AttachEventsWithPayload is [Collector.AttachEvents] with event payload
// capture enabled.
//
// Payloads are rendered to short masked strings at capture time; fields
// whose names look sensitive (password, token, secret, key, ...) are
// replaced before storage. Even so, prefer plain AttachEvents unless the
// payload detail is genuinely needed for debugging.
func (c *Collector) AttachEventsWithPayload(bus *events.Bus) (detach func()) {
	return c.attachEvents(bus, true)
}

// attachEvents is the shared implementation.
func (c *Collector) attachEvents(bus *events.Bus, payload bool) func() {
	if bus == nil {
		return func() {}
	}

	// A second attach replaces the first. Attaching twice used to stack a second
	// collector, a second set of bus listeners and a second forwarding goroutine on
	// top of the first, and overwrite the only references to it: every event reached
	// the page twice, and the first attach's resources could no longer be released
	// by anything but its own detach function, which the caller had discarded.
	c.eventsMu.Lock()
	prev := c.eventsDetach
	c.eventsMu.Unlock()
	if prev != nil {
		prev()
	}

	capacity := c.cfg.EventCapacity
	if capacity <= 0 {
		capacity = eventStreamDefaultCapacity
	}

	col := observability.NewCollector(observability.Config{
		Capacity: capacity,
		Metrics:  true,
	})

	var detachBus func()
	if payload {
		detachBus = observability.AttachEventsWithPayload(bus, col)
	} else {
		detachBus = observability.AttachEvents(bus, col)
	}

	// Live workflow progress is accumulated from step events on the bus,
	// because the ring buffer only ever receives an execution once it has
	// already finished.
	live := newWorkflowLive()
	live.mask = c.maskText
	detachLive := live.attach(bus)

	// Query events are handled as typed framework events. This keeps the
	// query stream on the same event bus as every other subsystem while
	// avoiding payload capture in the generic observability bridge.
	events.Name[events.DatabaseQuery](bus, "database.query")
	querySub := events.OnBus(bus, events.DatabaseQuery{}, func(_ *events.Context, ev events.DatabaseQuery) error {
		// Nobody watching: the projection below formats a timestamp and builds two
		// structs, and it runs on the goroutine that executed the query. pushEvent
		// would discard the result, so skip the work that produces it.
		if !c.hasLiveClients() {
			return nil
		}
		q := queryEvent{
			ID:         ev.ID,
			Time:       time.Unix(0, ev.Time).UTC().Format(time.RFC3339Nano),
			SQL:        ev.SQL,
			DurationUS: ev.DurationUS,
			Rows:       ev.Rows,
			File:       ev.File,
			Line:       ev.Line,
			Slow:       ev.Slow,
			Error:      c.maskText(ev.Error),
		}
		eventID, _ := strconv.ParseUint(ev.ID, 16, 64)
		row := eventRow{
			ID:         eventID,
			Name:       "database.query",
			Source:     "database",
			Time:       q.Time,
			DurationMS: float64(q.DurationUS) / 1000,
			Failed:     q.Error != "",
			Error:      q.Error,
			Query:      &q,
		}
		pushEvent(c.hub, "event", row)
		return nil
	}).Named("dashboard.query-stream")

	// Requests and panics published by the logging and recovery middlewares. Both
	// publish only when the application hands them a bus (LoggingOptions.Events,
	// RecoveryOptions.Events), so on a bus nobody publishes to these listeners never
	// run. They file each event on the Logs tab it belongs to, which is what lets an
	// application stop wrapping the logger's Output writer to feed the http tab: that
	// wrapper receives text, and in buffered mode a whole batch of lines in one write.
	events.Name[events.RequestFinished](bus, "http.request.finished")
	events.Name[events.RequestPanicked](bus, "http.request.panicked")
	requestSub := events.OnBus(bus, events.RequestFinished{}, func(_ *events.Context, ev events.RequestFinished) error {
		c.PushLog("http", requestLogLine(ev), "http")
		return nil
	}).Named("dashboard.request-log")
	panicSub := events.OnBus(bus, events.RequestPanicked{}, func(_ *events.Context, ev events.RequestPanicked) error {
		c.pushLines("panic", panicLogLine(ev), "recovery")
		return nil
	}).Named("dashboard.panic-log")

	// Bridge the collector's live stream onto the dashboard hub. The
	// forwarding goroutine is what makes the Events page live rather than
	// poll-only; it exits when the stream closes.
	stopStream := c.forwardEventSignals(col)

	// The detach function is idempotent, and it only clears what this attach set:
	// by the time a stale one runs, a later attach may have installed its own
	// collector, and clearing the fields unconditionally switched that one off.
	var once sync.Once
	detach := func() {
		once.Do(func() {
			detachBus()
			detachLive()
			querySub.Unsubscribe()
			requestSub.Unsubscribe()
			panicSub.Unsubscribe()
			stopStream()
			col.Close()

			c.eventsMu.Lock()
			if c.eventCol == col {
				c.eventBus = nil
				c.querySub = nil
				c.eventCol = nil
				c.wfLive = nil
				c.eventsDetach = nil
			}
			c.eventsMu.Unlock()
		})
	}

	c.eventsMu.Lock()
	c.eventBus = bus
	c.eventCol = col
	c.wfLive = live
	c.querySub = querySub
	c.eventsDetach = detach
	c.eventsMu.Unlock()

	return detach
}

// hasLiveClients reports whether anything is connected to the dashboard's
// WebSocket hub, which is the only thing the event projections are built for.
func (c *Collector) hasLiveClients() bool {
	return c.hub != nil && c.hub.clientCount() > 0
}

// maskText redacts what looks like a secret in free text that application code or a
// driver produced — an error message, mainly — before it is shown on the page.
//
// Errors are the one field the events pipeline carries that no struct-field name can
// vouch for: a failed query reports the DSN it was given, a failed HTTP call the URL it
// dialled. The same two filters the Logs and Architecture pages apply are used here, so
// a line reads the same wherever it is shown.
func (c *Collector) maskText(s string) string {
	if s == "" {
		return s
	}
	return redactAddress(maskLineWith(c.keysForMasking(), s))
}

// maskEventRow applies maskText to the free-text fields of a row.
func (c *Collector) maskEventRow(row *eventRow) {
	row.Error = c.maskText(row.Error)
	for i := range row.Spans {
		row.Spans[i].Error = c.maskText(row.Spans[i].Error)
	}
}

// requestLogLine renders a finished request for the Logs page's http tab. It keeps the
// "METHOD path -> status (duration)" shape the logging middleware writes, so the page
// shows the same line whichever way it arrived, and appends what the event knows and
// the text line does not.
func requestLogLine(ev events.RequestFinished) string {
	var b strings.Builder
	b.Grow(48 + len(ev.Path) + len(ev.Route) + len(ev.RequestID))
	b.WriteString(ev.Method)
	b.WriteByte(' ')
	b.WriteString(ev.Path)
	b.WriteString(" -> ")
	b.WriteString(strconv.Itoa(ev.Status))
	b.WriteString(" (")
	b.WriteString(ev.Duration.String())
	b.WriteByte(')')
	if ev.Route != "" && ev.Route != ev.Path {
		b.WriteString(" route=")
		b.WriteString(ev.Route)
	}
	if ev.BytesWritten > 0 {
		b.WriteString(" bytes=")
		b.WriteString(strconv.FormatInt(ev.BytesWritten, 10))
	}
	if ev.RequestID != "" {
		b.WriteString(" id=")
		b.WriteString(ev.RequestID)
	}
	return b.String()
}

// pushLines is PushLog for a message that spans several lines. PushLog masks with
// strings.Fields, which folds every newline into a space, and a stack trace folded onto
// one line is unreadable; masking each line separately keeps the secrets out and the
// frames apart.
func (c *Collector) pushLines(level, message, source string) {
	keys := c.keysForMasking()
	lines := strings.Split(message, "\n")
	for i, line := range lines {
		lines[i] = maskLineWith(keys, line)
	}
	c.RecordLog(level, LogEntry{Time: now(), Message: strings.Join(lines, "\n"), Source: source})
}

// panicStackLogMax bounds the stack text kept on the panic tab. The top of a stack is
// the part that explains the panic; a deep one would otherwise fill the ring buffer's
// memory with the same frames repeated.
const panicStackLogMax = 4 << 10

// panicLogLine renders a recovered panic for the Logs page's panic tab: what was
// requested, the value that was panicked with, and the top of the stack.
func panicLogLine(ev events.RequestPanicked) string {
	var b strings.Builder
	b.WriteString(ev.Method)
	b.WriteByte(' ')
	b.WriteString(ev.Path)
	b.WriteString(": panic: ")
	fmt.Fprint(&b, ev.Value)
	if len(ev.Stack) > 0 {
		stack := ev.Stack
		if len(stack) > panicStackLogMax {
			stack = stack[:panicStackLogMax]
			if i := bytes.LastIndexByte(stack, '\n'); i > 0 {
				stack = stack[:i] // end on a whole line
			}
		}
		b.WriteByte('\n')
		b.Write(bytes.TrimRight(stack, "\n"))
	}
	return b.String()
}

// forwardEventSignals pumps signals from the observability stream into the
// WebSocket hub, and returns the function that stops it.
//
// The hub's pushEvent is a queue append, not a write, so this goroutine
// never blocks on a slow browser. If it falls behind anyway, the
// observability stream drops rather than blocking the emitting
// application — the dashboard is a consumer, never a brake.
func (c *Collector) forwardEventSignals(col *observability.Collector) func() {
	ch, unsub := col.Stream()
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-done:
				return
			case sig, ok := <-ch:
				if !ok {
					return
				}
				// Database queries have a typed listener that emits the
				// compact query projection below. Suppress the generic
				// observability copy so one database query does not appear
				// twice in the Events stream.
				if sig.Source == observability.SourceEvents && sig.Name == "database.query" {
					continue
				}
				if c.hasLiveClients() {
					row := eventRowFrom(sig)
					c.maskEventRow(&row)
					pushEvent(c.hub, "event", row)
				}
			}
		}
	}()

	// Once, not a flag: the detach function this serves can be called from two
	// places at the same time (a deferred call and a shutdown hook, say), and a
	// plain bool let both through to close(done) twice.
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			unsub()
		})
	}
}

// eventsCollector returns the attached observability collector, or nil.
func (c *Collector) eventsCollector() *observability.Collector {
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	return c.eventCol
}

// EventsAttached reports whether an event bus is attached to the
// dashboard. The Events page uses it to distinguish "not wired up" from
// "wired up but idle", which are very different things to be looking at.
func (c *Collector) EventsAttached() bool { return c.eventsCollector() != nil }

// Observability returns the collector backing the Events page, or nil
// when no bus has been attached yet.
//
// Most subsystems reach the dashboard by emitting on the event bus. A
// few produce observability signals directly instead, because one
// signal describes a whole execution with its steps as spans — the
// workflow engine is the current example. Those subsystems must publish
// into *this* collector, not a private one, or their signals will never
// reach the page:
//
//	coll := dashboard.Install(app, router, cfg)
//	detach := coll.AttachEvents(events.Default)
//	engine := workflow.NewEngine(workflow.Config{
//	    Store:     workflow.NewMemoryStore(1000), // required; 0 = keep every execution
//	    Collector: coll.Observability(),
//	})
//
// Call it after AttachEvents; before that there is no collector to
// return and the result is nil, which every consumer treats as "do not
// publish".
func (c *Collector) Observability() *observability.Collector {
	return c.eventsCollector()
}

// ─── Wire format ──────────────────────────────────────────────────────────

// queryEvent is the compact wire representation used when a database query
// travels through the framework event stream. Query arguments are intentionally
// omitted so secrets passed as bound parameters are never mirrored into the
// WebSocket event payload.
type queryEvent struct {
	ID         string `json:"id"`
	Time       string `json:"time"`
	SQL        string `json:"sql"`
	DurationUS int64  `json:"duration_us"`
	Rows       int64  `json:"rows"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Slow       bool   `json:"slow"`
	Error      string `json:"error,omitempty"`
}

// eventRow is one dispatch as the Events page consumes it.
//
// It is a flattened projection of observability.Signal rather than the
// Signal itself: the dashboard sends this over WebSocket at up to 10
// frames a second, so the payload is trimmed to what the table renders.
type eventRow struct {
	ID         uint64      `json:"id"`
	Name       string      `json:"name"`
	Source     string      `json:"source"`
	Time       string      `json:"time"`
	DurationMS float64     `json:"duration_ms"`
	Listeners  int         `json:"listeners"`
	Failed     bool        `json:"failed"`
	Cancelled  bool        `json:"cancelled"`
	Async      bool        `json:"async"`
	Error      string      `json:"error,omitempty"`
	RequestID  string      `json:"request_id,omitempty"`
	Payload    string      `json:"payload,omitempty"`
	Query      *queryEvent `json:"query,omitempty"`

	// ExecutionID and State are populated for sources that model a
	// long-running execution rather than a single dispatch, such as
	// workflows. They stay empty for plain events, so the table can
	// show a state column only where one exists.
	ExecutionID string `json:"execution_id,omitempty"`
	State       string `json:"state,omitempty"`
	Trigger     string `json:"trigger,omitempty"`

	Spans []eventSpan `json:"spans,omitempty"`
}

// eventSpan is one listener execution within a dispatch.
type eventSpan struct {
	Name       string  `json:"name"`
	DurationMS float64 `json:"duration_ms"`
	Priority   int     `json:"priority"`
	Phase      string  `json:"phase"`
	Failed     bool    `json:"failed"`
	Skipped    bool    `json:"skipped"`
	Stopped    bool    `json:"stopped"`
	Panicked   bool    `json:"panicked"`
	Error      string  `json:"error,omitempty"`
}

// eventRowFrom projects a Signal onto the wire format.
func eventRowFrom(s observability.Signal) eventRow {
	row := eventRow{
		ID:         s.ID,
		Name:       s.Name,
		Source:     string(s.Source),
		Time:       s.Time.UTC().Format(time.RFC3339Nano),
		DurationMS: s.DurationMS,
		Listeners:  s.Executed,
		Failed:     s.Failed,
		Cancelled:  s.Cancelled,
		Async:      s.Async,
		Error:      s.Err,
		RequestID:  s.RequestID,
	}
	if s.Attrs != nil {
		row.Payload = s.Attrs["payload"]
		// Workflow executions carry their identity in attrs. Reading
		// them here keeps the projection generic: any source that
		// adopts the same keys gets the same columns for free.
		row.ExecutionID = s.Attrs["execution_id"]
		row.State = s.Attrs["state"]
		row.Trigger = s.Attrs["trigger"]
	}
	if len(s.Spans) > 0 {
		row.Spans = make([]eventSpan, 0, len(s.Spans))
		for _, sp := range s.Spans {
			row.Spans = append(row.Spans, eventSpan{
				Name:       sp.Name,
				DurationMS: sp.DurationMS,
				Priority:   sp.Priority,
				Phase:      sp.Phase,
				Failed:     sp.Failed,
				Skipped:    sp.Skipped,
				Stopped:    sp.Stopped,
				Panicked:   sp.Panicked,
				Error:      sp.Err,
			})
		}
	}
	return row
}

// eventsPayload is the Events page's API response.
type eventsPayload struct {
	// Attached reports whether a bus is wired up at all.
	Attached bool `json:"attached"`
	// Recent holds the newest dispatches, newest first.
	Recent []eventRow `json:"recent"`
	// Metrics holds per-event aggregates, busiest first.
	Metrics []eventMetric `json:"metrics"`
	// Graph is the observed execution graph.
	Graph []observability.GraphNode `json:"graph"`
	// Live holds workflow executions that have not finished yet, newest
	// first. Recent only ever contains completed executions, so this is
	// the only place an in-progress step can be seen.
	Live []liveExecution `json:"live,omitempty"`
	// Totals summarises lifetime activity.
	Totals eventTotals `json:"totals"`
}

// liveWorkflows returns the in-flight executions, or nil when no bus is
// attached.
func (c *Collector) liveWorkflows() []liveExecution {
	c.eventsMu.RLock()
	live := c.wfLive
	c.eventsMu.RUnlock()
	return live.Snapshot()
}

// eventMetric is one event's aggregate row.
type eventMetric struct {
	Name string `json:"name"`

	// Source is the subsystem that published the name. Metrics are kept per
	// (source, name), so two subsystems publishing "user.created" are two rows — and
	// without this field they were two rows with the same label and no way to tell
	// them apart.
	Source      string  `json:"source,omitempty"`
	Count       uint64  `json:"count"`
	Executed    uint64  `json:"executed"`
	Failed      uint64  `json:"failed"`
	AvgMS       float64 `json:"avg_ms"`
	MaxMS       float64 `json:"max_ms"`
	FailureRate float64 `json:"failure_rate"`
	Last        string  `json:"last"`

	// LastError and LastFailed say why and when the name last failed. They outlive the
	// signal that carried them, which the ring buffer evicts long before the counters
	// forget that the name failed. The message is masked like every other free-text
	// field on this page.
	LastError  string `json:"last_error,omitempty"`
	LastFailed string `json:"last_failed,omitempty"`
}

// eventTotals summarises the whole event system.
type eventTotals struct {
	Signals        uint64  `json:"signals"`
	Failed         uint64  `json:"failed"`
	Listeners      uint64  `json:"listeners"`
	Dropped        uint64  `json:"dropped"`
	DistinctEvents int     `json:"distinct_events"`
	RatePerSec     float64 `json:"rate_per_sec"`

	// Buffered, Capacity and Oldest describe the window the rows above come from. The
	// buffer holds the most recent signals, not all of them, and a reader looking at
	// "no failures" needs to know how far back that reaches before it means anything.
	Buffered int    `json:"buffered"`
	Capacity int    `json:"capacity"`
	Oldest   string `json:"oldest,omitempty"`
}

// ─── Handler ──────────────────────────────────────────────────────────────

// handleEvents serves the Events page data.
//
// Query parameters:
//
//	limit=200        how many recent dispatches to return
//	name=user.created  exact event name filter
//	q=user           case-insensitive substring filter
//	failed=1         only failed dispatches
//	source=workflow  restrict to one producing subsystem
//
// An unattached dashboard returns Attached:false with empty collections
// rather than an error, so the page can render a clear explanation
// instead of a failed request.
func (c *Collector) handleEvents(ctx *breeze.Context) error {
	return ctx.JSON(c.eventsView(ctx))
}

// eventsView is what the events endpoint serves, shaped by the query. The handler and
// the in-process reader (local.go) both call it, so the observability signals an MCP
// endpoint reads from memory are exactly the ones the Events page is given.
func (c *Collector) eventsView(params query) eventsPayload {
	col := c.eventsCollector()
	if col == nil {
		return eventsPayload{
			Attached: false,
			Recent:   []eventRow{},
			Metrics:  []eventMetric{},
			Graph:    []observability.GraphNode{},
		}
	}

	limit := 200
	if v := params.Query("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			// Capped so a hand-edited URL cannot ask for an unbounded
			// response.
			if n > 1000 {
				n = 1000
			}
			limit = n
		}
	}

	q := observability.Query{
		Name:         params.Query("name"),
		NameContains: params.Query("q"),
		FailedOnly:   params.Query("failed") == "1" || params.Query("failed") == "true",
		Limit:        limit,
		Newest:       true,
	}
	// An empty or "all" source means no restriction, so the filter
	// degrades to the previous behaviour rather than matching nothing.
	if src := params.Query("source"); src != "" && src != "all" {
		q.Source = observability.Source(src)
	}

	// Find with Newest already returns newest-first, which is the order the
	// table renders in, so no reordering is needed here.
	sigs := col.Find(q)
	rows := make([]eventRow, 0, len(sigs))
	for _, s := range sigs {
		row := eventRowFrom(s)
		c.maskEventRow(&row)
		rows = append(rows, row)
	}

	// The busiest names, plus every name that has failed. The failing list a reader
	// builds from this — the Events page, the MCP tool — is only as complete as the
	// rows it is given, and the fifty busiest names do not include a rarely-called
	// operation that always fails unless fifty busier ones happen to be quieter.
	metrics := col.TopNames(50)
	listed := make(map[string]struct{}, len(metrics))
	for _, m := range metrics {
		listed[string(m.Source)+"\x00"+m.Name] = struct{}{}
	}
	for _, m := range col.Failing(0) {
		if _, dup := listed[string(m.Source)+"\x00"+m.Name]; !dup {
			metrics = append(metrics, m)
		}
	}
	mrows := make([]eventMetric, 0, len(metrics))
	for _, m := range metrics {
		row := eventMetric{
			Name:        m.Name,
			Source:      string(m.Source),
			Count:       m.Count,
			Executed:    m.Executed,
			Failed:      m.Failed,
			AvgMS:       m.AvgMS,
			MaxMS:       m.MaxMS,
			FailureRate: m.FailureRate(),
		}
		if !m.Last.IsZero() {
			row.Last = m.Last.UTC().Format(time.RFC3339)
		}
		if m.LastError != "" {
			row.LastError = c.maskText(m.LastError)
		}
		if m.LastFailed != nil {
			row.LastFailed = m.LastFailed.UTC().Format(time.RFC3339)
		}
		mrows = append(mrows, row)
	}

	st := col.Stats()
	window := eventTotals{Buffered: col.Len(), Capacity: col.Config().Capacity}
	if oldest, ok := col.Oldest(); ok {
		window.Oldest = oldest.Time.UTC().Format(time.RFC3339)
	}
	graph := col.Graph()
	if graph == nil {
		graph = []observability.GraphNode{}
	}

	return eventsPayload{
		Attached: true,
		Recent:   rows,
		Metrics:  mrows,
		Graph:    graph,
		Live:     c.liveWorkflows(),

		Totals: eventTotals{
			Signals:        st.Signals,
			Failed:         st.Failed,
			Listeners:      st.Executed,
			Dropped:        col.Dropped(),
			DistinctEvents: len(col.Names()),
			RatePerSec:     col.Rate(time.Minute),
			Buffered:       window.Buffered,
			Capacity:       window.Capacity,
			Oldest:         window.Oldest,
		},
	}
}
