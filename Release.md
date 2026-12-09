## Improvements

* Reduced CPU and memory overhead when forwarding UDP packets with the binary codec.

## Fixes

* Fixed a proxy with `remotePort = 0` reclaiming its previous port on reconnect after another proxy had already acquired that port.
* Legacy INI frps configs now apply `pprof_enable` when `dashboard_tls_mode` is not enabled. If your `frps.ini` already sets `pprof_enable = true`, the pprof endpoints are now served on the dashboard port. Consider `metricsServer.pprofEnable` instead.
