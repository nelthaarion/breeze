package breeze

// websocket_client.go — the outbound half of Breeze's WebSocket support.
//
// # What was missing
//
// websocket.go and websocket_engine.go implement the inbound side completely: a
// server accepts a connection, upgrades it, and hands a *WSConn to a WSHandler.
// There was no way for a Breeze process to *dial* a WebSocket server. That is
// the blocker for a peer-to-peer layer, where every node is symmetric — it
// accepts connections from some peers and dials others, and the two kinds have to
// be interchangeable afterwards or the application ends up with two of every code
// path.
//
// # The connection type is shared, deliberately
//
// DialWS returns a *WSConn: the same type the upgrade handler passes to a
// handler. SendBinary, SendText, Send, Close and RemoteAddr are the same methods
// with the same semantics, so a peer table can hold one type and a dispatch loop
// cannot accidentally treat the two differently.
//
// Making that work needed one change to the existing type: WSConn.conn was
// gnetplus.Conn and is now wsRawConn, a three-method interface (AsyncWrite, Close,
// RemoteAddr) that gnetplus.Conn already satisfies. Nothing inbound changed
// behaviourally.
//
// The two roles are not symmetric on the wire, and that is confined to two
// places. A client MUST mask every frame it sends (§5.3) — buildWSFrameMasked —
// and MUST verify Sec-WebSocket-Accept on the handshake (§4.1), which a server
// never does. Everything after the handshake is the same framing code:
// parseWSFrame decodes both directions, since masking is its own inverse.
//
// # Why blocking dial and a goroutine per connection, not gnet
//
// client/client.go dials on gnet and documents why: one event-loop model for both
// directions. This does not, and the reason is that the two cases differ in a way
// that matters.
//
// gnet's client mode delivers reads to an event handler owned by the engine. A
// Breeze server already has an engine, whose handler is Breeze's own OnTraffic,
// dispatching by file descriptor to HTTP or WebSocket state. To dial on that same
// engine, an outbound connection would have to be registered into it and its
// frames routed through the same fd-keyed maps — meaning outbound connections
// would only work inside a running server, and DialWS could not be called by a
// process that does not serve. A P2P node's dial path frequently runs before, or
// entirely without, an inbound listener.
//
// Cost of the choice, since a consumer sizing resource use needs it stated: one
// goroutine per dialled connection, blocked in a read, plus one bufio.Reader
// (4 KiB). At a validator set's scale — tens to low hundreds of peers — that is a
// few hundred KiB and a few hundred goroutines, which the Go scheduler handles
// without noticing. At tens of thousands of outbound connections it would be the
// wrong design, and the fix then is to register dialled sockets into the server's
// engine with gnet's Enroll. The public shape does not change if that happens:
// DialWS returns a *WSConn either way.
//
// Sends do not use that goroutine. WSConn.Send goes through the adapter's
// AsyncWrite, which writes under a mutex, so any goroutine may send concurrently
// — the same guarantee the inbound side gives.
//
// # Out of scope
//
// Reconnection and backoff. A redial policy needs to know peer scoring, whether
// the address is still in the validator set, and how long to wait — none of which
// a connection primitive can answer. It belongs in the P2P layer's own loop,
// which is what OnClose is for.

import (
	"bufio"
	"compress/flate"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// ─── Errors ───────────────────────────────────────────────────────────────────

var (
	// ErrWSHandshakeFailed reports a peer that answered something other than
	// 101 Switching Protocols. Wrapped with the status, so a 401 from an
	// authenticating peer is distinguishable from a 404 on the wrong path.
	ErrWSHandshakeFailed = errors.New("websocket: handshake failed")

	// ErrWSAcceptMismatch reports a 101 whose Sec-WebSocket-Accept does not
	// match the key sent. The peer is not a conforming endpoint — most often a
	// proxy answering on its behalf — and framing to it would produce bytes
	// nothing parses.
	ErrWSAcceptMismatch = errors.New("websocket: Sec-WebSocket-Accept mismatch")

	// ErrWSClosedByPeer reports a Close frame received from the peer.
	ErrWSClosedByPeer = errors.New("websocket: closed by peer")

	// ErrWSHandshakeTooLong reports a status line or header longer than
	// WSClientConfig.MaxHandshakeLineLength.
	//
	// Its own sentinel rather than a plain ErrWSHandshakeFailed, because the two
	// call for different responses: a rejected upgrade is a configuration or
	// authorisation problem to fix, while this is a peer sending something no
	// conforming server sends, which is a peer to stop dialling.
	ErrWSHandshakeTooLong = errors.New("websocket: handshake line too long")

	// errWSProtocol marks a frame the peer sent that breaks the framing rules, as
	// distinct from the socket failing. The read pump answers it with a Close frame
	// and 1002, as RFC 6455 §7.1.7 requires, instead of dropping the connection.
	errWSProtocol = errors.New("websocket: protocol error")
)

// ─── Configuration ────────────────────────────────────────────────────────────

// WSClientConfig configures an outbound dial. The zero value is usable.
type WSClientConfig struct {
	// HandshakeTimeout bounds the TCP connect, the TLS handshake and the
	// upgrade exchange together. Zero means wsDefaultHandshakeTimeout.
	//
	// It does not bound anything afterwards: a P2P connection is long-lived and
	// idle for most of its life, so a read deadline would close healthy peers.
	// Liveness is Ping's job.
	HandshakeTimeout time.Duration

	// Header carries extra request headers — an Authorization header, a peer
	// identity, a network id. The handshake's own headers (Host, Upgrade,
	// Connection, Sec-WebSocket-Key, Sec-WebSocket-Version) cannot be
	// overridden: supplying them is always a mistake, and a wrong
	// Sec-WebSocket-Key would break the accept check that exists to catch a
	// non-WebSocket peer.
	Header map[string]string

	// Subprotocols are offered in Sec-WebSocket-Protocol, in preference order.
	// The peer's choice is available afterwards from WSConn.Subprotocol.
	//
	// A peer that selects nothing is not an error here. Whether an unnegotiated
	// subprotocol is acceptable is the application's call, and it can check.
	Subprotocols []string

	// TLSConfig is used for wss. Nil means a default with the URL's hostname as
	// ServerName and TLS 1.2 as the floor. A supplied config with an empty
	// ServerName is cloned and has the hostname filled in, so verification
	// cannot silently pass against the wrong certificate.
	TLSConfig *tls.Config

	// MaxPayload caps a single inbound message after reassembly. Zero means
	// wsMaxPayloadDefault (4 MiB). A peer announcing more closes the connection
	// rather than allocating.
	MaxPayload int

	// MaxHandshakeLineLength caps one line of the upgrade response — the status
	// line, or any single header. Zero means wsDefaultHandshakeLine (8 KiB).
	//
	// This is a memory bound, not a compatibility knob. Reading a line stops at a
	// newline, so a peer that sends bytes and never one grows the read buffer
	// until the handshake deadline: several seconds of a hostile peer writing as
	// fast as the link allows, which is not a size any real response approaches.
	// The default is above every legitimate status line and header by a wide
	// margin — a long Set-Cookie is a few hundred bytes — so a conforming peer
	// never meets it.
	MaxHandshakeLineLength int

	// DisableAutoPong stops the read pump answering an inbound Ping with a Pong.
	// Answering is the default because a peer that pings to check liveness will
	// otherwise drop a connection that is working.
	DisableAutoPong bool

	// EnableCompression offers permessage-deflate (RFC 7692) in the handshake. When
	// the peer accepts, outgoing messages of at least CompressionThreshold bytes are
	// compressed and incoming compressed messages are inflated. As on the server it
	// is negotiated without context takeover in either direction, so a peer that
	// accepts the extension without server_no_context_takeover fails the handshake.
	EnableCompression bool

	// CompressionLevel is a compress/flate level, -2 to 9; zero selects
	// flate.DefaultCompression. Only used when compression was negotiated.
	CompressionLevel int

	// CompressionThreshold is the smallest message that is compressed, in bytes.
	// Zero compresses every message that gets smaller.
	CompressionThreshold int

	// AllowInvalidUTF8 turns off the check that an incoming text message is valid
	// UTF-8. RFC 6455 requires it, and fails the connection with 1007 when it does
	// not hold, so the default is to perform it.
	AllowInvalidUTF8 bool
}

// wsDefaultHandshakeTimeout is the dial and upgrade budget when none is given.
//
// Ten seconds: long enough for a TLS handshake to a distant peer on a slow link,
// short enough that a dial loop over an unreachable address list finishes.
const wsDefaultHandshakeTimeout = 10 * time.Second

// wsClientReadBuffer is the bufio.Reader size on a dialled connection. Frame
// headers are at most 14 bytes and payloads are read straight through, so this
// only needs to make header reads cheap.
const wsClientReadBuffer = 4 << 10

// ─── Client-side connection state ─────────────────────────────────────────────

// wsClientState is the part of a dialled connection an accepted one has no use
// for: the callbacks, the queue that makes registration order irrelevant, and the
// guarantee that OnClose runs exactly once.
//
// Callbacks are stored behind a mutex rather than being constructor arguments so
// that DialWS can return before they are set. The alternative — callbacks in the
// config — means a handler that has to be written before it can name the
// connection it belongs to, which is the wrong way round for a peer table that
// keys on the connection.
//
// # Why registration order cannot matter
//
// OnMessage, OnClose and Recv each start the read pump, so any of them may be the
// first, and the connection can close between that first call and the next line of
// the caller's code. An earlier version gated close notification on a sync.Once
// that captured whatever callback was set at that instant: a caller registering
// OnClose before OnMessage — or registering only OnClose — could have the close
// fire against a nil callback and never be told, and a data frame arriving in the
// same window was dropped. DialWS's own documentation promised neither could
// happen.
//
// So close is *recorded* rather than merely dispatched, and a callback registered
// afterwards is invoked immediately with the code and reason already known; and
// messages arriving before a consumer exists are queued rather than discarded.
type wsClientState struct {
	// deliverMu serialises callback invocation. Without it, a flush running on
	// the registering goroutine and a live message on the read goroutine could
	// overlap, or arrive out of order — and a P2P protocol's message order is
	// usually load-bearing.
	//
	// Consequence worth knowing: OnMessage and Recv must not be called from
	// inside a message callback. The callback runs holding this mutex, and Go's
	// mutexes are not reentrant.
	deliverMu sync.Mutex

	mu        sync.Mutex
	onMessage func(opcode byte, payload []byte)
	onClose   func(code uint16, reason string)

	// closed records that the connection has ended, and with what. Held as state
	// rather than dispatched and forgotten, so a later OnClose registration can
	// still be answered.
	closed      bool
	closeCode   uint16
	closeReason string

	// closeDelivered is true once some callback has actually run for that close.
	// It is what makes the notification exactly-once across both the firing path
	// and the late-registration path: an application decrementing a peer count
	// must not be told twice, and must not go untold.
	closeDelivered bool

	// pending holds messages that arrived before a consumer was registered.
	//
	// Bounded, because it is a buffer fed by a peer: unbounded would be a memory
	// exhaustion vector reachable by dialling and never registering. The window
	// it covers is the few statements between DialWS returning and OnMessage, so
	// the cap only has to absorb a burst, not a backlog.
	pending []wsMessage

	// droppedBeforeRegistration counts messages discarded because pending was
	// full. Reaching this means a caller left a connection without a consumer for
	// long enough to receive 32 messages, which is a caller bug — but a silent
	// one, so the count exists for a diagnostic to find.
	droppedBeforeRegistration int

	subprotocol string
}

// wsPendingMessages is how many messages are held for a consumer that has not
// registered yet.
//
// Equal to wsRecvQueue deliberately: when Recv activates it drains this queue into
// that channel, and a queue larger than the channel's buffer could not be handed
// over without either blocking the caller's first Recv on its own backlog or
// dropping what it was about to receive.
const wsPendingMessages = wsRecvQueue

// fireClose records the close and notifies, at most once for the connection.
func (cs *wsClientState) fireClose(code uint16, reason string) {
	cs.mu.Lock()
	if cs.closed {
		// A local Close and a peer disconnect can land in the same instant, and
		// every exit path in the read pump reaches here. The first one describes
		// the close; the rest are consequences of it.
		cs.mu.Unlock()
		return
	}
	cs.closed, cs.closeCode, cs.closeReason = true, code, reason
	fn := cs.onClose
	if fn != nil {
		cs.closeDelivered = true
	}
	cs.mu.Unlock()

	// Outside the lock: the callback is application code and may call back into
	// this connection.
	if fn != nil {
		fn(code, reason)
	}
}

// setOnClose registers the close callback, answering an already-closed connection
// immediately.
//
// The immediate call runs on the registering goroutine rather than the read pump's,
// which is the only way to answer a close that has already happened. A caller
// cannot distinguish the two, and the alternative is the callback never running.
func (cs *wsClientState) setOnClose(fn func(code uint16, reason string)) {
	cs.mu.Lock()
	cs.onClose = fn
	if fn == nil || !cs.closed || cs.closeDelivered {
		cs.mu.Unlock()
		return
	}
	cs.closeDelivered = true
	code, reason := cs.closeCode, cs.closeReason
	cs.mu.Unlock()

	fn(code, reason)
}

// setOnMessage registers the message callback and hands it anything that arrived
// before it existed.
func (cs *wsClientState) setOnMessage(fn func(opcode byte, payload []byte)) {
	cs.deliverMu.Lock()
	defer cs.deliverMu.Unlock()

	cs.mu.Lock()
	cs.onMessage = fn
	queued := cs.pending
	cs.pending = nil
	cs.mu.Unlock()

	if fn == nil {
		return
	}
	// Under deliverMu, so a message the read pump delivers in the meantime waits
	// and lands after these rather than interleaving with them.
	for _, msg := range queued {
		fn(msg.Opcode, msg.Payload)
	}
}

// takePending removes and returns the queue. Called with deliverMu held.
func (cs *wsClientState) takePending() []wsMessage {
	cs.mu.Lock()
	queued := cs.pending
	cs.pending = nil
	cs.mu.Unlock()
	return queued
}

// deliver hands a complete message to the registered callback, or queues it when
// no consumer exists yet. Called with deliverMu held.
func (cs *wsClientState) deliver(opcode byte, payload []byte) {
	cs.mu.Lock()
	fn := cs.onMessage
	if fn == nil {
		if len(cs.pending) < wsPendingMessages {
			cs.pending = append(cs.pending, wsMessage{Opcode: opcode, Payload: payload})
		} else {
			cs.droppedBeforeRegistration++
		}
		cs.mu.Unlock()
		return
	}
	cs.mu.Unlock()
	fn(opcode, payload)
}

// ─── net.Conn as a wsRawConn ──────────────────────────────────────────────────

// wsNetConn adapts a dialled net.Conn to the three methods WSConn needs.
//
// AsyncWrite is synchronous here despite the name. The name comes from gnet,
// where a write is queued onto an event loop; a blocking socket has nowhere to
// queue it to, and spawning a goroutine per write would reorder frames — fatal,
// because a fragmented message's continuations must arrive in sequence. So the
// write happens inline under a mutex, which preserves order and keeps the "safe
// from any goroutine" contract WSConn.Send documents.
type wsNetConn struct {
	nc net.Conn

	// mu serialises writes. Without it two concurrent Sends could interleave
	// their bytes mid-frame and desynchronise the peer's parser permanently.
	mu sync.Mutex

	// writeTimeout bounds one write. A peer that stops reading must not be able
	// to block a sender forever, which is what an unbounded write to a full
	// socket buffer does.
	writeTimeout time.Duration
}

// wsClientWriteTimeout bounds a single frame write to a dialled peer.
//
// Ten seconds is far longer than any healthy write needs and short enough to
// notice a peer that has stopped reading. A frame that cannot be written in that
// time means the peer is not consuming, and the connection is no longer useful.
const wsClientWriteTimeout = 10 * time.Second

func (w *wsNetConn) AsyncWrite(buf []byte, callback gnetplus.AsyncCallback) error {
	w.mu.Lock()
	var err error
	if w.writeTimeout > 0 {
		// Ignored deliberately: a deadline failure means the socket is already
		// closed, which the Write below reports with a more useful error.
		_ = w.nc.SetWriteDeadline(time.Now().Add(w.writeTimeout))
	}
	_, err = w.nc.Write(buf)
	w.mu.Unlock()

	// gnet invokes the callback on the event loop after the write completes. The
	// contract is the same here — after the write, with its error — so a caller
	// passing one is not silently ignored.
	if callback != nil {
		_ = callback(nil, err)
	}
	return err
}

func (w *wsNetConn) Close() error { return w.nc.Close() }

func (w *wsNetConn) RemoteAddr() net.Addr { return w.nc.RemoteAddr() }

// ─── DialWS ───────────────────────────────────────────────────────────────────

// DialWS dials a WebSocket server and returns a connection on which the opening
// handshake has already completed.
//
// rawURL uses the ws or wss scheme. A missing port defaults to 80 or 443 to match
// the scheme; a missing path becomes "/".
//
//	conn, err := breeze.DialWS("ws://peer:9000/p2p", breeze.WSClientConfig{
//	    HandshakeTimeout: 5 * time.Second,
//	    Header:           map[string]string{"Authorization": "Bearer " + token},
//	})
//	if err != nil {
//	    return err
//	}
//	conn.OnMessage(func(opcode byte, payload []byte) { peer.handle(opcode, payload) })
//	conn.OnClose(func(code uint16, reason string) { peers.drop(conn) })
//	conn.SendBinary(hello)
//
// The returned connection is a *WSConn — the same type the inbound side hands a
// WSHandler — so a peer table holds one type for connections it accepted and
// connections it dialled.
//
// Callbacks are registered after the dial, not passed in, so a handler can refer
// to the connection it belongs to. The read pump does not start until the first
// OnMessage or OnClose registration, so a message cannot be dropped between the
// return and the registration. It also starts on the first Recv.
//
// No reconnection: a closed connection is closed. Redial policy is the caller's.
func DialWS(rawURL string, cfg WSClientConfig) (*WSConn, error) {
	u, secure, addr, err := parseWSURL(rawURL)
	if err != nil {
		return nil, err
	}

	level := cfg.CompressionLevel
	if level == 0 {
		level = flate.DefaultCompression
	}
	if cfg.EnableCompression && !wsValidDeflateLevel(level) {
		return nil, fmt.Errorf("websocket: CompressionLevel %d is not a compress/flate level (-2..9)", cfg.CompressionLevel)
	}
	if cfg.CompressionThreshold < 0 {
		return nil, errors.New("websocket: CompressionThreshold must not be negative")
	}

	timeout := cfg.HandshakeTimeout
	if timeout <= 0 {
		timeout = wsDefaultHandshakeTimeout
	}

	nc, err := dialWSSocket(addr, u.Hostname(), secure, timeout, cfg.TLSConfig)
	if err != nil {
		return nil, err
	}

	// One deadline across the whole handshake. Cleared on success, because a P2P
	// connection is idle for most of its life and a lingering read deadline would
	// close a healthy peer.
	if err := nc.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("websocket: set handshake deadline: %w", err)
	}

	br := bufio.NewReaderSize(nc, wsClientReadBuffer)
	hs, err := wsClientHandshake(nc, br, u, cfg)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}

	if err := nc.SetDeadline(time.Time{}); err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("websocket: clear handshake deadline: %w", err)
	}

	state := &wsClientState{subprotocol: hs.subprotocol}
	wc := &WSConn{
		conn:        &wsNetConn{nc: nc, writeTimeout: wsClientWriteTimeout},
		client:      true,
		id:          wsConnSeq.Add(1),
		clientState: state,
	}
	if hs.deflate {
		wc.deflate = &wsDeflateConfig{level: level, threshold: cfg.CompressionThreshold}
	}

	maxPayload := cfg.MaxPayload
	if maxPayload <= 0 {
		maxPayload = wsMaxPayloadDefault
	}
	wc.clientReader = &wsClientReader{
		wc:         wc,
		br:         br,
		maxPayload: maxPayload,
		autoPong:   !cfg.DisableAutoPong,
		allowRSV1:  hs.deflate,
		checkUTF8:  !cfg.AllowInvalidUTF8,
		recv:       make(chan wsMessage, wsRecvQueue),
	}
	return wc, nil
}

// parseWSURL validates the scheme and resolves the dial address.
func parseWSURL(rawURL string) (u *url.URL, secure bool, addr string, err error) {
	u, err = url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, false, "", fmt.Errorf("websocket: parse url: %w", err)
	}
	switch u.Scheme {
	case "ws":
	case "wss":
		secure = true
	default:
		// http/https are rejected rather than coerced. A caller passing one has
		// a different mental model of what this function does, and silently
		// accepting it would hide that until the peer refused the upgrade.
		return nil, false, "", fmt.Errorf("websocket: unsupported scheme %q (want ws or wss)", u.Scheme)
	}
	if u.Host == "" {
		return nil, false, "", errors.New("websocket: url has no host")
	}

	addr = u.Host
	if u.Port() == "" {
		if secure {
			addr = net.JoinHostPort(u.Hostname(), "443")
		} else {
			addr = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	return u, secure, addr, nil
}

// dialWSSocket opens the TCP or TLS connection.
//
// TLS is crypto/tls's job, matching client/client.go: gnet has no TLS support and
// this package is not the place to acquire an implementation of it.
func dialWSSocket(addr, hostname string, secure bool, timeout time.Duration, tlsCfg *tls.Config) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	if !secure {
		nc, err := dialer.Dial("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("websocket: dial %s: %w", addr, err)
		}
		return nc, nil
	}

	cfg := tlsCfg
	switch {
	case cfg == nil:
		cfg = &tls.Config{ServerName: hostname, MinVersion: tls.VersionTLS12}
	case cfg.ServerName == "":
		// Cloned rather than mutated: the caller may be reusing one config
		// across several dials, and writing a hostname into it would make the
		// second dial verify against the first peer's name.
		clone := cfg.Clone()
		clone.ServerName = hostname
		cfg = clone
	}
	nc, err := tls.DialWithDialer(dialer, "tcp", addr, cfg)
	if err != nil {
		return nil, fmt.Errorf("websocket: tls dial %s: %w", addr, err)
	}
	return nc, nil
}

// ─── Handshake ────────────────────────────────────────────────────────────────

// wsClientHandshakeResult is what a successful opening handshake agreed.
type wsClientHandshakeResult struct {
	// subprotocol is the one the peer selected, "" when none was.
	subprotocol string
	// deflate is true when the peer accepted permessage-deflate.
	deflate bool
}

// wsClientHandshake sends the upgrade request and validates the response.
func wsClientHandshake(nc net.Conn, br *bufio.Reader, u *url.URL, cfg WSClientConfig) (wsClientHandshakeResult, error) {
	var res wsClientHandshakeResult

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return res, fmt.Errorf("websocket: handshake nonce: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])

	req := buildWSUpgradeRequest(u, key, cfg)
	if _, err := nc.Write(req); err != nil {
		return res, fmt.Errorf("websocket: write handshake: %w", err)
	}

	status, headers, err := readWSHandshakeResponse(br, cfg.MaxHandshakeLineLength)
	if err != nil {
		return res, err
	}
	if status != 101 {
		// The status is the useful part: 401 from an authenticating peer, 404 on
		// the wrong path and 426 from a plain HTTP server are three different
		// problems with three different fixes.
		return res, fmt.Errorf("%w: peer answered %d", ErrWSHandshakeFailed, status)
	}
	if !strings.EqualFold(headers["upgrade"], "websocket") {
		return res, fmt.Errorf("%w: 101 without Upgrade: websocket", ErrWSHandshakeFailed)
	}
	if got := headers["sec-websocket-accept"]; got != wsAcceptKey(key) {
		return res, ErrWSAcceptMismatch
	}

	selected := headers["sec-websocket-protocol"]
	if selected != "" && !wsOffered(cfg.Subprotocols, selected) {
		// A peer selecting a subprotocol that was never offered is not following
		// §4.1, and continuing would mean speaking a protocol this side did not
		// agree to.
		return res, fmt.Errorf("%w: peer selected unoffered subprotocol %q", ErrWSHandshakeFailed, selected)
	}
	res.subprotocol = selected

	// RFC 6455 §4.1: an extension in the answer that the request did not offer
	// fails the connection, because the peer would be applying a transformation to
	// frames this side cannot undo.
	if ext := headers["sec-websocket-extensions"]; ext != "" {
		if !cfg.EnableCompression {
			return res, fmt.Errorf("%w: peer selected an extension that was not offered", ErrWSHandshakeFailed)
		}
		ok, err := wsClientAcceptDeflate(ext)
		if err != nil {
			return res, fmt.Errorf("%w: %v", ErrWSHandshakeFailed, err)
		}
		res.deflate = ok
	}
	return res, nil
}

// buildWSUpgradeRequest renders the GET request for the opening handshake.
//
// The protocol's own headers are written first and a caller's Header cannot
// replace them: overriding Sec-WebSocket-Key would defeat the accept check, and
// overriding Upgrade or Connection would produce a request no server upgrades.
func buildWSUpgradeRequest(u *url.URL, key string, cfg WSClientConfig) []byte {
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}

	var b strings.Builder
	b.Grow(256)
	b.WriteString("GET ")
	b.WriteString(path)
	b.WriteString(" HTTP/1.1\r\nHost: ")
	b.WriteString(u.Host)
	b.WriteString("\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: ")
	b.WriteString(key)
	b.WriteString("\r\nSec-WebSocket-Version: 13\r\n")

	if len(cfg.Subprotocols) > 0 {
		b.WriteString("Sec-WebSocket-Protocol: ")
		b.WriteString(strings.Join(cfg.Subprotocols, ", "))
		b.WriteString("\r\n")
	}
	if cfg.EnableCompression {
		b.WriteString("Sec-WebSocket-Extensions: " + wsDeflateOffer + "\r\n")
	}

	for name, value := range cfg.Header {
		if wsReservedHeader(name) {
			continue
		}
		// CR and LF are dropped rather than escaped. A newline in a header value
		// is request splitting — it would let a caller-supplied value inject a
		// second header, or a second request — and there is no legitimate value
		// containing one.
		b.WriteString(strings.NewReplacer("\r", "", "\n", "").Replace(name))
		b.WriteString(": ")
		b.WriteString(strings.NewReplacer("\r", "", "\n", "").Replace(value))
		b.WriteString("\r\n")
	}

	b.WriteString("\r\n")
	return []byte(b.String())
}

// wsReservedHeader reports whether the handshake owns a header name.
func wsReservedHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "host", "upgrade", "connection",
		"sec-websocket-key", "sec-websocket-version", "sec-websocket-protocol",
		"sec-websocket-extensions":
		return true
	}
	return false
}

// wsOffered reports whether selected appears in offers, case-insensitively.
func wsOffered(offers []string, selected string) bool {
	for _, offer := range offers {
		if strings.EqualFold(strings.TrimSpace(offer), selected) {
			return true
		}
	}
	return false
}

// readWSHandshakeResponse reads the status line and headers, stopping at the
// blank line so any frames the peer already sent stay buffered in br.
//
// maxLine bounds each line. Two limits are needed, not one: wsMaxHandshakeHeaders
// bounds how many lines arrive and this bounds how long one may be, and a peer can
// exhaust memory through either — a million short headers, or one header that never
// ends.
func readWSHandshakeResponse(br *bufio.Reader, maxLine int) (int, map[string]string, error) {
	line, err := readWSLine(br, maxLine)
	if err != nil {
		return 0, nil, fmt.Errorf("websocket: read status line: %w", err)
	}
	parts := strings.SplitN(strings.TrimSpace(line), " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/1.") {
		return 0, nil, fmt.Errorf("websocket: malformed status line %q", strings.TrimSpace(line))
	}
	status, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, nil, fmt.Errorf("websocket: malformed status code %q", parts[1])
	}

	headers := make(map[string]string, 8)
	for range wsMaxHandshakeHeaders {
		line, err := readWSLine(br, maxLine)
		if err != nil {
			return 0, nil, fmt.Errorf("websocket: read headers: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return status, headers, nil
		}
		if colon := strings.IndexByte(line, ':'); colon > 0 {
			name := strings.ToLower(strings.TrimSpace(line[:colon]))
			value := strings.TrimSpace(line[colon+1:])
			if prev, dup := headers[name]; dup {
				// A repeated header is a list (RFC 9110 §5.3). Keeping only the last
				// would hide, for instance, a second Sec-WebSocket-Extensions line.
				value = prev + ", " + value
			}
			headers[name] = value
		}
	}
	// A peer that never sends the blank line would otherwise keep this loop
	// reading until the deadline, growing the map with every line.
	return 0, nil, fmt.Errorf("%w: response exceeded %d headers",
		ErrWSHandshakeFailed, wsMaxHandshakeHeaders)
}

// readWSLine reads one newline-terminated line, refusing before the buffer grows
// past maxLine.
//
// bufio.Reader.ReadString('\n') cannot be used here: it accumulates until it finds
// the delimiter, so a peer that sends bytes without one grows an unbounded buffer
// and the only limit is the handshake deadline. ReadSlice returns what fits in the
// reader's own fixed buffer and reports ErrBufferFull instead, which turns the
// question from "how long will it read" into "how many fixed-size chunks", and that
// is a number this can count.
//
// The limit is checked before appending, not after, so the refusal happens at the
// limit rather than one chunk past it.
func readWSLine(br *bufio.Reader, maxLine int) (string, error) {
	if maxLine <= 0 {
		maxLine = wsDefaultHandshakeLine
	}

	var b strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		if b.Len()+len(chunk) > maxLine {
			return "", fmt.Errorf("%w: exceeded %d bytes", ErrWSHandshakeTooLong, maxLine)
		}
		// Copied: ReadSlice returns a view into the reader's buffer, which the
		// next read overwrites.
		b.Write(chunk)

		if err == nil {
			return b.String(), nil
		}
		if err != bufio.ErrBufferFull {
			// EOF or a socket error, with whatever arrived before it. The caller
			// reports it; a partial line is not a line.
			return "", err
		}
		// Buffer full without a newline: keep going, having counted this chunk.
	}
}

// wsDefaultHandshakeLine is the per-line cap when the config leaves it at zero.
//
// 8 KiB is what net/http allows for a single header line by default, and it is
// enormous next to anything a WebSocket upgrade response carries: the status line
// is under 40 bytes, and the longest header a real server sends is a Set-Cookie of
// a few hundred. It exists to bound the adversarial case, not to police the
// legitimate one.
const wsDefaultHandshakeLine = 8 << 10

// wsMaxHandshakeHeaders bounds the handshake response. Any real 101 carries a
// handful; a peer sending thousands is either broken or feeding a memory leak.
const wsMaxHandshakeHeaders = 100

// wsAcceptKey computes the RFC 6455 §4.2.2 Sec-WebSocket-Accept value.
//
// The same computation wsHandshakeResponse performs on the server side. It is
// written twice rather than shared because the two use it for opposite purposes —
// the server produces the value, the client verifies it — and a single helper
// would be a function whose name could only describe one of them.
func wsAcceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// ─── Read pump ────────────────────────────────────────────────────────────────

// wsClientReader is the blocking read side of a dialled connection.
//
// It reads frames off the socket, answers control frames, reassembles fragmented
// messages, and hands complete ones to the connection's OnMessage. One goroutine
// per connection, started once — see the file comment for why this is not on the
// event loop.
type wsClientReader struct {
	wc         *WSConn
	br         *bufio.Reader
	maxPayload int
	autoPong   bool

	// allowRSV1 is true when permessage-deflate was negotiated, which is what makes
	// RSV1 on a data frame legal. checkUTF8 is the RFC 6455 §8.1 check on text.
	allowRSV1 bool
	checkUTF8 bool

	// started makes the pump idempotent. OnMessage, OnClose and Recv all want it
	// running and any of them may be called first, or several times.
	started sync.Once

	// fragBuf accumulates continuation frames. Separate from the inbound engine's
	// own reassembly state; sharing it would mean two reassembly paths writing one
	// buffer. fragDeflate says the message being reassembled is compressed, and
	// fragChecked how much of a text message has been checked for UTF-8.
	fragBuf     []byte
	fragOp      byte
	fragDeflate bool
	fragChecked int

	// recv carries messages to Recv. Allocated up front rather than on first use:
	// a channel created after the read pump had already exited would never be
	// closed, and Recv would block forever on a connection that is already gone.
	// The cost is one small buffered channel per dialled connection.
	recv chan wsMessage

	// recvActive switches delivery from the callback to recv. Set by the first
	// Recv, read by the read goroutine on every message.
	recvActive atomic.Bool

	// recvClosed makes closing recv idempotent: every exit path in run reaches
	// finish, and closing a channel twice panics.
	recvClosed sync.Once
}

// wsMessage is one complete message delivered by Recv.
type wsMessage struct {
	Opcode  byte
	Payload []byte
}

// start launches the read loop at most once.
func (r *wsClientReader) start() {
	r.started.Do(func() { go r.run() })
}

// run is the read loop. It returns when the socket fails, the peer sends Close,
// or the local side closes — and fires OnClose on the way out, whatever the cause,
// so an application never has to distinguish "closed" from "failed" to know a peer
// is gone.
func (r *wsClientReader) run() {
	code, reason := uint16(WsCloseAbnormalClosure), ""

	for {
		frame, err := r.readFrame()
		if err != nil {
			if r.wc.closed.Load() {
				// A local Close already fired the callback with the real code;
				// this read failing afterwards is the expected consequence, not
				// news. finish is still called: it is idempotent, and it is what
				// closes the Recv channel — skipping it would leave a Recv loop
				// blocked on a connection this process closed itself.
				r.finish(WsCloseNormalClosure, "")
				return
			}
			switch {
			case errors.Is(err, errWSProtocol):
				// A frame the peer was never allowed to send. §7.1.7: fail the
				// connection with a Close frame, not a silent drop.
				r.failProtocol()
				return
			case errors.Is(err, ErrFrameTooLarge):
				r.fail(WsCloseMessageTooBig, "message too large")
				return
			}
			break
		}

		switch frame.opcode {
		case wsOpPing:
			if r.autoPong {
				_ = r.wc.sendControl(wsOpPong, frame.payload)
			}
		case wsOpPong:
			// Liveness answered. Nothing to deliver: a Pong is evidence the
			// connection works, which the absence of an error already conveys.
		case wsOpClose:
			closeCode, closeReason, ok := wsParseClosePayload(frame.payload)
			if !ok {
				// An invalid code or reason is not echoed back as one.
				r.fail(WsCloseProtocolError, "invalid close payload")
				return
			}
			// Echo before closing, per §5.5.1: a peer waiting for the reply to
			// its close frame otherwise sits until its own timeout.
			if !r.wc.closed.Swap(true) {
				_ = r.wc.sendControl(wsOpClose, frame.payload)
				_ = r.wc.conn.Close()
			}
			r.finish(closeCode, closeReason)
			return
		case wsOpText, wsOpBinary:
			if failCode, failReason := r.handleData(frame); failCode != 0 {
				r.fail(failCode, failReason)
				return
			}
		case wsOpContinuation:
			if failCode, failReason := r.handleContinuation(frame); failCode != 0 {
				r.fail(failCode, failReason)
				return
			}
		default:
			// Reserved opcode. §5.2 requires failing the connection rather than
			// ignoring it: an unknown opcode means the stream is not what this
			// side thinks it is.
			r.failProtocol()
			return
		}
	}

	// Socket-level failure: no close frame, so 1006 per §7.1.5.
	r.wc.closed.Store(true)
	_ = r.wc.conn.Close()
	r.finish(code, reason)
}

// finish fires OnClose once and unblocks any Recv.
func (r *wsClientReader) finish(code uint16, reason string) {
	r.recvClosed.Do(func() { close(r.recv) })
	r.wc.clientState.fireClose(code, reason)
}

// failProtocol closes with 1002 after a framing violation.
func (r *wsClientReader) failProtocol() {
	r.fail(WsCloseProtocolError, "protocol error")
}

// fail sends a Close frame with the given code, closes the socket, and tells the
// application. The connection is failed rather than closed in the RFC 6455 §7.1.7
// sense: nothing more is read from it.
func (r *wsClientReader) fail(code uint16, reason string) {
	if !r.wc.closed.Swap(true) {
		_, payload, _ := wsCloseFrameBody(code, reason)
		_ = r.wc.sendControl(wsOpClose, payload)
		_ = r.wc.conn.Close()
	}
	r.finish(code, reason)
}

// handleData starts or completes a data message. It returns a close code and reason
// when the frame must fail the connection — a new data frame while a fragmented
// message is open, text that is not UTF-8, a compressed message that does not
// inflate — and zero when the frame was accepted.
func (r *wsClientReader) handleData(frame *wsFrame) (uint16, string) {
	if r.fragOp != 0 {
		// §5.4: fragments of one message must not be interleaved with another
		// data frame. Continuing would silently splice two messages together.
		frame.release()
		return WsCloseProtocolError, "new data frame during fragmentation"
	}
	opcode, payload, compressed, fin := frame.opcode, frame.payload, frame.rsv1, frame.fin
	frame.release() // resets the frame, so everything needed is read first
	if fin {
		return r.complete(opcode, payload, compressed, 0)
	}
	r.fragOp, r.fragDeflate, r.fragBuf, r.fragChecked = opcode, compressed, payload, 0
	return r.checkFragUTF8()
}

// handleContinuation appends to the open message, completing it on FIN.
func (r *wsClientReader) handleContinuation(frame *wsFrame) (uint16, string) {
	if r.fragOp == 0 {
		// A continuation with nothing to continue.
		frame.release()
		return WsCloseProtocolError, "unexpected continuation"
	}
	if len(r.fragBuf)+len(frame.payload) > r.maxPayload {
		// The per-frame limit is checked in readFrame; this is the reassembled
		// total, which is the number an attacker actually controls by sending
		// many small fragments.
		frame.release()
		return WsCloseMessageTooBig, "message too large"
	}
	r.fragBuf = append(r.fragBuf, frame.payload...)
	fin := frame.fin
	frame.release()
	if !fin {
		return r.checkFragUTF8()
	}
	// Handed over, not copied: the buffer is private to this message and the next
	// one starts from nothing, so the callback may keep what it is given for as
	// long as it likes.
	payload, opcode, compressed, checked := r.fragBuf, r.fragOp, r.fragDeflate, r.fragChecked
	r.fragBuf, r.fragOp, r.fragDeflate, r.fragChecked = nil, 0, false, 0
	return r.complete(opcode, payload, compressed, checked)
}

// complete finishes a data message: inflates it if it arrived compressed, checks
// text for UTF-8, and delivers it. checked is how much of an uncompressed text
// payload was already validated as it arrived.
func (r *wsClientReader) complete(opcode byte, payload []byte, compressed bool, checked int) (uint16, string) {
	if compressed {
		out, err := wsInflate(payload, r.maxPayload)
		if err != nil {
			if errors.Is(err, errWSInflateTooLarge) {
				return WsCloseMessageTooBig, "message too large"
			}
			return WsCloseInvalidFramePayloadData, "invalid compressed data"
		}
		payload, checked = out, 0
	}
	if opcode == wsOpText && r.checkUTF8 {
		if _, ok := wsUTF8Advance(payload[checked:], true); !ok {
			return WsCloseInvalidFramePayloadData, "invalid UTF-8"
		}
	}
	r.deliver(opcode, payload)
	return 0, ""
}

// checkFragUTF8 validates what has arrived of a fragmented text message since the
// last call, so a fragment that can never become valid fails the connection at
// once. An incomplete trailing rune waits for the next fragment.
func (r *wsClientReader) checkFragUTF8() (uint16, string) {
	if r.fragOp != wsOpText || r.fragDeflate || !r.checkUTF8 {
		return 0, ""
	}
	n, ok := wsUTF8Advance(r.fragBuf[r.fragChecked:], false)
	if !ok {
		return WsCloseInvalidFramePayloadData, "invalid UTF-8"
	}
	r.fragChecked += n
	return 0, ""
}

// deliver hands one complete message to whichever consumer is in use.
//
// Called from the read goroutine, so a slow callback applies backpressure to this
// connection only — no other peer's traffic is behind it. That is deliberate: the
// alternative, dispatching each message to a pool, would reorder a peer's
// messages, and a P2P protocol's ordering is usually load-bearing.
func (r *wsClientReader) deliver(opcode byte, payload []byte) {
	// Held across the whole delivery, so a registration flushing the queue on
	// another goroutine cannot interleave with this message or land after it.
	r.wc.clientState.deliverMu.Lock()
	defer r.wc.clientState.deliverMu.Unlock()

	if r.recvActive.Load() {
		r.recv <- wsMessage{Opcode: opcode, Payload: payload}
		return
	}
	r.wc.clientState.deliver(opcode, payload)
}

// readFrame reads one frame from the socket.
//
// Written against bufio rather than reusing parseWSFrame because the two consume
// bytes differently: parseWSFrame is handed a buffer that may hold a partial frame
// and reports "not yet", which is what an event loop needs. A blocking reader can
// simply read exactly as many bytes as the header says, and asking for them is
// both simpler and free of the reassembly buffer the engine has to keep per fd.
func (r *wsClientReader) readFrame() (*wsFrame, error) {
	var head [2]byte
	if _, err := io.ReadFull(r.br, head[:]); err != nil {
		return nil, err
	}
	fin := head[0]&0x80 != 0
	opcode := head[0] & 0x0F
	rsv1 := head[0]&0x40 != 0
	// RSV2 and RSV3 are never negotiated, and RSV1 means "compressed" only on the
	// first frame of a data message, and only if permessage-deflate was agreed
	// (§5.2, RFC 7692 §6).
	if head[0]&0x30 != 0 || (rsv1 && (!r.allowRSV1 || (opcode != wsOpText && opcode != wsOpBinary))) {
		return nil, fmt.Errorf("%w: reserved bits set", errWSProtocol)
	}
	masked := head[1]&0x80 != 0
	length := uint64(head[1] & 0x7F)

	if opcode >= wsOpClose {
		// §5.5: control frames carry at most 125 bytes and are never fragmented.
		if length > wsMaxControlPayload || !fin {
			return nil, fmt.Errorf("%w: malformed control frame", errWSProtocol)
		}
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r.br, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r.br, ext[:]); err != nil {
			return nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	// Checked before allocating, so a peer cannot ask for a gigabyte and get it.
	if length > uint64(r.maxPayload) {
		return nil, fmt.Errorf("%w: peer announced %d bytes", ErrFrameTooLarge, length)
	}

	var mask [4]byte
	if masked {
		// A server must not mask (§5.1). Tolerated and undone anyway: the cost is
		// four bytes and an XOR, and refusing would break an otherwise working
		// peer over something that does no harm.
		if _, err := io.ReadFull(r.br, mask[:]); err != nil {
			return nil, err
		}
	}

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r.br, payload); err != nil {
			return nil, err
		}
		if masked {
			unmaskXOR(payload, mask)
		}
	}

	f := wsFramePool.Get().(*wsFrame)
	f.opcode = opcode
	f.fin = fin
	f.rsv1 = rsv1
	f.payload = payload
	return f, nil
}

// ─── Client-side WSConn API ───────────────────────────────────────────────────

// OnMessage registers the callback for complete inbound messages and starts the
// read pump.
//
// opcode is WsOpText or WsOpBinary; fragmented messages are reassembled first, so
// a callback never sees a partial one. Control frames are handled internally and
// are not delivered.
//
// Called from the connection's read goroutine, one message at a time, in the order
// the peer sent them. A slow callback delays that peer only — which is why the
// ordering can be guaranteed at all.
//
// Registration order does not matter. Messages that arrived before this call are
// delivered to it immediately, in order, on the registering goroutine, so
// registering OnClose or calling Recv first cannot lose them. Up to
// wsPendingMessages are held that way; a connection left without a consumer for
// longer than that is a caller bug and the excess is discarded.
//
// Do not call this from inside a message callback: delivery is serialised, and the
// callback runs holding that lock.
//
// Registering a second time replaces the first. On an accepted connection this is
// a no-op: an inbound connection's messages go to the WSHandler given to
// [Breeze.WebSocket], which is the registration for that direction.
func (wc *WSConn) OnMessage(fn func(opcode byte, payload []byte)) {
	if wc.clientState == nil {
		return
	}
	wc.clientState.setOnMessage(fn)
	wc.clientReader.start()
}

// OnClose registers the callback for connection close and starts the read pump.
//
// It runs exactly once, whatever ended the connection: a local [WSConn.Close], a
// Close frame from the peer, a framing violation, or the socket failing. code is
// the peer's close code, or WsCloseAbnormalClosure (1006) when the connection
// dropped without one — 1006 is precisely the "no close frame arrived" signal, so
// a P2P layer can tell an orderly peer shutdown from a network failure.
//
// Registration order does not matter here either. If the connection has already
// closed by the time this is called — which it can be, since OnMessage and Recv
// also start the read pump — the callback runs immediately, on the calling
// goroutine, with the recorded code and reason. Exactly-once holds across both
// paths: a callback answered on registration is not called again.
//
// This is where a redial belongs. Reconnection is deliberately not built in; see
// the file comment.
func (wc *WSConn) OnClose(fn func(code uint16, reason string)) {
	if wc.clientState == nil {
		return
	}
	wc.clientState.setOnClose(fn)
	wc.clientReader.start()
}

// Ping sends a Ping frame. The peer's Pong is consumed internally and is not
// delivered to OnMessage.
//
// This is the liveness check, and it exists because there is no read deadline: a
// silent peer and a dead peer are indistinguishable from the socket alone. An
// application wanting keepalive calls this on a ticker and treats OnClose as the
// answer.
//
// payload may be nil and must not exceed 125 bytes (§5.5).
func (wc *WSConn) Ping(payload []byte) error {
	if len(payload) > wsMaxControlPayload {
		return fmt.Errorf("websocket: ping payload %d exceeds %d bytes",
			len(payload), wsMaxControlPayload)
	}
	if wc.closed.Load() {
		return ErrWSConnClosed
	}
	return wc.sendControl(wsOpPing, payload)
}

// Pong sends an unsolicited Pong frame, for a peer that expects heartbeats it did
// not ask for. Answering a Ping is automatic unless DisableAutoPong was set.
func (wc *WSConn) Pong(payload []byte) error {
	if len(payload) > wsMaxControlPayload {
		return fmt.Errorf("websocket: pong payload %d exceeds %d bytes",
			len(payload), wsMaxControlPayload)
	}
	if wc.closed.Load() {
		return ErrWSConnClosed
	}
	return wc.sendControl(wsOpPong, payload)
}

// sendControl writes a control frame without the closed check, so the close
// handshake can still emit its own frame while the connection is being closed.
func (wc *WSConn) sendControl(opcode byte, payload []byte) error {
	frame := wc.buildFrame(opcode, payload)
	if frame == nil {
		return errors.New("websocket: could not encode control frame")
	}
	return wc.write(frame)
}

// Subprotocol returns the subprotocol negotiated during the handshake, or "" if
// none was. On a dialled connection it is the one the peer selected from
// WSClientConfig.Subprotocols; on an accepted one, the one this endpoint selected
// from WSOptions.Subprotocols.
func (wc *WSConn) Subprotocol() string {
	if wc.clientState == nil {
		return wc.subprotocol
	}
	return wc.clientState.subprotocol
}

// IsClient reports whether this connection was dialled rather than accepted.
//
// Application code should not normally need it — that is the point of the two
// sharing a type — but a peer table that logs direction, or a test asserting which
// half it is exercising, has no other way to ask.
func (wc *WSConn) IsClient() bool { return wc.client }

// Recv blocks until the next message arrives, for callers that prefer a loop to a
// callback.
//
//	for {
//	    opcode, payload, err := conn.Recv()
//	    if err != nil {
//	        return err
//	    }
//	    ...
//	}
//
// It returns ErrWSClosedByPeer once the connection has closed and every message
// already received has been returned. Mutually exclusive with OnMessage: the first
// call switches delivery to this path, and mixing the two would mean each message
// arriving at exactly one of them with no way to predict which.
//
// Messages that arrived before the first call are not lost — they are moved into
// this path on activation and returned before any that arrive afterwards.
//
// Not safe for concurrent use by multiple goroutines — two receivers would each
// get an arbitrary half of the stream, which is never what a protocol wants.
func (wc *WSConn) Recv() (opcode byte, payload []byte, err error) {
	if wc.clientState == nil {
		return 0, nil, errors.New("websocket: Recv is only valid on a dialled connection")
	}
	r := wc.clientReader
	wc.activateRecv()
	r.start()

	msg, ok := <-r.recv
	if !ok {
		return 0, nil, ErrWSClosedByPeer
	}
	return msg.Opcode, msg.Payload, nil
}

// activateRecv switches delivery to the channel and moves anything already queued
// into it.
//
// Under deliverMu, so the read goroutine cannot deliver between the flag being set
// and the queue being drained — which would put a later message ahead of an earlier
// one in the channel.
//
// The queue is drained non-blockingly. It is capped at the channel's own buffer
// size, so in practice everything fits; the default guards the one case where it
// cannot rather than deadlocking a caller against its own backlog.
func (wc *WSConn) activateRecv() {
	cs := wc.clientState
	cs.deliverMu.Lock()
	defer cs.deliverMu.Unlock()

	if wc.clientReader.recvActive.Swap(true) {
		return // already active; the queue was drained then
	}
	for _, msg := range cs.takePending() {
		select {
		case wc.clientReader.recv <- msg:
		default:
			cs.mu.Lock()
			cs.droppedBeforeRegistration++
			cs.mu.Unlock()
		}
	}
}

// wsRecvQueue is how many messages Recv buffers ahead of the caller.
//
// Small and bounded on purpose. It absorbs a burst without letting a peer queue
// unbounded memory: once it is full the read goroutine blocks, which is
// backpressure on that one connection and stops there.
const wsRecvQueue = 32
