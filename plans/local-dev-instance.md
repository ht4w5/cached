# Plan: local `cached` instance for manual testing and debugging

## Context

`cached` has automated verification (`scripts/e2e.sh`, `scripts/soak`) that builds and runs the
server in disposable workspaces, but no operator-facing way to launch one long-lived instance with
a rich origin tree and a configuration that exercises most of the service at once. The goal is a
script that builds, seeds, validates, and starts a foreground instance on loopback, printing a
cheat sheet for manual exploration.

## Decisions (confirmed)

- **Foreground**: stream console logs, stop on Ctrl-C, no pidfile/start-stop management.
- **Auto-generated origin**: the script controls the fixture contents; no user-supplied root.
- **TCP only**: serving and admin listeners on loopback TCP; no Unix-socket instance.
- **Build every start**: run `make build` unconditionally before launching.

## Constraints found in the code

- One serving listener and one admin listener per process; `autoindex.mode` is global. This
  instance uses TCP for both and one listing mode.
- Config/rules are restart-only; cache is memory-only and empty after restart.
- Admin has no authentication; both listeners stay on `127.0.0.1`.
- Hard cap accounting is per-shard (`max_size / shards`); entries must fit a shard to cache.
- `cache: always` overrides `max_entry_size` but never `max_size` or the per-shard quota.
- Config validation is available without serving via `cached --check-config --config FILE`.

## Approach

Add `scripts/dev.sh`, a bash launcher that:

1. Resolves the repo root and runs `make build` (always).
2. Recreates `.dev/root/` from a deterministic fixture recipe and writes `.dev/config.yaml`.
   Existing `.dev/root` is refreshed each run; `.dev/` is added to `.gitignore`. Print the root,
   config, and log/console locations at startup.
3. Validates the generated config with `bin/cached --check-config --config .dev/config.yaml`.
4. Prints a compact cheat sheet (URLs + copy-paste `curl` commands + mutation commands).
5. `exec`s `bin/cached --config .dev/config.yaml` so logs stream to the terminal and Ctrl-C
   reaches the server directly. Re-running regenerates fixture/config.

Optional environment overrides for collisions/variation: `DEV_SERVER_ADDR` (default
`127.0.0.1:8080`), `DEV_ADMIN_ADDR` (default `127.0.0.1:9090`), `DEV_AUTOINDEX` (default `html`;
`json|off` supported). They are written into the generated config.

### Generated config (initial values to tune while implementing)

- `server.listen` = 127.0.0.1:8080, `root` = `.dev/root`, h2c on, unlimited write timeout.
- `admin.listen` = 127.0.0.1:9090; all admin routes and `/metrics` enabled.
- `log.level: debug`, `log.format: console`.
- `autoindex.mode: html` (override via `DEV_AUTOINDEX`).
- `cache`: `max_size: 32MiB`, `shards: 8` (4MiB/shard), `max_entry_size: 2MiB`,
  `sync_fill_max: 512KiB`, `revalidate_ttl: 0s`, `reconcile_interval: 5s`,
  `integrity_check: true`, `integrity_interval: 10s`; default W-TinyLFU ratios/weight.
- Ordered rules exercising every matcher family and all three aspects, with dedicated prefixes so
  behavior is predictable and first-match ordering is visible (see fixture below).

### Generated origin + rule matrix

Base tree under `.dev/root`:

| Path | Contents / purpose | Rule / expected behavior |
|---|---|---|
| `/repo/dists/stable/...` | Tiny `Release`, `InRelease`, `Packages.xz` | Default: MISS → HIT, sync fill |
| `/repo/.hidden`, `/empty/`, nested dirs | Dotfile, empty dir, traversal | Hidden in listings, served directly; 301 on slashless dir; 404 missing |
| `/mutable/data.txt` | Small mutable file | Default revalidate: edit → STALE fresh bytes → HIT |
| `/packages/*.deb` | Several 256KiB files | MISS → HIT; used for Range 206 and If-Modified-Since 304 |
| `/large/archive.bin` | 1MiB (> sync cutoff, fits shard) | Rule `fill: async`; first BYPASS while loader fills, later HIT |
| `/sync/cached.bin` | 1MiB | Rule `cache: always` + `fill: sync`; first request waits and answers MISS |
| `/pinned/disk.bin` | 3MiB (> max entry, fits 4MiB shard) | Rule `cache: always`; async BYPASS then HIT |
| `/oversized/huge.iso` | 40MiB (> hard cap) | Rule `cache: always`; always BYPASS, refusal counter rises |
| `/stream/payload.bin` | 256KiB | Prefix rule `cache: never`; BYPASS twice, never in entries |
| `/stream/keep/keep.txt` | Tiny file under `/stream/` | Earlier `path_exact` rule `cache: always`, `revalidate: never`, `fill: sync`; demonstrates first-match-wins |
| `/immutable/fixed.bin` | 256KiB | Rule `revalidate: never`; edit origin → still HIT old bytes |
| `/window/watched.txt` | 256KiB | Rule `revalidate: 5s`; edit within window → HIT old, after window → STALE fresh |
| `/suffix/demo.never` | File for suffix matcher | Rule `path_suffix: .never` → cache never / BYPASS |
| `/regex/item.never` | File for regex matcher | Rule anchored `path_regex: '^/regex/.*\.never$'` → cache never / BYPASS |
| `/glob/skip.never`, `/glob/nested/keep.never` | Glob vs nested path | Rule `path_glob: '/glob/*.never'` only matches top level; nested file caches normally |
| `/sizes/big.bin` (1.5MiB), `/sizes/small.txt` (32KiB) | Size matchers | Rules with `path_prefix: /sizes/` plus `size_above: 1MiB` (cache never) and `size_below: 64KiB` (revalidate never) |
| `/frozen/` listing | Directory with files | Rule `path_prefix: /frozen/`, `path_type: dir`, `revalidate: never`; adding a file leaves cached listing stale while direct file GET works |
| `/tail/000..139.deb` | 140 × 256KiB one-hit tail (~35MiB) | Default admission rejects most as BYPASS; repeated sweep can trigger evictions and expose W-TinyLFU behavior |

Generation uses `truncate`/`dd` for byte sizes and fixed mtimes so stat/revalidation checks are
deterministic; oversized/tail files need not hold meaningful content. Cheat sheet will list exact
paths and the commands for each row.

### Cheat sheet content

Printed before launch, grouped by feature:

- Serving basics: `curl -i` for root listing, slashless-dir 301, dotfile, 404; repeated GET to show
  `Cached-Status: MISS` then `HIT`; `--http2-prior-knowledge` h2c check.
- Freshness/debug: edit+`touch` commands for `/mutable` (STALE), `/immutable` (stale-by-design),
  `/window` (sleep past 5s); `Range` and `If-Modified-Since` commands.
- Fill/rules: async `/large`, pinned `/pinned`, oversized `/oversized`, stream `/stream`,
  exact exception `/stream/keep`, matcher demos, listing freeze `/frozen`.
- Admin: `/healthz`, `/api/config`, `/api/stats`, `/api/entries?sort=bytes|hits|size|recent`,
  `POST /api/refresh`, `/api/evict`, `/api/flush`, plus `curl` + `jq`-free readable output note.
- Metrics: `curl /metrics` and `grep cached_` examples, including rule-decision, drift, integrity,
  eviction, per-shard gauges.
- Workload loop: shell loop to fetch `/tail/` twice and watch evictions/entries.
- Note: config changes are restart-only; rerunning the script rebuilds, regenerates, and empties cache.

## Files to modify/create

- `scripts/dev.sh` — executable launcher (build, fixture/config generation, validation, cheat
  sheet, `exec` server).
- `.gitignore` — add `/.dev/`.
- `README.md` — short "Local manual instance" section pointing to `scripts/dev.sh`.
- Use `config.example.yaml` as the schema reference; do not modify product code.

## Reuse

- `Makefile` `build` target for the identity-stamped binary.
- `bin/cached --check-config` for early config/rule validation.
- Fixture/curl recipes from `scripts/e2e.sh` and sizing patterns from `scripts/soak/main.go`.
- Config/default vocabulary from `config.example.yaml` and `internal/infra/config/config.go`.

## Verification

- `bash -n scripts/dev.sh` (and `shellcheck` if available).
- Run `scripts/dev.sh`; confirm build succeeds, config reports `config OK`, server logs on stderr,
  and Ctrl-C exits cleanly.
- Manual smoke with curl: each matrix row's header sequence, async BYPASS→HIT, Range 206,
  If-Modified-Since 304, html listing/dotfile/301/404, admin endpoint responses, `/metrics`
  counters, h2c if local curl supports it.
- Rerun to confirm fixture/config regenerate and cache starts empty; confirm `.dev/` is ignored and
  `git status` stays clean apart from intended files.
