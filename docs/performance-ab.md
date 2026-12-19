# HTTP, TCP, UDP, and JSON performance A/B

Measured on Linux/amd64, Intel Core i5-11400F, Go 1.27.4, with loopback clients sharing the server's machine. These are closed-loop measurements, not production capacity or tail latency. The networking numbers are medians of five runs per revision (`A B B A A B B A A B`, 200 ms Go benchmark windows).

| Workload | Before | After | Change |
|---|---:|---:|---:|
| HTTP keep-alive, one outstanding request/client, zero-copy headers | 335k req/s | 334k req/s | −0.4% |
| HTTP plaintext, pipeline 16, zero-copy headers | 4.34M req/s | 4.38M req/s | +1.1% |
| HTTP parameter route, pipeline 16, zero-copy headers | 4.17M req/s | 4.25M req/s | +2.1% |
| HTTP parameter + JSON route, pipeline 16, zero-copy headers | 3.75M req/s | 3.91M req/s | +4.1% |
| HTTP plaintext, pipeline 16, default owned headers | 4.03M req/s | 4.07M req/s | +0.9% |
| TCP echo, pipeline 16 | 1.83M frames/s | 6.09M frames/s | +232.5% |
| TCP echo, one outstanding frame/client | 626k frames/s | 407k frames/s | −35.0%; noisy |
| UDP echo, one outstanding packet/client | 222k pkt/s | 219k pkt/s | −1.2% |
| UDP echo, eight packets sent before reading replies | 260k pkt/s | 294k pkt/s | +12.8% |

HTTP profiles showed syscall cost dominating end-to-end samples and header processing dominating inside the parser. The retained HTTP change skips the redundant first-header check after the first request, without changing the parser or header ownership. Small HTTP differences should be verified on the deployment workload. The experimental trie rewrite lost on the route-lookup microbenchmarks and was discarded.

TCP profiles showed a queue node, callback, and poller wakeup per asynchronous reply. `SendOnLoop` is opt-in for synchronous `OnOpen` and inline `OnFrame` callbacks only; keep using `Send` or `SendOwned` for workers and other goroutines. The harness uses `SendOnLoop` when available and the previous `SendOwned` path otherwise. Pipelined allocations fell from 48 to 16 per 16-frame batch. Single-frame throughput varied materially between runs; this is not a blanket TCP speedup.

The gnetplus Linux UDP path avoids per-datagram connection and address allocations for handlers that opt into borrowed callbacks. Breeze still uses its concurrently safe standard-library sender. UDP went from 5 to 0 measured allocations per packet. The one-outstanding workload showed no throughput gain; the eight-packet burst workload improved by 12.8% in median throughput, with some overlap between the individual runs. This allocation reduction requires the updated gnetplus source; the pinned release retains the old receive path.

The go-json-plus decode profile identified the ASCII key scan as a hot path. A simplified first-stop mask is shared by key and ASCII string scanning. In three interleaved runs per revision, small/medium/large struct decode moved from 269.5/1506/20,434 ns to 262.7/1485/19,770 ns. GitHub REST decode was effectively flat (243.5 to 242.9 µs). Allocations were effectively unchanged. Encode profiling identified VM dispatch and quoting, but no encoder change was retained.

## Verify

Run Breeze's full suite with `GOWORK=off go test -timeout 180s ./...`. Some generator tests create and build temporary modules, so they must not inherit a `GOWORK` path that excludes those modules. Use the temporary workspace below for focused integration checks with local gnetplus, for example `go test -race -run 'TestTCPSendOnLoop|TestUDPLoopbackEcho|TestUDPMultiplePorts' .` with `GOWORK` set for that command only.

## Reproduce

Set the four paths below to absolute paths. Use a disposable baseline checkout because the benchmark file is copied into it. The candidate workspace is temporary; neither checkout's `go.mod` is changed.

```sh
baseline=/absolute/path/to/breeze-baseline
candidate=/absolute/path/to/breeze
engine=/absolute/path/to/gnet-plus
json=/absolute/path/to/go-json-plus
work=$(mktemp -d)
cp "$candidate/rps_ab_bench_test.go" "$baseline/"
(cd "$work" && GOWORK=off go work init "$candidate" "$engine" "$json")
GOWORK=off go -C "$baseline" test -c -o "$work/A.test"
GOWORK="$work/go.work" go -C "$candidate" test -c -o "$work/B.test"
for variant in A B B A A B B A A B; do
  GNET_LOGGING_LEVEL=2 "$work/$variant.test" -test.run='^$' \
    -test.bench='^Benchmark(HTTPRPS|TCPThroughput|UDPThroughput|UDPBurstThroughput)$' \
    -test.benchtime=200ms -test.benchmem -test.timeout=60s \
    >> "$work/$variant.txt" || break
done
printf 'Results: %s\n' "$work"
```

`ns/op` and allocations are per batch. The custom `req/s`, `frames/s`, and `pkt/s` metrics count individual requests, frames, and datagrams. For JSON, build the `benchmarks` submodule in each JSON tree using `GOWORK=off go test -c`, then run from that submodule directory so the fixtures resolve:

```sh
/absolute/path/to/benchmark.test -test.run='^$' \
  -test.bench='^Benchmark_Decode_(SmallStruct|MediumStruct|LargeStruct|GitHubREST)_Unmarshal_GoJson$' \
  -test.benchtime=250ms -test.benchmem
```
