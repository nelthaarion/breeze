package breeze

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// tls_session.go — one TLS connection: its state machine, the in-memory transport
// crypto/tls runs on, and the plaintext gnetplus.Conn the inner handler sees.
//
// Threading, in one place (see docs/adr/0001-native-tls.md for the why):
//
//   - The event loop owns the session. It is the only goroutine that writes to the
//     socket, that decrypts, and — in the data phase — that encrypts. Every record
//     therefore reaches the wire in the order crypto/tls numbered it.
//   - The handshake goroutine runs tls.Conn.Handshake. It reads from tr.in (fed by the
//     loop) and appends its output to tr.out; after each write it wakes the loop,
//     which flushes. It never touches the socket.
//   - Any goroutine may call AsyncWrite, Wake and Close: they queue under s.mu and
//     wake the loop.

const (
	tlsStateHello int32 = iota
	tlsStateHandshake
	tlsStateHandshakeDone
	tlsStateHandshakeFailed
	tlsStateData
	tlsStateClosed
)

var (
	errTLSHandshakeTimeout = errors.New("tls: handshake timed out")
	errTLSBudget           = errors.New("tls: connection exceeded its memory budget")
	errTLSNotEstablished   = errors.New("tls: connection is not established")
)

// tlsWouldBlock is the transport's "no more bytes now". crypto/tls leaves its state
// intact for a net.Error whose Temporary() is true (conn.go readRecordOrCCS), which is
// what lets the loop read records without blocking. TestTLSTemporaryErrorContract pins
// that behaviour.
type tlsWouldBlock struct{}

func (tlsWouldBlock) Error() string   { return "tls transport: would block" }
func (tlsWouldBlock) Timeout() bool   { return true }
func (tlsWouldBlock) Temporary() bool { return true }

var errTLSWouldBlock net.Error = tlsWouldBlock{}

// buffers --------------------------------------------------------------------------

const (
	tlsPlainChunk  = 16 << 10 // room kept free for one record's plaintext
	tlsOutBufStart = 16 << 10
	tlsBufMaxKeep  = 256 << 10 // pooled buffers larger than this are dropped
)

var tlsBufPool = sync.Pool{New: func() any { b := make([]byte, 0, tlsOutBufStart+tlsPlainChunk); return &b }}

func getTLSBuf() *[]byte { return tlsBufPool.Get().(*[]byte) }

func putTLSBuf(b *[]byte) {
	if b == nil || cap(*b) > tlsBufMaxKeep {
		return
	}
	*b = (*b)[:0]
	tlsBufPool.Put(b)
}

// transport ------------------------------------------------------------------------

// tlsTransport is the net.Conn crypto/tls reads and writes.
type tlsTransport struct {
	s *tlsSession

	mu     sync.Mutex
	inBuf  []byte // inbound bytes not yet read by crypto/tls (owned)
	inOff  int
	out    *[]byte // ciphertext not yet handed to the socket (pooled)
	closed bool

	// handshake phase only
	blocking bool          // Read blocks (handshake goroutine) or returns would-block (loop)
	notify   chan struct{} // the loop fed inBuf
	deadline time.Time
	timer    *time.Timer
	cpu      bool // the handshake goroutine holds a CPU slot

	// data phase, event loop only
	src []byte // gnet's read buffer, lent for one OnTraffic

	local, remote net.Addr
}

func (t *tlsTransport) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !t.blocking {
		if t.inOff < len(t.inBuf) { // left over from the handshake phase
			n := copy(p, t.inBuf[t.inOff:])
			t.inOff += n
			if t.inOff == len(t.inBuf) {
				t.inBuf, t.inOff = nil, 0
			}
			return n, nil
		}
		if len(t.src) == 0 {
			return 0, errTLSWouldBlock
		}
		n := copy(p, t.src)
		t.src = t.src[n:]
		return n, nil
	}
	for {
		t.mu.Lock()
		if t.inOff < len(t.inBuf) {
			n := copy(p, t.inBuf[t.inOff:])
			t.inOff += n
			if t.inOff == len(t.inBuf) {
				t.inBuf, t.inOff = t.inBuf[:0], 0
			}
			t.mu.Unlock()
			return n, nil
		}
		if t.closed {
			t.mu.Unlock()
			return 0, net.ErrClosed
		}
		t.mu.Unlock()
		if err := t.wait(); err != nil {
			return 0, err
		}
	}
}

// wait blocks the handshake goroutine until the loop feeds bytes, the deadline passes
// or the connection closes. The CPU slot is given up while waiting.
func (t *tlsTransport) wait() error {
	h := t.s.h
	if t.cpu {
		h.cpuRelease()
		t.cpu = false
	}
	d := time.Until(t.deadline)
	if d <= 0 {
		return errTLSHandshakeTimeout
	}
	t.timer.Reset(d)
	select {
	case <-t.notify:
		t.timer.Stop()
	case <-t.timer.C:
		return errTLSHandshakeTimeout
	}
	if !h.cpuAcquire(t) {
		return errTLSHandshakeTimeout
	}
	t.cpu = true
	return nil
}

// feed appends bytes from the socket during the handshake (event loop).
func (t *tlsTransport) feed(b []byte, max int) bool {
	t.mu.Lock()
	if t.inOff > 0 && t.inOff == len(t.inBuf) {
		t.inBuf, t.inOff = t.inBuf[:0], 0
	}
	if len(t.inBuf)-t.inOff+len(b) > max {
		t.mu.Unlock()
		return false
	}
	if t.inOff > 0 && cap(t.inBuf)-len(t.inBuf) < len(b) {
		n := copy(t.inBuf, t.inBuf[t.inOff:])
		t.inBuf, t.inOff = t.inBuf[:n], 0
	}
	t.inBuf = append(t.inBuf, b...)
	t.mu.Unlock()
	select {
	case t.notify <- struct{}{}:
	default:
	}
	return true
}

// Write is called by crypto/tls, in record order, under its own write lock. It never
// blocks: ciphertext is appended to t.out, which only the loop flushes.
func (t *tlsTransport) Write(p []byte) (int, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return 0, net.ErrClosed
	}
	if t.out == nil {
		t.out = getTLSBuf()
	}
	*t.out = append(*t.out, p...)
	handshaking := t.blocking
	t.mu.Unlock()
	if handshaking {
		t.s.wake() // the loop flushes the flight
	}
	return len(p), nil
}

// takeOut hands the pending ciphertext to the caller (event loop).
func (t *tlsTransport) takeOut() *[]byte {
	t.mu.Lock()
	out := t.out
	t.out = nil
	t.mu.Unlock()
	return out
}

func (t *tlsTransport) close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	select {
	case t.notify <- struct{}{}:
	default:
	}
}

func (t *tlsTransport) Close() error                     { t.close(); return nil }
func (t *tlsTransport) LocalAddr() net.Addr              { return t.local }
func (t *tlsTransport) RemoteAddr() net.Addr             { return t.remote }
func (t *tlsTransport) SetDeadline(time.Time) error      { return nil }
func (t *tlsTransport) SetReadDeadline(time.Time) error  { return nil }
func (t *tlsTransport) SetWriteDeadline(time.Time) error { return nil }

// session --------------------------------------------------------------------------

type tlsAsyncWrite struct {
	buf []byte
	cb  gnetplus.AsyncCallback
}

// tlsSession is a TLS connection. It implements gnetplus.Conn for the inner handler.
type tlsSession struct {
	h     *tlsHandler
	raw   gnetplus.Conn
	state atomic.Int32
	tc    *tls.Conn
	tr    tlsTransport

	// event loop only
	ctx             any
	innerOpen       bool
	hello           []byte
	helloScan       helloScanner
	prefix          []byte
	prefixDone      bool
	clientIP        netip.Addr
	acceptedAt      int64
	hsStart         int64
	pendingOut      []byte
	plainBuf        *[]byte // decrypted bytes of the current event
	plainOff        int
	keep            []byte // decrypted bytes the inner handler left, carried to the next event
	inDispatch      bool
	closeNotifySent bool
	peerClosed      bool
	inflightHS      bool
	counted         bool

	// set by the handshake goroutine before it publishes tlsStateHandshakeDone
	hsErr error
	cs    *tls.ConnectionState

	// any goroutine
	mu          sync.Mutex
	asyncQ      []tlsAsyncWrite
	asyncSpare  []tlsAsyncWrite
	asyncBytes  int
	wakePending bool
	closeWanted bool
	closed      bool
	obuf        atomic.Int64 // socket outbound bytes after the last flush (loop writes, anyone reads)

	safeCtx atomic.Pointer[any]
	evl     tlsEventLoop
}

// wake schedules an OnTraffic for the session on its loop, once.
func (s *tlsSession) wake() {
	s.mu.Lock()
	if s.wakePending || s.closed {
		s.mu.Unlock()
		return
	}
	s.wakePending = true
	s.mu.Unlock()
	if err := s.raw.Wake(nil); err != nil {
		s.mu.Lock()
		s.wakePending = false
		closed := s.closed
		s.mu.Unlock()
		if !closed && !errors.Is(err, net.ErrClosed) {
			go s.retryWake()
		}
	}
}

// retryWake keeps trying to wake a loop whose task queue was full (the Windows
// backend refuses rather than blocks), backing off; it gives up once the connection
// closes.
func (s *tlsSession) retryWake() {
	d := time.Millisecond
	for {
		time.Sleep(d)
		s.mu.Lock()
		if s.closed || s.wakePending {
			s.mu.Unlock()
			return
		}
		s.wakePending = true
		s.mu.Unlock()
		if err := s.raw.Wake(nil); err == nil {
			return
		}
		s.mu.Lock()
		s.wakePending = false
		s.mu.Unlock()
		if d < 100*time.Millisecond {
			d *= 2
		}
	}
}

// flushOut writes pending ciphertext to the socket (event loop).
func (s *tlsSession) flushOut() {
	out := s.tr.takeOut()
	if out == nil {
		return
	}
	if len(*out) > 0 {
		_, _ = s.raw.Write(*out)
	}
	putTLSBuf(out)
	s.obuf.Store(int64(s.raw.OutboundBuffered()))
}

// refreshOutbound re-reads the socket's outbound buffer into obuf, which otherwise
// holds it as of the last flush (event loop). A WebSocket's buffered-amount sampler
// calls it so that it follows a backlog down to zero instead of reading, for as long
// as nothing is written, the figure the buffer had when the last record went out.
func (s *tlsSession) refreshOutbound() {
	s.obuf.Store(int64(s.raw.OutboundBuffered()))
}

// enterData moves a completed handshake into the data phase (event loop).
func (s *tlsSession) enterData() {
	s.tr.mu.Lock()
	s.tr.blocking = false
	s.tr.mu.Unlock()
	s.state.Store(tlsStateData)
	if len(s.prefix) > 0 {
		s.keep = append(s.keep, s.prefix...)
		s.prefix = nil
	}
	if len(s.pendingOut) > 0 {
		_, _ = s.tc.Write(s.pendingOut)
		s.pendingOut = nil
	}
}

// drainAsync encrypts and writes the queued AsyncWrites, then runs their callbacks
// (event loop).
func (s *tlsSession) drainAsync() {
	s.mu.Lock()
	q := s.asyncQ
	if len(q) == 0 {
		s.mu.Unlock()
		return
	}
	s.asyncQ = s.asyncSpare[:0]
	s.asyncSpare = nil
	s.asyncBytes = 0
	s.mu.Unlock()

	var firstErr error
	for i := range q {
		if firstErr == nil && !s.closeNotifySent {
			if _, err := s.tc.Write(q[i].buf); err != nil {
				firstErr = err
			}
		} else if firstErr == nil {
			firstErr = net.ErrClosed
		}
	}
	s.flushOut()
	for i := range q {
		if q[i].cb != nil {
			_ = q[i].cb(s, firstErr)
		}
		q[i] = tlsAsyncWrite{}
	}
	s.mu.Lock()
	if s.asyncSpare == nil && cap(q) <= 64 {
		s.asyncSpare = q[:0]
	}
	s.mu.Unlock()
}

// decrypt reads every record the transport can supply (event loop). It returns the
// plaintext buffer for this event.
func (s *tlsSession) decrypt(data []byte) error {
	s.tr.src = data
	defer func() { s.tr.src = nil }()
	var buf *[]byte
	if len(s.keep) > 0 {
		// Bytes the inner handler left last time come first; decrypt after them.
		buf = &s.keep
	} else {
		buf = getTLSBuf()
		s.plainBuf = buf
	}
	limit := s.h.settings.cfg.MaxPlaintextBuffered
	for {
		b := *buf
		if cap(b)-len(b) < tlsPlainChunk {
			if len(b) >= limit {
				return errTLSBudget
			}
			nb := make([]byte, len(b), 2*cap(b)+tlsPlainChunk)
			copy(nb, b)
			if buf != &s.keep {
				putTLSBuf(buf)
				buf = &nb
				s.plainBuf = buf
			} else {
				s.keep = nb
			}
			b = nb
		}
		n, err := s.tc.Read(b[len(b):cap(b)])
		*buf = b[:len(b)+n]
		if err != nil {
			return s.readDone(err)
		}
		if n == 0 {
			return nil
		}
	}
}

// readDone classifies the error that ended a decrypt loop. The transport's
// would-block comes back from crypto/tls as the same value (conn.go readRecordOrCCS
// returns it unwrapped) and EOF means close_notify: both end the event normally;
// anything else is fatal. No errors.As: its target escaped to the heap (one
// allocation per event) and its reflection was ~17% of the data path's CPU profile.
func (s *tlsSession) readDone(err error) error {
	if err == errTLSWouldBlock {
		return nil
	}
	if err == io.EOF {
		s.peerClosed = true
		s.h.stats.closeNotifyRecv.Add(1)
		return nil
	}
	//lint:ignore SA1019 crypto/tls decides whether a read error is fatal by Temporary()
	// (see tlsWouldBlock), so the transport has to answer the same question here.
	if ne, ok := err.(net.Error); ok && ne.Temporary() {
		return nil
	}
	return err
}

// plain returns the unread plaintext of this event.
func (s *tlsSession) plain() []byte {
	if s.plainBuf != nil {
		return (*s.plainBuf)[s.plainOff:]
	}
	return s.keep[s.plainOff:]
}

// endPlain keeps what the inner handler did not read and returns the buffers.
func (s *tlsSession) endPlain() error {
	rest := s.plain()
	if s.plainBuf != nil {
		if len(rest) > 0 {
			if len(rest) > s.h.settings.cfg.MaxPlaintextBuffered {
				putTLSBuf(s.plainBuf)
				s.plainBuf, s.plainOff = nil, 0
				return errTLSBudget
			}
			s.keep = append(s.keep[:0], rest...)
		}
		putTLSBuf(s.plainBuf)
		s.plainBuf = nil
	} else if s.plainOff > 0 {
		n := copy(s.keep, rest)
		s.keep = s.keep[:n]
	}
	s.plainOff = 0
	if len(s.keep) == 0 && cap(s.keep) > tlsBufMaxKeep {
		s.keep = nil
	}
	return nil
}

// sendCloseNotify sends close_notify once (event loop).
func (s *tlsSession) sendCloseNotify() {
	if s.closeNotifySent || s.state.Load() != tlsStateData {
		return
	}
	s.closeNotifySent = true
	if s.tc.CloseWrite() == nil {
		s.h.stats.closeNotifySent.Add(1)
	}
	s.flushOut()
}

// --- gnetplus.Conn: reads (event loop, inside the inner handler's callbacks) ---

func (s *tlsSession) Read(p []byte) (int, error) {
	b := s.plain()
	if len(b) == 0 {
		if len(p) > 0 {
			return 0, io.ErrShortBuffer
		}
		return 0, nil
	}
	n := copy(p, b)
	s.plainOff += n
	return n, nil
}

func (s *tlsSession) WriteTo(w io.Writer) (int64, error) {
	b := s.plain()
	n, err := w.Write(b)
	s.plainOff += n
	return int64(n), err
}

func (s *tlsSession) Next(n int) ([]byte, error) {
	b := s.plain()
	if n <= 0 {
		n = len(b)
	}
	if n > len(b) {
		return nil, io.ErrShortBuffer
	}
	s.plainOff += n
	return b[:n:n], nil
}

func (s *tlsSession) Peek(n int) ([]byte, error) {
	b := s.plain()
	if n <= 0 {
		n = len(b)
	}
	if n > len(b) {
		return nil, io.ErrShortBuffer
	}
	return b[:n:n], nil
}

func (s *tlsSession) Discard(n int) (int, error) {
	b := s.plain()
	if n <= 0 || n > len(b) {
		n = len(b)
	}
	s.plainOff += n
	return n, nil
}

func (s *tlsSession) InboundBuffered() int { return len(s.plain()) }

// --- gnetplus.Conn: writes ---

// Write encrypts p (event loop only, like gnet's own Write). Inside the inner
// handler's OnTraffic the ciphertext is flushed once when it returns; elsewhere at once.
func (s *tlsSession) Write(p []byte) (int, error) {
	switch s.state.Load() {
	case tlsStateData:
		if s.closeNotifySent {
			return 0, net.ErrClosed
		}
		n, err := s.tc.Write(p)
		if err != nil {
			return n, err
		}
		if !s.inDispatch {
			s.flushOut()
		}
		return n, nil
	case tlsStateClosed, tlsStateHandshakeFailed:
		return 0, net.ErrClosed
	}
	// Before the handshake completes (an inner OnOpen greeting): held as plaintext and
	// encrypted as the data phase begins.
	if len(s.pendingOut)+len(p) > s.h.settings.cfg.MaxPendingWrites {
		return 0, ErrTLSWriteBudget
	}
	s.pendingOut = append(s.pendingOut, p...)
	return len(p), nil
}

func (s *tlsSession) Writev(bs [][]byte) (int, error) {
	total := 0
	for _, b := range bs {
		total += len(b)
	}
	if total <= tlsMaxPlaintextLen {
		// One record instead of one per slice: a WebSocket header and its payload
		// should not cost two AEAD calls and two record headers.
		buf := getTLSBuf()
		for _, b := range bs {
			*buf = append(*buf, b...)
		}
		n, err := s.Write(*buf)
		putTLSBuf(buf)
		return n, err
	}
	n := 0
	for _, b := range bs {
		m, err := s.Write(b)
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (s *tlsSession) ReadFrom(r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if len(b) > 0 {
		n, werr := s.Write(b)
		if err == nil {
			err = werr
		}
		return int64(n), err
	}
	return 0, err
}

func (s *tlsSession) SendTo([]byte, net.Addr) (int, error) { return 0, errTLSUnsupported }

func (s *tlsSession) Flush() error {
	s.flushOut()
	return s.raw.Flush()
}

func (s *tlsSession) OutboundBuffered() int {
	s.mu.Lock()
	q := s.asyncBytes
	s.mu.Unlock()
	pending := 0
	s.tr.mu.Lock()
	if s.tr.out != nil {
		pending = len(*s.tr.out)
	}
	s.tr.mu.Unlock()
	return int(s.obuf.Load()) + q + pending
}

// AsyncWrite queues buf to be encrypted and written by the loop; it is safe from any
// goroutine. As with gnet, buf must not change until callback runs, and callback runs
// on the loop.
func (s *tlsSession) AsyncWrite(buf []byte, callback gnetplus.AsyncCallback) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	if s.asyncBytes+len(buf)+int(s.obuf.Load()) > s.h.settings.cfg.MaxPendingWrites {
		s.mu.Unlock()
		s.h.stats.budgetExceeded.Add(1)
		return ErrTLSWriteBudget
	}
	s.asyncQ = append(s.asyncQ, tlsAsyncWrite{buf: buf, cb: callback})
	s.asyncBytes += len(buf)
	s.mu.Unlock()
	s.wake()
	return nil
}

func (s *tlsSession) AsyncWritev(bs [][]byte, callback gnetplus.AsyncCallback) error {
	total := 0
	for _, b := range bs {
		total += len(b)
	}
	buf := make([]byte, 0, total)
	for _, b := range bs {
		buf = append(buf, b...)
	}
	return s.AsyncWrite(buf, callback)
}

// --- gnetplus.Conn: socket, context, lifecycle ---

func (s *tlsSession) Fd() int                                  { return s.raw.Fd() }
func (s *tlsSession) Dup() (int, error)                        { return s.raw.Dup() }
func (s *tlsSession) SetReadBuffer(n int) error                { return s.raw.SetReadBuffer(n) }
func (s *tlsSession) SetWriteBuffer(n int) error               { return s.raw.SetWriteBuffer(n) }
func (s *tlsSession) SetLinger(sec int) error                  { return s.raw.SetLinger(sec) }
func (s *tlsSession) SetKeepAlivePeriod(d time.Duration) error { return s.raw.SetKeepAlivePeriod(d) }
func (s *tlsSession) SetKeepAlive(on bool, idle, intvl time.Duration, cnt int) error {
	return s.raw.SetKeepAlive(on, idle, intvl, cnt)
}
func (s *tlsSession) SetNoDelay(on bool) error { return s.raw.SetNoDelay(on) }

func (s *tlsSession) Context() any       { return s.ctx }
func (s *tlsSession) SetContext(ctx any) { s.ctx = ctx }
func (s *tlsSession) SafeContext() any {
	if p := s.safeCtx.Load(); p != nil {
		return *p
	}
	return nil
}
func (s *tlsSession) SetSafeContext(ctx any) { s.safeCtx.Store(&ctx) }

func (s *tlsSession) LocalAddr() net.Addr  { return s.tr.local }
func (s *tlsSession) RemoteAddr() net.Addr { return s.tr.remote }

func (s *tlsSession) EventLoop() gnetplus.EventLoop {
	s.evl.EventLoop = s.raw.EventLoop()
	s.evl.s = s
	return &s.evl
}

// Wake runs the inner handler's OnTraffic for this connection on its loop.
func (s *tlsSession) Wake(callback gnetplus.AsyncCallback) error {
	if callback == nil {
		return s.raw.Wake(nil)
	}
	return s.raw.Wake(func(_ gnetplus.Conn, err error) error { return callback(s, err) })
}

// Close sends close_notify and closes the connection; safe from any goroutine.
func (s *tlsSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closeWanted = true
	s.mu.Unlock()
	s.wake()
	return nil
}

func (s *tlsSession) CloseWithCallback(callback gnetplus.AsyncCallback) error {
	_ = s.Close()
	if callback == nil {
		return nil
	}
	return s.raw.CloseWithCallback(func(_ gnetplus.Conn, err error) error { return callback(s, err) })
}

func (s *tlsSession) SetDeadline(time.Time) error      { return errTLSUnsupported }
func (s *tlsSession) SetReadDeadline(time.Time) error  { return errTLSUnsupported }
func (s *tlsSession) SetWriteDeadline(time.Time) error { return errTLSUnsupported }

// tlsState is what Context.TLS reads.
func (s *tlsSession) tlsState() *tls.ConnectionState { return s.cs }

var errTLSUnsupported = errors.New("breeze: operation not supported on a TLS connection")

var _ gnetplus.Conn = (*tlsSession)(nil)

// tlsEventLoop maps the plaintext connection back to the raw one for EventLoop.Close,
// which gnet implements with a type assertion on its own connection type.
type tlsEventLoop struct {
	gnetplus.EventLoop
	s *tlsSession
}

func (e *tlsEventLoop) Close(c gnetplus.Conn) error {
	if c == gnetplus.Conn(e.s) {
		return e.s.Close()
	}
	return e.EventLoop.Close(c)
}
