# `cmd/transport-example`

One Breeze process with three listeners:

- HTTP: `/` instructions and `/healthz`
- UDP: echo, with an optional per-source token bucket
- TCP: two-byte big-endian length-prefixed frame echo

## Run

```bash
go run ./cmd/transport-example
```

Defaults:

```text
HTTP 127.0.0.1:3000
UDP  127.0.0.1:9001
TCP  127.0.0.1:9002
```

Useful options:

```bash
go run ./cmd/transport-example \
  -http 127.0.0.1:3000 \
  -udp 127.0.0.1:9001 \
  -tcp 127.0.0.1:9002 \
  -loops 2 \
  -tcp-blocking
```

`-tcp-blocking` runs `OnFrame` on the shared worker pool instead of the event loop. One frame per TCP connection remains in flight, preserving order.

The optional UDP limiter is configured with `-udp-rate` and `-udp-burst`:

```bash
go run ./cmd/transport-example -udp-rate 100 -udp-burst 20
```

## Try it

HTTP:

```bash
curl http://127.0.0.1:3000/healthz
```

UDP:

```bash
printf hello | nc -u -w1 127.0.0.1 9001
```

TCP frames are length-prefixed, so raw text alone is not enough:

```bash
printf '\x00\x05hello' | nc -N 127.0.0.1 9002
```

The server replies with the same two-byte prefix and payload.

## Lifecycle

UDP and TCP are attached with `Breeze.AttachTransport`. SIGINT or SIGTERM calls `Breeze.Stop`, which stops the attached transports before draining HTTP. The worker pool is shut down afterward.

Payload ownership is documented in [`../../docs/transport-servers.md`](../../docs/transport-servers.md): UDP payload is valid only during its callback, while the UDP reply remains usable afterward. TCP `Send` copies its payload before asynchronous queueing.
