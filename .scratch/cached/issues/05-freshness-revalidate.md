# 05: Freshness — revalidate + STALE

**What to build:** Repo mirrors mutate files in place, so every hit revalidates against the origin: a
cheap stat (size + mtime) confirms the entry; a mismatch evicts, refills, and the request is answered with
fresh bytes as `Cached-Status: STALE`. Clients never receive old content after a sync. A global
revalidation TTL batches the stats for very high QPS at the cost of bounded staleness.

**Blocked by:** 03 (cache core).

**Status:** ready-for-agent

- [ ] Modifying a cached file (size or mtime) → next GET responds `Cached-Status: STALE` with the new bytes; the GET after that is `HIT`
- [ ] Unchanged files revalidate via stat only — no origin read, bytes served from RAM
- [ ] `cache.revalidate_ttl`: default 0s (revalidate every hit); a positive TTL demonstrably batches staleness (test with a short TTL)
- [ ] Entries are immutable after admission — a changed origin evicts and refills a new entry, never mutates the live one
- [ ] Decision values match GLOSSARY.md exactly (HIT/MISS/BYPASS/STALE) in headers and tests
- [ ] Config key: `cache.revalidate_ttl`
