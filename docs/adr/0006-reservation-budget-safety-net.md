# Reservation-budget safety net

Reserve-before-read enforces the hard cap (`accounted + reserved <= cache.max_size`) but does not
bound how much of a shard's quota in-flight fills may reserve. Under a crawler or load burst,
reservations can consume almost the entire cap (observed 68.3 GB reserved vs 0.36 GB accounted on
a 64 GiB cache, ~340 entries left). Fills then evict committed entries to satisfy those
reservations, so every entry churns and hit rate collapses (~6% recent, entries age <50s). The
`min_accesses` gate, lower `max_entry_size`, and path rules reduce fills but do not guarantee
committed entries survive a reservation storm.

We add an optional per-shard in-flight reservation budget outside the W-TinyLFU retention policy.
`cache.max_reserved_ratio` defaults to `0` (disabled, preserving existing behavior). Valid values
are `0` or strictly `0 < ratio < 1`; negative, `>= 1`, NaN/Inf, and non-numeric values abort
configuration with a key-named error (`-0.0` normalizes to disabled `0`). The per-shard budget is
`floor(shard quota * max_reserved_ratio)`, where `shard quota = max_size / shards` (for example,
64 GiB / 8 shards = 8 GiB/shard, ratio 0.25 -> 2 GiB/shard = 16 GiB cache-wide). Startup and
`--check-config` warn when an enabled budget is below `max_entry_size + domain.EntryOverhead`,
independently of the existing `max_entry_size` vs shard-quota warning; operators should choose a
ratio whose budget covers `max_entry_size + entry overhead + key bytes`. A positive ratio whose
floored budget is `0` is accepted and refuses every fill.

In `shard.reserve(need)` (under the shard lock), the existing `need > quota` hard-cap refusal stays
first, then an enabled budget refuses immediately when `current reserved + need > budget`. This
check is before the eviction loop: a budget refusal does not call `evict`/`remove`, leaves
entries and accounting unchanged, and does not increment the pressure-eviction counter. On
success, reserve-before-read behavior is unchanged (use free capacity, otherwise evict victims
until it fits, then add the reservation). Existing release paths (read error, grew mid-read,
shutdown cancellation) are unchanged. Admission bookkeeping still runs before `reserve`, so a
budget-refused fill records its sketch/access but commits nothing.

A budget-refused normal `Cache.Fill` returns `(nil, false, nil)` and the caller streams from origin
as `BYPASS`. For `cache: always`, `Cache.FillAlways` still applies the budget and returns a new
`domain.ErrReservationRefused` sentinel (keeping `domain.ErrCapRefused` for hard-cap refusals);
`internal/app/coalesce.go` treats it as the existing stream fallback with no HTTP error and no
`always_cap_refusal` increment. `FillAlways` hard-cap semantics are unchanged, and existing
forced-fill accounting is preserved. Stale refills, sync fills, async loaders, directory-listing
fills, and admin `/api/refresh` refills all pass through the same pipeline and respect the budget;
the `min_accesses` gate is unchanged. No async-loader concurrency limit is added here (a possible
follow-up).

Observability is a bounded aggregate: `domain.Stats.ReservationRefusals` increments once per fill
reservation refused by the budget (never for `need > quota`, policy rejections, or gate
rejections), exposed as `/api/stats.reservation_refused` and
`cached_reservation_refused_total` refreshed from the same cache snapshot so `/metrics` and
`/api/stats` cannot drift. No per-occurrence runtime log is emitted to avoid flooding logs during
a storm.

Consequences: at ratio 0 all behavior, tests, and replay/retention parity are unchanged (the
simulator does not model the budget and parity tests construct caches with the default disabled).
With a positive ratio, a reservation storm cannot consume more than the configured fraction of
each shard's quota, committed entries remain and serve `HIT`s, and excess fills stream `BYPASS`
with no accounting drift. The hard-cap invariant remains absolute.
