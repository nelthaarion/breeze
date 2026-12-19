package breeze

import (
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// ProxyProtocolConfig enables strict PROXY v1/v2 parsing. Every accepted socket
// peer must be in TrustedSources, and every connection must begin with a valid
// header. An empty source list therefore enables no proxy sources.
type ProxyProtocolConfig struct {
	Enabled        bool
	TrustedSources []string
}

// ConnectionProtectionConfig is opt-in. TrustedProxies controls Forwarded and
// X-Forwarded-For resolution; ProxyProtocol controls the wire header separately.
// AcceptRate is new connections per second, with AcceptBurst (default one).
// HandshakeTimeout starts at accept, before any byte arrives; zero disables it.
type ConnectionProtectionConfig struct {
	ProxyProtocol                       ProxyProtocolConfig
	TrustedProxies                      []string
	MaxConnections, MaxConnectionsPerIP int
	AcceptRate                          float64
	AcceptBurst                         int
	HandshakeTimeout                    time.Duration
}

type connectionProtection struct {
	cfg                                                     ConnectionProtectionConfig
	resolver                                                *TrustedProxyResolver
	proxyTrust                                              *TrustedProxyResolver
	mu                                                      sync.Mutex
	active                                                  int
	perIP                                                   map[netip.Addr]int
	tokens                                                  float64
	lastRate                                                time.Time
	rejectedGlobal, rejectedIP, rejectedRate, rejectedProxy atomic.Uint64
}

type protectionFields struct {
	protection atomic.Pointer[connectionProtection]
}

func newConnectionProtection(cfg ConnectionProtectionConfig) (*connectionProtection, error) {
	if cfg.MaxConnections < 0 || cfg.MaxConnectionsPerIP < 0 || cfg.AcceptRate < 0 || cfg.AcceptBurst < 0 || cfg.HandshakeTimeout < 0 {
		return nil, errors.New("breeze: negative connection-protection setting")
	}
	resolver, err := NewTrustedProxyResolver(cfg.TrustedProxies)
	if err != nil {
		return nil, err
	}
	proxyTrust, err := NewTrustedProxyResolver(cfg.ProxyProtocol.TrustedSources)
	if err != nil {
		return nil, err
	}
	if cfg.AcceptRate > 0 && cfg.AcceptBurst == 0 {
		cfg.AcceptBurst = 1
	}
	p := &connectionProtection{cfg: cfg, resolver: resolver, proxyTrust: proxyTrust,
		perIP: make(map[netip.Addr]int), tokens: float64(cfg.AcceptBurst), lastRate: time.Now()}
	return p, nil
}

// SetConnectionProtection validates and installs protection for subsequent
// accepts. Call before Run so no accepted connection uses a different policy.
func (s *Breeze) SetConnectionProtection(cfg ConnectionProtectionConfig) error {
	p, err := newConnectionProtection(cfg)
	if err != nil {
		return err
	}
	s.protection.Store(p)
	return nil
}

func (p *connectionProtection) proxyPeerAllowed(peer netip.AddrPort) bool {
	if p == nil || !p.cfg.ProxyProtocol.Enabled {
		return true
	}
	allowed := p.proxyTrust.trusted(peer.Addr())
	if !allowed {
		p.rejectedProxy.Add(1)
	}
	return allowed
}

func (p *connectionProtection) admit(ip netip.Addr) bool {
	if p == nil {
		return true
	}
	ip = ip.Unmap()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cfg.AcceptRate > 0 {
		now := time.Now()
		p.tokens += now.Sub(p.lastRate).Seconds() * p.cfg.AcceptRate
		if p.tokens > float64(p.cfg.AcceptBurst) {
			p.tokens = float64(p.cfg.AcceptBurst)
		}
		p.lastRate = now
		if p.tokens < 1 {
			p.rejectedRate.Add(1)
			return false
		}
	}
	if p.cfg.MaxConnections > 0 && p.active >= p.cfg.MaxConnections {
		p.rejectedGlobal.Add(1)
		return false
	}
	if p.cfg.MaxConnectionsPerIP > 0 && p.perIP[ip] >= p.cfg.MaxConnectionsPerIP {
		p.rejectedIP.Add(1)
		return false
	}
	if p.cfg.AcceptRate > 0 {
		p.tokens--
	}
	p.active++
	if p.cfg.MaxConnectionsPerIP > 0 {
		p.perIP[ip]++
	}
	return true
}

func (p *connectionProtection) rekey(old, new netip.Addr) bool {
	if p == nil || p.cfg.MaxConnectionsPerIP == 0 {
		return true
	}
	old, new = old.Unmap(), new.Unmap()
	if old == new {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.perIP[new] >= p.cfg.MaxConnectionsPerIP {
		p.rejectedIP.Add(1)
		return false
	}
	if p.perIP[old] == 1 {
		delete(p.perIP, old)
	} else if p.perIP[old] > 1 {
		p.perIP[old]--
	}
	p.perIP[new]++
	return true
}

func (p *connectionProtection) release(ip netip.Addr) {
	if p == nil {
		return
	}
	ip = ip.Unmap()
	p.mu.Lock()
	if p.active > 0 {
		p.active--
	}
	if p.cfg.MaxConnectionsPerIP > 0 {
		if p.perIP[ip] == 1 {
			delete(p.perIP, ip)
		} else if p.perIP[ip] > 1 {
			p.perIP[ip]--
		}
	}
	p.mu.Unlock()
}

func (s *Breeze) adoptHTTPClient(state *connState, req *HTTPRequest) bool {
	protection := s.protection.Load()
	if protection == nil || state == nil || req == nil {
		return true
	}
	base := state.proxyClient
	if !base.IsValid() {
		base = state.peer
	}
	client := protection.resolver.Resolve(base, req.Header["forwarded"], req.Header["x-forwarded-for"])
	if state.guardAdmitted && !protection.rekey(state.guardIP, client) {
		return false
	}
	state.guardIP = client.Unmap()
	state.client = netip.AddrPortFrom(client, base.Port())
	return true
}
