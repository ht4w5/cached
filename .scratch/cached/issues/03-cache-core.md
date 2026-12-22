# 03: Cache core — HIT/MISS/BYPASS + hard cap

**What to build:** Repeat downloads stop hitting the disk: the second GET of a file is answered from RAM
with `Cached-Status: HIT`. Whole-file entries live in a sharded in-memory cache with reserve-before-read
byte accounting so the configured cap is never exceeded — not transiently, not under concurrent fills.
Oversized files stream (`BYPASS`) without being stored. This slice uses a temporary always-admit policy
with LRU eviction; the real retention policy is swapped in by ticket 04 at the same seam.

**Blocked by:** 02 (config foundation — needs `cache.max_size` / `cache.max_entry_size` keys).

**Status:** resolved

- [x] First GET of a file: `Cached-Status: MISS`, bytes identical to the origin; immediate second GET: `Cached-Status: HIT`, served from RAM with no origin read
- [x] Files above `cache.max_entry_size` stream with `BYPASS` and are never stored
- [x] Hard cap: with a tiny `cache.max_size` and a fixture tree larger than it, eviction keeps serving correct files and total accounted+reserved bytes never exceed the cap
- [x] Reserve-before-read: fills stat, then atomically reserve, then read; reservations released on read error and dropped when the file grew mid-read
- [x] Sharded (32 shards, per-shard quota = cap/32) with atomic byte counters
- [x] Fuzz + concurrent-fill tests (`-race`) prove the cap invariant and zero accounting drift between actual per-shard bytes and the counters
- [x] Entry values are plain byte slices; no writable alias escapes the cache (read-only views to transport)
- [x] Per-entry stats (hits, bytes served) accumulate for the later admin dump
- [x] Config keys land in YAML: `cache.max_size` (default 1GiB — testing default), `cache.max_entry_size` (default 1GiB)

## Comments

- 2026-12-23 (ticket 03 implementation): cache core complete on branch `ticket/03-cache-core`, 8 commits,
  all TDD-first. Domain gains `Entry` (key, plain `[]byte` value, size, modtime, ETag, atomic hit-path
  stats), `Decision` (HIT/MISS/BYPASS exactly as GLOSSARY fixes them), `Cache` (Lookup/Fill/Record*/
  Stats), `Stats`, and the retention seam split as **`AdmissionPolicy` + `Evictor` composed into
  `Policy`** — one object implements both so 04's W-TinyLFU admission test can see eviction victims;
  swapping it touches no accounting or sharding.
- `internal/infra/memorycache` implements `domain.Cache`: `Options{Cap, Shards, NewPolicy}` (NewPolicy
  nil → the temporary always-admit LRU in `lru.go`), FNV-1a shard mapping, per-shard quota = cap/shards,
  atomic byte counters with every mutation under the shard lock (reservation check-and-hold is
  serialized; commit drops the reservation *before* charging the entry so lock-free observers only ever
  see a transient under-count, never an overshoot). `Fill` = stat → Admit → reserve →
  `io.ReadFull` into an exactly-stat-sized buffer (reads bounded by the reservation) → one probe byte
  (growth) → commit. Accounted bytes = `len(key)+len(value)+domain.EntryOverhead` (256).
- Semantic decisions worth knowing for later tickets: (a) a fill larger than the shard's whole quota is
  refused *before* any eviction — evicting to discover impossibility would discard hot data for nothing;
  (b) a reservation that does not fit evicts just enough victims, then refuses (BYPASS);
  (c) concurrent non-coalesced fills of the same key (until ticket 06) are safe: last committer wins,
  the replaced entry's bytes are released and it is *not* counted as an eviction; (d) entry stats are
  hit-path stats (`RecordHit` bumps entry hits + bytes served; the filling MISS response counts only in
  the aggregate `BytesServedFromCache`); (e) `Fill` never closes the caller's file handle — the app
  streams the same handle when a fill cannot store.
- Serving path: `app.FileServer.ServePath` goes lookup → (HIT: `bytes.NewReader(entry.Bytes)`, no
  origin read) → (miss: cutoff check → `Fill` → MISS from RAM, or BYPASS stream of the origin file,
  which also covers hard-cap refusals, grown-mid-read drops, and read-error fallbacks after a re-stat
  and seek-back). The handler counts body bytes via a `countingWriter` and reports through
  `FileServer.Served` → `RecordHit/RecordMiss/RecordBypass`. **Trade-off to revisit with ticket 09:**
  the counting wrapper hides the `io.ReaderFrom` fast path, so BYPASS streaming currently copies through
  userspace instead of kernel sendfile — exact bytes-served counters and sendfile are mutually
  exclusive at this layer; if bypass throughput matters, 09 can add a ReadFrom-preserving counter.
- Config: ticket 02's raw `cache` node was replaced by a typed struct **with an inline catch-all**
  (`Later map[string]any \`yaml:",inline"\``) — the three shipped keys fail fast with key-named errors,
  while later-slice keys (04's `admission_weight`, 06's `sync_fill_max`, …) stay tolerated per ticket
  02's forward-compat contract ("operator files written against the full planned schema keep loading as
  each slice ships"). Defaults: max_size 1GiB, max_entry_size 1GiB, shards 32; `cache.shards` validated
  1..4096; `--cache-size` wins over file and default and now rejects non-positive values.
- Testing per the spec's pre-agreed seams, nothing else: HTTP boundary (MISS→HIT with a counting
  FileSource proving no origin read on HIT; range/304/HEAD on cached bytes; BYPASS above cutoff never
  stored; failed-fill fallback still serves origin bytes; tiny-cap eviction keeps serving correct files;
  subprocess test pins the full wiring) and `domain.Cache` seam in `memorycache_test` (external test
  package — no private internals): roundtrip, LRU eviction with touch recency, impossible-fill refusal,
  release-on-read-error, growth-drop, decision/bytes counters, and the fuzz test — 8 workers over
  shared keys with injected read errors and grown files against a tiny cap, an invariant sampler
  asserting accounted+reserved ≤ cap at every observation, and a final recompute asserting zero drift
  and no leaked reservations; green under `-race -count=5`.
- Note for ticket 04: `Admit(key, accounted)` is called under the shard lock *before* reservation, so the
  sketch increment for rejected candidates belongs there; `Insert(e, accounted)` receives the accounted
  size for byte-weighted bookkeeping. `Stats()` takes each shard's lock briefly (cold path).

## Answer

Cache core merged on branch `ticket/03-cache-core` (based on `spec/cached` tip; merge back is a
no-op fast-forward of the spec branch's maintainer). All checklist items done TDD-first, 8 commits.
The second GET answers `Cached-Status: HIT` from RAM with zero origin reads; the hard cap
(accounted+reserved ≤ `cache.max_size`) is proven under fuzzed concurrent fills with `-race`, with zero
accounting drift; oversized files stream BYPASS and are never stored. The retention seam
(`domain.Policy` = `AdmissionPolicy` + `Evictor`) is where ticket 04 drops in W-TinyLFU without
touching accounting or sharding. Open follow-up recorded above: sendfile vs counting-writer on the
BYPASS path (revisit with ticket 09's metrics work).

## Answer

Cache core merged to `spec/cached` in merge commit `4a727fd` ("merge: ticket 03 — cache core"). All checklist items done TDD-first (9 commits on `ticket/03-cache-core`); `go build`/`go vet`/`go test -race ./...` green at the merge. Key facts for later tickets: the retention seam is `AdmissionPolicy` + `Evictor` in `internal/domain/policy.go` (ticket 04 swaps the temporary LRU there; `Admit` runs under the shard lock before reservation — preserve the commit ordering the fuzz sampler depends on); semantic decisions and the sendfile/counting-writer trade-off (revisit in 09) recorded in `## Comments` above.
