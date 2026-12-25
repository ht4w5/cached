# Fixed-window minimum-access admission gate

## Context

A breadth-first crawler is hitting the mirror with mostly one-shot paths (85% requested once).
Today every uncached path immediately enters the fill pipeline; large async misses reserve bytes
before reading and can consume the whole hard cap with useless entries, collapsing hit ratio and
evicting proven data. We need a pre-fill admission gate: consider caching a path only after it has
been accessed at least `N` times in a tumbling fixed time window. Paths below the threshold must
stream as normal `BYPASS` without entering the fill singleflight, spawning a loader, or reserving
bytes. The gate is outside the existing W-TinyLFU/greedy-density policy and must leave ADR-0001/0002
semantics and the production default behavior unchanged (disabled by default).

## Approach

- Add two `cache:` options:
  - `min_accesses`: integer, default `0`, range `0..15`. `0` or `1` disables the gate (current
    behavior: first access may fill). `2..15` enables it. Values outside range or non-integers fail
    with a key-named error.
  - `access_window`: duration, default `5m`. Must be a valid non-negative duration; when the gate is
    enabled it must be positive (`0s` rejected with a key-named error). Tumbling windows are aligned
    to multiples of `access_window` since the Unix epoch (epoch/window buckets).
- Implement a bounded per-shard access counter in `memorycache`:
  - Two rotating banks of 4-row, 4-bit saturating count-min sketches (weight 1) with an injectable
    clock on `memorycache.Options` for deterministic tests (`Now func() time.Time`; nil -> `time.Now`).
  - Counts saturate at 15; hash collisions may over-count, never under-count.
  - Rotate/clear lazily under the shard lock when the epoch bucket changes; no per-key maps. Gate
    sketches are allocated only when the gate is enabled; per-shard width derives from a fixed
    cache-wide width budget split across shards (minimum 4, same `sketchWidthFor` pattern) so memory
    stays bounded regardless of shard count.
  - Record every serving request exactly once (hits and misses) and return whether the threshold is
    met. Internal fill/loader lookups, admin refresh, and internal stale-refill work must not record
    extra gate accesses.
- Add `domain.Cache` service methods for the gate (e.g. `RecordAccess(key string) bool` and
  `RecordAdmissionGated()`), implemented by `memorycache.Cache`, plus `domain.Stats.AdmissionGated`
  exposed through `/api/stats` and Prometheus `cached_admission_gated_total`.
- Enforce the gate in the serving use case at the miss decision point:
  - `ServePath` records one access before the cache lookup for cacheable file requests; hits keep
    normal HIT behavior. On a miss, resolve stat, matched rules, `cache: never`, and the size cutoff
    first, then if the path is not `cache: always` and the gate is closed, increment
    `AdmissionGated` and return `streamOrigin` (`BYPASS`) — before `fillSync` singleflight or
    `fillAsync`/`spawnLoader`.
  - `cache: never` (including size-free fast path), oversized files, and `cache: always` keep their
    existing behavior. `cache: always` bypasses the gate but not the hard cap; `/api/refresh` and
    stale refills bypass the gate. Below-threshold rejections count as normal bypasses and leave
    rule-decision counters unchanged.
  - Apply the same miss gate to directory-listing fills in `index.go`: listings match rules by
    rendered size, so when the gate is closed render/stat to evaluate `cache: never`/`always`/cutoff
    before rejecting; a gated listing returns the rendered listing as `BYPASS` without storing or
    reserving, and never counts a fill. Listing refresh bypasses the gate.
  - `fillSync`/`fillAsync`/`load`/`fillEntry` must not call the gate/access counter themselves;
    coalesced work never double-counts.
- Keep W-TinyLFU policy, greedy density admission, reserve-before-read accounting, and the replay
  simulator policy untouched. The replay simulator does not model this gate (gate defaults disabled;
  parity tests construct caches with it disabled) — document that in `docs/replay.md`.

## Files to modify

- `internal/domain/cache.go` — add gate methods to `Cache` and `Stats.AdmissionGated`.
- `internal/infra/memorycache/admission_gate.go` (new) — bounded fixed-window gate counter with
  rotating banks, epoch alignment, saturating 4-bit sketch add/estimate, clock injection.
- `internal/infra/memorycache/cache.go` — `Options` fields (`MinAccesses`, `AccessWindow`, `Now`),
  validation/defaults, shard construction, `RecordAccess`, `RecordAdmissionGated`, stats snapshot.
- `internal/infra/memorycache/shard.go` — hold the gate counter; access under shard lock.
- `internal/infra/memorycache/wtinylfu.go` — reuse/default resolution helpers only as needed; do not
  alter retention policy behavior.
- `internal/infra/config/config.go` — defaults, typed YAML keys, parsing/validation, `Cache` fields.
- `cmd/cached/main.go` — pass `MinAccesses` / `AccessWindow` into `memorycache.Options`.
- `internal/app/fileserver.go`, `internal/app/index.go`, `internal/app/refresh.go` — record access
  once per serving request, gate misses before fill/loader, preserve never/oversized/always/refresh/
  stale semantics, audit listings.
- `internal/infra/httpapi/metrics.go` — register `cached_admission_gated_total` and refresh it from
  `Stats`.
- `internal/infra/httpapi/admin.go` — expose `min_accesses` / `access_window` in `/api/config` and
  `admission_gated` in `/api/stats`.
- `config.example.yaml` — documented defaults/examples for `min_accesses: 0` and `access_window: 5m`
  (production `config.yaml` untouched).
- `README.md`, `GLOSSARY.md` (optional term), `docs/adr/0005-fixed-window-min-access-gate.md` (new),
  `docs/replay.md` — document behavior, overrides, window alignment, metric, replay limitation, and
  note that a separate in-flight async reservation budget remains a useful follow-up.
- Tests: `internal/infra/config/config_test.go`, new
  `internal/infra/memorycache/admission_gate_test.go` (+ gate/Stats assertions in `cache_test.go`),
  `internal/infra/httpapi` handler/rules/admin/autoindex tests and helpers (extend `cacheOptions`/
  `adminFixture` plumbing to pass gate options).

## Reuse

- Existing config parsing/validation style and key-named errors in `internal/infra/config/config.go`
  (`scalar`, `applyDuration`, `strconv` parsing, `cacheCouplingWarnings`).
- Existing bounded sketch conventions in `internal/infra/memorycache/sketch.go` (`hash64`,
  `goldenRatio`, packed 4-bit nibble masking, saturating add, estimate min across 4 rows) and
  `sketchWidthFor` in `wtinylfu.go`.
- Existing shard locking/accounting and `Options` validation pattern in
  `internal/infra/memorycache/{cache,shard,wtinylfu}.go`.
- Existing serving decision/streaming paths (`streamOrigin`, `bypassListing`, `fromEntry`), existing
  metrics snapshot/refresh pattern in `httpapi/metrics.go`, and admin JSON/config dump pattern in
  `httpapi/admin.go`.
- Existing test fixtures (`newFakeFile`, `newFixtureRepo`, `countingSource`, `adminFixture`) and
  config test helpers (`wantDefaults`, `writeConfig`).

## Steps

- [x] Add `MinAccesses`, `AccessWindow`, `Now` to `memorycache.Options`; validate range/positive
      window with named errors and defaults (`0`, `5m`, nil clock -> `time.Now`). Allocate gate only
      when `MinAccesses >= 2`.
- [x] Implement `admission_gate.go`: epoch bucket calculation `floor(unixNano/window)`, lazy
      rotation/clearing of two banks under shard lock, saturating 4-bit add weight 1, estimate min,
      threshold check, bounded memory sizing.
- [x] Add `RecordAccess` and `RecordAdmissionGated` to `memorycache.Cache` / `domain.Cache` and
      `AdmissionGated` to `domain.Stats`; ensure disabled gate returns `true` with no allocation/work.
- [x] Wire config defaults, `cacheFile` fields, YAML parsing and key-named validation for
      `cache.min_accesses` and `cache.access_window`; pass options in `cmd/cached/main.go`.
- [x] Update `ServePath`/`fill` to record access once and gate misses before sync/async fill; pass
      explicit skip semantics for stale refills and refresh; verify `cache: never`, oversized,
      `cache: always`, and `/api/refresh` interactions.
- [x] Update `dirListingRequest`/`fillListing` similarly for directory listings without breaking
      singleflight/render behavior or `cache: never`/`always` rules; ensure gated listings never
      reserve/store/count fills.
- [x] Add metrics/admin fields: `cached_admission_gated_total`, `/api/stats.admission_gated`,
      `/api/config` `min_accesses` and `access_window`; update metrics/docs tests.
- [x] Write unit/integration tests:
      - config defaults, parsing, valid values, and key-named errors for both knobs;
      - memorycache threshold N-1/N, disabled 0/1, epoch-boundary window reset, persistence across
        calls, saturation/collision behavior, clock injection, and concurrent race safety;
      - file serving sequence BYPASS/BYPASS/MISS/HIT as applicable, no reservation/loader below
        threshold, async >4MiB first request no loader, `cache: never`, oversized, `cache: always`,
        admin refresh, directory listings, stale path, normal HIT/MISS/BYPASS headers/bytes/rule
        counters;
      - `/api/config`, `/api/stats`, `/metrics` visibility and `AdmissionGated` counters.
- [x] Update `config.example.yaml`, README, new ADR, GLOSSARY/replay docs; leave production
      `config.yaml` unchanged.
- [x] Run verification commands and fix any regressions.

## Verification

- `go test -race ./...`
- `go vet ./...`
- `go test ./scripts/replay/ -run Parity -v`
- `make build` (or `go build ./...`)
- `bin/cached --check-config --config <temp config with server.root and cache.min_accesses: 2,
  cache.access_window: 5m>` (and verify an invalid value such as `min_accesses: 16` fails naming
  `cache.min_accesses`)
- Confirm default/config-example startup still disables the gate and existing behavior/tests pass
  unchanged; manually verify `/api/config` shows both knobs and `/metrics` exposes
  `cached_admission_gated_total`.
