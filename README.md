# cached

`cached` is an in-memory caching HTTP file server for package mirrors — Debian apt,
Rocky dnf, ISO images. It fronts one fixed repository directory behind nginx, listening
on a TCP port or a Unix socket and speaking h2c (prior knowledge) and HTTP/1.1 on that
one listener. Hot files are served from RAM under a hard, never-overridable memory cap;
retention is W-TinyLFU-style admission (`docs/adr/0001`) with reserve-before-read
accounting (`docs/adr/0002`); every hit is revalidated against the origin, so repo
syncs become visible immediately; per-path rules tune caching per deployment
(`docs/adr/0003`); and `cached` generates its own directory listings, so nginx no
longer reads the tree.

The decision vocabulary is fixed and used verbatim in the `Cached-Status` response
header, the Prometheus labels, and the logs:

- **HIT** — served from cache without touching the origin
- **MISS** — was uncached; this request filled it
- **BYPASS** — streamed from origin without being cached for this request
- **STALE** — was cached; revalidation found the origin changed; this request
  re-filled and served fresh bytes

Exact definitions: [GLOSSARY.md](GLOSSARY.md).

## Build

Linux with Go ≥ 1.27:

```bash
make build
```

This builds `bin/cached` with the application identity linked in via
`-ldflags`: version, commit, build date, and dirty flag (the `Makefile`
also derives Go version/platform at runtime). `bin/cached -v/--version`
prints the summary (`cached <version> <commit> <buildDate> (<goVersion>
<platform>)`); the same identity appears in the startup log, `GET /api/config`,
and `cached_build_info` on `/metrics`. Override `VERSION`, `COMMIT`, `DATE`,
or `DIRTY` on the `make` command line if needed.

A plain build still works, with `unknown` identity defaults:

```bash
go build -o cached ./cmd/cached
```

For containers, build a static binary and ship it on a scratch/distroless base:

```bash
CGO_ENABLED=0 make build   # produces bin/cached
```

## Quickstart

The repository root is the only required setting. A minimal config:

```yaml
# config.yaml (at the repository root)
server:
  root: /srv/mirror
```

Validate the configuration — including rule compilation — without serving:

```bash
cached --check-config --config ./config.yaml
```

Run:

```bash
cached --config ./config.yaml
```

`--config` defaults to `./config.yaml` (relative to the working directory) when that
file exists; without it, flags and built-in defaults apply. Precedence everywhere: **flags over config file
over defaults**. `cached --help` lists every flag: `-c/--config`, `-l/--listen`,
`-r/--root`, `--cache-size`, `--log-level`, `--log-format`, `--check-config`,
`-v/--version`.

Flags-only smoke test against a local directory:

```bash
cached --root /srv/mirror --cache-size 2GiB --log-format console
curl -sD - -o /dev/null http://127.0.0.1:8080/debian/dists/stable/Release
```

Responses carry `Last-Modified`, `ETag` (size-mtime), `Accept-Ranges`, and
`Cached-Status`, so package managers' conditional requests (`If-Modified-Since` →
`304`) and resumed downloads (`Range`) work unmodified.

## Local manual instance

For manual testing and debugging, run:

```bash
scripts/dev.sh
```

The script builds `bin/cached`, regenerates a deterministic fixture tree under
`.dev/root/`, writes `.dev/config.yaml`, validates it with `--check-config`, and
prints a cheat sheet of `curl` commands before running `cached` in the foreground
with console debug logs (Ctrl-C to stop). The generated config enables the admin
API and metrics on loopback, h2c, html autoindex, rules across all matcher/aspect
families, integrity sweeps, and an origin large enough to exercise eviction.

Every run regenerates the fixture and config and starts with an empty cache.
Optional environment overrides: `DEV_SERVER_ADDR` (default `127.0.0.1:8080`),
`DEV_ADMIN_ADDR` (default `127.0.0.1:9090`), and `DEV_AUTOINDEX`
(`html|json|off`). Both addresses must stay on loopback; the admin listener has
no authentication.

## Configuration

Every shipped knob is documented with its default in
[config.example.yaml](config.example.yaml) — server (TCP or `unix:` listen), http
(timeouts, h2c), admin, autoindex mode, the cache (hard cap, admission cutoffs,
W-TinyLFU ratios, freshness window, the reconcile and integrity sweeps, the
optional entry-list prefill, and the disk read rate limit), the ordered `rules[]`
list, and logging.
Start a deployment file from it. Values parse the human forms: sizes `40GiB`,
durations `30s`, socket modes `0660`. Invalid values and invalid rules abort
startup naming the offending key — `--check-config` exercises that whole path
without serving.

Symlinks are followed, including absolute ones, while their resolved target stays
under `server.root` or one of `server.allowed_prefixes` (a list of absolute
filesystem path prefixes, e.g. `/spool0`). Allowed prefixes are only reachable
through symlinks inside the repository — URL paths always start in `server.root` —
and a symlink resolving anywhere else still answers 404.

Rules are evaluated linearly, first match wins; conditions within one rule AND
together; unset aspects inherit the global policy; `cache: always` overrides the
entry-size cutoff and the `cache.min_accesses` admission gate but never the hard
cap — a file that cannot fit under the cap streams (`BYPASS`) instead. The
commented example set in `config.example.yaml` shows each matcher and aspect; the
semantics live in `docs/adr/0003`.

Config and rule changes are restart-only in v1 — restart the process (or
`docker compose restart cached`) to pick them up. The cache is memory-only by
default: every restart starts cold and re-fills from origin. An operator can opt
into restart prefill with `cache.entry_list_path`: the service persists only the
ordered list of cached **origin-file keys** (no bytes or entry stats), atomically
on graceful shutdown (plus optional periodic snapshots via
`cache.entry_list_interval`, default `0s`), and on startup prefills those paths
from the origin in the background without blocking listening or readiness. Prefill
obeys the global disk read rate limit below, respects current rules and the hard
cap / reservation budget, skips missing or disallowed paths, and never counts as
user traffic.
Listings are not persisted and regenerate lazily. If a restart interrupts prefill,
the old list is left intact instead of being overwritten with a partial subset;
prefill progress and outcomes are visible in logs, `/api/stats` (`prefill`) and
`/metrics` (`cached_prefill_*`). See [ADR-0007](docs/adr/0007-entry-list-prefill.md).

### Disk read rate limit

`cache.max_disk_read_bytes_per_sec` (size form, e.g. `64MiB`; default `0` =
unlimited) caps the process-wide aggregate rate of origin-file byte reads across
**all four read paths**: sync fills, async loaders, BYPASS streams, and restart
prefill. One shared limiter governs them, so concurrent readers share the budget
rather than each getting their own. Metadata calls (`Stat` / `ReadDir`) and
non-origin disk I/O (config and entry-list files) are not limited.

The limit is backpressure, not rejection: a read waits for its byte budget in
64KiB quanta before issuing the disk read and is canceled by request/loader/
shutdown contexts. Nothing fails or bypasses because of the limit. A fresh limiter
admits the first read immediately, then keeps aggregate throughput at the
configured rate. Setting it to `0` disables the limiter entirely (no wrapper, no
overhead, preserving current behavior).

Operational consequences: rate-limited sync fills make MISS/STALE requests wait
longer, BYPASS downloads stream slower in aggregate, and long fills hold cache
reservations longer (relevant when `cache.max_reserved_ratio` is enabled). HIT
responses served from RAM are unaffected; MISS and STALE bodies that come from a
synchronous fill wait for the paced read. The retired
`cache.prefill_bytes_per_sec` key is rejected at startup with a migration message
naming `cache.max_disk_read_bytes_per_sec`.

Observation is exposed on both admin surfaces: `/api/stats` has a `disk_read`
object (`limit_bytes_per_sec`, `bytes_total`, `throttled_reads`,
`wait_seconds_total`, `waiting`), and `/metrics` exports
`cached_disk_read_limit_bytes_per_sec` (gauge),
`cached_disk_read_bytes_total`, `cached_disk_read_throttled_reads_total`,
`cached_disk_read_wait_seconds_total` (counters), and `cached_disk_read_waiting`
(gauge). The bundled Grafana dashboard includes panels for limit/throughput and
pacing pressure. See [ADR-0008](docs/adr/0008-disk-read-rate-limit.md).

## Putting nginx in front

Two reference configs ship in [deploy/nginx/](deploy/nginx/):
[mirror-unix.conf](deploy/nginx/mirror-unix.conf) and
[mirror-tcp.conf](deploy/nginx/mirror-tcp.conf) — identical except the upstream block.

Unix socket (recommended on-host):

```yaml
server:
  listen: unix:/run/cached/cached.sock
  unix_socket_mode: "0660"     # nginx's user must share the socket's group
```

TCP (keep it loopback and let nginx be the only exposure):

```yaml
server:
  listen: 127.0.0.1:8080
```

Notes that matter:

- **h2c upstreams need nginx ≥ 1.29.4** (`proxy_http_version 2`). On older nginx use
  the HTTP/1.1 keepalive fallback shown in the configs:
  `proxy_http_version 1.1; proxy_set_header Connection "";`. `cached` answers h2c and
  HTTP/1.1 on the same socket, so both nginx generations work with zero server-side
  change.
- `proxy_buffering off` — the backend already serves from RAM; buffering would spill
  multi-GiB ISO responses to nginx temp files on disk for no benefit.
- `proxy_connect_timeout 2s` — a refused connection (cached stopped, nothing
  listening) fails immediately; this caps the other case, a blackholed peer
  address (dropped SYNs from a dead host or container IP) that would otherwise
  hold requests for nginx's 60s default before `error_page` hands them to
  `@fallback`. Loopback and Unix-socket connects complete in microseconds.
- A generous `proxy_read_timeout` (300s in the configs) — it fires only between two
  successive reads, but slow multi-GiB downloads still need room.
- The configs carry an optional commented access-log snippet recording each
  request's `Cached-Status` as `$upstream_http_cached_status`.

## Memory: three layers, tightest first

1. **`cache.max_size`** — the in-process hard accounting cap. Reserve-before-read
   accounting means no rule, file size, or concurrency can push
   accounted+reserved bytes past it. Never overridable by anything.
2. **`GOMEMLIMIT`** — the Go GC's soft limit, kept ~2GiB above the cap.
3. **Container memory limit** — the cgroup hard limit: the OOM-kill boundary.

Example for a 64GiB quota:

```
cache.max_size: 64GiB   <   GOMEMLIMIT=66GiB   <   container limit=72g
```

GOMEMLIMIT is soft: the GC treats it as a target and may overshoot by up to ~50%
under bursty allocation — the container limit (layer 3) exists precisely because of
that. [deploy/docker-compose.yml](deploy/docker-compose.yml) shows all three layers
in one file, commented.

### Per-shard object limit, skew, and sketch sizing

Several cache knobs interact and should be tuned together:

- **Effective max object size.** Each shard owns a `cache.max_size / cache.shards`
  byte quota, and an entry is charged its key bytes + origin value bytes + 256
  bytes fixed entry overhead (`domain.EntryOverhead`). The largest object any shard
  can hold is therefore
  `min(cache.max_entry_size, cache.max_size / cache.shards - key bytes - 256)`.
  A file above the effective limit streams (`BYPASS`) even when `max_entry_size`
  allows it; `cache: always` likewise never bypasses the per-shard quota or the
  hard cap. Startup logs a warning at `warn` level and `--check-config` prints the
  same warning when `max_entry_size` exceeds the per-shard budget (the warning
  ignores key bytes, so real keys reduce the budget slightly further).
- **Shard skew trade-off.** Path-hash skew can strand at most one shard's quota
  (`cache.max_size / cache.shards`; e.g. 1.25GiB at 40GiB/32 and 5GiB at 40GiB/8).
  Fewer shards raise the largest cacheable object and that worst-case strand; more
  shards lower the skew bound but also lower the per-shard object limit. The
  per-shard accounted/reserved gauges in `/metrics` expose skew.
- **Sketch width, aging, and greedy admission.** `cache.sketch_width_bits` sizes
  the cache-wide 4-bit frequency sketch (4 rows × `2^bits` counters, packed two
  per byte → `~2^(bits+1)` bytes total: ~16MiB at the default 23). Each shard
  gets `sketch_width_bits - ceil(log2(shards))` bits, minimum 4; width is the
  collision-accuracy knob. `cache.sketch_aging_adds` (default 1048576) is the
  per-shard weighted-addition threshold between halvings, decoupling aging from
  width. Admission is greedy byte-density across the full eviction set a fill
  would displace (estimated bytes = sketch estimate × origin size), with
  `admission_weight: bytes` as the default and `requests`/`hybrid` as fallbacks.
  These defaults come from the two-window 64 GiB replay sweeps; 0 for
  `sketch_aging_adds` preserves the legacy width-derived `cells/2` pace. Tune with
  a replay, not memory footprint alone.

### Minimum-access admission gate

`cache.min_accesses` (default `0`, disabled) and `cache.access_window` (default
`5m`) add a fixed-window gate before cold misses may fill. Values `0` or `1`
disable it; `2..15` require that many requests for a path in the current tumbling
window, aligned to multiples of `access_window` since the Unix epoch. Every request
entering the cache lookup/fill path counts once per window (hits and misses);
requests `1..N-1` stream from the origin as normal `BYPASS` without entering the
fill singleflight, reserving bytes, or spawning an async loader, and request `N`
proceeds through the normal fill pipeline. Hits keep normal `HIT` behavior.
`cache: never` and oversized files keep their existing bypass paths;
`cache: always` rules and admin `/api/refresh` are explicit operator overrides
that bypass the gate (still subject to the hard cap). Directory-listing fills
follow the same gate, while stale refills of an already-admitted entry bypass it.
The gate is outside the W-TinyLFU policy ([ADR-0005](docs/adr/0005-fixed-window-min-access-gate.md)); below-threshold
rejections are counted in `cached_admission_gated_total` and `/api/stats`
`admission_gated`.

### Reservation-budget safety net

Even with the hard cap enforced, reserve-before-read fills can let in-flight
reservations consume nearly the whole quota (observed 68.3 GB reserved vs
0.36 GB accounted on a 64 GiB cache), forcing committed entries to be evicted
to satisfy them and collapsing hit rate. `cache.max_reserved_ratio` (default
`0`, disabled) caps each shard's in-flight reservations at
`floor(shard quota * max_reserved_ratio)`, where `shard quota =
cache.max_size / cache.shards`. On 64 GiB / 8 shards the quota is 8 GiB/shard,
so ratio `0.25` allows 2 GiB/shard (16 GiB cache-wide); `0.25` is the suggested
production value. Pick a ratio whose per-shard budget covers
`max_entry_size + 256B entry overhead + key bytes`; startup and
`--check-config` warn when the budget is below `max_entry_size + entry
overhead`.

When a new fill's reservation would make `reserved + need` exceed the shard
budget, the reservation is refused before any eviction loop runs: committed
entries remain stored and keep serving `HIT`s, the request streams from origin
as normal `BYPASS` (no HTTP error), and accounting and pressure-eviction
counters are unchanged. A single fill whose need exceeds the budget is refused
the same way. The hard cap (`accounted + reserved <= max_size`) remains
absolute and unchanged. `cache: always` and admin `/api/refresh` still obey the
reservation budget, falling back to streaming; stale refills, sync fills, async
loaders, and directory-listing fills all pass through the same pipeline.
Refusals are counted in `cached_reservation_refused_total` and `/api/stats`
`reservation_refused`. Valid values are `0` or strictly `0 < ratio < 1`
(negative, `>= 1`, NaN/Inf, and non-numeric values are rejected). This is an
availability guard outside the W-TinyLFU policy
([ADR-0006](docs/adr/0006-reservation-budget-safety-net.md)); at ratio `0`
behavior and replay/retention parity are unchanged. Bounding async-loader
concurrency separately remains a possible follow-up.

## Admin API

A second listener (`admin.listen`, TCP or `unix:` — omit the key to disable it, and
`/metrics`, entirely):

```
GET  /healthz                  readiness: the origin root answers a stat
GET  /metrics                  Prometheus text exposition
GET  /api/stats                decision counters, hit ratio, byte accounting, fills, disk read rate limit, prefill observation, latency summary
GET  /api/config               every effective runtime value, compiled rules, identity included
GET  /api/entries              retention dump: ?sort=bytes|hits|size|recent, ?limit=N (default 100)
POST /api/refresh?path=<rel>   force revalidation — returns refreshed | refreshing | not_cached
POST /api/evict?path=<rel>     drop one entry — {"evicted": true|false}
POST /api/flush                drop every entry
```

Metrics are bounded-cardinality aggregates only (no per-file series):
`cached_responses_total{decision=...}` and the per-decision
`cached_request_duration_seconds` histograms, `cached_bytes_served_total{source=...}`,
`cached_entries`, `cached_accounted_bytes` / `cached_reserved_bytes` (total and per
shard), `cached_evictions_total`, `cached_fills_total{mode=...}`, rule-decision
counters, `cached_build_info{version=...,commit=...,build_date=...,dirty=...,go_version=...,platform=...}`
(one series), `cached_admission_gated_total`, `cached_reservation_refused_total`,
the disk-read-rate-limit series `cached_disk_read_limit_bytes_per_sec`,
`cached_disk_read_bytes_total`, `cached_disk_read_throttled_reads_total`,
`cached_disk_read_wait_seconds_total`, `cached_disk_read_waiting`,
the restart-prefill series `cached_prefill_active`, `cached_prefill_keys`,
`cached_prefill_remaining`, `cached_prefill_loaded_total`,
`cached_prefill_bytes_total`, `cached_prefill_skipped_total`,
`cached_prefill_failed_total`, `cached_entry_list_save_errors_total`, and the
sweep findings `cached_reconcile_drift_total` /
`cached_integrity_failures_total`.

> **Exposure warning:** there is no authentication in v1. The design stance is a
> private mirror VLAN. On shared hosts, bind the admin listener to loopback
> (`127.0.0.1:9090`) or a Unix socket (`unix:/run/cached/admin.sock`) reachable only
> by your monitor — anyone who can reach `/api/flush` can zero the cache under live
> traffic.

## Spot-checking decisions

```bash
$ curl -sD - -o /dev/null http://mirror.example.com/debian/dists/stable/Release
HTTP/1.1 200 OK
...
Cached-Status: MISS

$ curl -sD - -o /dev/null http://mirror.example.com/debian/dists/stable/Release
HTTP/1.1 200 OK
...
Cached-Status: HIT
```

`HIT` / `MISS` / `BYPASS` / `STALE` mean exactly what [GLOSSARY.md](GLOSSARY.md) says
they mean — a `STALE` response never serves old content. The same header is on the
backend's own responses, so the same `curl` works against the listen address directly.

## Artifacts and further reading

- [config.example.yaml](config.example.yaml) — every shipped knob, commented, with
  its default.
- [deploy/nginx/](deploy/nginx/) — Unix-socket and TCP frontend configs.
- [deploy/docker-compose.yml](deploy/docker-compose.yml) — reference deployment
  built around the three-layer memory scheme.
- [deploy/grafana/](deploy/grafana/) — Grafana dashboard for the `/metrics` endpoint
  (importable JSON + provisioning example).
- [GLOSSARY.md](GLOSSARY.md) — serving decisions, freshness actions, cache
  structure, filling.
- [docs/adr/](docs/adr/) — `0001` W-TinyLFU admission, `0002` reserve-before-read
  hard cap, `0003` linear first-match-wins rules, `0005` fixed-window
  minimum-access admission gate, `0006` reservation-budget safety net, `0007`
  entry-list persistence and restart prefill, `0008` global disk read rate limit.
