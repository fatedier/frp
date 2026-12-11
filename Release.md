## Improvements

* Reduced CPU and memory overhead when forwarding UDP packets with the binary codec.

## Fixes

* Fixed a port allocation race in frps where two proxies could be assigned the same port when a proxy reused its reserved port.
* frps now releases listeners that were already opened when service initialization fails.
* Fixed tcpmux and HTTP virtual-host listeners not closing their underlying listener when the muxer failed to start, and made WebSocket listener shutdown release the underlying listener.
* Fixed `pprof_enable` in the legacy server configuration being ignored unless dashboard TLS was enabled.
* xtcp now only serves QUIC connections from the peer address obtained during NAT hole punching.
* Fixed frps delaying new WebSocket and KCP client connections while it waited for the first byte of an idle connection.
* Fixed HTTP vhost requests that match no route being forwarded to the reverse proxy; they now receive a 404 response directly.
* frps now closes a multiplexed connection that opens more than two streams before login or that does not complete login within 30 seconds, and bounds the time it spends writing pre-login error replies.
* Fixed tcpmux httpconnect proxies ignoring `httpPassword` when `httpUser` was empty, so no authentication was performed; either configured field now enables authentication.
* Updated yamux to v0.3.1, which rejects window updates that would overflow a stream's send window.
* Fixed xtcp visitor `allowUsers` not being enforced when the hole punching session was created directly.
