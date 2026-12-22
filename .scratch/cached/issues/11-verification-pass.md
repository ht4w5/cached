# 11: Verification pass

**What to build:** Prove the spec's invariants hold under load: the whole suite races clean, the hit path
is allocation-tight, and a memory soak with more data than the cap plateaus exactly where the three-layer
scheme says it should — no OOM, no drift, no integrity alarms. An operator-runnable E2E script exercises
the full decision lifecycle end to end.

**Blocked by:** 08 (autoindex), 10 (reconcile + integrity sweeps — completes the feature set).

**Status:** ready-for-agent

- [ ] `go test -race ./...` fully green; `go vet ./...` clean
- [ ] Benchmarks: hit path ≤ 1 alloc/op (headers only); miss path dominated by the origin read; rules matcher scan negligible
- [ ] Soak: fixture total > cap, hammered with requests including multi-GiB async-fill entries and `cache: always` rules; RSS plateaus ≤ cap + ~2GiB under `GOMEMLIMIT=cap+2GiB`; no OOM; no drift/integrity alarms
- [ ] E2E script (curl): HIT→MISS→HIT and STALE sequences, `Range`, 304, autoindex (html + json), rules spot-checks, admin endpoints, `/metrics` exposition (latency histogram + per-shard gauges present), refresh statuses (`refreshed` / `not_cached` no-op)
- [ ] Results documented for the operator to review
