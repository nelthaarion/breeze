# Breeze realtime WebSocket report — S1, S2, and S3

Execution date: 2026-12-17. Base: `main` at `37223297979f27312e79c18ca1fa6eac8dd83df6`.

## Result

- **VERIFIED FROM SOURCE** — All three slices are implemented directly in the working tree: inline registration and its guard (`websocket_engine.go:579-589`), the sharded hub and versioned snapshots (`websocket.go:919-1075`), and protocol/admission policies (`websocket_options.go:29-170`).
- **MEASURED** — `go test ./...` completed with exit status zero, and the complete root package passed under the race detector (`docs/websocket-evidence/all-test-exit.txt:1`, `docs/websocket-evidence/root-race.txt:1`).
- **VERIFIED FROM SOURCE** — Queued dispatch remains the default. Inline dispatch is enabled only per route by `WSOptions.Inline`, `WebSocketInline`, or `WebSocketInlineWithGuard` (`websocket_options.go:43-58`, `websocket_engine.go:579-589`).

## Audit of the supplied facts

- **VERIFIED FROM SOURCE** — The baseline used a per-connection ordered queue, worker-pool drains, and a goroutine fallback (`docs/websocket-evidence/breeze-before/websocket_engine.go:291-385`). WebSocket delivery was independent of the HTTP inline switch (`docs/websocket-evidence/breeze-before/websocket_engine.go:995-1009`, `docs/websocket-evidence/breeze-before/breeze.go:115-164`).
- **VERIFIED FROM SOURCE** — Baseline `WSConn.Send` encoded a data frame and called `write`, which used `AsyncWrite` (`docs/websocket-evidence/breeze-before/websocket.go:523-593`).
- **VERIFIED FROM SOURCE** — The baseline registry used one `RWMutex` and one map, not shards (`docs/websocket-evidence/breeze-before/websocket.go:844-877`).
- **VERIFIED FROM SOURCE** — Some supplied facts were stale: encode-once prepared messages and fan-out without a per-client closure or pool hop already existed (`docs/websocket-evidence/breeze-before/websocket.go:754-842`, `docs/websocket-evidence/breeze-before/websocket.go:925-983`). This work adds sharding and versioned fan-out snapshots instead of claiming those existing features as new (`websocket.go:919-1075`).
- **VERIFIED FROM SOURCE** — Topics, close cleanup, stable connection IDs, user data, buffered-byte limits, and permessage-deflate also existed (`docs/websocket-evidence/breeze-before/websocket.go:416-514`, `docs/websocket-evidence/breeze-before/websocket.go:1011-1168`, `docs/websocket-evidence/breeze-before/websocket_deflate.go:1-399`). This work extends them with limits, policies, and diagnostics.

## S1 — Inline execution

- **VERIFIED FROM SOURCE** — Inline callbacks drain on the owning gnet event loop. Connect/close events originating elsewhere return to that loop through `Wake`; queued drains retain `SubmitErr` and the goroutine fallback (`websocket_engine.go:295-386`, `websocket_engine.go:1113-1124`).
- **VERIFIED FROM SOURCE** — Inflight accounting is acquired before dispatch and released with defer, while close uses the same ordered queue as messages (`websocket_engine.go:266-287`, `websocket_engine.go:330-341`, `websocket_engine.go:393-424`, `websocket_engine.go:1141-1167`).
- **VERIFIED FROM SOURCE** — Public sends retain concurrency-safe `AsyncWrite`. Direct Pong writes are restricted to Unix, the owning event loop, and `pendingWrites==0`; pending writes and Windows use the asynchronous fallback (`websocket.go:598-666`). gnetplus documents `Write` as non-concurrent (`gnetplus/v2@v2.5.2/gnet.go:205-227`) and its Windows backend uses blocking `net.Conn.Write` (`gnetplus/v2@v2.5.2/connection_windows.go:362-380`).
- **VERIFIED FROM SOURCE** — The non-blocking handler contract, `HandlerBudget`, payload ownership, and direct-write restrictions are documented (`docs/websocket.md:80-96`). No zero-copy variant was introduced; input payloads remain private copies (`websocket.go:269-283`).
- **MEASURED** — Tests prove FIFO/close ordering and panic containment in both modes. They also prove inline traffic creates no post-upgrade pool submissions while queued traffic still uses the pool (`websocket_inline_test.go:51-137`). Stop accounting, slow-handler diagnostics, wire ordering, and the inline guard have live tests (`websocket_inline_test.go:139-237`).

## S2 — Hub v2 and backpressure

- **VERIFIED FROM SOURCE** — The registry has 32 ID-keyed shards. `Count` is an atomic O(1) read and `Lookup` visits one shard (`websocket.go:919-986`, `websocket.go:1191-1204`). Register/unregister are idempotent (`websocket.go:999-1038`).
- **VERIFIED FROM SOURCE** — Fan-out snapshots are immutable and versioned. Mutation invalidates and releases the cache, rebuilds are serialized by `targetMu`, and `Connections` returns a private copy (`websocket.go:1040-1096`, `websocket_v2_test.go:9-32`).
- **VERIFIED FROM SOURCE** — Topics support `Publish`, `BroadcastTo`, and Except variants, per-connection/topic limits, and close cleanup (`websocket.go:1231-1321`, `websocket.go:1340-1362`).
- **VERIFIED FROM SOURCE** — Outbound policies are close 1008, close 1013, and drop; the zero value preserves close 1008 (`websocket_options.go:29-39`, `websocket_options.go:162-169`). Errors, close behavior, and counters are implemented in `websocket.go:578-643`.
- **MEASURED** — Lookup/count, topic limits, drop, close 1013, and admission-slot release have live tests (`websocket_v2_test.go:9-145`). Existing subscription/close storms and send-versus-close tests also passed under race (`websocket_hub_test.go:327-432`, `docs/websocket-evidence/root-race.txt:1`).

## S3 — Protocol and operations

- **VERIFIED FROM SOURCE** — `MaxCompressionRatio` bounds inflater output independently of `MaxMessageSize`, with overflow-safe limit calculation (`websocket_deflate.go:346-354`, `websocket_engine.go:485-511`). `MaxFragmentSize` is enforced by the frame parser (`websocket_engine.go:864-879`, `websocket_options.go:97-120`).
- **VERIFIED FROM SOURCE** — Route and per-IP admission uses the TCP peer address, rejects excess upgrades with HTTP 503, and releases each slot exactly once (`websocket_options.go:289-330`, `websocket_engine.go:694-716`, `websocket_engine.go:1150-1156`).
- **VERIFIED FROM SOURCE** — Heartbeat, subprotocols, close-code validation, no-context-takeover deflate, stable IDs, and user data remain supported (`websocket_options.go:90-160`, `websocket.go:487-514`, `websocket.go:726-736`, `websocket_deflate.go:39-50`). Stop refuses new work, sends Close 1001, and waits for inflight callbacks (`shutdown.go:220-241`, `shutdown.go:292-359`, `shutdown.go:427-485`).
- **VERIFIED FROM SOURCE** — Diagnostics expose route state and counters for slow/panicking handlers, outbound policies, topic/admission limits, inflate rejection, heartbeat, compression/subprotocols, protocol errors, and graceful drains (`diag.go:349-400`).
- **MEASURED** — Compression-ratio bombs close with 1009 without message delivery in both modes (`websocket_v2_test.go:161-182`). Fragment limits and route/IP slot reuse are also tested (`websocket_v2_test.go:109-157`).

## Test and build results

- **MEASURED** — `go test . -count=1`, `go test -race . -count=1`, and `go test ./... -count=1` passed (`docs/websocket-evidence/root-test.txt:1`, `docs/websocket-evidence/root-race.txt:1`, `docs/websocket-evidence/all-test-exit.txt:1`).
- **MEASURED** — `go vet .` passed and `windows/amd64` test compilation produced an executable (`docs/websocket-evidence/windows-compile.txt:1-3`). This is compilation evidence, not a Windows runtime test.
- **MEASURED** — Final runs used Go 1.27.4 on Linux/amd64 with an `11th Gen Intel Core i5-11400F @ 2.60GHz` (`docs/websocket-evidence/environment.txt:1-3`, `docs/websocket-evidence/hub-benchstat.txt:1-4`).

## Real A/B benchmarks

**MEASURED** — Every result below came from the same machine with before/after source, `-count=10`, and benchstat. Benchtime was 300 ms for hub and Pong, 200 ms for echo, and 1x for concurrent connections. Raw output and benchstat files are included under `docs/websocket-evidence/`.

```text
go test . -run '^$' -bench 'BenchmarkHub(Broadcast|Publish)$' -benchtime=300ms -count=10
go test . -run '^$' -bench '^BenchmarkWSEcho(Inline)?$' -benchtime=200ms -count=10
go test . -run '^$' -bench '^BenchmarkWSPong(Inline)?$' -benchtime=300ms -count=10
go test . -run '^$' -bench '^BenchmarkWSEchoConnections$' -benchtime=1x -count=10
```


### Hub

- **MEASURED** — Broadcast changed from `396.1ns` to `105.6ns` at 10 connections (`−73.35%`), from `19.898µs` to `4.560µs` at 1,000 (`−77.09%`), and from `188.65µs` to `54.06µs` at 10,000 (`−71.35%`) (`docs/websocket-evidence/hub-benchstat.txt:7-9`).
- **MEASURED** — Broadcast allocations fell from 3 to 2 per operation; B/op fell from 82,112 to 192 at 10,000 connections (`docs/websocket-evidence/hub-benchstat.txt:20-22`, `docs/websocket-evidence/hub-benchstat.txt:34-36`). The new 1/100-connection cases measured `65.57ns` and `685.6ns` (`docs/websocket-evidence/hub-benchstat.txt:14-15`).
- **MEASURED** — Publish showed no statistically significant time change at 1/100/1,000/10,000 subscribers and retained 3 allocations/op (`docs/websocket-evidence/hub-benchstat.txt:10-13`, `docs/websocket-evidence/hub-benchstat.txt:37-40`).
- **VERIFIED FROM SOURCE** — Hub benchmarks use `wsNopConn` and measure hub CPU/allocation work, not network throughput (`websocket_bench_test.go:26-31`, `websocket_fanout_bench_test.go:8-14`).

### Loopback echo

| Claim | Queued after → inline after | Evidence |
|---|---:|---|
| **MEASURED** — 32 B, depth 1 | `−17.30%` | `docs/websocket-evidence/inline-benchstat.txt:7` |
| **MEASURED** — 32 B, depth 64 | `−4.12%` | `docs/websocket-evidence/inline-benchstat.txt:8` |
| **MEASURED** — 1024 B, depth 1 | `−12.76%` | `docs/websocket-evidence/inline-benchstat.txt:9` |
| **MEASURED** — 1024 B, depth 64 | Not significant (`p=0.089`) | `docs/websocket-evidence/inline-benchstat.txt:10` |
| **MEASURED** — 65536 B, depth 1 | `−9.55%` | `docs/websocket-evidence/inline-benchstat.txt:11` |
| **MEASURED** — 65536 B, depth 64 | `+4.38%`: inline was slower | `docs/websocket-evidence/inline-benchstat.txt:12` |

- **MEASURED** — Queued before/after changed by `−5.00%`, `−4.78%`, `−4.48%`, and `−3.39%` in the four shared 32 B/1024 B cases; no queued timing regression appeared in this run (`docs/websocket-evidence/echo-benchstat.txt:7-10`).
- **MEASURED** — Automatic Pong time changed by `−6.65%` at depth 1 and `−89.92%` at depth 64, isolating the direct protocol-write path (`docs/websocket-evidence/pong-benchstat.txt:7-8`, `websocket_pong_bench_test.go:13-20`).

### 1/100/10,000 real connections

- **MEASURED** — Inline batch time was `−22.50%` at 100 connections and `−29.16%` at 10,000; the one-connection result was not statistically significant (`docs/websocket-evidence/connections-benchstat.txt:7-9`).
- **VERIFIED FROM SOURCE** — Connection setup/teardown is outside the timed region, and each `ns/op` is one batch of N 32-byte messages rather than single-message latency (`websocket_bench_test.go:96-99`, `websocket_bench_test.go:131-176`). Each mode and size has ten real runs (`docs/websocket-evidence/connections-bench.txt:5-64`).

## Limits and interpretation

- **VERIFIED FROM SOURCE** — `HandlerBudget` detects slow callbacks; it cannot interrupt them. Inline handlers must not block (`websocket_options.go:54-58`, `docs/websocket.md:91-95`).
- **NOT VERIFIED** — Windows runtime was not exercised; only compilation was tested. Direct write is deliberately disabled on Windows (`docs/websocket-evidence/windows-compile.txt:1-3`, `websocket.go:649-659`).
- **MEASURED** — `ns/op` is wall-clock elapsed time and `allocs/op` is Go runtime reporting. No numbers represent kernel CPU cycles, idle time, or syscall CPU use (`docs/websocket-evidence/hub-benchstat.txt:5-16`, `docs/websocket-evidence/inline-benchstat.txt:5-13`).
- **INFERRED** — The Broadcast improvement is consistent with removing snapshot allocation and repeated locking in mutation-free fan-out, but this benchmark does not isolate the individual contributions of sharding and caching (`websocket.go:999-1075`, `docs/websocket-evidence/hub-benchstat.txt:7-9`).
- **VERIFIED FROM SOURCE** — No zero-copy variant was introduced, so payload ownership is unchanged and no unmeasured ownership trade-off is claimed (`websocket.go:269-283`, `docs/websocket.md:95`). The full API and operations contract is in `docs/websocket.md:80-109` and `docs/websocket.md:248-252`.
