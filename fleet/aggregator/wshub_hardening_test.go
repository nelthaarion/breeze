package aggregator

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/fleet"
)

func newBareHub() *wsHub {
	cfg := DefaultConfig()
	a := &Aggregator{cfg: cfg, store: NewMemStore(cfg), registry: NewServiceRegistry(cfg), topology: NewTopologyGraph(cfg)}
	return &wsHub{a: a, clients: make(map[*breeze.WSConn]*fleetWSClient), stop: make(chan struct{})}
}

// With nobody watching, an ingest batch must not pay for the live feed: this used to
// marshal an event for every batch and every heartbeat.
func TestHubDoesNoWorkWithoutViewers(t *testing.T) {
	h := newBareHub()
	spans := []fleet.Span{{TraceID: strings.Repeat("a", 32), SpanID: strings.Repeat("1", 16), Service: "orders", Status: 500}}
	hb := fleet.Heartbeat{Service: "orders", InstanceID: "a"}
	if n := testing.AllocsPerRun(100, func() { h.traceEvent(spans); h.serviceEvent(hb) }); n != 0 {
		t.Errorf("a hub with no viewers allocates %.1f times per event pair, want 0", n)
	}
	if h.wants("topology_snapshot") {
		t.Error("a hub with no viewers wants a topology snapshot")
	}
}

func TestHubCountsViewersAcrossTheirLifecycle(t *testing.T) {
	h := newBareHub()
	conn := &breeze.WSConn{}
	client, ok := h.admit(conn)
	if !ok || h.unauthenticated.Load() != 1 || h.viewers.Load() != 0 {
		t.Fatalf("after connect: ok=%v unauth=%d viewers=%d", ok, h.unauthenticated.Load(), h.viewers.Load())
	}
	if !h.authenticate(client, wsEnvelope{Role: "viewer"}) {
		t.Fatal("viewer auth failed on an open aggregator")
	}
	if h.unauthenticated.Load() != 0 || h.viewers.Load() != 1 || !h.wants("trace_event") {
		t.Fatalf("after auth: unauth=%d viewers=%d", h.unauthenticated.Load(), h.viewers.Load())
	}
	// A second authentication on the same connection must not be counted twice.
	if h.authenticate(client, wsEnvelope{Role: "viewer"}) {
		t.Error("an authenticated connection authenticated again")
	}
	h.OnClose(conn, 0, "")
	h.OnClose(conn, 0, "") // the engine closes after a failed write already did
	if h.unauthenticated.Load() != 0 || h.viewers.Load() != 0 {
		t.Errorf("after close: unauth=%d viewers=%d, want both 0", h.unauthenticated.Load(), h.viewers.Load())
	}
}

func TestHubRefusesUnauthenticatedConnectionsBeyondItsLimit(t *testing.T) {
	h := newBareHub()
	for i := 0; i < maxWSUnauthenticated; i++ {
		if _, ok := h.admit(&breeze.WSConn{}); !ok {
			t.Fatalf("connection %d refused below the limit", i)
		}
	}
	if _, ok := h.admit(&breeze.WSConn{}); ok {
		t.Error("a connection was admitted beyond the unauthenticated limit")
	}
	// Authenticated clients free their slot for others.
	var someone *breeze.WSConn
	h.mu.RLock()
	for c := range h.clients {
		someone = c
		break
	}
	h.mu.RUnlock()
	if !h.authenticate(h.client(someone), wsEnvelope{Role: "viewer"}) {
		t.Fatal("auth failed")
	}
	if _, ok := h.admit(&breeze.WSConn{}); !ok {
		t.Error("no room was freed when a connection authenticated")
	}
}

// role used to be a plain field, written by the connection's handler while broadcasts
// read it from other goroutines. Run under -race.
func TestHubRoleChangesAreSafeAgainstBroadcasts(t *testing.T) {
	h := newBareHub()
	var clients []*fleetWSClient
	for i := 0; i < 50; i++ {
		c, _ := h.admit(&breeze.WSConn{})
		clients = append(clients, c)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = h.wants("trace_event")
				_ = h.targets("trace_event")
			}
		}
	}()
	for _, c := range clients {
		h.authenticate(c, wsEnvelope{Role: "viewer"})
		time.Sleep(time.Microsecond)
	}
	close(stop)
	wg.Wait()
	if got := len(h.targets("trace_event")); got != 50 {
		t.Errorf("%d viewers receive events, want 50", got)
	}
}

func TestSecureEqualDoesNotShortCircuitOnLength(t *testing.T) {
	cases := []struct {
		got, want string
		eq        bool
	}{
		{"secret", "secret", true},
		{"secret", "secre", false},
		{"", "secret", false},
		{"secret", "", false},
		{"", "", true},
		{strings.Repeat("a", 1000), "a", false},
	}
	for _, c := range cases {
		if secureEqual(c.got, c.want) != c.eq {
			t.Errorf("secureEqual(%q, %q) != %v", c.got, c.want, c.eq)
		}
	}
}
