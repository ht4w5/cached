# Entry-list persistence and restart prefill

The cache is memory-only by default, so every restart starts cold and the first
traffic replays the origin read storm the cache exists to absorb. Persisting full
cache bytes (or per-key metadata/stats) would create a second storage layer,
consistency rules against origin mutation, and a disk footprint for data already
on the origin. The narrow useful middle ground is persisting only **which origin
files were cached, in retention-priority order**, and re-reading them.

## Decision

Add an opt-in restart prefill path, disabled by default
(`cache.entry_list_path: ""`):

- **Keys only, priority ordered.** `Cache.EntryListKeys()` snapshots stored
  origin-file keys in W-TinyLFU eviction order (window tail→front, then probation,
  then protected), least valuable first. Synthetic listing keys (`\x00index:`) are
  excluded — listings are generated content and regenerate lazily from their
  directory's mtime. Per-shard groups are concatenated; shards evict independently.
- **Versioned atomic file store.** `internal/infra/entrylist` writes a header line
  `{"version":1}` followed by one JSON-encoded key per line, streaming through a
  temp file in the target directory (`Sync` then `Rename`). Concurrent-temp cleanup
  and parent-directory fsync are best-effort; a failed save leaves the previous
  list intact. A missing file is a cold start (`domain.ErrEntryListNotFound`); a
  corrupt/unknown-version file is logged as a warning and also falls back to cold
  start, never failing startup.
- **Background, rate-limited prefill.** On startup the app `EntryList` runtime
  loads the list and prefills keys sequentially in persisted order, in the
  background, without blocking listen/readiness. `Cache.Prefill(key, file)` uses
  the same reserve-before-read pipeline, hard cap, reservation-budget safety net,
  integrity checksum, accounting, and last-committer-wins commit path as `Fill`,
  but bypasses admission/sketch and min-access-gate bookkeeping (prefill is not
  user traffic), leaves an already-stored key untouched without reading, reports
  `(nil,false,nil)` on refusal, and does not increment serving fill/rule/gate/
  reservation-refusal counters. Reads are paced by a context-aware byte-rate
  limiter: `cache.prefill_bytes_per_sec` defaults to `64 << 20` (64MiB/s); `0`
  disables pacing. Normal request fills and background loaders are not paced.
- **Current policy applies.** Prefill re-checks `cache: never` rules,
  `cache.max_entry_size` (overridable by `cache: always`), origin existence/type,
  and origin confinement via the normal source. Changed origins yield current
  bytes; missing/non-file/skipped keys are skipped and counted. Prefilled entries
  start with fresh stats (hits/bytes/timestamps reset); the persisted order is what
  preserves relative retention priority if the cap shrinks.
- **Snapshots and interruption safety.** Graceful shutdown saves the final list
  after servers drain and loaders/prefill stop; startup failure never saves (would
  clobber a valid list). Optional periodic snapshots are enabled by
  `cache.entry_list_interval` (default `0s` = disabled). Saving is skipped whenever
  prefill did not finish naturally, so a fast restart during prefill cannot
  overwrite the old list with a partial subset. Cancellation stops an in-flight
  paced read through the normal reservation-release path.
- **Observability.** Structured zerolog lifecycle messages (list load/missing/
  corrupt, start with total/rate, completion or interruption summary with
  loaded/bytes/skipped/failed/remaining/duration, save success/failure; per-key
  causes at debug only). Dedicated cache counters, never mixed with serving
  counters: `PrefillActive`, `PrefillTotal`, `PrefillRemaining`, `PrefillLoaded`,
  `PrefillBytes`, `PrefillSkipped`, `PrefillFailed`, `EntryListSaveErrors`.
  Exposed as `/api/stats.prefill` and bounded-cardinality Prometheus series
  (`cached_prefill_active`, `cached_prefill_keys`, `cached_prefill_remaining`,
  `cached_prefill_loaded_total`, `cached_prefill_bytes_total`,
  `cached_prefill_skipped_total`, `cached_prefill_failed_total`,
  `cached_entry_list_save_errors_total`) refreshed from one snapshot per scrape;
  the tracked Grafana dashboard includes prefill state/progress/outcomes panels.

## Consequences

- Opt-in default preserves cold-start behavior and existing configs; no new
  dependencies. Configuration errors are key-named; an interval without a path
  emits a coupling warning.
- Persisted keys are untrusted input: they still pass origin confinement and
  current rule checks, so a corrupt/hostile list cannot escape the root or bypass
  `cache: never`.
- A prefill interrupted by shutdown leaves `PrefillActive=false` with
  `PrefillRemaining>0`, keeping the interruption observable; logs record the same.
- Full cache-byte snapshots, persisted per-entry stats/segments/sketch state, and
  list encryption/authentication remain out of scope.
