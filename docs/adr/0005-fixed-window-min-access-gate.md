# Fixed-window minimum-access admission gate

A distributed breadth-first crawler sends huge numbers of distinct paths that are requested once
(observed: 167k requests over an hour, 136k distinct URLs, 85% requested once, 69% of requests on
once-only URLs, average 1.23 requests/path). Every cold miss enters the normal fill pipeline, and
large (>4MiB) async fills reserve bytes before reading; a crawler wave can therefore reserve the
entire hard cap with one-shot entries, evict useful data, and collapse the hit ratio.

We add a pre-fill admission gate outside the W-TinyLFU retention policy: a path is only eligible to
fill after at least `cache.min_accesses` requests within the current fixed time window. The gate is
disabled by default (`min_accesses: 0`), preserving existing behavior. Values `0` or `1` disable it
(the first access may fill); `2..15` enable it and fit in saturating 4-bit counters. `access_window`
defaults to `5m` and must be positive when enabled.

Windows are tumbling and aligned to multiples of `access_window` since the Unix epoch
(`floor(unixNano/access_window)`). Every request entering the cache lookup/fill path is recorded
once per window, counting the current request before the threshold check; hits and misses both
count. (Size-free `cache: never` fast paths do no cache work and are not recorded.) Requests
`1..N-1` stream from the origin as normal `BYPASS`: no fill singleflight, no loader spawn, no
reservation, and no fill counter. Request `N` opens the gate and proceeds through the normal fill pipeline; later
requests in the same window keep normal `HIT` behavior. Internal fill/loader work and coalesced
requests never record extra accesses. Rejected requests produce normal bypass accounting and leave
rule-decision counters unchanged; the gate has its own bounded aggregate counter
`cached_admission_gated_total` (also `/api/stats` `admission_gated`).

Per shard, the counter is two rotating banks of a 4-row, 4-bit saturating count-min sketch (weight
1, hash collisions may over-count but never under-count), lazily cleared under the shard lock on
epoch change. No per-key map is retained. Sketch width is split across shards from a fixed
cache-wide budget so memory remains bounded regardless of shard count; disabled gates allocate
nothing.

Interactions:

- `cache: never` rules and oversized files keep their existing bypass paths and create no fills or
  reservations.
- `cache: always` rules and admin `/api/refresh` are explicit operator overrides that bypass the
  min-access gate, though the hard cap still binds and can refuse a fill.
- Stale refills of an already-admitted entry are not new miss admissions and bypass the gate; the
  serving request was already counted once at request entry.
- Directory-listing fills apply the same gate on misses. Listings match rules by rendered size, so a
  closed-gate listing is rendered to evaluate `cache: never`/`always`/cutoff before rejection; a
  gated listing serves its rendered bytes as `BYPASS` without storing, reserving, or counting a fill.

Consequences: one-shot crawler paths remain `BYPASS` and never reserve cache space. The gate does
not by itself bound concurrent distinct large-file misses that already exceed the threshold; a
separate in-flight async reservation budget remains a useful complementary guard. The replay
simulator does not model this gate (default disabled; parity tests construct caches with the gate
disabled), so retention-policy parity and replay results are unchanged unless the gate is enabled.
