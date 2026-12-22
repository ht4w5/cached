# 10: Reconcile + opt-in integrity sweeps

**What to build:** The cache audits itself. A periodic sweep recomputes actual per-shard bytes against
the accounting counters and screams (error log + metric) on drift. Optionally, an operator can turn on
per-entry CRC32C checksums at admission, verified on a slower separate cadence — a corrupted entry gets
warned, counted, and auto-evicted. Both sweeps stay cheap: brief per-shard lock holds so serving never
stalls.

**Blocked by:** 09 (admin API + metrics — drift/integrity metrics surface there).

**Status:** ready-for-agent

- [ ] Reconcile sweep (`cache.reconcile_interval`, default 1m): walks shards, recomputes actual accounted bytes, compares to atomic counters; drift → zerolog error + `cached_accounting_drift` metric
- [ ] Opt-in integrity mode (`cache.integrity_check`, default false): CRC32C computed at admission, verified on its own cadence (`cache.integrity_interval`, default 10m — deliberately slower than reconcile; hashing the whole cache every minute would burn CPU)
- [ ] Mismatch → warn log + `cached_integrity_failures` metric + auto-evict of the corrupted entry
- [ ] Injected-corruption test: an entry mutated after admission is detected and evicted by the sweep
- [ ] Drift-detection test: an artificially desynced counter surfaces via the sweep
- [ ] Sweeps hold shard locks briefly — a hammering load test shows no serving stalls during sweep runs
- [ ] Config keys: `cache.reconcile_interval`, `cache.integrity_check`, `cache.integrity_interval`
