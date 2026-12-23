# Verification results (ticket 11)

This is the operator-facing record of the verification pass: the numbers the
performance claims rest on, the soak's RSS-over-time evidence, and how to
re-run every piece. Cross-referenced from ticket 11
(`.scratch/cached/issues/11-verification-pass.md`), which carries the summary
in its `## Comments`.

Everything below was measured on the development host: 22 cores (Intel Ultra
9 185H), 30GiB RAM, `/tmp` a 16GiB tmpfs, Go 1.27.4.

## How to re-run

```sh
go test -race ./...                       # full gates
go vet ./... && gofmt -l .                # must be clean
go test -bench . -benchmem -run '^$' ./internal/infra/httpapi/ ./internal/infra/rules/
go test -run 'AllocBudget|Dominated|Negligible|ScanAllocs' -v ./internal/infra/httpapi/ ./internal/infra/rules/
go run ./scripts/soak -duration=120s      # memory soak (see below)
scripts/e2e.sh                            # end-to-end curl smoke (56 checks)
```

## Full gates

`go test -race ./...` green, `go vet ./...` clean, `gofmt -l .` empty — before
this slice, and still after it. The new assertion tests skip under `-race`
(allocation counts and timing ratios are distorted by the detector; the
build-tag pair `raceon/raceoff_test.go` reports it), and run in the plain
suite.

## Benchmarks (asserted, not just reported)

Measured at the HTTP seam over a discard writer (no socket noise), fixture on
tmpfs. The assertions live in `internal/infra/httpapi/bench_test.go` and
`internal/infra/rules/bench_test.go` — a regression that breaks a budget
fails the suite.

| Path                                   | ns/op   | B/op      | allocs/op | Assertion |
|----------------------------------------|---------|-----------|-----------|-----------|
| Hit, revalidation window armed (`ServePath`) | — | ~112 | **1** | `AllocsPerRun ≤ 1` — the read-only body view is the only allocation |
| Hit, default window (every hit revalidates) | — | ~344 | 5 | `≤ 5` — 1 body view + 4 inside the origin stat (`os.FileInfo` internals) |
| Hit, full HTTP serving (incl. `http.ServeContent`) | 651 | 212 | 10 | `≤ 10` |
| net/http `ServeContent` baseline alone  | 433     | 156       | 7         | (reference: cached adds ~3 allocs, ~220ns on top) |
| Miss, 4MiB sync fill (`ServePath`)      | 853,178 | 4,198,492 | 31        | 4.2MiB/op ≈ the entry value; **12,200× bytes, 454× time** vs the hit — the origin read dominates |
| BYPASS stream, 4MiB                    | 203,266 | 857       | 22        | (the disk-serving shape the latency histogram separates) |
| Rules: 20-rule full scan (`Match`)      | 311     | 0         | **0**     | `AllocsPerRun == 0` |
| Rules: first-match head                 | 8       | 0         | 0         | — |

The 20-rule scan is ~15% of the default-window serving hit (368ns vs 2.4µs
median-to-median; asserted `scan ≤ hit/4`), and ~0.3–1% of a real
over-the-socket hit — negligible on every request, which is the claim.

The budgets are deterministic `testing.AllocsPerRun` values; the bench numbers
above are `go test -bench -benchtime 2s` output (bench-loop accounting adds a
few amortized allocations to the raw budget, e.g. 13 vs 10 on the full hit).

## Memory soak

`go run ./scripts/soak -duration=120s` — the run whose evidence follows.

**Scaling** (host-sized, invariant-shape-preserving): production's story is a
40GiB cap under days of traffic (see PLAN "Further Notes"; README's
three-layer numbers belong to ticket 12). This run proves the same invariants
at 512MiB over 2 minutes: a 1.9GiB fixture cycling through the cap, 240 × 6MiB
entries on the **async-fill path** (one background loader per key), hot
sync-fill metadata, a `cache: always` pin over the admission cutoff, a
**320MiB `cache: always` file the cap refuses forever** (the warn counter
grows 28,473 — the cap is never overridable), and a `cache: never` stream.
Sweep cadences shortened from the 1m/10m defaults to **2s/5s**, so 120s
crosses ~60 reconcile and ~24 integrity cadences with `integrity_check: true`
— the zero-failure claim is meaningful, not vacuous. `GOMEMLIMIT=2560MiB`
(cap + 2GiB), the middle layer of the three-layer scheme.

**Gates** (all asserted by the harness, exit non-zero on failure): clean
SIGTERM exit (no OOM), `cached_reconcile_drift_total == 0` and
`cached_integrity_failures_total == 0` at every scrape, accounted+reserved ≤
cap at every scrape, RSS under the GOMEMLIMIT bound everywhere and plateaued
(median band; a leak's monotonic growth crosses it), every response verified
byte-for-byte against fixture CRC32Cs, and coverage counters proving each
path actually ran.

**RSS over time** (MiB | accounted+reserved MiB | entries | drift | integrity):

```
t=2s    854   391  179  0  0     t=1m0s  894   394  224  0  0
t=4s    856   394  224  0  0     t=1m2s  944   394  224  0  0
t=6s    858   394  224  0  0     t=1m4s  903   394  224  0  0
t=8s    858   394  224  0  0     t=1m6s  904   394  224  0  0
t=10s   859   394  224  0  0     t=1m8s  904   394  224  0  0
t=12s   859   394  224  0  0     t=1m10s 904   394  224  0  0
t=14s   859   394  224  0  0     t=1m12s 905   394  224  0  0
t=16s   859   394  224  0  0     t=1m14s 905   394  224  0  0
t=18s   859   394  224  0  0     t=1m16s 904   394  224  0  0
t=20s   859   394  224  0  0     t=1m18s 905   394  224  0  0
t=22s   859   394  224  0  0     t=1m20s 905   394  224  0  0
t=24s   859   394  224  0  0     t=1m22s 904   394  224  0  0
t=26s   859   394  224  0  0     t=1m24s 904   394  224  0  0
t=28s   859   394  224  0  0     t=1m26s 905   394  224  0  0
t=30s   859   394  224  0  0     t=1m28s 905   394  224  0  0
t=32s   859   394  224  0  0     t=1m30s 905   394  224  0  0
t=34s   859   394  224  0  0     t=1m32s 905   394  224  0  0
t=36s   859   394  224  0  0     t=1m34s 906   394  224  0  0
t=38s   859   394  224  0  0     t=1m36s 906   394  224  0  0
t=40s   859   394  224  0  0     t=1m38s 904   394  224  0  0
t=42s   859   394  224  0  0     t=1m40s 904   394  224  0  0
t=44s   859   394  224  0  0     t=1m42s 904   394  224  0  0
t=46s   859   394  224  0  0     t=1m44s 904   394  224  0  0
t=48s   859   394  224  0  0     t=1m46s 904   394  224  0  0
t=50s   859   394  224  0  0     t=1m48s 904   394  224  0  0
t=52s   859   394  224  0  0     t=1m50s 904   394  224  0  0
t=54s   859   394  224  0  0     t=1m52s 904   394  224  0  0
t=56s   859   394  224  0  0     t=1m54s 932   394  220  0  0
t=58s   997   394  221  0  0     t=1m56s 896   394  224  0  0
                            t=1m58s 909   394  224  0  0
```

**Reading the table**: RSS warms to ~859MiB and holds a flat line for a
minute; at t=58s a transient burst (concurrent async fills + streams) ratchets
the GC one step and it settles at ~904MiB flat for the rest of the run
(`t=1m54s` and `t=1m56s` are single-sample GC waves, not trends). That is the
plateau: live heap ≈ the 394MiB accounted+reserved bound (constant the whole
run, under the 512MiB cap), GOGC=100 doubling for GC headroom, runtime and
stacks on top — 905MiB RSS against a 2560MiB GOMEMLIMIT and far from the
host's 18GiB free. Mid-run median 859MiB → late median 905MiB, inside the
512MiB band; the accounting never moved, drift and integrity never fired.

**Final counters** (coverage — each path provably ran):

```
responses hit 473103 / miss 1980 / bypass 264916 / stale 0
fills sync 1974 / async 248300; evictions 2968
rule decisions: forced_admission 62, always_cap_refusal 28473, never_bypass 14825
reconcile_drift_total 0; integrity_failures_total 0
739,999 responses CRC32C-verified against the fixture; 0 mismatches, 0 request failures
```

STALE is 0 because the soak fixture never mutates — STALE is covered by the
E2E script (and the unit suite) where mutation is staged.

## End-to-end (scripts/e2e.sh)

Recorded run: **56 passed, 0 failed** (exit 0). Coverage, phase by phase:

- **autoindex json**: root and `empty/` listings **byte-identical** to the
  committed nginx captures (`root-golden.json`, `empty-golden.json` — the
  fixture mtime table applied), `/dists` → 301 to `/dists/`, dotfile served
  on direct GET but hidden from listings, `/nope` → 404;
- **lifecycle**: MISS → HIT, origin modified → STALE with fresh bytes → HIT;
- **download semantics**: `Range: bytes=100-199` → 206 + exact slice +
  `Content-Range`, `If-Modified-Since` → 304;
- **autoindex html**: listing shape + names (`Zebra.txt`, `dists/`, `e2e/`),
  dotfile hidden;
- **rules**: `cache: never` → BYPASS twice (never stored),
  `cache: always` pins a 1.5MiB file over the 512KiB cutoff (async BYPASS →
  HIT, present in `/api/entries`), `revalidate: never` **observable**: after
  the origin file changed, the hit still serves the stored old bytes — no
  stat happened;
- **admin**: `GET /api/entries`, `GET /api/stats` (hit_ratio, accounted
  bytes, latency summary), `POST /api/refresh` → `refreshed` on a cached
  path, `not_cached` no-op on a never-path and on an uncached path,
  `POST /api/flush` → next GET MISS (with correct bytes);
- **/metrics**: latency histogram by decision (bucket + count lines),
  per-shard accounted/reserved gauges (shard 0 … 31), drift 0, integrity
  failures 0, rule-decision counters present;
- **shutdown**: both phases exit 0 on SIGTERM.

## Red-checks (the assertions can fail)

Per the ticket's TDD discipline, every new assertion was watched failing
against a deliberately broken case before being trusted:

- allocation budgets: bounds started deliberately tight — the revalidating
  budget tripped at its measured value (5) and was pinned there; the miss
  assertion once measured a BYPASS (the bench cap made the 4MiB fill
  unreservable) and correctly refused to call it a miss — the bench now
  asserts the decision inside the measured op;
- soak: corrupted expected CRCs → `CORRUPTION` lines + gate failure
  (171,572 mismatches reported); inverted drift gate → per-sample failures
  with timestamps;
- E2E: inverted STALE expectation → exit 1 with the check named
  (`FAIL GET after origin change — got 'STALE', want 'HIT'`).

## Bugs found

None in the service itself — no product code changed in this ticket. Two
harness-side findings worth keeping:

- the soak's sweep-start gate caught its own config bug: `log.level: warn`
  hides the sweeper's Info startup lines, so "the sweeps ran" was unverifiable
  from the log; the soak config now uses `info`;
- the E2E helper initially passed the URL to curl twice (`"$@" "$1"`, and
  `$1` is in `$@`), making every decision check read two requests
  (`'MISS\nHIT'`); fixed by shifting the URL out of `$@` — worth remembering
  when writing curl-in-bash helpers.
