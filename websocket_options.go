package breeze

// websocket_options.go — per-endpoint WebSocket configuration.
//
// WebSocket and WebSocketWithGuard predate this file and still mean exactly what
// they meant: one handler, optionally one guard, every other setting at its
// original value. WebSocketWithOptions is the same registration with the rest of
// the knobs a WebSocket server needs; each is off, or at its previous behaviour, at
// the zero value, so adding one never changes an endpoint that did not ask for it.

import (
	"compress/flate"
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// wsDefaultCloseTimeout is how long a closing handshake waits for the peer's Close
// frame before the socket is closed regardless. It is a protocol grace period, not
// a resource limit: a peer that has been sent a Close frame normally answers within
// a round trip.
const wsDefaultCloseTimeout = 5 * time.Second

// WSOutboundPolicy selects what happens when MaxBufferedAmount would be exceeded.
type WSOutboundPolicy uint8

const (
	// WSOutboundClose1008 preserves the historical policy: fail the slow peer.
	WSOutboundClose1008 WSOutboundPolicy = iota
	// WSOutboundDrop rejects only the new frame; the connection remains open.
	WSOutboundDrop
	// WSOutboundClose1013 tells the peer that the server is overloaded (1013).
	WSOutboundClose1013
)

// WSOptions configures one WebSocket endpoint. The zero value reproduces what
// [Breeze.WebSocket] always did.
type WSOptions struct {
	// Inline delivers this endpoint's callbacks directly on its gnet event loop,
	// without a worker-pool hop. It is opt-in and independent of the HTTP-wide
	// SetInlineExecution switch. Inline callbacks must never block, wait on a lock
	// or channel, perform I/O, or call runtime.Gosched: doing so stalls every
	// connection assigned to that loop. Keep each callback within HandlerBudget.
	// Payload ownership is unchanged: a callback may retain its payload. Public
	// Send remains asynchronous and safe from any goroutine; only protocol frames
	// written by the event loop itself use gnet's direct, non-concurrent Write.
	Inline bool

	// HandlerBudget enables slow-callback diagnostics for an Inline endpoint.
	// A callback that takes longer is counted in the WebSocket diagnostic together
	// with the longest observed callback. It is a detector, not a deadline: Go
	// cannot safely interrupt application code. Zero disables the measurement.
	HandlerBudget time.Duration

	// Guard runs before the upgrade, with the original HTTP request still
	// available, so authentication and authorization can be enforced. A false
	// return sends HTTP 401 and does not upgrade the connection.
	Guard func(*Context) bool

	// OnUpgrade runs once the handshake has been accepted and before the 101 is
	// written, with the request and the new connection. It is the place to read the
	// query string, a cookie or an Authorization header and attach what the handler
	// will need to the connection with SetUserData: the request is not available
	// after the upgrade. It runs on a worker, not on the event loop, so it may block.
	OnUpgrade func(ctx *Context, conn *WSConn)

	// CheckOrigin decides whether a handshake may proceed, for browsers that
	// enforce no same-origin policy on WebSockets themselves. A false return sends
	// HTTP 403. Use [WSSameOrigin] to accept only pages served from this host.
	//
	// Browsers send an Origin header on every WebSocket handshake and apply CORS to
	// none of them, so any page on any site can open a connection to this server
	// with the visitor's cookies. If the endpoint authenticates by cookie, set one
	// of CheckOrigin or AllowedOrigins; it is the defence against cross-site
	// WebSocket hijacking. The default, as before, is to check nothing.
	CheckOrigin func(*Context) bool

	// AllowedOrigins is the declarative form of CheckOrigin, consulted when
	// CheckOrigin is nil. Each entry is an exact origin ("https://app.example.com"),
	// a host pattern in path.Match syntax ("*.example.com", "localhost:3000"), or "*".
	// A request without an Origin header is not from a browser and is let through,
	// as other WebSocket servers do.
	AllowedOrigins []string

	// Subprotocols lists the application protocols this endpoint speaks, in order
	// of preference. When the client offers one of them, the first match in this
	// list is selected, answered in Sec-WebSocket-Protocol and returned by
	// [WSConn.Subprotocol]. A client that offers none of them is still accepted,
	// with an empty Subprotocol, since whether that matters is the handler's call.
	Subprotocols []string

	// MaxMessageSize is the largest message — after reassembly and decompression —
	// the endpoint accepts. A larger one closes the connection with 1009. Zero is
	// 4 MiB, the limit this endpoint always had.
	MaxMessageSize int

	// MaxFragmentSize caps each incoming frame before reassembly. Zero uses
	// MaxMessageSize. The complete message remains subject to MaxMessageSize.
	MaxFragmentSize int

	// MaxCompressionRatio caps inflated_bytes/compressed_bytes for one compressed
	// message, providing an early zip-bomb bound in addition to MaxMessageSize.
	// Zero disables the ratio check. Values must be at least 1 when set.
	MaxCompressionRatio int

	// MaxConnections and MaxConnectionsPerIP bound accepted connections for this
	// route. Excess upgrades receive HTTP 503 and are not registered. Zero is
	// unlimited. The IP is the remote TCP address, not a spoofable HTTP header.
	MaxConnections      int
	MaxConnectionsPerIP int

	// MaxTopicsPerConnection and MaxTopicSubscribers bound subscription state.
	// Subscribe returns false at a limit. Zero preserves the unlimited default.
	MaxTopicsPerConnection int
	MaxTopicSubscribers    int

	// AllowInvalidUTF8 turns off the check that a text message is valid UTF-8. RFC
	// 6455 requires the check and fails the connection with 1007 when it does not
	// hold, so the default is to perform it; the cost is a pass over each text
	// message at ASCII-scanning speed.
	AllowInvalidUTF8 bool

	// EnableCompression offers permessage-deflate (RFC 7692). It applies only to
	// clients that ask for it, and is negotiated without context takeover so that no
	// connection holds a compressor of its own. See websocket_deflate.go.
	EnableCompression bool

	// CompressionLevel is a compress/flate level, -2 to 9. Zero selects
	// flate.DefaultCompression; flate.BestSpeed (1) is the usual choice for a busy
	// server.
	CompressionLevel int

	// CompressionThreshold is the smallest message that is compressed, in bytes.
	// Each compression has a fixed cost that a short message does not repay, so
	// 128 to 512 is typical. Zero compresses every message that gets smaller.
	CompressionThreshold int

	// PingInterval makes the server send a Ping to a connection that has been
	// silent for this long. Zero sends none. It is checked once per engine tick
	// (one second unless the engine's TickInterval says otherwise), so it cannot be
	// finer than that.
	PingInterval time.Duration

	// IdleTimeout closes a connection from which nothing — data, Ping or Pong — has
	// arrived for this long, with 1001. Zero never does. With PingInterval set a
	// healthy peer answers every ping, so a value of a few intervals separates a
	// dead peer from a quiet one. Like PingInterval it is evaluated once per engine
	// tick, and one tick of slack is added so that no setting can close a connection
	// that is answering its pings: choose a value several ticks long.
	IdleTimeout time.Duration

	// CloseTimeout bounds how long a closing handshake waits for the peer's Close
	// frame once this side has sent its own, before the socket is closed anyway.
	// Zero is five seconds.
	CloseTimeout time.Duration

	// MaxBufferedAmount is the most bytes the server will hold for a peer that is
	// not reading. Zero is unlimited and turns off the accounting. The default
	// policy closes with 1008 and returns ErrWSSlowConsumer.
	MaxBufferedAmount int

	// OutboundPolicy selects drop, close 1008, or close 1013 at the buffered-byte
	// limit. Its zero value preserves close 1008.
	OutboundPolicy WSOutboundPolicy
}

// wsRoute is a WSOptions resolved once at registration, so the upgrade path and
// the event loop read finished values and never re-derive them.
type wsRoute struct {
	handler WSHandler
	opts    WSOptions

	maxPayload    int
	maxFragment   int
	inflateRatio  int
	checkUTF8     bool
	deflate       *wsDeflateConfig // nil: compression is not offered
	pingEvery     int64            // nanoseconds; 0 off
	idleTimeout   int64            // nanoseconds; 0 off
	closeTimeout  time.Duration
	maxBuffered   int64
	handlerBudget time.Duration

	admitMu       sync.Mutex
	ips           map[string]int
	active        atomic.Int64
	accepted      atomic.Int64
	rejectedRoute atomic.Uint64
	rejectedIP    atomic.Uint64

	wantPing, wantPong bool
}

// newWSRoute validates opts and resolves the defaults. A bad value panics: it is a
// programming error found while the application is being wired up, which is the
// same moment http.Handle panics on a bad pattern, and far better than a server
// that starts and quietly does something other than what was configured.
func newWSRoute(handler WSHandler, opts WSOptions) *wsRoute {
	r := &wsRoute{handler: handler, opts: opts, closeTimeout: wsDefaultCloseTimeout}

	if opts.HandlerBudget < 0 {
		panic("breeze: WSOptions.HandlerBudget must not be negative")
	}
	r.handlerBudget = opts.HandlerBudget

	if opts.MaxMessageSize < 0 {
		panic("breeze: WSOptions.MaxMessageSize must not be negative")
	}
	for name, value := range map[string]int{
		"MaxFragmentSize": opts.MaxFragmentSize, "MaxCompressionRatio": opts.MaxCompressionRatio,
		"MaxConnections": opts.MaxConnections, "MaxConnectionsPerIP": opts.MaxConnectionsPerIP,
		"MaxTopicsPerConnection": opts.MaxTopicsPerConnection, "MaxTopicSubscribers": opts.MaxTopicSubscribers,
	} {
		if value < 0 {
			panic("breeze: WSOptions." + name + " must not be negative")
		}
	}
	if opts.MaxCompressionRatio == 0 {
		// Unlimited is the backward-compatible default.
	} else if opts.MaxCompressionRatio < 1 {
		panic("breeze: WSOptions.MaxCompressionRatio must be zero or at least 1")
	}
	if opts.OutboundPolicy > WSOutboundClose1013 {
		panic("breeze: WSOptions.OutboundPolicy is invalid")
	}
	r.maxPayload = wsMaxPayloadDefault
	if opts.MaxMessageSize > 0 {
		r.maxPayload = opts.MaxMessageSize
	}
	r.maxFragment = r.maxPayload
	if opts.MaxFragmentSize > 0 {
		r.maxFragment = opts.MaxFragmentSize
	}
	r.inflateRatio = opts.MaxCompressionRatio
	r.checkUTF8 = !opts.AllowInvalidUTF8

	if opts.EnableCompression {
		level := opts.CompressionLevel
		if level == 0 {
			level = flate.DefaultCompression
		}
		if !wsValidDeflateLevel(level) {
			panic(fmt.Sprintf("breeze: WSOptions.CompressionLevel %d is not a compress/flate level (-2..9)", opts.CompressionLevel))
		}
		if opts.CompressionThreshold < 0 {
			panic("breeze: WSOptions.CompressionThreshold must not be negative")
		}
		r.deflate = &wsDeflateConfig{level: level, threshold: opts.CompressionThreshold}
	}

	for name, d := range map[string]time.Duration{
		"PingInterval": opts.PingInterval, "IdleTimeout": opts.IdleTimeout, "CloseTimeout": opts.CloseTimeout,
	} {
		if d < 0 {
			panic("breeze: WSOptions." + name + " must not be negative")
		}
	}
	r.pingEvery = int64(opts.PingInterval)
	r.idleTimeout = int64(opts.IdleTimeout)
	if opts.CloseTimeout > 0 {
		r.closeTimeout = opts.CloseTimeout
	}

	if opts.MaxBufferedAmount < 0 {
		panic("breeze: WSOptions.MaxBufferedAmount must not be negative")
	}
	r.maxBuffered = int64(opts.MaxBufferedAmount)

	for _, p := range opts.Subprotocols {
		if !wsValidToken(p) {
			panic(fmt.Sprintf("breeze: WSOptions.Subprotocols entry %q is not a valid token", p))
		}
	}
	for _, p := range opts.AllowedOrigins {
		if _, err := path.Match(p, ""); err != nil {
			panic(fmt.Sprintf("breeze: WSOptions.AllowedOrigins pattern %q is malformed: %v", p, err))
		}
	}

	r.wantPing, r.wantPong = wsHandlerWants(handler)
	return r
}

// wsRemoteIP takes the peer address captured by the socket, never X-Forwarded-For.
func wsRemoteIP(remote string) string {
	if host, _, err := net.SplitHostPort(remote); err == nil {
		return host
	}
	return remote
}

// admit reserves one route and (when configured) one per-IP slot atomically.
func (r *wsRoute) admit(remoteIP string) (allowed, ipLimited bool) {
	r.admitMu.Lock()
	defer r.admitMu.Unlock()
	if r.opts.MaxConnections > 0 && r.active.Load() >= int64(r.opts.MaxConnections) {
		r.rejectedRoute.Add(1)
		return false, false
	}
	if r.opts.MaxConnectionsPerIP > 0 && r.ips[remoteIP] >= r.opts.MaxConnectionsPerIP {
		r.rejectedIP.Add(1)
		return false, true
	}
	if r.opts.MaxConnectionsPerIP > 0 {
		if r.ips == nil {
			r.ips = make(map[string]int)
		}
		r.ips[remoteIP]++
	}
	r.active.Add(1)
	r.accepted.Add(1)
	return true, false
}

func (r *wsRoute) release(remoteIP string) {
	r.admitMu.Lock()
	if r.ips[remoteIP] > 0 {
		r.ips[remoteIP]--
		if r.ips[remoteIP] == 0 {
			delete(r.ips, remoteIP)
		}
	}
	r.active.Add(-1)
	r.admitMu.Unlock()
}

// wsHandlerWants reports whether a handler wants the peer's Ping and Pong frames
// queued for it. A WSHandlerFunc has both methods whatever its fields hold, so for
// it the answer is whether the fields are set; queuing a frame for a nil callback
// would cost a queue slot and a worker wakeup per heartbeat to do nothing.
func wsHandlerWants(h WSHandler) (ping, pong bool) {
	if f, ok := h.(*WSHandlerFunc); ok {
		return f != nil && f.Ping != nil, f != nil && f.Pong != nil
	}
	_, ping = h.(WSPingHandler)
	_, pong = h.(WSPongHandler)
	return ping, pong
}

// wsValidToken reports whether s is an RFC 7230 token, which is what a
// subprotocol name must be.
func wsValidToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// selectSubprotocol picks the subprotocol to answer with from the client's
// Sec-WebSocket-Protocol header: the first of the endpoint's own list, in its own
// order of preference, that the client offered. Only a string from the endpoint's
// list is ever returned, so nothing the client sent reaches the response.
func (r *wsRoute) selectSubprotocol(header string) string {
	if len(r.opts.Subprotocols) == 0 || header == "" {
		return ""
	}
	offered := strings.Split(header, ",")
	for _, want := range r.opts.Subprotocols {
		for _, got := range offered {
			if strings.TrimSpace(got) == want {
				return want
			}
		}
	}
	return ""
}

// originAllowed applies the endpoint's origin policy to a handshake.
func (r *wsRoute) originAllowed(ctx *Context) bool {
	if r.opts.CheckOrigin != nil {
		return r.opts.CheckOrigin(ctx)
	}
	if len(r.opts.AllowedOrigins) == 0 {
		return true
	}
	origin := ctx.Req.Header["origin"]
	if origin == "" {
		return true // a browser always sends one; this is some other kind of client
	}
	return wsOriginMatches(origin, r.opts.AllowedOrigins)
}

// WSSameOrigin is a [WSOptions.CheckOrigin] that accepts a handshake only when the
// page that opened it was served from the host being connected to. A request with
// no Origin header is let through.
func WSSameOrigin(ctx *Context) bool {
	origin := ctx.Req.Header["origin"]
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, ctx.Req.Header["host"])
}

// wsOriginMatches reports whether origin is allowed by any of patterns.
func wsOriginMatches(origin string, patterns []string) bool {
	u, err := url.Parse(origin)
	host := ""
	if err == nil {
		host = strings.ToLower(u.Host)
	}
	for _, p := range patterns {
		if p == "*" || strings.EqualFold(p, origin) {
			return true
		}
		if host == "" {
			continue // "null" and other origins with no host match only by name
		}
		if ok, _ := path.Match(strings.ToLower(p), host); ok {
			return true
		}
	}
	return false
}
