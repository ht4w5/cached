# Plan: `cached` — in-memory caching HTTP file server for package mirrors

## Context

Greenfield Go service (repo currently contains only `go.mod`, module `github.com/ht4w5/cached`, Go 1.27.4).
`cached` fronts a fixed directory of repository files (Debian apt, Rocky dnf, …) and serves them over HTTP
with a bounded in-memory cache (production quota 32–48 GiB). It runs behind nginx over TCP or a Unix socket
(speaking h2c), must never OOM (hard cap), and adapts to the real request distribution.

**Workload profile** (drives every design decision below):

- **Tiny, ultra-hot metadata**: `repomd.xml`, `Packages.xz`, `Release`, `filelists.xml.gz` — requested by
  every client on every `apt update` / `dnf check-update`. A few KB each, must always stay cached.
- **Popular packages**: medium-hot, hundreds of KB to tens of MB.
- **Hot large ISOs**: a few multi-GiB images that are genuinely hot — multi-GiB entries must be cacheable,
  and first-byte latency must not wait for a full read (→ async fill below).
- **Long one-hit tail**: most `.deb`/`.rpm` files are downloaded once per update cycle and never again.
  Nightly "update storms" are scan bursts: thousands of clients fetching mostly-disjoint sets right after
  a repo refresh. Plain LRU/LFU gets polluted by these.
- **Origin mutates in place**: mirrors rsync files; a naive cache serving stale metadata after an update
  is a correctness bug (clients would see mixed old/new repo state).

**Data request** — to validate policy defaults and sketch sizing, a 24h analysis is offered. Fields needed,
per file: `relative path`, `size in bytes`, `request count`, `bytes served`. Optional but valuable:
per-hour request histogram (burstiness after syncs) and unique-client count.

**Autoindex**: existing services rely on nginx reading the root directly and generating directory autoindex
listings. With `cached` in front, nginx no longer reads the tree, so `cached` must generate listings itself:
`html` and `json` modes, statically configured (no per-request negotiation). Details below.

## Approach

### Path rules (attribute overrides applied from an ordered rule list)

Per-path behavioral overrides, consistently named as **`<aspect>: <value>`** attributes on each rule
(accepted from feedback: all proposed extras are in). Unset aspects inherit the global policy.

- **`cache: always | never`** — admission control (optional; unset = default W-TinyLFU admission)
  - `always`: skips the admission policy and overrides `cache.max_entry_size`. **The hard `cache.max_size`
    cap still binds — a rule can never force a file beyond it**: a file that cannot fit is *not cached*,
    streams `BYPASS`, and increments a warn counter/metric.
  - `never`: never cache; always stream (`BYPASS`) — no cache lookup, no store, no fill task.
- **`revalidate: <duration> | never`** — freshness (optional; unset = global `cache.revalidate_ttl`)
  - `never`: assume fresh — skip all hit-path stat revalidation; entry stays until evicted by memory
    pressure. For immutable content.
  - `<duration>`: per-rule revalidation interval (e.g. `30s`).
- **`fill: sync | async`** — fill mode (optional; unset = size-based default: ≤ `sync_fill_max` → sync,
  larger → async)

Rule matchers — conditions within one rule **AND** together:

1. `path_exact` — exact path relative to root (e.g. `/repo/neverchanges.tar.gz`)
2. `path_prefix` — (e.g. `/debian/`)
3. `path_suffix` — (e.g. `.iso`)
4. `path_regex` — anchored by the user, compiled at startup
5. `path_glob` — glob match
6. `size_above` / `size_below` — byte comparisons (evaluated against entry size on hits, stat size on
   misses — no extra IO)
7. `path_type: file | dir | any` — explicit rule target: regular file requests (`file`), autoindex
   synthetic listing entries (`dir`), or both (`any`, the default)

**Evaluation order — confirmed: linear, first-match-wins in config order.** Auto-ordering by specificity
was rejected: precedence would be hard to predict (regex vs prefix ties) and exceptions
("cache everything under `/debian/` *except* `.iso`") would become inexpressible; linear matches the
nginx-location/nftables mental model, and exceptions are expressed by ordering a more specific rule first.
Rules compile once at startup into a cheap ordered matcher array; per-request evaluation is a linear scan
(hash / bytes / suffix / compiled regexp / size compares), fine for tens of rules. Startup validation
fails fast on unknown aspect values, invalid regex/glob, malformed conditions. No rule matched →
global defaults. Rules apply to **both** regular file requests and autoindex synthetic (directory-listing)
entries — explicitly selected via `path_type` — e.g. `{ path_prefix: /debian/, path_type: dir,
revalidate: never }` freezes listing freshness without touching the files under the prefix.

### Cache policy: W-TinyLFU-style (online traffic ranking) — comparison with "rank by generated traffic"

The proposed alternative — *evaluate each file's generated traffic, rank files by it, cache the top-N until
the cap is full* — is the **offline optimum** (Belady-like greedy) and W-TinyLFU is its **online O(1)
approximation**. Direct ranking is worse for this workload because:

- **Regime changes on every repo sync**: new metadata is the hottest thing the instant a sync lands; a
  windowed ranking needs a full measurement window to notice, and holds stale entries after they die.
- **Unbounded stats table**: ranking needs per-file traffic for millions of paths + periodic recompute.

So the plan keeps the W-TinyLFU machinery (sketch ≈ recent traffic estimate, admission test ≈
"is candidate ranked above victim", periodic halving ≈ sliding window/aging), but adds the traffic idea as
a knob — **the sketch increment can be byte-weighted**, making it rank by bytes served instead of request
count:

- `admission_weight: requests` — +1 per access (classic W-TinyLFU)
- `admission_weight: bytes` — + bytes-served/64KiB per access (pure traffic ranking, favors ISOs)
- `admission_weight: hybrid` (**confirmed default**) — `1 + log2(size/64KiB)` per access: high-frequency
  metadata stays admitted, hot ISOs rank above their request count suggests, one-hit tail still fails
  admission

Concretely:

- **Count–Min sketch** (4 rows, 4-bit counters, periodic halving = built-in aging) tracks approximate
  weighted access frequency for *all* keys, including rejected ones.
- **Small window LRU** (~1% of capacity) receives all new entries → absorbs bursts.
- **Main segmented LRU** (probation ~20% / protected ~80%); 2nd hit promotes probation → protected.
  Eviction order: window tail → probation tail → protected tail.
- **Frequency admission test**: window entry must beat `sketch(victim)` to enter main. One-hit tail files
  fail → streamed from disk once, never cached. Ultra-hot metadata passes trivially → permanently resident.
- Hot ISOs: pass the hybrid/byte-weighted test despite size; per-path control via rules
  (`cache: always|never`) and `max_entry_size`.

**Analytics** come from the service itself, not nginx logs:

- `GET /metrics` (admin listener, VictoriaMetrics exposition): aggregate counters/gauges with bounded
  cardinality — hits/misses/bypass/stale/evictions, bytes served from cache vs disk, accounted+reserved
  bytes, entry count, accounting drift (reconciliation sweep) + entry integrity failures
  (opt-in `cache.integrity_check`), per-shard accounted+reserved gauges (skew observability),
  per-fill-mode counters, rule-decision counters (e.g. `cache: never` bypasses, `always` forced admissions,
  sync/async fills), and **request latency**:
  `request_duration_seconds` histogram labeled by cache decision (`hit|miss|bypass|stale`).
- `GET /api/entries` (admin listener): per-file detail for **cached** files — size, hits, bytes served,
  segment, age, last access. This is the retention-analysis view; per-file Prometheus series for millions
  of paths were considered and rejected (cardinality/churn).
- Response header `Cached-Status: HIT|MISS|BYPASS|STALE` kept (`Cached-` prefix, not `X-`) — cheap,
  useful for spot checks and optional nginx logging.

### Memory model & hard cap (never OOM)

Two distinct limits:

- **`cache.max_entry_size`** — admission cutoff: entries larger than this are never cached (they stream
  from disk, `BYPASS`) **unless a rule sets `cache: always`**, which overrides this cutoff.
- **`cache.max_size`** — the hard cap. **Never overridable, by rule or otherwise**: even a
  `cache: always` file larger than what the cap can hold is *not cached* — it streams `BYPASS` and bumps a
  warn counter/metric. This is the OOM guard.

Mechanics:

- Whole-file caching; **accounted bytes** per entry = `len(key) + len(value) + 256` (fixed struct
  overhead). Sharded cache (32 shards, per-shard quota = cap/32) with atomic byte counters; per-shard
  quotas trade a documented worst case — path-hash skew can strand up to one shard's quota (~1.25GiB at
  40GiB) — for having no cross-shard eviction machinery; per-shard gauges in `/metrics` expose the skew.
- **Reserve-before-read protocol**: on a fill, `stat` first, then atomically *reserve* the size; only then
  read. If reservation fails → evict from tails; still fails → skip caching. Reservation is released on
  read error and dropped if the file grew mid-read.
  → Total accounted+reserved bytes never exceed the cap, even transiently, even under concurrent fills.
- Outer guards (documented in README + compose example): `GOMEMLIMIT = cap + ~2GiB` (Go GC soft limit),
  container memory limit as the cgroup OOM boundary.

**Memory correctness & protection — evaluated, checks adopted:**

- *Pointer-free claim*: true by construction — entry values are plain `[]byte` (no pointers anywhere in
  cached data), so the GC marks them no-scan and a huge live cache doesn't inflate the mark phase.
  Enforced by a unit test asserting entry values stay `[]byte` (never a struct with pointers).
- *Accounting drift check*: the hard-cap invariant depends on our own counters; a bug (leaked reservation,
  unaccounted store) would silently break it. Therefore: **periodic reconciliation** — a background job
  (`cache.reconcile_interval`, default `1m`) walks all shards, recomputes actual accounted bytes, and
  compares against the atomic counters; any drift → zerolog error + `cached_accounting_drift` metric
  (visible in `/metrics`). The fuzz/unit tests already assert zero drift under concurrent fills; this is
  the runtime backstop.
- *Corruption protection*: Go memory-safety already rules out wild writes; the residual risks are (a) an
  in-process bug mutating an admitted entry through some alias, and (b) bit flips on non-ECC hosts.
  Adopted: immutability discipline — entries are never written after admission; transport receives a
  `bytes.Reader` (read-only view), no writable alias ever escapes the cache; enforced by `-race` in CI
  plus review — and an **opt-in** per-entry CRC32C integrity check (`cache.integrity_check: true`,
  default `false`): when enabled, CRC32C (hardware-accelerated, stdlib `hash/crc32`) is computed at
  admission and verified on its own cadence (`cache.integrity_interval`, default `10m` — hashing the whole
  cache on the `1m` reconcile sweep would burn seconds of CPU per minute at 40GiB) — failure → warn log,
  `cached_integrity_failures` metric, auto-evict of the corrupted entry. Per-request verification
  rejected (hot-path CPU for a risk better covered by sweep + tests).
- *GOMEMLIMIT is soft*: the GC may overshoot it by up to 50% (death-spiral protection) — which is exactly
  why the cgroup/container limit remains the final boundary in the three-layer scheme.
- *mmap slab pre-allocation — evaluated, rejected for v1*: a pre-faulted, hugepage-backed arena would cut
  fill-time page faults and TLB misses across a 40GiB resident set, and `mprotect(PROT_READ)` after fill
  would turn accidental writes into segfaults (a corruption backstop). Not adopted now because: serving
  from RAM is copy-to-socket bound (faults are one-time per page at fill; TLB is not the measured
  bottleneck); a custom arena re-implements malloc (size classes, fragmentation); raw `mmap` allocations
  are invisible to `GOMEMLIMIT` — it would blind layer 2 of the three-layer scheme — and to pprof heap
  profiles. Re-evaluation trigger: if soak/benchmarks at 40GiB show fill-time fault stalls or TLB
  pressure, add an opt-in slab mode (`MADV_HUGEPAGE` arena + read-only `mprotect` = perf + corruption
  backstop in one).

### Fill modes: synchronous vs async

- **Sync fill** for small files (≤ `sync_fill_max`, default 4MiB, confirmed): client waits milliseconds for
  the read, then is served from RAM. Metadata freshness stampede case — coalesced by singleflight, so one
  read serves all waiters.
- **Async fill** for larger files (ISOs, big packages): the requesting client is answered **immediately**
  (`BYPASS`, streaming from disk — sendfile path, first byte = file open, not full read), while a
  background singleflight task loads the file into the cache under the same reserve-before-read protocol.
  Subsequent requests hit RAM.
- Why async for large: TTFB for a multi-GiB ISO is decoupled from the full read; client cancellation
  doesn't abort the fill; the only cost is one extra disk read (usually absorbed by page cache).
- **Coalescing semantics**: a streaming client never waits for a background fill — async-territory misses
  stream immediately, and singleflight dedupes only the *spawn* of the background loader (N concurrent
  same-key requests → exactly one loader; all N stream independently). Result-sharing singleflight exists
  only on the sync path.
- Under memory pressure the background fill can be dropped (reservation refused) — the entry simply never
  materializes; correctness is unaffected since the client already got the streamed copy.
- Per-rule `fill: sync|async` override forces the mode regardless of size.

### Freshness (repo files change under us)

Every hit revalidates with a cheap `stat` via `os.Root` (page-cached, ~µs): if `size` or `mtime` changed →
evict old entry, refill, respond `STALE→MISS`. Global `revalidate_ttl` (default `0s` = every hit,
configurable, e.g. `5s` batches staleness for very high QPS); per-rule `revalidate: <duration> | never`
override (`never` = assume fresh, skip all revalidation — confirmed).
Decision values are exact terms (see `GLOSSARY.md`): **HIT** served from RAM; **MISS** uncached, this
request filled it; **BYPASS** streamed, not cached this request; **STALE** was cached, origin changed,
this request re-filled and served fresh — so "STALE→MISS" above means evict + treat as miss + respond
`Cached-Status: STALE`. Admin **refresh** reuses the normal fill pipeline (sync ≤ `sync_fill_max`, else
async in background) and returns immediately: `status: refreshed | refreshing | not_cached`.

### Autoindex (replaces nginx's `autoindex on`)

- `autoindex.mode: html | json | off` — static config, one mode for the whole server.
- **HTML mode**: clean, human-readable listing (own minimal styling — no byte-compatibility with nginx
  required; only human consumers expected).
- **JSON mode**: **kept compatible with nginx's `autoindex_format json` output** — same field names and
  shapes: array of `{name, type, mtime, size}`, dirs with trailing `/`, `type: directory|file`, HTTP-date
  mtime, size as string (`"-"` for directories). Machine consumers keep working unchanged; golden-tested
  against real nginx output.
- `off` → directory requests 404.
- **Caching evaluation**: yes, cache listings — generated listing bytes for a directory can be large
  (pool dirs with 10k+ entries ⇒ readdir + stat-per-entry on every request is the expensive case), and
  listing pages for repo roots are hot. Listings flow through the **same cache machinery**: stored as
  entries under synthetic keys (`\x00index:<dir>`), same W-TinyLFU admission/eviction (rules apply — listings are matched by `path_type: dir` rules),
  same byte accounting, same singleflight, served by `ServeContent` with `ETag`/`Last-Modified` =
  directory mtime.
- **Machinery overlap / reuse**: the only new primitives are `FileSource.ReadDir(path)` (backed by
  `os.Root.ReadDir`) plus two renderers (html/json, one file). Fill, coalesce, reserve, admission, eviction,
  conditional-request handling are all reused as-is.
- Freshness: listings revalidate on the *directory's* mtime (add/remove changes it); a matching rule with
  `revalidate: never` skips even that. Cosmetic staleness: per-file size/mtime shown inside a listing may
  lag an in-place file edit until revalidation — harmless (actual file GETs are always correct; consumers
  fetch by path).
- Dotfiles: hidden from listings, still served on direct GET (nginx behavior).
- Trailing slash: `/debian` → 301 → `/debian/` (nginx behavior), same in html and json modes.
- Security: same `os.Root` containment — no listing outside root.

### Admin API & metrics

Separate listener (`admin.listen`, e.g. `0.0.0.0:9090`) hosting `/metrics` and `/api/*`:

| Method | Path | Purpose |
|---|---|---|
| GET | `/metrics` | VictoriaMetrics/Prometheus exposition (bounded aggregates + latency histograms, see above) |
| GET | `/healthz` | readiness (root reachable) |
| GET | `/api/stats` | counters snapshot (hit ratio, bytes served, evictions, fill-mode counts, rule-decision counts, latency summary, accounting drift, integrity failures) |
| GET | `/api/entries` | dump cached file list: key, size, hits, bytes served, segment, modtime, last access; `?sort=bytes\|hits\|size\|recent&limit=N` |
| POST | `/api/refresh?path=<rel>` | force revalidation of a cached file now; changed → evict + refill via the normal pipeline (sync ≤ `sync_fill_max`, else async), returns immediately — `status: refreshed \| refreshing \| not_cached`; **not cached → no-op** (confirmed) |
| POST | `/api/evict?path=<rel>` | force evict a single entry (useful post-sync for known-changed paths) |
| POST | `/api/flush` | drop entire cache (maintenance/testing) |
| GET | `/api/config` | dump effective runtime config (incl. compiled rules) |

JSON responses; zerolog request log on admin router. Admin ships **without auth in v1** (private-mirror-VLAN
assumption); the example keeps `0.0.0.0` as chosen, and the README warns to bind `admin.listen` to
loopback or a Unix socket on shared hosts.

### Serving path & h2c

- Transport: one main listener speaking **h2c (prior knowledge) and HTTP/1.1** using **native `net/http`**
  (Go ≥1.24: `http.Protocols` with `SetUnencryptedHTTP2(true)`) — `golang.org/x/net/http2/h2c` is
  deprecated and dropped from the dependency list.
- Cache hit: `http.ServeContent` over a `bytes.Reader` → Range / If-Modified-Since / If-None-Match / HEAD
  handled for free. Response headers: `Last-Modified`, `ETag` (`size-mtime`), `Accept-Ranges: bytes`,
  `Cached-Status`.
- Bypass/async-fill: `http.ServeContent` over the `*os.File` (Linux sendfile kicks in).
- `os.Root` for traversal-proof reads — `..` and symlink escapes impossible by construction.
- No routing; files + autoindex only. No negative caching of 404s (singleflight already prevents stat stampedes).
- Unix socket: a stale socket file is unlinked before bind (a crash leaves one behind);
  `server.unix_socket_mode` (default `0660`) is applied post-listen — nginx's user needs the socket's group.
- Graceful shutdown: stop accepting, cancel async fills, drain active downloads up to
  `http.shutdown_timeout` (default `30s`), then exit — `write_timeout: 0` would otherwise let `Shutdown`
  hang forever on one slow download.
- Config/rule changes are **restart-only in v1** (`restart: unless-stopped` is the rollout mechanism);
  `/api/config` dumps the effective compiled state.
- Cache is **memory-only, cold on restart** (confirmed; no warm-up persistence).

## Package structure (pragmatic DDD)

Dependency direction: `domain` imports nothing internal → `app` depends only on `domain` → `infra`
implements `domain` interfaces → `cmd` composes everything. (Composition root and application use case
are merged into one package: `app`.)

```
cached/
├── cmd/cached/main.go              — entrypoint: pflag, config, logging, signals, run
├── internal/
│   ├── app/                       — use cases + composition root
│   │   ├── app.go                 — wiring: domain objects + infra, lifecycle, graceful shutdown
│   │   ├── fileserver.go          — use case: rules → lookup → revalidate → fill (sync/async) or bypass
│   │   ├── index.go               — autoindex rendering (clean html / nginx-compatible json) → synthetic entries
│   │   └── coalesce.go            — per-key singleflight for miss/async fills
│   ├── domain/                    — pure types & interfaces, zero infra imports
│   │   ├── entry.go               — Entry value object (Key, Bytes, Size, ModTime, ETag, Stats)
│   │   ├── cache.go               — Cache interface + Stats (hits/misses/bytes/evictions)
│   │   ├── policy.go              — AdmissionPolicy / Evictor interfaces
│   │   ├── rules.go               — Rule (MatchSpec + cache/revalidate/fill overrides), RuleSet interface
│   │   └── source.go              — FileSource interface (Open/Stat/ReadDir) — origin files
│   └── infra/
│       ├── memorycache/
│       │   ├── cache.go           — Cache impl: shards, lookup/insert/evict orchestration + reconciliation
│       │   ├── shard.go           — per-shard mutex + window LRU + SLRU (probation/protected)
│       │   ├── sketch.go          — count–min sketch with halving decay, weighted increments
│       │   └── account.go         — atomic byte accounting + reserve/release
│       ├── fsorigin/
│   │       └── origin.go          — os.Root-backed FileSource (Open/Stat/ReadDir)
│       ├── rules/
│   │       └── rules.go           — compile config rules → ordered matcher array; linear first-match-wins
│       ├── httpapi/
│   │   ├── server.go              — main listener (native h2c), admin listener, timeouts, graceful stop
│   │   ├── handler.go             — http.Handler adapter → app.FileServer; ServeContent; Cached-Status
│   │   └── admin.go               — /api/* endpoints + /metrics (VictoriaMetrics)
│       ├── config/
│       │   └── config.go          — YAML load, size ("40GiB")/duration parsing, rule validation
│       └── logging/
│           └── logging.go         — zerolog constructor from config
├── config.example.yaml
├── deploy/
│   ├── nginx/mirror-unix.conf     — example: Unix socket upstream (h2c)
│   ├── nginx/mirror-tcp.conf      — example: TCP upstream (h2c)
│   └── docker-compose.yml         — example: memory-limit-focused deployment
└── *_test.go colocated with packages
```

## CLI flags prototype (pflag)

```
-c, --config string      path to YAML config (default "/etc/cached/config.yaml")
-l, --listen string      override: "127.0.0.1:8080" | "unix:/run/cached/cached.sock"
-r, --root string        override: repository root directory
    --cache-size size    override: cache cap, e.g. "40GiB"
    --log-level string   override: debug|info|warn|error
    --log-format string  override: console|json
    --check-config       validate config (incl. rules compilation) then exit 0
-v, --version            print version then exit
```

Flags override config; config overrides defaults. Unknown flags → error (pflag default behavior).

## YAML config prototype

```yaml
server:
  listen: unix:/run/cached/cached.sock    # or "127.0.0.1:8080"
  root: /srv/mirror
  unix_socket_mode: "0660" # unix listen only; nginx's user must share the socket's group

http:
  h2c: true
  read_timeout: 30s
  write_timeout: 0s        # large slow downloads: no hard write timeout
  idle_timeout: 120s
  max_header_bytes: 16KiB
  shutdown_timeout: 30s   # graceful drain deadline for active downloads

admin:
  listen: 0.0.0.0:9090     # hosts /api/* and /metrics; omit to disable admin+metrics

autoindex:
  mode: html               # html | json | off

cache:
  max_size: 1GiB           # HARD CAP — never overridable; testing default, prod raises (quota 32–48GiB)
  max_entry_size: 1GiB     # admission cutoff; overridable per rule via `cache: always`
  sync_fill_max: 4MiB      # ≤ → sync fill; larger → async background fill (client gets BYPASS)
  revalidate_ttl: 0s       # 0s = re-stat every hit; e.g. "5s" batches staleness; per-rule override: rules[].revalidate
  reconcile_interval: 1m   # accounting drift check (recompute vs counters)
  integrity_check: false   # opt-in: per-entry CRC32C, verified on the integrity sweep
  integrity_interval: 10m   # integrity sweep cadence (only when integrity_check is on; hashing 40GiB on
                            # the 1m reconcile sweep would burn seconds of CPU per minute)
  shards: 32
  window_ratio: 0.01       # W-TinyLFU window fraction
  protected_ratio: 0.80    # SLRU main: probation/protected split
  sketch_width_bits: 22    # 4 rows x 2^22 x 4-bit counters
  admission_weight: hybrid # requests | bytes | hybrid (confirmed default)

# Path rules: evaluated LINEARLY, first match wins; conditions within a rule AND together.
# Unset aspects inherit the global policy. `cache: always` overrides max_entry_size but NEVER max_size.
rules:
  - match: { path_exact: /repo/neverchanges.tar.gz }
    cache: always
    revalidate: never
  - match: { path_prefix: /debian/dists/ }
    cache: always
    revalidate: 5s
  - match: { path_suffix: .iso }
    cache: never
  - match: { path_regex: '^/pool/.*\.ddeb$' }
    cache: never
  - match: { path_glob: '/debian/pool/main/*' }
    fill: sync
  - match: { path_prefix: /debian/, path_type: dir }
    revalidate: never
  - match: { path_prefix: /debian/pool/, size_above: 2GiB }
    cache: never
  - match: { size_below: 64KiB }
    cache: always
    revalidate: never
    fill: sync

log:
  level: info
  format: json             # console for interactive use
```

## Deployment examples

### nginx, h2c upstream (`deploy/nginx/mirror-unix.conf`)

nginx ≥ **1.29.4** supports h2c upstreams via `proxy_http_version 2`.

```nginx
upstream cached {
    server unix:/run/cached/cached.sock fail_timeout=0;
    keepalive 32;
}

server {
    listen 80;
    server_name mirror.example.com;

    location / {
        proxy_pass http://cached;
        proxy_http_version 2;               # h2c upstream — requires nginx >= 1.29.4
        # older nginx: use proxy_http_version 1.1; proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;

        proxy_buffering off;               # backend already serves from RAM; don't spool to disk
        proxy_read_timeout 300s;           # slow clients on big packages
    }

    # optional spot-check logging of cache decisions:
    # log_format mirror '$remote_addr [$time_local] "$request" $status '
    #                   '$body_bytes_sent cache=$upstream_http_cached_status rt=$request_time';
    # access_log /var/log/nginx/mirror.log mirror;
}
```

TCP variant differs only in the upstream block: `server 127.0.0.1:8080;`. Note `cached` accepts h2c and
HTTP/1.1 on the same socket, so both nginx generations work with zero server-side change.

### Docker Compose, memory-limit focus (`deploy/docker-compose.yml`)

Three-layer memory scheme, tightest first — all three knobs visible in one file:

```yaml
services:
  cached:
    image: cached:latest                  # static binary; scratch/distroless base
    command: ["--config", "/etc/cached/config.yaml"]
    volumes:
      - /srv/mirror:/srv/mirror:ro        # repository root (read-only)
      - /run/cached:/run/cached           # unix socket reachable by host nginx
      - ./config.yaml:/etc/cached/config.yaml:ro
    environment:
      # Layer 1 (in-config): cache.max_size — hard accounting cap inside the process (never overridable)
      # Layer 2 (here): GOMEMLIMIT — Go GC soft limit (may overshoot up to 50%; keep ~2GiB above max_size)
      GOMEMLIMIT: "42GiB"                 # e.g. for max_size: 40GiB
    deploy:
      resources:
        limits:
          # Layer 3 (here): cgroup hard limit — the OOM-kill boundary; keep headroom above GOMEMLIMIT
          memory: 48g
          # older compose engines: use top-level `mem_limit: 48g` instead
    read_only: true
    restart: unless-stopped
```

Relationship to remember: `cache.max_size (40GiB) < GOMEMLIMIT (42GiB) < container memory limit (48GiB)`.

## Files to create

All new (greenfield):

- `cmd/cached/main.go`
- `internal/app/{app.go, fileserver.go, index.go, coalesce.go}`
- `internal/domain/{entry.go, cache.go, policy.go, rules.go, source.go}`
- `internal/infra/memorycache/{cache.go, shard.go, sketch.go, account.go}`
- `internal/infra/fsorigin/origin.go`
- `internal/infra/rules/rules.go`
- `internal/infra/httpapi/{server.go, handler.go, admin.go}`
- `internal/infra/config/config.go`
- `internal/infra/logging/logging.go`
- `config.example.yaml`
- `deploy/nginx/mirror-unix.conf`, `deploy/nginx/mirror-tcp.conf`
- `deploy/docker-compose.yml`
- `GLOSSARY.md`, `docs/adr/0001-wtinylfu-admission.md`, `docs/adr/0002-reserve-before-read-hard-cap.md`,
  `docs/adr/0003-linear-first-match-wins-rules.md` (decision records from the design grill)
- `README.md` (build, config incl. the three-layer memory scheme, run, nginx wiring quickstart, admin
  exposure warning: bind `admin.listen` to loopback/Unix socket on shared hosts)

## Reuse (external)

- `spf13/pflag` — CLI flags
- `rs/zerolog` — logging
- `go.yaml.in/yaml/v4` — config (successor of `gopkg.in/yaml.v3`)
- `golang.org/x/sync/singleflight` — miss/fill coalescing
- `github.com/VictoriaMetrics/metrics` — metrics exposition (lightweight, admin listener)
- Stdlib: `net/http` native h2c via `http.Protocols` + `SetUnencryptedHTTP2` (Go ≥1.24; **not** the
  deprecated `x/net/http2/h2c`), `net/http.ServeContent` (Range/conditional GETs), `os.Root`
  (traversal-proof FS + `ReadDir`), `regexp` + `path.Match` (rule compilation), `hash/crc32`
  Castagnoli (hardware-accelerated entry integrity checksums)

## Steps

- [ ] 1. `go get` dependencies; scaffold `cmd/cached` (pflag skeleton, `-v/--version`, config load, zerolog init, signal handling, graceful shutdown)
- [ ] 2. `internal/domain`: `Entry`, `Cache`+`Stats`, `AdmissionPolicy`/`Evictor`, `Rule` (MatchSpec + `cache`/`revalidate`/`fill` overrides) + `RuleSet` interface, `FileSource` (Open/Stat/ReadDir) interfaces
- [ ] 3. `internal/infra/memorycache`: `account.go` (reserve/release incl. inflight reservations, atomic counters) → `sketch.go` (count–min, halving decay, weighted increments per `admission_weight`) → `shard.go` (window LRU + SLRU, admission test, eviction order window→probation→protected) → `cache.go` + periodic reconciliation loop (drift always; CRC32C integrity verification when
  `integrity_check` enabled); unit tests: cap invariant under fuzzed insert sizes incl. concurrent fills (accounted+reserved ≤ cap always, zero drift), admission decisions per weight mode, promotion, eviction order, entry-values-stay-[]byte assertion, drift detection test, injected-corruption detection test
- [ ] 4. `internal/infra/rules`: compile config rules → ordered matcher array (linear first-match-wins, confirmed); fail-fast validation (unknown aspect value, invalid regex/glob, malformed conditions); unit tests: every matcher kind (incl. `path_type` file/dir/any), AND-composed conditions, ordering/exception precedence, override defaults inheritance
- [ ] 5. `internal/infra/fsorigin`: `os.Root`-backed `FileSource` (Open + Stat + ReadDir); traversal tests (`/../etc/passwd`, symlink escape)
- [ ] 6. `internal/app`: fileserver use case (rules evaluation → lookup → revalidate (per-rule `revalidate`) → fill per mode (`cache.max_entry_size` + `sync_fill_max`, per-rule `fill` override; `cache: always` skips admission + entry-size cutoff but never the hard cap) | `cache: never` → bypass), singleflight coalescing, autoindex rendering (clean human HTML + nginx-compatible JSON) via synthetic cache entries; tests: staleness (mtime bump → refetch), async fill completes & coalesces, listing cached & revalidated on dir mtime, override semantics
- [ ] 7. `internal/infra/httpapi`: main handler (ServeContent for hits, stream for bypass, `Cached-Status`, autoindex render on dirs per mode, 404 when off) + native-h2c server + admin listener (`/api/*`, `/healthz`, `/metrics` via VictoriaMetrics incl. `request_duration_seconds` histogram by decision) + graceful drain per `http.shutdown_timeout`
  + unix socket unlink/mode lifecycle
- [ ] 8. `internal/infra/config`: YAML (shape above) + size/duration parsers + rule validation; flag overrides (`--check-config`); `config.example.yaml`
- [ ] 9. Integration tests (`httptest`): fixture repo tree — HIT/MISS/BYPASS/STALE sequence, Range requests, If-Modified-Since (304), HEAD, autoindex html/json/off (golden test: JSON output vs committed nginx-captured fixture — no nginx needed in CI), rules end-to-end (all aspects, `path_type` file/dir/any incl. listing rules, exception-by-ordering, `cache: always` + oversized file → BYPASS + warn counter), admin endpoints (refresh/evict/flush/entries/stats), concurrent singleflight (N goroutines → 1 read observed), 404, path traversal
- [ ] 10. Deploy artifacts: both nginx configs, `docker-compose.yml`, README quickstart
- [ ] 11. Verification pass (below)

## Verification

- `go test -race ./...` — policy invariants (hard cap never exceeded incl. inflight async fills, zero accounting drift, injected-corruption detection via CRC sweep (opt-in integrity mode)), freshness revalidation, rule override semantics + linear evaluation order + `path_type`, autoindex modes + nginx-JSON compatibility golden test, admin API behaviors, singleflight coalescing, Range/conditional requests, traversal rejection
- `go vet ./...`
- `go test -bench` — hit-path target: ≤ 1 alloc/op (headers only); miss path dominated by disk read; rules matcher scan negligible
- Soak: fixture repo with total size > cap; hammer with requests incl. multi-GiB entries (async fill path, `cache: always` rules); assert RSS plateaus ≤ cap + ~2 GiB under `GOMEMLIMIT=cap+2GiB`, no OOM, no drift/integrity alarms
- E2E: run `cached --root fixtures/repo --listen 127.0.0.1:8080` → curl checks: repeat GET (second response `Cached-Status: HIT`), `Range: bytes=0-99`, `If-Modified-Since` → 304, directory GET → autoindex, rules behavior spot-checks, admin `GET /api/entries` + `GET /metrics` (latency histogram + drift + integrity metrics present), `POST /api/refresh` after touching a file (`refreshed`; not-cached path → `not_cached` no-op); then wire nginx ≥1.29.4 over the Unix socket with `proxy_http_version 2` (fall back to 1.1 config on older nginx) and smoke-test end to end; `docker compose up` with the example file and confirm the container's memory limit is applied (`docker inspect`)
- When the 24h dataset arrives: replay key statistics offline against the admission-weight modes (requests/bytes/hybrid) to confirm the default and tune `max_entry_size` / sketch width before prod sizing

The post-approval grill round additionally settled: decision/freshness terminology (→ `GLOSSARY.md`),
unix-socket lifecycle + mode, shutdown drain deadline, directory 301 + dotfile behavior, async-fill
coalescing semantics, per-shard skew bound + gauges, integrity sweep cadence (`integrity_interval`),
no-auth admin stance, refresh pipeline semantics, committed JSON golden fixture, restart-only config —
the hard-to-reverse ones are recorded in `docs/adr/`.

---

> Update: the default config path is now `./config.yaml` (relative to the process working
directory), changed from `/etc/cached/config.yaml`; the references above are preserved as
the original planning snapshot.
