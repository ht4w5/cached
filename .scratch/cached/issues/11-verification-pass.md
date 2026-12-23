# 11: Verification pass

**What to build:** Prove the spec's invariants hold under load: the whole suite races clean, the hit path
is allocation-tight, and a memory soak with more data than the cap plateaus exactly where the three-layer
scheme says it should — no OOM, no drift, no integrity alarms. An operator-runnable E2E script exercises
the full decision lifecycle end to end.

**Blocked by:** 08 (autoindex), 10 (reconcile + integrity sweeps — completes the feature set).

**Status:** resolved

- [x] `go test -race ./...` fully green; `go vet ./...` clean
- [x] Benchmarks: hit path ≤ 1 alloc/op (headers only); miss path dominated by the origin read; rules matcher scan negligible
- [x] Soak: fixture total > cap, hammered with requests incl. multi-GiB async-fill entries and `cache: always` rules; RSS plateaus ≤ cap + ~2GiB under `GOMEMLIMIT=cap+2GiB`; no OOM; no drift/integrity alarms
- [x] E2E script (curl): HIT→MISS→HIT and STALE sequences, `Range`, 304, autoindex (html + json), rules spot-checks, admin endpoints, `/metrics` exposition (latency histogram + per-shard gauges present), refresh statuses (`refreshed` / `not_cached` no-op)
- [x] Results documented for the operator to review

## Comments

Full evidence, reproduction commands, and the complete RSS table: **`docs/verification.md`**
(this file carries the summary).

**Gates**: `go test -race ./...` green, `go vet ./...` clean, `gofmt -l .` empty — before
this slice and after. New alloc/timing assertion tests skip under `-race` (raceon/raceoff
build-tag pair) and run in the plain suite.

**Benchmarks** (asserted via `testing.AllocsPerRun`, not just reported — `internal/infra/httpapi/bench_test.go`):
- hit path, window armed: **1 alloc/op** (the read-only body view; lookup/rule-match/respond
  allocation-free) — the PLAN's ≤ 1 target holds.
- hit path, default window: 5 allocs/op (1 body view + 4 inside the origin stat's os.FileInfo).
- full HTTP serving hit: 10 allocs/op, 651ns; net/http's own `ServeContent` baseline is
  7 allocs/433ns — cached adds ~3 allocs, ~220ns.
- miss (4MiB sync fill): **4.2MB/op, 12,200× the hit's bytes and 454× its time** — dominated
  by the origin read. BYPASS stream: 203µs/4MiB.
- rules: 20-rule full scan **311ns, 0 allocs** (first-match 8ns) — ~15% of the default
  serving hit, asserted `scan ≤ hit/4` and 0 allocs (`internal/infra/rules/bench_test.go`).

**Soak** (`go run ./scripts/soak -duration=120s`): cap 512MiB (32 shards → 16MiB quotas),
fixture 1.9GiB > cap, GOMEMLIMIT=2560MiB (cap+2GiB), 12 workers, ~60 reconcile (2s) and
~24 integrity (5s) cadences with `integrity_check: true`. RSS: warms to 859MiB, one GC
step at t=58s, then flat ~904MiB for the last minute — plateau gate (median band) holds;
accounted+reserved pinned at 394MiB ≤ cap every scrape; **drift 0, integrity 0 at every
scrape**; clean SIGTERM exit; 739,999 responses CRC32C-verified byte-for-byte, 0 mismatches.
Coverage counters prove the paths ran: 248k async fills, 2,968 evictions (churn), pin
admitted 62×, 320MiB `cache: always` file cap-refused **28,473×** (cap never overridable),
`cache: never` streamed 14,825×. Scaling documented: prod is 40GiB/days — this proves the
invariant shape (hard cap, plateau, zero drift/integrity) at host scale.

**E2E** (`scripts/e2e.sh`, recorded run **56 passed, 0 failed**): autoindex json **byte-matches
the committed nginx goldens** (root + empty/), 301, dotfile served-but-hidden, 404;
MISS→HIT→(modify)→STALE→HIT; Range 206 + exact slice; If-Modified-Since 304; html listing
shape/names; rules spot-checks (never→BYPASS×2, always-pin over cutoff → HIT + in
/api/entries, `revalidate: never` observable: HIT serves the stored old bytes after the
origin changed — the stat provably never ran); admin entries/stats/refresh (`refreshed` +
`not_cached` no-ops)/flush→MISS; /metrics histogram + per-shard gauges + zero drift/integrity;
exit 0 on SIGTERM. Exit non-zero on any failed check.

**Red-checks** (assertions watched failing before trusted): corrupted soak CRCs → CORRUPTION
gate fail; inverted drift gate → per-sample fail; inverted E2E STALE expectation → exit 1
naming the check; alloc budgets pinned at measured values after tripping deliberately-tight
bounds. The miss-ratio assertion also organically caught a bench fixture whose cap made the
4MiB fill unreservable (a BYPASS, not a miss) — the op now asserts its decision.

**Bugs found**: none in the service — no product code changed. Harness-side: soak's
`log.level: warn` hid the sweeper's Info startup lines (now `info`); the E2E helper passed
the URL to curl twice (`"$@" "$1"`) — fixed. The 30GiB-prod-scale numbers are ticket 12's
story (README/deploy); this ticket proves the invariant shape.

## Answer

Verification pass merged to `spec/cached` in merge commit `8e2cdcd` ("merge: ticket 11 — verification pass"). All checklist items proven with failing-capable assertions, not decorative reports: hit path 1 alloc/op (PLAN target holds; full serving hit 10 allocs vs net/http's own 7 baseline); miss dominated 12,200× by the origin read; 20-rule scan 311ns/0 allocs. Soak (cap 512MiB, GOMEMLIMIT 2560MiB, integrity ON, ~60 reconcile + ~24 integrity cadences): RSS flat ~904MiB after warm-up, accounted+reserved ≤ cap at every scrape, drift 0, integrity 0, 739,999 responses CRC32C-verified. E2E script `scripts/e2e.sh`: 56 passed / 0 failed, autoindex json byte-matches the committed nginx goldens. No product bugs found; full evidence in `docs/verification.md`.
