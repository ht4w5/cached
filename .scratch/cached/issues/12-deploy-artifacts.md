# 12: Deploy artifacts + README

**What to build:** Everything an operator needs to ship: nginx examples (Unix-socket and TCP upstreams,
h2c via `proxy_http_version 2` for nginx ≥1.29.4 with the HTTP/1.1 fallback noted), a docker compose whose
comments explain the three-layer memory scheme (cache cap < GOMEMLIMIT < container limit), a fully
commented example config covering every knob, and a README quickstart including the GOMEMLIMIT guidance
and the admin-exposure warning.

**Blocked by:** 09 (admin API — README documents its exposure), 10 (integrity knobs belong in the example
config).

**Status:** resolved

- [x] nginx example configs: Unix-socket + TCP upstreams, keepalive, h2c upstream (`proxy_http_version 2`, nginx ≥1.29.4; older-nginx 1.1 fallback in comments), `proxy_buffering off`, generous read timeout, optional `Cached-Status` access-log snippet
- [x] docker compose: static-binary image, read-only root mount, socket dir bind for host nginx, `GOMEMLIMIT` env, container memory limit — with comments explaining each layer and the ordering `max_size < GOMEMLIMIT < container limit`
- [x] `config.example.yaml` covers every shipped knob with comments (server, http, admin, autoindex, cache incl. rules)
- [x] README: build, quickstart run, nginx wiring, the three-layer memory scheme with the GOMEMLIMIT +50% softness note, and the admin exposure warning (bind loopback/Unix socket on shared hosts)
- [x] Artifacts cross-checked against a real `cached` run (config example validates via `--check-config`)

## Comments

- 2026-12-23 (implementation): all artifacts verified against the real system, not just PLAN prose.
  Defaults in `config.example.yaml` were checked key-by-key against `internal/infra/config` constants
  (and `memorycache.Default*`) — every value in the file is the code default. No code changes were
  needed; `gofmt`/`go vet`/`go test ./...` all green.

- **Cross-check transcript gist** (real run of the built binary against a temp repo, flags overriding
  root/listen as the precedence rules document):
  - `cached --check-config --config config.example.yaml -r <tmprepo>` → `config OK`, exit 0.
  - Serve with the example config: log shows `reconcile sweep started interval=60000` (the new
    `reconcile_interval: 1m` key live) and **no** integrity sweep (mode off, per the file).
  - Small file: 1st GET `Cached-Status: MISS`, 2nd `HIT`; `If-None-Match` → `304` + `HIT`;
    `Last-Modified`/`ETag`/`Accept-Ranges` all present.
  - 8MiB file (> `sync_fill_max`): 1st GET `BYPASS` (streamed while the background loader filled),
    2nd GET `HIT`.
  - `touch` on the origin file → next GET `STALE`, then `HIT` — the four GLOSSARY decisions all
    observed live.
  - Admin (the file's `127.0.0.1:9090`): `/healthz` `{"status":"ok"}`; `/api/stats` (decision counters,
    bytes cache/disk, fills sync/async, rule_decisions, per-decision latency);
    `/api/entries?sort=size&limit=2` (sort/limit/total/returned envelope); POST `/api/refresh?path=big.iso`
    → `{"status":"refreshed"}`; POST `/api/evict?path=big.iso` → `{"evicted":true}`; `/metrics` exposes
    every README-named series: `cached_responses_total{decision=...}`,
    `cached_request_duration_seconds_*{decision=...}`, `cached_bytes_served_total{source=...}`,
    `cached_entries`, `cached_accounted_bytes`/`cached_reserved_bytes`, `cached_evictions_total`,
    `cached_fills_total{mode=...}`, `cached_reconcile_drift_total`, `cached_integrity_failures_total`.
  - Unix-socket listen: `-l unix:/tmp/.../cached.sock` → socket file lands `srw-rw----` (0660, the
    example's `unix_socket_mode`), `curl --unix-socket` serves (MISS — cold after restart, by design).
  - `/api/config` on the unix-socket main listener 404s ("not found") — correct: the admin surface is
    the second listener; on 9090 the dump shows every effective value equal to the example file,
    including `reconcile_interval: "1m0s"`, `integrity_check: false`, `integrity_interval: "10m0s"`.
  - SIGTERM → `shutdown signal received` → `stopped` (graceful drain); `cached --help` and `-v` match
    the README's flag list and version note.

- **A test-parameter gotcha, not a bug:** with `--cache-size 256MiB` an 8MiB file can *never* be
  admitted — per-shard quota = 256MiB/32 = 8MiB and accounted bytes (value + key + overhead) exceed it,
  so `shard.reserve` correctly refuses (the cap invariant doing its job). Re-ran with the example's own
  `max_size: 1GiB` (32MiB/shard) and the async-fill BYPASS→HIT sequence worked. Worth remembering when
  sizing small caches: a shard's quota bounds any single entry.

- **Doc/PLAN divergences found (all resolved in the shipped artifacts):**
  - PLAN's nginx draft places the commented `log_format` inside the `server` block — invalid nginx
    context (`log_format` is http-only). Relocated to the top of each conf (http context, where
    `conf.d/*.conf` includes land), `access_log` stays commented inside the server block; the format
    string and `$upstream_http_cached_status` variable are verbatim from PLAN.
  - PLAN's YAML prototype shows `admin.listen: 0.0.0.0:9090`; the shipped example (unchanged from
    earlier tickets) uses `127.0.0.1:9090` — kept, since it matches the exposure warning. Code has no
    default for `admin.listen` (omitted = disabled), so neither value is "the default".
  - Ticket 10's follow-up honored: `reconcile_interval: 1m`, `integrity_check: false`,
    `integrity_interval: 10m` added (all at their code defaults, so the file's "every value here is the
    default" header stays true); the stale "keys accepted but inactive until their slices ship"
    comments and the two `(ticket NN)` references were removed — the file is operator-facing and every
    planned key is now typed and active.
  - The two nginx confs differ only in the title line and the upstream block (verified with `diff`);
    both upstreams carry `fail_timeout=0` so a cached restart costs at most one failed request instead
    of a parked peer.

## Answer

Deploy artifacts + README complete on branch `ticket/12-deploy-artifacts` (merge with `spec/cached` is a
no-op). Shipped: `deploy/nginx/mirror-unix.conf` + `mirror-tcp.conf` (h2c upstream via
`proxy_http_version 2` for nginx ≥1.29.4 with the commented HTTP/1.1 + empty-Connection fallback,
keepalive, `proxy_buffering off` with the why, 300s read timeout, the commented `Cached-Status`
access-log snippet at its correct http context), `deploy/docker-compose.yml` (static-binary image note,
ro rootfs, repo/socket/config binds, `GOMEMLIMIT` env, cgroup limit, `mem_limit` alternative, with each
layer commented and the ordering `max_size < GOMEMLIMIT < container limit` plus the +~50% GC-overshoot
rationale, `restart: unless-stopped` as the restart-only rollout mechanism), `config.example.yaml` gained
the three ticket-10 sweep keys and lost its stale forward-compat comments, and a README covering build,
quickstart, nginx wiring for both listen modes, the three-layer memory scheme, the admin surface with the
no-auth/exposure warning, and the `Cached-Status` spot-check. Every artifact was cross-checked against a
real run of the built binary (transcript gist above) including `--check-config` exit 0 on the example.
No Go code touched; gates green.

## Answer

Deploy artifacts + README merged to `spec/cached` in merge commit `e6ef181` ("merge: ticket 12 — deploy artifacts + README"); all artifacts cross-checked against a live run of the merged binary (`--check-config` exit 0, all four GLOSSARY decisions observed live, admin shapes match, Unix socket mode 0660 confirmed). Divergences from PLAN prose recorded and justified in `## Comments` (nginx `log_format` moved to http context — PLAN's server-block placement is invalid; example admin.listen kept loopback consistent with the exposure warning). Ticket 10's follow-up landed: the three sweep keys are in `config.example.yaml` at code defaults.
