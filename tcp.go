package breeze

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/gnetplus/v2"
)

// TCPProtocol handles framed connections. OnOpen and OnFrame run inline by
// default and must not block. With inline execution off, OnFrame runs on a
// worker; one frame per connection is in flight, preserving frame order.
type TCPProtocol interface {
	OnOpen(*TCPConn) error
	OnFrame(*TCPConn, []byte) error
	OnClose(*TCPConn, error)
}

type TCPProtocolFuncs struct {
	Open  func(*TCPConn) error
	Frame func(*TCPConn, []byte) error
	Close func(*TCPConn, error)
}

func (p TCPProtocolFuncs) OnOpen(c *TCPConn) error {
	if p.Open != nil {
		return p.Open(c)
	}
	return nil
}
func (p TCPProtocolFuncs) OnFrame(c *TCPConn, f []byte) error {
	if p.Frame != nil {
		return p.Frame(c, f)
	}
	return nil
}
func (p TCPProtocolFuncs) OnClose(c *TCPConn, err error) {
	if p.Close != nil {
		p.Close(c, err)
	}
}

// TCPConfig configures a TCPServer. Zero limits select 4 MiB frames, 8 MiB pending
// bytes, two-minute idle and thirty-second handshake timeouts. Negative values
// disable the corresponding limit.
type TCPConfig struct {
	Addresses                                   []string
	EventLoops                                  int
	ReusePort                                   bool
	SocketRecvBuffer, SocketSendBuffer          int
	MaxFrameSize, MaxPendingBytes               int
	IdleTimeout, HandshakeTimeout, TickInterval time.Duration
	Protection                                  ConnectionProtectionConfig
	// TLS, when set, makes every listener speak TLS; frames are read and written in
	// plaintext as before. NextProtos defaults to none for TCP. See TLSConfig.
	TLS *TLSConfig
}

type TCPStats struct {
	Connections, Accepted, Closed, Frames           uint64
	RXBytes, TXBytes, Drops, Malformed, Oversize    uint64
	SendErrors, Panics, IdleClosed, HandshakeClosed uint64
}

type tcpCounters struct {
	accepted, closed, frames, rxBytes, txBytes     atomic.Uint64
	drops, malformed, oversize, sendErrors, panics atomic.Uint64
	idleClosed, handshakeClosed                    atomic.Uint64
}

type tcpConnState struct {
	conn          *TCPConn
	pending       []byte
	busy          atomic.Bool
	acceptedNanos atomic.Int64
	lastReadNanos atomic.Int64
	handshake     atomic.Bool
	proxyDone     bool
	guardAdmitted bool
	proxyBuf      []byte
	guardIP       netip.Addr
	outbound      atomic.Int64
	asyncPending  atomic.Int64
	closed        bool // event-loop-owned; used only by SendOnLoop
}

// TCPConn is stable for a connection's lifetime. PeerAddr is the socket peer;
// ClientAddr also accounts for an accepted PROXY header.
type TCPConn struct {
	raw          gnetplus.Conn
	server       *TCPServer
	state        *tcpConnState
	peer, client netip.AddrPort
	user         atomic.Pointer[any]
}

func (c *TCPConn) PeerAddr() netip.AddrPort   { return c.peer }
func (c *TCPConn) ClientAddr() netip.AddrPort { return c.client }
func (c *TCPConn) SetUserData(v any)          { c.user.Store(&v) }
func (c *TCPConn) UserData() any {
	if p := c.user.Load(); p != nil {
		return *p
	}
	return nil
}
func (c *TCPConn) Close() error { return c.raw.Close() }

// Send copies payload before queueing it, so the caller may reuse its buffer.
func (c *TCPConn) Send(payload []byte) error { return c.send(payload, true) }

// SendOwned transfers ownership of payload to the connection. The caller must
// not mutate or reuse it after this call. It avoids the copy Send makes for
// callers that have already built a response solely for this write.
func (c *TCPConn) SendOwned(payload []byte) error { return c.send(payload, false) }

// SendOnLoop writes without queueing when called synchronously from OnOpen
// or an inline OnFrame callback. Do not call it from worker handlers or other
// goroutines; use Send there. The payload can be reused after this returns.
func (c *TCPConn) SendOnLoop(payload []byte) error {
	if c == nil || c.raw == nil || c.state.closed || c.server.stopping.Load() {
		return net.ErrClosed
	}
	if runtime.GOOS == "windows" || c.state.asyncPending.Load() != 0 {
		return c.Send(payload)
	}
	if limit := c.server.cfg.MaxPendingBytes; limit > 0 && int64(c.raw.OutboundBuffered())+int64(len(payload)) > int64(limit) {
		c.server.stats.drops.Add(1)
		return ErrTCPPendingBytes
	}
	n, err := c.raw.Write(payload)
	if err != nil {
		c.server.stats.sendErrors.Add(1)
		return err
	}
	c.server.stats.txBytes.Add(uint64(n))
	return nil
}

func (c *TCPConn) send(payload []byte, copyPayload bool) error {
	if c == nil || c.raw == nil || c.server.stopping.Load() {
		return net.ErrClosed
	}
	limited := c.server.cfg.MaxPendingBytes > 0
	if limited {
		limit := int64(c.server.cfg.MaxPendingBytes)
		for {
			old := c.state.outbound.Load()
			if old+int64(len(payload)) > limit {
				c.server.stats.drops.Add(1)
				return ErrTCPPendingBytes
			}
			if c.state.outbound.CompareAndSwap(old, old+int64(len(payload))) {
				break
			}
		}
	}
	owned := payload
	if copyPayload {
		owned = append([]byte(nil), payload...)
	}
	n := int64(len(owned))
	c.state.asyncPending.Add(1)
	err := c.raw.AsyncWrite(owned, func(_ gnetplus.Conn, err error) error {
		defer c.state.asyncPending.Add(-1)
		if limited {
			c.state.outbound.Add(-n)
		}
		if err != nil {
			c.server.stats.sendErrors.Add(1)
			return nil
		}
		c.server.stats.txBytes.Add(uint64(n))
		return nil
	})
	if err != nil {
		c.state.asyncPending.Add(-1)
		if limited {
			c.state.outbound.Add(-n)
		}
		c.server.stats.sendErrors.Add(1)
	}
	return err
}

// TCPServer owns its listeners and is not reusable after Stop.
type TCPServer struct {
	*gnetplus.BuiltinEventEngine
	cfg                        TCPConfig
	framer                     Framer
	protocol                   TCPProtocol
	addrs                      []string
	inline                     bool
	pool                       *WorkerPool
	stats                      tcpCounters
	protection                 *connectionProtection
	connections                atomic.Int64
	engine                     atomic.Pointer[gnetplus.Engine]
	conns                      sync.Map
	chansOnce                  sync.Once
	booted, runExited, stopped chan struct{}
	runCalled, stopping        atomic.Bool
	stopOnce                   sync.Once
	stopErr                    error
	inflight                   atomic.Int64
	tlsSettings                *tlsSettings
	tlsHandler                 atomic.Pointer[tlsHandler]
}

func NewTCPServer(cfg TCPConfig, framer Framer, protocol TCPProtocol) (*TCPServer, error) {
	if framer == nil || protocol == nil {
		return nil, errors.New("breeze: TCP needs a framer and protocol")
	}
	if len(cfg.Addresses) == 0 {
		return nil, errors.New("breeze: TCP requires at least one address")
	}
	if cfg.EventLoops < 0 || cfg.EventLoops > 256 {
		return nil, errors.New("breeze: invalid TCP event-loop count")
	}
	if cfg.MaxFrameSize == 0 {
		cfg.MaxFrameSize = 4 << 20
	}
	if cfg.MaxPendingBytes == 0 {
		cfg.MaxPendingBytes = 8 << 20
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = DefaultReadHeaderTimeout
	}
	if cfg.TickInterval == 0 {
		cfg.TickInterval = time.Second
	}
	if cfg.MaxFrameSize < 0 {
		cfg.MaxFrameSize = 0
	}
	if cfg.MaxPendingBytes < 0 {
		cfg.MaxPendingBytes = 0
	}
	if cfg.IdleTimeout < 0 {
		cfg.IdleTimeout = 0
	}
	if cfg.HandshakeTimeout < 0 {
		cfg.HandshakeTimeout = 0
	}
	if cfg.TickInterval < 10*time.Millisecond {
		return nil, errors.New("breeze: TCP tick interval must be at least 10ms")
	}
	s := &TCPServer{BuiltinEventEngine: &gnetplus.BuiltinEventEngine{}, cfg: cfg,
		framer: framer, protocol: protocol, inline: true, addrs: append([]string(nil), cfg.Addresses...)}
	protection, err := newConnectionProtection(cfg.Protection)
	if err != nil {
		return nil, err
	}
	s.protection = protection
	if cfg.TLS != nil {
		st, err := newTLSSettings(*cfg.TLS, false)
		if err != nil {
			return nil, err
		}
		s.tlsSettings = st
	}
	for i, address := range s.addrs {
		if !strings.HasPrefix(address, "tcp") {
			address = "tcp://" + address
		}
		hostPort := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(address, "tcp://"), "tcp4://"), "tcp6://")
		if _, err := net.ResolveTCPAddr("tcp", hostPort); err != nil {
			return nil, fmt.Errorf("breeze: invalid TCP address %q: %w", cfg.Addresses[i], err)
		}
		s.addrs[i] = address
	}
	diag.Register("tcp", s.probe)
	if s.tlsSettings != nil {
		registerTLSProbe("tcp_tls", func() *tlsHandler { return s.tlsHandler.Load() }, s.tlsSettings)
	}
	return s, nil
}

// SetInlineExecution selects event-loop versus worker execution before Run.
func (s *TCPServer) SetInlineExecution(enabled bool) { s.inline = enabled }

// SetPool supplies the non-blocking worker pool used when inline mode is off.
func (s *TCPServer) SetPool(pool *WorkerPool) { s.pool = pool }

func (s *TCPServer) initChannels() {
	s.chansOnce.Do(func() {
		s.booted, s.runExited, s.stopped = make(chan struct{}), make(chan struct{}), make(chan struct{})
	})
}

func (s *TCPServer) Run() error {
	s.initChannels()
	if s.stopping.Load() {
		return ErrServerStopped
	}
	s.runCalled.Store(true)
	defer close(s.runExited)
	opts := gnetplus.Options{NumEventLoop: s.cfg.EventLoops, ReusePort: s.cfg.ReusePort,
		ReuseAddr: reuseAddr, ReadBufferCap: 64 << 10, WriteBufferCap: 64 << 10,
		SocketRecvBuffer: s.cfg.SocketRecvBuffer, SocketSendBuffer: s.cfg.SocketSendBuffer,
		TCPNoDelay: gnetplus.TCPNoDelay, Ticker: true}
	var handler gnetplus.EventHandler = s
	if s.tlsSettings != nil {
		var prefix tlsPrefixFunc
		if s.protection.cfg.ProxyProtocol.Enabled {
			prefix = proxyPrefix
		}
		h := newTLSHandler(s, s.tlsSettings, prefix)
		s.tlsHandler.Store(h)
		handler = h
	}
	return gnetplus.Rotate(handler, s.addrs, gnetplus.WithOptions(opts))
}

// TLSStats reports the TLS counters of a TLS TCP server; ok is false without TLS.
func (s *TCPServer) TLSStats() (TLSStats, bool) {
	if h := s.tlsHandler.Load(); h != nil {
		return h.snapshot(), true
	}
	return TLSStats{}, false
}

// ReloadTLSCertificates re-reads the TLS certificate and client CA files now.
func (s *TCPServer) ReloadTLSCertificates() error {
	if s.tlsSettings == nil {
		return errors.New("breeze: TLS is not configured")
	}
	return s.tlsSettings.reload(true)
}

func (s *TCPServer) OnBoot(engine gnetplus.Engine) gnetplus.Action {
	s.initChannels()
	captured := engine
	s.engine.Store(&captured)
	close(s.booted)
	return gnetplus.None
}

func addrPortOf(addr net.Addr) (result netip.AddrPort) {
	defer func() {
		if recover() != nil {
			result = netip.AddrPort{}
		}
	}()
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp != nil {
		return tcp.AddrPort()
	}
	if addr != nil {
		if p, err := netip.ParseAddrPort(addr.String()); err == nil {
			return p
		}
	}
	return netip.AddrPort{}
}

func remoteAddrPort(conn gnetplus.Conn) (result netip.AddrPort) {
	defer func() {
		if recover() != nil {
			result = netip.AddrPort{}
		}
	}()
	if conn == nil {
		return result
	}
	return addrPortOf(conn.RemoteAddr())
}

func (s *TCPServer) OnOpen(raw gnetplus.Conn) ([]byte, gnetplus.Action) {
	if s.stopping.Load() {
		return nil, gnetplus.Close
	}
	now := time.Now()
	state := &tcpConnState{}
	state.acceptedNanos.Store(now.UnixNano())
	state.lastReadNanos.Store(now.UnixNano())
	state.handshake.Store(s.handshakeTimeout() > 0)
	peer := remoteAddrPort(raw)
	if !s.protection.proxyPeerAllowed(peer) || !s.protection.admit(peer.Addr()) {
		return nil, gnetplus.Close
	}
	state.guardAdmitted, state.guardIP = true, peer.Addr().Unmap()
	conn := &TCPConn{raw: raw, server: s, state: state, peer: peer, client: peer}
	state.conn = conn
	raw.SetContext(state)
	s.conns.Store(raw.Fd(), state)
	s.connections.Add(1)
	s.stats.accepted.Add(1)
	if err := s.callOpen(conn); err != nil {
		return nil, gnetplus.Close
	}
	return nil, gnetplus.None
}

func (s *TCPServer) OnClose(raw gnetplus.Conn, cause error) gnetplus.Action {
	state, _ := raw.Context().(*tcpConnState)
	if state == nil {
		return gnetplus.None
	}
	state.closed = true
	s.conns.Delete(raw.Fd())
	if state.guardAdmitted {
		s.protection.release(state.guardIP)
		state.guardAdmitted = false
	}
	s.connections.Add(-1)
	s.stats.closed.Add(1)
	s.callClose(state.conn, cause)
	return gnetplus.None
}

func (s *TCPServer) handshakeTimeout() time.Duration {
	timeout := s.cfg.HandshakeTimeout
	if other := s.cfg.Protection.HandshakeTimeout; other > 0 && (timeout == 0 || other < timeout) {
		return other
	}
	return timeout
}

func (s *TCPServer) OnTraffic(raw gnetplus.Conn) gnetplus.Action {
	state, _ := raw.Context().(*tcpConnState)
	if state == nil {
		return gnetplus.Close
	}
	data, _ := raw.Next(-1)
	ownedInput := false
	if len(data) > 0 {
		state.lastReadNanos.Store(time.Now().UnixNano())
		s.stats.rxBytes.Add(uint64(len(data)))
	}
	if s.protection.cfg.ProxyProtocol.Enabled && !state.proxyDone {
		combined := append(state.proxyBuf, data...)
		header, consumed, err := parseProxyProtocol(combined)
		if err != nil {
			s.protection.rejectedProxy.Add(1)
			s.stats.malformed.Add(1)
			return gnetplus.Close
		}
		if consumed == 0 {
			state.proxyBuf = append(state.proxyBuf[:0], combined...)
			return gnetplus.None
		}
		state.proxyDone = true
		if !header.local && header.source.IsValid() {
			state.conn.client = header.source
		}
		if state.guardAdmitted && !s.protection.rekey(state.guardIP, state.conn.client.Addr()) {
			return gnetplus.Close
		}
		state.guardIP = state.conn.client.Addr().Unmap()
		data = combined[consumed:]
		state.proxyBuf = nil
		ownedInput = true
	}
	if limit := s.cfg.MaxPendingBytes; limit > 0 && len(state.proxyBuf)+len(state.pending)+len(data)+int(state.outbound.Load()) > limit {
		s.stats.drops.Add(1)
		return gnetplus.Close
	}
	if state.busy.Load() {
		state.pending = append(state.pending, data...)
		return gnetplus.None
	}
	buf := data
	if len(state.pending) > 0 {
		buf = append(state.pending, data...)
		ownedInput = true
	}
	for len(buf) > 0 {
		frame, consumed, err := s.framer.NextFrame(buf, s.cfg.MaxFrameSize)
		if err != nil {
			if errors.Is(err, ErrTCPFrameTooLarge) {
				s.stats.oversize.Add(1)
			} else {
				s.stats.malformed.Add(1)
			}
			return gnetplus.Close
		}
		if consumed == 0 {
			break
		}
		if consumed < 0 || consumed > len(buf) {
			s.stats.malformed.Add(1)
			return gnetplus.Close
		}
		state.handshake.Store(false)
		s.stats.frames.Add(1)
		if !s.inline {
			ownedFrame := append([]byte(nil), frame...)
			state.pending = append(state.pending[:0], buf[consumed:]...)
			state.busy.Store(true)
			s.inflight.Add(1)
			s.dispatch(state.conn, ownedFrame)
			return gnetplus.None
		}
		if err := s.callFrame(state.conn, frame); err != nil {
			return gnetplus.Close
		}
		buf = buf[consumed:]
	}
	if len(buf) == 0 {
		state.pending = nil
	} else if !ownedInput {
		// data is a view into Gnet's inbound buffer and must be copied before
		// OnTraffic returns.
		keep := make([]byte, len(buf))
		copy(keep, buf)
		state.pending = keep
	} else if cap(buf)-len(buf) > compactThreshold {
		keep := make([]byte, len(buf))
		copy(keep, buf)
		state.pending = keep
	} else {
		state.pending = buf
	}
	return gnetplus.None
}

func (s *TCPServer) dispatch(conn *TCPConn, frame []byte) {
	task := func() {
		err := s.callFrame(conn, frame)
		conn.state.busy.Store(false)
		s.inflight.Add(-1)
		if err != nil {
			_ = conn.raw.Close()
			return
		}
		_ = conn.raw.Wake(nil)
	}
	if s.pool != nil {
		if err := s.pool.SubmitErr(task); err == nil {
			return
		}
	} else {
		go task()
		return
	}
	// A rejected pool task still owns the dispatch bookkeeping.
	conn.state.busy.Store(false)
	s.inflight.Add(-1)
	s.stats.drops.Add(1)
	_ = conn.raw.Close()
}

func (s *TCPServer) callOpen(conn *TCPConn) (err error) {
	defer func() {
		if r := recover(); r != nil {
			s.stats.panics.Add(1)
			debug.PrintStack()
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return s.protocol.OnOpen(conn)
}
func (s *TCPServer) callFrame(conn *TCPConn, frame []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			s.stats.panics.Add(1)
			debug.PrintStack()
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return s.protocol.OnFrame(conn, frame)
}
func (s *TCPServer) callClose(conn *TCPConn, cause error) {
	defer func() {
		if recover() != nil {
			s.stats.panics.Add(1)
		}
	}()
	s.protocol.OnClose(conn, cause)
}

func (s *TCPServer) OnTick() (time.Duration, gnetplus.Action) {
	now := time.Now()
	s.conns.Range(func(_, value any) bool {
		state := value.(*tcpConnState)
		if state.busy.Load() {
			return true
		}
		if state.handshake.Load() && s.handshakeTimeout() > 0 && now.UnixNano()-state.acceptedNanos.Load() > int64(s.handshakeTimeout()) {
			s.stats.handshakeClosed.Add(1)
			_ = state.conn.raw.Close()
			return true
		}
		if s.cfg.IdleTimeout > 0 && now.UnixNano()-state.lastReadNanos.Load() > int64(s.cfg.IdleTimeout) {
			s.stats.idleClosed.Add(1)
			_ = state.conn.raw.Close()
		}
		return true
	})
	return s.cfg.TickInterval, gnetplus.None
}

// Stop refuses new connections and sends, waits for dispatched frames and
// queued writes while ctx allows, then closes the engine and remaining conns.
func (s *TCPServer) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.initChannels()
	first := false
	s.stopOnce.Do(func() { first = true })
	if !first {
		select {
		case <-s.stopped:
			return s.stopErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.stopping.Store(true)
	s.stopErr = s.stop(ctx)
	close(s.stopped)
	return s.stopErr
}

func (s *TCPServer) stop(ctx context.Context) error {
	if !s.runCalled.Load() {
		return ErrNotRunning
	}
	var engine *gnetplus.Engine
	select {
	case <-s.booted:
		engine = s.engine.Load()
	case <-s.runExited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	graceful := s.waitForWork(ctx)
	if engine == nil {
		return ErrNotRunning
	}
	go func() { _ = engine.Stop(context.Background()) }()
	select {
	case <-s.runExited:
		if !graceful {
			return ctx.Err()
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *TCPServer) waitForWork(ctx context.Context) bool {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		outbound := int64(0)
		s.conns.Range(func(_, value any) bool { outbound += value.(*tcpConnState).outbound.Load(); return true })
		if s.inflight.Load() == 0 && outbound == 0 {
			return true
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return false
		}
	}
}

func (s *TCPServer) Stats() TCPStats {
	return TCPStats{Connections: uint64(s.connections.Load()), Accepted: s.stats.accepted.Load(),
		Closed: s.stats.closed.Load(), Frames: s.stats.frames.Load(), RXBytes: s.stats.rxBytes.Load(),
		TXBytes: s.stats.txBytes.Load(), Drops: s.stats.drops.Load(), Malformed: s.stats.malformed.Load(),
		Oversize: s.stats.oversize.Load(), SendErrors: s.stats.sendErrors.Load(), Panics: s.stats.panics.Load(),
		IdleClosed: s.stats.idleClosed.Load(), HandshakeClosed: s.stats.handshakeClosed.Load()}
}

func (s *TCPServer) probe() diag.Report {
	stats := s.Stats()
	return diag.OK(fmt.Sprintf("TCP %d connection(s), %d frame(s), %d malformed",
		stats.Connections, stats.Frames, stats.Malformed), map[string]any{
		"addresses": append([]string(nil), s.addrs...), "event_loops": s.cfg.EventLoops,
		"connections": stats.Connections, "accepted": stats.Accepted, "closed": stats.Closed,
		"frames": stats.Frames, "rx_bytes": stats.RXBytes, "tx_bytes": stats.TXBytes,
		"drops": stats.Drops, "malformed": stats.Malformed, "oversize": stats.Oversize,
		"send_errors": stats.SendErrors, "panics": stats.Panics,
		"idle_closed": stats.IdleClosed, "handshake_closed": stats.HandshakeClosed,
		"inline_execution": s.inline, "max_frame_size": s.cfg.MaxFrameSize,
		"max_pending_bytes": s.cfg.MaxPendingBytes,
		"rejected_global":   s.protection.rejectedGlobal.Load(), "rejected_ip": s.protection.rejectedIP.Load(),
		"rejected_rate": s.protection.rejectedRate.Load(), "rejected_proxy": s.protection.rejectedProxy.Load(),
	})
}
