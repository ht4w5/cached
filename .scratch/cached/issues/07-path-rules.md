# 07: Path rules

**What to build:** Operators override cache behavior per path with an ordered rule list: matchers (exact,
prefix, suffix, regex, glob, size bounds, path type) AND together, the first matching rule wins
nginx-location style, and its aspects (`cache: always|never`, `revalidate: <duration>|never`,
`fill: sync|async`) override the global policy. Invalid rules abort startup. `cache: always` overrides the
entry-size cutoff but never the hard cap. (ADR-0003.)

**Blocked by:** 04 (W-TinyLFU retention — `always` skips admission), 05 (freshness — `revalidate` aspect),
06 (fill modes — `fill` aspect).

**Status:** resolved

- [x] All matchers work: `path_exact`, `path_prefix`, `path_suffix`, `path_regex` (user-anchored, compiled at startup), `path_glob`, `size_above`/`size_below` (entry size on hits, stat size on misses — no extra IO), `path_type: file|dir|any`
- [x] Conditions within one rule AND together; unset aspects inherit the global policy
- [x] `cache: always` forces admission and overrides `cache.max_entry_size` — but never `cache.max_size`: an oversized `always` file streams `BYPASS` and bumps a warn counter
- [x] `cache: never` → always streams, no lookup, no store, no fill task
- [x] `revalidate: <duration>|never` overrides the global TTL; `never` skips all freshness work
- [x] `fill: sync|async` forces the fill mode regardless of size
- [x] Linear first-match-wins: an exception rule placed before a broader rule demonstrably wins ("cache /debian/ except .iso")
- [x] Invalid rules (unknown aspect value, bad regex/glob, malformed conditions) abort startup with a clear error
- [x] Rule-decision counters (never-bypasses, forced admissions, forced fills) accumulate for metrics
- [x] Unit tests at the domain.RuleSet seam + end-to-end behavior tests at the HTTP boundary

## Comments

- **STALE-vs-BYPASS reconciliation (the ticket-06 post-merge note) — decided: keep BYPASS for the
  streamed stale refill, now deliberate and pinned.** When revalidation finds the origin changed and the
  refill is async-territory, this request streams (BYPASS) while the background loader refills. GLOSSARY
  cites cleanly in both directions: BYPASS explicitly lists "async fill in flight" — exactly this response —
  and STALE means "this request re-filled and served fresh bytes", which a streaming request did not do.
  The clincher is user story 24 (decision-labeled latency histogram "so that I can tell RAM-serving from
  disk-serving latency"): a streamed response has disk latency and must label BYPASS for that histogram to
  stay honest. A sync-territory stale refill still answers STALE (re-filled, served from RAM). Pinned by
  `TestStaleRefillInAsyncTerritoryAnswersBypass` (httpapi/rules_test.go), which also covers the sync-STALE
  contrast.
- **`cache: never` honored literally via a two-phase decision.** A size-free never rule (its match carries
  no `size_above`/`size_below`) is decidable before any origin work, so `ServePath` streams it with no
  lookup, no stat, no store, and no fill task — observable at the HTTP boundary as `origin stats == 0`
  (the stream stats its own handle, not the source). A size-conditioned never rule cannot decide before
  the size is known, so it takes the stat-first miss flow and streams after the stat — the stat is the
  price of evaluating the rule at all. `domain.RuleSet.Never` is the pre-size question; `Match` is the
  sized one.
- **Counter granularity** (in `domain.Stats`, accumulated in memorycache, for ticket 09):
  `RuleNeverBypasses` per streamed never response; `RuleForcedAdmissions`, `RuleForcedFills`, and
  `RuleAlwaysCapRefusals` per executed fill (singleflight-deduped, matching the fill counters).
  `RuleForcedFills` counts only real overrides — a `fill:` aspect that agrees with the size-based default
  changes nothing and counts nothing. `RuleAlwaysCapRefusals` is the warn counter for the never-overridable
  hard cap; it is incremented exactly on `domain.ErrCapRefused` from `FillAlways` (not on grew-mid-read
  drops).
- **`cache: always` mechanics**: `Cache.FillAlways` still runs the retention policy's `Admit` (so the
  frequency sketch records the access — rejected candidates count, forced ones should too) but waives the
  verdict; it keeps the full reserve-before-read protocol and reports `ErrCapRefused` when the hard cap
  refuses, which the serving flow turns into the BYPASS fallback + warn. The entry-size cutoff check in
  `fill()` is skipped only for `always` — the cap itself is never consulted there, it binds inside the
  cache.
- **For ticket 08 (autoindex)**: listing requests evaluate rules with `domain.PathTypeDir` and the
  synthetic entry's size; `path_type: dir` matching already works (seam-tested), and `domain.NoRules`
  exists as the empty set. A rule like `{ path_prefix: /debian/, path_type: dir, revalidate: never }` is
  expressible and compiles today.
- **For ticket 09 (admin/metrics)**: the compiled-rule dump for `/api/config` should serialize
  `config.Config.Rules` (the typed `[]domain.Rule` — field names mirror the YAML keys); the rule-decision
  counters are already in `domain.Stats` behind `Cache.RecordRuleDecision`. Metric names for the four
  kinds are unconstrained; suggest mirroring the GLOSSARY terms.
- 2026-12-23 (implementation): all work TDD-first on branch `ticket/07-path-rules`, at the two pre-agreed
  seams — `domain.RuleSet` (`internal/infra/rules/rules_test.go`: every matcher kind incl. path_type,
  AND-composition, first-match-wins with the debian-except-iso fixture, fail-fast on invalid
  regex/glob/aspect values/conditionless rules, override inheritance, the pre-size `Never` question) and
  the HTTP boundary (`internal/infra/httpapi/rules_test.go`: every aspect observable via `Cached-Status`
  plus origin-read counting — never → BYPASS with zero source stats, revalidate:never → hit with no stat
  (pinned to keep serving the pinned entry after a mutation, the documented immutable-content contract),
  revalidate windows overriding the global TTL in both directions, fill:async on a small file → BYPASS
  then HIT, fill:sync on a large one → MISS, always beating both the entry-size cutoff and the retention
  admission test, always + over-cap file → BYPASS + warn, exception-by-ordering end to end, and the
  STALE/BYPASS pin). Config typing is fail-fast with rule-indexed key-named errors, and
  `--check-config` exercises rule compilation (spec CLI contract, pinned in `cmd/cached` tests).

## Answer

Path rules merged to `spec/cached` in merge commit `25b406d` ("merge: ticket 07 — path rules"). All checklist items done TDD-first at the `domain.RuleSet` seam (seam 3) plus HTTP-boundary end-to-end tests; gates green at the merge. Key facts: all matchers AND-composed, linear first-match-wins per ADR-0003, fail-fast rule validation wired into `--check-config`; `cache: always` waives the admission verdict and entry-size cutoff but never the hard cap (`FillAlways` + `ErrCapRefused` → BYPASS + warn counter); the STALE-refill-streamed-as-BYPASS behavior is now deliberate and test-pinned (GLOSSARY's "async fill in flight" clause). Downstream hooks for 08 (`PathTypeDir`, `Never(path, typ)`) and 09 (four rule counters in `domain.Stats`, typed `Rules` for the config dump) recorded in `## Comments` above.
