# WebSocket

Breeze's WebSocket support is in the root package: `app.WebSocket`, `app.WebSocketWithOptions`,
`breeze.DialWS`, `*breeze.WSConn` and `*breeze.WSHub`. It implements RFC 6455 (the protocol) and
RFC 7692 (`permessage-deflate`), and runs on the same event loops as the HTTP server — an
upgraded connection carries no HTTP overhead, and a server with no WebSocket endpoint never probes
for one.

- [Quick start](#quick-start)
- [What a handler is promised](#what-a-handler-is-promised)
- [Options](#options)
- [Inline execution](#inline-execution)
- [Closing](#closing)
- [Compression](#compression)
- [Heartbeat and idle connections](#heartbeat-and-idle-connections)
- [Security](#security)
- [Hub, topics and prepared messages](#hub-topics-and-prepared-messages)
- [Shutdown and diagnostics](#shutdown-and-diagnostics)
- [Dialling out](#dialling-out)
- [Behaviour reference](#behaviour-reference)
- [Changes from earlier versions](#changes-from-earlier-versions)

## Quick start

```go
app := breeze.New(breeze.NewRouter(), breeze.NewEventLoopWorkerPool(runtime.NumCPU()))

app.WebSocket("/ws", &breeze.WSHandlerFunc{
	Connect: func(c *breeze.WSConn) { c.SendText("welcome") },
	Message: func(c *breeze.WSConn, op byte, payload []byte) {
		app.Hub().BroadcastExcept(op, payload, c) // everyone but the sender
	},
	Close: func(c *breeze.WSConn, code uint16, reason string) {},
})
```

`app.WebSocket(path, handler)` returns the shared `*WSHub`. Inside a callback, `app.Hub()`
returns that same hub. Before the first WebSocket route is registered, `app.Hub()` returns `nil`.

A handler is either a struct that implements `WSHandler` (`OnConnect`, `OnMessage`, `OnClose`)
or a `*WSHandlerFunc` with the callbacks you care about; a nil callback is skipped.

## What a handler is promised

For one connection, callbacks are made **one at a time and in this order**: `OnConnect`, then every
`OnMessage` in the order the peer sent them, then `OnClose`. Two connections are handled
concurrently. This holds however many workers the pool has and however slow a callback is: a peer
that speaks the moment it reads the `101` does not get its first message handled while `OnConnect`
is still running, and anything `OnConnect` sends follows the handshake on the wire.

- `payload` passed to `OnMessage` is the handler's to keep; it is not reused.
- A panic in a callback is recovered and logged; the connection carries on.
- `OnClose` runs exactly once, after every message already delivered.
- The pool worker running a callback is held until it returns, so a callback that blocks forever
  holds a worker forever.

Optionally implement `WSPingHandler` (`OnPing`) and `WSPongHandler` (`OnPong`) — or set
`WSHandlerFunc.Ping` / `.Pong` — to see control frames. They arrive on the same ordered queue.
The automatic `Pong` reply is sent at once whether or not you do.

### The connection

| Method | |
|---|---|
| `Send(op, payload)` | `WsOpText` or `WsOpBinary`; a ping/pong opcode sends that control frame. Any other opcode returns `ErrWSBadOpcode`. The payload is copied. |
| `SendText`, `SendBinary`, `SendJSON(v)` | conveniences |
| `SendPrepared(pm)` | send a message encoded once, see [Prepared messages](#hub-topics-and-prepared-messages) |
| `Ping(payload)`, `Pong(payload)` | control frames, at most 125 bytes |
| `Close(code, reason)` | start the closing handshake, see [Closing](#closing) |
| `Terminate()` | drop the connection with no handshake |
| `IsClosed()` | closed or closing |
| `ID()` | process-unique number, from 1, for logs and map keys |
| `SetUserData(v)` / `UserData()` | one application value per connection, safe from any goroutine |
| `Subprotocol()` | the negotiated subprotocol |
| `RemoteAddr()` | the peer's address, valid after the connection closes too |
| `BufferedAmount()` | bytes accepted for sending and not yet taken by the network (needs `MaxBufferedAmount`) |
| `Subscribe(topic)`, `Unsubscribe(topic)`, `Topics()` | see [Topics](#hub-topics-and-prepared-messages) |

`Send` and the rest are safe from any goroutine. A send on a closed or closing connection returns
`ErrWSConnClosed`.

## Inline execution

`WebSocket` and `WebSocketWithGuard` retain queued dispatch. Inline mode is explicitly per route:

```go
app.WebSocketInline("/fast", handler)
app.WebSocketInlineWithGuard("/private", guard, handler)
app.WebSocketWithOptions("/events", handler, breeze.WSOptions{
	Inline: true, HandlerBudget: 200 * time.Microsecond,
})
```

Inline callbacks run on the connection's gnet event loop, with no worker-pool hop. `SetInlineExecution` controls HTTP and does not select this mode. Guards and `OnUpgrade` still run on a worker. Close events originating elsewhere are returned to the connection's loop with `Wake`; callback ordering, panic containment, and Stop's inflight accounting are the same in both modes.

**Inline callbacks must never block.** Do not wait for I/O, a channel, a lock, a database, or another goroutine, and do not call `runtime.Gosched`: one blocked callback stalls every connection on that loop. Stay within `HandlerBudget`. The budget only adds slow-callback count and maximum-duration diagnostics; it cannot interrupt Go code. Inbound decompression and UTF-8 checks also run inline, so queued mode is preferable for expensive compressed messages.

Payload ownership is unchanged: a callback may retain it. There is no zero-copy payload mode. Public sends remain concurrency-safe `AsyncWrite` calls. Only automatic protocol responses written by the event loop itself can use direct `Conn.Write`, only on Unix, and only when no earlier AsyncWrite is pending; Windows and the pending-write case use the asynchronous fallback.

## Options

`app.WebSocketWithOptions(path, handler, breeze.WSOptions{...})`. The zero value is exactly what
`app.WebSocket` has always done; every field is off, or at its previous behaviour, until set. An
invalid value panics at registration, the way `http.Handle` does for a bad pattern.

| Field | Default | |
|---|---|---|
| `Inline bool` | false | run callbacks on the connection's event loop; see the mandatory non-blocking contract above |
| `HandlerBudget time.Duration` | 0 (off) | report inline callbacks slower than this budget; detection only, not cancellation |
| `Guard func(*Context) bool` | none | runs before the upgrade with the request in hand; `false` → `401` |
| `OnUpgrade func(*Context, *WSConn)` | none | runs once the handshake is accepted: read the query, a cookie or a header here and keep what you need with `SetUserData`. Runs on a worker, so it may block. Must not close the connection — use `Guard` to refuse |
| `CheckOrigin func(*Context) bool` | none | `false` → `403`. `breeze.WSSameOrigin` accepts pages served from this host |
| `AllowedOrigins []string` | none | the declarative form of `CheckOrigin`: exact origins (`https://app.example.com`), host patterns (`*.example.com`, `localhost:3000`) or `*`. A request with no `Origin` header (not a browser) is let through |
| `Subprotocols []string` | none | in order of preference; the first the client also offered is selected |
| `MaxMessageSize int` | 4 MiB | largest message after reassembly **and** decompression; more → close `1009` |
| `MaxFragmentSize int` | `MaxMessageSize` | largest individual incoming frame; complete messages still obey `MaxMessageSize` |
| `MaxCompressionRatio int` | 0 (unlimited) | largest inflated/compressed byte ratio per message; at least 1 when set; violations → `1009` |
| `MaxConnections int` | 0 (unlimited) | per-route active connection cap; excess upgrades → HTTP `503` |
| `MaxConnectionsPerIP int` | 0 (unlimited) | per-route cap by remote TCP IP, not a spoofable forwarding header |
| `MaxTopicsPerConnection int` | 0 (unlimited) | maximum distinct subscriptions per connection; `Subscribe` returns false |
| `MaxTopicSubscribers int` | 0 (unlimited) | maximum subscribers in one topic on that route; `Subscribe` returns false |
| `AllowInvalidUTF8 bool` | false | turn off the UTF-8 check on text messages |
| `EnableCompression bool` | false | offer `permessage-deflate` |
| `CompressionLevel int` | `flate.DefaultCompression` | `-2`…`9`; `flate.BestSpeed` is the usual choice for a busy server |
| `CompressionThreshold int` | 0 | smallest message that is compressed; 128–512 is typical |
| `PingInterval time.Duration` | 0 (none) | ping a connection that has been silent this long |
| `IdleTimeout time.Duration` | 0 (never) | close a connection that has sent nothing for this long, with `1001` |
| `CloseTimeout time.Duration` | 5 s | how long a closing handshake waits for the peer's Close |
| `MaxBufferedAmount int` | 0 (unlimited) | most bytes held for a peer that is not reading |
| `OutboundPolicy` | `WSOutboundClose1008` | at the limit: close `1008`, close `1013`, or drop only the new frame |

Two settings are limits you should choose deliberately. `MaxMessageSize` already had a value
(4 MiB); `MaxBufferedAmount` is unlimited until you set it, and a server that broadcasts to
untrusted clients should set it.

## Closing

RFC 6455 §7 is a handshake: the side that closes sends a Close frame, the other answers with its
own, and the server closes the TCP connection. Breeze does it properly on the accepting side:

- **The peer closes.** The Close frame is echoed (code and reason), the socket is closed, and
  `OnClose` gets the peer's code. A Close with no status reports `1000`.
- **You close** (`conn.Close(code, reason)`). The frame is sent and the socket is **left open** until
  the peer's Close arrives or `CloseTimeout` passes, so the peer can read the frame and answer it.
  Closing the socket straight after writing, which is what this used to do, can reset the
  connection under a peer that is still sending, and a reset can discard the Close frame before
  the peer reads it. While a close is pending, data from the peer is discarded and sends return
  `ErrWSConnClosed`. `OnClose` gets **the code you asked for** (`1006` is reserved for "no Close frame
  at all"); if the peer answered with a different code, yours still wins, since it is why the
  connection ended.
- **Protocol errors** close with `1002` (framing, reserved bits and opcodes, control-frame rules,
  invalid Close payloads), `1007` (text that is not UTF-8, a compressed message that does not
  inflate) or `1009` (a message over `MaxMessageSize`, decided from the frame header alone, before
  the payload is read). Nothing the peer sent after the violation is delivered.
- **`Terminate()`** sends nothing and closes at once; it also cuts short a pending close.
- **`Close(0, "")` and `Close(1005, "")`** send a Close frame with no status (1005 may never be
  sent). Any other invalid code becomes `1002`, and a reason is cut to what fits a control frame
  at a rune boundary.

`OnClose` therefore reports: the peer's code if the peer closed first, your code if you did, `1006`
if the socket just went away.

## Compression

`EnableCompression: true` offers `permessage-deflate` to clients that ask for it. It is negotiated
**without context takeover in either direction**: each message is compressed on its own. Keeping the
LZ77 window between messages compresses repetitive small messages better, but it makes every
connection own a compressor of about a megabyte for its whole life; at ten thousand connections
that is ten gigabytes spent on saving bandwidth. Per-message compression lets a handful of pooled
compressors serve every connection, and it is what makes one compressed frame reusable for a whole
broadcast. Browsers, `gorilla/websocket` and `coder/websocket` all accept this.

- An offer with `server_max_window_bits` below 15 is declined (`compress/flate` cannot promise a
  smaller window); the next offer, if any, is tried.
- Messages smaller than `CompressionThreshold`, empty, or that do not actually get smaller are sent
  plain: compression is chosen per message.
- `MaxMessageSize` bounds the **decompressed** size and is enforced while decoding, so a few
  kilobytes that expand to gigabytes are refused (`1009`) before they are built.
- `MaxCompressionRatio` optionally adds an independent inflated/compressed ratio cap; zero leaves
  only the byte limit. `MaxFragmentSize` independently caps each compressed or plain input frame.
- Decompression runs on a pool worker in queued mode and on the connection's event loop in inline mode.
- A compressed text message is UTF-8 checked after it is inflated.

## Heartbeat and idle connections

`PingInterval` and `IdleTimeout` are evaluated once per **engine tick** (one second unless
`EngineConfig.TickInterval` says otherwise), and any inbound frame — data, Ping or Pong — counts as
life. A peer that answers pings is never idle. Because the check is only as fresh as the last tick,
one tick of slack is added to `IdleTimeout`; choose values several ticks long. Nothing runs on a
server where no endpoint set either option.

## Security

- **Cross-site WebSocket hijacking.** Browsers apply CORS to `fetch` and XHR and to no WebSocket
  handshake, so a CORS middleware does not protect an endpoint: any page on any site can open a
  connection to it carrying the visitor's cookies. If an endpoint authenticates by cookie, set
  `CheckOrigin` or `AllowedOrigins`. The default — no check — is unchanged.
- **Message size** is bounded by `MaxMessageSize`, on the frame header, on the reassembled message
  and on the inflated message.
- **UTF-8** is checked on every text message, and on each fragment as it arrives, so a fragment that
  can never become valid fails the connection at once instead of after the rest has been buffered.
- **Slow consumers.** `MaxBufferedAmount` bounds what the server holds for a peer that does not
  read. `WSOutboundClose1008` retains the historical close; `WSOutboundClose1013` closes with
  overload, and `WSOutboundDrop` returns `ErrWSOutboundDropped` without closing. Close policies
  return `ErrWSSlowConsumer`. No policy waits for the peer.
- A server never masks, a client must (and the server enforces it); masking keys come from
  `crypto/rand`.

## Hub, topics and prepared messages

`*WSHub` is shared by every WebSocket route of an app. Its registry has 32 independently locked
shards keyed by stable connection ID. `Count()` is an atomic O(1) read and `Lookup(id)` visits one
shard. Mutations invalidate a versioned immutable fan-out snapshot; mutation-free broadcasts reuse
it. `Connections()` still returns a caller-owned slice.

```go
hub.Broadcast(breeze.WsOpText, msg)            // everyone
hub.BroadcastExcept(op, msg, sender)
hub.BroadcastFilter(op, msg, func(c *breeze.WSConn) bool { return c.UserData() == "admin" })
hub.Each(func(c *breeze.WSConn) bool { ...; return true })   // works on a snapshot
hub.Connections(); hub.Count(); hub.CloseAll(1001, "restarting")
```

A broadcast encodes (and, if any recipient negotiated it, compresses) the message **once** and
queues the same bytes on every connection's event loop. Queuing never waits for the peer, and no
goroutine or worker is spent per recipient.

**Topics** (rooms) are a subscription set per name:

```go
Connect: func(c *breeze.WSConn) { c.Subscribe("room:" + roomOf(c)) },
Message: func(c *breeze.WSConn, op byte, p []byte) {
	hub.PublishExcept("room:"+roomOf(c), op, p, c)
},
```

`Publish`, `PublishExcept`, `PublishPrepared`, `Subscribers(topic)`, `Topics()`. `BroadcastTo` and
`BroadcastToExcept` are the room-oriented aliases. A closing connection leaves all its topics by
itself, and a topic with no subscribers is removed. `MaxTopicsPerConnection` and
`MaxTopicSubscribers` reject excess subscriptions with `false`; zero is unlimited.

**Prepared messages** make the encoding explicit when you send the same message more than once:

```go
pm, _ := breeze.NewWSPreparedMessage(breeze.WsOpText, payload)
hub.BroadcastPrepared(pm)
conn.SendPrepared(pm)
```

## Shutdown and diagnostics

`app.Stop(ctx)` immediately refuses new connections, sends every WebSocket peer Close `1001` (going away), queues `OnClose` after the last ordered message, and waits for callback inflight accounting until the context expires. It then stops the listener and remaining sockets. The caller still owns and must separately shut down `app.Pool`.

The `websocket` diagnostic reports live connections and per-route configuration/activity, including inline slow callbacks, handler panics, outbound drops/closes, topic and admission rejections, inflate-limit rejections, pings, idle closes, negotiated compression/subprotocols, protocol errors, oversized messages, and graceful drains. Durations are nanoseconds. Counters are process-local operational observations, not kernel CPU-cycle measurements.

## Dialling out

`breeze.DialWS(url, breeze.WSClientConfig{...})` returns the same `*WSConn`. It verifies
`Sec-WebSocket-Accept`, masks every frame, supports `wss://`, answers pings, and fails the
connection the way the RFC says — with a Close frame and the right code — on a text message that is
not UTF-8 (`1007`), a violation (`1002`) or an oversized message (`1009`). One goroutine per dialled
connection; it is meant for tens or hundreds of peers.

| Field | |
|---|---|
| `Subprotocols []string` | offered in the handshake; the peer's choice is `conn.Subprotocol()` |
| `EnableCompression bool`, `CompressionLevel`, `CompressionThreshold` | offer `permessage-deflate`; a peer that accepts it without `server_no_context_takeover` fails the handshake |
| `AllowInvalidUTF8 bool` | turn off the UTF-8 check on incoming text |
| `MaxPayload int` | largest incoming message (after decompression) |
| `DisableAutoPong bool`, `HandshakeTimeout`, `Header`, `TLSConfig`, … | as before |

## Behaviour reference

| | |
|---|---|
| Handshake | `GET`, `Upgrade: websocket`, `Connection: Upgrade`, version 13, a 16-byte base64 key; otherwise `400`/`405`/`426` |
| Frames | every length encoding; client frames must be masked; RSV bits and reserved opcodes are errors; control frames ≤ 125 bytes and never fragmented |
| Fragmentation | `MaxFragmentSize` caps each frame; reassembly is capped by `MaxMessageSize`; control frames may interleave; a new data frame inside a fragmented message is `1002` |
| Close codes accepted | 1000–1003, 1007–1014, 3000–4999; others → `1002` |
| Close codes defined | `WsCloseNormalClosure` … `WsCloseBadGateway` (1000–1014) |
| Extensions | `permessage-deflate` (no context takeover) |

The behaviours above are covered by tests that drive the server with a hand-written client, so
they run in `go test` with nothing to install: `websocket_conformance_test.go`,
`websocket_deflate_test.go`, `websocket_options_test.go`, `websocket_hub_test.go`,
`websocket_client_conformance_test.go`, and fuzz targets in `websocket_frame_test.go`. Inline and
queued ordering/shutdown tests are in `websocket_inline_test.go`; shard, limit, and ratio tests are
in `websocket_v2_test.go`. Fan-out benchmarks use a no-op transport and measure hub CPU/allocation,
not network throughput; echo and Ping/Pong benchmarks use real loopback sockets.

## Changes from earlier versions

These are the behaviour changes an upgrade can notice.

- **A fragmented message no longer breaks the connection.** The next data message after any
  fragmented one used to fail it with `1002`.
- **The Close echo is delivered.** A peer that closed (or provoked a close) used to see the
  connection drop with no Close frame, and reported `1006`.
- **`Close()` waits for the peer** (up to `CloseTimeout`) instead of closing the socket at once, and
  `OnClose` reports the code passed to `Close` instead of `1006`.
- **Text messages are validated as UTF-8** (`1007`). `WSOptions.AllowInvalidUTF8` restores the old
  behaviour.
- **Oversized messages close with `1009`**, not `1002`.
- **`OnConnect` is delivered through the ordered queue**, so it can no longer overlap `OnMessage`.
- **`Send` rejects opcodes other than text, binary, ping and pong** (`ErrWSBadOpcode`); `Close(0, …)`
  sends an empty Close frame instead of `1002`.
- **`Hub.Broadcast` no longer goes through the worker pool**: it queues directly. It cannot be
  dropped by a full pool or deadlock a pool whose workers are all inside broadcasting handlers.
- `WSConn.RemoteAddr()` returns the address captured at the upgrade; it used to read the live one,
  which is a data race against the connection closing and panics in `OnClose`.
