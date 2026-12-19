package rpc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/nelthaarion/gnetplus/v2"
)

var ErrServerStopped = errors.New("rpc: server is stopped")

type lifecycleFields struct {
	engine                       atomic.Pointer[gnetplus.Engine]
	chansOnce                    sync.Once
	bootOnce, exitOnce, stopOnce sync.Once
	booted, runExited, stopped   chan struct{}
	runCalled, stopping          atomic.Bool
	stopErr                      error
}

func (s *Server) beginRun() error {
	s.chansOnce.Do(func() {
		s.booted, s.runExited, s.stopped = make(chan struct{}), make(chan struct{}), make(chan struct{})
	})
	if s.stopping.Load() {
		return ErrServerStopped
	}
	s.runCalled.Store(true)
	return nil
}

func (s *Server) endRun() { s.exitOnce.Do(func() { close(s.runExited) }) }

func (s *Server) OnBoot(engine gnetplus.Engine) gnetplus.Action {
	_ = s.beginRun()
	captured := engine
	s.engine.Store(&captured)
	s.bootOnce.Do(func() { close(s.booted) })
	return gnetplus.None
}

func (s *Server) OnOpen(conn gnetplus.Conn) ([]byte, gnetplus.Action) {
	if s.stopping.Load() || !s.proxyPeerAllowed(conn) {
		return nil, gnetplus.Close
	}
	return nil, gnetplus.None
}

// Stop shuts down a running JSON-RPC engine and waits for its Run method to
// return. It is idempotent; stopping a server that already returned is a no-op.
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.chansOnce.Do(func() {
		s.booted, s.runExited, s.stopped = make(chan struct{}), make(chan struct{}), make(chan struct{})
	})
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
	if !s.runCalled.Load() {
		s.stopErr = nil
		close(s.stopped)
		return nil
	}
	select {
	case <-s.runExited:
		s.stopErr = nil
		close(s.stopped)
		return nil
	case <-s.booted:
	case <-ctx.Done():
		s.stopErr = ctx.Err()
		close(s.stopped)
		return s.stopErr
	}
	engine := s.engine.Load()
	if engine == nil {
		s.stopErr = nil
		close(s.stopped)
		return nil
	}
	go func() { _ = engine.Stop(context.Background()) }()
	select {
	case <-s.runExited:
		s.stopErr = nil
	case <-ctx.Done():
		s.stopErr = ctx.Err()
	}
	close(s.stopped)
	return s.stopErr
}
