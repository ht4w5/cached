# Plan: store the cache entry list and prefill on restart

Status: ready for review

## Context

The cache is memory-only today: every restart starts cold, so the first traffic
replays the origin read storm the cache exists to absorb. `.scratch/cached/spec.md`
lists warm-up persistence as out of scope and `README.md` documents cold restarts.

This change adds a narrow, opt-in prefill path:

- persist only the **list of cached origin-file keys** (no file bytes, no persisted
  stats or metadata) in eviction-priority order;
- on startup, **prefill** those keys back into the cache from the origin in the
  background, without blocking listening/readiness and without counting as user
  traffic.

Confirmed decisions:

1. Keys only, ordered least-valuable first (eviction order); prefilled entries start
   with fresh stats.
2. Atomic save on graceful shutdown; optional periodic snapshot via
   `cache.entry_list_interval` (0 disables periodic saves).
3. Prefill runs in the background after startup, is bounded/cancellable, never
   delays readiness, and is byte-rate-limited (default 64MiB/s, configurable,
   0 disables) so a restart prefill cannot overwhelm the origin disk.
4. Only origin files are persisted/prefilled; generated listings (`\x00index:` keys)
   are excluded and regenerate lazily. Prefill respects current rules (`cache: never`,
   `max_entry_size`, `cache: always` override), bypasses the min-access gate and cold
   sketch admission, and still honors the hard cap / reservation budget safety net.
5. Config surface: `cache.entry_list_path` (empty = disabled, default off),
   `cache.entry_list_interval` (default 0s), and `cache.prefill_bytes_per_sec`
   (size form, e.g. `64MiB`; default 64MiB/s, `0` disables the rate limit).
6. Prefill is observable through bounded-cardinality Prometheus metrics,
   `/api/stats`, and structured lifecycle logs (progress, outcomes, rate, save
   errors), without changing readiness/health or serving counters.

## Approach

### 1. Cache prefill seam (`domain` + `memorycache`)

Add two cache operations to `domain.Cache` (or a small `domain.PrefillCache`
interface embedded by `Cache`; no other `domain.Cache` implementations exist):

- `EntryListKeys() []string` — snapshot stored **origin-file** keys in retention
  eviction order, least valuable first. Each shard's keys are emitted in victim
  order (`window` tail→front, `probation` tail→front, `protected` tail→front),
  skipping synthetic listing keys (`domain.IsListingKey`). Concatenating per-shard
  groups is fine: shards evict independently.
- `Prefill(key string, f File) (*Entry, bool, error)` — prefill one entry using the
  existing reserve-before-read pipeline, with these differences from `Fill`:
  - no `Policy.Admit` / sketch access and no admission-gate bookkeeping (prefill is
    not user traffic);
  - if the key is already stored (a request filled it first), skip without reading;
  - still stats/reserves/reads under the reservation protocol; respects the hard cap
    and reservation budget; returns `(nil, false, nil)` when not stored;
  - still commits through the normal shard commit path, so integrity checksums,
    accounting, timestamps, and last-committer-wins behavior are unchanged;
  - does not increment fill, rule-decision, gate, or reservation-refusal serving
    counters. Pressure evictions caused by prefilling into a smaller cap still count
    normally.

Add a small `KeysInEvictionOrder()`-style method to `domain.Policy`/`wtinylfu`
(or equivalent on the policy passed to shards) to expose the ordered keys. Add
`domain.IsListingKey(key string) bool` next to `ListingKey`.

### 2. Entry-list file store (`internal/infra/entrylist`)

Implement a domain store seam (e.g. `domain.EntryListStore` with `Load() ([]string,
error)` and `Save(keys []string) error`) as a file-backed implementation:

- **Format**: versioned, line-oriented JSON stream: first line a header object
  (`{"version":1}`), then one JSON-encoded key string per line. JSON escaping keeps
  arbitrary path bytes safe; streaming avoids building a 10M-key JSON array in memory.
- **Load**: missing file is a cold-start condition (distinguishable error/wrapper);
  malformed header, unknown version, truncated line, or non-string value returns an
  error for the caller to log and fall back to cold start.
- **Save**: atomic replace — temp file in the same directory, buffered write, flush,
  `Sync`, close, `Rename` over the target; remove temp on failure; best-effort fsync
  of the parent directory. Old list survives a failed/interrupted save. Use a
  conventional world-readable mode unless existing config conventions suggest
  otherwise.
- No new dependencies (stdlib `encoding/json`, `bufio`, `os`, `path/filepath`).

### 3. Background prefill + periodic save (`internal/app/entrylist.go`)

Add an app runtime component (e.g. `EntryList`) over `*FileServer`, the cache, the
store, logger, and interval:

- **No path configured**: composition root skips constructing it; behavior is exactly
  today's cold start.
- **`Start(ctx)`**: launches one goroutine (bounded concurrency = sequential; this
  preserves persisted priority order exactly and avoids a restart read storm) until
  the returned stop function cancels and waits — mirroring `Sweeper.Start`.
  1. `Load()` the key list. Missing → log info/debug and continue with no keys.
     Corrupt/unreadable → warn, continue cold, and disable saves for that lifetime
     so the unreadable file is preserved (never fail startup).
  2. For each key in order, while `ctx` is active:
     - map key to URL path (`"/" + key`); check `rules.Never(urlPath,
       PathTypeFile)` — skip `cache: never` paths;
     - `src.Stat(key)` — skip `fs.ErrNotExist`/non-files; other errors count failed;
     - `rules.Match(urlPath, st.Size, PathTypeFile)` — skip `cache: never`;
       skip over `maxEntrySize` unless `cache: always`;
     - `src.Open(key)`, wrap with existing `cancelableFile` and a context-aware
       **byte-rate limiter**, call `cache.Prefill`, close handle;
     - count loaded / skipped / failed; log one info summary at completion (no
       per-key spam; debug for causes).
  3. Mark prefill complete (true only when the pass finished naturally; interrupted
     prefill stays incomplete).
  4. If `interval > 0`, tick and save snapshots until stopped.
- **Rate limit**: `cache.prefill_bytes_per_sec` caps the aggregate origin read rate
  for prefill only (prefill is sequential, so a small paced reader wrapping the
  origin handle suffices). Read at most a small chunk (e.g. 64KiB), then sleep
  until the byte budget catches up; honor `ctx` while sleeping/reading so shutdown
  stays immediate. Implement with stdlib timing (no new dependency); `0` bypasses
  the pacing reader. Normal request fills and loaders are not rate-limited.
- **Save policy**: `SaveSnapshot()` snapshots `cache.EntryListKeys()` and calls
  `store.Save`. Skip saving whenever prefill is incomplete — a fast restart during
  prefill must not overwrite the persisted list with a partial subset. Log save
  failures at error level without crashing. Periodic saves and final save use the
  same path.
- Loaded keys are untrusted input: they still flow through `src` confinement and
  current rule checks, so a corrupt/hostile list cannot escape the root or bypass
  `cache: never`.

### 4. Prefill observation

Prefill is background work that can run for minutes under the rate limit, so it
needs the same observation discipline as serving without per-key cardinality:

- **Structured logs (zerolog)**:
  - list load: info/debug when missing (cold start), an `"entry list loaded"` log with path
    and key count when present; warn with path/error on corrupt/unreadable list;
  - prefill start: one info line with `total_entries`, `rate_bytes_per_sec`;
  - completion/cancellation: one info/warn summary with `loaded`, `bytes`,
    `skipped`, `failed`, `remaining`, `duration` (cancellation preserves the
    remaining count so a fast restart is diagnosable);
  - saves: info on final save (`entries`, path), warn/error with path/err on
    periodic or final save failure (never crash);
  - per-key skip/failure causes at debug only (no per-key info/warn spam).
- **Cache counters (`domain.Stats`)**: add dedicated prefill fields so they never
  mix with serving counters:
  - `PrefillActive bool`, `PrefillTotal int64`, `PrefillRemaining int64`;
  - `PrefillLoaded int64` (entries stored), `PrefillBytes int64` (bytes prefetched),
    `PrefillSkipped int64` (policy/missing/non-file/already-stored/not-stored),
    `PrefillFailed int64` (open/read/unexpected errors);
  - `EntryListSaveErrors int64` (failed snapshot saves).
  Add cache record methods (same pattern as `RecordFill` / `RecordRuleDecision`):
  `RecordPrefillStart(total)`, `RecordPrefillResult(kind, bytes)` (loaded / skipped /
  failed, decrements remaining), `RecordPrefillStop()` (active=false; leaves
  remaining so an interrupted pass is visible), `RecordEntryListSaveError()`.
  `PrefillResult` kinds are an enum, no key labels.
- **Prometheus metrics** (bounded cardinality, registered pre-zeroed in
  `NewMetrics`, refreshed from the same `Stats()` snapshot so `/metrics` and
  `/api/stats` cannot disagree):
  - `cached_prefill_active` gauge, `cached_prefill_keys` gauge (list size),
    `cached_prefill_remaining` gauge;
  - `cached_prefill_loaded_total`, `cached_prefill_bytes_total`,
    `cached_prefill_skipped_total`, `cached_prefill_failed_total`,
    `cached_entry_list_save_errors_total` counters.
- **Admin `/api/stats`**: add a nested `prefill` object
  (`active`, `total`, `remaining`, `loaded`, `bytes`, `skipped`, `failed`,
  `save_errors`) alongside `fills`/`rule_decisions`; disabled/no-list runs report
  zero values with `active: false`. `/api/entries` already lists prefilled entries
  like any others (no per-entry marker needed).
- Existing serving/fill/rule/gate counters stay untouched by prefill; tests pin
  both the new prefill observation and that separation.

### 5. Composition and shutdown ordering (`cmd/cached/main.go`)

- When `cache.entry_list_path` is non-empty, construct `entrylist.New(path)` and the
  app `EntryList`, then start it with the process context before `app.Run` (it runs
  in the background; it never blocks listening or readiness).
- After `app.Run` returns (servers drained), stop the entry-list goroutine, sweeps,
  and loaders so no prefill/loader mutates the cache, then call the final snapshot
  save when `Run` exited normally. Do not save on startup failure (would clobber a
  valid list with an empty cache).
- Prefill uses the same graceful-shutdown cancellation as async loaders: signal
  cancellation stops an in-progress origin read through its normal
  reservation-release path.

### 6. Configuration, admin dump, docs

- New `config.Cache` fields and defaults:
  - `EntryListPath string` ← `cache.entry_list_path` (`""`, disabled);
  - `EntryListInterval time.Duration` ← `cache.entry_list_interval` (`0s`);
  - `PrefillBytesPerSec int64` ← `cache.prefill_bytes_per_sec` (default
    `64 << 20`, accepts size strings like `64MiB`; `0` disables pacing; negative/
    invalid rejected with key-named errors).
- Validate via existing helpers: negative interval error; path trimmed/empty disables.
  Add a non-fatal coupling warning when `entry_list_interval > 0` but
  `entry_list_path` is empty (interval is inert).
- Expose all three keys in the effective config dump (`/api/config`'s `cacheJSON`)
  and update `config.example.yaml`.
- Update `README.md` (memory-only/cold-on-restart wording; document the optional
  entry-list/prefill path, its prefill rate limit, and the new prefill metrics/stats),
  `GLOSSARY.md` (add **Entry list** and **Prefill** terms), add
  `docs/adr/0007-entry-list-prefill.md` recording the keys-only/background/
  rate-limited/best-effort/observable decision, and update the stale
  out-of-scope/cold-start lines in `.scratch/cached/spec.md` to reflect the opt-in
  feature.
- The `/api/stats` prefill JSON and metric names are documented next to the existing
  admin/metrics documentation; no new endpoint or health/readiness behavior change.

### 7. Grafana dashboard update (`deploy/grafana`, dashboarding skill)

Update the tracked operational dashboard for the new prefill metrics, following the
`dashboarding` skill workflow (JSON authoring, `jq` validation, API push + GET
verification when a Grafana stack/token is available):

- Extend `deploy/grafana/cached-overview.json` (keep uid `cached-overview`,
  schemaVersion 41, datasource template `${datasource}`, and `job=~"$job"` filters):
  - new unique panel IDs after 28, placed after the reservation-budget block and
    before Build info (shift Build info's `gridPos.y` accordingly, keeping the
    24-column grid and existing panel styling conventions);
  - **Prefill active** stat: `max(cached_prefill_active{job=~"$job"})`, value
    mappings 0 → `idle`, 1 → `running`;
  - **Prefill remaining keys** stat: `max(cached_prefill_remaining{job=~"$job"})`;
    optional **Prefill total keys** using `max(cached_prefill_keys{job=~"$job"})`;
  - **Prefill bytes (total)** stat:
    `sum(cached_prefill_bytes_total{job=~"$job"})`, human-readable bytes unit;
  - **Entry-list save errors (total)** stat:
    `sum(cached_entry_list_save_errors_total{job=~"$job"})`, thresholds/warn color
    when non-zero;
  - **Prefill progress** timeseries:
    `max(cached_prefill_keys{job=~"$job"})`,
    `max(cached_prefill_remaining{job=~"$job"})`, and
    `sum(cached_prefill_loaded_total{job=~"$job"})` (legend labels total/remaining/
    loaded; unit `short`);
  - **Prefill outcomes rate** timeseries: `rate()` over `$__rate_interval` for
    `cached_prefill_loaded_total`, `cached_prefill_skipped_total`,
    `cached_prefill_failed_total`, and `cached_entry_list_save_errors_total`
    (legend names distinct; unit `ops` for entries/s or note save errors as events).
  - Keep all expressions bounded-cardinality (no per-key labels).
- Update dashboard `description` string and `deploy/grafana/README.md` panel list to
  mention restart prefill state/progress/outcomes and entry-list save errors.
- Verification with the skill workflow: `jq empty` both payloads/structure, unique
  panel IDs, then when a Grafana URL/token is configured push via
  `POST /api/dashboards/db` (`overwrite: true`) and verify the returned `version`
  plus a `GET /api/dashboards/uid/cached-overview` checking title/panel count; if no
  stack is available, commit the validated JSON and record the offline checks.

## Files to modify

New:
- `internal/infra/entrylist/file.go` — versioned atomic file store.
- `internal/infra/entrylist/file_test.go` — round-trip/format/corruption/atomic-failure tests.
- `internal/app/entrylist.go` — background prefill + snapshot saver lifecycle,
  including the paced reader for prefill bytes.
- `internal/app/entrylist_test.go` — prefill behavior, rules, ordering, rate limit, cancellation, save-skip tests.
- `docs/adr/0007-entry-list-prefill.md` — decision record.

Changed:
- `internal/domain/cache.go` — `EntryListKeys` / `Prefill` on the cache seam, Stats
  prefill fields, `PrefillResult` enum, and record methods/docs.
- `internal/domain/policy.go` — ordered-key accessor on policy seam.
- `internal/domain/index.go` — `IsListingKey`.
- `internal/domain/entrylist.go` (or `inspect.go`) — store interface.
- `internal/infra/memorycache/wtinylfu.go` — eviction-order key walk.
- `internal/infra/memorycache/cache.go` — `EntryListKeys`, `Prefill` + prefill path in `fill` (skip admission/sketch, skip existing key), prefill/save observation counters.
- `internal/infra/memorycache/cache_test.go` / `wtinylfu_test.go` — seam tests for prefill and ordering.
- `internal/infra/config/config.go` — typed keys, defaults, validation, coupling warning, `config.Cache` fields.
- `internal/infra/config/config_test.go` — defaults/parsing/validation/warning tests.
- `internal/infra/httpapi/admin.go` — `cacheJSON` fields + `configDump` values; `/api/stats` prefill object.
- `internal/infra/httpapi/admin_test.go` — `/api/config`, `/api/stats` expectations and prefill/zero cases.
- `internal/infra/httpapi/metrics.go` — register/refresh prefill and save-error series from the Stats snapshot.
- `internal/infra/httpapi/metrics_test.go` (or existing admin/bench tests) — metric names/values, zero initialization, and `/metrics` vs `/api/stats` agreement.
- `cmd/cached/main.go` — compose/start/stop/save wiring.
- `config.example.yaml` — documented keys at defaults.
- `deploy/grafana/cached-overview.json` — new prefill/entry-list stat/timeseries panels
  and description; shift Build info grid position.
- `deploy/grafana/README.md` — panel list update for prefill observation.
- `README.md`, `GLOSSARY.md`, `.scratch/cached/spec.md` — doc updates.

## Reuse

- Reserve-before-read pipeline: `memorycache.fill`, `shard.reserve/release/commit`,
  `accountedBytes`, integrity checksum in `shard.commit`.
- Retention order: `wtinylfu.Victim` segment/list order (window, probation, protected
  tails→fronts); `domain.ListingKey` for filtering synthetic keys.
- Cancellation: `app.cancelableFile` and the `Sweeper.Start(ctx)` stop-and-wait
  goroutine pattern.
- Rules/source checks: `FileServer`'s existing `rules.Never` / `rules.Match`,
  `src.Stat` / `src.Open`, `maxEntrySize`, `domain.PathTypeFile`, `cancelableFile`.
- Config plumbing: `applyDuration`, `pick`, `ParseSize`, `cacheCouplingWarnings`,
  `configJSON` / `configDump`, `--check-config` path.
- Observation plumbing: `domain.Stats` snapshot in `Metrics.refresh()` (one snapshot
  per scrape, pre-zeroed registered series), `RecordFill` / `RecordRuleDecision`
  pattern for cache-side counters, `admin.handleStats` JSON pattern.
- Cancellation: reuse `cancelableFile` semantics inside the paced prefill reader so
  sleeps and reads abort on context cancel.
- No new modules/dependencies.

## Steps

- [x] Add `IsListingKey` and cache/policy prefill seam (`EntryListKeys`, `Prefill`);
      implement in `memorycache` with an admission-skipping fill mode that does not
      touch sketch/gate/serving counters, preserves accounting/cap invariants, and
      skips existing keys.
- [x] Implement `internal/infra/entrylist` versioned line-JSON store with atomic
      save/load/error semantics and tests.
- [x] Implement `app.EntryList`: load, ordered cancellable prefill through
      rules + confined origin, paced prefill reader honoring
      `cache.prefill_bytes_per_sec`, prefill-complete tracking, periodic/final
      atomic snapshot saves that skip while prefill is incomplete, structured
      lifecycle logs, and tests.
- [x] Add prefill observation: `domain.Stats` fields/record methods, memorycache
      counters, Prometheus series in `Metrics`, nested `/api/stats` prefill object,
      plus tests for zero/active/completed/canceled states and separation from
      serving counters.
- [x] Extend config with `entry_list_path` / `entry_list_interval` /
      `prefill_bytes_per_sec`, defaults, validation, coupling warning,
      `/api/config` dump, and config tests.
- [x] Wire composition root: construct only when path set, start background
      prefill, stop before final snapshot after successful shutdown, never save on
      startup failure.
- [x] Update `config.example.yaml`, `README.md`, `GLOSSARY.md`, ADR-0007, and
      `.scratch/cached/spec.md` lifecycle notes.
- [x] Update dashboard artifacts for the new prefill metrics: add state/progress/
      outcomes/save-error panels with unique IDs and shifted layout, update descriptions/
      README, validate JSON with `jq`, and verify via Grafana API push/GET when available.
- [x] Add integration test at HTTP/app seam: run cache/fixtures, persist list,
      restart with fresh cache, verify prefilled entries are HIT and rules/cap are
      respected.

## Verification

- `go test -race ./...`, `go vet ./...`, `gofmt -l .` (clean).
- Unit/integration coverage to assert:
  - store round-trip with ordinary/unicode/escaped keys; missing = cold start;
    corrupt/unknown-version/truncated = error; failed save preserves old list;
  - prefill skips listing keys, `cache: never`, oversized entries without
    `cache: always`, missing/non-file origins; respects current origin bytes/rules;
    never exceeds cap; honors reservation budget;
  - prefill reads are paced by `cache.prefill_bytes_per_sec` (observable with a
    small synthetic rate; cancellation still immediate), and 0 disables pacing;
  - persisted/prefilled priority order keeps higher-priority keys under a smaller cap;
  - prefill does not advance fill/rule/gate/sketch serving counters;
  - observation: `/api/stats` prefill object and `/metrics` series show active/total/
    remaining/loaded/bytes/skipped/failed (and save errors) correctly for disabled,
    active, completed, and canceled prefill; `/metrics` and `/api/stats` agree from
    the same snapshot; logs include the completion summary and error paths;
  - interrupted prefill never overwrites the persisted list; periodic save works;
  - config defaults/parser/warning and `/api/config` expose the new keys.
- Manual/process smoke:
  1. `make build`, run with `cache.entry_list_path` set; request files until cached,
     confirm `Cached-Status: MISS` then `HIT` and `/api/entries` lists them.
  2. Graceful SIGTERM; confirm list file exists and is atomically replaced.
  3. Restart; confirm background prefill loads entries (log summary) at the configured
     rate, `/api/stats` shows `prefill` progress/completion and `/metrics` exposes
     `cached_prefill_*` + `cached_entry_list_save_errors_total`, a subsequent GET is
     `HIT` without an origin read, and `/api/entries` shows them.
  4. Restart during prefill (or with a corrupt list); confirm process still starts
     and serves cold/bypass without crashing, and the list is not truncated.
  5. `cached --check-config --config config.example.yaml` exits 0; interval without
     path prints the coupling warning.
- Dashboard verification:
  - `jq empty deploy/grafana/cached-overview.json` and check panel IDs are unique;
  - confirm every new panel expression references a series registered by
    `internal/infra/httpapi/metrics.go` and uses `${datasource}` / `job=~"$job"`;
  - if a Grafana stack/token is configured, push with the dashboarding skill's
    `POST /api/dashboards/db` (`overwrite: true`) and GET
    `/api/dashboards/uid/cached-overview` to verify version increment, title, panel
    count, and that the new prefill panels are present; otherwise record the committed
    JSON validation and note the API push as operator follow-up.
