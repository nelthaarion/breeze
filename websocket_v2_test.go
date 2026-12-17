package breeze

import (
	"errors"
	"testing"
	"time"
)

func TestHubShardedIDRegistryIsExactAndIdempotent(t *testing.T) {
	h := newWSHub(nil)
	wc := &WSConn{conn: wsNopConn{}}
	h.register(wc)
	if wc.ID() == 0 || h.Count() != 1 || h.Lookup(wc.ID()) != wc {
		t.Fatalf("registration: id=%d count=%d lookup=%p", wc.ID(), h.Count(), h.Lookup(wc.ID()))
	}
	snapshot := h.Connections()
	snapshot[0] = nil // a caller-owned snapshot must not poison the fan-out cache
	if got := h.cachedTargets(); len(got) != 1 || got[0] != wc {
		t.Fatal("Connections exposed the internal immutable fan-out snapshot")
	}
	h.register(wc)
	if h.Count() != 1 {
		t.Fatalf("duplicate registration changed Count to %d", h.Count())
	}
	h.unregister(wc)
	h.unregister(wc)
	if h.Count() != 0 || h.Lookup(wc.ID()) != nil {
		t.Fatalf("idempotent unregister: count=%d lookup=%p", h.Count(), h.Lookup(wc.ID()))
	}
	if h.targetCache.Load() != nil {
		t.Fatal("unregister retained a fan-out snapshot of the closed connection")
	}
}

func TestTopicLimitsAndBroadcastTo(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{MaxTopicsPerConnection: 1, MaxTopicSubscribers: 1}, rec, 0)
	raws, conns := dialN(t, srv, rec, 2)
	if !conns[0].Subscribe("a") {
		t.Fatal("initial Subscribe failed")
	}
	if !conns[0].Subscribe("a") {
		t.Fatal("duplicate Subscribe failed")
	}
	if conns[0].Subscribe("b") {
		t.Fatal("per-connection topic limit was not enforced")
	}
	if conns[1].Subscribe("a") {
		t.Fatal("per-topic subscriber limit was not enforced")
	}
	if !conns[1].Subscribe("b") {
		t.Fatal("a different topic should have room")
	}
	if n := srv.hub.BroadcastTo("a", wsOpText, []byte("A")); n != 1 {
		t.Fatalf("BroadcastTo reached %d, want 1", n)
	}
	raws[0].expectText("A")
	raws[1].expectOpen(30 * time.Millisecond)
	if n := srv.hub.BroadcastToExcept("b", wsOpText, []byte("B"), conns[1]); n != 0 {
		t.Fatalf("BroadcastToExcept reached %d, want 0", n)
	}
	conns[0].Unsubscribe("a")
	conns[1].Unsubscribe("b") // release its own one-topic slot as well
	if !conns[1].Subscribe("a") {
		t.Fatal("Unsubscribe did not release the per-topic slot")
	}
	if srv.hub.connLimitRejected.Load() != 1 || srv.hub.topicLimitRejected.Load() != 1 {
		t.Fatalf("limit counters: conn=%d topic=%d", srv.hub.connLimitRejected.Load(), srv.hub.topicLimitRejected.Load())
	}
}

func TestOutboundDropPolicyKeepsConnectionOpen(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{MaxBufferedAmount: 1024, OutboundPolicy: WSOutboundDrop}, rec, 0)
	peer := srv.dial(nil)
	conn := rec.waitConnect(t)
	if err := conn.Send(wsOpBinary, make([]byte, 2048)); !errors.Is(err, ErrWSOutboundDropped) {
		t.Fatalf("oversized buffered send = %v, want ErrWSOutboundDropped", err)
	}
	if conn.IsClosed() {
		t.Fatal("drop policy closed the connection")
	}
	if err := conn.SendText("ok"); err != nil {
		t.Fatalf("send after a dropped frame: %v", err)
	}
	peer.expectText("ok")
	if srv.hub.outboundDropped.Load() != 1 {
		t.Fatalf("outbound_dropped = %d", srv.hub.outboundDropped.Load())
	}
}

func TestOutboundClose1013Policy(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{MaxBufferedAmount: 1024, OutboundPolicy: WSOutboundClose1013}, rec, 0)
	peer := srv.dial(nil)
	conn := rec.waitConnect(t)
	if err := conn.Send(wsOpBinary, make([]byte, 2048)); !errors.Is(err, ErrWSSlowConsumer) {
		t.Fatalf("send = %v, want ErrWSSlowConsumer", err)
	}
	peer.expectClose(WsCloseTryAgainLater)
	if got := rec.waitClose(t); got.code != WsCloseTryAgainLater {
		t.Fatalf("OnClose code = %d, want 1013", got.code)
	}
	if srv.hub.outboundClosed1013.Load() != 1 {
		t.Fatalf("outbound_closed_1013 = %d", srv.hub.outboundClosed1013.Load())
	}
}

func TestRouteAndIPConnectionCapsReleaseOnClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts WSOptions
		ip   bool
	}{
		{name: "route", opts: WSOptions{MaxConnections: 1}},
		{name: "ip", opts: WSOptions{MaxConnections: 2, MaxConnectionsPerIP: 1}, ip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newWSRecorder()
			srv := newWSTestServer(t, 2, tc.opts, rec, 0)
			first := srv.dial(nil)
			rec.waitConnect(t)
			if _, status := wsRawHandshake(t, srv.addr(), "/ws", nil); status != 503 {
				t.Fatalf("second handshake = %d, want 503", status)
			}
			if tc.ip && srv.hub.ipRejected.Load() != 1 || !tc.ip && srv.hub.routeRejected.Load() != 1 {
				t.Fatalf("rejection counters: route=%d ip=%d", srv.hub.routeRejected.Load(), srv.hub.ipRejected.Load())
			}
			first.send(wsCloseFrame(WsCloseNormalClosure, ""))
			first.expectClose(WsCloseNormalClosure)
			wsEventually(t, "the admission slot to be released", func() bool {
				route := srv.app.wsRoutes["/ws"]
				return route.active.Load() == 0 && srv.hub.Count() == 0
			})
			second := srv.dial(nil)
			second.send(wsText("slot reused"))
			if got := rec.waitMessage(t); string(got.payload) != "slot reused" {
				t.Fatalf("message = %q", got.payload)
			}
			report := srv.app.webSocketProbe()
			if len(report.Detail["routes"].([]map[string]any)) != 1 {
				t.Fatalf("route diagnostics = %#v", report.Detail["routes"])
			}
		})
	}
}

func TestMaxFragmentSizeIsIndependentOfMessageSize(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{MaxMessageSize: 1024, MaxFragmentSize: 8}, rec, 0)
	peer := srv.dial(nil)
	peer.send(wsFrag(wsOpText, false, []byte("1234")))
	peer.send(wsFrag(wsOpContinuation, true, []byte("5678")))
	if got := rec.waitMessage(t); string(got.payload) != "12345678" {
		t.Fatalf("fragmented message = %q", got.payload)
	}
	peer.send(wsText("123456789"))
	peer.expectClose(WsCloseMessageTooBig)
}

func TestCompressionRatioBombGuardInBothModes(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "inline"}[inline], func(t *testing.T) {
			rec := newWSRecorder()
			srv := newWSTestServer(t, 2, WSOptions{
				Inline: inline, EnableCompression: true, MaxMessageSize: 1 << 20, MaxCompressionRatio: 2,
			}, rec, 0)
			peer := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
			rec.waitConnect(t)
			bomb := wsTestDeflate(t, make([]byte, 8<<20))
			if len(bomb) >= 1<<20 {
				t.Fatalf("test premise: compressed bomb is %d bytes", len(bomb))
			}
			peer.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: bomb})
			peer.expectClose(WsCloseMessageTooBig)
			rec.noMessage(t, 30*time.Millisecond)
			if srv.hub.inflateRejected.Load() != 1 {
				t.Fatalf("inflate_limit_rejected = %d", srv.hub.inflateRejected.Load())
			}
		})
	}
}
