package breeze

// websocket_hub_test.go — the hub's fan-out (broadcast variants, topics, prepared
// messages) and the races it has to survive: connections opening, closing and
// subscribing while messages are being sent to them. Run these with -race.

import (
	"bytes"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// dialN opens n raw clients and waits for the server to have seen each.
func dialN(t *testing.T, srv *wsTestServer, rec *wsRecorder, n int) ([]*wsRaw, []*WSConn) {
	t.Helper()
	var raws []*wsRaw
	var conns []*WSConn
	for i := 0; i < n; i++ {
		raws = append(raws, srv.dial(nil))
		conns = append(conns, rec.waitConnect(t))
	}
	return raws, conns
}

func TestBroadcastReachesEveryClientOnce(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, _ := dialN(t, srv, rec, 5)

	srv.hub.BroadcastText("to all")
	srv.hub.Broadcast(wsOpBinary, []byte{1, 2, 3})
	for i, c := range raws {
		c.expectText("to all")
		if f := c.mustRecv(); f.opcode != wsOpBinary || !bytes.Equal(f.payload, []byte{1, 2, 3}) {
			t.Fatalf("client %d: %+v", i, f)
		}
		c.expectOpen(20 * time.Millisecond) // exactly once
	}
}

func TestBroadcastVariants(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, conns := dialN(t, srv, rec, 4)

	// Except one connection.
	srv.hub.BroadcastExcept(wsOpText, []byte("not you"), conns[0])
	raws[0].expectOpen(50 * time.Millisecond)
	for _, c := range raws[1:] {
		c.expectText("not you")
	}

	// A filter, evaluated per connection.
	srv.hub.BroadcastFilter(wsOpText, []byte("evens"), func(c *WSConn) bool { return c.ID()%2 == 0 })
	got := 0
	for i, c := range raws {
		if conns[i].ID()%2 == 0 {
			c.expectText("evens")
			got++
		} else {
			c.expectOpen(30 * time.Millisecond)
		}
	}
	if got == 0 {
		t.Fatal("the filter selected nobody; the test proves nothing")
	}

	// A prepared message, sent twice, is two messages.
	pm, err := NewWSPreparedMessage(wsOpText, []byte("prepared"))
	if err != nil {
		t.Fatal(err)
	}
	if n := srv.hub.BroadcastPrepared(pm); n != 4 {
		t.Fatalf("BroadcastPrepared = %d, want 4", n)
	}
	srv.hub.BroadcastPrepared(pm)
	for _, c := range raws {
		c.expectText("prepared")
		c.expectText("prepared")
	}
}

func TestBroadcastIgnoresBadOpcodesAndClosedConnections(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, conns := dialN(t, srv, rec, 2)

	srv.hub.Broadcast(wsOpClose, []byte("nope")) // Close has its own method, and is not a broadcast
	srv.hub.Broadcast(3, nil)
	raws[0].expectOpen(30 * time.Millisecond)

	conns[1].Close(1000, "")
	raws[1].expectClose(1000)
	srv.hub.BroadcastText("only the open one")
	raws[0].expectText("only the open one")
}

func TestHubHelpers(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, conns := dialN(t, srv, rec, 3)

	if got := len(srv.hub.Connections()); got != 3 {
		t.Fatalf("Connections() = %d, want 3", got)
	}
	seen := 0
	srv.hub.Each(func(c *WSConn) bool { seen++; return true })
	if seen != 3 {
		t.Errorf("Each visited %d", seen)
	}
	seen = 0
	srv.hub.Each(func(c *WSConn) bool { seen++; return false }) // stops when told to
	if seen != 1 {
		t.Errorf("Each ignored its stop signal: visited %d", seen)
	}

	// fn may call back into the hub: it works on a snapshot, so this must not deadlock.
	srv.hub.Each(func(c *WSConn) bool { c.SendText("hello " + fmt.Sprint(c.ID())); srv.hub.Count(); return true })
	for i, r := range raws {
		r.expectText("hello " + fmt.Sprint(conns[i].ID()))
	}

	srv.hub.CloseAll(1001, "shutting down")
	for _, r := range raws {
		r.expectClose(1001)
		r.send(wsCloseFrame(1001, ""))
	}
	for range raws {
		rec.waitClose(t)
	}
	wsEventually(t, "the hub to empty", func() bool { return srv.hub.Count() == 0 })
}

// ─── Topics ──────────────────────────────────────────────────────────────────

func TestPublishReachesOnlySubscribers(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, conns := dialN(t, srv, rec, 4)

	for _, i := range []int{0, 1} {
		if !conns[i].Subscribe("room:a") {
			t.Fatalf("Subscribe refused on an open connection")
		}
	}
	conns[2].Subscribe("room:b")
	conns[1].Subscribe("room:b")

	if n := srv.hub.Publish("room:a", wsOpText, []byte("A")); n != 2 {
		t.Errorf("Publish(room:a) reached %d, want 2", n)
	}
	raws[0].expectText("A")
	raws[1].expectText("A")
	raws[2].expectOpen(30 * time.Millisecond)
	raws[3].expectOpen(30 * time.Millisecond)

	// Subscribed to two topics, a connection gets each message once, per topic.
	srv.hub.Publish("room:b", wsOpText, []byte("B"))
	raws[1].expectText("B")
	raws[2].expectText("B")

	// Except the sender.
	if n := srv.hub.PublishExcept("room:a", wsOpText, []byte("from 0"), conns[0]); n != 1 {
		t.Errorf("PublishExcept reached %d, want 1", n)
	}
	raws[1].expectText("from 0")
	raws[0].expectOpen(30 * time.Millisecond)

	// Prepared.
	pm, _ := NewWSPreparedMessage(wsOpText, []byte("prep"))
	if n := srv.hub.PublishPrepared("room:b", pm); n != 2 {
		t.Errorf("PublishPrepared reached %d, want 2", n)
	}
	raws[1].expectText("prep")
	raws[2].expectText("prep")

	// A topic nobody joined.
	if n := srv.hub.Publish("empty", wsOpText, []byte("x")); n != 0 {
		t.Errorf("Publish to an empty topic reached %d", n)
	}
}

func TestSubscriptionBookkeeping(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, conns := dialN(t, srv, rec, 2)

	conns[0].Subscribe("x")
	conns[0].Subscribe("x") // idempotent
	conns[0].Subscribe("y")
	conns[1].Subscribe("x")

	if got := srv.hub.Subscribers("x"); got != 2 {
		t.Errorf("Subscribers(x) = %d, want 2", got)
	}
	topics := conns[0].Topics()
	sort.Strings(topics)
	if fmt.Sprint(topics) != "[x y]" {
		t.Errorf("Topics() = %v", topics)
	}
	all := srv.hub.Topics()
	sort.Strings(all)
	if fmt.Sprint(all) != "[x y]" {
		t.Errorf("hub Topics() = %v", all)
	}

	conns[0].Unsubscribe("x")
	conns[0].Unsubscribe("never joined") // harmless
	if got := srv.hub.Subscribers("x"); got != 1 {
		t.Errorf("Subscribers(x) = %d after one left", got)
	}
	if n := srv.hub.Publish("x", wsOpText, []byte("m")); n != 1 {
		t.Errorf("Publish reached %d", n)
	}
	raws[1].expectText("m")
	raws[0].expectOpen(30 * time.Millisecond)

	// Leaving the last topic removes it: a topic with no subscribers is not kept.
	conns[0].Unsubscribe("y")
	conns[1].Unsubscribe("x")
	if got := len(srv.hub.Topics()); got != 0 {
		t.Errorf("%d topics remain with no subscribers: %v", got, srv.hub.Topics())
	}
}

// A closing connection leaves every topic by itself, so nothing is retained for it.
func TestClosedConnectionsLeaveTheirTopics(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	raws, conns := dialN(t, srv, rec, 3)
	for _, c := range conns {
		c.Subscribe("news")
		c.Subscribe("sport")
	}

	raws[0].send(wsCloseFrame(1000, ""))
	raws[0].expectClose(1000)
	_ = raws[1].nc.Close() // and one that just vanishes
	wsEventually(t, "two connections to leave", func() bool { return srv.hub.Subscribers("news") == 1 })

	if got := srv.hub.Subscribers("sport"); got != 1 {
		t.Errorf("Subscribers(sport) = %d, want 1", got)
	}
	if n := srv.hub.Publish("news", wsOpText, []byte("x")); n != 1 {
		t.Errorf("Publish reached %d, want only the survivor", n)
	}
	srv.hub.tmu.RLock()
	leaked := len(srv.hub.byConn)
	srv.hub.tmu.RUnlock()
	if leaked != 1 {
		t.Errorf("%d connections still hold subscription state, want 1", leaked)
	}

	// A connection that is already closed cannot subscribe.
	if conns[0].Subscribe("late") {
		t.Error("Subscribe succeeded on a closed connection")
	}
	if srv.hub.Subscribers("late") != 0 {
		t.Error("a closed connection was added to a topic")
	}
}

// ─── Prepared messages ───────────────────────────────────────────────────────

func TestPreparedMessageValidation(t *testing.T) {
	for _, op := range []byte{wsOpClose, wsOpContinuation, 3, 0xB} {
		if _, err := NewWSPreparedMessage(op, nil); err == nil {
			t.Errorf("opcode %#x was accepted", op)
		}
	}
	if _, err := NewWSPreparedMessage(wsOpPing, make([]byte, 126)); err == nil {
		t.Error("a 126-byte ping was accepted")
	}
	for _, op := range []byte{wsOpText, wsOpBinary, wsOpPing, wsOpPong} {
		if _, err := NewWSPreparedMessage(op, []byte("x")); err != nil {
			t.Errorf("opcode %#x: %v", op, err)
		}
	}
}

func TestPreparedMessageCopiesItsPayload(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	payload := []byte("original")
	pm, _ := NewWSPreparedMessage(wsOpText, payload)
	copy(payload, "MUTATED!")
	if err := conn.SendPrepared(pm); err != nil {
		t.Fatal(err)
	}
	c.expectText("original")

	if err := conn.SendPrepared(nil); err == nil {
		t.Error("a nil prepared message was accepted")
	}
	conn.Close(1000, "")
	if err := conn.SendPrepared(pm); err == nil {
		t.Error("a prepared message was sent on a closed connection")
	}
}

// A prepared message can also be sent by a dialled connection, which has to mask it.
func TestPreparedMessageOnADialledConnection(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	conn, err := DialWS(srv.url(), WSClientConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(1000, "")

	pm, _ := NewWSPreparedMessage(wsOpText, []byte("masked on the way out"))
	if err := conn.SendPrepared(pm); err != nil {
		t.Fatal(err)
	}
	if got := rec.waitMessage(t); string(got.payload) != "masked on the way out" {
		t.Fatalf("server received %q", got.payload)
	}
}

// ─── Races ───────────────────────────────────────────────────────────────────

// Connections open, close and join topics while messages are being sent to all of
// them. Nothing may deadlock, panic or race; the hub ends empty.
func TestHubUnderChurn(t *testing.T) {
	// A handler that never blocks: the recorder's channels are bounded and nobody
	// drains them here, and a handler stuck on one would hold a pool worker for good.
	h := &WSHandlerFunc{Connect: func(c *WSConn) { c.Subscribe("all") }}
	srv := newWSTestServer(t, 4, WSOptions{}, h, 0)

	var stop atomic.Bool
	var senders sync.WaitGroup
	for i := 0; i < 3; i++ {
		senders.Add(1)
		go func(i int) {
			defer senders.Done()
			for n := 0; !stop.Load(); n++ {
				switch i {
				case 0:
					srv.hub.BroadcastText("b")
				case 1:
					srv.hub.Publish("all", wsOpText, []byte("p"))
				case 2:
					srv.hub.Each(func(c *WSConn) bool { c.Subscribe(fmt.Sprint("t", n%5)); c.Unsubscribe("t0"); return true })
				}
				time.Sleep(200 * time.Microsecond)
			}
		}(i)
	}

	var clients sync.WaitGroup
	for g := 0; g < 6; g++ {
		clients.Add(1)
		go func() {
			defer clients.Done()
			for i := 0; i < 15; i++ {
				c, status := wsRawHandshake(t, srv.addr(), "/ws", nil)
				if status != 101 {
					return
				}
				c.send(wsText("hello"))
				if i%2 == 0 {
					c.send(wsCloseFrame(1000, ""))
				} else {
					_ = c.nc.Close()
				}
			}
		}()
	}
	clients.Wait()
	stop.Store(true)
	senders.Wait()

	wsEventually(t, "the hub to empty after the churn", func() bool { return srv.hub.Count() == 0 })
	wsEventually(t, "every topic to be released", func() bool { return len(srv.hub.Topics()) == 0 })
}

// Sends racing a close: every send either succeeds or reports the connection
// closed, never anything else, and OnClose runs exactly once.
func TestSendsRacingAClose(t *testing.T) {
	var closes atomic.Int32
	rec := newWSRecorder()
	srv := newWSTestServer(t, 4, WSOptions{CloseTimeout: 100 * time.Millisecond}, &countingHandler{WSHandler: rec, onClose: func() { closes.Add(1) }}, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	var wg sync.WaitGroup
	var bad atomic.Value
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				if err := conn.SendText("x"); err != nil && err != ErrWSConnClosed {
					bad.Store(err)
				}
			}
		}()
	}
	time.Sleep(2 * time.Millisecond)
	conn.Close(1000, "racing")
	conn.Close(1000, "again") // idempotent
	conn.Terminate()
	wg.Wait()
	_ = c

	if err := bad.Load(); err != nil {
		t.Fatalf("a send failed with %v, want nil or ErrWSConnClosed", err)
	}
	rec.waitClose(t)
	time.Sleep(100 * time.Millisecond)
	if n := closes.Load(); n != 1 {
		t.Fatalf("OnClose ran %d times, want exactly once", n)
	}
}

// countingHandler decorates a handler to count OnClose calls independently of it.
type countingHandler struct {
	WSHandler
	onClose func()
}

func (h *countingHandler) OnClose(c *WSConn, code uint16, reason string) {
	h.onClose()
	h.WSHandler.OnClose(c, code, reason)
}
