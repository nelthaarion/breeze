package breeze

import (
	"encoding/base64"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/gnetplus/v2"
)

// ─── Per-connection WebSocket state ──────────────────────────────────────────

// wsConnState holds all WebSocket-specific state for a single accepted connection.
// It is stored in Breeze.wsConns (keyed by fd) and looked up on every
// OnTraffic call for a connection that has been promoted. HTTP traffic skips
// the lookup entirely — see wsCount.
type wsConnState struct {
	s     *Breeze
	fd    int
	wc    *WSConn
	route *wsRoute

	// maxPayload is per-connection so different routes can set different limits.
	maxPayload int

	// The fields below up to dispatch belong to the event-loop goroutine, which is
	// the only one that reads frames, so none of them needs a lock.

	// rxBuf carries the tail of a frame that arrived split across reads. It
	// lives here, on the connection, rather than in a sync.Map keyed by fd: that
	// map cost a boxed key, a hash lookup and an interface store per WebSocket
	// message, on the event-loop goroutine, for state only that goroutine
	// touches. See handleWSTraffic.
	rxBuf []byte

	// Message assembly. fragOp is the opcode of the data message being
	// reassembled, or zero between messages; the pair of fields after it say whether
	// it is compressed and how much of a text message has been checked for UTF-8.
	fragOp      byte
	fragBuf     []byte
	fragDeflate bool
	fragChecked int

	// deaf means the byte stream can no longer be trusted — a frame could not be
	// parsed — so input is no longer interpreted, only scanned for the peer's
	// Close. See handleWSTraffic.
	deaf bool

	// dispatch delivers to the handler in arrival order. See wsDispatchQueue.
	dispatch *wsDispatchQueue

	// lastRecv is when anything last arrived, on the coarse clock; the heartbeat
	// sweep reads it. lastPing is when the sweep last pinged, so a quiet
	// connection is pinged once per interval and not once per tick.
	lastRecv atomic.Int64
	lastPing atomic.Int64

	// finished means the connection is done as far as the application is
	// concerned: the handler has been (or is being) told, and the registry entry is
	// gone. Input arriving afterwards is discarded.
	finished atomic.Bool

	remoteIP string
	admitted atomic.Bool

	// mu guards the close handshake: the code and reason this side asked for, and
	// the timer that bounds the wait for the peer's answer.
	mu          sync.Mutex
	localSet    bool
	localCode   uint16
	localReason string
	timer       *time.Timer
}

// recordLocalClose remembers the code and reason of a close this side started, so
// that OnClose reports them when the connection ends without the peer saying
// anything different. The first call wins.
func (st *wsConnState) recordLocalClose(code uint16, reason string) {
	st.mu.Lock()
	if !st.localSet {
		st.localSet, st.localCode, st.localReason = true, code, reason
	}
	st.mu.Unlock()
}

// closeInfo is what to tell the handler when a connection ends and the peer did
// not supply a code: the one this side closed with, or 1006 — nothing was sent or
// received, the connection just went — when it never closed on its own account.
func (st *wsConnState) closeInfo() (uint16, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.localSet {
		return st.localCode, st.localReason
	}
	return WsCloseAbnormalClosure, "abnormal closure"
}

// beginClosing arms the timer that ends a closing handshake the peer never
// answers. The Close frame is already on its way; what is waited for is the peer's
// own Close, or its socket closing, either of which finishes the connection first.
func (st *wsConnState) beginClosing() {
	st.mu.Lock()
	if !st.finished.Load() && st.timer == nil {
		st.timer = time.AfterFunc(st.route.closeTimeout, st.closeTimedOut)
	}
	st.mu.Unlock()
}

func (st *wsConnState) closeTimedOut() { st.s.forceCloseWS(st) }

// finish marks the connection done and cancels a pending close timer. It is
// idempotent, and takes the same lock as beginClosing so a timer cannot be armed
// after the connection has finished.
func (st *wsConnState) finish() {
	st.mu.Lock()
	st.finished.Store(true)
	if st.timer != nil {
		st.timer.Stop()
	}
	st.mu.Unlock()
}

// goDeaf stops interpreting input. Used when a frame cannot be parsed: the length
// of everything after it is unknown, so the rest of the stream is noise.
func (st *wsConnState) goDeaf() {
	st.deaf = true
	st.rxBuf = nil
	st.fragBuf = nil
}

// ─── Ordered per-connection dispatch ─────────────────────────────────────────

// wsEvent kinds. Everything the application hears about a connection travels the
// one queue, which is what makes the order OnConnect, OnMessage…, OnClose hold.
const (
	wsEvMessage = iota
	wsEvConnect
	wsEvClose
	wsEvPing
	wsEvPong

	// wsEvWrite is not for the handler: it is a frame the engine owes the peer and
	// could not write yet without overtaking what the handler will send for the
	// events queued ahead of it. See deferWrite.
	wsEvWrite
)

// wsEvent is one thing to hand a handler: a complete message, a control frame, or
// the open or the close of the connection.
//
// Close travels the same queue as messages rather than being submitted separately,
// because the ordering guarantee is worthless if OnClose can overtake the last
// OnMessage — an application that flushes per-connection state in OnClose would
// then be handed a message after it had already torn that state down. OnConnect
// travels it for the mirror-image reason: a peer may send as soon as it has read
// the 101, and its first message must not overtake an OnConnect still running on
// another worker.
type wsEvent struct {
	kind    uint8
	opcode  byte
	deflate bool // payload is a compressed message, still to be inflated
	payload []byte

	code   uint16
	reason string
}

// wsDispatchQueue delivers a connection's events to its handler strictly in the
// order they arrived.
//
// # The bug this exists to fix
//
// dispatchMessage used to Submit each message to the worker pool as its own task.
// The pool has many workers, so two messages from one connection could be picked up
// by two workers and run in either order — and did: ten sequentially numbered
// messages sent back-to-back arrived as [0 4 1 2 3 5 8 6 7 9] on one run and in
// order on the next. It also made the server the only asymmetric half of Breeze's
// WebSocket support, since websocket_client.go's read pump has always delivered in
// order, and the gnet transport's per-connection loop does too.
//
// # Why this preserves order, and why a mutex would not
//
// A per-connection mutex held across the handler call prevents two messages running
// at once and does nothing about order: with both already queued on different pool
// workers, whichever reaches the lock first wins, and that is a scheduling
// coincidence.
//
// This is a single-consumer queue instead. running is true for exactly as long as
// one drain task exists for this connection, so at most one consumer is ever
// popping, and it pops from the front. Two properties make it airtight:
//
//   - No two drains overlap. running is set under the lock by whichever push
//     found it false, and cleared only by a drain that has found the queue empty,
//     also under the lock.
//   - No wakeup is lost. push appends under the lock. A push that sees
//     running == true is guaranteed to be seen, because the live drain re-acquires
//     the lock before every pop and only exits after observing an empty queue
//     while holding it — so an append that happened before that observation was
//     already drained, and one that happens after finds running == false and
//     starts a new drain.
//
// A drain occupies a pool worker only while it has something to deliver, which is
// why this is a queue plus a flag rather than a goroutine per connection: a server
// with ten thousand idle WebSocket connections keeps no goroutines for them.
type wsDispatchQueue struct {
	wc      *WSConn
	st      *wsConnState
	handler WSHandler
	pool    *WorkerPool
	inline  bool

	// inflight is the server's shutdown counter, or nil for a queue with no
	// server behind it. A live drain is work Stop has to wait for: it is how
	// OnMessage and OnClose reach the application, and requirement 3's
	// guarantee — every handler's OnClose has run before Stop returns — is
	// exactly the statement that this counter reached zero.
	//
	// A pointer rather than a *Breeze so the queue keeps needing nothing from
	// the engine but the fields above.
	inflight *atomic.Int64

	mu    sync.Mutex
	queue []wsEvent

	// running means one drain task exists for this connection.
	running bool

	// held means running was set on behalf of a drain that has not been started
	// yet. See hold.
	held bool

	// sealed means the close event has been queued. Nothing follows a close, so
	// a late message is dropped rather than delivered after the handler has been
	// told the connection is gone.
	sealed bool

	// failed means a message could not be delivered — it would not inflate, or was
	// not UTF-8 once inflated — and the connection has been failed for it. Messages
	// already queued behind it are dropped; the close event still arrives. Touched
	// only by the one drain that exists at a time.
	failed bool
}

// wsDispatchQueueDepth is how many undelivered events one connection may hold.
//
// Bounded because it is a buffer a peer fills and a handler drains: unbounded, a
// peer that sends faster than the handler consumes grows it until the process dies.
// The real memory bound is this times maxPayload, so the number is deliberately
// modest — a handler that has fallen 256 messages behind is not going to catch up,
// and the connection is closed instead of being allowed to consume the server.
const wsDispatchQueueDepth = 256

// hold reserves the queue's consumer before there is anything to consume, so the
// events pushed while the connection is still being set up wait for release
// instead of racing it.
//
// The upgrade needs it for one reason: the 101 response must be written before
// anything the handler sends, and OnConnect is the handler's first chance to send.
// Pushing the connect event only after the response is queued would leave a window
// in which a fast peer's first message is pushed ahead of it. Held from before the
// connection is registered, the queue puts OnConnect first however the scheduler
// falls.
//
// The inflight count is taken here, not when the drain starts, so a Stop that
// samples it between hold and release still waits for the handler.
func (q *wsDispatchQueue) hold() {
	q.mu.Lock()
	q.running = true
	q.held = true
	q.mu.Unlock()
	if q.inflight != nil {
		q.inflight.Add(1)
	}
}

// release starts the drain that hold reserved. It is idempotent.
func (q *wsDispatchQueue) release() {
	q.mu.Lock()
	if !q.held {
		q.mu.Unlock()
		return
	}
	q.held = false
	q.mu.Unlock()
	q.startDrain(false)
}

// deferWrite queues frame to be written by the drain, after the events already
// waiting for it, and reports whether it did. It is for a reply the engine
// generates while parsing, on a connection whose handlers run inline.
//
// Inline, a message is handled where it is parsed, so by the time the parser
// reaches the Ping behind it the handler has already sent its answer, and a Pong
// written then follows that answer. That stops being true while the queue has a
// consumer that is not the parser: the drain the upgrade holds until the 101 is
// queued and then starts with a wake-up, or the goroutine that takes over when
// the loop is gone. The message is then appended behind OnConnect and handled
// later, and a Pong written from the parser would reach the peer before the
// answer to a message that arrived first. Travelling the same queue, it cannot.
//
// False means the caller writes the frame itself: nothing is waiting (the
// ordinary case, and the fast one), the close has been queued and nothing is
// delivered after it, or the queue is full. A full queue is not grown for a
// reply; a peer cannot buy memory with Pings.
func (q *wsDispatchQueue) deferWrite(frame []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.running || q.sealed || len(q.queue) >= wsDispatchQueueDepth {
		return false
	}
	q.queue = append(q.queue, wsEvent{kind: wsEvWrite, payload: frame})
	return true
}

// push appends an event and starts a drain if none is running.
//
// It reports false when the queue is full, which the caller treats as grounds to
// close the connection. Called from the event loop, so it never blocks: applying
// backpressure by waiting here would stall every other connection on that loop.
func (q *wsDispatchQueue) push(ev wsEvent) bool {
	return q.pushMode(ev, false)
}

// pushOnLoop is push from the connection's gnet event-loop callback. Only this
// form may drain an inline queue synchronously.
func (q *wsDispatchQueue) pushOnLoop(ev wsEvent) bool {
	return q.pushMode(ev, true)
}

func (q *wsDispatchQueue) pushMode(ev wsEvent, onLoop bool) bool {
	q.mu.Lock()
	if q.sealed {
		q.mu.Unlock()
		return true // already closed; the event is not an error, just moot
	}
	switch ev.kind {
	case wsEvClose:
		q.sealed = true
	case wsEvConnect:
		// Always accepted: it is the first event of the connection.
	default:
		if len(q.queue) >= wsDispatchQueueDepth {
			q.mu.Unlock()
			return false
		}
	}
	q.queue = append(q.queue, ev)

	start := !q.running
	if start {
		q.running = true
	}
	q.mu.Unlock()

	if start {
		// Counted before the drain is dispatched, for the same reason
		// Breeze.dispatch counts before Submit: between the two, the events are
		// queued with no consumer running yet, and a shutdown that sampled the
		// counter there would decide the handler had already been told
		// everything it was owed.
		if q.inflight != nil {
			q.inflight.Add(1)
		}
		q.startDrain(onLoop)
	}
	return true
}

// startDrain runs an inline drain on the owning event loop, or a queued drain on
// the worker pool with a goroutine fallback when the pool will not take it.
//
// The fallback is not a nicety. A dropped drain is not like a dropped task: this
// queue has already set running, so no later push will start another consumer,
// and every event on the connection — including the close event Breeze.Stop waits
// for — would sit undelivered for the rest of its life. A pool that has been shut
// down refuses silently, and an OverflowReject pool refuses when full, so both are
// reachable without any bug on the application's part.
//
// A goroutine consumer is as correct as a pool worker here: what preserves order
// is that there is exactly one drain, not where it runs — which is also why the
// no-pool path below has always been a goroutine.
func (q *wsDispatchQueue) startDrain(onLoop bool) {
	if q.inline {
		if onLoop {
			q.drain()
			return
		}
		// Close and connect can originate on the upgrade, shutdown, or timer
		// goroutine. Wake runs this callback on the connection's own loop, so an
		// inline handler never runs concurrently with traffic for that connection.
		if c, ok := q.wc.conn.(interface {
			Wake(gnetplus.AsyncCallback) error
		}); ok {
			err := c.Wake(func(gnetplus.Conn, error) error {
				q.drain()
				return nil
			})
			if err == nil {
				return
			}
		}
		// A loop already torn down cannot accept Wake. Retain the ordered-queue
		// fallback and, crucially, release Stop's inflight reference.
		go q.drain()
		return
	}
	if q.pool != nil && q.pool.SubmitErr(q.drain) == nil {
		return
	}
	go q.drain()
}

// drain delivers events until the queue is empty.
//
// The handler runs outside the lock: it is application code, it may call back into
// this connection, and holding the lock across it would deadlock a handler that
// sends and then closes.
func (q *wsDispatchQueue) drain() {
	// Both exits below are covered, including the one after a close event, and
	// call already contains a panicking handler — so the counter cannot be left
	// held by a drain that is no longer running.
	if q.inflight != nil {
		defer q.inflight.Add(-1)
	}

	for {
		q.mu.Lock()
		if len(q.queue) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		ev := q.queue[0]
		// The slot is cleared so the event's payload is not kept alive by the
		// backing array after delivery.
		q.queue[0] = wsEvent{}
		q.queue = q.queue[1:]
		q.mu.Unlock()

		q.call(ev)

		if ev.kind == wsEvClose {
			// Nothing is queued after a close, so there is nothing left to drain.
			// running stays true, which is correct: it stops a late push from
			// starting a second drain.
			return
		}
	}
}

// call invokes the handler for one event, containing a panic.
//
// This has to be here rather than relying on WorkerPool.runTask's own recover.
// Under the old design each message was its own pool task, so a panicking handler
// killed that task and nothing else. Now one drain delivers many messages, and a
// panic escaping it would unwind past the loop with running still true — leaving
// the connection permanently undrained, every later message queued behind a
// consumer that no longer exists. That is a worse failure than the panic.
//
// The message matches WorkerPool's own, since this is the same class of event and
// an operator grepping for it should find both.
func (q *wsDispatchQueue) call(ev wsEvent) {
	var budget time.Duration
	var started time.Time
	if q.inline && q.st != nil && q.st.route != nil {
		budget = q.st.route.handlerBudget
		if budget > 0 {
			started = time.Now()
		}
	}
	defer func() {
		if budget > 0 {
			elapsed := time.Since(started)
			if elapsed > budget && q.wc.hub != nil {
				q.wc.hub.recordSlowHandler(elapsed)
			}
		}
		if r := recover(); r != nil {
			if q.wc.hub != nil {
				q.wc.hub.handlerPanics.Add(1)
			}
			fmt.Printf("[Breeze][WebSocket][PANIC] %v\n%s\n", r, debug.Stack())
		}
	}()

	switch ev.kind {
	case wsEvConnect:
		q.handler.OnConnect(q.wc)
	case wsEvClose:
		q.handler.OnClose(q.wc, ev.code, ev.reason)
	case wsEvPing:
		if h, ok := q.handler.(WSPingHandler); ok {
			h.OnPing(q.wc, ev.payload)
		}
	case wsEvPong:
		if h, ok := q.handler.(WSPongHandler); ok {
			h.OnPong(q.wc, ev.payload)
		}
	case wsEvWrite:
		// write, not writeOnLoop: this drain may be the goroutine fallback, and
		// AsyncWrite is the one that is safe from anywhere. It also keeps the frame
		// behind whatever the handlers before it sent.
		_ = q.wc.write(ev.payload)
	default:
		q.message(ev)
	}
}

// message delivers one data message, inflating it first when it arrived compressed.
//
// Inflating happens on the queue's drain: a pool worker in queued mode, or the
// connection's event loop when the route explicitly opts into inline execution.
// The queue is per connection and single-consumer, so message order is preserved.
func (q *wsDispatchQueue) message(ev wsEvent) {
	if q.failed {
		return
	}
	payload := ev.payload
	if ev.deflate {
		out, err := wsInflateWithRatio(payload, q.st.maxPayload, q.st.route.inflateRatio)
		if err != nil {
			q.failed = true
			if errors.Is(err, errWSInflateTooLarge) {
				if q.wc.hub != nil {
					q.wc.hub.inflateRejected.Add(1)
				}
				q.wc.Close(WsCloseMessageTooBig, "message too large")
			} else {
				q.wc.Close(WsCloseInvalidFramePayloadData, "invalid compressed data")
			}
			return
		}
		payload = out
		if ev.opcode == wsOpText && q.st.route.checkUTF8 && !utf8.Valid(payload) {
			q.failed = true
			q.wc.Close(WsCloseInvalidFramePayloadData, "invalid UTF-8")
			return
		}
	}
	q.handler.OnMessage(q.wc, ev.opcode, payload)
}

// wsMaxPayloadDefault is 4 MiB — enough for most real-world messages while
// guarding against memory exhaustion attacks.
const wsMaxPayloadDefault = 4 << 20

// WebSocket close status codes (RFC 6455 §7.4.1)
//
// These codes are sent in Close frames to indicate the reason for closing
// the connection. Applications may use these codes or define custom ones
// in the 3000-3999 and 4000-4999 ranges.
const (
	WsCloseNormalClosure           = 1000 // Normal closure; normal shutdown
	WsCloseGoingAway               = 1001 // Endpoint is going away (browser tab closed, etc.)
	WsCloseProtocolError           = 1002 // Protocol error; endpoint terminated due to error
	WsCloseUnsupportedData         = 1003 // Received data of unsupported type
	WsCloseNoStatusRcvd            = 1005 // Reserved; must not be set in Close frame
	WsCloseAbnormalClosure         = 1006 // Reserved; abnormal closure (no Close frame received)
	WsCloseInvalidFramePayloadData = 1007 // Invalid frame payload data (e.g., invalid UTF-8)
	WsClosePolicyViolation         = 1008 // Policy violation (e.g., authorization failure)
	WsCloseMessageTooBig           = 1009 // Message too large for endpoint to process
)

// Further close codes the registry defines (RFC 6455 §7.4.1 and the IANA
// WebSocket Close Code registry). They are valid to send and to receive.
const (
	WsCloseMandatoryExtension = 1010 // Client expected an extension the server did not negotiate
	WsCloseInternalError      = 1011 // Server hit an unexpected condition
	WsCloseServiceRestart     = 1012 // Server is restarting; reconnect
	WsCloseTryAgainLater      = 1013 // Server is overloaded; reconnect later
	WsCloseBadGateway         = 1014 // A gateway got an invalid response upstream
)

// ─── Breeze extension ────────────────────────────────────────────────────────

// wsConns maps fd → *wsConnState for every active WebSocket connection.
// We use a separate sync.Map (not the HTTP bufs map) so the two code paths
// never interfere and the WebSocket fast path avoids touching HTTP state.
//
// WSHub is the shared hub exposed via s.WSHub for broadcast operations.
//
// wsHandlers maps a route pattern (e.g. "/ws") to the WSHandler registered
// via s.WebSocket(). Looked up once per upgrade to avoid repeated router calls.

// initWS lazily initialises WebSocket fields on the Breeze engine.
// Called by WebSocket() before the server starts, not on the hot path.
func (s *Breeze) initWS() {
	if s.wsHub == nil {
		s.wsHub = newWSHub(s.Pool)
		// The hub only exists once a WebSocket endpoint has been declared, so
		// this is the first moment there is anything to report.
		diag.Register(diagWebSocket, s.webSocketProbe)
	}
	if s.wsHandlers == nil {
		s.wsHandlers = make(map[string]WSHandler)
	}
	if s.wsRoutes == nil {
		s.wsRoutes = make(map[string]*wsRoute)
	}
}

// WebSocket registers a WebSocket endpoint at the given path and returns
// the shared WSHub, which is created on the first call and reused for all
// subsequent WebSocket routes.
func (s *Breeze) WebSocket(path string, handler WSHandler) *WSHub {
	return s.WebSocketWithOptions(path, handler, WSOptions{})
}

// WebSocketInline registers an endpoint whose callbacks run on its event loop.
// See WSOptions.Inline for the mandatory non-blocking handler contract. The guard
// and HTTP upgrade still run on a worker, as they do for every WebSocket route.
func (s *Breeze) WebSocketInline(path string, handler WSHandler) *WSHub {
	return s.WebSocketWithOptions(path, handler, WSOptions{Inline: true})
}

// WebSocketInlineWithGuard is WebSocketInline with a pre-upgrade HTTP guard.
func (s *Breeze) WebSocketInlineWithGuard(path string, guard func(*Context) bool, handler WSHandler) *WSHub {
	return s.WebSocketWithOptions(path, handler, WSOptions{Inline: true, Guard: guard})
}

// WebSocketWithGuard registers a WebSocket endpoint with an optional HTTP
// handshake guard. The guard runs before the RFC 6455 upgrade while the
// original HTTP request headers are still available, so authentication and
// authorization can be enforced without exposing them through WSConn.
// A false return sends HTTP 401 and does not upgrade the connection.
func (s *Breeze) WebSocketWithGuard(path string, guard func(*Context) bool, handler WSHandler) *WSHub {
	return s.WebSocketWithOptions(path, handler, WSOptions{Guard: guard})
}

// WebSocketWithOptions registers a WebSocket endpoint with the full set of
// per-endpoint settings: subprotocols, origin policy, message size, compression,
// heartbeat, close timeout and send-buffer limit. See [WSOptions]. It returns the
// shared WSHub like [Breeze.WebSocket], and panics on an invalid option.
func (s *Breeze) WebSocketWithOptions(path string, handler WSHandler, opts WSOptions) *WSHub {
	route := newWSRoute(handler, opts)
	s.initWS()
	s.wsHandlers[path] = handler
	s.wsRoutes[path] = route
	// upgradeHandler reads from the route it is given, so each registration is
	// independent.
	// We always append to the router; Find() returns the first match, so only
	// the first registration is actually reachable unless paths differ.
	//
	// Registered as BLOCKING so the handshake never runs on a gnet event-loop
	// goroutine. OnUpgrade and the guard are arbitrary application code that may
	// open a database connection, take a lock, or otherwise block. Running that
	// inline would stall every connection pinned to that reactor for its duration.
	// Upgrades happen once per connection, so the pool hop costs nothing
	// measurable.
	s.Router.HandleBlocking(GET, path, s.upgradeHandler(path, route))
	return s.wsHub
}

// Hub returns the shared WSHub for broadcast / count operations.
// Returns nil if no WebSocket routes have been registered.
func (s *Breeze) Hub() *WSHub {
	return s.wsHub
}

// ─── Upgrade handler ─────────────────────────────────────────────────────────

// upgradeHandler returns an HTTP HandlerFunc that performs the RFC 6455
// WebSocket opening handshake and transitions the connection to WS mode.
//
// Checks performed:
//  1. The endpoint's Guard, if any (401).
//  2. Method must be GET (405).
//  3. "Upgrade: websocket" header must be present (case-insensitive).
//  4. "Connection: Upgrade" header must be present.
//  5. "Sec-WebSocket-Version" must be 13 (426).
//  6. "Sec-WebSocket-Key" must be a base64-encoded 16-byte nonce.
//  7. The endpoint's origin policy, if it set one (403).
//
// Origin is not checked unless the endpoint asks for it with WSOptions.CheckOrigin
// or WSOptions.AllowedOrigins. A CORS middleware does not do it: browsers apply CORS
// to fetch and XHR and never to a WebSocket handshake, so only this server can
// refuse one. An endpoint that authenticates with cookies should set a policy.
func (s *Breeze) upgradeHandler(path string, route *wsRoute) HandlerFunc {
	handler := route.handler
	guard := route.opts.Guard
	return func(ctx *Context) error {
		req := ctx.Req

		// A shutdown that has already swept the connection registry must not
		// then acquire a connection it will never sweep: this one would be
		// registered after Stop collected its list, so its handler would only
		// ever hear about the close from gnet's force-close, with 1006 and after
		// Stop had returned. New connections are refused in OnOpen, but an
		// upgrade can also arrive on a keep-alive connection accepted before the
		// shutdown began, which is the case this covers.
		if s.stopping.Load() {
			ctx.Status(503)
			return ctx.WriteString("Service Unavailable: server shutting down")
		}

		if guard != nil && !guard(ctx) {
			ctx.Status(401)
			ctx.SetHeader("Connection", "close")
			return ctx.WriteString("Unauthorized")
		}

		if req.Method != GET {
			ctx.Status(405)
			return ctx.WriteString("Method Not Allowed")
		}
		if !headerHasToken(req.Header["upgrade"], "websocket") {
			ctx.Status(400)
			return ctx.WriteString("Bad Request: expected Upgrade: websocket")
		}
		if !headerHasToken(req.Header["connection"], "upgrade") {
			ctx.Status(400)
			return ctx.WriteString("Bad Request: expected Connection: Upgrade")
		}
		if req.Header["sec-websocket-version"] != "13" {
			ctx.Status(426)
			ctx.SetHeader("Sec-WebSocket-Version", "13")
			return ctx.WriteString("Upgrade Required")
		}
		key := strings.TrimSpace(req.Header["sec-websocket-key"])
		decodedKey, err := base64.StdEncoding.DecodeString(key)
		if err != nil || len(decodedKey) != 16 {
			ctx.Status(400)
			return ctx.WriteString("Bad Request: invalid Sec-WebSocket-Key")
		}
		if !route.originAllowed(ctx) {
			ctx.Status(403)
			return ctx.WriteString("Forbidden: origin not allowed")
		}

		remoteIP := ctx.ClientIP().String()
		allowed, ipLimited := route.admit(remoteIP)
		if !allowed {
			if ipLimited {
				s.wsHub.ipRejected.Add(1)
			} else {
				s.wsHub.routeRejected.Add(1)
			}
			ctx.Status(503)
			return ctx.WriteString("Service Unavailable: WebSocket connection limit")
		}
		admissionInstalled := false
		defer func() {
			if !admissionInstalled {
				route.release(remoteIP)
			}
		}()

		subprotocol := route.selectSubprotocol(req.Header["sec-websocket-protocol"])
		var (
			deflate    *wsDeflateConfig
			extensions string
		)
		if route.deflate != nil && negotiateWSDeflate(req.Header["sec-websocket-extensions"]) {
			deflate, extensions = route.deflate, wsDeflateResponse
			s.wsHub.deflateNegotiated.Add(1)
		}
		if subprotocol != "" {
			s.wsHub.subprotocols.Add(1)
		}

		wc := &WSConn{
			conn:           ctx.Conn,
			hub:            s.wsHub,
			id:             wsConnSeq.Add(1),
			subprotocol:    subprotocol,
			deflate:        deflate,
			maxBuffered:    route.maxBuffered,
			outboundPolicy: route.opts.OutboundPolicy,
			remote:         ctx.RemoteAddr(),
		}
		state := &wsConnState{
			s:          s,
			fd:         ctx.Conn.Fd(),
			wc:         wc,
			route:      route,
			maxPayload: route.maxPayload,
			remoteIP:   remoteIP,
		}
		state.admitted.Store(true)
		state.lastRecv.Store(time.Now().UnixNano())
		state.dispatch = &wsDispatchQueue{
			wc:       wc,
			st:       state,
			handler:  handler,
			pool:     s.Pool,
			inflight: &s.inflight,
			inline:   route.opts.Inline,
		}
		wc.state = state

		if route.opts.OnUpgrade != nil {
			route.opts.OnUpgrade(ctx, wc)
		}

		// From here the handler is owed OnConnect first. The queue is held so that
		// it is first however quickly the peer answers the 101, and released only
		// after the 101 is queued, so nothing OnConnect sends can precede it.
		q := state.dispatch
		q.hold()
		defer q.release()
		q.push(wsEvent{kind: wsEvConnect})

		s.wsConns.Store(state.fd, state)
		s.wsCount.Add(1)
		s.wsHub.register(wc)
		admissionInstalled = true

		// Send 101 Switching Protocols — suppress normal response path.
		// The write is queued on the event loop; a failure here means the
		// connection is already gone, which OnClose reports. There is nothing
		// useful to do with the error at this point in the upgrade.
		_ = ctx.Conn.AsyncWrite(wsHandshakeResponse(key, subprotocol, extensions), nil)
		ctx.Res = nil // prevent Breeze from writing an additional response

		return nil
	}
}

// ─── Traffic routing ─────────────────────────────────────────────────────────

// isWSConn checks whether the given fd is a promoted WebSocket connection.
//
// Callers on the request path must gate this behind a wsCount check — the
// sync.Map Load boxes fd into an interface and allocates for any descriptor
// above 255.
func (s *Breeze) isWSConn(fd int) (*wsConnState, bool) {
	v, ok := s.wsConns.Load(fd)
	if !ok {
		return nil, false
	}
	return v.(*wsConnState), true
}

// handleWSTraffic processes incoming bytes for an already-upgraded connection.
// It is called from OnTraffic when isWSConn returns true.
//
// Frame handling:
//   - Control frames (Ping/Pong/Close) are handled inline (they are never
//     fragmented per RFC 6455 §5.5 and have a tiny payload ≤ 125 B).
//   - Data frames go through defragmentation (continuation support) and are
//     dispatched to the handler via the worker pool.
//   - A Close frame triggers graceful shutdown: we send a Close echo, call
//     OnClose, and clean up state.
//
// # Writing from here
//
// Everything this function sends goes through AsyncWrite and the socket is closed
// with Conn.Close, never by returning gnetplus.Close. They are not equivalent: the
// action closes the connection as soon as OnTraffic returns, and AsyncWrite only
// queues the write on the event loop for afterwards, so the frame was discarded
// and the peer saw a bare connection drop instead of a Close frame — it reported
// 1006 for a close it had asked for, and a protocol error carried no code at all.
// Conn.Close is queued behind the writes, and gnet flushes the outbound buffer
// before it closes the descriptor.
//
// # After this side has started closing
//
// A connection this side has sent a Close on (a handler's Close, or a protocol
// error found here) stays open until the peer's Close arrives or CloseTimeout
// passes. Meanwhile data frames are parsed and discarded — the stream is still in
// step — and only a Close ends the wait. If a frame cannot be parsed the stream is
// no longer in step, and the connection goes deaf: input is not interpreted again,
// except that the start of each read is checked for a Close frame, which a peer
// answering our Close sends as its own segment.
func (s *Breeze) handleWSTraffic(c gnetplus.Conn, state *wsConnState) gnetplus.Action {
	wc := state.wc

	raw, _ := c.Next(-1)
	if len(raw) == 0 {
		return gnetplus.None
	}
	if state.finished.Load() {
		return gnetplus.None // the connection is over; whatever still arrives is discarded
	}
	state.lastRecv.Store(coarseNow())

	if state.deaf {
		s.scanDeaf(c, state, raw)
		return gnetplus.None
	}

	// Parse straight out of gnet's read buffer when no fragment is left over
	// from the previous event: a frame that arrives whole — the common case — is
	// then not copied at all. Only a split frame is carried in state.rxBuf, and
	// only its undecoded tail is copied, at the end of this function.
	carried := len(state.rxBuf) > 0
	buf := raw
	if carried {
		state.rxBuf = append(state.rxBuf, raw...)
		buf = state.rxBuf
	}

	allowRSV1 := wc.deflate != nil
	route := state.route

frames:
	for len(buf) > 0 {
		frame, consumed := parseWSFrameOpts(buf, route.maxFragment, true, allowRSV1)
		if consumed < 0 {
			code, reason := uint16(WsCloseProtocolError), "protocol error"
			if consumed == wsParseTooBig {
				s.wsHub.messageTooBig.Add(1)
				code, reason = WsCloseMessageTooBig, "message too large"
			} else {
				s.wsHub.protocolErrors.Add(1)
			}
			wc.Close(code, reason) // a no-op if this side is already closing
			state.goDeaf()
			buf = nil
			break frames
		}
		if frame == nil {
			break // wait for more data
		}
		buf = buf[consumed:]
		closing := wc.closed.Load()

		switch frame.opcode {
		case wsOpPing:
			// RFC 6455 §5.5.2: respond with Pong, same payload.
			payload := frame.payload
			frame.release()
			if !closing {
				if route.opts.Inline {
					// Behind a message whose handler has not run yet, the Pong waits
					// its turn in the queue; otherwise it is written here.
					if pong := buildWSFrame(wsOpPong, payload); !state.dispatch.deferWrite(pong) {
						_ = wc.writeOnLoop(pong)
					}
				} else {
					_ = wc.write(buildWSFrame(wsOpPong, payload))
				}
				if route.wantPing {
					state.dispatch.pushOnLoop(wsEvent{kind: wsEvPing, payload: payload})
				}
			}

		case wsOpPong:
			// Unsolicited or not, a Pong is evidence the peer is alive, which
			// handleWSTraffic has already recorded; it is only passed on to a
			// handler that asked.
			payload := frame.payload
			frame.release()
			if !closing && route.wantPong {
				state.dispatch.pushOnLoop(wsEvent{kind: wsEvPong, payload: payload})
			}

		case wsOpClose:
			payload := frame.payload
			frame.release()
			code, reason, ok := wsParseClosePayload(payload)
			switch {
			case !ok:
				// An invalid code or reason must never be reflected back as an
				// invalid Close frame. The peer has already begun closing, so
				// there is no answer to wait for.
				wc.closeNow(WsCloseProtocolError, "invalid close payload")
			case closing:
				// The peer's answer to our Close, or a Close that crossed it:
				// the handshake is complete. The handler hears what this side
				// closed with, since that is the reason the connection ended.
				localCode, localReason := state.closeInfo()
				s.finishWS(c, state, localCode, localReason)
			default:
				// RFC 6455 §5.5.1: answer with a Close frame, typically echoing
				// the status code, then close the socket — the server closes
				// first. Losing the swap means a handler's Close got in just
				// ahead of this frame and has already sent ours.
				if !wc.closed.Swap(true) {
					_ = c.AsyncWrite(buildWSFrame(wsOpClose, payload), nil)
				}
				s.finishWS(c, state, code, reason)
			}
			state.goDeaf()
			buf = nil
			break frames

		case wsOpText, wsOpBinary, wsOpContinuation:
			if closing {
				frame.release()
				continue // this side has sent Close; data is no longer wanted
			}
			if code, reason := state.onData(frame); code != 0 {
				if code == WsCloseMessageTooBig {
					s.wsHub.messageTooBig.Add(1)
				} else {
					s.wsHub.protocolErrors.Add(1)
				}
				wc.Close(code, reason)
			}

		default:
			// Unreachable: the parser refuses every other opcode. Kept so a
			// future opcode added there cannot be silently ignored here.
			frame.release()
			wc.Close(WsCloseUnsupportedData, "unsupported opcode")
		}
	}

	// Keep the undecoded tail for the next event.
	switch {
	case len(buf) == 0:
		state.rxBuf = nil
	case carried:
		// buf is a suffix of state.rxBuf: reslice, and compact if the unused
		// prefix has grown large.
		if cap(buf)-len(buf) > compactThreshold {
			compact := make([]byte, len(buf))
			copy(compact, buf)
			buf = compact
		}
		state.rxBuf = buf
	default:
		// buf still aliases gnet's read buffer, which is reused as soon as this
		// call returns, so the tail has to be copied out.
		state.rxBuf = append(state.rxBuf[:0], buf...)
	}

	return gnetplus.None
}

// scanDeaf looks for the peer's Close at the start of a read on a connection whose
// stream can no longer be parsed. A peer answering our Close sends it as a segment
// of its own, so it begins a read; anything else is dropped.
func (s *Breeze) scanDeaf(c gnetplus.Conn, state *wsConnState, raw []byte) {
	f, n := parseWSFrameOpts(raw, wsMaxControlPayload, true, state.wc.deflate != nil)
	if f == nil || n <= 0 {
		return
	}
	payload := f.payload
	isClose := f.opcode == wsOpClose
	f.release()
	if !isClose {
		return
	}
	if _, _, ok := wsParseClosePayload(payload); !ok {
		return
	}
	code, reason := state.closeInfo()
	s.finishWS(c, state, code, reason)
}

// finishWS ends a connection whose closing handshake is complete: the handler is
// told, the registry entry is dropped and the socket is closed.
func (s *Breeze) finishWS(c gnetplus.Conn, state *wsConnState, code uint16, reason string) {
	s.cleanupWSOnLoop(state.fd, state.wc, state, code, reason)
	_ = c.Close()
}

// forceCloseWS ends a connection without waiting for the peer any longer: the
// close timer fired, or the application called Terminate. The handler is told what
// this side closed with.
func (s *Breeze) forceCloseWS(state *wsConnState) {
	if state.finished.Load() {
		return // already finished by another path; the socket is theirs to close
	}
	code, reason := state.closeInfo()
	s.cleanupWS(state.fd, state.wc, state, code, reason)
	_ = state.wc.conn.Close()
}

// terminateWS is forceCloseWS under the name WSConn.Terminate reads best with.
func (s *Breeze) terminateWS(state *wsConnState) { s.forceCloseWS(state) }

// onData feeds one data frame into message assembly. It returns a close code and
// reason when the frame must fail the connection, and zero when it was accepted.
//
// The frame is released here whatever the outcome.
//
// A text message is checked for UTF-8 as it arrives (RFC 6455 §8.1): the whole
// message when it is one frame, and each fragment as it comes otherwise, so a
// fragment that can never become valid fails the connection immediately and not
// after the rest of the message has been buffered. A compressed message is checked
// after it has been inflated, by the dispatch queue.
func (st *wsConnState) onData(f *wsFrame) (uint16, string) {
	if f.opcode != wsOpContinuation {
		if st.fragOp != 0 {
			f.release()
			return WsCloseProtocolError, "new data frame during fragmentation"
		}
		payload, op, compressed := f.payload, f.opcode, f.rsv1
		if f.fin {
			f.release()
			if op == wsOpText && !compressed && st.route.checkUTF8 && !utf8.Valid(payload) {
				return WsCloseInvalidFramePayloadData, "invalid UTF-8"
			}
			st.deliver(op, payload, compressed)
			return 0, ""
		}
		// Begin a fragmented message. The frame's payload is already a private
		// copy, so it becomes the start of the buffer without another one.
		f.release()
		st.fragOp, st.fragDeflate, st.fragBuf, st.fragChecked = op, compressed, payload, 0
		return st.checkFragUTF8()
	}

	if st.fragOp == 0 {
		f.release()
		return WsCloseProtocolError, "unexpected continuation"
	}
	if len(st.fragBuf) > st.maxPayload-len(f.payload) {
		f.release()
		return WsCloseMessageTooBig, "message too large"
	}
	st.fragBuf = append(st.fragBuf, f.payload...)
	fin := f.fin
	f.release()
	if !fin {
		return st.checkFragUTF8()
	}

	// The message is complete: hand the buffer over, and start the next message
	// from nothing. fragOp is reset here — leaving it set made the next data frame
	// look like a new message interleaved with this one, and the connection was
	// failed on the first message that followed any fragmented one.
	payload, op, compressed, checked := st.fragBuf, st.fragOp, st.fragDeflate, st.fragChecked
	st.fragBuf, st.fragOp, st.fragDeflate, st.fragChecked = nil, 0, false, 0
	if op == wsOpText && !compressed && st.route.checkUTF8 {
		if _, ok := wsUTF8Advance(payload[checked:], true); !ok {
			return WsCloseInvalidFramePayloadData, "invalid UTF-8"
		}
	}
	st.deliver(op, payload, compressed)
	return 0, ""
}

// checkFragUTF8 validates what has arrived of a fragmented text message since the
// last call, leaving an incomplete trailing rune for the next fragment to finish.
func (st *wsConnState) checkFragUTF8() (uint16, string) {
	if st.fragOp != wsOpText || st.fragDeflate || !st.route.checkUTF8 {
		return 0, ""
	}
	n, ok := wsUTF8Advance(st.fragBuf[st.fragChecked:], false)
	if !ok {
		return WsCloseInvalidFramePayloadData, "invalid UTF-8"
	}
	st.fragChecked += n
	return 0, ""
}

// deliver hands a complete message to the connection's ordered queue.
//
// Per-connection FIFO, not merely one-at-a-time: see wsDispatchQueue for why the
// worker pool cannot be handed each message directly, and why a mutex would not
// have been enough.
//
// A full queue closes the connection. The alternative is dropping the message,
// which would silently break a protocol the handler is trying to parse — a peer
// that has outrun its handler by wsDispatchQueueDepth messages is better told than
// quietly given a stream with holes in it.
func (st *wsConnState) deliver(opcode byte, payload []byte, compressed bool) {
	if st.dispatch.pushOnLoop(wsEvent{kind: wsEvMessage, opcode: opcode, payload: payload, deflate: compressed}) {
		return
	}
	st.wc.Close(WsCloseMessageTooBig, "receive queue full")
}

// cleanupWS ends a WebSocket connection as far as the application is concerned: the
// hub forgets it, and the handler is told through the same ordered queue as messages.
//
// The close goes through that queue, not around it, so OnClose runs after every
// message already delivered rather than racing them on another pool worker. An
// application that tears down per-connection state in OnClose would otherwise be
// handed a message after that state was gone.
//
// It is idempotent, because the paths into it overlap: a Close frame, the close
// timer and gnet's own OnClose can all arrive for one connection. The first one
// decides the code the handler is told.
//
// The registry entry is deliberately left in place. The socket is closed behind the
// frames still queued for it, which is a moment later, and until it is closed more
// bytes can arrive; with the entry gone they would be routed to the HTTP parser
// and answered with a 400 on a WebSocket connection. With the entry present they
// reach handleWSTraffic, which discards them. OnClose removes it (dropWSConn), and
// every caller of cleanupWS closes the socket, so one always follows.
func (s *Breeze) cleanupWS(fd int, wc *WSConn, state *wsConnState, code uint16, reason string) {
	s.cleanupWSMode(fd, wc, state, code, reason, false)
}

func (s *Breeze) cleanupWSOnLoop(fd int, wc *WSConn, state *wsConnState, code uint16, reason string) {
	s.cleanupWSMode(fd, wc, state, code, reason, true)
}

func (s *Breeze) cleanupWSMode(fd int, wc *WSConn, state *wsConnState, code uint16, reason string, onLoop bool) {
	wc.closed.Store(true)
	state.finish()
	if state.admitted.Swap(false) {
		state.route.release(state.remoteIP)
	}
	s.wsHub.unregister(wc)
	// push seals the queue, so this is idempotent for the same reason: the first
	// close event wins and the rest are moot.
	ev := wsEvent{kind: wsEvClose, code: code, reason: reason}
	if onLoop {
		state.dispatch.pushOnLoop(ev)
	} else {
		state.dispatch.push(ev)
	}
}

// dropWSConn removes a connection's registry entry, once its socket is closed.
//
// CompareAndDelete, not a plain delete: a descriptor number is reused as soon as the
// kernel closes it, so a late call here must not remove the entry of the connection
// that now owns the number. Decrementing only when an entry was actually removed
// keeps wsCount from drifting negative and silently re-enabling the map lookup on
// the HTTP fast path.
func (s *Breeze) dropWSConn(fd int, state *wsConnState) {
	if s.wsConns.CompareAndDelete(fd, state) {
		s.wsCount.Add(-1)
	}
}

// wsPingFrame is the heartbeat Ping: an empty payload, shared by every connection
// because a server's frames are not masked and nothing in it varies.
var wsPingFrame = buildWSFrame(wsOpPing, nil)

// sweepWS is the WebSocket heartbeat. It runs from OnTick, so its resolution is the
// engine's tick interval.
//
// A connection that has been quiet for PingInterval is pinged, and its answer — any
// frame at all — restarts both clocks. One that has sent nothing for IdleTimeout is
// closed.
//
// "Nothing for IdleTimeout" is measured on a clock that is only as fresh as the last
// tick, and a ping cannot go out more often than a tick either, so a timeout shorter
// than a tick could never be met even by a peer answering every ping: the check would
// close a healthy connection for being quiet between two sweeps. A tick of slack is
// therefore added, which makes the timeout mean "IdleTimeout, give or take one tick"
// and keeps any setting at least a full cycle away from a false positive. The cost is
// one pass over the registry per tick, and a connection whose endpoint set neither
// option is skipped before anything is read.
func (s *Breeze) sweepWS(now int64) {
	tick := int64(s.tickInterval())
	s.wsConns.Range(func(_, v any) bool {
		st, ok := v.(*wsConnState)
		if !ok || st.finished.Load() {
			return true
		}
		r := st.route
		if r.pingEvery == 0 && r.idleTimeout == 0 {
			return true
		}
		wc := st.wc
		if wc.closed.Load() {
			return true // closing already; the close timer owns it
		}

		last := st.lastRecv.Load()
		if r.pingEvery > 0 {
			ref := max(last, st.lastPing.Load())
			if now-ref >= r.pingEvery {
				st.lastPing.Store(now)
				_ = wc.conn.AsyncWrite(wsPingFrame, nil)
				s.wsHub.pingsSent.Add(1)
			}
		}
		if r.idleTimeout > 0 && now-last > r.idleTimeout+tick {
			s.wsHub.idleClosed.Add(1)
			wc.closeNow(WsCloseGoingAway, "idle timeout")
		}
		return true
	})
}

// wsParseClosePayload validates the payload of a received Close frame: empty, or a
// valid status code (RFC 6455 §7.4) optionally followed by a UTF-8 reason. An
// empty payload reads as 1000, as parseClosePayload has always reported it.
func wsParseClosePayload(p []byte) (code uint16, reason string, ok bool) {
	switch len(p) {
	case 0:
		return WsCloseNormalClosure, "", true
	case 1:
		return 0, "", false
	}
	code = uint16(p[0])<<8 | uint16(p[1])
	if !validWSCloseCode(code) || (len(p) > 2 && !utf8.Valid(p[2:])) {
		return 0, "", false
	}
	return code, string(p[2:]), true
}

func headerHasToken(value, wanted string) bool {
	for _, part := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(part), wanted) {
			return true
		}
	}
	return false
}

// ─── WSHub fields injected into Breeze ───────────────────────────────────────

// wsHubFields are embedded by value into Breeze to avoid a separate allocation.
// We use a separate unexported struct to keep breeze.go clean.
type wsHubFields struct {
	wsHub      *WSHub
	wsHandlers map[string]WSHandler
	wsRoutes   map[string]*wsRoute
	wsConns    sync.Map // fd(int) → *wsConnState

	// wsCount is the number of entries in wsConns, maintained alongside it so
	// OnTraffic can skip the map on a server that has no WebSocket
	// connections — which is every purely-HTTP server, and every other server
	// for the whole request path.
	//
	// The map read is not free the way the old comment claimed. sync.Map keys
	// are interface{}, so Load(fd) boxes an int, and the runtime only has
	// preallocated boxes for values 0-255. On a server busy enough to matter
	// the file descriptors are in the thousands, so that conversion heap
	// allocates — one allocation per request, to look up a key that is almost
	// never there. An atomic load costs nothing and removes it.
	wsCount atomic.Int64
}
