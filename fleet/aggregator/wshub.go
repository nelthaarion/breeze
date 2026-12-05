package aggregator

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/fleet"
	"github.com/nelthaarion/breeze/v2/fleet/transport/eventtransport"
)

const wsSnapshotInterval = 2 * time.Second

const (
	// wsAuthTimeout is how long a connection may stay silent before it is closed. Until
	// it authenticates a connection receives and may send nothing, so one that never
	// speaks is only holding a slot.
	wsAuthTimeout = 10 * time.Second

	// maxWSClients and maxWSUnauthenticated bound the connections the hub tracks. A fleet
	// holds one connection per service (ingest) plus a handful of viewers; the limits are
	// far above that, so they bind only an opener of connections that never authenticate.
	maxWSClients         = 4096
	maxWSUnauthenticated = 256
)

type fleetWSRole uint8

const (
	wsUnauthenticated fleetWSRole = iota
	wsViewer
	wsIngest
)

type fleetWSClient struct {
	// role is atomic: it is set by the connection's own message handler and read by
	// broadcasts from other goroutines, and a plain field there was a data race.
	role atomic.Uint32

	// topics is guarded by wsHub.mu.
	topics map[string]bool

	// authTimer closes the connection if it has not authenticated in time.
	authTimer *time.Timer
}

func (c *fleetWSClient) getRole() fleetWSRole { return fleetWSRole(c.role.Load()) }

// wsHub multiplexes read-side live events and eventtransport memory-backend
// publish envelopes over one /fleet/ws route. Connections receive no data and
// may publish nothing until an auth frame assigns a role.
type wsHub struct {
	a       *Aggregator
	mu      sync.RWMutex
	clients map[*breeze.WSConn]*fleetWSClient
	stop    chan struct{}
	once    sync.Once

	// viewers and unauthenticated count connections by role, so the common questions —
	// "is anyone watching?" and "is there room for another stranger?" — are one atomic
	// read rather than a walk over every connection.
	viewers         atomic.Int32
	unauthenticated atomic.Int32
}

func newWSHub(a *Aggregator) *wsHub {
	h := &wsHub{a: a, clients: make(map[*breeze.WSConn]*fleetWSClient), stop: make(chan struct{})}
	go h.loop()
	return h
}

func (h *wsHub) close() { h.once.Do(func() { close(h.stop) }) }

func (h *wsHub) OnConnect(conn *breeze.WSConn) {
	client, ok := h.admit(conn)
	if !ok {
		conn.Close(breeze.WsClosePolicyViolation, "too many connections")
		return
	}

	// A connection that never authenticates is closed rather than held for ever.
	client.authTimer = time.AfterFunc(wsAuthTimeout, func() {
		if client.getRole() == wsUnauthenticated {
			conn.Close(breeze.WsClosePolicyViolation, "authentication timeout")
		}
	})
}

// admit registers a new connection unless the hub is full.
func (h *wsHub) admit(conn *breeze.WSConn) (*fleetWSClient, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) >= maxWSClients || int(h.unauthenticated.Load()) >= maxWSUnauthenticated {
		return nil, false
	}
	client := &fleetWSClient{}
	h.clients[conn] = client
	h.unauthenticated.Add(1)
	return client, true
}

func (h *wsHub) OnClose(conn *breeze.WSConn, _ uint16, _ string) {
	h.mu.Lock()
	client, ok := h.clients[conn]
	delete(h.clients, conn)
	h.mu.Unlock()
	if !ok {
		return // already removed, for instance by a failed write before the engine's own close
	}
	if client.authTimer != nil {
		client.authTimer.Stop()
	}
	switch client.getRole() {
	case wsUnauthenticated:
		h.unauthenticated.Add(-1)
	case wsViewer:
		h.viewers.Add(-1)
	}
}

type wsEnvelope struct {
	Type     string          `json:"type"`
	Role     string          `json:"role,omitempty"`
	Token    string          `json:"token,omitempty"`
	Username string          `json:"username,omitempty"`
	Password string          `json:"password,omitempty"`
	Topic    string          `json:"topic,omitempty"`
	Topics   []string        `json:"topics,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

func (h *wsHub) OnMessage(conn *breeze.WSConn, opcode byte, payload []byte) {
	if opcode != 1 {
		conn.Close(breeze.WsCloseUnsupportedData, "text frames required")
		return
	}
	var env wsEnvelope
	if json.Unmarshal(payload, &env) != nil {
		h.sendError(conn, "malformed envelope")
		return
	}
	client := h.client(conn)
	if client == nil {
		return
	}
	if client.getRole() == wsUnauthenticated {
		if env.Type != "auth" || !h.authenticate(client, env) {
			conn.Close(breeze.WsClosePolicyViolation, "authentication required")
			return
		}
		_ = conn.SendText(`{"type":"auth_ok"}`)
		if client.getRole() == wsViewer {
			h.sendSnapshot(conn)
		}
		return
	}

	switch env.Type {
	case "subscribe":
		if client.getRole() != wsViewer {
			h.sendError(conn, "viewer role required")
			return
		}
		h.mu.Lock()
		client.topics = make(map[string]bool, len(env.Topics))
		for _, topic := range env.Topics {
			client.topics[topic] = true
		}
		h.mu.Unlock()
	case "publish":
		if client.getRole() != wsIngest {
			h.sendError(conn, "ingest role required")
			return
		}
		if err := h.acceptPublish(env.Topic, env.Payload); err != nil {
			h.sendError(conn, err.Error())
		}
	case "ping":
		_ = conn.SendText(`{"type":"pong"}`)
	default:
		h.sendError(conn, "unknown message type")
	}
}

func (h *wsHub) authenticate(client *fleetWSClient, env wsEnvelope) bool {
	var role fleetWSRole
	switch env.Role {
	case "ingest":
		if h.a.cfg.IngestToken != "" && !secureEqual(env.Token, h.a.cfg.IngestToken) {
			return false
		}
		role = wsIngest
	case "viewer", "":
		if h.a.cfg.AuthEnabled() && (!secureEqual(env.Username, h.a.cfg.Username) || !secureEqual(env.Password, h.a.cfg.Password)) {
			return false
		}
		role = wsViewer
	default:
		return false
	}
	// CompareAndSwap, not Store: the connection may have been closed (and counted out)
	// while its credentials were being checked.
	if !client.role.CompareAndSwap(uint32(wsUnauthenticated), uint32(role)) {
		return false
	}
	if client.authTimer != nil {
		client.authTimer.Stop()
	}
	h.unauthenticated.Add(-1)
	if role == wsViewer {
		h.viewers.Add(1)
	}
	return true
}

// secureEqual compares two secrets in constant time. Both sides are hashed first:
// subtle.ConstantTimeCompare returns at once when the lengths differ, which would
// tell a caller how long the password is.
func secureEqual(got, want string) bool {
	g, w := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

func (h *wsHub) acceptPublish(topic string, payload json.RawMessage) error {
	switch topic {
	case eventtransport.DefaultSpansTopic:
		var spans []fleet.Span
		if err := json.Unmarshal(payload, &spans); err != nil {
			return err
		}
		return h.a.AcceptSpans(spans)
	case eventtransport.DefaultHeartbeatTopic:
		var hb fleet.Heartbeat
		if err := json.Unmarshal(payload, &hb); err != nil {
			return err
		}
		return h.a.AcceptHeartbeat(hb)
	default:
		return errors.New("fleet websocket: topic is not allowed")
	}
}

func (h *wsHub) client(conn *breeze.WSConn) *fleetWSClient {
	h.mu.RLock()
	c := h.clients[conn]
	h.mu.RUnlock()
	return c
}

func (h *wsHub) loop() {
	ticker := time.NewTicker(wsSnapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.stop:
			return
		case <-ticker.C:
			// The snapshot sorts every node and edge, so it is only built when someone
			// is going to receive it. This ran every two seconds for the life of the
			// process whether or not a viewer was ever connected.
			if h.wants("topology_snapshot") {
				h.broadcast("topology_snapshot", h.a.topology.Snapshot())
			}
		}
	}
}

func (h *wsHub) traceEvent(spans []fleet.Span) {
	// Called on the ingest path for every batch: with nobody watching, which is most of
	// the time, it must cost one atomic read, not a marshal.
	if !h.wants("trace_event") {
		return
	}
	for _, span := range spans {
		if span.Failed() {
			h.broadcast("trace_event", map[string]any{"trace_id": span.TraceID, "service": span.Service, "error": true})
			return
		}
	}
	if len(spans) > 0 {
		h.broadcast("trace_event", map[string]any{"trace_id": spans[0].TraceID, "service": spans[0].Service})
	}
}

func (h *wsHub) serviceEvent(hb fleet.Heartbeat) {
	if !h.wants("service_event") {
		return
	}
	h.broadcast("service_event", hb)
}

// wants reports whether any viewer would receive an event of this kind.
func (h *wsHub) wants(kind string) bool {
	if h.viewers.Load() == 0 {
		return false
	}
	return len(h.targets(kind)) > 0
}

// targets lists the viewers subscribed to kind. A viewer that has subscribed to
// nothing in particular receives everything.
func (h *wsHub) targets(kind string) []*breeze.WSConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []*breeze.WSConn
	for conn, client := range h.clients {
		if client.getRole() == wsViewer && (len(client.topics) == 0 || client.topics[kind]) {
			out = append(out, conn)
		}
	}
	return out
}

func (h *wsHub) broadcast(kind string, data any) {
	targets := h.targets(kind)
	if len(targets) == 0 {
		return
	}
	body, err := json.Marshal(map[string]any{"type": kind, "time": time.Now().UTC().Format(time.RFC3339Nano), "data": data})
	if err != nil {
		return
	}
	// One string for every recipient; converting inside the loop copied the payload once
	// per connection.
	msg := string(body)
	for _, conn := range targets {
		if err := conn.SendText(msg); err != nil {
			h.OnClose(conn, 0, "write failed")
		}
	}
}

func (h *wsHub) sendSnapshot(conn *breeze.WSConn) {
	body, _ := json.Marshal(map[string]any{"type": "topology_snapshot", "data": h.a.topology.Snapshot()})
	_ = conn.SendText(string(body))
}

func (*wsHub) sendError(conn *breeze.WSConn, message string) {
	body, _ := json.Marshal(map[string]string{"type": "error", "error": message})
	_ = conn.SendText(string(body))
}
