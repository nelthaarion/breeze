package breeze

import (
	"errors"
	"net"
	"net/netip"
	"os"
)

var errUDPSenderClosed = errors.New("breeze: UDP sender is closed")

// udpSocketSender owns a duplicate of a listener descriptor. It never retains
// GnetPlus's per-datagram Conn, whose addresses are released after OnTraffic.
type udpSocketSender struct {
	conn  *net.UDPConn
	stats *udpCounters
}

func duplicateUDPSender(fd int, stats *udpCounters) (*udpSocketSender, error) {
	file := os.NewFile(uintptr(fd), "breeze-udp-sender")
	packetConn, err := net.FilePacketConn(file) // makes its own duplicate
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		_ = packetConn.Close()
		return nil, closeErr
	}
	conn, ok := packetConn.(*net.UDPConn)
	if !ok {
		_ = packetConn.Close()
		return nil, errors.New("breeze: duplicated UDP descriptor is not a UDP socket")
	}
	return &udpSocketSender{conn: conn, stats: stats}, nil
}

func (s *udpSocketSender) LocalAddr() net.Addr {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.LocalAddr()
}

func (s *udpSocketSender) SendTo(dst netip.AddrPort, payload []byte) error {
	if s == nil || s.conn == nil || !dst.IsValid() {
		return errUDPSenderClosed
	}
	n, err := s.conn.WriteToUDPAddrPort(payload, dst)
	if err != nil {
		s.stats.sendErrors.Add(1)
		return err
	}
	s.stats.tx.Add(1)
	s.stats.txBytes.Add(uint64(n))
	return nil
}

func (s *udpSocketSender) SendBatch(datagrams []Datagram) error {
	for _, d := range datagrams {
		if err := s.SendTo(d.Dst, d.Payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *udpSocketSender) close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Close()
}
