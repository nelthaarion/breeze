package breeze

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
)

// TrustedProxyResolver resolves client IPs only through explicitly trusted
// immediate peers and proxy hops. Its zero value trusts nobody.
type TrustedProxyResolver struct{ prefixes []netip.Prefix }

func NewTrustedProxyResolver(cidrs []string) (*TrustedProxyResolver, error) {
	r := &TrustedProxyResolver{}
	for _, cidr := range cidrs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
		if err != nil {
			return nil, errors.New("breeze: invalid trusted-proxy CIDR " + strconv.Quote(cidr))
		}
		r.prefixes = append(r.prefixes, prefix.Masked())
	}
	return r, nil
}

func (r *TrustedProxyResolver) trusted(addr netip.Addr) bool {
	if r == nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range r.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// Resolve prefers Forwarded over X-Forwarded-For when present. A malformed
// selected header fails closed to the immediate peer. It never trusts a header
// from an untrusted socket peer and stops at the first untrusted proxy hop.
func (r *TrustedProxyResolver) Resolve(peer netip.AddrPort, forwarded, xff string) netip.Addr {
	peerIP := peer.Addr().Unmap()
	if !r.trusted(peerIP) {
		return peerIP
	}
	header, standard := xff, false
	if strings.TrimSpace(forwarded) != "" {
		header, standard = forwarded, true
	}
	if strings.TrimSpace(header) == "" {
		return peerIP
	}
	chain, ok := parseForwardedChain(header, standard)
	if !ok || len(chain) == 0 {
		return peerIP
	}
	candidate := peerIP
	for i := len(chain) - 1; i >= 0; i-- {
		if !r.trusted(candidate) {
			return candidate
		}
		candidate = chain[i]
	}
	return candidate.Unmap()
}

func parseForwardedChain(header string, standard bool) ([]netip.Addr, bool) {
	parts := splitHeaderList(header, ',')
	if len(parts) == 0 || len(parts) > 64 {
		return nil, false
	}
	chain := make([]netip.Addr, 0, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if standard {
			value, _ = forwardedFor(value)
		}
		addr, ok := parseForwardedAddr(value)
		if !ok {
			return nil, false
		}
		chain = append(chain, addr)
	}
	return chain, true
}

func splitHeaderList(header string, separator byte) []string {
	var out []string
	start := 0
	quoted, escaped := false, false
	for i := 0; i < len(header); i++ {
		c := header[i]
		if c < 0x20 && c != '\t' || c == 0x7f {
			return nil
		}
		if escaped {
			escaped = false
			continue
		}
		if quoted && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if c == separator && !quoted {
			out = append(out, header[start:i])
			start = i + 1
		}
	}
	if quoted || escaped {
		return nil
	}
	return append(out, header[start:])
}

func forwardedFor(element string) (string, bool) {
	for _, parameter := range splitHeaderList(element, ';') {
		name, value, ok := strings.Cut(parameter, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "for") {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && value[0] == '"' {
			unquoted, err := strconv.Unquote(value)
			if err != nil {
				return "", false
			}
			value = unquoted
		}
		return value, value != ""
	}
	return "", false
}

func parseForwardedAddr(value string) (netip.Addr, bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "unknown") || strings.HasPrefix(value, "_") {
		return netip.Addr{}, false
	}
	if strings.HasPrefix(value, "[") {
		end := strings.IndexByte(value, ']')
		if end < 0 {
			return netip.Addr{}, false
		}
		addr, err := netip.ParseAddr(value[1:end])
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return netip.Addr{}, false
		}
		rest := value[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return netip.Addr{}, false
			}
			if _, err := parseProxyPort(rest[1:]); err != nil {
				return netip.Addr{}, false
			}
		}
		return addr, true
	}
	if addr, err := netip.ParseAddr(value); err == nil && addr.Zone() == "" {
		return addr.Unmap(), true
	}
	if host, port, ok := strings.Cut(value, ":"); ok && !strings.Contains(port, ":") {
		addr, err := netip.ParseAddr(host)
		if err == nil && addr.Is4() {
			if _, err := parseProxyPort(port); err == nil {
				return addr, true
			}
		}
	}
	return netip.Addr{}, false
}

// ClientIP returns the socket peer unless connection protection explicitly
// trusts proxy metadata. It never trusts Forwarded or X-Forwarded-For directly.
func (ctx *Context) ClientIP() netip.Addr {
	if ctx == nil {
		return netip.Addr{}
	}
	peer := netip.AddrPort{}
	if ctx.Conn != nil {
		peer = remoteAddrPort(ctx.Conn)
	}
	if ctx.server == nil || ctx.Conn == nil {
		return peer.Addr().Unmap()
	}
	state, _ := ctx.Conn.Context().(*connState)
	if state != nil && state.proxyClient.IsValid() {
		peer = state.proxyClient
	}
	if protection := ctx.server.protection.Load(); protection != nil {
		forwarded, xff := "", ""
		if ctx.Req != nil {
			forwarded, xff = ctx.Req.Header["forwarded"], ctx.Req.Header["x-forwarded-for"]
		}
		return protection.resolver.Resolve(peer, forwarded, xff)
	}
	return peer.Addr().Unmap()
}
