# 10: Reconcile + opt-in integrity sweeps

**What to build:** The cache audits itself. A periodic sweep recomputes actual per-shard bytes against
the accounting counters and screams (error log + metric) on drift. Optionally, an operator can turn on
per-entry CRC32C checksums at admission, verified on a slower separate cadence — a corrupted entry gets
warned, counted, and auto-evicted. Both sweeps stay cheap: brief per-shard lock holds so serving never
stalls.

**Blocked by:** 09 (admin API + metrics — drift/integrity metrics surface there).

**Status:** resolved

- [x] Reconcile sweep (`cache.reconcile_interval`, default 1m): walks shards, recomputes actual accounted bytes, compares to atomic counters; drift → zerolog error + `cached_reconcile_drift_total` metric
- [x] Opt-in integrity mode (`cache.integrity_check`, default false): CRC32C computed at admission, verified on its own cadence (`cache.integrity_interval`, default 10m — deliberately slower than reconcile; hashing the whole cache every minute would burn CPU)
- [x] Mismatch → warn log + `cached_integrity_failures_total` metric + auto-evict of the corrupted entry
- [x] Injected-corruption test: an entry mutated after admission is detected and evicted by the sweep
- [x] Drift-detection test: an artificially desynced counter surfaces via the sweep
- [x] Sweeps hold shard locks briefly — a hammering load test shows no serving stalls during sweep runs
- [x] Config keys: `cache.reconcile_interval`, `cache.integrity_check`, `cache.integrity_interval`

## Comments

- 2026-12-22 (implementation): all work TDD-first on branch
  `ticket/10-reconcile-integrity-sweeps` (based on `spec/cached` tip; merge is a no-op), at the
  pre-agreed seams only — `internal/infra/memorycache/sweep_test.go` (the domain seam: drift and
  corruption injected through exported `domain.Entry` fields the tests legitimately hold, never private
  state), `internal/infra/httpapi/sweep_test.go` (the HTTP boundary: findings surface in the `/metrics`
  exposition parsed as text while the real Sweeper cycles, plus the hammering load), and the real-child
  CLI test for the lifecycle wiring.
- **Metric names kept as pre-registered** (ticket 09's seam): `cached_reconcile_drift_total` and
  `cached_integrity_failures_total` — the ticket body's `cached_accounting_drift` was superseded by the
  already-registered names, per the instruction to increment those or coordinate a rename (no rename
  needed). They now refresh in `Metrics.refresh()` from the same one-snapshot-per-scrape as every other
  scrape-time series; the cache's atomics stay the single source of truth (`Stats.ReconcileDrifts`,
  `Stats.IntegrityFailures` count every finding occurrence, so a persistent drift trends instead of
  blipping).
- **The audit seam is `domain.Auditor`** (new in `domain/inspect.go`, alongside `DriftFinding` /
  `IntegrityFinding`): `Reconcile() []DriftFinding` and `VerifyIntegrity() []IntegrityFinding` on the
  concrete `*memorycache.Cache` — deliberately NOT on `domain.Cache`, following ticket 09's dump-seam
  precedent (`Entries`/`Usage`/`Flush`). `app.Sweeper` speaks only `domain.Auditor`, keeping app's
  dependency direction domain-only.
- **Lock discipline, precisely:** `Reconcile` holds each shard's lock only to sum the entries' accounted
  bytes and read the counter — every accounting transition happens under that same lock, so the
  map-and-counter pair a sweep reads is consistent and a healthy cache can never cry wolf (asserted by
  concurrent-traffic tests). `VerifyIntegrity` holds the lock only to snapshot candidates, hashes
  **outside** the lock (entries are immutable after admission; hashing multi-GiB under a lock is exactly
  the stall the ticket forbids), then re-acquires briefly to evict — re-checking pointer identity so a
  concurrent replacement of the same key can never throw away fresh bytes.
- **Reconcile is report-only by design**: it never rewrites the counter — silently correcting would hide
  the bug the sweep exists to expose. An integrity eviction, like every invalidation, releases accounted
  bytes without counting a retention eviction.
- **Memory overhead choice (documented on the field)**: `domain.Entry.Checksum` is always present — one
  uint32 per entry, zero when integrity mode is off. Entry is already a pointer-bearing struct, so the
  GC's scan set does not change; a conditional struct shape would buy 4 bytes per entry at the cost of
  two code paths. Computed at admission in `shard.commit` with the package-level Castagnoli table.
- **Zero-interval semantics** (documented in `config.Cache` field comments): `reconcile_interval: 0s`
  disables the drift sweep; `integrity_interval: 0s` disables the verification sweep (the mode still
  computes checksums — an operator's explicit choice). Defaults 1m / false / 10m; key-named duration
  errors like every other cache knob; an explicit `integrity_check: false` is honored like `http.h2c`'s.
- **Sweeps ride the process lifecycle**: `app.Sweeper.Start(ctx)` (from the composition root, right
  before `app.Run`) returns a stop function that cancels and waits; `cmd/cached` calls it after `Run`
  returns on both the clean-shutdown and startup-failure paths, before the loader drain. A disabled
  configuration is a no-op start. The sweeper logs each enabled cadence at start (the CLI test asserts
  the 40ms-cadence lines against a real child process).
- **`/api/config` carries the three keys** (judgment call, flagged): the dump's documented contract is
  "every effective value", so `cacheJSON` gained `reconcile_interval` / `integrity_check` /
  `integrity_interval` — a field addition to an existing endpoint, not a new endpoint. No other admin
  surface changed; `/api/stats` was left alone per scope.
- **Log vocabulary is GLOSSARY-faithful**: messages say "reconcile sweep found accounting drift" (error)
  and "integrity sweep evicted a corrupted entry" (warn) — never "scrub"/"gc". Drift events carry
  `shard`/`counted_bytes`/`actual_bytes`; corruption events carry `key`/`size`.
- Follow-up for ticket 12 (deploy artifacts): `config.example.yaml` should include the three keys
  (reconcile_interval commented at its 1m default, integrity_check off, integrity_interval at 10m) so
  operators discover the opt-in; the README's GOMEMLIMIT guidance is unaffected.

## Answer

Reconcile + opt-in integrity sweeps complete on branch
`ticket/10-reconcile-integrity-sweeps` (merge with `spec/cached` is a no-op). The reconcile sweep
(`cache.reconcile_interval`, default 1m, zero disables) recomputes each shard's accounted bytes under
one brief lock hold and reports counter disagreements as error logs + `cached_reconcile_drift_total`;
integrity mode (`cache.integrity_check`, default off) stamps CRC32C at admission and its sweep
(`cache.integrity_interval`, default 10m, zero disables) verifies on that slower cadence, warn-logging,
counting `cached_integrity_failures_total`, and auto-evicting corrupted entries under a re-checked
brief hold. Both counters surface through the existing `/metrics` snapshot refresh; the three config
keys are typed with defaults and key-named validation; the sweeps start with the servers and are
waited on at shutdown. Tests at the pre-agreed seams: injected drift and corruption (through exported
entry fields) surface via the sweeps — domain seam for findings/eviction semantics, HTTP seam for
exposition, logs, and a no-stall hammering load with both sweeps at 2ms cadences; CLI seam for the
lifecycle. `gofmt`/`go vet` clean, `go test -race ./...` green (sweep suites re-run `-count=5`).

## Answer

Reconcile + opt-in integrity sweeps merged to `spec/cached` in merge commit `f94584f` ("merge: ticket 10 — reconcile + integrity sweeps"). All checklist items done TDD-first; gates green at the merge. Key facts: `domain.Auditor` seam (`Reconcile`/`VerifyIntegrity`) with findings types; reconcile is report-only under a consistent per-shard lock pair (zero false positives under concurrent traffic — pinned by tests); integrity hashes CRC32C outside the lock (entries immutable after admission), evicts under a re-checked identity hold; metric names kept exactly as pre-registered (`cached_reconcile_drift_total`, `cached_integrity_failures_total`); `0s` disables a sweep. Follow-up flagged for ticket 12: `config.example.yaml` should gain the three sweep keys. Details in `## Comments` above.
