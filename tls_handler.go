package breeze

import (
	"crypto/tls"
	"errors"
	"hash/maphash"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// tls_handler.go — the gnet EventHandler that puts TLS under another handler. See
// docs/adr/0001-native-tls.md for the design and tls_session.go for the threading.

// tlsPrefixFunc recognises bytes that precede TLS on the wire (a PROXY protocol
// header). It returns 0, nil while more bytes are needed. The bytes are passed to the
// inner handler, before the decrypted stream, so it can parse them as it does in
// plaintext; client is the address they carry, used for handshake rate limiting.
type tlsPrefixFunc func(b []byte) (consumed int, client netip.Addr, err error)

type tlsStats struct {
	accepted, helloTimeouts, plainHTTP, notTLS, oversize  atomic.Uint64
	refusedRate, refusedConcurrency                       atomic.Uint64
	handshakes, failures, resumed, tls13, tls12, mtlsPeer atomic.Uint64
	handshakeNanos                                        atomic.Uint64
	closeNotifySent, closeNotifyRecv, budgetExceeded      atomic.Uint64
	active, inflight                                      atomic.Int64
}

type tlsHandler struct {
	inner    gnetplus.EventHandler
	settings *tlsSettings
	prefix   tlsPrefixFunc
	cpu      chan struct{}
	stats    tlsStats
	hellos   sync.Map // *tlsSession -> struct{}: connections still in the hello phase
	seed     maphash.Seed
}

func newTLSHandler(inner gnetplus.EventHandler, s *tlsSettings, prefix tlsPrefixFunc) *tlsHandler {
	return &tlsHandler{
		inner:    inner,
		settings: s,
		prefix:   prefix,
		cpu:      make(chan struct{}, s.cfg.HandshakeCPU),
		seed:     maphash.MakeSeed(),
	}
}

func (h *tlsHandler) cpuAcquire(t *tlsTransport) bool {
	select {
	case h.cpu <- struct{}{}:
		return true
	default:
	}
	d := time.Until(t.deadline)
	if d <= 0 {
		return false
	}
	t.timer.Reset(d)
	select {
	case h.cpu <- struct{}{}:
		t.timer.Stop()
		return true
	case <-t.timer.C:
		return false
	}
}

func (h *tlsHandler) cpuRelease() { <-h.cpu }

// --- EventHandler ---

func (h *tlsHandler) OnBoot(e gnetplus.Engine) gnetplus.Action { return h.inner.OnBoot(e) }
func (h *tlsHandler) OnShutdown(e gnetplus.Engine)             { h.inner.OnShutdown(e) }

// OnTick sweeps connections that never completed a ClientHello, reloads certificates
// and rotates ticket keys, then runs the inner handler's tick.
func (h *tlsHandler) OnTick() (time.Duration, gnetplus.Action) {
	now := time.Now()
	limit := now.Add(-h.settings.cfg.ClientHelloTimeout).UnixNano()
	h.hellos.Range(func(k, v any) bool {
		if v.(int64) < limit {
			h.hellos.Delete(k)
			h.stats.helloTimeouts.Add(1)
			_ = k.(*tlsSession).raw.Close()
		}
		return true
	})
	h.settings.tick(now)
	return h.inner.OnTick()
}

// OnOpen admits the connection to the inner handler at once — its connection limits
// and PROXY checks run before any TLS work is spent — and starts the hello phase.
func (h *tlsHandler) OnOpen(raw gnetplus.Conn) ([]byte, gnetplus.Action) {
	s := &tlsSession{h: h, raw: raw}
	s.tr.s = s
	s.tr.local, s.tr.remote = raw.LocalAddr(), raw.RemoteAddr()
	if ap := addrPortOf(s.tr.remote); ap.IsValid() {
		s.clientIP = ap.Addr().Unmap()
	}
	s.acceptedAt = time.Now().UnixNano()
	s.prefixDone = h.prefix == nil
	raw.SetContext(s)

	// gnet calls OnClose for every connection whose OnOpen ran, whatever OnOpen
	// returned; the inner handler is owed the same.
	s.innerOpen = true
	out, action := h.inner.OnOpen(s)
	if action != gnetplus.None {
		return nil, action
	}
	if len(out) > 0 {
		s.pendingOut = append(s.pendingOut, out...)
	}
	s.counted = true
	h.stats.accepted.Add(1)
	h.stats.active.Add(1)
	h.hellos.Store(s, s.acceptedAt)
	return nil, gnetplus.None
}

func (h *tlsHandler) OnTraffic(raw gnetplus.Conn) gnetplus.Action {
	s, _ := raw.Context().(*tlsSession)
	if s == nil {
		return gnetplus.Close
	}
	s.mu.Lock()
	s.wakePending = false
	closeWanted := s.closeWanted
	hasAsync := len(s.asyncQ) > 0
	s.mu.Unlock()

	switch s.state.Load() {
	case tlsStateHello:
		if closeWanted {
			return gnetplus.Close
		}
		return h.onHello(s)
	case tlsStateHandshake:
		data, _ := raw.Next(-1)
		if len(data) > 0 && !s.tr.feed(data, h.settings.cfg.MaxHandshakeBytes) {
			h.stats.oversize.Add(1)
			return gnetplus.Close
		}
		s.flushOut()
		if closeWanted {
			return gnetplus.Close
		}
		return gnetplus.None
	case tlsStateHandshakeFailed:
		s.flushOut() // the alert crypto/tls wrote
		return gnetplus.Close
	case tlsStateHandshakeDone:
		s.flushOut() // the end of the server's flight, before any application data
		s.enterData()
	case tlsStateClosed:
		return gnetplus.Close
	}
	return h.onData(s, closeWanted, hasAsync)
}

// onHello buffers the first flight until a complete ClientHello, then admits the
// handshake.
func (h *tlsHandler) onHello(s *tlsSession) gnetplus.Action {
	data, _ := s.raw.Next(-1)
	cfg := &h.settings.cfg
	if len(s.hello)+len(data) > cfg.MaxClientHelloBytes+64<<10 {
		h.stats.oversize.Add(1)
		return gnetplus.Close
	}
	s.hello = append(s.hello, data...)
	if !s.prefixDone {
		n, client, err := h.prefix(s.hello)
		if err != nil {
			return gnetplus.Close
		}
		if n == 0 {
			return gnetplus.None
		}
		s.prefix = append([]byte(nil), s.hello[:n]...)
		s.hello = append(s.hello[:0], s.hello[n:]...)
		s.prefixDone = true
		if client.IsValid() {
			s.clientIP = client.Unmap()
		}
	}
	complete, err := s.helloScan.scan(s.hello, cfg.MaxClientHelloBytes)
	if err != nil {
		switch {
		case errors.Is(err, errHelloPlainHTTP):
			h.stats.plainHTTP.Add(1)
			if h.settings.plainHTTPReply != nil {
				_, _ = s.raw.Write(h.settings.plainHTTPReply)
			}
		case errors.Is(err, errHelloTooLarge):
			h.stats.oversize.Add(1)
		default:
			h.stats.notTLS.Add(1)
		}
		return gnetplus.Close
	}
	if !complete {
		return gnetplus.None
	}
	h.hellos.Delete(s)
	if !h.admit(s) {
		_, _ = s.raw.Write(tlsAlertHandshakeFailure)
		return gnetplus.Close
	}
	h.startHandshake(s)
	return gnetplus.None
}

// admit applies the handshake rate limits and the concurrency cap.
func (h *tlsHandler) admit(s *tlsSession) bool {
	st := h.settings
	if st.limiter != nil {
		now := int64(time.Since(st.limiterBase))
		if st.perIPOn && s.clientIP.IsValid() {
			ip := s.clientIP
			if ip.Is6() {
				if p, err := ip.Prefix(64); err == nil {
					ip = p.Addr()
				}
			}
			b := ip.As16()
			if ok, _, _, _, _ := st.limiter.Take(maphash.Bytes(h.seed, b[:])|1, now, st.perIP); !ok {
				h.stats.refusedRate.Add(1)
				return false
			}
		}
		if st.globalOn {
			if ok, _, _, _, _ := st.limiter.Take(0x9E3779B97F4A7C15, now, st.global); !ok {
				h.stats.refusedRate.Add(1)
				return false
			}
		}
	}
	if h.stats.inflight.Add(1) > int64(st.cfg.MaxConcurrentHandshakes) {
		h.stats.inflight.Add(-1)
		h.stats.refusedConcurrency.Add(1)
		return false
	}
	s.inflightHS = true
	return true
}

func (h *tlsHandler) startHandshake(s *tlsSession) {
	t := &s.tr
	t.blocking = true
	t.notify = make(chan struct{}, 1)
	t.inBuf, s.hello = s.hello, nil
	t.deadline = time.Now().Add(h.settings.cfg.HandshakeTimeout)
	t.timer = time.NewTimer(time.Hour)
	t.timer.Stop()
	s.hsStart = time.Now().UnixNano()
	s.tc = tls.Server(t, h.settings.base)
	s.state.Store(tlsStateHandshake)
	go h.runHandshake(s)
}

// runHandshake is the handshake goroutine.
func (h *tlsHandler) runHandshake(s *tlsSession) {
	t := &s.tr
	defer h.stats.inflight.Add(-1)
	if !h.cpuAcquire(t) {
		s.hsErr = errTLSHandshakeTimeout
	} else {
		t.cpu = true
		s.hsErr = s.tc.Handshake()
	}
	if t.cpu {
		h.cpuRelease()
		t.cpu = false
	}
	next := tlsStateHandshakeDone
	if s.hsErr != nil {
		next = tlsStateHandshakeFailed
		h.stats.failures.Add(1)
	} else {
		cs := s.tc.ConnectionState()
		s.cs = &cs
		h.stats.handshakes.Add(1)
		h.stats.handshakeNanos.Add(uint64(time.Now().UnixNano() - s.hsStart))
		if cs.DidResume {
			h.stats.resumed.Add(1)
		}
		if cs.Version == tls.VersionTLS13 {
			h.stats.tls13.Add(1)
		} else {
			h.stats.tls12.Add(1)
		}
		if len(cs.PeerCertificates) > 0 {
			h.stats.mtlsPeer.Add(1)
		}
	}
	if s.state.CompareAndSwap(tlsStateHandshake, next) {
		s.wake()
	}
}

// onData is the data phase: queued async writes, decryption, the inner handler,
// one flush (event loop). hasAsync is whether AsyncWrite had queued anything when
// OnTraffic took the session lock; a write queued later wakes the loop again.
func (h *tlsHandler) onData(s *tlsSession, closeWanted, hasAsync bool) gnetplus.Action {
	data, _ := s.raw.Next(-1)
	if hasAsync {
		s.drainAsync()
	}
	if closeWanted {
		s.sendCloseNotify()
		return gnetplus.Close
	}
	if err := s.decrypt(data); err != nil {
		if errors.Is(err, errTLSBudget) {
			h.stats.budgetExceeded.Add(1)
		}
		s.endPlainDiscard()
		s.flushOut() // an alert crypto/tls queued, if any
		return gnetplus.Close
	}
	s.inDispatch = true
	action := h.inner.OnTraffic(s)
	s.inDispatch = false
	if err := s.endPlain(); err != nil {
		h.stats.budgetExceeded.Add(1)
		action = gnetplus.Close
	}
	switch {
	case action == gnetplus.Close || s.peerClosed:
		s.sendCloseNotify()
		return gnetplus.Close
	case action == gnetplus.Shutdown:
		s.flushOut()
		return gnetplus.Shutdown
	}
	s.flushOut()
	return gnetplus.None
}

// OnClose tears the session down and tells the inner handler.
func (h *tlsHandler) OnClose(raw gnetplus.Conn, err error) gnetplus.Action {
	s, _ := raw.Context().(*tlsSession)
	if s == nil {
		return gnetplus.None
	}
	s.mu.Lock()
	s.closed = true
	q := s.asyncQ
	s.asyncQ, s.asyncBytes = nil, 0
	s.mu.Unlock()

	prev := s.state.Load()
	if prev == tlsStateData && err == nil && !s.peerClosed {
		// A clean close the inner handler did not ask for (engine shutdown, an idle
		// sweep): still say goodbye properly. gnet sends what OnClose writes before it
		// closes the socket.
		s.sendCloseNotify()
	}
	s.state.Store(tlsStateClosed)
	s.tr.close()
	h.hellos.Delete(s)
	if s.counted {
		h.stats.active.Add(-1)
	}

	var action gnetplus.Action
	if s.innerOpen {
		action = h.inner.OnClose(s, err)
	}
	for i := range q {
		if q[i].cb != nil {
			_ = q[i].cb(s, net.ErrClosed)
		}
	}
	s.endPlainDiscard()
	s.keep, s.pendingOut, s.hello, s.prefix = nil, nil, nil, nil
	if out := s.tr.takeOut(); out != nil {
		putTLSBuf(out)
	}
	return action
}

// endPlainDiscard drops the event's plaintext buffer without keeping anything.
func (s *tlsSession) endPlainDiscard() {
	if s.plainBuf != nil {
		putTLSBuf(s.plainBuf)
		s.plainBuf = nil
	}
	s.plainOff = 0
}

// TLSStats is a snapshot of a server's TLS counters.
type TLSStats struct {
	Accepted, HelloTimeouts, PlainHTTP, NotTLS, Oversize uint64
	RefusedRate, RefusedConcurrency                      uint64
	Handshakes, Failures, Resumed, TLS13, TLS12, MTLS    uint64
	AvgHandshake                                         time.Duration
	CloseNotifySent, CloseNotifyReceived, BudgetExceeded uint64
	Active, HandshakesInProgress                         int64
	CertificateReloads                                   uint64
	LastReloadError                                      string
	CertificateNotAfter                                  time.Time
}

func (h *tlsHandler) snapshot() TLSStats {
	st := &h.stats
	out := TLSStats{
		Accepted: st.accepted.Load(), HelloTimeouts: st.helloTimeouts.Load(), PlainHTTP: st.plainHTTP.Load(),
		NotTLS: st.notTLS.Load(), Oversize: st.oversize.Load(), RefusedRate: st.refusedRate.Load(),
		RefusedConcurrency: st.refusedConcurrency.Load(), Handshakes: st.handshakes.Load(),
		Failures: st.failures.Load(), Resumed: st.resumed.Load(), TLS13: st.tls13.Load(), TLS12: st.tls12.Load(),
		MTLS: st.mtlsPeer.Load(), CloseNotifySent: st.closeNotifySent.Load(),
		CloseNotifyReceived: st.closeNotifyRecv.Load(), BudgetExceeded: st.budgetExceeded.Load(),
		Active: st.active.Load(), HandshakesInProgress: st.inflight.Load(),
		CertificateReloads: h.settings.reloads.Load(),
	}
	if out.Handshakes > 0 {
		out.AvgHandshake = time.Duration(st.handshakeNanos.Load() / out.Handshakes)
	}
	if p := h.settings.reloadErr.Load(); p != nil {
		out.LastReloadError = *p
	}
	if set := h.settings.certs.Load(); set != nil && len(set.certs) > 0 && set.certs[0].Leaf != nil {
		out.CertificateNotAfter = set.certs[0].Leaf.NotAfter
	}
	return out
}
