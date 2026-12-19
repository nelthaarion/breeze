package breeze

import (
	"context"
	"errors"
	"sync"
)

// Transport is an independently running listener owned by a Breeze lifecycle.
// UDPServer and TCPServer implement it; rpc.Server can be attached through the
// same interface when it provides Stop.
type Transport interface{ Stop(context.Context) error }

type transportFields struct {
	transportsMu sync.Mutex
	transports   []Transport
}

// AttachTransport makes Breeze.Stop stop an auxiliary listener before the HTTP
// engine. Attachment does not start it: each server's Run remains explicit.
// Attach before starting any listener. ErrNotRunning from an auxiliary server
// is ignored; other errors are joined into Breeze.Stop's result.
func (s *Breeze) AttachTransport(transport Transport) {
	if transport == nil {
		return
	}
	s.transportsMu.Lock()
	s.transports = append(s.transports, transport)
	s.transportsMu.Unlock()
}

func (s *Breeze) stopTransports(ctx context.Context) error {
	s.transportsMu.Lock()
	transports := append([]Transport(nil), s.transports...)
	s.transportsMu.Unlock()
	var result error
	for _, transport := range transports {
		if err := transport.Stop(ctx); err != nil && !errors.Is(err, ErrNotRunning) {
			result = errors.Join(result, err)
		}
	}
	return result
}
