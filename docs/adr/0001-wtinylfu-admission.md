# W-TinyLFU-style admission instead of traffic ranking or LFU

Repo-mirror traffic is Zipfian with regime changes on every upstream sync, so the offline optimum — rank
files by generated traffic and cache the top-N — lags reality (it needs a full measurement window to
notice new metadata, and an unbounded stats table for millions of paths). We adopt the W-TinyLFU shape: a
count-min sketch with periodic halving (aging), a small window LRU, and a segmented main space with
frequency-based admission — with a byte-weighted sketch increment
(`admission_weight: requests | bytes | hybrid`) that approximates traffic ranking online in O(1) per access.

Considered options: rank-by-generated-traffic (offline optimum; rejected for sync-triggered lag and
unbounded stats), plain LFU (no aging; saturates on stale popularity), LRU (one-hit tail pollution).

Consequences: admission is heuristic by design — correctness never depends on it (the hard cap and
revalidation are invariants). The weight default (hybrid) is to be validated against a 24h production
dataset when it arrives. The frequency sketch is sized cache-wide and divided across shards: each
shard gets `sketch_width_bits - ceil(log2(shards))` bits (minimum 4), with a total footprint of about
`2^(bits+1)` bytes at power-of-two shard counts (~8MiB at the default 22, ~16MiB at 23). That
per-shard width also sets the halving (aging) pace (`cells/2` weighted additions), so width changes
are not pure accuracy tuning and must be replayed.
