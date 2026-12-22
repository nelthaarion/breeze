package middleware

import (
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// LogFormat selects how LoggingMiddlewareWith writes a request.
type LogFormat uint8

const (
	// LogText is the default: one human-readable line per request,
	//
	//	[Breeze][2026-10-28T09:30:00Z] GET /path -> 200 (1.5ms)
	//
	// This is the form the dashboard's log page and the project generator expect.
	LogText LogFormat = iota

	// LogJSON writes one JSON object per line, for log shippers that parse rather
	// than read:
	//
	//	{"time":"2026-10-28T09:30:00Z","method":"GET","path":"/path","status":200,"duration_ns":1500000,"bytes":42}
	//
	// "request_id" (the inbound X-Request-ID, when it is a plain token) and "error"
	// (the handler chain's error text, cut to 512 bytes) are added when there is
	// something to say. Every string is escaped, so a hostile path cannot break the
	// line or forge another one.
	LogJSON
)

// LoggingOptions configures LoggingMiddlewareWith. The zero value is exactly
// LoggingMiddleware: one synchronous write per request to os.Stdout.
type LoggingOptions struct {
	// Output receives the log lines. Nil means os.Stdout, looked up on every write
	// so a replaced os.Stdout is honoured. io.Discard turns line output off
	// entirely — nothing is formatted — which is the way to use the middleware only
	// for Events. A failed write or a panic from the writer is counted
	// without changing the request's result or preventing event delivery.
	Output io.Writer

	// Buffered batches the lines in memory and writes them from a background
	// goroutine instead of making one write system call per request on the event
	// loop. That is the single largest cost of request logging: at tens of
	// thousands of requests per second the synchronous form spends more time in
	// write(2) than the whole rest of the request.
	//
	// The price is timing and durability. A line reaches Output up to
	// FlushInterval after the request, lines from this middleware can interleave
	// differently with output the application prints itself, and lines still
	// buffered when the process dies abruptly (SIGKILL, a crash, os.Exit) are lost.
	// A graceful shutdown through the server's Stop flushes them: the first buffered
	// logger subscribes to events.ApplicationStopping for that. Call FlushLogs
	// yourself on any other exit path.
	Buffered bool

	// FlushInterval is how often buffered lines are written. Default 10ms.
	FlushInterval time.Duration

	// BufferSize is the amount of pending output that triggers an early flush.
	// Default 64 KiB. If the writer cannot keep up and pending output reaches 16
	// times this, the request that crosses the limit writes synchronously, so
	// memory stays bounded and no line is dropped.
	BufferSize int

	// Format selects the line format. The zero value is LogText.
	Format LogFormat

	// Events, when non-nil, receives an events.RequestFinished for every request
	// this middleware logs. That is how the dashboard sees requests as events: its
	// Events page shows each dispatch, and anything subscribed to RequestFinished —
	// a metrics collector, an audit trail, the dashboard's log page — gets the
	// structured fields instead of parsing the text line.
	//
	// Publishing is opt-in because it is per-request work, and it is built to cost
	// almost nothing when nobody is watching: the event is only built when
	// events.HasAudienceBus says a listener, an observer or a bus middleware would
	// receive it, which is one lookup and two atomic loads. When someone is
	// watching, the strings the event carries are copies — the request's own are
	// views into a buffer that is reused — so a listener may keep them.
	//
	// Listeners run synchronously on the request, as every EmitBus listener does;
	// one that does I/O should hand the work to a goroutine.
	Events *events.Bus

	// Router, when set together with Events, fills RequestFinished.Route with the
	// matched pattern ("/users/:id"), the field metrics should group by. The
	// pattern is only looked up when the event has an audience.
	Router *breeze.Router

	// SkipPaths lists request paths that are not logged and not published: health
	// checks and metrics scrapes that would otherwise be most of the log. Paths
	// are matched exactly. A handful is the intended size; the list is scanned.
	SkipPaths []string

	// Skip is called before the handler chain runs and may veto a request, for
	// anything SkipPaths cannot say (a header, a method). It must be cheap and
	// safe to call concurrently.
	Skip func(ctx *breeze.Context) bool
}

// LoggingMiddleware prints one line per request,
//
//	[Breeze][2026-10-28T09:30:00Z] GET /path -> 200 (1.5ms)
//
// after the rest of the chain has run. See LoggingOptions and LoggingMiddlewareWith
// to batch the writes, write JSON, publish events or skip paths.
func LoggingMiddleware() breeze.HandlerFunc { return LoggingMiddlewareWith(LoggingOptions{}) }

// LoggingMiddlewareWith is LoggingMiddleware with options.
func LoggingMiddlewareWith(opts LoggingOptions) breeze.HandlerFunc {
	loggingInstalled.Store(true)
	l := &requestLogger{
		out:       opts.Output,
		format:    opts.Format,
		bus:       opts.Events,
		router:    opts.Router,
		skip:      opts.Skip,
		skipPaths: append([]string(nil), opts.SkipPaths...),
		// io.Discard is the documented way to say "no lines": formatting them only to
		// throw them away is the cost this avoids.
		discard: opts.Output == io.Discard,
	}
	if opts.Buffered && !l.discard {
		interval, size := opts.FlushInterval, opts.BufferSize
		if interval <= 0 {
			interval = 10 * time.Millisecond
		}
		if size <= 0 {
			size = 64 << 10
		}
		l.sink = newAsyncLog(opts.Output, interval, size)
		flushOnShutdown()
	}
	loggingConfig.Store(&loggingFacts{
		Buffered:  l.sink != nil,
		Discard:   l.discard,
		JSON:      l.format == LogJSON,
		Events:    l.bus != nil,
		HasRouter: l.router != nil,
		Skips:     len(l.skipPaths) + btoi(l.skip != nil),
	})
	return l.handle
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// requestLogger is one configured LoggingMiddlewareWith: everything the per-request
// path needs, resolved once.
type requestLogger struct {
	out       io.Writer // nil means os.Stdout at write time
	sink      *asyncLog // nil when writes are synchronous
	format    LogFormat
	discard   bool // no lines wanted: Output is io.Discard
	bus       *events.Bus
	router    *breeze.Router
	skip      func(*breeze.Context) bool
	skipPaths []string
}

func (l *requestLogger) handle(ctx *breeze.Context) error {
	if l.skipped(ctx) {
		loggingCounter.Miss()
		return ctx.Next()
	}
	start := time.Now()
	method := ctx.Req.Method
	path := ctx.Req.Path

	// The chain's error is held rather than returned immediately: this
	// middleware's whole purpose is the line it prints afterwards, and returning
	// early would skip it for exactly the requests worth logging.
	err := ctx.Next()

	status, size := 0, 0
	if ctx.Res != nil {
		status = ctx.Res.Status
		size = len(ctx.Res.Body)
	}
	d := time.Since(start)

	if !l.discard {
		l.writeLine(ctx, start, method, path, status, size, d, err)
	}
	if l.bus != nil {
		l.publish(ctx, method, path, status, size, d)
	}

	// Counted after the line is printed, so the count is of lines actually
	// emitted rather than of requests that reached this middleware.
	if err != nil {
		loggingCounter.Error()
	}
	loggingCounter.Hit()

	return err
}

func (l *requestLogger) skipped(ctx *breeze.Context) bool {
	if len(l.skipPaths) > 0 {
		p := ctx.Req.Path
		for _, s := range l.skipPaths {
			if p == s {
				return true
			}
		}
	}
	return l.skip != nil && l.skip(ctx)
}

// lineStack is the size of the stack buffer a line is built in. A line is about 70
// bytes as text and 130 as JSON; only a very long path outgrows it, and then append
// moves the line to the heap for that one request.
const lineStack = 256

// writeLine formats and writes one request's line.
func (l *requestLogger) writeLine(ctx *breeze.Context, start time.Time, method breeze.Method, path string, status, size int, d time.Duration, err error) {
	if l.sink != nil {
		// The buffered sink copies the line into its own buffer and keeps nothing,
		// so the line can be built on the stack: no pool, no allocation.
		var stack [lineStack]byte
		l.sink.write(l.appendLine(stack[:0], ctx, start, method, path, status, size, d, err))
		return
	}
	// A synchronous write goes through an io.Writer, which the compiler must assume
	// keeps the slice, so this line needs memory that outlives the call: a pooled
	// buffer, not the stack.
	ll := logLinePool.Get().(*logLine)
	line := l.appendLine(ll.b[:0], ctx, start, method, path, status, size, d, err)
	writeLogOutput(l.out, line)
	if cap(line) <= logLineKeep {
		ll.b = line[:0]
		logLinePool.Put(ll)
	}
}

func (l *requestLogger) appendLine(b []byte, ctx *breeze.Context, start time.Time, method breeze.Method, path string, status, size int, d time.Duration, err error) []byte {
	if l.format == LogJSON {
		return appendLogLineJSON(b, start, method, path, status, size, d, requestIDOf(ctx), err)
	}
	return appendLogLine(b, start, method, path, status, d)
}

// publish emits events.RequestFinished if anyone would receive it. Logging must never
// fail the request, so a panicking listener is contained here.
func (l *requestLogger) publish(ctx *breeze.Context, method breeze.Method, path string, status, size int, d time.Duration) {
	if !events.HasAudienceBus[events.RequestFinished](l.bus) {
		return
	}
	defer func() { _ = recover() }()
	ev := events.RequestFinished{
		RequestID: strings.Clone(requestIDOf(ctx)),
		Method:    string(method),
		Path:      strings.Clone(path), // the request's own string is a view into a reused buffer
		Status:    status,
		Duration:  d,

		BytesWritten: int64(size),
	}
	if l.router != nil {
		ev.Route = l.router.MatchedPattern(ctx.Req)
	}
	_ = events.EmitBus(l.bus, ev)
}

// requestIDMax bounds an inbound request id. The header is the client's to set, so
// what is logged or published from it is kept to a short, printable token.
const requestIDMax = 128

// requestIDOf returns the request's X-Request-ID when it is a plain token, else "".
// The result is a view into the request: copy it before keeping it.
func requestIDOf(ctx *breeze.Context) string {
	id := ctx.Req.Header["x-request-id"]
	if id == "" || len(id) > requestIDMax {
		return ""
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c <= ' ' || c >= 0x7f {
			return ""
		}
	}
	return id
}

type logLine struct{ b []byte }

var logLinePool = sync.Pool{New: func() any { return &logLine{b: make([]byte, 0, 160)} }}

// logLineKeep is the largest line buffer returned to the pool. A request with an
// unusually long path or error text grows its buffer; keeping that one would pin the
// memory for the life of the process.
const logLineKeep = 4 << 10

// writeLogOutput guards only the destination write, never the handler
// or the middleware chain. A broken writer must not prevent publication
// of the request event or escape a background flush.
func writeLogOutput(w io.Writer, data []byte) {
	if w == nil {
		w = os.Stdout
	}
	defer func() {
		if recover() != nil {
			logWriteFailures.Add(1)
		}
	}()
	// Do not retry a partial write; a destination may already have
	// committed part of the line or batch.
	if n, err := w.Write(data); err != nil || n != len(data) {
		logWriteFailures.Add(1)
	}
}

// logWriteFailures counts failed writes, not lines: one buffered batch
// and one panic report each reach the destination in a single call.
var logWriteFailures atomic.Uint64

// loggingFacts is what the diagnostics report says about the configured logger.
type loggingFacts struct {
	Buffered  bool
	Discard   bool
	JSON      bool
	Events    bool
	HasRouter bool
	Skips     int
}

var loggingConfig atomic.Pointer[loggingFacts]

// flushOnShutdown arranges for buffered lines to be written when the server shuts
// down gracefully. The server announces that on events.Default (ApplicationStopping,
// emitted before connections are drained, with its listeners waited for), and the
// event exists for exactly this: flushing buffers. Without it a buffered logger's last
// FlushInterval of lines is lost on every deploy unless the application remembers to
// call FlushLogs.
//
// It subscribes once per default bus, and only when a buffered logger exists, so an
// application that never buffers pays nothing and has no extra listener.
func flushOnShutdown() {
	shutdownFlush.Lock()
	defer shutdownFlush.Unlock()
	if shutdownFlush.bus == events.Default {
		return
	}
	shutdownFlush.bus = events.Default
	events.OnType(func(*events.Context, events.ApplicationStopping) error {
		FlushLogs()
		return nil
	}).Named("middleware.logger.flush").Priority(events.PriorityLow) // late: lines other listeners log are flushed too
}

var shutdownFlush struct {
	sync.Mutex
	bus *events.Bus
}

// appendLogLine appends the log line for one request. The bytes are those of
//
//	fmt.Sprintf("[Breeze][%s] %s %s -> %d (%v)\n", start.Format(time.RFC3339), method, path, status, d)
//
// without fmt's boxing and its intermediate strings.
func appendLogLine(b []byte, start time.Time, method breeze.Method, path string, status int, d time.Duration) []byte {
	b = append(b, "[Breeze]["...)
	b = appendRFC3339(b, start)
	b = append(b, "] "...)
	b = append(b, string(method)...)
	b = append(b, ' ')
	b = append(b, path...)
	b = append(b, " -> "...)
	b = appendInt(b, status)
	b = append(b, " ("...)
	b = append(b, d.String()...) // does not escape, so the string lives on the stack
	b = append(b, ")\n"...)
	return b
}

// appendLogLineJSON appends one request as a JSON object followed by a newline.
// The keys are fixed and written directly; only the strings that come from the request
// or the handler's error need escaping.
func appendLogLineJSON(b []byte, start time.Time, method breeze.Method, path string, status, size int, d time.Duration, requestID string, err error) []byte {
	b = append(b, `{"time":"`...)
	b = appendRFC3339(b, start)
	b = append(b, `","method":`...)
	b = appendJSONString(b, string(method))
	b = append(b, `,"path":`...)
	b = appendJSONString(b, path)
	b = append(b, `,"status":`...)
	b = appendInt(b, status)
	b = append(b, `,"duration_ns":`...)
	b = strconv.AppendInt(b, int64(d), 10)
	b = append(b, `,"bytes":`...)
	b = appendInt(b, size)
	if requestID != "" {
		b = append(b, `,"request_id":`...)
		b = appendJSONString(b, requestID)
	}
	if err != nil {
		b = append(b, `,"error":`...)
		b = appendJSONString(b, truncateUTF8(err.Error(), logErrorMax))
	}
	return append(b, "}\n"...)
}

// logErrorMax bounds the error text of a JSON line: one failing dependency must not
// turn every log line into a page.
const logErrorMax = 512

// truncateUTF8 cuts s to at most n bytes without splitting a multi-byte character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

const jsonHex = "0123456789abcdef"

// appendJSONString appends s as a JSON string literal. It escapes what JSON requires
// (quote, backslash, control characters) and replaces bytes that are not valid UTF-8
// with U+FFFD, because a log line that is not valid JSON is worse than one with a
// substituted character: the shipper drops it. Unlike github.com/nelthaarion/go-json-plus it leaves < > & as
// they are, since nothing here is embedded in HTML.
func appendJSONString(b []byte, s string) []byte {
	b = append(b, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			b = append(b, s[start:i]...)
			switch c {
			case '"', '\\':
				b = append(b, '\\', c)
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			default:
				b = append(b, '\\', 'u', '0', '0', jsonHex[c>>4], jsonHex[c&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b = append(b, s[start:i]...)
			b = append(b, `\ufffd`...)
			i++
			start = i
			continue
		}
		i += size
	}
	b = append(b, s[start:]...)
	return append(b, '"')
}

func appendInt(b []byte, n int) []byte {
	if n >= 0 && n < 1000 {
		if n >= 100 {
			b = append(b, byte('0'+n/100))
		}
		if n >= 10 {
			b = append(b, byte('0'+n/10%10))
		}
		return append(b, byte('0'+n%10))
	}
	return appendBigInt(b, n)
}

// tsEntry is one second's formatted timestamp. Every request in the same second
// shares it, so the time formatting runs once per second instead of per request.
type tsEntry struct {
	sec  int64
	loc  *time.Location
	text string
}

var lastTS atomic.Pointer[tsEntry]

func appendRFC3339(b []byte, t time.Time) []byte {
	sec, loc := t.Unix(), t.Location()
	if e := lastTS.Load(); e != nil && e.sec == sec && e.loc == loc {
		return append(b, e.text...)
	}
	text := t.Format(time.RFC3339)
	lastTS.Store(&tsEntry{sec: sec, loc: loc, text: text})
	return append(b, text...)
}

// asyncLog is the buffered sink behind LoggingOptions.Buffered: producers append
// to one buffer under a short mutex, a background goroutine swaps it out and
// writes it.
type asyncLog struct {
	out    io.Writer // nil means os.Stdout at write time
	size   int
	hard   int
	mu     sync.Mutex // guards buf
	buf    []byte
	flushM sync.Mutex // serialises flushes; guards spare and writes to out
	spare  []byte
	kick   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
}

var asyncLogs struct {
	sync.Mutex
	list []*asyncLog
}

func newAsyncLog(out io.Writer, interval time.Duration, size int) *asyncLog {
	l := &asyncLog{
		out: out, size: size, hard: 16 * size,
		buf: make([]byte, 0, 2*size), spare: make([]byte, 0, 2*size),
		kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
	asyncLogs.Lock()
	asyncLogs.list = append(asyncLogs.list, l)
	asyncLogs.Unlock()
	go l.run(interval)
	return l
}

func (l *asyncLog) run(interval time.Duration) {
	defer close(l.done)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-l.kick:
		case <-l.stop:
			l.flush()
			return
		}
		l.flush()
	}
}

func (l *asyncLog) write(line []byte) {
	l.mu.Lock()
	l.buf = append(l.buf, line...)
	n := len(l.buf)
	l.mu.Unlock()
	switch {
	case n >= l.hard:
		l.flush() // the writer is behind: apply backpressure instead of growing
	case n >= l.size:
		select {
		case l.kick <- struct{}{}:
		default:
		}
	}
}

func (l *asyncLog) flush() {
	l.flushM.Lock()
	defer l.flushM.Unlock()
	l.mu.Lock()
	b := l.buf
	l.buf = l.spare[:0]
	l.mu.Unlock()
	if len(b) > 0 {
		writeLogOutput(l.out, b)
	}
	if cap(b) > 2*l.hard {
		b = nil // a burst well past the backpressure limit grew it; do not keep the memory
	}
	l.spare = b[:0]
}

func (l *asyncLog) close() {
	l.once.Do(func() { close(l.stop) })
	<-l.done
}

// FlushLogs writes every line that LoggingMiddlewareWith(LoggingOptions{Buffered:
// true}) is still holding. Call it when the server shuts down. It is a no-op when
// no buffered logger exists.
func FlushLogs() {
	asyncLogs.Lock()
	list := append([]*asyncLog(nil), asyncLogs.list...)
	asyncLogs.Unlock()
	for _, l := range list {
		l.flush()
	}
}
