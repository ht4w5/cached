# 07: Path rules

**What to build:** Operators override cache behavior per path with an ordered rule list: matchers (exact,
prefix, suffix, regex, glob, size bounds, path type) AND together, the first matching rule wins
nginx-location style, and its aspects (`cache: always|never`, `revalidate: <duration>|never`,
`fill: sync|async`) override the global policy. Invalid rules abort startup. `cache: always` overrides the
entry-size cutoff but never the hard cap. (ADR-0003.)

**Blocked by:** 04 (W-TinyLFU retention — `always` skips admission), 05 (freshness — `revalidate` aspect),
06 (fill modes — `fill` aspect).

**Status:** ready-for-agent

- [ ] All matchers work: `path_exact`, `path_prefix`, `path_suffix`, `path_regex` (user-anchored, compiled at startup), `path_glob`, `size_above`/`size_below` (entry size on hits, stat size on misses — no extra IO), `path_type: file|dir|any`
- [ ] Conditions within one rule AND together; unset aspects inherit the global policy
- [ ] `cache: always` forces admission and overrides `cache.max_entry_size` — but never `cache.max_size`: an oversized `always` file streams `BYPASS` and bumps a warn counter
- [ ] `cache: never` → always streams, no lookup, no store, no fill task
- [ ] `revalidate: <duration>|never` overrides the global TTL; `never` skips all freshness work
- [ ] `fill: sync|async` forces the fill mode regardless of size
- [ ] Linear first-match-wins: an exception rule placed before a broader rule demonstrably wins ("cache /debian/ except .iso")
- [ ] Invalid rules (unknown aspect value, bad regex/glob, malformed conditions) abort startup with a clear error
- [ ] Rule-decision counters (never-bypasses, forced admissions, forced fills) accumulate for metrics
- [ ] Unit tests at the domain.RuleSet seam + end-to-end behavior tests at the HTTP boundary
