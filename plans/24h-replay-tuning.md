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

- [x] **Promote the replay tooling from local `.dev` scratch into a proper workflow.**
  - Done: `scripts/replay` (sim core + CLI), `make replay` (`REPLAY_DIR`/`REPLAY_CONFIGS`
    overridable, generic default matrix), `docs/replay.md` (dataset contract, out-of-tree
    extraction via MCP query semantics or `clickhouse-client`, re-extract triggers, re-run
    flow), and `scripts/replay/parity_test.go` — a deterministic synthetic workload driven
    through both the sim and the real `memorycache.Cache` (live-package oracle: per-event
    decisions, residency, segments, per-shard bytes, and evictions must match).
  - The parity test caught a real fidelity gap on its first run: the production sketch's
    packed-nibble increment (`sketch.go` `add`) saturates an even cell whose odd byte-neighbor
    is nonzero; the old scratch sim never replicated it. The tracked tool mirrors the packed
    arithmetic exactly, and the scratch-tool matrix was re-baselined locally
    (`results-tracked.tsv`; deltas 0.1–4pp, one regime shift at `64G/8/6.2G/bits=22`).
  - Production datasets, results, and site findings stay gitignored under `.dev/`.

- [x] **Make large-object admission size-aware in the policy.**
  - Prototyped all three families in the simulator only (`hot` = beat the max estimate over the
    eviction set; `thF:T` = minimum sketch estimate above a fraction of shard quota; `protF` =
    oversized candidates may not touch protected entries; spec field 11, default `off` =
    production, which the parity test pins).
  - Validated on the 24h replay (local `results-sizeaware.tsv`): every mode that bites loses on
    both request and byte hit at the tuned profiles — `hot` collapses admissions almost
    entirely (17.2%→5.9% request hit), `prot` forfeits the large-ISO byte-hit win
    (52.5%→43.7%), `th` only bites at T=15 under `hybrid` self-weighting and loses byte hit
    with no request-hit gain; per-shard skew never moves; and the non-monotonic 48G cap dip
    persists un-repaired by any guard.
  - **Negative result: no ADR-0001 or default change.** The tuned `max_entry_size` cutoff
    already performs size-awareness at the rule-layer seam, before admission. The modes stay
    in the tool for future regime shifts (a small-file SLA, an anti-abuse/policy change that
    alters the large-object mix), to be re-swept on a fresh window.

- [ ] **Sketch increment nibble mask (production follow-up, evidence-gated).**
  - `memorycache`'s `countMinSketch.add` reads the whole byte for an even cell, so a nonzero odd
    neighbor saturates it in one step — over-count only (conservative for admission, mostly
    masked by count-min's min-of-rows), deliberately mirrored by `scripts/replay` and pinned by
    the parity test. Fixing the nibble mask is an admission-behavior change: replay before and
    after on a fresh window, update the simulator in the same slice, and pass it through
    ADR-0001. Skip unless collision-accuracy evidence shows the inflation matters.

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
  - Use the corrected matrix (`results-tracked.tsv` locally, produced by the tracked
    parity-pinned tool): the scratch-tool numbers predate the sketch-fidelity fix and are
    superseded.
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
