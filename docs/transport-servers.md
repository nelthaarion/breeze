# Transport servers

Breeze's HTTP server remains the default. `UDPServer` and `TCPServer` are separate, opt-in listeners that share the framework's diagnostics and lifecycle vocabulary without sharing HTTP parsing state.

## UDP

```go
server, err := breeze.NewUDPServer(breeze.UDPConfig{
	Addresses:       []string{"127.0.0.1:9001", "[::1]:9002"},
	EventLoops:      4,
	ReusePort:       true,
	SocketRecvBuffer: 8 << 20,
	SocketSendBuffer: 8 << 20,
	MaxDatagramSize: 1452,
}, breeze.DatagramHandlerFunc(func(
	src netip.AddrPort,
	payload []byte,
	reply breeze.UDPSender,
) {
	// Valid only during this callback. Copy before using it elsewhere.
	_ = reply.SendTo(src, payload)
}))

if err != nil {
	log.Fatal(err)
}
log.Fatal(server.Run()) // blocking
```

`payload` aliases GnetPlus's event-loop receive buffer. It is valid only for the duration of `OnDatagram`; a handler that retains or batches work must copy it. `UDPSender` is independent of that per-datagram GnetPlus connection: Breeze duplicates the bound listener descriptors and sends through a concurrent-safe Go packet socket. It remains usable after the callback returns and until `Stop`.

Optional interfaces are `UDPBootHandler`, `UDPTickHandler`, and `UDPShutdownHandler`. `SourceLimiter` runs before the application handler. `NewSourceTokenBucket` provides an optional per-source implementation. `PoisonBuffers` clears the receive slice after a callback returns so retained use fails visibly in debug builds rather than silently seeing a later packet.

GnetPlus currently forces `SO_REUSEPORT` for every UDP engine and disables edge-triggered I/O for UDP. Breeze passes `ReusePort` through but cannot disable that engine behavior. The socket-buffer values are requests to the kernel and are reported through diagnostics as configured values, not as a guarantee.

Counters are available from `Stats()` and the `udp` diagnostic: received/sent datagrams and bytes, limiter drops, oversize datagrams, send errors, and handler panics.

## Raw TCP

```go
framer, err := breeze.NewLengthPrefixFramer(binary.BigEndian, 4)
if err != nil {
	log.Fatal(err)
}

server, err := breeze.NewTCPServer(breeze.TCPConfig{
	Addresses:       []string{"127.0.0.1:9003"},
	EventLoops:      4,
	MaxFrameSize:    1 << 20,
	MaxPendingBytes: 8 << 20,
	IdleTimeout:     2 * time.Minute,
	HandshakeTimeout: 10 * time.Second,
}, framer, protocol)
```

A protocol implements:

```go
type TCPProtocol interface {
	OnOpen(*breeze.TCPConn) error
	OnFrame(*breeze.TCPConn, []byte) error
	OnClose(*breeze.TCPConn, error)
}
```

`VarintFramer` and `AppendLengthPrefix` are available. A custom `Framer` receives the configured maximum frame size. A returned payload is only valid while `OnFrame` is running unless the implementation copies it.

Inline mode (the default) runs `OnFrame` on its event loop. Disabling inline execution with `SetInlineExecution(false)` and supplying a non-blocking `SetPool` runs frames on workers. One frame per connection is in flight, preserving order; later bytes remain bounded by `MaxPendingBytes`. `TCPConn.Send` copies its payload before asynchronous queueing, so it is safe from another goroutine and the caller may reuse the input buffer immediately. When a handler has already built a response solely for one write, `TCPConn.SendOwned` transfers ownership of that fresh buffer instead and avoids the copy; the caller must not mutate or reuse it afterwards.

For pipelined protocols, `TCPConn.SendOnLoop` can avoid the asynchronous write queue and allow gnetplus to coalesce replies. Use it only synchronously in `OnOpen` or an inline `OnFrame` callback, never in a worker or another goroutine. The payload is reusable when the call returns. See [the A/B results](performance-ab.md) for the throughput trade-off.

Idle and handshake timeouts are enforced by `OnTick`. A connection with an off-loop frame running is not closed by the idle sweep. Graceful `Stop` refuses new work, waits for frames and queued writes while its context allows, then stops the engine.

## Shared lifecycle

UDP and TCP servers can be attached to the HTTP server before either starts:

```go
app.AttachTransport(udpServer)
app.AttachTransport(tcpServer)
app.AttachTransport(rpcServer)

go app.Run(port, true)
// ...
err := app.Stop(ctx)
```

`AttachTransport` does not start a server. `Breeze.Stop` stops attached transports first, then performs its existing HTTP drain and engine shutdown. A transport that never ran is ignored; other failures are joined into Breeze's result. Each server's `Run` remains explicit and blocking.

## Measurements

The PRE02 comparison used one real loopback round trip per operation on Linux/amd64 (`Core i5-11400F`, Go 1.27.4), `benchtime=200ms`, and `count=10` repetitions. Startup logs were suppressed with `GNET_LOGGING_LEVEL=2`; benchmark code and timed paths were unchanged. These are end-to-end elapsed times, not kernel CPU cycles, and idle loop time is not counted as CPU use.

Final `benchstat` results:

| Comparison | Latency | Allocations |
|---|---:|---:|
| UDP `net.UDPConn` baseline | 4.986 µs ± 1% | 2/op, 52 B/op |
| UDP Breeze | 10.26 µs ± 4% | 5/op, 496 B/op |
| TCP WebSocket binary | 12.32 µs ± 4% | 5/op, 176 B/op |
| TCP raw host | 12.28 µs ± 7% | 3/op, 96 B/op |

The raw TCP optimization A/B reduced memory from 184 B/op to 96 B/op (-47.83%, p=0.000) and allocations from 5/op to 3/op (-40%, p=0.000). Its latency change was not statistically significant (p=0.631), so the claim is an allocation reduction, not a proven latency speedup.

A Unix `sendto` UDP sender was also benchmarked before and after. It regressed latency by 7.21% (p=0.000) and added one allocation per operation, so it was rejected. The portable `net.UDPConn` sender remains, while the immutable sender-table lookup avoids an `RWMutex` on every datagram.

The UDP implementation remains measurably slower and more allocation-heavy than the plain standard-library baseline in this loopback comparison. Neither comparison includes production network conditions.
