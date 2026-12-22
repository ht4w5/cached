# Reserve-before-read hard cap with per-shard quotas

Fills stat the file, atomically reserve its bytes against the cap, and only then read; reservations are
released on failure or dropped if the file grows mid-read. Total accounted+reserved bytes therefore never
exceed `cache.max_size`, even transiently under concurrent fills. The cap is never overridable — not even
by `cache: always` rules (oversized always-requests fall back to BYPASS with a warn counter);
`cache.max_entry_size` is the separate, overridable admission cutoff.

The cache is sharded with per-shard quotas (cap/32) instead of a global pool: no cross-shard eviction
machinery, at the cost of a documented worst case — path-hash skew can strand up to one shard's quota
(~1.25GiB at a 40GiB cap). Per-shard gauges in `/metrics` expose the skew.

Consequences: under pressure a background fill may be silently dropped — the entry never materializes.
This is deliberate: the client already received a streamed copy, so correctness is unaffected while the
cap invariant stays absolute. A periodic reconcile sweep (drift) and an opt-in checksum sweep on its own
slower cadence backstop accounting and integrity at runtime.
