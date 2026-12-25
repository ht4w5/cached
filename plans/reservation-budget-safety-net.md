# Reservation-budget safety net

## Context

The cache enforces the hard cap (`accounted + reserved <= cache.max_size`) with
reserve-before-read fills, but in-flight reservations can still consume nearly
the entire cap during a crawler/load burst (observed: 68.3 GB reserved vs
0.36 GB accounted on a 64 GiB cache). Committed entries are then evicted to
satisfy reservations, every entry churns, and hit rate collapses (~6% recent,
entries age <50s).

Goal: add an optional per-shard in-flight reservation budget that refuses new
reservations **before** evicting any committed entry. A budget-refused fill is
treated as "not stored": normal fills return `(nil, false, nil)`, forced fills
fall back to streaming, no HTTP 500 is surfaced, and committed entries continue
serving `HIT`s. The hard-cap invariant remains absolute and unchanged. With the
default ratio `0`, all current behavior is preserved.

## Approach

### Configuration

- Add `cache.max_reserved_ratio` under `cache:` in config, default `0`
  (disabled).
- Valid values: `0` or strictly `0 < ratio < 1`. Reject negative values, `>= 1`,
  `NaN`, `Inf`, and non-numeric values with a key-named error
  (`cache.max_reserved_ratio: ...`). Accept `-0.0` as disabled `0`. Accept a
  positive ratio whose floored per-shard budget is `0`, documenting that such a
  budget refuses every fill.
- Per-shard budget = `floor(shard quota * max_reserved_ratio)`, where
  `shard quota = max_size / shards`. E.g. 64 GiB / 8 shards = 8 GiB/shard;
  ratio `0.25` gives a 2 GiB/shard budget (16 GiB cache-wide).
- Add a startup/`--check-config` coupling warning when the budget is enabled and
  the per-shard budget is below `cache.max_entry_size + domain.EntryOverhead`
  (mirroring the existing `max_entry_size` vs shard-quota warning; the message
  notes that actual key bytes make the exact fit threshold slightly higher).
  Emit both warnings independently when both conditions apply — they describe
  distinct constraints and fixes. No per-refusal runtime log: refusals are
  observable only through the aggregate counter/metrics/stats.
- Expose effective `max_reserved_ratio` in `/api/config`. Config remains
  restart-only like other cache knobs. Do not modify production `config.yaml` or
  deployment files.

### Memorycache reservation budget

- Add `MaxReservedRatio float64` to `memorycache.Options`, validate in `New`
  including `math.IsNaN`/`math.IsInf` with an error naming `max_reserved_ratio`,
  and store the resolved per-shard budget on each shard.
- In `shard.reserve(need)` (under the shard lock):
  1. Keep the existing `need > quota` refusal first (hard-cap refusal, never
     counted as a budget refusal).
  2. If the budget is enabled and `current reserved + need > budget`, refuse
     immediately with a budget outcome.
  3. The budget check happens **before** the eviction loop and must not call
     `s.evict` / remove any committed entry.
  4. On success, keep existing behavior: reserve from free capacity, otherwise
     evict victims until it fits, then add the reservation.
  5. Budget refusals leave accounting, entries, and evictions unchanged (no
     drift, no pressure eviction count).
- Existing release paths (read error, grew mid-read, shutdown cancellation) stay
  unchanged and continue releasing reservations correctly.
- Keep `policy.Admit` before `reserve` (existing order): a budget-refused fill
  still records its access/sketch bookkeeping but evicts and commits nothing.
- Add a cache-level atomic counter (option A) incremented in `Cache.fill` when
  `reserve` reports a budget refusal: exactly once per refused fill reservation
  for both normal and forced fills. It does not increment for `need > quota`
  hard-cap refusals or normal admission-policy rejections.

### Fill behavior

- Normal `Cache.Fill`: on budget refusal return `(nil, false, nil)`; caller
  streams from origin as `BYPASS` via the existing not-stored fallback.
- `Cache.FillAlways` (`cache: always`): the reservation safety net still applies.
  On budget refusal, return a new `domain.ErrReservationRefused` sentinel
  (leaving `domain.ErrCapRefused` semantics unchanged for hard-cap refusals).
  Handle it in `internal/app/coalesce.go` (`fillEntry`) as the existing stream
  fallback — no HTTP 500, no `RuleAlwaysCapRefusals` increment, dedicated
  reservation refusal counter still increments once. Existing forced-fill
  accounting (`RuleForcedFill`) remains as-is.
- Stale refills, sync fills, async loaders, and directory-listing fills all flow
  through `Cache.Fill` / `FillAlways`; ensure they all respect the budget without
  changing the `min_accesses` gate behavior. Do not add an async-loader
  concurrency limit; note it as a possible follow-up.

### Observability

- Add `ReservationRefusals int64` to `domain.Stats`.
- Add `/api/stats` JSON field `reservation_refused` and per-scrape metric
  `cached_reservation_refused_total`, refreshed from the same cache snapshot in
  `Metrics.refresh` so `/metrics` and `/api/stats` never drift.
- Increment only for budget-refused fill reservations.

### Documentation

- Update `config.example.yaml` with documented `max_reserved_ratio` (default
  `0`; production recommendation e.g. `0.25`; per-shard budget math; note that
  the budget should be `>= max_entry_size + entry overhead + key bytes`).
- Update `README.md` cache section with safety-net rationale, semantics, and
  suggested value.
- Add `docs/adr/0006-reservation-budget-safety-net.md` noting this is an
  availability guard outside W-TinyLFU policy; ratio `0` behavior is unchanged;
  replay/retention parity tests are unaffected; note async-loader concurrency
  limiting as a possible follow-up.

## Files to modify

- `internal/domain/cache.go` — `Stats.ReservationRefusals`,
  `ErrReservationRefused`, update `Cache`/`Fill`/`FillAlways` docs.
- `internal/infra/memorycache/shard.go` — per-shard budget and reservation
  outcome; budget check before eviction.
- `internal/infra/memorycache/cache.go` — `Options.MaxReservedRatio`, validation,
  budget propagation, counter, `fill`/`FillAlways` behavior.
- `internal/infra/memorycache/account.go` — only if a budget helper is needed.
- `internal/infra/config/config.go` — parse/validate `cache.max_reserved_ratio`,
  `Cache.MaxReservedRatio`, default `0`, NaN/Inf rejection, coupling warning.
- `cmd/cached/main.go` — pass `cfg.Cache.MaxReservedRatio` into
  `memorycache.Options`.
- `internal/app/coalesce.go` — handle `ErrReservationRefused` as stream fallback
  without counting a hard-cap refusal.
- `internal/infra/httpapi/admin.go` — `cacheJSON.MaxReservedRatio` and
  `statsJSON.ReservationRefused`.
- `internal/infra/httpapi/metrics.go` — register/refresh
  `cached_reservation_refused_total` from the cache snapshot.
- Test fixtures constructing options from config (`internal/infra/httpapi/admin_test.go`,
  `internal/infra/httpapi/sweep_test.go`, and any other config-driven fixture)
  — propagate `MaxReservedRatio`.
- Tests: `internal/infra/memorycache/*_test.go`,
  `internal/infra/config/config_test.go`,
  `internal/infra/httpapi/*_test.go`.
- Docs: `config.example.yaml`, `README.md`,
  `docs/adr/0006-reservation-budget-safety-net.md`.

## Reuse

- Existing `shard.reserve` / `evict` / `remove` / `release` and `account`
  atomics.
- Existing retention validation pattern in `resolveRetention`
  (`internal/infra/memorycache/wtinylfu.go`) for key-named option errors.
- Existing config scalar parsing and ratio validation for `window_ratio` and
  `protected_ratio` in `internal/infra/config/config.go`, plus
  `cacheCouplingWarnings`.
- Existing `domain.ErrCapRefused` handling in `internal/app/coalesce.go`.
- Existing `Metrics.refresh` snapshot path, `/api/config` and `/api/stats` JSON
  patterns.
- Existing `scripts/replay/parity_test.go` (ratio `0` default preserves parity).

## Steps

- [x] Domain: add `Stats.ReservationRefusals`, `ErrReservationRefused`, and
  document reservation-budget behavior.
- [x] Memorycache: add option validation, per-shard budget, reserve outcome
  distinguishing hard-cap vs budget refusal, cache-level refusal counter, and
  fill behavior for normal/forced paths; preserve release paths.
- [x] Config: parse/validate `cache.max_reserved_ratio` with default `0` and
  key-named errors for negative/`>=1`/NaN/Inf/non-numeric; add (and wire)
  start/`--check-config` warning when budget `< max_entry_size + EntryOverhead`
  (independent of the existing max_entry_size warning); pass through
  `cmd/cached/main.go` and test fixtures; expose in `/api/config`.
- [x] App: handle `domain.ErrReservationRefused` in `coalesce.go` as stream
  fallback without HTTP error or hard-cap refusal counter.
- [x] Observability: wire `Stats`, `/api/stats.reservation_refused`, and
  `cached_reservation_refused_total` via the snapshot refresh path.
- [x] Tests: config parsing/validation/default, `/api/config`, example docs,
  both coupling warnings (including simultaneous emission);
  memorycache disabled/refusal/no-eviction/single-need-over-budget/release/
  hard-cap/invariant/race tests; app/HTTP hot-entry survival, normal/sync/async/
  directory-listing paths, `FillAlways` fallback, metrics and stats parity.
- [x] Docs: `config.example.yaml`, `README.md`, ADR-0006.
- [x] Run full verification.

## Verification

- [x] `go test -race ./...`
- [x] `go vet ./...`
- [x] `go test ./scripts/replay/ -run Parity -v`
- [x] `make build`
- [x] `bin/cached --check-config --config <temp config with max_reserved_ratio: 0.25>`

Acceptance criteria: ratio `0` leaves all existing behavior and tests unchanged;
ratio `0.25` prevents a reservation storm from exceeding 25% of each shard's
quota; committed entries remain and serve HITs; excess fills stream BYPASS with
no HTTP errors or accounting drift; the new counter/metric/stat exposes refusals.
