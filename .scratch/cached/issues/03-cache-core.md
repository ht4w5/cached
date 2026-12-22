# 03: Cache core — HIT/MISS/BYPASS + hard cap

**What to build:** Repeat downloads stop hitting the disk: the second GET of a file is answered from RAM
with `Cached-Status: HIT`. Whole-file entries live in a sharded in-memory cache with reserve-before-read
byte accounting so the configured cap is never exceeded — not transiently, not under concurrent fills.
Oversized files stream (`BYPASS`) without being stored. This slice uses a temporary always-admit policy
with LRU eviction; the real retention policy is swapped in by ticket 04 at the same seam.

**Blocked by:** 02 (config foundation — needs `cache.max_size` / `cache.max_entry_size` keys).

**Status:** ready-for-agent

- [ ] First GET of a file: `Cached-Status: MISS`, bytes identical to the origin; immediate second GET: `Cached-Status: HIT`, served from RAM with no origin read
- [ ] Files above `cache.max_entry_size` stream with `BYPASS` and are never stored
- [ ] Hard cap: with a tiny `cache.max_size` and a fixture tree larger than it, eviction keeps serving correct files and total accounted+reserved bytes never exceed the cap
- [ ] Reserve-before-read: fills stat, then atomically reserve, then read; reservations released on read error and dropped when the file grew mid-read
- [ ] Sharded (32 shards, per-shard quota = cap/32) with atomic byte counters
- [ ] Fuzz + concurrent-fill tests (`-race`) prove the cap invariant and zero accounting drift between actual per-shard bytes and the counters
- [ ] Entry values are plain byte slices; no writable alias escapes the cache (read-only views to transport)
- [ ] Per-entry stats (hits, bytes served) accumulate for the later admin dump
- [ ] Config keys land in YAML: `cache.max_size` (default 1GiB — testing default), `cache.max_entry_size` (default 1GiB)
