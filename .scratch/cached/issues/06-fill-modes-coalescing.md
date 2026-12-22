# 06: Fill modes — async fill + coalescing

**What to build:** Large uncached files stop delaying clients: requests above the sync threshold stream
immediately from disk (`BYPASS`) while a background loader fills the cache entry; later requests HIT.
Concurrent requests for the same missing file coalesce — one loader, every requester served — and a
streaming client never waits for a background fill. Under memory pressure a fill may be silently dropped;
the client already got its streamed copy, so nothing breaks.

**Blocked by:** 03 (cache core).

**Status:** resolved

- [x] Small misses (≤ `cache.sync_fill_max`, default 4MiB) fill synchronously: the request waits milliseconds and is then served from RAM (`MISS`)
- [x] Large misses stream immediately (`BYPASS`) with first-byte latency ≈ file open, not full read; a background loader fills the entry; a subsequent GET is `HIT`
- [x] N concurrent sync misses for the same path → exactly one fill; all waiters served from the shared result
- [x] N concurrent async misses for the same path → exactly one loader spawned; every request streams independently (no one waits for the loader)
- [x] A client cancelling mid-stream does not abort the background fill; a failed/dropped fill (reservation refused under pressure) leaves serving correct
- [x] Fill counters by mode (sync/async) accumulate for the later metrics exposure
- [x] Config key: `cache.sync_fill_max`

## Comments

- 2026-12-23 (ticket 06 implementation): fill modes complete on branch `ticket/06-fill-modes-coalescing`,
  9 commits, all TDD-first, on the pre-agreed HTTP seam (`httptest` + counting/gated FileSource doubles).
  New `internal/app/coalesce.go` holds the machinery: a `coalescer` with two `golang.org/x/sync/singleflight`
  groups (result-sharing `Do` for sync fills; `DoChan` for loader spawns), the background-loader bookkeeping,
  and `FileServer.Shutdown`.
- **Miss path is stat-first now**: `ServePath` looks up, then `src.Stat` decides servability and mode
  (over `max_entry_size` → stream; ≤ `sync_fill_max` → sync; else → async) *without holding a handle*;
  only the winning path opens one. This is what makes "N concurrent misses → exactly one origin read"
  literally true: the sync fill opens its own handle *inside* the singleflight (waiters never open),
  and each BYPASS response / async loader owns its own handle. `NewFileServer` is now
  `(src, cache, maxEntrySize, syncFillMax)`.
- **Sync coalescing semantics**: the singleflight fn re-checks `Lookup` inside the window, so a fill that
  landed between a caller's miss and the window is served as a shared MISS without a second read; a failed
  or refused fill fans out to per-caller fallback streaming (each caller opens a fresh handle) — the old
  03 flow of seek-back-and-reuse-the-fill-handle is gone. `flakySource`/`failingFile` in handler_test now
  model that: first open reads broken, later opens serve the real file.
- **Async coalescing semantics**: `DoChan`'s function *is* the loader, so the dedup window stays open for
  the whole load; callers drop the buffered result channel — nobody waits (the channel send can't block).
  A dropped fill (reservation refused) leaves no entry, so the *next* miss spawns a fresh loader attempt —
  cheap (stat + reserve-refusal, no read) and self-limiting. Cancellation is structurally safe: the
  streaming handle and the loader handle are separate, and the async path ignores the request context.
- **Shutdown**: loader bookkeeping is a mutex-guarded counter + `stopped` flag (deliberately not a
  WaitGroup, which would race an `Add` landing while `Wait` runs); `Shutdown(ctx)` refuses new loaders and
  drains in-flight ones until ctx expires. main.go drains after `app.Run` (the HTTP drain) — request
  goroutines are the only spawners, so the count can only fall from there. "Cancelled" means no new
  spawns; an in-flight read is uninterruptible but bounded by its reservation, so drains terminate.
- **Counters**: `domain.FillMode` (`sync`/`async`), `Stats.SyncFills/AsyncFills`, `Cache.RecordFill`;
  memorycache accumulates. One increment per *executed* fill — coalesced groups count once — so the
  counters are also the coalescing observable (the spec's testing decision). Ticket 09 reads them from
  `Stats()`; ticket 07 reuses the `FillMode` values for its `fill:` rule aspect.
- Test-double notes worth keeping: a gated origin whose first read returns a *full chunk* (like a real
  file read under `io.CopyN`) — a 1-byte first read never flushes the server's 4KB response buffer, so the
  client would hang awaiting headers; the async fixtures need `cap`/shards sized so the per-shard quota
  exceeds the file (03 refuses fills larger than a shard's whole quota before any eviction), hence
  `cap: 32MiB, shards: 32` for the 256KiB fixture. Immediacy is proven deterministically: a chunk is
  delivered client-side while the fill is gated (reservation held, nothing committed).
- Merge pointers for siblings: `internal/domain/cache.go` gained `FillMode`, two `Stats` fields, and
  `RecordFill` (05's freshness work may also extend the `Cache` interface — small textual overlap expected
  there and next to `RecordBypass` in memorycache); `fileserver.go`'s `ServePath` was restructured top to
  bottom (05's revalidation hook lands at the top of its hit path); `handler_test.go`'s fixture,
  constructor helpers, and doubles changed shape (`newCachedServer`/`newCachedServerFS`/`newGatedServer`).

## Answer

Fill modes merged on branch `ticket/06-fill-modes-coalescing` (based on `spec/cached` tip). Small misses
(≤ `cache.sync_fill_max`, default 4MiB) fill synchronously and coalesce — N concurrent misses run exactly
one origin read and every waiter is served from the shared entry (`MISS`); larger misses stream immediately
(`BYPASS`, first byte ≈ file open) while a singleflight-deduped background loader fills under the same
reserve-before-read protocol, so a subsequent GET is `HIT`. Client cancellation cannot abort a fill
(separate handles), a refused reservation silently drops it (ADR-0002) with serving untouched, fill
counters by mode accumulate in `domain.Stats` for 09, and graceful shutdown refuses new loaders and
drains in-flight ones after the HTTP drain. `gofmt`, `go vet`, and `go test -race ./...` green.

## Answer

Fill modes + coalescing merged to `spec/cached` in merge commit `6517537` ("merge: ticket 06 — fill modes + coalescing"). All checklist items done TDD-first at the HTTP seam; gates green at the merge after three-way reconciliation with tickets 04+05. Key facts: sync path is singleflight result-sharing (one origin read for N waiters); async path dedupes only the loader spawn (`DoChan`, nobody waits, cancellation-independent); `domain.FillMode` + `Stats.SyncFills/AsyncFills` reused by ticket 07's `fill:` aspect; loaders drain on every exit path. Post-merge semantic note: a STALE refill above `sync_fill_max` answers BYPASS (GLOSSARY BYPASS lists "async fill in flight") — ticket 07 owns making this deliberate and tested.
