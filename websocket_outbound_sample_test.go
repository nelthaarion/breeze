package breeze

// websocket_outbound_sample_test.go — the follow-up sampling that keeps
// WSConn.BufferedAmount honest once a backed-up peer catches up. The kernel-facing end
// of it is TestAReadingPeerIsNotMistakenForASlowOne; these pin the sampler's own
// contract on stand-ins whose buffer the test controls, so they do not depend on what
// the host's TCP stack does with a burst.

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// fakeOutboundLoop stands in for the event loop: it runs what it is given on a
// goroutine, and counts how often it was asked.
type fakeOutboundLoop struct {
	runs atomic.Int32
	err  error // when set, Execute refuses, as an engine that is stopping does
}

func (l *fakeOutboundLoop) Register(context.Context, net.Addr) (<-chan gnetplus.RegisteredResult, error) {
	return nil, errors.New("unused")
}

func (l *fakeOutboundLoop) Enroll(context.Context, net.Conn) (<-chan gnetplus.RegisteredResult, error) {
	return nil, errors.New("unused")
}

func (l *fakeOutboundLoop) Execute(ctx context.Context, r gnetplus.Runnable) error {
	if l.err != nil {
		return l.err
	}
	l.runs.Add(1)
	go func() { _ = r.Run(ctx) }()
	return nil
}

func (l *fakeOutboundLoop) Schedule(context.Context, gnetplus.Runnable, time.Duration) error {
	return errors.New("unused")
}

func (l *fakeOutboundLoop) Close(gnetplus.Conn) error { return nil }

// fakeOutboundConn is a connection whose outbound buffer the test sets by hand.
type fakeOutboundConn struct {
	left atomic.Int64
	loop *fakeOutboundLoop
}

func (c *fakeOutboundConn) OutboundBuffered() int         { return int(c.left.Load()) }
func (c *fakeOutboundConn) EventLoop() gnetplus.EventLoop { return c.loop }

// A sample that finds the buffer backed up must be followed by more, with nothing
// else writing, until one finds it empty: the figure is not allowed to stay at what the
// last send left behind.
func TestSamplingFollowsABackedUpBufferDownToZero(t *testing.T) {
	loop := &fakeOutboundLoop{}
	c := &fakeOutboundConn{loop: loop}
	wc := &WSConn{maxBuffered: 1 << 20}

	c.left.Store(4096)
	wc.sampleOutbound(c) // the callback of the last send: the buffer is not empty
	if got := wc.BufferedAmount(); got != 4096 {
		t.Fatalf("BufferedAmount = %d right after the sample, want 4096", got)
	}

	c.left.Store(1024) // the peer reads some of it
	wsEventually(t, "the figure to follow the buffer down", func() bool { return wc.BufferedAmount() == 1024 })

	c.left.Store(0) // and the rest; nothing is written again
	wsEventually(t, "BufferedAmount to reach zero", func() bool { return wc.BufferedAmount() == 0 })
	wsEventually(t, "the sampler to stand down", func() bool { return !wc.obufWatch.Load() })

	runs := loop.runs.Load()
	time.Sleep(50 * time.Millisecond)
	if got := loop.runs.Load(); got != runs {
		t.Errorf("sampling went on after the buffer emptied: %d runs, then %d", runs, got)
	}
}

// Every send of a burst reports a backed-up buffer, so every callback asks for a
// sampler; the connection must still have just the one.
func TestOnlyOneSamplerRunsPerConnection(t *testing.T) {
	loop := &fakeOutboundLoop{}
	c := &fakeOutboundConn{loop: loop}
	c.left.Store(1)
	wc := &WSConn{maxBuffered: 1 << 20}

	for i := 0; i < 100; i++ {
		wc.sampleOutbound(c)
	}
	// One chain looks after 1, 3, 7, 15, 31 and 63 ms; a sampler per call would have
	// made a hundred runs by now.
	time.Sleep(60 * time.Millisecond)
	if got := loop.runs.Load(); got > 10 {
		t.Errorf("%d samples in 60ms: a sampler was started per call rather than per connection", got)
	}

	wc.closed.Store(true) // a closed connection is not sampled again
	wsEventually(t, "the sampler to notice the close", func() bool { return !wc.obufWatch.Load() })
}

// An engine that is stopping refuses the work; the sampler gives up rather than
// holding its flag, or retrying, forever.
func TestSamplingGivesUpWhenTheEngineRefuses(t *testing.T) {
	loop := &fakeOutboundLoop{err: errors.New("engine in shutdown")}
	c := &fakeOutboundConn{loop: loop}
	c.left.Store(4096)
	wc := &WSConn{maxBuffered: 1 << 20}

	wc.sampleOutbound(c)
	wsEventually(t, "the sampler to give up", func() bool { return !wc.obufWatch.Load() })
	if got := loop.runs.Load(); got != 0 {
		t.Errorf("%d runs on a loop that refused them", got)
	}
}

// Without MaxBufferedAmount nothing reads the figure, so nothing is scheduled for it.
func TestNoSamplingWithoutBufferAccounting(t *testing.T) {
	loop := &fakeOutboundLoop{}
	c := &fakeOutboundConn{loop: loop}
	c.left.Store(4096)
	wc := &WSConn{}

	wc.sampleOutbound(c)
	time.Sleep(20 * time.Millisecond)
	if wc.obufWatch.Load() || loop.runs.Load() != 0 {
		t.Errorf("a sampler ran for a connection that does no accounting (%d runs)", loop.runs.Load())
	}
}
