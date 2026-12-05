package dashboard

import (
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
	"github.com/nelthaarion/breeze/v2/observability"
)

// Collector is the central aggregation point for every dashboard signal.
//
// A single Collector instance is created by Install() and shared across:
//   - The dashboard middleware (writes requests, timelines, errors)
//   - The ORM query hook (writes query records)
//   - The log hook (writes log entries)
//   - The metrics sampler (writes runtime metrics)
//   - The WebSocket hub (reads snapshots, broadcasts deltas)
//
// The Collector owns a *breeze.Router reference so it can answer the
// Routes Explorer page by inspecting the live router state.
type Collector struct {
	cfg    Config
	router *breeze.Router

	// maskKeys is cfg.MaskedHeaders as maskLine wants it, worked out once. A Collector built
	// without newCollector has none; keysForMasking then works it out from cfg, as before.
	maskKeys []string

	// app is the application the dashboard is installed in, or nil when the
	// Collector was built without one (every test that calls newCollector, and
	// any caller that only wants the recording API).
	//
	// It is held for exactly one reason: the API Explorer has to know which port
	// this service is listening on so it can send its request there and nowhere
	// else. See explorerTarget.
	app *breeze.Breeze

	// listenPortOverride stands in for app's listener port when there is no
	// application to ask. It is set only by tests that drive the API Explorer
	// handler through the real router without starting a server; without it such a
	// Collector reports 0 and the explorer refuses before reaching the branch under
	// test. Production never sets it — a live app always has a port.
	listenPortOverride int

	// fleetHTTP is the client the Fleet View proxy talks to the aggregator with, created on
	// first use. One client for the Collector's life, not one per request: its transport
	// keeps connections to the aggregator open between the several requests each poll makes.
	fleetHTTP atomic.Pointer[http.Client]

	// hub is set by Install() once the Breeze engine is available.
	hub *wsHub

	// engine is the Breeze TemplateEngine used to render dashboard views.
	engine *breeze.TemplateEngine

	// sessions is the in-memory session store for cookie-based auth.
	sessions *sessionStore

	// Rolling buffers for time-series views.
	requests   *ringBuffer[RequestRecord]
	queries    *ringBuffer[QueryRecord]
	timelines  *ringBuffer[Timeline]
	logsApp    *ringBuffer[LogEntry]
	logsHTTP   *ringBuffer[LogEntry]
	logsErrors *ringBuffer[LogEntry]
	logsPanics *ringBuffer[LogEntry]
	logsWarn   *ringBuffer[LogEntry]
	metrics    *ringBuffer[MetricsSnapshot]

	// Per-route aggregations keyed by "METHOD /pattern".
	routeStatsMu sync.RWMutex
	routeStats   map[string]*routeStatAccumulator

	// routeIdx resolves a request to its route on the request path, and unmatched is where
	// a request no route served is counted. instrumented records that Middleware was created
	// for this collector, which is how the traffic endpoint tells "no requests were seen" from
	// "nothing is counting". See routeindex.go.
	routeIdx     atomic.Pointer[routeIndex]
	routeIdxMu   sync.Mutex
	unmatched    *routeEntry
	instrumented atomic.Bool

	// Counters.
	//
	// requestsTotal is bumped on every request from every event loop at
	// once, so it sits on a cache line of its own. A cache line is the unit
	// of coherency traffic: sharing one with another counter means each
	// increment steals the line from every core holding it, including cores
	// about to touch a different counter entirely. The counters are
	// logically independent but would physically contend. dayCount below
	// gets the same treatment for the same reason — it is the other
	// every-request counter. See paddedCounter.
	//
	// The rest are cold (sampler-driven or per-session) and can share.
	requestsTotal  paddedCounter
	errorsTotal    atomic.Int64
	activeSessions atomic.Int64

	// Cache stats counters (incremented by middleware/cache.go via hooks).
	cacheHits   atomic.Int64
	cacheMisses atomic.Int64

	// Queue state (set by queue hooks).
	queueMu sync.Mutex
	queue   QueueStat
	jobs    map[string]*QueueJob

	// Scheduler state.
	schedMu sync.Mutex
	tasks   map[string]*SchedulerTask

	// Health checks registered by the application.
	healthMu   sync.RWMutex
	checks     map[string]HealthCheckFunc
	lastHealth map[string]HealthStatus

	// probeBusy marks a health probe that has not returned yet, by name, so a probe
	// that hangs is not started again by every refresh. See runProbe.
	probeBusy sync.Map

	// Hooks the application provides to make the Cache and Queue controls do something
	// (see SetCacheClearer and SetJobRetrier).
	hooksMu    sync.RWMutex
	cacheClear CacheClearer
	jobRetry   JobRetrier

	// stopFns release what Install started (the sampler, the hub, the state saver). See Close.
	closeMu sync.Mutex
	stopFns []func()
	closed  bool

	// External connections (databases, caches, queues, etc.) for the
	// Architecture visualization page.
	connStore *connectionStore

	// Database inspector used by the database browser.
	dbInspector DBInspector

	// Event observability. eventCol is nil until the application calls
	// AttachEvents; every read path tolerates that, so a dashboard
	// without the event system wired up costs nothing. See events.go.
	eventsMu sync.RWMutex
	eventBus *events.Bus
	eventCol *observability.Collector
	querySub *events.Subscription[events.DatabaseQuery]
	// eventsDetach undoes the attach that is current, so a second attach can
	// replace it instead of stacking on top of it. See attachEvents.
	eventsDetach func()

	// wfLive tracks workflow executions that are still running. The
	// event ring buffer only ever holds finished executions, so live
	// progress has to be accumulated separately as step events arrive.
	wfLive *workflowLive

	// vidLive tracks video streaming per file. Like wfLive it is nil
	// until explicitly attached, because a server that serves no video
	// should not pay for a tracker or a sweep goroutine.
	vidLive *videoLive

	// vidDetach releases the previous video subscription. It is held so
	// a second AttachVideo replaces the first rather than leaving two
	// trackers counting the same events.
	vidDetach func()

	// Database writer used by the database browser's CRUD UI. Optional —
	// nil means the Database Browser stays read-only regardless of
	// Config.AllowWrites (see writableGuard in api.go).
	dbWriter DBWriter

	// Persistence: storage backend + state tracking.
	storage       Storage
	uniqueIPsMu   sync.RWMutex
	uniqueIPs     map[string]bool
	dailyCountsMu sync.RWMutex
	dailyCounts   map[string]int64

	// dayEpoch and dayCount hold today's tally outside dailyCounts, so the
	// request path can bump it with a pair of atomics instead of formatting
	// a date and taking dailyCountsMu. dayEpoch is the UTC day number
	// (unix/86400); dayCount is the number of requests counted for it that
	// have not yet been folded into the map. See trackDailyCount.
	//
	// dayCount is padded: it is incremented on every request, so it must not
	// share a cache line with requestsTotal. dayEpoch is read-mostly — it
	// only changes at a rollover — so a reader pulling it into shared state
	// costs nothing.
	dayEpoch atomic.Int64
	dayCount paddedCounter
}

// cacheLine is the coherency granule on every architecture Breeze targets.
const cacheLine = 64

// paddedCounter is an atomic.Int64 that occupies a full cache line on its own,
// so incrementing it cannot invalidate a neighbouring counter's line.
//
// This mirrors breeze.paddedCounter in workerpool.go, which carries the full
// rationale. It is duplicated rather than exported because a padded counter is
// an implementation detail of whichever hot path owns it, not an API.
type paddedCounter struct {
	v atomic.Int64
	_ [cacheLine - 8]byte
}

func (c *paddedCounter) Add(n int64) { c.v.Add(n) }

func (c *paddedCounter) Load() int64 { return c.v.Load() }

func (c *paddedCounter) Store(n int64) { c.v.Store(n) }

func (c *paddedCounter) Swap(n int64) int64 { return c.v.Swap(n) }

// routeStatAccumulator aggregates per-route metrics.
type routeStatAccumulator struct {
	method      string
	pattern     string
	controller  string
	middleware  []string
	requests    atomic.Int64
	totalDurUS  atomic.Int64 // sum of durations in microseconds
	maxDurUS    atomic.Int64
	lastRequest atomic.Int64 // unix nanos
	errors      atomic.Int64 // server errors: status 500 and above
	// clientErrors counts status 400 to 499. Kept apart from errors so the existing
	// meaning of errors (a failure of the service) is unchanged.
	clientErrors atomic.Int64
}

// HealthCheckFunc is a named probe returning a status string ("green",
// "yellow", "red") and a human-readable message.
type HealthCheckFunc func() (status, message string)

// NewCollector creates a Collector bound to the given router.
func newCollector(cfg Config, router *breeze.Router) *Collector {
	cfg = cfg.withDefaults()
	return &Collector{
		cfg:         cfg,
		maskKeys:    maskKeys(cfg),
		router:      router,
		requests:    newRingBuffer[RequestRecord](cfg.MaxRequests),
		queries:     newRingBuffer[QueryRecord](cfg.MaxQueries),
		timelines:   newRingBuffer[Timeline](cfg.MaxRequests),
		logsApp:     newRingBuffer[LogEntry](cfg.MaxLogs),
		logsHTTP:    newRingBuffer[LogEntry](cfg.MaxLogs),
		logsErrors:  newRingBuffer[LogEntry](cfg.MaxLogs),
		logsPanics:  newRingBuffer[LogEntry](cfg.MaxLogs),
		logsWarn:    newRingBuffer[LogEntry](cfg.MaxLogs),
		metrics:     newRingBuffer[MetricsSnapshot](600), // 10min @ 1Hz
		routeStats:  make(map[string]*routeStatAccumulator),
		unmatched:   newUnmatchedEntry(),
		jobs:        make(map[string]*QueueJob),
		tasks:       make(map[string]*SchedulerTask),
		checks:      make(map[string]HealthCheckFunc),
		lastHealth:  make(map[string]HealthStatus),
		connStore:   newConnectionStore(),
		uniqueIPs:   make(map[string]bool),
		dailyCounts: make(map[string]int64),
	}
}

// keysForMasking is the set of keys a log line is masked against.
func (c *Collector) keysForMasking() []string {
	if c.maskKeys != nil {
		return c.maskKeys
	}
	return maskKeys(c.cfg)
}

// DBInspector exposes the current cached database inspector, if one was set.
func (c *Collector) DBInspector() DBInspector {
	return c.dbInspector
}

// SetDBInspector installs a database inspector behind a cache layer.
// Passing nil clears the inspector.
func (c *Collector) SetDBInspector(inspector DBInspector) {
	if inspector == nil {
		c.dbInspector = nil
		return
	}
	c.dbInspector = newCachedDBInspector(inspector, 30*time.Second)
}

// DBWriter exposes the current database writer, if one was set.
func (c *Collector) DBWriter() DBWriter {
	return c.dbWriter
}

// SetDBWriter installs a database writer, enabling Create/Update/Delete in
// the Database Browser (still gated by Config.AllowWrites). Passing nil
// clears the writer and reverts the Database Browser to read-only.
func (c *Collector) SetDBWriter(w DBWriter) {
	c.dbWriter = w
}

// invalidateTableCache clears the cached Database Browser rows for table
// after a successful write. It is a no-op if no inspector is configured.
func (c *Collector) invalidateTableCache(table string) {
	if ci, ok := c.dbInspector.(*cachedDBInspector); ok {
		ci.Invalidate(table)
	}
}

// Config returns the active configuration.
func (c *Collector) Config() Config { return c.cfg }

// trackUniqueIP records a client IP for unique-viewer counting.
// The set is persisted to storage on save.
//
// The common case — an IP already in the set — is served under a read lock, so
// concurrent event loops do not serialize on it. Only a genuinely new IP takes
// the write lock. The earlier version took the write lock unconditionally, which
// put a global exclusive mutex on the request path of every deployment sitting
// behind a proxy (i.e. every deployment that sends X-Forwarded-For).
// maxUniqueIPs caps the unique-viewer set. The address comes from
// X-Forwarded-For, which any client can set to any value, and this runs on every
// request before authentication — without a cap, a loop of random header values
// grows the map until the process is killed.
const maxUniqueIPs = 100000

func (c *Collector) trackUniqueIP(ip string) {
	// X-Forwarded-For is "client, proxy1, proxy2": the first hop is the client.
	if comma := strings.IndexByte(ip, ','); comma >= 0 {
		ip = ip[:comma]
	}
	ip = strings.TrimSpace(ip)
	if ip == "" || len(ip) > 45 || net.ParseIP(ip) == nil {
		// Not an address (45 = longest textual IPv6): not a viewer, and not
		// something to keep as a map key.
		return
	}
	c.uniqueIPsMu.RLock()
	seen := c.uniqueIPs[ip]
	c.uniqueIPsMu.RUnlock()
	if seen {
		return
	}

	c.uniqueIPsMu.Lock()
	if !c.uniqueIPs[ip] && len(c.uniqueIPs) < maxUniqueIPs {
		// Re-checked under the write lock: two goroutines can both miss
		// the read above for the same new IP.
		//
		// Clone on insert. ip is sliced out of the X-Forwarded-For
		// header, so it is a view into the bytes the request was parsed
		// from — and with breeze's SetZeroCopyHeaders those bytes are
		// the connection's read buffer, reused for the next read.
		//
		// A map key that mutates after insertion is worse than a stale
		// string: it stays in the bucket its original hash chose, so
		// every later lookup of that IP misses, the set grows without
		// bound, and UniqueIPCount drifts upward forever.
		//
		// Assigning over an existing key would not help — Go keeps the
		// key already in the map — which is why this clones on insert
		// rather than on every call.
		c.uniqueIPs[strings.Clone(ip)] = true
	}
	c.uniqueIPsMu.Unlock()
}

// UniqueIPCount returns the number of unique client IPs seen.
func (c *Collector) UniqueIPCount() int {
	c.uniqueIPsMu.RLock()
	defer c.uniqueIPsMu.RUnlock()
	return len(c.uniqueIPs)
}

// trackDailyCount increments today's request count.
//
// This sits on the collector's fast path — ahead of the "is anyone watching"
// check — so it runs for every request the server handles, dashboard open or
// not. It therefore has to cost close to nothing.
//
// What it replaced cost a great deal:
//
//	today := time.Now().UTC().Format("2006-01-02")
//	c.dailyCountsMu.Lock()
//	c.dailyCounts[today]++
//	c.dailyCountsMu.Unlock()
//
// Format allocates a string and walks the layout on every call, and the lock
// funnelled every event loop in the process through one mutex. A critical
// section holding a single increment is the worst shape a lock can have: the
// cores spend their time moving that one cache line between each other instead
// of serving connections, and throughput stops scaling with cores no matter how
// fast the rest of the request path gets.
//
// The fast path here is a clock read, an integer divide, and two atomics on a
// counter nothing else touches. The formatting and the map write happen in
// rollDay, once per UTC day.
//
// Requests racing a midnight rollover can land on either side of it: a counter
// swapped out by rollDay may still take a few increments meant for the new day.
// This is a tally behind a dashboard chart, so a handful of requests on the
// wrong side of midnight does not justify a mutex on every request.
func (c *Collector) trackDailyCount() {
	day := time.Now().Unix() / 86400
	if c.dayEpoch.Load() == day {
		c.dayCount.Add(1)
		return
	}
	c.rollDay(day)
}

// rollDay folds the finished day's tally into dailyCounts and starts counting
// the new one. Reached once per UTC day, plus once on the first request.
func (c *Collector) rollDay(day int64) {
	c.dailyCountsMu.Lock()
	if prev := c.dayEpoch.Load(); prev != day {
		// Re-checked under the lock: several goroutines can see the
		// stale epoch at once, and only the first should roll it.
		if prev != 0 {
			c.dailyCounts[dayKey(prev)] += c.dayCount.Swap(0)
		} else {
			c.dayCount.Store(0)
		}
		c.dayEpoch.Store(day)
	}
	c.dailyCountsMu.Unlock()
	c.dayCount.Add(1)
}

// dayKey renders a UTC day number (unix/86400) as the "2006-01-02" key used by
// dailyCounts and by the persisted state.
func dayKey(day int64) string {
	return time.Unix(day*86400, 0).UTC().Format("2006-01-02")
}

// TodayCount returns today's request count, including the increments still
// sitting in the unflushed counter.
func (c *Collector) TodayCount() int64 {
	day := time.Now().Unix() / 86400
	c.dailyCountsMu.RLock()
	stored := c.dailyCounts[dayKey(day)]
	c.dailyCountsMu.RUnlock()
	if c.dayEpoch.Load() == day {
		stored += c.dayCount.Load()
	}
	return stored
}

// DailyCounts returns a copy of all daily counts with the unflushed counter
// folded into its day.
//
// Readers must go through this rather than ranging over c.dailyCounts, or they
// will miss everything counted since the last rollover — which, on any given
// day, is every request that day.
func (c *Collector) DailyCounts() map[string]int64 {
	day := c.dayEpoch.Load()
	live := c.dayCount.Load()
	c.dailyCountsMu.RLock()
	out := make(map[string]int64, len(c.dailyCounts)+1)
	for k, v := range c.dailyCounts {
		out[k] = v
	}
	c.dailyCountsMu.RUnlock()
	if day != 0 {
		out[dayKey(day)] += live
	}
	return out
}

// ─── Request collection ───────────────────────────────────────────────────

// RecordRequest appends a request record to the ring buffer.
//
// NOTE: This does NOT update the request counter or per-route stats —
// those are done by the middleware's fast path (counter) and slow path
// (route stats) respectively. RecordRequest only pushes the full record
// to the ring buffer for the Live Requests page.
func (c *Collector) RecordRequest(r RequestRecord) {
	if !c.cfg.Enabled || !c.cfg.Requests {
		return
	}
	c.requests.Push(r)
}

// RecordQuery appends an ORM query record.
func (c *Collector) RecordQuery(q QueryRecord) {
	if !c.cfg.Enabled || !c.cfg.Queries {
		return
	}
	if c.cfg.SlowQueryMs > 0 && q.DurationMS >= float64(c.cfg.SlowQueryMs) {
		q.Slow = true
	}
	c.queries.Push(q)
}

// RecordTimeline appends a per-request timeline.
func (c *Collector) RecordTimeline(t Timeline) {
	if !c.cfg.Enabled || !c.cfg.Timeline {
		return
	}
	c.timelines.Push(t)
}

// logTab is the tab a level belongs on, and whether the level is one this package
// recognises.
//
// The dashboard shows five tabs: app, http, error, panic and warning. The rest of the
// framework does not speak only those five: fleet's tracer reports at "warn" and the
// fleet example logs at "info". A switch that matched the five names exactly dropped
// every other line without a sound, which is how the tracer's own account of why spans
// were not being exported never reached the dashboard it was wired into. So the names
// the repository really passes are mapped onto their tab.
//
// A level that is none of them is not recognised, and the two callers treat that
// differently on purpose. Writing files the line under app: the caller took the
// trouble to send it, and a missing line cannot be told apart from one that was never
// sent. Reading returns nothing for it, because a typo answered with the app tab would
// look like an answer.
func logTab(level string) (tab string, known bool) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "app", "info", "debug":
		return "app", true
	case "http":
		return "http", true
	case "error":
		return "error", true
	case "panic":
		return "panic", true
	case "warning", "warn":
		return "warning", true
	}
	return "app", false
}

// RecordLog appends a log entry to the appropriate tab. A level this package does not
// recognise is filed under app rather than dropped; see logTab. The stored entry
// carries the tab's name, which is what LogEntry.Level documents.
func (c *Collector) RecordLog(level string, e LogEntry) {
	if !c.cfg.Enabled {
		return
	}
	tab, _ := logTab(level)
	e.Level = tab
	switch tab {
	case "app":
		c.logsApp.Push(e)
	case "http":
		c.logsHTTP.Push(e)
	case "error":
		c.logsErrors.Push(e)
	case "panic":
		c.logsPanics.Push(e)
	case "warning":
		c.logsWarn.Push(e)
	}
}

// RecordCacheHit increments cache hit/miss counters.
func (c *Collector) RecordCacheHit(hit bool) {
	if !c.cfg.Enabled {
		return
	}
	if hit {
		c.cacheHits.Add(1)
	} else {
		c.cacheMisses.Add(1)
	}
}

// ─── Snapshots ────────────────────────────────────────────────────────────

// Requests returns a snapshot of the latest N request records.
func (c *Collector) Requests(n int) []RequestRecord {
	return c.requests.Last(n)
}

// Queries returns a snapshot of the latest N query records.
func (c *Collector) Queries(n int) []QueryRecord {
	return c.queries.Last(n)
}

// Timelines returns a snapshot of recent timelines.
func (c *Collector) Timelines(n int) []Timeline {
	return c.timelines.Last(n)
}

// Logs returns the requested log tab snapshot.
func (c *Collector) Logs(level string, n int) []LogEntry {
	tab, known := logTab(level)
	if !known {
		return nil
	}

	var buf *ringBuffer[LogEntry]
	switch tab {
	case "app":
		buf = c.logsApp
	case "http":
		buf = c.logsHTTP
	case "error":
		buf = c.logsErrors
	case "panic":
		buf = c.logsPanics
	case "warning":
		buf = c.logsWarn
	default:
		return nil
	}
	all := buf.Snapshot()
	if n <= 0 || n >= len(all) {
		return all
	}
	return all[len(all)-n:]
}

// totalDurationUS is the time spent serving every request counted so far, in microseconds:
// the sum over every route's accumulator plus the requests no route matched.
func (c *Collector) totalDurationUS() int64 {
	var sum int64
	c.routeStatsMu.RLock()
	for _, acc := range c.routeStats {
		sum += acc.totalDurUS.Load()
	}
	c.routeStatsMu.RUnlock()
	if c.unmatched != nil && c.unmatched.acc != nil {
		sum += c.unmatched.acc.totalDurUS.Load()
	}
	return sum
}

// RouteStats returns aggregated per-route statistics.
func (c *Collector) RouteStats() []RouteStat {
	c.routeStatsMu.RLock()
	defer c.routeStatsMu.RUnlock()
	out := make([]RouteStat, 0, len(c.routeStats))
	for _, acc := range c.routeStats {
		reqs := acc.requests.Load()
		// A route nothing has asked for is not reported here: the routes endpoint lists
		// those from the router's own table, which is also what keeps a static mount that
		// has never been read out of its listing.
		if reqs == 0 {
			continue
		}
		dur := acc.totalDurUS.Load()
		avg := 0.0
		if reqs > 0 {
			avg = float64(dur) / float64(reqs) / 1000.0
		}
		last := ""
		if t := acc.lastRequest.Load(); t > 0 {
			last = time.Unix(0, t).UTC().Format(time.RFC3339)
		}
		out = append(out, RouteStat{
			Method:       acc.method,
			Pattern:      acc.pattern,
			Controller:   acc.controller,
			Middleware:   acc.middleware,
			Requests:     reqs,
			AvgLatencyMS: avg,
			MaxLatencyMS: float64(acc.maxDurUS.Load()) / 1000.0,
			LastRequest:  last,
			Errors:       acc.errors.Load(),
			ClientErrors: acc.clientErrors.Load(),
		})
	}
	return out
}

// Metrics returns the latest metrics snapshot, or a zero snapshot if none yet.
func (c *Collector) Metrics() MetricsSnapshot {
	snaps := c.metrics.Snapshot()
	if len(snaps) == 0 {
		return MetricsSnapshot{Time: time.Now()}
	}
	return snaps[len(snaps)-1]
}

// MetricsHistory returns up to n recent metrics snapshots.
func (c *Collector) MetricsHistory(n int) []MetricsSnapshot {
	all := c.metrics.Snapshot()
	if n <= 0 || n >= len(all) {
		return all
	}
	return all[len(all)-n:]
}

// CacheStats returns the current cache hit/miss counters and computed ratio.
func (c *Collector) CacheStats() CacheStat {
	hits := c.cacheHits.Load()
	misses := c.cacheMisses.Load()
	total := hits + misses
	ratio := 0.0
	if total > 0 {
		ratio = float64(hits) / float64(total)
	}
	return CacheStat{
		Driver:  "memory",
		Keys:    total,
		Hits:    hits,
		Misses:  misses,
		HitRate: ratio,
	}
}

// ─── Queue (set by application) ───────────────────────────────────────────

// UpdateQueue replaces the queue summary.
func (c *Collector) UpdateQueue(s QueueStat) {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	c.queue = s
}

// QueueStats returns the current queue summary.
func (c *Collector) QueueStats() QueueStat {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	return c.queue
}

// maxTrackedJobs bounds the job table. An application that registers every job it runs would
// otherwise grow it for as long as the process lives.
const maxTrackedJobs = 5000

// RegisterJob records a queued job. Past maxTrackedJobs the oldest finished job (or, with none
// finished, the oldest of all) is dropped to make room.
func (c *Collector) RegisterJob(j QueueJob) {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	if _, exists := c.jobs[j.ID]; !exists && len(c.jobs) >= maxTrackedJobs {
		c.evictJobLocked()
	}
	c.jobs[j.ID] = &j
}

// evictJobLocked drops one job. The caller holds queueMu.
func (c *Collector) evictJobLocked() {
	var (
		victim     string
		victimAt   time.Time
		victimDone bool
		have       bool
	)
	for id, j := range c.jobs {
		done := j.State == "completed" || j.State == "failed"
		better := !have ||
			(done && !victimDone) ||
			(done == victimDone && j.QueuedAt.Before(victimAt))
		if better {
			victim, victimAt, victimDone, have = id, j.QueuedAt, done, true
		}
	}
	if have {
		delete(c.jobs, victim)
	}
}

// UpdateJob updates a job's state.
func (c *Collector) UpdateJob(id, state string) {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	if j, ok := c.jobs[id]; ok {
		j.State = state
		if state == "running" {
			j.StartedAt = time.Now()
		}
		if state == "completed" || state == "failed" {
			j.FinishedAt = time.Now()
			if !j.StartedAt.IsZero() {
				j.DurationMS = float64(j.FinishedAt.Sub(j.StartedAt).Microseconds()) / 1000.0
			}
		}
	}
}

// RetryJob resets a failed job back to pending.
func (c *Collector) RetryJob(id string) bool {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	if j, ok := c.jobs[id]; ok {
		j.State = "pending"
		j.Attempts++
		j.Error = ""
		j.StartedAt = time.Time{}
		j.FinishedAt = time.Time{}
		j.DurationMS = 0
		return true
	}
	return false
}

// Jobs returns all known jobs.
func (c *Collector) Jobs() []QueueJob {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	out := make([]QueueJob, 0, len(c.jobs))
	for _, j := range c.jobs {
		out = append(out, *j)
	}
	return out
}

// ─── Scheduler (set by application) ───────────────────────────────────────

// RegisterTask registers or updates a scheduled task entry.
func (c *Collector) RegisterTask(t SchedulerTask) {
	c.schedMu.Lock()
	defer c.schedMu.Unlock()
	c.tasks[t.Name] = &t
}

// Tasks returns all known scheduler tasks.
func (c *Collector) Tasks() []SchedulerTask {
	c.schedMu.Lock()
	defer c.schedMu.Unlock()
	out := make([]SchedulerTask, 0, len(c.tasks))
	for _, t := range c.tasks {
		out = append(out, *t)
	}
	return out
}

// ─── Health checks ────────────────────────────────────────────────────────

// RegisterHealthCheck registers a named health probe.
func (c *Collector) RegisterHealthCheck(name string, fn HealthCheckFunc) {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	c.checks[name] = fn
}

// HealthCheckCount reports how many health checks are registered, without running any.
//
// The dashboard's diagnostic probe needs the number, and used to get it by calling
// RunHealthChecks and counting the results — which runs every check, a database ping
// and an upstream request included, each time diagnostics are read, and makes the
// diagnostics wait for the slowest of them. A diagnostic probe must not do I/O.
func (c *Collector) HealthCheckCount() int {
	c.healthMu.RLock()
	defer c.healthMu.RUnlock()
	return len(c.checks)
}

// trackedRouteCount is how many routes have served at least one request: the length
// RouteStats would have, without building a stats row for each.
func (c *Collector) trackedRouteCount() int {
	c.routeStatsMu.RLock()
	defer c.routeStatsMu.RUnlock()
	n := 0
	for _, acc := range c.routeStats {
		if acc.requests.Load() > 0 {
			n++
		}
	}
	return n
}

// healthProbeTimeout is how long RunHealthChecks waits for one probe.
const healthProbeTimeout = 5 * time.Second

// RunHealthChecks runs every registered probe and caches the result, in name order.
//
// The probes run outside the lock and side by side. It used to hold the read lock for the
// whole run and write c.lastHealth under it: two refreshes at once (two tabs, the page's
// poll and its button, the MCP reader) wrote the map concurrently, which the runtime does
// not recover from — "fatal error: concurrent map writes" takes the whole process down —
// and one hung probe held the lock against RegisterHealthCheck and stalled every refresh
// queued behind it. A probe that panics or does not answer within healthProbeTimeout is
// reported as red instead of taking the request with it.
func (c *Collector) RunHealthChecks() []HealthStatus {
	c.healthMu.RLock()
	probes := make(map[string]HealthCheckFunc, len(c.checks))
	for name, fn := range c.checks {
		probes[name] = fn
	}
	c.healthMu.RUnlock()

	names := make([]string, 0, len(probes))
	for name := range probes {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]HealthStatus, len(names))
	checked := time.Now()
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string, fn HealthCheckFunc) {
			defer wg.Done()
			status, msg := "red", "no probe"
			start := time.Now()
			if fn != nil {
				status, msg = c.runProbe(name, fn)
			}
			status, msg = normalizeHealth(status, msg)
			out[i] = HealthStatus{
				Name:    name,
				Status:  status,
				Message: msg,
				Latency: time.Since(start).Microseconds(),
				Checked: checked,
			}
		}(i, name, probes[name])
	}
	wg.Wait()

	c.healthMu.Lock()
	for _, h := range out {
		c.lastHealth[h.Name] = h
	}
	c.healthMu.Unlock()
	return out
}

type probeResult struct{ status, message string }

// runProbe runs one probe with a timeout and a recover. A probe that is still running from
// an earlier refresh is not started a second time.
func (c *Collector) runProbe(name string, fn HealthCheckFunc) (string, string) {
	v, _ := c.probeBusy.LoadOrStore(name, new(atomic.Bool))
	busy := v.(*atomic.Bool)
	if !busy.CompareAndSwap(false, true) {
		return "yellow", "the previous run of this probe has not finished"
	}
	done := make(chan probeResult, 1)
	go func() {
		defer busy.Store(false)
		defer func() {
			if r := recover(); r != nil {
				done <- probeResult{"red", fmt.Sprintf("probe panicked: %v", r)}
			}
		}()
		status, msg := fn()
		done <- probeResult{status, msg}
	}()
	select {
	case r := <-done:
		return r.status, r.message
	case <-time.After(healthProbeTimeout):
		return "red", "probe did not answer within " + healthProbeTimeout.String()
	}
}

// normalizeHealth maps a probe's status onto the three the page draws. The contract is
// green, yellow or red, but nothing enforced it, and the status ends up as a CSS class on
// the page: a probe that answered "ok", or returned an error's text in the status slot,
// rendered as an unstyled card at best.
func normalizeHealth(status, msg string) (string, string) {
	switch s := strings.ToLower(strings.TrimSpace(status)); s {
	case "green", "yellow", "red":
		return s, msg
	case "ok", "up", "healthy", "pass", "passing", "online":
		return "green", msg
	case "warn", "warning", "degraded":
		return "yellow", msg
	case "down", "fail", "failed", "failing", "error", "critical", "unhealthy":
		return "red", msg
	}
	shown := status
	if len(shown) > 40 {
		shown = strings.ToValidUTF8(shown[:40], "") + "…"
	}
	note := fmt.Sprintf("unrecognised status %q (a probe returns green, yellow or red)", shown)
	if msg != "" {
		note += ": " + msg
	}
	return "yellow", note
}

// onClose registers something Close should release.
func (c *Collector) onClose(fn func()) {
	c.closeMu.Lock()
	c.stopFns = append(c.stopFns, fn)
	c.closeMu.Unlock()
}

// Close stops the background work Install started: the metrics sampler, the WebSocket hub's
// broadcast loop and the state saver (which writes the state one last time, so the counters
// of the last interval survive a restart). It is safe to call more than once. An application
// that wants its dashboard counters persisted across a clean shutdown calls it from there.
func (c *Collector) Close() {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	fns := c.stopFns
	c.stopFns = nil
	c.closeMu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
	if cl := c.fleetHTTP.Load(); cl != nil {
		cl.CloseIdleConnections()
	}
}
