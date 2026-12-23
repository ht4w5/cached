# Reserve-before-read hard cap with per-shard quotas

Fills stat the file, atomically reserve its bytes against the cap, and only then read; reservations are
released on failure or dropped if the file grows mid-read. Total accounted+reserved bytes therefore never
exceed `cache.max_size`, even transiently under concurrent fills. The cap is never overridable — not even
by `cache: always` rules (oversized always-requests fall back to BYPASS with a warn counter);
`cache.max_entry_size` is the separate, overridable admission cutoff.

The cache is sharded with per-shard quotas (`cap/shards`, default 32) instead of a global pool: no
cross-shard eviction machinery, at the cost of a documented worst case — path-hash skew can strand up
to one shard's quota (`cap/shards`; ~1.25GiB at 40GiB/32 or ~5GiB at 40GiB/8). Per-shard gauges in
`/metrics` expose the skew.

Because every entry is charged its key bytes + value bytes + 256 bytes (`domain.EntryOverhead`)
against one shard's quota, the largest object any shard can ever hold is
`cache.max_size / cache.shards - key bytes - 256`, even when `cache.max_entry_size` is larger. The
effective max object is therefore `min(cache.max_entry_size, cache.max_size / cache.shards - key
bytes - 256)`. `--check-config` and startup warn when `cache.max_entry_size` exceeds the per-shard
budget (ignoring key bytes, so the warning is conservative); reducing `cache.shards` or raising
`cache.max_size` raises that budget, at the cost of a larger worst-case stranding bound.

Consequences: under pressure a background fill may be silently dropped — the entry never materializes.
This is deliberate: the client already received a streamed copy, so correctness is unaffected while the
cap invariant stays absolute. A periodic reconcile sweep (drift) and an opt-in checksum sweep on its own
slower cadence backstop accounting and integrity at runtime.

Variable per-shard quotas (two-tier large/small pools) were evaluated against the 24h replay and
rejected: uniform per-shard quotas outperformed both fixed-pool variants at 40GiB and 64GiB
(`.dev/replay-24h/results-var*.tsv`, local evidence), while variable quotas add lookup routing,
capacity stranding, and per-shard policy sizing. Uniform quotas remain unless an explicit
oversized-object requirement later justifies the complexity; objects above one shard quota stream
`BYPASS`.
