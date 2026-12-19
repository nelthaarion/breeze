# perf/tlsbench — native TLS against plaintext and against edge termination

Real sockets, separate processes, one machine. Three ways of serving the same Breeze app:

| mode | processes | what the client talks to |
|---|---|---|
| `plain` | Breeze | plaintext HTTP/1.1 |
| `native` | Breeze with `SetTLS` | TLS terminated on Breeze's event loops |
| `edge` | a TLS proxy + Breeze (plaintext) | TLS terminated by the proxy, relayed over a second TCP connection |

The edge proxy is this binary's `proxy` command: `crypto/tls` with the same parameters Breeze uses
(AEAD-only TLS 1.2 suites, Go's default groups, ALPN `http/1.1`, full-size records), two goroutines
per connection relaying with `io.Copy` — the shape of stunnel or of a load balancer in TCP mode. It
is **not** nginx, HAProxy or Envoy; a C terminator using epoll on Linux will cost a different amount.

## Commands

    cd perf && go build -o tlsbench.exe ./tlsbench
    tlsbench ab  -scenario keepalive -conns 64 -rounds 10 -out results/c64
    tlsbench ab  -scenario keepalive -conns 1  -rounds 10 -out results/c1
    tlsbench ab  -scenario bulk      -conns 16 -rounds 10 -out results/bulk
    tlsbench ab  -scenario handshake -conns 16 -rounds 10 -cert ecdsa -out results/hs
    tlsbench ab  -scenario handshake -conns 16 -rounds 10 -cert rsa -modes native,edge -out results/hs
    tlsbench ab  -scenario resume    -conns 16 -rounds 10 -modes native,edge -out results/hs
    tlsbench mem -conns 2000 -out results/mem

    benchstat -col mode results/c64/*.txt

Scenarios: `keepalive` (GET /hello, 12-byte body, persistent connections, closed loop), `bulk`
(GET /bulk, 64 KiB body), `handshake` (a new connection, full handshake and one request per
iteration), `resume` (the same with a per-worker session cache, so TLS 1.3 PSK resumption).

`ab` starts every mode's processes at once, pins them to `-server-cpus` (default `0xF0`) and itself to
`-client-cpus` (default `0xF00`), then runs `-rounds` rounds; each round runs every mode once
(`-warmup` unmeasured, then `-dur` measured) in a rotating order, so slow drift of the machine
affects all modes alike. Each run is one line in the Go benchmark format, per mode file.

## What the columns mean

* `req/s`, `p50-µs`, `p99-µs`, `p99.9-µs`: completed requests per second and the latency of one
  request (for `handshake`/`resume`: connect + handshake + request), measured by the client with
  `QueryPerformanceCounter` on Windows (time.Now's monotonic reading advances in ~0.5 ms steps there).
* `srv-cpu-µs/op` = `srv-user-µs/op` + `srv-kernel-µs/op`: **CPU time** charged to the server
  processes (both, for `edge`) in user and in kernel mode during the measured window, divided by the
  requests completed in it — from `GetProcessTimes` on Windows, `/proc/<pid>/stat` on Linux. It is not
  the wall time spent in system calls, and time a thread was blocked or idle is not in it. Kernel mode
  includes the cost of parking and waking threads, which grows when threads go idle more often.
* `srv-cycles/op`: processor cycles of the server processes per request (`QueryProcessCycleTime`).
* `srv-cores`, `cli-cores`: CPU time divided by wall time — the average number of cores busy. A value
  near the number of pinned cores means that side was the bottleneck.

## `mem`

Opens `-conns` connections in three states and reports, per connection, the change in the server's
Go heap and stacks (its own `runtime.MemStats` after a forced GC, `GET /_stats?gc=1`) and in its
private bytes and working set (the OS), against the same server with none of them open:
established and idle (handshake done, one request served), connected but silent (no byte sent), and
stalled after a ClientHello (native and edge: the TLS side waits for a Finished that never comes).

## Platform notes

Only Windows (gnet's Windows backend, synchronous writes, a reader goroutine per connection) has been
measured with this harness so far. The Linux code path compiles but has not been run.
