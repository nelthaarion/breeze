package breeze

import (
	"context"
	"encoding/binary"
	"strconv"
	"sync"
	"testing"
	"time"
)

type wsModeLog struct {
	mu      sync.Mutex
	events  []int // message sequence numbers; -1 is OnClose
	connect chan *WSConn
	closed  chan struct{}
	once    sync.Once
}

func newWSModeLog() *wsModeLog {
	return &wsModeLog{connect: make(chan *WSConn, 1), closed: make(chan struct{})}
}

func (l *wsModeLog) handler(panicFirst bool) *WSHandlerFunc {
	return &WSHandlerFunc{
		Connect: func(c *WSConn) { l.connect <- c },
		Message: func(_ *WSConn, _ byte, p []byte) {
			seq := int(binary.BigEndian.Uint32(p))
			if panicFirst && seq == 0 {
				panic("intentional inline/queued handler panic")
			}
			l.mu.Lock()
			l.events = append(l.events, seq)
			l.mu.Unlock()
		},
		Close: func(_ *WSConn, _ uint16, _ string) {
			l.mu.Lock()
			l.events = append(l.events, -1)
			l.mu.Unlock()
			l.once.Do(func() { close(l.closed) })
		},
	}
}

func (l *wsModeLog) snapshot() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]int(nil), l.events...)
}

func TestWebSocketModesPreserveOrderAndCloseAndPoolBehavior(t *testing.T) {
	for _, inline := range []bool{false, true} {
		name := "queued"
		if inline {
			name = "inline"
		}
		t.Run(name, func(t *testing.T) {
			const messages = 32
			log := newWSModeLog()
			srv := newWSTestServer(t, 4, WSOptions{Inline: inline}, log.handler(false), 0)
			peer := srv.dial(nil)
			select {
			case <-log.connect:
			case <-time.After(wsTestTimeout):
				t.Fatal("OnConnect did not run")
			}
			before := srv.app.Pool.Metrics().Submitted

			var burst []byte
			for seq := 0; seq < messages; seq++ {
				p := make([]byte, 4)
				binary.BigEndian.PutUint32(p, uint32(seq))
				burst = append(burst, wsRawEncode(wsBin(p), true)...)
			}
			peer.sendBytes(burst)
			peer.send(wsCloseFrame(WsCloseNormalClosure, "done"))
			select {
			case <-log.closed:
			case <-time.After(wsTestTimeout):
				t.Fatalf("OnClose did not follow the burst: %v", log.snapshot())
			}

			got := log.snapshot()
			if len(got) != messages+1 {
				t.Fatalf("got %d events, want %d messages plus close: %v", len(got), messages, got)
			}
			for seq := 0; seq < messages; seq++ {
				if got[seq] != seq {
					t.Fatalf("event %d = %d; full sequence: %v", seq, got[seq], got)
				}
			}
			if got[messages] != -1 {
				t.Fatalf("last event = %d, want OnClose: %v", got[messages], got)
			}

			after := srv.app.Pool.Metrics().Submitted
			if inline && after != before {
				t.Fatalf("inline traffic submitted %d pool tasks after OnConnect", after-before)
			}
			if !inline && after == before {
				t.Fatal("queued traffic bypassed the worker pool; backward compatibility changed")
			}
		})
	}
}

func TestWebSocketModesContainPanicWithoutStrandingClose(t *testing.T) {
	for _, inline := range []bool{false, true} {
		log := newWSModeLog()
		srv := newWSTestServer(t, 4, WSOptions{Inline: inline}, log.handler(true), 0)
		peer := srv.dial(nil)
		<-log.connect
		for seq := 0; seq < 8; seq++ {
			p := make([]byte, 4)
			binary.BigEndian.PutUint32(p, uint32(seq))
			peer.send(wsBin(p))
		}
		peer.send(wsCloseFrame(WsCloseNormalClosure, ""))
		select {
		case <-log.closed:
		case <-time.After(wsTestTimeout):
			t.Fatalf("inline=%v: panic stranded the connection: %v", inline, log.snapshot())
		}
		got := log.snapshot()
		if len(got) != 8 {
			t.Fatalf("inline=%v: events = %v", inline, got)
		}
		for i := 0; i < 7; i++ {
			if got[i] != i+1 {
				t.Fatalf("inline=%v: out-of-order events: %v", inline, got)
			}
		}
		if got[7] != -1 {
			t.Fatalf("inline=%v: close was not last: %v", inline, got)
		}
	}
}

func TestWebSocketModesPongDoesNotOvertakeAnApplicationWrite(t *testing.T) {
	for _, inline := range []bool{false, true} {
		srv := newWSTestServer(t, 2, WSOptions{Inline: inline}, wsEchoHandler(), 0)
		peer := srv.dial(nil)
		var burst []byte
		burst = append(burst, wsRawEncode(wsText("first"), true)...)
		burst = append(burst, wsRawEncode(wsPing([]byte("second")), true)...)
		peer.sendBytes(burst)
		firstOp, firstPayload := byte(wsOpPong), "second"
		secondOp, secondPayload := byte(wsOpText), "first"
		if inline {
			// Inline OnMessage has already queued its Send when Ping is parsed;
			// writeOnLoop must not overtake it. Queued mode retains its historical
			// automatic-Pong-first behavior.
			firstOp, firstPayload = wsOpText, "first"
			secondOp, secondPayload = wsOpPong, "second"
		}
		if f := peer.mustRecv(); f.opcode != firstOp || string(f.payload) != firstPayload {
			t.Fatalf("inline=%v: first frame = %+v, want opcode=%d payload=%q", inline, f, firstOp, firstPayload)
		}
		if f := peer.mustRecv(); f.opcode != secondOp || string(f.payload) != secondPayload {
			t.Fatalf("inline=%v: second frame = %+v, want opcode=%d payload=%q", inline, f, secondOp, secondPayload)
		}
	}
}

// TestInlinePongWaitsBehindAMessageStillQueued is the same promise in the one state
// where the handler has not run yet: the queue's consumer is reserved but not started.
// The upgrade puts every connection in that state, from before the 101 is queued until
// the loop runs the drain it was woken for, and a peer that answers the 101 at once
// has its first frames parsed inside that window. The message waits in the queue; a
// Pong written straight from the parser would be on the wire before the reply to a
// message that arrived ahead of the Ping.
//
// The test holds the queue itself, with the call the upgrade uses, so the window is
// as long as it needs to be and the order does not depend on the scheduler.
func TestInlinePongWaitsBehindAMessageStillQueued(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{Inline: true}, wsEchoHandler(), 0)
	peer := srv.dial(nil)

	queueState := func(q *wsDispatchQueue) (queued int, running bool) {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.queue), q.running
	}
	waitUntil := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(wsTestTimeout); !cond(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	// The connection's own OnConnect has to be out of the way first.
	var q *wsDispatchQueue
	waitUntil("the connection to be registered and idle", func() bool {
		conns := srv.hub.Connections()
		if len(conns) != 1 {
			return false
		}
		q = conns[0].state.dispatch
		queued, running := queueState(q)
		return queued == 0 && !running
	})

	q.hold()
	defer q.release() // idempotent: a failure below must not leave Stop waiting on the hold
	var burst []byte
	burst = append(burst, wsRawEncode(wsText("first"), true)...)
	burst = append(burst, wsRawEncode(wsPing([]byte("second")), true)...)
	peer.sendBytes(burst)

	// Both frames have been parsed once the message and the reply to the Ping are
	// queued. A Pong that was written from the parser never gets here.
	waitUntil("the message and the Pong to be queued behind the held drain", func() bool {
		queued, _ := queueState(q)
		return queued == 2
	})
	q.release()

	if f := peer.mustRecv(); f.opcode != wsOpText || string(f.payload) != "first" {
		t.Fatalf("first frame = %+v, want the echo of \"first\"", f)
	}
	if f := peer.mustRecv(); f.opcode != wsOpPong || string(f.payload) != "second" {
		t.Fatalf("second frame = %+v, want the Pong for \"second\"", f)
	}
}

func TestInlineStopWaitsForOnClose(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := &WSHandlerFunc{Close: func(_ *WSConn, code uint16, _ string) {
		if code != WsCloseGoingAway {
			t.Errorf("OnClose code = %d, want 1001", code)
		}
		close(entered)
		<-release // intentionally blocks once to prove the shutdown accounting
	}}
	srv := newWSTestServer(t, 2, WSOptions{Inline: true}, h, 0)
	peer := srv.dial(nil)
	_ = peer

	ctx, cancel := context.WithTimeout(context.Background(), wsTestTimeout)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.app.Stop(ctx) }()
	select {
	case <-entered:
	case <-time.After(wsTestTimeout):
		t.Fatal("Stop did not schedule inline OnClose on the event loop")
	}
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned before OnClose finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(wsTestTimeout):
		t.Fatal("Stop remained blocked after OnClose returned")
	}
}

func TestInlineSlowHandlerAppearsInDiagnostics(t *testing.T) {
	h := &WSHandlerFunc{Message: func(_ *WSConn, _ byte, _ []byte) {
		time.Sleep(time.Millisecond) // deliberate contract violation for the detector test
	}}
	srv := newWSTestServer(t, 2, WSOptions{Inline: true, HandlerBudget: time.Nanosecond}, h, 0)
	peer := srv.dial(nil)
	peer.send(wsText("measure me"))
	peer.expectOpen(20 * time.Millisecond)
	wsEventually(t, "a slow inline handler to be counted", func() bool {
		return srv.app.wsHub.slowHandlers.Load() != 0
	})
	report := srv.app.webSocketProbe()
	if report.Detail["slow_handlers"].(uint64) == 0 || report.Detail["slow_handler_max_ns"].(int64) <= 0 {
		t.Fatalf("slow-handler diagnostics = %#v", report.Detail)
	}
}

func TestWebSocketInlineWithGuard(t *testing.T) {
	_, port, _ := stopTestServer(t, func(app *Breeze) {
		app.WebSocketInlineWithGuard("/ws", func(c *Context) bool {
			return c.Req.Header["authorization"] == "yes"
		}, wsEchoHandler())
	})
	addr := "127.0.0.1:" + strconv.Itoa(port)
	if _, status := wsRawHandshake(t, addr, "/ws", nil); status != 401 {
		t.Fatalf("unguarded status = %d, want 401", status)
	}
	peer, status := wsRawHandshake(t, addr, "/ws", map[string]string{"Authorization": "yes"})
	if status != 101 {
		t.Fatalf("guarded status = %d, want 101", status)
	}
	peer.send(wsText("guarded inline"))
	peer.expectText("guarded inline")
}
