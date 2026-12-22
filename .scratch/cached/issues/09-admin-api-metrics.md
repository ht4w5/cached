# 09: Admin API + metrics

**What to build:** A separate admin listener gives operators a control plane and monitoring a Prometheus
endpoint: force-refresh/evict/flush individual or all entries, dump what the cache is keeping (and why),
read a stats snapshot, dump the effective config including compiled rules — and scrape bounded-cardinality
metrics including request latency split by serving decision. No authentication in v1 (private-mirror-VLAN
stance; README warning arrives with deploy artifacts).

**Blocked by:** 05 (refresh semantics), 06 (fill counters), 07 (config dump incl. compiled rules).

**Status:** ready-for-agent

- [ ] `admin.listen` hosts `/healthz`, `/metrics`, and `/api/*`; JSON responses; zerolog request log on the admin router
- [ ] `POST /api/refresh?path=<rel>`: cached+changed → evict + refill via the normal pipeline, returns immediately — `status: refreshed | refreshing | not_cached`; not cached → `not_cached` no-op
- [ ] `POST /api/evict?path=<rel>` evicts one entry; `POST /api/flush` drops everything
- [ ] `GET /api/entries` dumps cached entries (key, size, hits, bytes served, segment, modtime, last access) with `sort=bytes|hits|size|recent` and `limit=N`
- [ ] `GET /api/stats` snapshots counters (hit ratio, bytes served, evictions, fill-mode counts, rule-decision counts, latency summary)
- [ ] `GET /api/config` dumps the effective runtime config including compiled rules
- [ ] `/metrics` (VictoriaMetrics exposition): decision counters (hit/miss/bypass/stale), bytes served cache vs disk, accounted+reserved bytes, entry count, evictions, fills by mode, rule-decision counters, per-shard accounted+reserved gauges, and a request-latency histogram labeled by decision
- [ ] Cardinality is bounded: no per-file series exist
- [ ] Config key: `admin.listen` (omit → admin+metrics disabled)
