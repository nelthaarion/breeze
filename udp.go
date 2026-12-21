package breeze

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/gnetplus/v2"
)

// DatagramHandler handles one UDP datagram. payload aliases the event loop's
// receive buffer and is valid only until OnDatagram returns. Copy it before
// retaining it. reply is safe to retain and use from any goroutine.
// OnDatagram runs on an event loop and must not block.
type DatagramHandler interface {
	OnDatagram(src netip.AddrPort, payload []byte, reply UDPSender)
}

type DatagramHandlerFunc func(netip.AddrPort, []byte, UDPSender)

func (f DatagramHandlerFunc) OnDatagram(src netip.AddrPort, p []byte, reply UDPSender) {
	f(src, p, reply)
}

// The optional UDP lifecycle hooks. A DatagramHandler may implement any of them,
// and every hook must be non-blocking.

// UDPBootHandler is implemented by a handler that wants OnBoot, called once when
// the server has bound its addresses and can send.
type UDPBootHandler interface{ OnBoot() }

// UDPTickHandler is implemented by a handler that wants OnTick, called with the
// current time once every UDPConfig.TickInterval.
type UDPTickHandler interface{ OnTick(time.Time) }

// UDPShutdownHandler is implemented by a handler that wants OnShutdown, called once
// when the server's engine is shutting down.
type UDPShutdownHandler interface{ OnShutdown() }

// SourceLimiter admits datagrams before the application callback. Allow must
// be concurrency-safe and non-blocking; event loops share one limiter.
type SourceLimiter interface{ Allow(netip.AddrPort) bool }
type SourceLimiterFunc func(netip.AddrPort) bool

func (f SourceLimiterFunc) Allow(src netip.AddrPort) bool { return f(src) }

type Datagram struct {
	Dst     netip.AddrPort
	Payload []byte
}

// UDPSender sends on the listener that received a datagram. It is safe for
// concurrent use and remains valid after OnDatagram returns, until server Stop.
// The caller retains ownership of each payload.
type UDPSender interface {
	SendTo(dst netip.AddrPort, payload []byte) error
	SendBatch(datagrams []Datagram) error
}

// UDPConfig configures an independent UDP listener set. Addresses are host:port
// values (optionally prefixed by udp://, udp4:// or udp6://). GnetPlus currently
// enables SO_REUSEPORT for every UDP engine, even a single-loop one; ReusePort
// is passed through but cannot disable that dependency behavior.
type UDPConfig struct {
	Addresses        []string
	EventLoops       int
	ReusePort        bool
	SocketRecvBuffer int
	SocketSendBuffer int
	MaxDatagramSize  int
	TickInterval     time.Duration
	PoisonBuffers    bool
	SourceLimiter    SourceLimiter
}

type UDPStats struct {
	RXDatagrams, RXBytes, TXDatagrams, TXBytes uint64
	Drops, Oversize, SendErrors, Panics        uint64
}

type udpCounters struct {
	rx                                  atomic.Uint64
	rxBytes                             atomic.Uint64
	_                                   [cacheLine - 16]byte
	tx                                  atomic.Uint64
	txBytes                             atomic.Uint64
	_                                   [cacheLine - 16]byte
	drops, oversize, sendErrors, panics atomic.Uint64
}

func (c *udpCounters) snapshot() UDPStats {
	return UDPStats{c.rx.Load(), c.rxBytes.Load(), c.tx.Load(), c.txBytes.Load(),
		c.drops.Load(), c.oversize.Load(), c.sendErrors.Load(), c.panics.Load()}
}

// udpSenderTable is built once during OnBoot and never mutated afterwards.
type udpSenderTable struct {
	byLocal map[string]*udpSocketSender
	single  *udpSocketSender
}

// UDPServer owns one engine and all its listeners. It is not reusable after Stop.
type UDPServer struct {
	*gnetplus.BuiltinEventEngine
	cfg     UDPConfig
	handler DatagramHandler
	addrs   []string
	stats   udpCounters

	engine atomic.Pointer[gnetplus.Engine]
	// senders is immutable after OnBoot publishes it, so datagram handlers read
	// it with one atomic load instead of an RWMutex on every packet.
	senders atomic.Pointer[udpSenderTable]

	chansOnce                  sync.Once
	booted, runExited, stopped chan struct{}
	runCalled, stopping        atomic.Bool
	stopOnce                   sync.Once
	stopErr                    error
	bootErr                    error
}

func NewUDPServer(cfg UDPConfig, handler DatagramHandler) (*UDPServer, error) {
	if handler == nil {
		return nil, errors.New("breeze: nil UDP handler")
	}
	if len(cfg.Addresses) == 0 {
		return nil, errors.New("breeze: UDP requires at least one address")
	}
	if cfg.EventLoops < 0 || cfg.EventLoops > 256 {
		return nil, errors.New("breeze: UDP event loops must be between 0 and 256")
	}
	if cfg.MaxDatagramSize == 0 {
		cfg.MaxDatagramSize = 65507
	}
	if cfg.MaxDatagramSize < 1 || cfg.MaxDatagramSize > 65507 {
		return nil, errors.New("breeze: UDP max datagram size must be between 1 and 65507")
	}
	if cfg.SocketRecvBuffer < 0 || cfg.SocketSendBuffer < 0 || cfg.TickInterval < 0 {
		return nil, errors.New("breeze: negative UDP socket buffer or tick interval")
	}
	if cfg.TickInterval == 0 {
		cfg.TickInterval = time.Second
	}
	s := &UDPServer{BuiltinEventEngine: &gnetplus.BuiltinEventEngine{}, cfg: cfg, handler: handler}
	for _, address := range cfg.Addresses {
		addr, err := normalizeUDPAddress(address)
		if err != nil {
			return nil, err
		}
		s.addrs = append(s.addrs, addr)
	}
	diag.Register("udp", s.probe)
	return s, nil
}

func normalizeUDPAddress(address string) (string, error) {
	network := "udp"
	for _, candidate := range []string{"udp4", "udp6", "udp"} {
		if strings.HasPrefix(address, candidate+"://") {
			network, address = candidate, strings.TrimPrefix(address, candidate+"://")
			break
		}
	}
	a, err := net.ResolveUDPAddr(network, address)
	if err != nil {
		return "", fmt.Errorf("breeze: invalid UDP address %q: %w", address, err)
	}
	if network == "udp" && a.IP != nil {
		if a.IP.To4() != nil {
			network = "udp4"
		} else {
			network = "udp6"
		}
	}
	return network + "://" + address, nil
}

func (s *UDPServer) initChannels() {
	s.chansOnce.Do(func() {
		s.booted, s.runExited, s.stopped = make(chan struct{}), make(chan struct{}), make(chan struct{})
	})
}

// Run binds every configured address and serves until Stop or an engine error.
func (s *UDPServer) Run() error {
	s.initChannels()
	if s.stopping.Load() {
		return ErrServerStopped
	}
	s.runCalled.Store(true)
	defer close(s.runExited)
	opts := gnetplus.Options{NumEventLoop: s.cfg.EventLoops, ReusePort: s.cfg.ReusePort,
		ReuseAddr: reuseAddr, ReadBufferCap: s.cfg.MaxDatagramSize + 1,
		SocketRecvBuffer: s.cfg.SocketRecvBuffer, SocketSendBuffer: s.cfg.SocketSendBuffer,
		Ticker: true, NoPollYield: true}
	err := gnetplus.Rotate(s, s.addrs, gnetplus.WithOptions(opts))
	s.closeSenders()
	if s.bootErr != nil {
		return s.bootErr
	}
	return err
}

func (s *UDPServer) OnBoot(engine gnetplus.Engine) gnetplus.Action {
	s.initChannels()
	captured := engine
	s.engine.Store(&captured)
	senders := make(map[string]*udpSocketSender, len(s.addrs))
	var single *udpSocketSender
	for _, address := range s.addrs {
		_, hostPort, ok := strings.Cut(address, "://")
		if !ok {
			continue
		}
		// listener.open normalizes udp4 and udp6 to "udp" before registration.
		fd, err := engine.DupListener("udp", hostPort)
		if err == nil {
			var sender *udpSocketSender
			sender, err = duplicateUDPSender(fd, &s.stats)
			if err == nil {
				senders[sender.LocalAddr().String()] = sender
				single = sender
				continue
			}
		}
		for _, sender := range senders {
			_ = sender.close()
		}
		s.bootErr = err
		close(s.booted)
		return gnetplus.Shutdown
	}
	s.senders.Store(&udpSenderTable{byLocal: senders, single: single})
	close(s.booted)
	if h, ok := s.handler.(UDPBootHandler); ok {
		s.callHook(h.OnBoot)
	}
	return gnetplus.None
}

func (s *UDPServer) OnShutdown(gnetplus.Engine) {
	if h, ok := s.handler.(UDPShutdownHandler); ok {
		s.callHook(h.OnShutdown)
	}
	s.closeSenders()
}

func (s *UDPServer) OnTick() (time.Duration, gnetplus.Action) {
	if h, ok := s.handler.(UDPTickHandler); ok {
		now := time.Now()
		s.callHook(func() { h.OnTick(now) })
	}
	return s.cfg.TickInterval, gnetplus.None
}

func (s *UDPServer) callHook(hook func()) {
	defer func() {
		if recover() != nil {
			s.stats.panics.Add(1)
		}
	}()
	hook()
}

type remoteAddrPorter interface {
	RemoteAddrPort() netip.AddrPort
}

// OnBorrowedDatagram opts into gnetplus's borrowed UDP receive path. Only
// the independently owned sender is exposed to the application.
func (s *UDPServer) OnBorrowedDatagram(conn gnetplus.Conn) gnetplus.Action {
	return s.OnTraffic(conn)
}

func (s *UDPServer) OnTraffic(conn gnetplus.Conn) gnetplus.Action {
	payload, _ := conn.Next(-1)
	if len(payload) > s.cfg.MaxDatagramSize {
		s.stats.oversize.Add(1)
		s.stats.drops.Add(1)
		if s.cfg.PoisonBuffers {
			clear(payload)
		}
		return gnetplus.None
	}
	var src netip.AddrPort
	if rp, ok := conn.(remoteAddrPorter); ok {
		src = rp.RemoteAddrPort()
	}
	if !src.IsValid() {
		udpAddr, ok := conn.RemoteAddr().(*net.UDPAddr)
		if !ok || udpAddr == nil {
			s.stats.drops.Add(1)
			return gnetplus.None
		}
		src = udpAddr.AddrPort()
	}
	if s.cfg.SourceLimiter != nil && !s.cfg.SourceLimiter.Allow(src) {
		s.stats.drops.Add(1)
		if s.cfg.PoisonBuffers {
			clear(payload)
		}
		return gnetplus.None
	}
	s.stats.rx.Add(1)
	s.stats.rxBytes.Add(uint64(len(payload)))
	var reply *udpSocketSender
	if table := s.senders.Load(); table != nil {
		if table.single != nil && len(table.byLocal) == 1 {
			reply = table.single
		} else if local := conn.LocalAddr(); local != nil {
			reply = table.byLocal[local.String()]
		}
	}
	defer func() {
		if recover() != nil {
			s.stats.panics.Add(1)
			debug.PrintStack()
		}
		if s.cfg.PoisonBuffers {
			clear(payload)
		}
	}()
	s.handler.OnDatagram(src, payload, reply)
	return gnetplus.None
}

// Stop prevents new datagram work, stops the engine, and waits for Run to
// return. UDP callbacks are synchronous, so a returned Run has drained them.
func (s *UDPServer) Stop(ctx context.Context) error {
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

func (s *UDPServer) stop(ctx context.Context) error {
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
	if engine == nil || s.bootErr != nil {
		select {
		case <-s.runExited:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		default:
			return ErrNotRunning
		}
	}
	go func() { _ = engine.Stop(context.Background()) }()
	select {
	case <-s.runExited:
		s.closeSenders()
		return nil
	case <-ctx.Done():
		// The engine has already been signalled; report only the caller's wait.
		return ctx.Err()
	}
}

func (s *UDPServer) closeSenders() {
	table := s.senders.Swap(nil)
	if table == nil {
		return
	}
	for _, sender := range table.byLocal {
		_ = sender.close()
	}
}

// Stats returns the server's lifetime counters.
func (s *UDPServer) Stats() UDPStats { return s.stats.snapshot() }

func (s *UDPServer) probe() diag.Report {
	stats := s.Stats()
	detail := map[string]any{
		"addresses": append([]string(nil), s.addrs...), "event_loops": s.cfg.EventLoops,
		"rx_datagrams": stats.RXDatagrams, "rx_bytes": stats.RXBytes,
		"tx_datagrams": stats.TXDatagrams, "tx_bytes": stats.TXBytes,
		"drops": stats.Drops, "oversize": stats.Oversize,
		"send_errors": stats.SendErrors, "panics": stats.Panics,
		"max_datagram_size": s.cfg.MaxDatagramSize, "running": s.engine.Load() != nil && !s.stopping.Load(),
	}
	return diag.OK(fmt.Sprintf("UDP %d received, %d sent, %d dropped",
		stats.RXDatagrams, stats.TXDatagrams, stats.Drops), detail)
}
