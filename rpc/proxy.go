package rpc

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"

	"github.com/nelthaarion/breeze/v2/internal/proxyproto"
	"github.com/nelthaarion/gnetplus/v2"
)

type proxyFields struct {
	proxyEnabled atomic.Bool
	proxyTrust   atomic.Pointer[[]netip.Prefix]
}

// SetProxyProtocol enables strict PROXY v1/v2 parsing for subsequent accepts.
// Every socket peer must belong to trustedSourceCIDRs. Call before Run.
func (s *Server) SetProxyProtocol(enabled bool, trustedSourceCIDRs []string) error {
	prefixes := make([]netip.Prefix, 0, len(trustedSourceCIDRs))
	for _, cidr := range trustedSourceCIDRs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
		if err != nil {
			return errors.New("rpc: invalid PROXY trusted-source CIDR " + cidr)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	s.proxyTrust.Store(&prefixes)
	s.proxyEnabled.Store(enabled)
	return nil
}

func rpcPeerIP(conn gnetplus.Conn) (ip netip.Addr) {
	defer func() { _ = recover() }()
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok && tcp != nil {
		return tcp.AddrPort().Addr().Unmap()
	}
	if conn.RemoteAddr() != nil {
		if address, err := netip.ParseAddrPort(conn.RemoteAddr().String()); err == nil {
			return address.Addr().Unmap()
		}
	}
	return ip
}

func (s *Server) proxyPeerAllowed(conn gnetplus.Conn) bool {
	if !s.proxyEnabled.Load() {
		return true
	}
	ip := rpcPeerIP(conn)
	prefixes := s.proxyTrust.Load()
	if prefixes != nil {
		for _, prefix := range *prefixes {
			if ip.IsValid() && prefix.Contains(ip) {
				return true
			}
		}
	}
	return false
}

func (s *Server) consumeProxy(conn gnetplus.Conn, state *connState, data []byte) (*connState, []byte, bool, gnetplus.Action) {
	if !s.proxyEnabled.Load() || state != nil && state.proxyDone {
		return state, data, true, gnetplus.None
	}
	combined := append(stateProxyBuf(state), data...)
	header, consumed, err := proxyproto.Parse(combined)
	if err != nil {
		return state, nil, false, gnetplus.Close
	}
	if state == nil {
		state = &connState{}
	}
	if consumed == 0 {
		state.proxyBuf = append(state.proxyBuf[:0], combined...)
		conn.SetContext(state)
		return state, nil, false, gnetplus.None
	}
	state.proxyDone = true
	state.proxyBuf = nil
	if !header.Local && header.Source.IsValid() {
		state.client = header.Source
	}
	conn.SetContext(state)
	return state, combined[consumed:], true, gnetplus.None
}

func stateProxyBuf(state *connState) []byte {
	if state == nil {
		return nil
	}
	return state.proxyBuf
}
