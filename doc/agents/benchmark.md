# Benchmarking

## 1. Run L1 Microbenchmarks

Run these commands from the repository root. The first runs the full matrix.
The second selects only the wire frame benchmarks.

```bash
make bench
BENCH_PKGS=./pkg/proto/wire BENCH_PATTERN='Conn(Read|Write)Frame' make bench
```

L1 runs locally in Go test processes without frps, frpc, or Docker. Each
benchmark runs six times for 100ms by default. Set `BENCH_COUNT`, `BENCH_TIME`,
`BENCH_CPU`, or `BENCH_OUT` to change the repetitions, time, CPU list, or file.
All rows report time (`ns/op`), allocated bytes (`B/op`), and allocations
(`allocs/op`). The last column lists additional units. Names omit the Go
`Benchmark` prefix.

| Package | Benchmark names | Cases | Additional units |
|---------|-----------------|-------|------------------|
| pkg/proto/wire | ConnReadFrame, ConnWriteFrame | 128, 1024, 32768 byte payloads | MB/s of encoded frames |
| pkg/msg | EncodeV2MessageFrame, DecodeV2MessageFrame | StartWorkConn, NewWorkConn, Ping | MB/s of frame payload |
| pkg/msg | V2ReadWriter | ReadMsg and WriteMsg for the same three messages | MB/s of encoded frames |
| pkg/msg | UDPPacketV2CodecRead, UDPPacketV2CodecWrite | JSON and binary UDP frames | MB/s of encoded frames |
| server/proxy | SUDPInMemoryFrameCopy, SUDPEndpointCodecPair | Frame copy and same-codec decode/encode | MB/s of encoded frames |
| server/proxy | SUDPMixedCodecTranscodeModel | JSON to binary and binary to JSON | MB/s of input frames |
| server/proxy | UDPMetrics | Direct and batched accounting for 128 and 1024 byte packets | MB/s in both directions, calls/op |
| pkg/util/net | BuildProxyProtocolHeader | v1 and v2 for IPv4 and IPv6 | MB/s of headers |
| pkg/util/net | StreamConn | Encryption, compression, both. WrapClose and 1 or 32 KiB reads and writes | MB/s for reads and writes |
| pkg/util/limit | LimitedConn | WrapClose and 1 KiB reads and writes | MB/s for reads and writes |
| pkg/util/tcpmux | HTTPConnectTCPMuxer | readHTTPConnectRequest and getHostFromHTTPConnect, plain and basic auth | MB/s of requests |
| pkg/util/vhost | GetHTTPSHostname | TLS ClientHello parsing | MB/s of ClientHello data |
| pkg/util/vhost | Routers | Get and getByRoute with 10 or 200 exact, wildcard, or catch-all routes | - |
| pkg/util/metric | DateCounterInc, DateCounterIncParallel | Serial and parallel increments | - |
| pkg/metrics/mem | MemAddTrafficParallel | Parallel traffic updates | - |
| pkg/metrics/mem | MemGetAllProxies, MemGetProxiesByType8Calls | 1000 proxies, one full query or eight type queries | - |
| pkg/metrics/prometheus | PrometheusAddTraffic, PrometheusAddTrafficParallel, PrometheusOpenCloseConnection | Traffic updates and connection accounting | - |

The UDP codec and SUDP frame cases cover 64, 512, 1200, and 1472 byte
payloads with IPv4 or IPv6 addresses, remote only or local and remote.
These are in-memory operations. Use L2 to measure a running tunnel.

## 2. Run L2 End-to-End Benchmarks

```bash
make bench-e2e-quick
make bench-e2e
BENCH_SCENARIOS=http-qps,udp-pps BENCH_COUNT=1 BENCH_DURATION=1s make bench-e2e
```

Quick and local modes run the two host scenarios over loopback. Docker runs
all seven in Linux with four CPUs, 4 GiB of memory, and GOMAXPROCS=4. It
requires a Linux amd64 or arm64 Docker engine. The wrapper grants NET_ADMIN
and SYS_ADMIN for network namespaces and traffic control. Both binaries need
`metricsServer` support with `/healthz`, `/metrics`, and heap profiling for
the memory case.

| Scenario | Mode and isolation | Cases | Primary metrics |
|----------|--------------------|-------|-----------------|
| tcp-throughput | Quick, local, Docker. Loopback | mux_plain, mux_encrypt, mux_compress, mux_encrypt+compress, nomux_plain with streams1 and streams4 | MB/s, CPU |
| rtt-ramp | Docker. Two namespaces with netem | rtt50ms/mux_plain, rtt100ms/mux_plain | Steady MB/s, ramp80-s, CPU |
| slow-stream-mem | Quick, local, Docker. Loopback | mux_plain/streams25 at 64 KiB/s per receiver | frps-peak-heap-MiB, frpc-peak-heap-MiB, frps-idle-heap-MiB, frpc-idle-heap-MiB, goroutine-leak (count) |
| short-conn-cps | Docker. Loopback | pool16, pool0 with 32 workers | conn/s, p50-ms, p95-ms, p99-ms, err-rate, CPU |
| weak-net | Docker. Two namespaces with netem | Two profiles, each with tcp, kcp, quic | MB/s, connect-ms, ttfb-ms, CPU |
| http-qps | Docker. Loopback | keepalive, short with 32 HTTP/1.1 workers | req/s, p50-ms, p95-ms, p99-ms, err-rate, CPU |
| udp-pps | Docker. Loopback | udp/64B, udp/1200B, sudp/64B, sudp/1200B | pps, MB/s, loss-rate, CPU |

The default is five repetitions with 1.5s per case, except 5s for `rtt-ramp`
and 4s for `weak-net`. An explicit `BENCH_DURATION` or driver `--duration`
applies to every selected case. Startup, warmup, and teardown take extra time.

- L2 `MB/s` counts verified payload bytes per second divided by 1,000,000.
  CPU means `frps-cpu-s` and `frpc-cpu-s` in process seconds. SUDP adds the
  provider and visitor CPU times for `frpc-cpu-s`.
- Ramp uses 200ms windows. The steady rate is the mean of the last 40% of
  windows. `ramp80-s` measures seconds to reach 80% of that mean.
- Heap values use allocated bytes divided by 1,048,576. `goroutine-leak`
  sums positive idle-minus-baseline deltas across the two processes.
- Short connections and HTTP use a 200ms warmup. Rates count successes
  per second. Latencies are nearest-rank percentiles in milliseconds for
  successful requests. `err-rate` is the fraction of failed attempts.
  `pool0` sets poolCount to zero, which this checkout's frpc defaults to one.
- HTTP sends `Host: bench.local` and verifies status 200 and the entire body.
  The short case closes each client connection.
- UDP uses 16 sockets with one outstanding echo each and a 200ms timeout.
  `pps` counts verified echoes per second. Each echo contributes its payload
  once. `loss-rate` is failures divided by all attempts.

## 3. Compare TCP, KCP, and QUIC

```bash
BENCH_SCENARIOS=weak-net BENCH_COUNT=5 BENCH_OUT=.cache/bench/weak.bench make bench-e2e
```

Compare the three protocol suffixes within each profile, for example
`rtt100ms_loss1pct/tcp`, `rtt100ms_loss1pct/kcp`, and
`rtt100ms_loss1pct/quic`. Each uses one TCP proxy stream. TCP and KCP use
tcpMux. QUIC uses native streams and TLS.

| Profile | RTT | Delay per end | Jitter per end | Loss per end | Rate per end |
|---------|-----|---------------|----------------|--------------|--------------|
| rtt100ms_loss1pct | 100ms | 50ms | 5ms | 0.5% | 50mbit |
| rtt200ms_loss3pct | 200ms | 100ms | 10ms | 1.5% | 20mbit |

The source and frpc run in `ns-c`. The load generator and frps run in
`ns-s`. Before applying and checking `tc netem`, the runner disables and
verifies TSO, GSO, GRO, and UDP segmentation (when present) on both veth
interfaces so netem applies loss per packet.
Each direction sees one egress delay, jitter, loss probability, and rate cap.
The profile name approximates round-trip loss as twice the per-end percentage.
For independent drops with probability p per direction, the probability of
at least one drop on a request and reply is `1 - (1 - p)^2`.

`connect-ms` times the local TCP dial to the proxy. `ttfb-ms` starts when
the load generator sends the duration request and ends when it verifies the
first 32 KiB block. Throughput uses complete blocks received from the request
until the measurement ends. A slow first block can extend the window.
Inspect `raw.verified_bytes` and the per-end parameters in the JSON summary.

## 4. Compare Historical Binaries

Keep the driver and Docker environment fixed. Select an older revision that
supports the required metrics endpoints. Set `BASE_REF` to its tag or commit
and set `arch` to the Docker engine architecture (`amd64` or `arm64`).

```bash
arch=amd64
out="$PWD/.cache/bench"
mkdir -p "$out"
src=$(mktemp -d "$out/source.XXXXXX")
git rev-parse "$BASE_REF"
git archive "$BASE_REF" | tar -x -C "$src"
(
    cd "$src"
    export CGO_ENABLED=0 GOOS=linux GOARCH="$arch"
    for bin in frps frpc; do
        go build -trimpath -ldflags "-s -w" -tags "$bin,noweb" \
            -o "$out/$bin-old" "./cmd/$bin"
    done
)

export BENCH_SCENARIOS=weak-net BENCH_COUNT=5 NOWEB_TAG=noweb
FRPS_PATH="$out/frps-old" FRPC_PATH="$out/frpc-old" \
    BENCH_OUT="$out/old.bench" make bench-e2e
BENCH_OUT="$out/new.bench" make bench-e2e
make bench-compare OLD="$out/old.bench" NEW="$out/new.bench"
```

Install benchstat with `go install golang.org/x/perf/cmd/benchstat@latest`
if needed. The comparison command also accepts L1 files and passes
`BENCHSTAT_ARGS` to benchstat. Match the machine, toolchain, build tags,
mode, CPU settings, case list, repetitions, and durations across runs.
External binaries report their own versions and use `external` for commit
and branch. Record the resolved target commit separately.

## 5. Record a Pre-release Baseline

The default output directory `.cache/bench/` is gitignored. Keep the
`.bench` files and L2 `.summary.json` files together. Do not commit raw
benchmark logs.

For each release candidate, summarize the comparison in the release notes
or release checklist. Include the date, baseline and candidate commits,
Go version, OS and architecture, CPU and resource limits, mode, case list,
count, and duration. For each material change, record the case, metric and
unit, old and new medians, percentage change, and benchstat uncertainty.
Call out failures, missing cases, and any changes to the test environment.
