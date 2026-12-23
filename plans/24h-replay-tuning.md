# Plan: cache tuning follow-ups

Status: plan proposed (specific replay data and results are kept locally, not committed)

## Context

`plans/init.md` deferred one tuning gate until production data arrived:

> When the 24h dataset arrives: replay key statistics offline against the admission-weight modes
> (requests/bytes/hybrid) to confirm the default and tune `max_entry_size` / sketch width before prod sizing.

The local 24h replay has now been run from the configured ClickHouse MCP server. The dataset,
replay simulator, result matrices, and the site-specific findings report live under
`.dev/replay-24h/` (gitignored):
- `.dev/replay-24h/findings.md` — detailed workload findings, replay results, 64 GiB results, and
  the site-specific tuning/guardrail notes.
- `.dev/replay-24h/sim.go`, `files-24h.tsv.gz`, `events.tsv.gz`, `results*.tsv` — local replay artifacts.

Those artifacts contain operational workload information and are intentionally kept out of the
tracked repository. This file holds only the general plan and follow-up work.

## Follow-up plan (ordered)

- [x] **Config validation and documentation for the shard/max-entry coupling.**
  - Warn (or fail) when `max_entry_size` exceeds the effective per-shard object limit
    (`max_size/shards - key/entry overhead`).
  - Document the effective max object formula, the per-shard skew bound, and that `sketch_width_bits`
    sets both per-shard width (`width_bits - log2(shards)`) and aging pace.
  - Correct sketch-memory comments/documentation (4-bit packed counters) for both the default width
    and the tuned width.

- [ ] **Promote the replay tooling from local `.dev` scratch into a proper workflow.**
  - Add a `scripts/replay` (or equivalent) simulator/tool and `make replay` target, without committing
    production datasets, query results, credentials, or site-specific findings.
  - Keep extraction configurable/out-of-tree (MCP query instructions or local env), and add a
    synthetic/golden parity test against `internal/infra/memorycache` admission/eviction behavior.
  - Define a repeatable local flow for re-extracting after anti-abuse/policy changes and for
    re-running the profile matrix.

- [ ] **Make large-object admission size-aware in the policy.**
  - Prototype in the simulator: require a large candidate to beat the aggregate/summary of entries
    it would evict, or limit eviction of protected entries / require a higher threshold for
    candidates above a fraction of shard quota.
  - Validate both request hit rate and byte hit rate, cap monotonicity, and per-shard skew before
    changing ADR-0001 or default behavior.

- [ ] **Decouple sketch aging from sketch width.**
  - Add an explicit aging control (e.g. halve after N weighted additions or a time interval)
    independent of width.
  - Re-run width sweeps to find the actual collision/accuracy knee and update documentation/tests.

- [ ] **Evaluate admission-weight normalization for small-file reuse.**
  - Prototype normalized/capped weights (frequency-per-byte or bounded size weight) and/or a
    small-object admission budget.
  - Compare against the existing `hybrid`/`requests`/`bytes` modes on both request and byte hit
    rate; if a default changes, update ADR-0001 and keep the old modes as fallbacks.

- [ ] **Choose and validate the production tuning profile locally before rollout.**
  - Select the candidate profile using `.dev/replay-24h/findings.md` (cap, shard count,
    `max_entry_size` within the per-shard quota, admission weight, sketch width, window ratio).
  - Add exact-path pin rules only for verifiably immutable objects; verify each pinned object fits
    its shard and that co-located pinned objects do not exceed the shard quota. Never apply
    `revalidate: never` to mutable metadata paths.
  - Check the 64 GiB option only if host memory and cost budgets allow scaling the container limit;
    otherwise keep the smaller cap profile. Replay a second 24h window before treating the tuning
    as stable.
  - Shadow/canary deploy and compare `/metrics` decisions, bytes from cache vs disk, latency
    histograms, fills, evictions, per-shard accounted/reserved gauges, and sweep counters against
    replay expectations over 24–48h.

- [ ] **Variable shard sizes (only if oversized-object caching becomes a requirement).**
  - Design: explicit per-shard quotas summing to `max_size`; size-class insertion at fill
    (small entries may use any shard, oversized entries routed to large shards); sum(quotas) keeps
    the reserve-before-read hard-cap invariant; update ADR-0002's fixed `cap/32` wording and skew
    bound.
  - Solve lookup without regressing hot hits: probe home + candidate large shard, use a small
    `key -> shard` directory, or stat before lookup; size sketches/aging per shard quota; label
    per-shard metrics.
  - Replay before implementation against the uniform-shard baseline; adopt only if the
    oversized-object benefit justifies the routing/complexity cost.

## Verification gates

- Replay matrix: baseline vs candidate must report both request and byte hit rates, hourly
  behaviour, cap monotonicity, per-shard usage, and fill/cap-refusal counters; re-run on a second
  24h window.
- Policy tests (`go test -race ./...`): hard-cap invariant, reservation/accounting drift zero,
  admission/eviction order, multi-victim/size-aware admission, protected preservation.
- Soak: RSS plateaus under the memory scheme (`cap + 2 GiB` GOMEMLIMIT bound; container limit above
  it), no drift/integrity alarms, large async fills exercised and cap refusals counted rather than
  silently cached.
- Rollout: shadow/canary `/metrics` and `/api/entries` match expectations; reconcile/integrity and
  per-shard gauges stay healthy; document any final policy change in ADR-0001/0002.
