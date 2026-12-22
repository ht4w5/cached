# 12: Deploy artifacts + README

**What to build:** Everything an operator needs to ship: nginx examples (Unix-socket and TCP upstreams,
h2c via `proxy_http_version 2` for nginx ≥1.29.4 with the HTTP/1.1 fallback noted), a docker compose whose
comments explain the three-layer memory scheme (cache cap < GOMEMLIMIT < container limit), a fully
commented example config covering every knob, and a README quickstart including the GOMEMLIMIT guidance
and the admin-exposure warning.

**Blocked by:** 09 (admin API — README documents its exposure), 10 (integrity knobs belong in the example
config).

**Status:** ready-for-agent

- [ ] nginx example configs: Unix-socket + TCP upstreams, keepalive, h2c upstream (`proxy_http_version 2`, nginx ≥1.29.4; older-nginx 1.1 fallback in comments), `proxy_buffering off`, generous read timeout, optional `Cached-Status` access-log snippet
- [ ] docker compose: static-binary image, read-only root mount, socket dir bind for host nginx, `GOMEMLIMIT` env, container memory limit — with comments explaining each layer and the ordering `max_size < GOMEMLIMIT < container limit`
- [ ] `config.example.yaml` covers every shipped knob with comments (server, http, admin, autoindex, cache incl. rules)
- [ ] README: build, quickstart run, nginx wiring, the three-layer memory scheme with the GOMEMLIMIT +50% softness note, and the admin exposure warning (bind loopback/Unix socket on shared hosts)
- [ ] Artifacts cross-checked against a real `cached` run (config example validates via `--check-config`)
