# 04: W-TinyLFU retention policy

**What to build:** The cache stops being always-admit and starts ranking: a frequency sketch with aging
tracks every requested path (including rejected ones), a small window absorbs bursts, and a segmented main
space (probation/protected) admits entries only when they beat the victim's sketch value. One-hit tail
files stream once and never cache; ultra-hot metadata stays permanently resident. Sketch increments are
weightable (requests / bytes / hybrid) so hot multi-GiB ISOs rank above their request count. (ADR-0001.)

**Blocked by:** 03 (cache core).

**Status:** resolved

- [x] Count-min sketch (4 rows, 4-bit counters, configurable width) with periodic halving so old popularity ages out
- [x] Window LRU (≈1% of capacity) receives all new entries and absorbs bursts
- [x] Main SLRU: probation (~20%) / protected (~80%); a second hit promotes probation → protected; eviction order is window tail → probation tail → protected tail
- [x] Admission test compares candidate vs victim sketch values; rejected candidates stream (`BYPASS`) and are never stored
- [x] `admission_weight` modes: `requests` (+1), `bytes` (+bytes/64KiB), `hybrid` (default; 1 + log2(size/64KiB))
- [x] Behavior test: a storm of distinct one-hit files does not evict frequently-hit small metadata (scan resistance)
- [x] Behavior test: byte/hybrid weighting admits a large frequently-served entry that plain request-count ranking would reject
- [x] Unit tests at the domain.Cache seam: admission decisions per weight mode, promotion, eviction order, sketch decay
- [x] Config keys: `cache.window_ratio`, `cache.protected_ratio`, `cache.sketch_width_bits`, `cache.admission_weight`

## Comments

- 2026-12-24 (ticket 04 implementation): retention complete on branch `ticket/04-wtinylfu-retention`, 3
  commits, all TDD-first at the pre-agreed `domain.Cache` seam. New files `sketch.go` (count-min: 4 rows
  of 2^widthBits packed 4-bit counters, min-of-rows estimates, halving when weighted additions reach half
  the cell count) and `wtinylfu.go` (the policy); `lru.go` deleted; `Options` gained the four retention
  knobs (zero → default, out-of-range → key-named error). `domain` gained the `AdmissionWeight` enum;
  `Admit`'s contract is now documented: exactly one call per fill attempt, under the shard lock, and it
  must count the access even when rejecting. `Fill`/`Lookup`/commit/reserve — untouched; ticket 03's
  cap-invariant fuzz suite is green under `-race -count=5`.
- Semantic decisions worth knowing: (a) admission is a *displacement* test — a candidate that fits
  without evicting anyone is admitted freely (the window's burst absorption), and only a candidate that
  would evict must beat `sketch(Victim())`; (b) one comparison per admission (the first victim is the
  representative guard, Caffeine's granularity — a fill needing several victims is not re-tested per
  victim); (c) window→probation graduation happens at estimate ≥ main's tail (ties graduate) while the
  displacement test is strictly-greater — so equal-frequency entries keep flowing into main and only
  junk (est < main tail) parks in the window; (d) segment budgets are soft — eviction is demand-driven by
  the reservation, never for budget reasons; (e) sketch estimates survive eviction (the sketch is
  independent of the entry lists), which is what lets a repeatedly-BYPASSed file finally get admitted;
  (f) reservations in flight are invisible to `Admit` — the shard's reserve stays the authority and
  refuses what the test let through (heuristic by design, per the ADR).
- Footprint: the configured `sketch_width_bits` sizes the cache-WIDE sketch; each shard's sketch gets
  `width − ceil(log2(shards))` cells (default 22 → ~16MiB total at any shard count; a naive per-shard
  2^22 would have been 256MiB at the default 32 shards). Halving pace = cells/2 weighted additions —
  at prod QPS that is an aging horizon of hours; at the default width it never fires mid-test.
- Intended behavior to not misread later: under sustained high-frequency churn the victim treadmill can
  reach saturated estimates (15), after which nothing displaces anything until a halving lowers the
  guards — that freeze-then-age cycle is W-TinyLFU working as designed, not a bug.
- Test reworks forced by the policy swap (both were pinning the temporary always-admit LRU):
  `cache_test.go`'s LRU-order test now asserts frequency admission (one-hit rejection, then the retry
  storing and evicting the untouched victim), and the httpapi tiny-cap test uses cap 1543 — file.bin's
  content is 15 bytes (8+15+256 = 279), and its GET needs a warm file.txt so the final re-request can
  outrank the fresh nested entry. The scan-resistance, decay, weight-mode, and eviction-order behaviors
  live in `wtinylfu_test.go`, all deterministic (single shard, default width except the decay test at
  width 4).
- Note for later tickets: 05 (revalidate/STALE) and 06 (fill modes/singleflight) do not touch this seam
  — their keys still ride the config inline catch-all. 09 could expose sketch/halving counters
  (`sketch_halvings_total`?) and per-segment entry gauges; `/api/entries`' planned `segment` column maps
  to the policy's three lists. The admission_weight default (hybrid) stays pending the 24h production
  dataset per ADR-0001.

## Answer

W-TinyLFU retention merged on branch `ticket/04-wtinylfu-retention` (based on `spec/cached` tip; merge
back is a no-op). The cache now ranks: every requested path — rejected BYPASS streams included — counts
into a per-shard count-min sketch with periodic halving, a ~1% window absorbs bursts, a 20/80
probation/protected main space promotes on the second hit, eviction yields window tail → probation tail →
protected tail, and a candidate that would displace a victim must beat the victim's estimate. The one-hit
tail streams and never pollutes; hot metadata survives a 200-file storm untouched; byte/hybrid weighting
admits a hot 128KiB entry at three served requests where request-count ranking rejects it; aged
popularity decays until a fresh candidate displaces it. All observable at the `domain.Cache` seam, per
the spec's testing decisions; config keys land typed with key-named errors and the constructor-shared
defaults; gofmt/vet clean, `go test -race ./...` green (fuzz at `-count=5`).

## Answer

W-TinyLFU retention merged to `spec/cached` in merge commit `bfe074a` ("merge: ticket 04 — W-TinyLFU retention policy"). All checklist items done TDD-first at the `domain.Cache` seam; gates green at the merge. Key facts: `lru.go` deleted, `sketch.go`/`wtinylfu.go` landed at the `Policy` seam (ticket 03's fuzz suite still green); sketch width is cache-wide (each shard gets width − ceil(log2(shards)) cells); two ticket-03 tests reworked to frequency-admission semantics — details in `## Comments` above.
