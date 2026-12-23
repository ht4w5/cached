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
revalidation are invariants). The admission test is **greedy byte-density** over the full eviction
set a fill would cause: for a pressured fill it walks the eviction order until the candidate fits,
sums `estimate(key) × origin_size` over the candidate and every victim, and admits only when the
candidate's estimated byte value per accounted cache byte beats the eviction set's weighted average.
Each fill is therefore judged against everything it evicts, not just the first tail victim; the cap
and the fixed eviction order stay unchanged. `admission_weight: bytes` is the default (sketch
increment `size/64KiB`), with `requests` and `hybrid` kept as fallbacks. The 24h replay sweeps on two
windows made byte hit the primary objective: greedy density with `bytes` outperformed the legacy
single-victim test on both request and byte hit at the 64 GiB profile (window 1 75.69% byte / 37.80%
request; window 2 56.35% / 23.62%, both cap-failure free), and the width sweep placed the collision
knee at `sketch_width_bits: 23`.

The frequency sketch is sized cache-wide and divided across shards: each shard gets
`sketch_width_bits - ceil(log2(shards))` bits (minimum 4), with a total footprint of about
`2^(bits+1)` bytes at power-of-two shard counts (~16MiB at the default 23). Width is collision
accuracy only: the halving (aging) pace is the separate explicit `sketch_aging_adds` knob (default
`1<<20` weighted additions per shard, decoupled from width), so width and aging can be swept
independently. Sketch cells are packed two 4-bit counters per byte; increments mask the target nibble
before adding so neighboring cells never bleed into each other.
