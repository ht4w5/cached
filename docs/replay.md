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
    go run ./scripts/replay -dir .dev/replay-24h "40,8,hybrid,4.5,23"

Config specs: `capGiB,shards,weight,maxEntryGiB,sketchBits[,windowRatio,
protectedRatio,syncFillMiB[,largeShards,largeQuotaGiB]]`, with `weight`
one of `requests|bytes|hybrid` and `maxEntryGiB >= 1e6` meaning
unlimited. Every RESULT row reports request hit, byte hit, RAM-served
bytes, fill/evict/reject counters, and final per-shard usage/skew;
`HOURLY=1` adds hour buckets and `DUMP[=HITS]` the top hit-byte paths.

## Size-aware admission prototypes (methodology)

The tool implements the three guard families of
`plans/24h-replay-tuning.md` item 3 as sim-only modes (the optional
11th spec field); the production policy is always `off`, which the
parity test pins against `internal/infra/memorycache`:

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

## Model fidelity

The simulator mirrors the production policy exactly — including the
frequency sketch's packed-nibble arithmetic: `sketch.go` packs two 4-bit
counters per byte, and the even cell's increment reads the whole byte,
so a nonzero odd neighbor saturates it to 15 in one step. That is
over-counting only (conservative for admission, mostly masked by
count-min's min-of-rows), and the sim reproduces it deliberately — the
parity test fails if either side changes alone. Replays before the sim
adopted the packed sketch (the original `.dev` scratch tool used one
byte per cell) measured slightly different hit rates; treat numbers from
the tracked tool as the baseline.

What the replay approximates by dataset construction — documented
limitations, not policy differences: access logs carry no mtimes, so
origins replay as immutable (no STALE/refill); fills commit immediately
(no concurrency, no coalescing); query strings and directory listings
are literal paths rather than the serving layer's key normalization; and
`max_entry_size` and the sync-fill cutoff are modeled at the same seams
the rule layer applies them.
