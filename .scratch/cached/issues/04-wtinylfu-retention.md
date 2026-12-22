# 04: W-TinyLFU retention policy

**What to build:** The cache stops being always-admit and starts ranking: a frequency sketch with aging
tracks every requested path (including rejected ones), a small window absorbs bursts, and a segmented main
space (probation/protected) admits entries only when they beat the victim's sketch value. One-hit tail
files stream once and never cache; ultra-hot metadata stays permanently resident. Sketch increments are
weightable (requests / bytes / hybrid) so hot multi-GiB ISOs rank above their request count. (ADR-0001.)

**Blocked by:** 03 (cache core).

**Status:** ready-for-agent

- [ ] Count-min sketch (4 rows, 4-bit counters, configurable width) with periodic halving so old popularity ages out
- [ ] Window LRU (≈1% of capacity) receives all new entries and absorbs bursts
- [ ] Main SLRU: probation (~20%) / protected (~80%); a second hit promotes probation → protected; eviction order is window tail → probation tail → protected tail
- [ ] Admission test compares candidate vs victim sketch values; rejected candidates stream (`BYPASS`) and are never stored
- [ ] `admission_weight` modes: `requests` (+1), `bytes` (+bytes/64KiB), `hybrid` (default; 1 + log2(size/64KiB))
- [ ] Behavior test: a storm of distinct one-hit files does not evict frequently-hit small metadata (scan resistance)
- [ ] Behavior test: byte/hybrid weighting admits a large frequently-served entry that plain request-count ranking would reject
- [ ] Unit tests at the domain.Cache seam: admission decisions per weight mode, promotion, eviction order, sketch decay
- [ ] Config keys: `cache.window_ratio`, `cache.protected_ratio`, `cache.sketch_width_bits`, `cache.admission_weight`
