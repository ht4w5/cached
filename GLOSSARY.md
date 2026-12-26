# cached

An in-memory caching file server that fronts one fixed repository directory (apt/dnf mirrors) behind nginx.
Its vocabulary covers serving decisions, freshness actions, cache structure, filling, and per-path policy.

## Language

### Serving decisions

Values of the `Cached-Status` response header and the request-latency histogram labels.
In the histogram the label is the decision value in Prometheus's lowercase form
(`hit|miss|bypass|stale`), per the spec's user story 24; the header carries the value verbatim.

**HIT**:
Served from cache without touching the origin.
_Avoid_: "cache hit", "warm"

**MISS**:
Was uncached; this request filled it.
_Avoid_: "cold", "first"

**BYPASS**:
Streamed from origin without being cached for this request (size cutoff, `cache: never` rule,
minimum-access gate, in-flight async fill, hard-cap refusal, or reservation-budget refusal).
_Avoid_: "skip", "passthrough", "stream"

**STALE**:
Was cached; revalidation found the origin changed; this request re-filled and served fresh bytes.
_Avoid_: "expired", "invalidated" — a STALE response never serves old content.

### Freshness actions

**Revalidate**:
The per-hit origin check (size + mtime) that guards HITs against in-place repo updates.
_Avoid_: "refresh" (that is the admin action), "check"

**Refresh**:
Admin-forced revalidation of one cached path: evict if changed, re-fill through the normal pipeline, return immediately.
_Avoid_: "reload", "warm"

**Reconcile**:
The periodic self-audit sweep: accounting drift always; checksum verification when enabled.
_Avoid_: "scrub", "gc"

### Cache structure

**Entry**:
One cached origin file or listing: key, bytes, size, modtime, and access stats. Immutable after admission.
_Avoid_: "object", "item", "blob"

**Shard**:
A fixed partition of the cache with its own lock, lists, and byte quota (the cap divided evenly).
_Avoid_: "bucket", "region"

**Window**:
The small new-entries LRU that absorbs bursts before admission decides.
_Avoid_: "front", "lobby"

**Probation / Protected**:
The two segments of the main space; a second hit promotes Probation → Protected. Eviction order: window tail, then Probation, then Protected.
_Avoid_: "hot/cold", "tier1/tier2"

**Sketch**:
The approximate frequency table over all requested paths, rejected ones included; periodically halved so old popularity ages out.
_Avoid_: "counter table", "bloom filter"

**Reservation**:
Bytes held against the cap before a fill reads, so concurrent fills can never overshoot the cap.
_Avoid_: "allocation", "claim"

**Reservation budget**:
The optional per-shard cap on in-flight `Reservation` bytes (`cache.max_reserved_ratio` × shard quota). A fill that would exceed it is refused before evicting any committed entry and streams `BYPASS`; disabled at ratio 0.
_Avoid_: "quota" (that is the shard's whole byte cap), "reservation cap"

**Listing**:
A generated directory index (autoindex, html or json) stored as an entry and revalidated on the directory's mtime.
_Avoid_: "autoindex entry", "index page" as if separate concepts — there is one concept.

**Entry list**:
The persisted, ordered list of cached origin-file keys (no bytes, metadata, or stats): least valuable first from retention eviction order, saved atomically on graceful shutdown (and optionally periodically), loaded on startup to prefill the cache. Synthetic listing keys are excluded.
_Avoid_: "manifest", "hint file", "cache dump"

### Filling

**Fill**:
Loading an origin file into the cache. Sync fills make the request wait; async fills stream the request and load in the background.
_Avoid_: "fetch", "prefetch"

**Loader**:
The background task of an async fill; concurrent requests for the same path stream independently and share at most one loader.
_Avoid_: "worker", "job"

**Prefill**:
The background, byte-rate-limited startup load of Entry list paths from the origin back into the cache. Not user traffic: it bypasses admission/gate/sketch bookkeeping, respects current rules and the hard cap, and reports dedicated observation counters.
_Avoid_: "preload", "restore", "warm-up", "warm" (bytes are re-read from the origin, not loaded from disk)

### Origin

**Allowed prefix**:
An absolute filesystem path prefix that a symlink inside the served tree may resolve into, in addition to the repository root. Configured under `server.allowed_prefixes`; never a URL namespace (requests always start at the root), and a symlink resolving outside every allowed prefix is absent.
_Avoid_: "extra root", "alias" for the configuration concept.

**Disk read rate limit**:
The optional process-wide cap (`cache.max_disk_read_bytes_per_sec`) on aggregate origin-file byte throughput across sync fills, async loaders, BYPASS streams, and restart prefill. Each read waits for its byte budget before touching the origin (backpressure, never rejection); metadata `Stat` / `ReadDir` calls and non-origin I/O are not limited. Disabled at `0` (unlimited).
_Avoid_: "speed limit", "throttle" (the latter is a verb for the effect, not the concept)

### Policy

**Admission gate**:
The fixed-window minimum-access pre-fill check (`cache.min_accesses` / `cache.access_window`): a path must be requested at least N times in the current epoch-aligned tumbling window before a miss may fill; below-threshold requests stream `BYPASS` with no reservation or loader. `cache: always` and admin refresh override it, never the hard cap.
_Avoid_: "throttle", "rate limit" (it is an admission threshold, not a request rate)

**Rule**:
An ordered config line: matchers (ANDed) plus aspect overrides; first match wins, no match → global defaults.
_Avoid_: "location", "route"

**Aspect**:
One of the three rule overrides: `cache` (always | never), `revalidate` (interval | never), `fill` (sync | async).
_Avoid_: "flag", "directive"
