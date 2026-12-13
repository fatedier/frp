## Fixes

* Fixed frps sending duplicate work connection requests on pool misses during bursts, which could overflow the pool and log `work connection pool is full, discarding` errors.
