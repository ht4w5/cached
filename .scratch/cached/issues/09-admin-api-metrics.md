# 09: Admin API + metrics

**What to build:** A separate admin listener gives operators a control plane and monitoring a Prometheus
endpoint: force-refresh/evict/flush individual or all entries, dump what the cache is keeping (and why),
read a stats snapshot, dump the effective config including compiled rules — and scrape bounded-cardinality
metrics including request latency split by serving decision. No authentication in v1 (private-mirror-VLAN
stance; README warning arrives with deploy artifacts).

**Blocked by:** 05 (refresh semantics), 06 (fill counters), 07 (config dump incl. compiled rules).

**Status:** resolved

- [x] `admin.listen` hosts `/healthz`, `/metrics`, and `/api/*`; JSON responses; zerolog request log on the admin router
- [x] `POST /api/refresh?path=<rel>`: cached+changed → evict + refill via the normal pipeline, returns immediately — `status: refreshed | refreshing | not_cached`; not cached → `not_cached` no-op
- [x] `POST /api/evict?path=<rel>` evicts one entry; `POST /api/flush` drops everything
- [x] `GET /api/entries` dumps cached entries (key, size, hits, bytes served, segment, modtime, last access) with `sort=bytes|hits|size|recent` and `limit=N`
- [x] `GET /api/stats` snapshots counters (hit ratio, bytes served, evictions, fill-mode counts, rule-decision counts, latency summary)
- [x] `GET /api/config` dumps the effective runtime config including compiled rules
- [x] `/metrics` (VictoriaMetrics exposition): decision counters (hit/miss/bypass/stale), bytes served cache vs disk, accounted+reserved bytes, entry count, evictions, fills by mode, rule-decision counters, per-shard accounted+reserved gauges, and a request-latency histogram labeled by decision
- [x] Cardinality is bounded: no per-file series exist
- [x] Config key: `admin.listen` (omit → admin+metrics disabled)

## Comments

- 2026-12-22 (implementation): all work TDD-first on branch `ticket/09-admin-api-metrics`, at the
  pre-agreed HTTP seam only (`internal/infra/httpapi/admin_test.go` + a real-child CLI test): the fixture
  composes origin/cache/rules/fileserver exactly like `cmd/cached`, drives traffic through the real main
  handler (behind the metrics middleware) and asserts every endpoint through the admin router — no
  private internals anywhere.
- **Seams added for the dump** (per the ticket's "public seam" guidance, no `domain.Cache` changes):
  `domain.Segment`/`EntryDump`/`ShardUsage` (new `domain/inspect.go`), `domain.Policy.Segment(e)` (one
  new method on the retention seam; wtinylfu answers window/probation/protected), and public
  `memorycache.Cache` methods `Entries()`/`Usage()`/`Flush()`. Flush is maintenance, not pressure: it
  clears stored entries without touching the eviction counter, and in-flight reservations complete
  normally (a loader that commits afterwards re-adds its entry). `domain.Entry` gained an atomic
  `lastAccess` (set at admission and on every completed HIT via `RecordHit`) — the recency `/api/entries`
  sorts by.
- **Refresh semantics** (GLOSSARY-faithful, in `internal/app/refresh.go`): never/uncached -> `not_cached`
  no-op; unchanged -> the forced stat *confirms* the stored entry (its revalidation window re-arms,
  no re-read) -> `refreshed`; changed -> evict + refill through the normal pipeline (singleflight and
  all), sync at/below `sync_fill_max` -> `refreshed` (next request HITs fresh bytes), async above ->
  `refreshing` (one background loader). Edge cases decided: origin gone -> evict + `not_cached` (the
  path is truly not cached anymore); refill refused (hard cap / retention / grown-again) -> `not_cached`.
  Directory listings are ticket 08's synthetic keys; refresh/evict take whatever key the cache seam
  holds today (root-relative file paths, leading slash tolerated) and will address listing keys
  unchanged once 08 lands.
- **Metrics architecture** (merger/ticket-10 note): one `*metrics.Set` per process (private, not the
  global registry) exposed via `set.WritePrometheus` — the same exposition path as the package-level
  `metrics.WritePrometheus`, but per-instance so tests never collide. Two recording paths: event-time =
  `Metrics.Middleware` around the main handler reads `Cached-Status` after the response and feeds
  `cached_request_duration_seconds{decision=...}` (classic le-buckets via `NewPrometheusHistogramExt`)
  plus the 1024-observation windows behind `/api/stats`' latency summary; scrape-time = every other
  series is `Set()` from ONE `Stats()+Usage()` snapshot per scrape (counters keep their exposition TYPE,
  gauges read a stashed snapshot), so `/metrics` and `/api/stats` can never disagree — the cache's
  atomics stay the single source of truth.
- **Metric names** (the registration seam for ticket 10): `cached_responses_total{decision}`,
  `cached_bytes_served_total{source="cache|disk"}`, `cached_evictions_total`,
  `cached_fills_total{mode}`, `cached_rule_decisions_total{decision=never_bypass|forced_admission|
  forced_fill|always_cap_refusal}`, `cached_entries`, `cached_accounted_bytes`, `cached_reserved_bytes`,
  `cached_shard_accounted_bytes{shard}` / `cached_shard_reserved_bytes{shard}` (one pair per configured
  shard), and **pre-registered at zero for ticket 10**: `cached_reconcile_drift_total` and
  `cached_integrity_failures_total` — increments are 10's; rename there if the sweep design prefers other
  names, but keep *some* pre-registration so scrapes stay stable.
- **Ticket 03's sendfile trade-off is resolved**: `countingWriter.ReadFrom` delegates to the underlying
  ResponseWriter's `io.ReaderFrom` (net/http's `*response` implements it — the sendfile/splice fast path)
  and counts through the returned n, falling back to a chunked copy when there is no fast path. The
  stats tests run over real TCP httptest servers, so the delegated path is covered end-to-end (disk bytes
  exact through sendfile territory).
- **Lifecycle**: `app.MultiServer` (new `internal/app/servers.go`) groups the main + admin
  `httpapi.Server`s — bind all or nothing (a later failure Closes the already-bound), serve concurrently
  (first fatal error wins), drain under one shared deadline. `app.Server` gained the `Close() error`
  method for the rollback. `server.go` itself is untouched: the admin listener is a second
  `httpapi.Server` built in `cmd/cached` only when `admin.listen` is set.
- Latency label order note for dashboards: the middleware records by decision *after* the response
  completes, so a decision's duration includes the full body write; 404/405 (no `Cached-Status`) are not
  observed, matching the cache's own counters.

## Answer

Admin API + metrics complete on branch `ticket/09-admin-api-metrics` (based on `spec/cached` tip;
`git merge spec/cached` is a no-op). All checklist items done TDD-first at the HTTP boundary:
`admin.listen` (omit = disabled) hosts `/healthz`, `/metrics`, and `/api/*` with JSON responses and a
zerolog request log; refresh follows the GLOSSARY semantics (`refreshed | refreshing | not_cached`),
evict/flush are observable through subsequent main-handler GETs, `/api/entries` sorts by
bytes|hits|size|recent with limits and reports segments, `/api/stats` snapshots every counter with a
per-decision latency summary, `/api/config` dumps the effective config incl. compiled rules, and
`/metrics` exposes bounded aggregates only (no per-file series, asserted). `gofmt`/`go vet` clean,
`go test -race ./...` green (also with `-count=3` on the httpapi package and `-count=5` on the CLI
child test). Seams and metric names for the ticket-10 merger recorded in `## Comments` above.

## Answer

Admin API + metrics merged to `spec/cached` in merge commit `8c75a80` ("merge: ticket 09 — admin API + metrics"), three-way reconciled with the already-landed ticket 08; gates green including re-run autoindex suites. Key facts: admin is a second `httpapi.Server` under `app.MultiServer` (bind all-or-nothing, shared drain); `/metrics` is a private VictoriaMetrics registry refreshed from ONE `Stats()+Usage()` snapshot per scrape (bounded cardinality asserted; `request_duration_seconds{decision=...}` via middleware); ticket 03's sendfile trade-off resolved (`countingWriter.ReadFrom` delegates to the sendfile path); pre-registered zero counters `cached_reconcile_drift_total` + `cached_integrity_failures_total` await ticket 10; refresh edge semantics (origin deleted → `not_cached`; cap-refused refill → `not_cached`) documented in `app/refresh.go`. Full metric-name list in `## Comments` above.
