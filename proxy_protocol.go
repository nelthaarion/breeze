package breeze

import (
	"net/netip"

	"github.com/nelthaarion/breeze/v2/internal/proxyproto"
)

var ErrProxyProtocol = proxyproto.ErrInvalid
var proxyV2Signature = proxyproto.V2Signature

type proxyHeader struct {
	source netip.AddrPort
	local  bool
}

func parseProxyPort(text string) (uint16, error) { return proxyproto.ParsePort(text) }

func parseProxyProtocol(buf []byte) (proxyHeader, int, error) {
	header, consumed, err := proxyproto.Parse(buf)
	return proxyHeader{source: header.Source, local: header.Local}, consumed, err
}
