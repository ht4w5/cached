# Global disk read rate limit

Origin-file bytes are read from disk in four paths: synchronous cache fills,
background async loaders, BYPASS streams, and restart prefill. Only restart prefill
was paced (`cache.prefill_bytes_per_sec`), so a burst of fills, loaders, or large
`cache: never` streams can saturate the origin disk, while prefill had its own
separate limiter and config knob.

Add one optional, process-wide limit on origin-file read throughput:
`cache.max_disk_read_bytes_per_sec` (size form, e.g. `64MiB`; default `0` =
unlimited, negative/garbage rejected with a key-named error). The retired
`cache.prefill_bytes_per_sec` key is rejected at startup with a migration message
instead of being silently ignored by the cache section's forward-compat map.
Prefill is now paced only by the shared limit.

The decision has three parts:

- **Global scope, one shared limiter.** The composition root creates one
  `ratelimit.Limiter` when the value is positive and injects it into the serving
  stack (`app.WithDiskReadLimiter`); `FileServer.openOrigin` wraps every origin file
  with `ratelimit.Wrap`. All four byte-read paths (sync fill with background
  context, async loader with loader context, BYPASS stream with request context, and
  prefill with prefill context) go through that wrapper and share one budget.
  Concurrent readers share the cap. Metadata `Stat` / `ReadDir` calls and non-origin
  disk I/O (config, entry-list files) are not limited. A `0` value creates no limiter
  and returns files unwrapped, preserving current behavior and fast paths.
- **Backpressure, not rejection.** `Limiter.Wait(ctx, n)` reserves the next `n`
  bytes' worth of time under a mutex (leaky-bucket: first read immediate, then
  aggregate throughput stays at the rate; a canceled reservation is not reclaimed,
  which can only under-utilize the cap, never exceed it). A `limitedFile` caps each
  `Read` to 64KiB and waits before issuing the disk read, honoring context
  cancellation and returning `ctx.Err()` without reading. Range requests charge only
  bytes actually read after `Seek`; short/EOF reads may over-reserve at most one
  quantum. Reads never fail or silently bypass because of the limit.
- **Observation.** The limiter keeps atomics for admitted bytes, reads that had to
  wait, cumulative wait time, and current waiters, plus the configured limit. They
  are exposed as `/api/stats.disk_read` and pre-registered Prometheus
  `cached_disk_read_*` series refreshed from one limiter snapshot per scrape, and
  the bundled Grafana dashboard has limit/throughput and pacing panels. Startup
  logs the effective limit and `/api/config` dumps it.

Consequences: default `0` leaves serving, tests, and the timing-free replay
simulator parity unchanged (the simulator does not model the limiter). A positive
limit slows sync fills and BYPASS downloads and makes long fills hold cache
reservations longer, which matters with `cache.max_reserved_ratio`; HIT responses
served from RAM are unaffected. When enabled, limited files are wrapped rather than
passed to any zero-copy path, trading some CPU for the requested disk protection.
