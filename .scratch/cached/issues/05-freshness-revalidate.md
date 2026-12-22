# 05: Freshness — revalidate + STALE

**What to build:** Repo mirrors mutate files in place, so every hit revalidates against the origin: a
cheap stat (size + mtime) confirms the entry; a mismatch evicts, refills, and the request is answered with
fresh bytes as `Cached-Status: STALE`. Clients never receive old content after a sync. A global
revalidation TTL batches the stats for very high QPS at the cost of bounded staleness.

**Blocked by:** 03 (cache core).

**Status:** resolved

- [x] Modifying a cached file (size or mtime) → next GET responds `Cached-Status: STALE` with the new bytes; the GET after that is `HIT`
- [x] Unchanged files revalidate via stat only — no origin read, bytes served from RAM
- [x] `cache.revalidate_ttl`: default 0s (revalidate every hit); a positive TTL demonstrably batches staleness (test with a short TTL)
- [x] Entries are immutable after admission — a changed origin evicts and refills a new entry, never mutates the live one
- [x] Decision values match GLOSSARY.md exactly (HIT/MISS/BYPASS/STALE) in headers and tests
- [x] Config key: `cache.revalidate_ttl`

## Comments

- 2026-12-23 (ticket 05 implementation): freshness complete on branch `ticket/05-freshness-revalidate`,
  5 commits, all TDD-first (red observed before each green). The serving path now runs lookup →
  revalidate → serve: every HIT stats the origin (size + mtime via `FileSource.Stat`, never an open);
  a match re-arms the entry's validation timestamp and serves from RAM, a mismatch evicts the immutable
  entry and refills through the normal fill pipeline, answering `Cached-Status: STALE` with fresh bytes.
- Domain: `DecisionStale` joins the decision values verbatim from GLOSSARY; `Stats` gains `Stales`
  (STALE is its own counter — never folded into hits or misses; its body bytes count as served from
  cache, since a STALE response is the re-filled RAM entry). `Cache` gains `Evict(key) bool` — the
  invalidation primitive freshness needs and the admin `/api/evict` (ticket 09) reuses — and
  `RecordStale(bodyBytes)`. `Entry` gains atomic validation bookkeeping (`MarkValidated`/`ValidatedAt`)
  alongside its hit counters: content and identity stay immutable after admission; validatedAt is access
  bookkeeping, set at admission (a fill just read exactly the stat'ed bytes) and on every successful
  revalidation.
- Semantic decisions worth knowing for later tickets: (a) an invalidation is NOT a pressure eviction —
  `shard.remove` is split out of `shard.evict` so `Evict`/commit-replace don't touch the eviction counter
  (a repo sync that revalidates everything must not look like memory pressure); (b) a vanished origin file
  (stat → `fs.ErrNotExist`) evicts the entry and 404s — the origin is the truth, same as a miss;
  (c) a revalidation stat error that is NOT NotExist propagates → the handler 500s rather than serving
  unconfirmed bytes (GLOSSARY: a STALE response never serves old content; a HIT we cannot confirm is
  not served either); (d) a mismatched refill that cannot be stored (grew past the cutoff meanwhile,
  hard-cap refusal, read failure) falls back to streaming as an honest BYPASS — decision values stay
  exact; (e) within a positive TTL window a HIT may serve the previous fill's bytes — bounded staleness
  is the knob's documented price, and the test asserts it explicitly.
- The TTL lookup goes through `FileServer.revalidateWindow(key)` so ticket 07's per-rule `revalidate`
  aspect plugs a rules-aware resolver in at that one method (no rules exist yet, per scope). Ticket 09
  reads `Stats.Stales` for the `stale` decision counter and the latency histogram's `stale` label.
- Config: `cache.revalidate_ttl` moved out of the inline catch-all into the typed cache struct — a Go
  duration, default `0s`, negatives rejected with a key-named error, documented in
  `config.example.yaml`. Operator files written against the full planned schema keep loading.
- Testing per the spec's pre-agreed seams, nothing else: HTTP boundary (`freshness_test.go` + a
  cmd-boundary wiring test) with a counting FileSource extended to count `Stat` separately from `Open`,
  so tests prove "revalidated via stat, zero origin reads"; `domain.Cache` seam for `Evict`/`RecordStale`
  semantics plus a concurrent Fill/Evict/Lookup storm under `-race` (zero drift, no leaked reservations).
  No test peeks into private state; entry immutability is observed through released accounting and the
  STALE/HIT sequence.

## Answer

Freshness merged on branch `ticket/05-freshness-revalidate` (based on `spec/cached` tip; merging
`spec/cached` back is a no-op). Every HIT revalidates via a cheap origin stat; a changed origin answers
`Cached-Status: STALE` with fresh bytes and the next GET is a HIT of the new entry — old content is never
served after a sync, and a deleted origin file 404s with its entry invalidated. `cache.revalidate_ttl`
(default 0s) batches the stats within a trusted window at the documented price of bounded staleness,
with the per-key plug-in point (`FileServer.revalidateWindow`) ready for ticket 07's rules and
`Stats.Stales` accumulating for ticket 09's metrics. Entries are never mutated after admission: a changed
origin means evict + a NEW entry, with the old entry's bytes released (asserted via accounting at the
HTTP seam). gofmt clean, `go vet` clean, `go test -race ./...` green.

## Answer

Freshness merged to `spec/cached` in merge commit `c2288c7` ("merge: ticket 05 — freshness revalidate + STALE"). All checklist items done TDD-first at the HTTP seam; gates green at the merge. Key facts: hit path revalidates via Stat (size+mtime) with TTL-window skip routed through `FileServer.revalidateWindow(key)` (ticket 07's per-rule override plugs in there); invalidations don't count as pressure evictions; within-window HITs are legitimate bounded staleness — semantic decisions in `## Comments` above.
