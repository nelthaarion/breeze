package breeze

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/gnetplus/v2"
)

// ─── WebSocket constants ──────────────────────────────────────────────────────

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	wsMaxControlPayload = 125
	wsMaxFrameHeader    = 14 // 2 + 8 (extended len) + 4 (mask)

	// Exported opcode constants for use by application code.
	WsOpText   = wsOpText
	WsOpBinary = wsOpBinary
)

// ErrFrameTooLarge is returned when a client sends a payload larger than the
// configured limit (default 64 KiB for control frames is always 125 B).
var ErrFrameTooLarge = errors.New("websocket: frame payload too large")

var (
	// ErrWSConnClosed is returned by a send on a connection that is closed or
	// closing. Its text is what Send always returned; it is now a value callers
	// can compare against.
	ErrWSConnClosed = errors.New("websocket: connection closed")

	// ErrWSSlowConsumer is returned when a close-policy send exceeds the buffered
	// byte limit. Drop-policy sends return ErrWSOutboundDropped instead.
	ErrWSSlowConsumer = errors.New("websocket: peer is not reading (send buffer limit exceeded)")

	// ErrWSOutboundDropped reports a frame rejected by WSOutboundDrop. The
	// connection remains open and a later, smaller send may succeed.
	ErrWSOutboundDropped = errors.New("websocket: outbound frame dropped at send buffer limit")

	// ErrWSBadOpcode is returned by Send for an opcode that is not a data or
	// ping/pong opcode. A Close frame has its own method, and a continuation
	// frame only exists inside a fragmented message.
	ErrWSBadOpcode = errors.New("websocket: invalid opcode for Send")

	errWSPayloadTooLarge = errors.New("websocket: payload too large")
)

// parseWSFrame reports, through its second return value, what a frame header
// meant. Zero is "not enough bytes yet" and a positive value is the number of bytes
// consumed; the negative values are why a frame was refused.
const (
	// wsParseProtocolError is a violation of the framing rules: a reserved bit or
	// opcode, a fragmented or oversized control frame, an unmasked client frame.
	wsParseProtocolError = -1
	// wsParseTooBig is a frame announcing a payload over the connection's limit.
	// It is its own result because RFC 6455 gives it its own close code, 1009,
	// where every other violation is 1002.
	wsParseTooBig = -2
)

// ─── WebSocket frame ──────────────────────────────────────────────────────────

// wsFrame holds a fully decoded WebSocket frame.
// It is allocated from wsFramePool to reduce GC pressure.
type wsFrame struct {
	opcode byte
	fin    bool
	// rsv1 marks the first frame of a permessage-deflate compressed message. It
	// is only ever set when the connection negotiated compression.
	rsv1    bool
	payload []byte
}

var wsFramePool = sync.Pool{
	New: func() any { return &wsFrame{} },
}

// release resets the frame and returns it to the pool.
// After calling Release, the frame must not be used anymore.
func (f *wsFrame) release() {
	if f == nil {
		return
	}

	f.opcode = 0
	f.fin = false
	f.rsv1 = false
	f.payload = nil
	wsFramePool.Put(f)
}

// ─── Handshake ────────────────────────────────────────────────────────────────

// wsHandshakeResponse builds a minimal RFC 6455 upgrade response.
// We write directly into a stack-local byte slice to avoid fmt.Sprintf.
//
// subprotocol and extensions are the optional negotiated headers and may be empty.
// Both are produced by this package from validated tokens, never copied from the
// request, so neither can carry a line break into the response.
func wsHandshakeResponse(key, subprotocol, extensions string) []byte {
	// Sec-WebSocket-Accept = base64(SHA-1(key + GUID))
	h := sha1.New()
	h.Write([]byte(key))
	h.Write([]byte(wsGUID))
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))

	resp := make([]byte, 0, 256)
	resp = append(resp, "HTTP/1.1 101 Switching Protocols\r\n"...)
	resp = append(resp, "Upgrade: websocket\r\n"...)
	resp = append(resp, "Connection: Upgrade\r\n"...)
	resp = append(resp, "Sec-WebSocket-Accept: "...)
	resp = append(resp, accept...)
	resp = append(resp, "\r\n"...)
	if subprotocol != "" {
		resp = append(resp, "Sec-WebSocket-Protocol: "...)
		resp = append(resp, subprotocol...)
		resp = append(resp, "\r\n"...)
	}
	if extensions != "" {
		resp = append(resp, "Sec-WebSocket-Extensions: "...)
		resp = append(resp, extensions...)
		resp = append(resp, "\r\n"...)
	}
	resp = append(resp, "\r\n"...)
	return resp
}

// ─── Frame parser ─────────────────────────────────────────────────────────────

// parseWSFrame reads one WebSocket frame from buf.
//
// Returns:
//
//	frame, consumed — a fully decoded frame and the number of bytes consumed.
//	nil, 0          — not enough data yet; caller should wait for more bytes.
//	nil, -1         — protocol error; caller should close the connection (1002).
//	nil, -2         — the frame announces more than maxPayload; close with 1009.
//
// Masking is validated and unmasked in-place on a copy so the caller can hold
// the payload slice without worrying about aliasing.
//
// Performance:
//   - No allocations for control frames (payload ≤ 125 B): payload is a
//     small fixed-size array on the stack, copied out of buf.
//   - For data frames the payload is allocated once; masking is done in-place.
//   - The mask-XOR inner loop uses 32-bit word operations (4 bytes at a time)
//     to keep throughput high on large payloads.
func parseWSFrame(buf []byte, maxPayload int) (frame *wsFrame, consumed int) {
	return parseWSFrameOpts(buf, maxPayload, false, false)
}

// parseWSFrameWithMask parses one RFC 6455 frame. requireMasked is true only
// on the server receive path; the same decoder is also used by the client read
// pump, where server-to-client frames must be unmasked.
func parseWSFrameWithMask(buf []byte, maxPayload int, requireMasked bool) (frame *wsFrame, consumed int) {
	return parseWSFrameOpts(buf, maxPayload, requireMasked, false)
}

// parseWSFrameOpts is the decoder behind the two above. allowRSV1 is true on a
// connection that negotiated permessage-deflate, where RSV1 on the first frame of a
// data message means "this message is compressed" (RFC 7692 §6). Everywhere else
// — RSV2 and RSV3 always, RSV1 with no extension, RSV1 on a continuation or a
// control frame — a reserved bit is a protocol error (RFC 6455 §5.2).
func parseWSFrameOpts(buf []byte, maxPayload int, requireMasked, allowRSV1 bool) (frame *wsFrame, consumed int) {
	if len(buf) < 2 {
		return nil, 0
	}

	b0, b1 := buf[0], buf[1]
	fin := b0&0x80 != 0
	opcode := b0 & 0x0F
	// RSV2 and RSV3 are never negotiated.
	if b0&0x30 != 0 {
		return nil, wsParseProtocolError
	}
	rsv1 := b0&0x40 != 0
	if rsv1 && (!allowRSV1 || (opcode != wsOpText && opcode != wsOpBinary)) {
		return nil, wsParseProtocolError
	}
	if opcode != wsOpContinuation && opcode != wsOpText && opcode != wsOpBinary &&
		opcode != wsOpClose && opcode != wsOpPing && opcode != wsOpPong {
		return nil, wsParseProtocolError
	}
	masked := b1&0x80 != 0
	if requireMasked && !masked {
		return nil, wsParseProtocolError
	}
	payLen := int(b1 & 0x7F)

	// RFC 6455 §5.5: Control frames (opcode >= 0x8) MUST:
	//   1. Have a payload ≤ 125 bytes (no extended length encoding).
	//      payLen is 126 or 127 here means someone tried to use extended
	//      length for a control frame — that's a protocol error.
	//   2. NOT be fragmented (FIN must be 1).
	// Control frames: Close (0x8), Ping (0x9), Pong (0xA).
	isControl := opcode >= wsOpClose
	if isControl {
		if payLen > wsMaxControlPayload {
			return nil, wsParseProtocolError // control frame payload exceeds 125 bytes
		}
		if !fin {
			return nil, wsParseProtocolError // control frames must not be fragmented
		}
	}

	offset := 2
	switch payLen {
	case 126:
		if len(buf) < offset+2 {
			return nil, 0
		}
		payLen = int(binary.BigEndian.Uint16(buf[offset:]))
		offset += 2
	case 127:
		if len(buf) < offset+8 {
			return nil, 0
		}
		v := binary.BigEndian.Uint64(buf[offset:])
		if v&(uint64(1)<<63) != 0 {
			return nil, wsParseProtocolError // RFC 6455 §5.2: the top bit must be 0
		}
		if v > uint64(maxPayload) {
			return nil, wsParseTooBig
		}
		payLen = int(v)
		offset += 8
	}

	if payLen > maxPayload {
		return nil, wsParseTooBig
	}

	var maskKey [4]byte
	if masked {
		if len(buf) < offset+4 {
			return nil, 0
		}
		copy(maskKey[:], buf[offset:offset+4])
		offset += 4
	}

	// Defensive invariant: the frame header (base + extended length + mask)
	// must never exceed wsMaxFrameHeader (14 bytes = 2 + 8 + 4). If it does,
	// the parsing logic above has a bug — reject the frame rather than
	// silently reading corrupt data.
	if offset > wsMaxFrameHeader {
		return nil, wsParseProtocolError
	}

	if len(buf) < offset+payLen {
		return nil, 0
	}

	// Allocate and copy payload; unmask in-place.
	payload := make([]byte, payLen)
	copy(payload, buf[offset:offset+payLen])

	if masked && payLen > 0 {
		unmaskXOR(payload, maskKey)
	}

	f := wsFramePool.Get().(*wsFrame)
	f.opcode = opcode
	f.fin = fin
	f.rsv1 = rsv1
	f.payload = payload

	return f, offset + payLen
}

// unmaskXOR applies the RFC 6455 XOR mask to p in place.
// Processes 4 bytes at a time using 32-bit arithmetic, then handles the tail.
func unmaskXOR(p []byte, key [4]byte) {
	k32 := binary.BigEndian.Uint32(key[:])
	i := 0
	for ; i+4 <= len(p); i += 4 {
		v := binary.BigEndian.Uint32(p[i:])
		binary.BigEndian.PutUint32(p[i:], v^k32)
	}
	// Remaining bytes
	for ; i < len(p); i++ {
		p[i] ^= key[i&3]
	}
}

// ─── Frame builder ────────────────────────────────────────────────────────────

// wsFrameHeaderSize is the length of a frame header for a payload of n bytes,
// without the four-byte masking key.
func wsFrameHeaderSize(n int) int {
	switch {
	case n <= 125:
		return 2
	case n <= 65535:
		return 4
	default:
		return 10
	}
}

// buildWSFrame encodes a server-to-client frame (never masked per RFC 6455).
// For small payloads (≤ 125 B) the result fits in a stack buffer.
func buildWSFrame(opcode byte, payload []byte) []byte {
	return buildWSFrameEx(opcode, payload, false, false)
}

// buildWSFrameEx encodes one complete (FIN=1) frame.
//
// rsv1 marks the payload as a permessage-deflate compressed message, and mask
// selects the client-to-server encoding. A masked frame needs a fresh 32-bit key
// per frame from a source unpredictable to the peer (RFC 6455 §5.3): the key
// exists to stop a hostile intermediary steering the plaintext of a proxied
// stream, so it comes from crypto/rand, not math/rand. A read failure returns
// nil, which a send reports as an error rather than sending an unmasked frame.
func buildWSFrameEx(opcode byte, payload []byte, rsv1, mask bool) []byte {
	payLen := len(payload)
	headerSize := wsFrameHeaderSize(payLen)
	maskBit := byte(0)
	if mask {
		headerSize += 4 // mask key
		maskBit = 0x80
	}

	// The frame is the header plus the payload. The sum is taken in 64 bits and then
	// checked against the platform's int range, so a payload too large to frame is
	// refused here (a nil frame, which a send reports as an error) instead of
	// wrapping the size negative and panicking inside make. That can only happen on a
	// 32-bit platform, where a payload within a few bytes of 2 GiB would otherwise
	// overflow an int sum; on a 64-bit one no payload a process can hold gets near
	// the limit, and the check costs one comparison.
	total := int64(headerSize) + int64(payLen)
	if total > math.MaxInt {
		return nil
	}

	frame := make([]byte, int(total))
	frame[0] = 0x80 | opcode // FIN=1
	if rsv1 {
		frame[0] |= 0x40
	}
	switch {
	case payLen <= 125:
		frame[1] = maskBit | byte(payLen)
	case payLen <= 65535:
		frame[1] = maskBit | 126
		binary.BigEndian.PutUint16(frame[2:], uint16(payLen))
	default:
		frame[1] = maskBit | 127
		binary.BigEndian.PutUint64(frame[2:], uint64(payLen))
	}

	if !mask {
		copy(frame[headerSize:], payload)
		return frame
	}

	var key [4]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil
	}
	copy(frame[headerSize-4:], key[:])
	copy(frame[headerSize:], payload)
	if payLen > 0 {
		// Masking is its own inverse, so the routine the server uses to unmask an
		// inbound frame masks an outbound one.
		unmaskXOR(frame[headerSize:], key)
	}
	return frame
}

// buildWSFrameMasked encodes a client-to-server frame.
//
// RFC 6455 §5.3 requires a client to mask every frame it sends, with a fresh
// 32-bit key per frame from a source unpredictable to the peer. A conforming
// server closes the connection on an unmasked client frame — Breeze's own
// parseWSFrame tolerates both, but that is not something to rely on when the
// peer may be any implementation.
func buildWSFrameMasked(opcode byte, payload []byte) []byte {
	return buildWSFrameEx(opcode, payload, false, true)
}

// ─── WSConn ───────────────────────────────────────────────────────────────────

// wsRawConn is the transport surface WSConn needs.
//
// Both directions supply one. Inbound it is a gnetplus.Conn, which already has these
// three methods; outbound it is the adapter below over a dialed net.Conn. That is
// what lets a dialed connection be a *WSConn rather than a parallel type, so
// WSHub, WSHandler and every application helper work on a connection this process
// accepted and one it dialled without knowing which is which.
//
// Deliberately three methods and not gnetplus.Conn's forty: everything else on that
// interface is inbound-only (Next, Peek, Fd, InboundBuffered), and requiring them
// would mean the adapter faking a read path the client half does not use.
type wsRawConn interface {
	AsyncWrite(buf []byte, callback gnetplus.AsyncCallback) error
	Close() error
	RemoteAddr() net.Addr
}

// wsConnSeq numbers connections for WSConn.ID.
var wsConnSeq atomic.Uint64

// WSConn wraps a connection with WebSocket framing and is the handle
// exposed to user handlers.
//
// One type serves both directions. An inbound connection is created by the
// upgrade handler over the gnetplus.Conn the request arrived on; an outbound one is
// created by [DialWS] over a dialled socket. The difference is confined to two
// fields — the transport underneath and whether sends are masked — because RFC
// 6455 §5.3 requires a client to mask every frame it sends and forbids a server
// from masking any.
type WSConn struct {
	conn   wsRawConn
	hub    *WSHub
	closed atomic.Bool

	// client is true for a dialled connection, and decides masking. It is not a
	// configuration knob: the RFC makes it a property of which end of the
	// connection this is.
	client bool

	// id numbers the connection, from 1. Zero for a hand-built WSConn.
	id uint64

	// subprotocol is the one negotiated on an accepted connection. A dialled
	// connection keeps its own in clientState.
	subprotocol string

	// remote is the peer's address as read at the upgrade, for an accepted
	// connection. gnet clears a connection's address when it closes, and reading it
	// from another goroutine at that moment is a data race, so it is captured once
	// while the connection is known to be open; it also keeps the address available
	// to OnClose, where the live one is already gone.
	remote string

	// state is the accepted connection's server-side bookkeeping: message
	// assembly, the ordered dispatch queue and the close handshake. Nil for a
	// dialled connection, which is driven by its own read pump instead.
	state *wsConnState

	// deflate is non-nil when permessage-deflate was negotiated, and decides how
	// outgoing data messages are encoded. Immutable after the handshake.
	deflate *wsDeflateConfig

	// maxBuffered bounds the bytes a peer may leave unread before it is dropped
	// as a slow consumer; zero disables the accounting. queued is what has been
	// handed to the event loop and not yet written, and obuf is the loop's own
	// outbound buffer as of the last completed write. See write.
	maxBuffered    int64
	outboundPolicy WSOutboundPolicy
	queued         atomic.Int64
	pendingWrites  atomic.Int64 // inline-only ordering guard for writeOnLoop
	obuf           atomic.Int64
	obufWatch      atomic.Bool // a sampler is pending; see sampleOutbound

	// user is the application's per-connection value; see SetUserData.
	user atomic.Pointer[wsUserData]

	// clientState is nil for an accepted connection. It carries what only a
	// dialled one needs: the read pump's handler registration and its close
	// bookkeeping. Kept in a separate struct so an accepted connection — the
	// common case, one per client of a server — does not grow by its fields.
	clientState *wsClientState

	// clientReader is the blocking read pump, non-nil only for a dialled
	// connection. See websocket_client.go.
	clientReader *wsClientReader
}

// wsUserData boxes the application value so atomic.Pointer can hold values of
// differing concrete types, which atomic.Value would panic on.
type wsUserData struct{ v any }

// ID returns a number identifying this connection within the process, assigned in
// the order connections were accepted or dialled, from 1. It is meant for logs and
// as a map key that does not keep the connection alive; zero means a WSConn that
// was not created by Breeze.
func (wc *WSConn) ID() uint64 { return wc.id }

// SetUserData attaches one application value to the connection — a session, a
// user id, a struct of per-client state — so a handler does not need a side map
// keyed by *WSConn and the lock that goes with it. Safe from any goroutine.
func (wc *WSConn) SetUserData(v any) { wc.user.Store(&wsUserData{v: v}) }

// UserData returns what SetUserData stored, or nil.
func (wc *WSConn) UserData() any {
	if u := wc.user.Load(); u != nil {
		return u.v
	}
	return nil
}

// IsClosed reports whether the connection is closed or closing: Close has been
// called on it, the peer has sent a Close frame, or the socket has gone.
func (wc *WSConn) IsClosed() bool { return wc.closed.Load() }

// BufferedAmount is how many bytes this connection has accepted for sending and
// the network has not yet taken. It is tracked only when WSOptions.MaxBufferedAmount
// is set — the accounting costs an allocation per send, so it is not on for
// everyone — and is zero otherwise.
func (wc *WSConn) BufferedAmount() int64 { return wc.queued.Load() + wc.obuf.Load() }

// Send writes a message to this specific client. opcode is WsOpText or WsOpBinary;
// a ping or pong opcode sends that control frame. It is safe to call from any
// goroutine.
//
// When permessage-deflate was negotiated and the payload is worth it, the message
// is compressed. The payload is copied before Send returns, so the caller may
// reuse it.
func (wc *WSConn) Send(opcode byte, payload []byte) error {
	switch opcode {
	case wsOpText, wsOpBinary:
	case wsOpPing:
		return wc.Ping(payload)
	case wsOpPong:
		return wc.Pong(payload)
	default:
		return ErrWSBadOpcode
	}
	if wc.closed.Load() {
		return ErrWSConnClosed
	}
	frame := wc.buildDataFrame(opcode, payload)
	if frame == nil {
		return errWSPayloadTooLarge
	}
	return wc.write(frame)
}

// buildDataFrame encodes one data message for this connection, compressed when
// the connection negotiated compression and the message is worth compressing.
func (wc *WSConn) buildDataFrame(opcode byte, payload []byte) []byte {
	if wc.deflate != nil {
		if packed := wc.deflate.compress(payload); packed != nil {
			return buildWSFrameEx(opcode, packed, true, wc.client)
		}
	}
	return buildWSFrameEx(opcode, payload, false, wc.client)
}

// buildFrame encodes one uncompressed frame for this connection's role.
func (wc *WSConn) buildFrame(opcode byte, payload []byte) []byte {
	return buildWSFrameEx(opcode, payload, false, wc.client)
}

// rejectSlowConsumer applies policy without waiting for the peer or the socket.
func (wc *WSConn) rejectSlowConsumer() error {
	if wc.outboundPolicy == WSOutboundDrop {
		if wc.hub != nil {
			wc.hub.outboundDropped.Add(1)
		}
		return ErrWSOutboundDropped
	}
	code := uint16(WsClosePolicyViolation)
	if wc.outboundPolicy == WSOutboundClose1013 {
		code = WsCloseTryAgainLater
		if wc.hub != nil {
			wc.hub.outboundClosed1013.Add(1)
		}
	} else if wc.hub != nil {
		wc.hub.outboundClosed1008.Add(1)
	}
	wc.closeNow(code, "slow consumer")
	return ErrWSSlowConsumer
}

// write hands a finished frame to the transport.
//
// With MaxBufferedAmount set it also keeps count of what the peer has not taken.
// A peer that stops reading is otherwise free to make the server hold everything
// sent to it: gnet queues an unwritable frame in the connection's outbound buffer
// and nothing bounds that, so one dead or hostile client subscribed to a busy
// broadcast grows the process until the kernel kills it.
//
// The completion callback runs on the connection's event loop right after the
// write, which is the only place gnet's outbound-buffer size can be read without a
// race; the figure it leaves behind is what the next send is checked against.
func (wc *WSConn) write(frame []byte) error {
	limit := wc.maxBuffered
	inline := wc.state != nil && wc.state.route != nil && wc.state.route.opts.Inline
	if inline {
		wc.pendingWrites.Add(1)
	}
	if limit <= 0 {
		if !inline {
			return wc.conn.AsyncWrite(frame, nil)
		}
		err := wc.conn.AsyncWrite(frame, func(gnetplus.Conn, error) error {
			wc.pendingWrites.Add(-1)
			return nil
		})
		if err != nil {
			wc.pendingWrites.Add(-1)
		}
		return err
	}

	n := int64(len(frame))
	if wc.queued.Add(n)+wc.obuf.Load() > limit {
		wc.queued.Add(-n)
		if inline {
			wc.pendingWrites.Add(-1)
		}
		return wc.rejectSlowConsumer()
	}
	err := wc.conn.AsyncWrite(frame, func(c gnetplus.Conn, _ error) error {
		wc.queued.Add(-n)
		if inline {
			wc.pendingWrites.Add(-1)
		}
		if c != nil {
			wc.sampleOutbound(c)
		}
		return nil
	})
	if err != nil {
		wc.queued.Add(-n)
		if inline {
			wc.pendingWrites.Add(-1)
		}
	}
	return err
}

// Outbound-buffer sampling.
//
// gnet's outbound buffer may only be read on the connection's event loop, and gnet
// raises no event when it empties: the buffer drains when the socket becomes writable,
// long after the AsyncWrite callback that last looked at it. Reading it only there left
// obuf frozen at whatever it was when the last send returned, so a peer that had since
// taken everything still showed a full buffer. BufferedAmount never fell back to zero,
// and the next burst was checked against bytes the peer was no longer holding.
//
// So a sample that finds the buffer non-empty is followed by more of them, on the
// loop, until one finds it empty. A peer that is reading drains within a millisecond or
// two, so that is usually the first or second; a peer that is not keeps being sampled,
// ever less often, until it is dropped or its connection closes. A connection whose
// buffer is empty costs nothing.
const (
	wsOutboundSampleMin = time.Millisecond
	wsOutboundSampleMax = 100 * time.Millisecond
)

// wsOutboundBuffered is the part of a gnet connection that the sampling reads.
type wsOutboundBuffered interface{ OutboundBuffered() int }

// sampleOutbound records the size of c's outbound buffer in obuf and, while it is not
// empty, arranges for it to be recorded again. It must run on c's event loop.
func (wc *WSConn) sampleOutbound(c wsOutboundBuffered) {
	n := int64(c.OutboundBuffered())
	wc.obuf.Store(n)
	if n == 0 || wc.maxBuffered <= 0 {
		// Nothing to follow up, or nothing that reads the figure: without
		// MaxBufferedAmount only the loop-side protocol writes record it at all.
		return
	}
	lp, ok := c.(interface{ EventLoop() gnetplus.EventLoop })
	if !ok {
		return
	}
	// One sampler per connection. Everything that starts or ends one runs on the
	// loop, so there is no window in which a sampler has decided to stop but still
	// holds the flag.
	loop := lp.EventLoop()
	if loop == nil || !wc.obufWatch.CompareAndSwap(false, true) {
		return
	}
	wc.resampleOutbound(loop, c, wsOutboundSampleMin)
}

// resampleOutbound looks at c's outbound buffer again after delay and, if it still
// holds anything, once more after twice as long, up to wsOutboundSampleMax.
//
// loop is taken from the connection while on its loop and passed on, because c itself
// may be reused once it closes, and the timer goroutine must not read it then.
func (wc *WSConn) resampleOutbound(loop gnetplus.EventLoop, c wsOutboundBuffered, delay time.Duration) {
	time.AfterFunc(delay, func() {
		err := loop.Execute(context.Background(), gnetplus.RunnableFunc(func(context.Context) error {
			if wc.closed.Load() {
				wc.obufWatch.Store(false)
				return nil
			}
			if r, ok := c.(interface{ refreshOutbound() }); ok {
				r.refreshOutbound() // a TLS session keeps its own copy of the figure
			}
			n := int64(c.OutboundBuffered())
			wc.obuf.Store(n)
			if n == 0 {
				wc.obufWatch.Store(false)
				return nil
			}
			wc.resampleOutbound(loop, c, min(2*delay, wsOutboundSampleMax))
			return nil
		}))
		if err != nil {
			// The engine is stopping: nothing will run on this loop again.
			wc.obufWatch.Store(false)
		}
	})
}

// writeOnLoop is the direct-write fast path for protocol frames generated by
// handleWSTraffic itself. gnet documents Write as not concurrency-safe, so this
// method must only be called by that connection's event-loop callback. Public Send
// keeps using AsyncWrite because it is explicitly safe from every goroutine.
func (wc *WSConn) writeOnLoop(frame []byte) error {
	c, ok := wc.conn.(interface {
		Write([]byte) (int, error)
		OutboundBuffered() int
	})
	if runtime.GOOS == "windows" || !ok || wc.pendingWrites.Load() != 0 {
		// gnet's Unix Write is non-blocking; its Windows backend uses a blocking
		// net.Conn Write, which must stay off an event loop. A pending Send also
		// requires AsyncWrite so this protocol frame cannot overtake it.
		return wc.write(frame)
	}
	if limit := wc.maxBuffered; limit > 0 && wc.obuf.Load()+wc.queued.Load()+int64(len(frame)) > limit {
		return wc.rejectSlowConsumer()
	}
	_, err := c.Write(frame)
	wc.sampleOutbound(c)
	return err
}

// SendText is a convenience wrapper for text messages.
func (wc *WSConn) SendText(msg string) error {
	return wc.Send(wsOpText, []byte(msg))
}

// SendBinary is a convenience wrapper for binary messages.
func (wc *WSConn) SendBinary(msg []byte) error {
	return wc.Send(wsOpBinary, msg)
}

// SendJSON marshals v with github.com/nelthaarion/go-json-plus and sends it as a text message.
func (wc *WSConn) SendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return wc.Send(wsOpText, b)
}

// SendPrepared sends a message encoded ahead of time. See [WSPreparedMessage].
func (wc *WSConn) SendPrepared(pm *WSPreparedMessage) error {
	if pm == nil {
		return errors.New("websocket: nil prepared message")
	}
	if wc.closed.Load() {
		return ErrWSConnClosed
	}
	frame := pm.frameFor(wc)
	if frame == nil {
		return errWSPayloadTooLarge
	}
	return wc.write(frame)
}

// wsCloseFrameBody builds the payload of a Close frame and returns the code and
// reason as they will be sent.
//
// Zero and 1005 mean "no status": 1005 is reserved precisely so that it is never
// sent (RFC 6455 §7.4.1), and the way to say nothing is an empty body. An invalid
// code is replaced by 1002 rather than sent, and a reason that is not UTF-8 by a
// fixed one, because the receiving side would fail the connection over either.
// The reason is cut to what fits a control frame at a rune boundary.
func wsCloseFrameBody(code uint16, reason string) (uint16, []byte, string) {
	if code == 0 || code == WsCloseNoStatusRcvd {
		return WsCloseNoStatusRcvd, nil, ""
	}
	if !validWSCloseCode(code) {
		code = WsCloseProtocolError
	}
	if !utf8.ValidString(reason) {
		reason = "protocol error"
	}
	if len(reason) > wsMaxControlPayload-2 {
		reason = reason[:wsMaxControlPayload-2]
		for !utf8.ValidString(reason) {
			reason = reason[:len(reason)-1]
		}
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload, code)
	copy(payload[2:], reason)
	return code, payload, reason
}

// Close starts the closing handshake: it sends a Close frame with code and reason.
//
// On an accepted connection the socket is then left open, so the peer can read the
// frame and answer it, and is closed when the peer's Close frame arrives or after
// WSOptions.CloseTimeout, whichever comes first. Closing the socket straight after
// writing the frame — what this used to do — can reset the connection under a peer
// that is still sending, and a reset can destroy a Close frame the peer has not read
// yet, so it reports 1006 for what was a clean close.
//
// OnClose runs once, with the peer's code when it answered and otherwise the code
// given here. Further sends are refused immediately. Close is idempotent and safe
// from any goroutine, including a handler.
//
// A dialled connection closes its socket straight after the frame, as before.
func (wc *WSConn) Close(code uint16, reason string) {
	wc.closeWith(code, reason, false)
}

// closeNow is Close without the wait: frame out, socket closed. It is for a peer
// that cannot be expected to answer — one that is not reading, or has been silent
// past its idle timeout.
func (wc *WSConn) closeNow(code uint16, reason string) {
	wc.closeWith(code, reason, true)
}

func (wc *WSConn) closeWith(code uint16, reason string, immediate bool) {
	if wc.closed.Swap(true) {
		return // already closed
	}
	code, payload, reason := wsCloseFrameBody(code, reason)
	if wc.state != nil {
		// Recorded before the frame leaves, so whichever path later tells the
		// handler the connection is gone reports what this call asked for.
		wc.state.recordLocalClose(code, reason)
	}
	_ = wc.conn.AsyncWrite(wc.buildFrame(wsOpClose, payload), nil)

	if wc.state != nil && !immediate {
		wc.state.beginClosing()
	} else {
		_ = wc.conn.Close()
	}
	if wc.clientState != nil {
		wc.clientState.fireClose(code, reason)
	}
}

// Terminate drops the connection without a closing handshake: no Close frame, the
// socket closed at once. It is what is left for a peer that is gone, and it also
// cuts short a Close that is still waiting for an answer. OnClose reports 1006 for
// a connection that had not begun closing, and the code it was closing with for one
// that had, as it does when the close timeout is what ends the wait.
func (wc *WSConn) Terminate() {
	first := !wc.closed.Swap(true)
	if wc.state != nil {
		if first {
			wc.state.recordLocalClose(WsCloseAbnormalClosure, "terminated")
		}
		wc.state.s.terminateWS(wc.state)
		return
	}
	_ = wc.conn.Close()
	if first && wc.clientState != nil {
		wc.clientState.fireClose(WsCloseAbnormalClosure, "terminated")
	}
}

func validWSCloseCode(code uint16) bool {
	if code >= 3000 && code <= 4999 {
		return true
	}
	switch code {
	case 1000, 1001, 1002, 1003, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014:
		return true
	default:
		return false
	}
}

// RemoteAddr returns the peer's address. On an accepted connection it is the
// address at the time of the upgrade, so it stays valid — and safe to read from any
// goroutine — after the connection has closed, including in OnClose.
func (wc *WSConn) RemoteAddr() string {
	if wc.remote != "" {
		return wc.remote
	}
	if wc.conn == nil {
		return ""
	}
	if addr := wc.conn.RemoteAddr(); addr != nil {
		return addr.String()
	}
	return ""
}

// ─── Prepared messages ───────────────────────────────────────────────────────

// WSPreparedMessage is a message encoded once and sent to many connections.
//
// Encoding a frame is cheap for a short message and not for a large one, and
// compressing it is not cheap at all; a broadcast to ten thousand clients that
// does either per client does ten thousand times the work for one result. A
// prepared message holds the frame, and — built on first use, once, under a lock —
// its compressed form, and hands the same bytes to every connection that can take
// them.
//
// That is possible because connections negotiate no_context_takeover (see
// websocket_deflate.go): with a shared compression window every connection's frames
// would differ. A dialled connection's frames must be masked per frame, so it
// builds its own from the payload.
//
// Safe for concurrent use. Create one with [NewWSPreparedMessage].
type WSPreparedMessage struct {
	opcode byte
	// plain is the complete unmasked, uncompressed frame; the payload is its tail.
	plain []byte
	hdr   int

	mu       sync.Mutex
	deflated []wsPreparedDeflate
}

// wsPreparedDeflate is the compressed frame for one compression level; frame is nil
// when compressing did not make the message smaller.
type wsPreparedDeflate struct {
	level int
	frame []byte
}

// NewWSPreparedMessage encodes a data message (WsOpText or WsOpBinary) for
// repeated sending. The payload is copied.
func NewWSPreparedMessage(opcode byte, payload []byte) (*WSPreparedMessage, error) {
	switch opcode {
	case wsOpText, wsOpBinary:
	case wsOpPing, wsOpPong:
		if len(payload) > wsMaxControlPayload {
			return nil, errors.New("websocket: control payload exceeds 125 bytes")
		}
	default:
		return nil, ErrWSBadOpcode
	}
	frame := buildWSFrameEx(opcode, payload, false, false)
	if frame == nil {
		return nil, errWSPayloadTooLarge
	}
	return &WSPreparedMessage{opcode: opcode, plain: frame, hdr: wsFrameHeaderSize(len(payload))}, nil
}

func (pm *WSPreparedMessage) payload() []byte { return pm.plain[pm.hdr:] }

// frameFor picks the bytes to write to wc.
func (pm *WSPreparedMessage) frameFor(wc *WSConn) []byte {
	if wc.client {
		// Masked per frame, so nothing is shareable.
		if pm.opcode == wsOpText || pm.opcode == wsOpBinary {
			return wc.buildDataFrame(pm.opcode, pm.payload())
		}
		return wc.buildFrame(pm.opcode, pm.payload())
	}
	if d := wc.deflate; d != nil && (pm.opcode == wsOpText || pm.opcode == wsOpBinary) &&
		len(pm.payload()) > 0 && len(pm.payload()) >= d.threshold {
		if frame := pm.deflatedFrame(d.level); frame != nil {
			return frame
		}
	}
	return pm.plain
}

// deflatedFrame returns the compressed frame for level, compressing on first use.
func (pm *WSPreparedMessage) deflatedFrame(level int) []byte {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for _, d := range pm.deflated {
		if d.level == level {
			return d.frame
		}
	}
	var frame []byte
	if out, err := wsDeflate(level, pm.payload()); err == nil && len(out) < len(pm.payload()) {
		frame = buildWSFrameEx(pm.opcode, out, true, false)
	}
	pm.deflated = append(pm.deflated, wsPreparedDeflate{level: level, frame: frame})
	return frame
}

// ─── WSHub ────────────────────────────────────────────────────────────────────

// wsHubShardCount spreads registry mutation across independent locks. IDs, not
// pointers, select a shard, so the distribution is stable for the connection's life.
const wsHubShardCount = 32

type wsHubShard struct {
	mu      sync.RWMutex
	clients map[uint64]*WSConn
}

type wsHubTargetSnapshot struct {
	version uint64
	conns   []*WSConn
}

// WSHub is a thread-safe registry of all active WebSocket connections.
// It provides efficient broadcast and per-client targeting.
//
// Design:
//   - 32 independently locked shards keyed by stable connection ID; Count is an
//     atomic O(1) read and Lookup touches one shard.
//   - Broadcast builds the frame once — compressed once too, if any recipient
//     negotiated compression — and queues it on every recipient's event loop.
//     Queuing is what AsyncWrite does and it never waits for the peer, so a slow
//     client cannot hold up the others and no goroutine or pool slot is spent per
//     recipient.
type WSHub struct {
	shards [wsHubShardCount]wsHubShard
	pool   *WorkerPool
	count  atomic.Int64

	targetVersion atomic.Uint64
	targetCache   atomic.Pointer[wsHubTargetSnapshot]
	targetMu      sync.Mutex

	slowHandlers   atomic.Uint64
	slowHandlerMax atomic.Int64
	handlerPanics  atomic.Uint64

	outboundDropped    atomic.Uint64
	outboundClosed1008 atomic.Uint64
	outboundClosed1013 atomic.Uint64
	topicLimitRejected atomic.Uint64
	connLimitRejected  atomic.Uint64
	routeRejected      atomic.Uint64
	ipRejected         atomic.Uint64
	inflateRejected    atomic.Uint64
	pingsSent          atomic.Uint64
	idleClosed         atomic.Uint64
	deflateNegotiated  atomic.Uint64
	subprotocols       atomic.Uint64
	protocolErrors     atomic.Uint64
	messageTooBig      atomic.Uint64
	shutdownDrains     atomic.Uint64

	// Topic subscriptions. Both maps are guarded by tmu and kept in step: topics is
	// what Publish reads, byConn is what lets a closing connection leave all of its
	// topics without a scan.
	tmu    sync.RWMutex
	topics map[string]map[*WSConn]struct{}
	byConn map[*WSConn]map[string]struct{}
}

// newWSHub creates a hub. pool may be nil.
func newWSHub(pool *WorkerPool) *WSHub {
	return &WSHub{pool: pool}
}

func (h *WSHub) shard(id uint64) *wsHubShard { return &h.shards[id%wsHubShardCount] }

// recordSlowHandler retains both the count and the worst observed callback.
func (h *WSHub) recordSlowHandler(elapsed time.Duration) {
	h.slowHandlers.Add(1)
	ns := int64(elapsed)
	for old := h.slowHandlerMax.Load(); ns > old; old = h.slowHandlerMax.Load() {
		if h.slowHandlerMax.CompareAndSwap(old, ns) {
			return
		}
	}
}

// register adds wc to the hub.
func (h *WSHub) register(wc *WSConn) {
	if wc.id == 0 {
		wc.id = wsConnSeq.Add(1)
	}
	sh := h.shard(wc.id)
	sh.mu.Lock()
	changed := false
	if _, ok := sh.clients[wc.id]; !ok {
		if sh.clients == nil {
			sh.clients = make(map[uint64]*WSConn)
		}
		sh.clients[wc.id] = wc
		h.count.Add(1)
		changed = true
	}
	sh.mu.Unlock()
	if changed {
		h.invalidateTargets()
	}
}

// unregister removes wc from the hub, and from every topic it joined. It is
// idempotent: the count only moves when wc was actually present, so a connection
// reaching here by two routes cannot drive Count negative.
func (h *WSHub) unregister(wc *WSConn) {
	sh := h.shard(wc.id)
	sh.mu.Lock()
	changed := false
	if _, ok := sh.clients[wc.id]; ok {
		delete(sh.clients, wc.id)
		h.count.Add(-1)
		changed = true
	}
	sh.mu.Unlock()
	if changed {
		h.invalidateTargets()
	}
	h.dropSubscriptions(wc)
}

// invalidateTargets releases the old snapshot immediately and serializes with a
// rebuild. It runs only on registry mutations, never on the fan-out cache hit.
func (h *WSHub) invalidateTargets() {
	h.targetMu.Lock()
	h.targetVersion.Add(1)
	h.targetCache.Store(nil)
	h.targetMu.Unlock()
}

// cachedTargets returns an immutable snapshot. A registry mutation advances the
// version, so concurrent rebuilds cannot make a stale snapshot current again.
func (h *WSHub) cachedTargets() []*WSConn {
	version := h.targetVersion.Load()
	if snap := h.targetCache.Load(); snap != nil && snap.version == version {
		return snap.conns
	}
	h.targetMu.Lock()
	defer h.targetMu.Unlock()
	version = h.targetVersion.Load()
	if snap := h.targetCache.Load(); snap != nil && snap.version == version {
		return snap.conns
	}
	out := make([]*WSConn, 0, int(h.count.Load()))
	for i := range h.shards {
		sh := &h.shards[i]
		sh.mu.RLock()
		for _, wc := range sh.clients {
			if !wc.closed.Load() {
				out = append(out, wc)
			}
		}
		sh.mu.RUnlock()
	}
	h.targetCache.Store(&wsHubTargetSnapshot{version: version, conns: out})
	return out
}

// targets returns a private, filtered snapshot for callbacks and public callers.
func (h *WSHub) targets(skip *WSConn, keep func(*WSConn) bool) []*WSConn {
	cached := h.cachedTargets()
	out := make([]*WSConn, 0, len(cached))
	for _, wc := range cached {
		if wc != skip && !wc.closed.Load() {
			out = append(out, wc)
		}
	}
	if keep != nil {
		kept := out[:0]
		for _, wc := range out {
			if keep(wc) {
				kept = append(kept, wc)
			}
		}
		out = kept
	}
	return out
}

// sendAll queues pm on every connection and reports how many accepted it.
func sendAll(conns []*WSConn, pm *WSPreparedMessage) int {
	sent := 0
	for _, wc := range conns {
		if wc.SendPrepared(pm) == nil {
			sent++
		}
	}
	return sent
}

func sendAllExcept(conns []*WSConn, pm *WSPreparedMessage, skip *WSConn) int {
	sent := 0
	for _, wc := range conns {
		if wc != skip && wc.SendPrepared(pm) == nil {
			sent++
		}
	}
	return sent
}

// Broadcast sends payload to every connected client.
// The frame is encoded once; all clients receive the same byte slice.
// Delivery is async: individual slow clients cannot block others.
func (h *WSHub) Broadcast(opcode byte, payload []byte) {
	pm, err := NewWSPreparedMessage(opcode, payload)
	if err != nil {
		return
	}
	sendAll(h.cachedTargets(), pm)
}

// BroadcastText is a convenience wrapper for text broadcast.
func (h *WSHub) BroadcastText(msg string) {
	h.Broadcast(wsOpText, []byte(msg))
}

// BroadcastBinary is a convenience wrapper for binary broadcast.
func (h *WSHub) BroadcastBinary(msg []byte) {
	h.Broadcast(wsOpBinary, msg)
}

// BroadcastExcept sends to all clients except the given one (e.g. echo-exclude).
func (h *WSHub) BroadcastExcept(opcode byte, payload []byte, skip *WSConn) {
	pm, err := NewWSPreparedMessage(opcode, payload)
	if err != nil {
		return
	}
	sendAllExcept(h.cachedTargets(), pm, skip)
}

// BroadcastFilter sends to every client for which keep returns true. keep runs on
// the calling goroutine, once per open connection.
func (h *WSHub) BroadcastFilter(opcode byte, payload []byte, keep func(*WSConn) bool) {
	pm, err := NewWSPreparedMessage(opcode, payload)
	if err != nil {
		return
	}
	sendAll(h.targets(nil, keep), pm)
}

// BroadcastPrepared sends an already-encoded message to every client and returns
// how many accepted it.
func (h *WSHub) BroadcastPrepared(pm *WSPreparedMessage) int {
	if pm == nil {
		return 0
	}
	return sendAll(h.cachedTargets(), pm)
}

// Each calls fn for every open connection until fn returns false. It works on a
// snapshot, so fn may send to, close or subscribe connections without deadlocking
// against the hub, and a connection that closes meanwhile may still be visited.
func (h *WSHub) Each(fn func(*WSConn) bool) {
	for _, wc := range h.targets(nil, nil) {
		if !fn(wc) {
			return
		}
	}
}

// Connections returns a snapshot of the open connections.
func (h *WSHub) Connections() []*WSConn { return h.targets(nil, nil) }

// CloseAll starts the closing handshake on every open connection.
func (h *WSHub) CloseAll(code uint16, reason string) {
	for _, wc := range h.targets(nil, nil) {
		wc.Close(code, reason)
	}
}

// Count returns the number of active WebSocket connections.
func (h *WSHub) Count() int64 {
	return h.count.Load()
}

// Lookup returns the open connection with id, or nil. It does not keep closed
// connections alive and performs only one shard lookup.
func (h *WSHub) Lookup(id uint64) *WSConn {
	sh := h.shard(id)
	sh.mu.RLock()
	wc := sh.clients[id]
	sh.mu.RUnlock()
	return wc
}

// ─── Topics ──────────────────────────────────────────────────────────────────

// Subscribe adds wc to topic, so [WSHub.Publish] to that topic reaches it. It
// reports false for a connection that is closed or not in this hub. A connection
// is removed from all of its topics when it closes, so nothing needs cleaning up.
func (wc *WSConn) Subscribe(topic string) bool {
	if wc.hub == nil {
		return false
	}
	return wc.hub.subscribe(wc, topic)
}

// Unsubscribe removes wc from topic.
func (wc *WSConn) Unsubscribe(topic string) {
	if wc.hub != nil {
		wc.hub.unsubscribe(wc, topic)
	}
}

// Topics returns the topics wc is subscribed to, in no particular order.
func (wc *WSConn) Topics() []string {
	if wc.hub == nil {
		return nil
	}
	return wc.hub.topicsOf(wc)
}

func (h *WSHub) subscribe(wc *WSConn, topic string) bool {
	h.tmu.Lock()
	defer h.tmu.Unlock()
	// unregister removes registry membership before subscriptions. Checking both
	// under tmu closes the race with a late Subscribe during connection teardown.
	if wc.closed.Load() || wc.id == 0 || h.Lookup(wc.id) != wc {
		return false
	}
	mine := h.byConn[wc]
	if _, exists := mine[topic]; exists {
		return true
	}
	maxTopics, maxSubscribers := 0, 0
	if wc.state != nil && wc.state.route != nil {
		maxTopics = wc.state.route.opts.MaxTopicsPerConnection
		maxSubscribers = wc.state.route.opts.MaxTopicSubscribers
	}
	if maxTopics > 0 && len(mine) >= maxTopics {
		h.connLimitRejected.Add(1)
		return false
	}
	subs := h.topics[topic]
	if maxSubscribers > 0 && len(subs) >= maxSubscribers {
		h.topicLimitRejected.Add(1)
		return false
	}
	if h.topics == nil {
		h.topics = make(map[string]map[*WSConn]struct{})
		h.byConn = make(map[*WSConn]map[string]struct{})
	}
	subs = h.topics[topic]
	if subs == nil {
		subs = make(map[*WSConn]struct{})
		h.topics[topic] = subs
	}
	subs[wc] = struct{}{}
	mine = h.byConn[wc]
	if mine == nil {
		mine = make(map[string]struct{})
		h.byConn[wc] = mine
	}
	mine[topic] = struct{}{}
	return true
}

func (h *WSHub) unsubscribe(wc *WSConn, topic string) {
	h.tmu.Lock()
	defer h.tmu.Unlock()
	h.leaveLocked(wc, topic)
}

// leaveLocked removes wc from one topic. tmu must be held.
func (h *WSHub) leaveLocked(wc *WSConn, topic string) {
	if subs := h.topics[topic]; subs != nil {
		delete(subs, wc)
		if len(subs) == 0 {
			delete(h.topics, topic) // an emptied topic must not stay as a key forever
		}
	}
	if mine := h.byConn[wc]; mine != nil {
		delete(mine, topic)
		if len(mine) == 0 {
			delete(h.byConn, wc)
		}
	}
}

// dropSubscriptions removes wc from every topic it joined.
func (h *WSHub) dropSubscriptions(wc *WSConn) {
	h.tmu.Lock()
	for topic := range h.byConn[wc] {
		if subs := h.topics[topic]; subs != nil {
			delete(subs, wc)
			if len(subs) == 0 {
				delete(h.topics, topic)
			}
		}
	}
	delete(h.byConn, wc)
	h.tmu.Unlock()
}

func (h *WSHub) topicsOf(wc *WSConn) []string {
	h.tmu.RLock()
	defer h.tmu.RUnlock()
	mine := h.byConn[wc]
	out := make([]string, 0, len(mine))
	for topic := range mine {
		out = append(out, topic)
	}
	return out
}

// subscribers snapshots the open connections subscribed to topic.
func (h *WSHub) subscribers(topic string, skip *WSConn) []*WSConn {
	h.tmu.RLock()
	subs := h.topics[topic]
	out := make([]*WSConn, 0, len(subs))
	for wc := range subs {
		if wc != skip && !wc.closed.Load() {
			out = append(out, wc)
		}
	}
	h.tmu.RUnlock()
	return out
}

// Publish sends a message to every connection subscribed to topic and returns how
// many accepted it. Like Broadcast, the frame is encoded (and compressed) once.
func (h *WSHub) Publish(topic string, opcode byte, payload []byte) int {
	return h.PublishExcept(topic, opcode, payload, nil)
}

// PublishExcept is Publish without the sender, for the chat-room case where the
// author is not sent their own message back.
func (h *WSHub) PublishExcept(topic string, opcode byte, payload []byte, skip *WSConn) int {
	pm, err := NewWSPreparedMessage(opcode, payload)
	if err != nil {
		return 0
	}
	return sendAll(h.subscribers(topic, skip), pm)
}

// BroadcastTo is the room-oriented name for Publish.
func (h *WSHub) BroadcastTo(topic string, opcode byte, payload []byte) int {
	return h.Publish(topic, opcode, payload)
}

// BroadcastToExcept is the room-oriented name for PublishExcept.
func (h *WSHub) BroadcastToExcept(topic string, opcode byte, payload []byte, skip *WSConn) int {
	return h.PublishExcept(topic, opcode, payload, skip)
}

// PublishPrepared is Publish for an already-encoded message.
func (h *WSHub) PublishPrepared(topic string, pm *WSPreparedMessage) int {
	if pm == nil {
		return 0
	}
	return sendAll(h.subscribers(topic, nil), pm)
}

// Subscribers returns how many open connections are subscribed to topic.
func (h *WSHub) Subscribers(topic string) int {
	h.tmu.RLock()
	defer h.tmu.RUnlock()
	return len(h.topics[topic])
}

// Topics returns every topic that has at least one subscriber.
func (h *WSHub) Topics() []string {
	h.tmu.RLock()
	defer h.tmu.RUnlock()
	out := make([]string, 0, len(h.topics))
	for topic := range h.topics {
		out = append(out, topic)
	}
	return out
}

// ─── WSHandler ────────────────────────────────────────────────────────────────

// WSHandler is the user-facing interface for WebSocket event handling.
//
// Calls for one connection are made one at a time, in this order: OnConnect, then
// every OnMessage in the order the peer sent them, then OnClose. A handler may also
// implement [WSPingHandler] and [WSPongHandler] to see those control frames; they
// arrive on the same ordered queue.
type WSHandler interface {
	// OnConnect is called once after the handshake completes.
	OnConnect(conn *WSConn)
	// OnMessage is called for each complete message (after defragmentation and
	// decompression). opcode is WsOpText or WsOpBinary.
	OnMessage(conn *WSConn, opcode byte, payload []byte)
	// OnClose is called when the connection closes, with the close code and reason.
	OnClose(conn *WSConn, code uint16, reason string)
}

// WSPingHandler is implemented by a handler that wants to see the peer's Ping
// frames. The Pong reply is sent automatically and at once whether or not this is
// implemented; this only reports that the ping happened.
type WSPingHandler interface {
	OnPing(conn *WSConn, payload []byte)
}

// WSPongHandler is implemented by a handler that wants to see the peer's Pong
// frames — the answer to a [WSConn.Ping], or an unsolicited heartbeat.
type WSPongHandler interface {
	OnPong(conn *WSConn, payload []byte)
}

// WSHandlerFunc is a functional variant so users can inline handlers without
// defining a struct. Fields that are nil are silently skipped.
type WSHandlerFunc struct {
	Connect func(conn *WSConn)
	Message func(conn *WSConn, opcode byte, payload []byte)
	Close   func(conn *WSConn, code uint16, reason string)
	// Ping and Pong are optional; leaving them nil costs nothing, because the
	// frames are then not queued for the handler at all.
	Ping func(conn *WSConn, payload []byte)
	Pong func(conn *WSConn, payload []byte)
}

func (h *WSHandlerFunc) OnConnect(c *WSConn) {
	if h.Connect != nil {
		h.Connect(c)
	}
}

func (h *WSHandlerFunc) OnMessage(c *WSConn, op byte, p []byte) {
	if h.Message != nil {
		h.Message(c, op, p)
	}
}

func (h *WSHandlerFunc) OnClose(c *WSConn, code uint16, reason string) {
	if h.Close != nil {
		h.Close(c, code, reason)
	}
}

// OnPing implements [WSPingHandler].
func (h *WSHandlerFunc) OnPing(c *WSConn, p []byte) {
	if h.Ping != nil {
		h.Ping(c, p)
	}
}

// OnPong implements [WSPongHandler].
func (h *WSHandlerFunc) OnPong(c *WSConn, p []byte) {
	if h.Pong != nil {
		h.Pong(c, p)
	}
}
