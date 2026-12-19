package proxyproto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
	"strings"
)

var ErrInvalid = errors.New("breeze: invalid PROXY protocol header")

var proxyV2Signature = []byte{0x0d, 0x0a, 0x0d, 0x0a, 0x00, 0x0d, 0x0a, 0x51, 0x55, 0x49, 0x54, 0x0a}
var V2Signature = proxyV2Signature

type Header struct {
	Source netip.AddrPort
	Local  bool
}

// Parse parses exactly one v1 or v2 header. (0, nil) error means
// incomplete. v1 UNKNOWN, v2 LOCAL and v2 UNSPEC preserve the socket peer.
func Parse(buf []byte) (Header, int, error) {
	if len(buf) >= 1 && buf[0] == '\r' || len(buf) >= 2 && bytes.Equal(buf[:2], proxyV2Signature[:2]) {
		return parseV2(buf)
	}
	if len(buf) >= len(proxyV2Signature) && bytes.Equal(buf[:len(proxyV2Signature)], proxyV2Signature) {
		return parseV2(buf)
	}
	return parseV1(buf)
}

func parseV1(buf []byte) (Header, int, error) {
	const signature = "PROXY "
	prefix := len(buf)
	if prefix > len(signature) {
		prefix = len(signature)
	}
	if prefix > 0 && string(buf[:prefix]) != signature[:prefix] {
		return Header{}, 0, ErrInvalid
	}
	end := bytes.Index(buf, []byte("\r\n"))
	if end < 0 {
		if len(buf) > 107 {
			return Header{}, 0, ErrInvalid
		}
		return Header{}, 0, nil
	}
	if end+2 > 108 {
		return Header{}, 0, ErrInvalid
	}
	line := string(buf[:end])
	fields := strings.Split(line, " ")
	for _, field := range fields {
		if field == "" {
			return Header{}, 0, ErrInvalid
		}
	}
	if len(fields) < 2 || fields[0] != "PROXY" {
		return Header{}, 0, ErrInvalid
	}
	if fields[1] == "UNKNOWN" {
		return Header{Local: true}, end + 2, nil
	}
	if len(fields) != 6 || (fields[1] != "TCP4" && fields[1] != "TCP6") {
		return Header{}, 0, ErrInvalid
	}
	src, err := netip.ParseAddr(fields[2])
	if err != nil {
		return Header{}, 0, ErrInvalid
	}
	dst, err := netip.ParseAddr(fields[3])
	if err != nil {
		return Header{}, 0, ErrInvalid
	}
	if fields[1] == "TCP4" && (!src.Is4() || !dst.Is4()) || fields[1] == "TCP6" && (!src.Is6() || !dst.Is6()) {
		return Header{}, 0, ErrInvalid
	}
	sport, err := parseProxyPort(fields[4])
	if err != nil {
		return Header{}, 0, err
	}
	dport, err := parseProxyPort(fields[5])
	if err != nil {
		return Header{}, 0, err
	}
	_ = dport // destination is validated even though Breeze only exposes the Source.
	return Header{Source: netip.AddrPortFrom(src, sport)}, end + 2, nil
}

func ParsePort(text string) (uint16, error) { return parseProxyPort(text) }

func parseProxyPort(text string) (uint16, error) {
	if text == "" {
		return 0, ErrInvalid
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, ErrInvalid
		}
	}
	n, err := strconv.ParseUint(text, 10, 16)
	if err != nil {
		return 0, ErrInvalid
	}
	return uint16(n), nil
}

func parseV2(buf []byte) (Header, int, error) {
	prefix := len(buf)
	if prefix > len(proxyV2Signature) {
		prefix = len(proxyV2Signature)
	}
	if prefix > 0 && !bytes.Equal(buf[:prefix], proxyV2Signature[:prefix]) {
		return Header{}, 0, ErrInvalid
	}
	if len(buf) < 16 {
		return Header{}, 0, nil
	}
	if buf[12]>>4 != 2 {
		return Header{}, 0, ErrInvalid
	}
	command := buf[12] & 0x0f
	if command > 1 {
		return Header{}, 0, ErrInvalid
	}
	family, protocol := buf[13]>>4, buf[13]&0x0f
	length := int(binary.BigEndian.Uint16(buf[14:16]))
	total := 16 + length
	if len(buf) < total {
		return Header{}, 0, nil
	}
	if command == 0 || family == 0 {
		return Header{Local: true}, total, nil
	}
	if protocol != 1 {
		return Header{}, 0, ErrInvalid
	} // TCP listeners require STREAM.
	switch family {
	case 0:
		return Header{Local: true}, total, nil
	case 1:
		if length < 12 {
			return Header{}, 0, ErrInvalid
		}
		var src [4]byte
		copy(src[:], buf[16:20])
		Source := netip.AddrFrom4(src)
		port := binary.BigEndian.Uint16(buf[24:26])
		return Header{Source: netip.AddrPortFrom(Source, port)}, total, nil
	case 2:
		if length < 36 {
			return Header{}, 0, ErrInvalid
		}
		var src [16]byte
		copy(src[:], buf[16:32])
		Source := netip.AddrFrom16(src)
		port := binary.BigEndian.Uint16(buf[48:50])
		return Header{Source: netip.AddrPortFrom(Source, port)}, total, nil
	default:
		return Header{}, 0, ErrInvalid
	}
}
