## Performance

* **HTTP & short connections**: **~2x HTTP proxy QPS** (keep-alive p99 latency **-90%+**) and **+35%–50% TCP short-connection rate** via HTTP/vhost routing, TLS config caching, heartbeat, and metrics hot-path optimizations.
* **Memory & multiplexing (`yamux` v0.4.2, `golib` v0.8.5)**: **~89% lower `frpc` peak heap** (**~47%** on `frps`) under concurrent slow streams and **+10%–20% higher encrypted multiplexed TCP throughput**, via pooled receive buffers, dynamic stream windows, coalesced frame writes, and zero-allocation stream encryption.
* **UDP & SUDP forwarding**: **20%–48% lower CPU usage** with up to **+35% higher default `v1` throughput**, and **~2x throughput with `transport.wireProtocol = "v2"`**, via pooled packet queues, reusable buffers, coalesced work-connection writes, and bounded session eviction.

*Measured in loopback L2 benchmarks comparing v0.72.1 and v0.73.0; real-world gains depend on network conditions and configuration.*

## Features

* Added `timeoutSeconds` (default `30`) to frps HTTP server plugins, along with connection pooling defaults, response body limits, and lifecycle context cancellation.
* Streaming proxies now report traffic metrics incrementally during active connections (every 5 seconds by default) instead of waiting until disconnect.
* Release archives now include build provenance attestations verifiable via `gh attestation verify`.

## Improvements

* Added a default 10-second timeout for OIDC requests and `auth.tokenSource` resolution so slow or hung providers do not block startup or login indefinitely.
* Cached parsed SSH `authorized_keys` in the SSH tunnel gateway.
* Reduced redundant and expected-disconnect log noise and aligned log levels across frpc and frps.

## Fixes

* Fixed frps sending duplicate work connection requests on pool misses during bursts.
* Fixed HTTP gzip compression (`static_file` and dashboard assets) mishandling error, empty, `HEAD`, `Range`, pre-compressed, and hijacked responses, and allowed `HEAD` requests in `static_file`.
* Fixed read timeouts breaking compressed or encrypted HTTP keep-alive/WebSocket connections, and fixed QUIC connection failures on dual-stack UDP sockets.
* Fixed `tcpmux` (`httpconnect`) authentication to reject unauthenticated requests with `407` before `200 OK` and preserve pipelined bytes after `CONNECT`.
* Fixed `http_proxy` streaming/full-duplex handling and `http2http` forwarding of `X-Forwarded-*` headers; fixed HTTP health checks using environment proxy variables and proxy plugin leaks on health-check recovery.
* Fixed `--dashboard_tls_mode` CLI flag handling, literal directory matching for `includes`, bandwidth limit overflow validation, and trailing blank lines/comments in SSH `authorizedKeysFile`.
* Improved XTCP reliability (reusing NAT-punched UDP sockets for KCP, bounded probe/accept waits) and fixed shutdown hangs, concurrency races, and frpc web UI status/store issues.
