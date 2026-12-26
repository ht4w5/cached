# Offline replay: dataset contract, extraction, and re-run flow

The retention policy is tuned against real mirror traffic with the
offline simulator `scripts/replay` (`plans/24h-replay-tuning.md`): it
replays a chronological GET stream through a mirror of the W-TinyLFU
retention policy (ADR-0001) and the reserve-before-read hard cap
(ADR-0002), printing one RESULT row per configuration. The mirror is not
an approximation of the policy's logic — `scripts/replay/parity_test.go`
pins it decision-for-decision against `internal/infra/memorycache`: a
synthetic workload (hot metadata, two-request tails, one-hit junk, large
multi-victim candidates, over-cutoff streams, a `cache: always` pin, a
pin the hard cap refuses) must produce identical decisions, residency
and segments, per-shard bytes, and eviction counts in both engines. When
a policy change breaks that test, the simulator needs the same change
before any replay result is trusted again.

## What stays out of the repository

Datasets and results are operator-local under gitignored `.dev/`: the
two `*.tsv.gz` files, `results*.tsv`, the aggregate side files
(`hourly.tsv`, `summary.txt`, `metadata.json`), and any site-specific
`findings.md`. Never commit credentials, raw access-log rows, or the
site findings. The committed artifacts are the tool, this contract, and
the methodology.

## Dataset contract

One directory per extraction window, e.g. `.dev/replay-24h/`:

- `files-24h.tsv.gz` — one row per path, tab-separated with a header
  row: `path`, `repo`, `size_bytes`, `requests`, `bytes_served`,
  `unique_clients`, `hourly_requests` (paths start with `/`;
  `hourly_requests` is a sparse `h:count,...` list relative to the
  window start).
- `events.tsv.gz` — the chronological access stream, one row per
  request: `ts_ms`, `path`, `body_bytes` (header row, ascending `ts_ms`;
  `body_bytes` is what the response actually delivered, so range
  requests count their partial bodies).

The replay strips the leading `/` for cache keys, accounts each entry
as `len(key) + size + 256` (`domain.EntryOverhead`), and buckets `HOUR`
output relative to the first event's timestamp — the window origin lives
in the data, not the tool.

## Extraction (out-of-tree)

Extract from the access-log store that fronts the mirror (the first
extraction used the `clickhouse-m1` MCP server's `mirrorlog.access_log`).
Semantics to reproduce, adapting column names to the store's schema:

- Window: one half-open 24h range `[start, start + 24h)`.
- Filter to successfully delivered bodies: `request_method = 'GET' AND
  status IN (200, 206)`. Exclude `403` (anti-abuse blocks that never
  reach the cache), `404`, `499`, and non-GET methods — the replay must
  only contain bodies the cache could have served.
- `files-24h.tsv.gz`: group by path; the one-copy size is the maximum
  delivered size (for 206-only paths the max range body is the accepted
  estimate); aggregate per-path requests, bytes served, unique clients,
  and hourly counts.
- `events.tsv.gz`: project `ts_ms, path, body_bytes`, ordered by `ts_ms`.

With a local `clickhouse-client`, the same two queries run with the DSN
taken from the environment; credentials never enter the repository:

    clickhouse-client --query "..." | gzip > files-24h.tsv.gz

## When to re-extract

The excluded-status mix is policy-sensitive: when anti-abuse rules or
serving policy change (the 403 share moves, range handling changes), an
old window under-models what reaches the cache today. Re-extract a fresh
24h window into a new `.dev/<window>/` directory and re-run the matrix
there before trusting a tuning decision made on the old window. A second
window also backs any "stable tuning" claim — the tuning plan gates
production changes on it.

## Re-run flow

    make replay                                       # generic default matrix
    make replay REPLAY_DIR=.dev/replay-24h-w2 \
        REPLAY_CONFIGS="40,8,hybrid,4.5,23 ..."       # a tuned sweep
    go test ./scripts/replay/ -run Parity -v          # sim-vs-policy parity
    go run ./scripts/replay -dir .dev/replay-24h "64,8,bytes,6.25,23,0.01,0.80,4,0,0,off,1048576,greedydensity"
    go run ./scripts/replay -dir .dev/replay-24h -sketch-audit "64,8,bytes,6.25,23,0.01,0.80,4,0,0,off,1048576,greedydensity"

`-sketch-audit` replays each config with a parallel legacy unmasked
sketch and prints one `AUDIT` row per config after `RESULT`: total and
even-cell writes, polluted even-cell writes (odd neighbor nonzero) with
percentage, uint8 wraps, estimate checks, differing estimates with
percentage, over/under counts, and max estimate difference. It reproduces
the nibble-mask evidence gate over any dataset without changing the
policy replay.

Config specs: `capGiB,shards,weight,maxEntryGiB,sketchBits` followed by
optional positional fields in order: `windowRatio`, `protectedRatio`,
`syncFillMiB`, `largeShards`, `largeQuotaGiB`, `sizeAdmit`,
`sketchAgingAdds`, `greedyMode`. `weight` is `requests|bytes|hybrid` plus
the sim-only normalization modes below; `maxEntryGiB >= 1e6` means
unlimited. `sizeAdmit` selects the sim-only size-aware prototypes (pass
`off` to reach later fields); `sketchAgingAdds` 0 = legacy width-derived
`cells/2` aging; `greedyMode` is `off|greedyval|greedydensity` with
production default `greedydensity` (`off` replays the legacy single-victim
compare). Every RESULT row reports request hit, byte hit, RAM-served
bytes, fill/evict/reject counters, and final per-shard usage/skew;
`HOURLY=1` adds hour buckets and `DUMP[=HITS]` the top hit-byte paths.

## Size-aware admission prototypes (methodology)

The tool implements the three guard families of
`plans/24h-replay-tuning.md` item 3 as sim-only modes (the optional
11th spec field); production admission has none of these size guards
(it is greedy byte-density), pinned against `internal/infra/memorycache`
by the parity test:

- `hot` — a candidate must beat the max sketch estimate over the whole
  eviction set it would cause.
- `thF:T` — candidates above fraction F of the shard quota must also
  reach sketch estimate T.
- `protF` — candidates above fraction F may not displace protected
  entries at all.

Sweep guidance learned from the first 24h matrix (the site-specific
rows and verdict live in the operator's local findings):

- `th` thresholds interact with the admission weight: `hybrid` gives a
  candidate above F×quota a self-increment of 1+log2(size/64KiB)
  capped at 15, so a threshold at or below that self-weight never
  rejects anything. Sweep T=15 under `hybrid`/`bytes`; under
  `requests` weighting T is a plain access count and the full range is
  meaningful.
- `hot` applies to every pressured admission, not only large ones;
  expect it to reject nearly everything at production scale and treat
  its rows as the strictness ceiling, not a candidate.
- `prot`'s binding event is "a protected entry lies in the candidate's
  eviction set"; the fraction only selects which candidates are gated,
  so one or two fractions suffice.

Validation gates (per the tuning plan): every row must report request
hit AND byte hit AND per-shard skew AND the fill/evict/reject counters,
plus a cap sweep at the candidate profile to expose non-monotonic
capacity response; a mode that trades one hit rate for the other is not
a candidate without an explicit SLA naming the sacrificed metric.

## Greedy byte-density admission (production policy)

Production admission (`internal/infra/memorycache/wtinylfu.go`) compares a
candidate against the **full eviction set** a fill would displace, not just
the first segment-tail victim. For each victim the simulator sums
`estimate(key) × origin_size` and its accounted bytes; a pressured fill is
admitted when the candidate's estimated byte value per accounted cache byte
exceeds the eviction set's weighted average. The replay mirrors this exactly, and the parity test pins it under
both the production-default `bytes` weight and the `hybrid` fallback;
`TestParityGreedyDensityDistinguishesLegacy` adds a fixture where the
greedy and legacy single-victim decisions diverge, so parity cannot pass
on a workload that does not exercise the difference.

- `greedydensity` (default, production): density comparison above.
- `off` (sim-only negative control): legacy single-victim estimate compare.
- `greedyval` (sim-only prototype): total estimated byte value comparison
  (`candidate value > sum of victim values`), which collapsed admissions on
  the 24h data and is kept only for future exploration.

## Admission-weight normalization prototypes (methodology)

The sim also carries sim-only admission-weight normalization modes
(plans/cache-tuning-followups.md item 3); production supports
`requests|bytes|hybrid` and the parity test pins the production greedy
density policy:

- `hybridcapK` — `hybrid` (`1 + floor(log2(size/64KiB))`) capped at K
  (K 1..15), so large objects stop gaining extra weight past the cap.
- `invlog` — inverse-size weight `clamp(round(15 / (1 + log2(units))),
  1, 15)`, favoring small entries.
- `smallbudgetF[:KiB]` — hybrid weighting plus a small-object admission
  budget: entries above the threshold (default 256KiB) may occupy at
  most `(1-F) × shard quota`, reserving `F` of each shard for small
  entries. Applied on top of the normal admission test; pins still
  bypass admission as in production.

Sweep each mode against `requests`/`bytes`/`hybrid` on both replay
windows and a cap sweep. No normalization mode beat the greedy density
baseline across both windows, so none was promoted; the modes stay
sim-only for future workload regimes or an explicit SLA. Production
changed separately: greedy byte-density admission with `bytes` became the
default after winning both windows and both hit metrics.

## Model fidelity

The simulator mirrors the production policy exactly — including the
greedy byte-density admission over the full eviction set and the
frequency sketch's packed 4-bit counters: `sketch.go` packs two
counters per byte and masks the target nibble before adding, so an
even-cell increment ignores its odd neighbor. The parity test pins
this arithmetic against the live package; any mismatch fails the build.
The nibble-mask fix was evidence-gated on the 24h replay: the old
unmasked increment polluted ~5.2% of cell writes, changed the stored
count on ~2.5% of writes, and (via uint8 wrap) could both over- and
under-count; fixing it shifted the 64 GiB profile by +3.44 pp request
and +2.25 pp byte hit on the first window, while the second window
moved -0.06 pp / -0.14 pp. Earlier result tables recorded before this
fix are superseded; `-sketch-audit` reproduces the gate's polluted-write
and estimate-difference measurements over a dataset.

What the replay approximates by dataset construction — documented
limitations, not policy differences: access logs carry no mtimes, so
origins replay as immutable (no STALE/refill); fills commit immediately
(no concurrency, no coalescing); query strings and directory listings
are literal paths rather than the serving layer's key normalization; and
`max_entry_size` and the sync-fill cutoff are modeled at the same seams
the rule layer applies them. The fixed-window minimum-access admission
gate (`cache.min_accesses` / `cache.access_window`, ADR-0005) is also
not modeled by the simulator: it is disabled by default and the parity
test constructs its cache with the gate disabled, so the retention policy
and hard-cap parity results are unchanged when the gate is off. The global
origin disk read rate limit (`cache.max_disk_read_bytes_per_sec`, ADR-0008)
is likewise not modeled: the simulator is timing-free, the limit is disabled
by default, and it does not alter admission or retention, so parity is
unchanged when it is off.
