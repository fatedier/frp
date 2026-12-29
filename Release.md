## Improvements

* Upgraded golib to v0.8.4 for pooled buffers in `Join`, zero-allocation stream encryption, and reuse of pre-derived keys across connections.
* Upgraded yamux to v0.4.0 with pooled segmented receive buffers and dynamic stream receive windows (512 KiB to 6 MiB) to reduce memory usage and improve keepalive stability under high load.

## Fixes

* Fixed frps sending duplicate work connection requests on pool misses during bursts, which could overflow the pool and log `work connection pool is full, discarding` errors.
* Fixed HTTP gzip compression (`static_file` plugin and dashboard static assets) mishandling error, empty, `HEAD`, `Range` (`206`), pre-compressed, and hijacked responses by deferring compression until the first non-empty write and honoring `Accept-Encoding` and `Vary`.
* Fixed frpc QUIC connection failures caused by dual-stack UDP sockets.
* Fixed read timeouts breaking HTTP keep-alive and WebSocket connections when compression or encryption is enabled.
* For `tcpmux` (`httpconnect`) with authentication enabled and `passthrough=false`, frps now checks `Proxy-Authorization` before sending `200 OK` and returns `407 Proxy Authentication Required` for unauthenticated requests.
