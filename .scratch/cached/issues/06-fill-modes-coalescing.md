# 06: Fill modes — async fill + coalescing

**What to build:** Large uncached files stop delaying clients: requests above the sync threshold stream
immediately from disk (`BYPASS`) while a background loader fills the cache entry; later requests HIT.
Concurrent requests for the same missing file coalesce — one loader, every requester served — and a
streaming client never waits for a background fill. Under memory pressure a fill may be silently dropped;
the client already got its streamed copy, so nothing breaks.

**Blocked by:** 03 (cache core).

**Status:** ready-for-agent

- [ ] Small misses (≤ `cache.sync_fill_max`, default 4MiB) fill synchronously: the request waits milliseconds and is then served from RAM (`MISS`)
- [ ] Large misses stream immediately (`BYPASS`) with first-byte latency ≈ file open, not full read; a background loader fills the entry; a subsequent GET is `HIT`
- [ ] N concurrent sync misses for the same path → exactly one fill; all waiters served from the shared result
- [ ] N concurrent async misses for the same path → exactly one loader spawned; every request streams independently (no one waits for the loader)
- [ ] A client cancelling mid-stream does not abort the background fill; a failed/dropped fill (reservation refused under pressure) leaves serving correct
- [ ] Fill counters by mode (sync/async) accumulate for the later metrics exposure
- [ ] Config key: `cache.sync_fill_max`
