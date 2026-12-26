# Plan: disk read rate limit

Status: ready for review

## Context

`cached` reads origin-file bytes from disk in four places today:

- **sync fills** (`internal/app/coalesce.go:fillSync` → `memorycache.Cache.fill` via `io.ReadFull`);
- **async loaders** (`internal/app/coalesce.go:load`, wrapped in `cancelableFile`);
- **BYPASS streams** (`streamOrigin` → `http.ServeContent` reading the origin file directly);
- **restart prefill** (`internal/app/entrylist.go`, the only path paced today by
  `cache.prefill_bytes_per_sec`).

Only prefill is rate-limited; a burst of fills, loaders, or large `cache: never`
streams can saturate the origin disk. Add one opt-in, process-wide cap on origin file
read throughput, and retire the prefill-only knob in favor of it.

Confirmed decisions:

1. **Global scope** — the limit applies to every origin-file byte read: sync fills,
   async loaders, BYPASS streams, and restart prefill. Metadata `Stat` / `ReadDir`
   and non-origin disk I/O (configuration, entry-list file) are not limited.
2. **One config key** — `cache.max_disk_read_bytes_per_sec` (size form, e.g.
   `64MiB`; default `0` = unlimited). `cache.prefill_bytes_per_sec` is retired:
   prefill is paced by the global limit only.
3. **Aggregate process-wide** — one shared limiter per process; concurrent readers
   share the cap rather than each getting their own budget.
4. **Pacing, not rejection** — reads wait for their byte budget (backpressure) and
   honor context cancellation; they never fail or bypass because of the limit.
   `0` disables the limiter entirely (no wrapper, zero overhead, current behavior).

## Approach

### 1. Shared limiter + limited origin file (`internal/infra/ratelimit`)

Add a small stdlib-only (`time`, `sync`, `context`) reusable limiter; no new
dependency:

- `Limiter` created with a positive bytes-per-second rate. `Wait(ctx, n)` reserves
  the next `n` bytes' worth of time under a mutex (leaky-bucket style:
  `start = max(now, nextFree); nextFree = start + n/rate`) and sleeps until `start`
  or `ctx.Done()`. First read of a fresh limiter is immediate, then aggregate
  throughput stays at `rate`; a canceled reservation is simply not reclaimed (wastes
  capacity, never exceeds the cap). Injectable `now`/sleep hooks for deterministic
  unit tests.
- A `domain.File` wrapper (`limitedFile`) that delegates `Stat`, `Seek`, `Close`, and
  caps each `Read` to a `64 KiB` quantum. It calls `Wait(ctx, n)` **before** issuing
  the disk read, returning `0, ctx.Err()` if canceled; it never reads more than the
  granted bytes. A `0`-length read is a passthrough. Small reads charge their actual
  requested size; a short/EOF read may over-reserve at most one quantum.
- A helper to wrap an opened origin file only when a limiter is active, so rate `0`
  keeps the unwrapped `domain.File` (preserves current path/performance).

### 2. Apply at all origin byte-read sites (`internal/app`)

- `FileServer` holds the optional shared limiter (nil when disabled), injected via a
  constructor option so existing call sites need no broad signature churn (or an
  explicit constructor parameter if preferred during implementation). One helper
  opens an origin file and wraps it with the right context:
  - **BYPASS** (`streamOrigin`): wrap with the request context; thread `ctx` from
    `ServePath` through `serveEntry`/`fill`/`fillAsync` to `streamOrigin`. Range
    requests charge only bytes actually read after `Seek`.
  - **async loader** (`load`): wrap with the loader context (already canceled by
    `Shutdown`); keep the existing `cancelableFile` so a blocked underlying disk read
    still unwinds on shutdown.
  - **sync fill** (`fillSync`): wrap with `context.Background()` — the fill is shared
    by the singleflight and already independent of any one caller's request context;
    a 64 KiB wait bounds shutdown latency.
  - **prefill** (`EntryList`): wrap with the prefill context so cancellation
    interrupts a rate-limited wait immediately. `EntryList` obtains the shared limiter
    from `FileServer` (or receives it alongside it) — no separate limiter instance.
- Remove `EntryListOptions.PrefillBytesPerSec`, `pacedPrefillFile`, and the prefill
  rate-key test coverage; keep prefill's cancellation path, `cancelableFile`, and
  list-preservation semantics. The prefill start log drops its per-path rate field;
  startup logs the global limit once.
- The fill handle is wrapped for the whole fill, so `io.ReadFull` loops over paced
  64 KiB reads and the post-read `grew` probe also passes through the limiter.

### 3. Config, validation, and migration

- `internal/infra/config`:
  - Add `Cache.MaxDiskReadBytesPerSec int64` with default `0` (unlimited).
  - Add typed YAML key `cache.max_disk_read_bytes_per_sec`, parsed with the existing
    size parser (`64MiB`); reject negative, malformed, and NaN/inf-like values with a
    key-named error. `0` disables.
  - Retire `cache.prefill_bytes_per_sec`: remove the typed field and `Cache` struct
    field. Because untyped `cache` keys currently fall into the forward-compat
    `Later` map and are silently ignored, explicitly detect this retired key and
    abort with a key-named error telling the operator to use
    `cache.max_disk_read_bytes_per_sec` (avoids silently dropping a configured rate).
  - No new coupling warnings required; document that setting this knob can slow
    sync fills and BYPASS downloads, and that long reads hold cache reservations for
    longer (relevant with `max_reserved_ratio`).
- `cmd/cached/main.go`: build one limiter when the value is `> 0` and pass it into
  the serving stack; log the effective limit at startup (and keep `--check-config`
  validation).
- `internal/infra/httpapi/admin.go`, `internal/infra/httpapi/metrics.go`: expose
  `max_disk_read_bytes_per_sec` in `/api/config` in place of
  `prefill_bytes_per_sec`; add the `/api/stats.disk_read` object and
  `cached_disk_read_*` series refreshed from the limiter's snapshot. Prefill stats
  in `/api/stats` and `/metrics` are unchanged.

### 4. Observation

Expose the limiter's own atomics so the rate limit is observable rather than an
invisible source of latency. The limiter records (only when enabled; disabled
reports zeros with limit `0`):

- **configured limit** — the effective `max_disk_read_bytes_per_sec` (gauge);
- **bytes admitted** — bytes charged through `Wait` (counter; includes fills,
  loaders, BYPASS, and prefill, so it tracks paced origin throughput);
- **throttled reads** — reads whose reservation actually had to wait (counter);
- **wait seconds** — cumulative time spent waiting for budget (counter), showing
  how much request/loader latency the cap is adding;
- **waiting** — readers currently blocked in `Wait` (gauge), a live contention
  indicator.

Expose them consistently through both admin surfaces, refreshed from the limiter's
atomics so they cannot disagree (pass the limiter — or a nil-safe `Stats()`
provider, where nil reports the disabled zeros — into `httpapi.NewMetrics` and the
admin router):

- `/api/stats`: add a top-level `disk_read` object with
  `limit_bytes_per_sec`, `bytes_total`, `throttled_reads`, `wait_seconds_total`,
  and `waiting`.
- `/metrics`: pre-registered bounded-cardinality series
  `cached_disk_read_limit_bytes_per_sec` (gauge),
  `cached_disk_read_bytes_total` (counter),
  `cached_disk_read_throttled_reads_total` (counter),
  `cached_disk_read_wait_seconds_total` (counter), and
  `cached_disk_read_waiting` (gauge).
- Startup log includes the effective limit; `/api/config` already reports the
  configured value. No per-file or per-request labels.
- Update the bundled Grafana dashboard
  (`deploy/grafana/cached-overview.json`, plus its coverage description in
  `deploy/grafana/README.md`) with disk-read-rate-limit panels: configured limit
  and admitted origin throughput (`cached_disk_read_limit_bytes_per_sec`,
  `rate(cached_disk_read_bytes_total[...])`), and pacing pressure
  (`rate(cached_disk_read_throttled_reads_total[...])`,
  `rate(cached_disk_read_wait_seconds_total[...])`, `cached_disk_read_waiting`).
  Refresh the dashboard's top-level `description` to mention the new observation.

### 5. Documentation

- `config.example.yaml`: document `max_disk_read_bytes_per_sec` (default `0`, size
  form, example value, applies to all origin reads), remove `prefill_bytes_per_sec`.
- `README.md`: describe the global origin read cap, its scope, backpressure
  semantics, reservation/latency consequences, and retired key.
- `GLOSSARY.md`: add **Disk read rate limit** terminology under Origin/Policy as
  appropriate (global origin byte-rate cap; metadata not limited).
- Add `docs/adr/0008-disk-read-rate-limit.md` recording the decision (global process
  cap, replaces prefill-only pacing, pacing not rejection, default disabled).
- `docs/replay.md`: note the limiter is not modeled by the timing-free replay
  simulator (default disabled; admission/retention parity unchanged).

## Files to modify

- `internal/infra/ratelimit/` (new): limiter, context-aware wait, limited `domain.File`
  wrapper, deterministic test hooks.
- `internal/app/fileserver.go`, `internal/app/coalesce.go`, `internal/app/index.go`
  (only if listing/refresh signatures are touched): inject limiter, thread context,
  wrap all origin reads.
- `internal/app/entrylist.go`: remove prefill pacing; use shared limiter/context.
- `internal/infra/config/config.go`: new key/default/parsing/validation + retired-key
  error.
- `cmd/cached/main.go`: construct and wire limiter, startup log.
- `internal/infra/httpapi/admin.go`, `internal/infra/httpapi/metrics.go`: `/api/config`
  field swap, `/api/stats.disk_read`, `cached_disk_read_*` series.
- `config.example.yaml`, `README.md`, `GLOSSARY.md`, `docs/adr/0008-disk-read-rate-limit.md`
  (new), `docs/replay.md`, `deploy/grafana/cached-overview.json`,
  `deploy/grafana/README.md`.
- Tests: new `internal/infra/ratelimit/*_test.go` (including limiter observation
  counters); update `internal/app/entrylist_test.go`, `internal/app/fileserver`/HTTP
  handler tests, `internal/infra/config/config_test.go`,
  `internal/infra/httpapi/admin_test.go`, and `internal/infra/httpapi/metrics_test.go`.

## Reuse

- `domain.File` (`Stat`, `io.ReadSeekCloser`) in `internal/domain/source.go` — wrapper
  must preserve the full interface so fills and `http.ServeContent` are unaffected.
- `cancelableFile` in `internal/app/coalesce.go` for interrupting blocked async/prefill
  reads (keep it; the limiter adds wait cancellation separately).
- Single shared limiter instance from the composition root (`cmd/cached/main.go`),
  mirroring how `origin`, `cache`, and `ruleSet` are built once and passed down.
- Existing context flow: `ServePath(ctx, …)` for requests, loader context created by
  `coalescer.loaderEnter`, prefill context from `EntryList.Start`.
- Existing config parsing/error style: `scalar`, `ParseSize`, key-named errors,
  `cacheFile` typed fields, `Later` forward-compat map (used here to detect the
  retired key).
- Existing `/api/config` dump and admin/HTTP test fixtures (`newAdminFixture`,
  config `writeConfig` helpers).

## Steps

- [x] Implement `internal/infra/ratelimit`: mutex/leaky-bucket `Limiter.Wait(ctx, n)`,
      64 KiB quantum limited `domain.File` wrapper, disabled-mode pass-through,
      injectable clock/sleep for tests, and atomic observation counters
      (admitted bytes, throttled reads, wait duration, current waiters).
- [x] Add unit tests: disabled no wait/no wrapper; reservation math and aggregate
      cap across concurrent readers; chunking/read-size behavior; wait cancellation
      returns `ctx.Err()` without reading; short reads/EOF; `Stat`/`Seek`/`Close`
      delegation.
- [x] Add `max_disk_read_bytes_per_sec` to config (`Cache` field, YAML key, default
      `0`, size parsing, negative/garbage validation) and explicit retired-key error
      for `cache.prefill_bytes_per_sec`; update config tests.
- [x] Wire one shared limiter in `cmd/cached/main.go`; log the effective limit at
      startup; pass it into `FileServer` and `EntryList`.
- [x] Thread request/loader/prefill contexts through origin opens and wrap all four
      read paths in `internal/app`; keep sync fills on background context and retain
      `cancelableFile` cancellation.
- [x] Remove `PrefillBytesPerSec`/`pacedPrefillFile` from `entrylist.go` and tests;
      ensure prefill cancellation still stops an in-progress rate-limited read and
      preserves the entry list, and that prefill obeys the global limiter.
- [x] Update `/api/config` JSON and tests (`prefill_bytes_per_sec` →
      `max_disk_read_bytes_per_sec`); keep prefill stats/metrics unchanged.
- [x] Wire the limiter snapshot into `/api/stats.disk_read` and the
      `cached_disk_read_*` Prometheus series; pre-register all series at zero,
      verify both surfaces agree, and add observer tests (disabled zeros, limit
      gauge, bytes/throttle counters after paced reads, waiting gauge during a
      blocked wait).
- [x] Add integration tests proving each of sync fill, async loader, BYPASS stream,
      and prefill is paced by the shared limiter, and that the default `0` leaves
      behavior unchanged.
- [x] Update `config.example.yaml`, `README.md`, `GLOSSARY.md`, `docs/replay.md`;
      add ADR-0008; extend `deploy/grafana/cached-overview.json` with the disk read
      rate limit/pacing panels and update `deploy/grafana/README.md` coverage.
- [x] Run verification and fix regressions.

## Verification

- `go test -race ./...`
- `go vet ./...`
- `go test ./scripts/replay/ -run Parity -v`
- `make build` (or `go build ./...`)
- Config check: `bin/cached --check-config --config <temp config with
  cache.max_disk_read_bytes_per_sec: 64MiB>` passes; negative/garbage fails naming
  the key; `cache.prefill_bytes_per_sec: 64MiB` fails with the migration message.
- Manual: run with a low `cache.max_disk_read_bytes_per_sec` and confirm aggregate
  throughput across concurrent BYPASS downloads + fills/prefill stays near the cap;
  confirm `0` (default) behaves as before and `/api/config` reports the effective
  value. While traffic is rate-limited, check `/api/stats.disk_read` and `/metrics`: the
  limit gauge matches config, `bytes_total`/`throttled_reads`/`wait_seconds_total`
  advance, `waiting` is nonzero under contention, and all are zero with limit `0`.
  Validate the dashboard JSON parses and its new panel queries resolve against the
  exposed `cached_disk_read_*` series.
