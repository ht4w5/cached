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
  - **Superseded later:** this negative result applied to the three size-aware guard families
    above. `plans/cache-tuning-followups.md` then adopted a different change — greedy
    byte-density admission over the full eviction set with default `bytes` weight
    (`cedaf59`) — and updated ADR-0001; the size-aware guards remain sim-only.

- [x] **Sketch increment nibble mask (production follow-up, evidence-gated).**
  - Done. Audit on the two 24h windows showed ~5.2% of cell writes had a nonzero odd neighbor and
    ~0.16–0.52% of estimates differed (via uint8 wraparound, both over- and under-counting — the
    old "over-count only" note was incomplete). Fixing the mask in `sketch.go` + `scripts/replay`
    shifted the 64G/8/6.25G/bits=23 profile by +3.44 pp request / +2.25 pp byte hit on window 1
    (above the >0.5 pp gate) and -0.06 / -0.14 pp on window 2. Adopted with nibble-isolation tests,
    parity pin, ADR-0001 + `docs/replay.md` updates; local evidence `results-fixed.tsv`,
    `results-aging-w1.tsv`, `.dev/replay-24h-w2/`.

- [x] **Decouple sketch aging from sketch width.**
  - Done. Explicit count-based `cache.sketch_aging_adds` (weighted additions per shard between
    halvings; `0` preserves legacy `cells/2`), threaded config → `Options` → policy/sketch and the
    replay simulator, pinned by the parity test with explicit aging. Sweeps at 64G chose
    `sketch_aging_adds: 1048576`; the width knee moved to `sketch_width_bits: 23` under the final
    greedy admission policy; documented in ADR-0001, README, config example, and tests.

- [x] **Evaluate admission-weight normalization for small-file reuse.**
  - Done. Added sim-only `hybridcapK`, `invlog`, and `smallbudgetF[:KiB]` prototypes; swept against
    `requests`/`bytes`/`hybrid` on both 24h windows plus cap sweeps
    (`results-weights-*.tsv`, local). None beat the later greedy byte-density baseline; production
    weight became `bytes` (with `requests`/`hybrid` kept as fallbacks) under that policy.

- [x] **Adopt greedy byte-density admission with `bytes` weight (production).**
  - Done in `cedaf59`: greedy byte-density over the full eviction set won on both request and
    byte hit on both 24h windows at the 64G profile (window 1 75.69% byte / 37.80% request;
    window 2 56.35% / 23.62%, cap-failure free; local `results-*.tsv`), so
    `domain.WeightBytes` became the default (`requests`/`hybrid` fallbacks) and ADR-0001 +
    docs were updated. The size-aware guard families of `plans/replay-tooling-and-size-admission.md`
    item 3 remain sim-only; that item's earlier negative result covered those guards only.

- [x] **Choose and validate the production tuning profile locally before rollout.**
  - Done locally: profile `64G / 8 shards / 6.25GiB max_entry / bytes / greedy byte-density
    admission / sketch_width_bits 23 / sketch_aging_adds 1048576 / window 0.01 / protected 0.80`
    (config validated; memory scheme `64GiB < GOMEMLIMIT 66GiB < container 72g`).
    Both 24h windows replayed; cap sweep recorded locally. The 48G dip persists under legacy
    admission; window 2 is a low-request regime so the shadow/canary gate remains required.
  - No exact-path ISO pins in production: hot ISO names rotate over time, and the greedy
    byte-density admission policy delivers the byte-hit gain without manual pinning. Local
    production config `.dev/production-64g.yaml` has no `rules:` pins. Live shadow/canary deploy
    remains an operator-host step (metric comparison + rollback triggers documented locally).

- [x] **Variable shard sizes (only if oversized-object caching becomes a requirement).**
  - Closed as not required. The 24h replay showed uniform per-shard quotas outperform both
    two-tier fixed-pool variants at 40GiB and 64GiB (local `results-var*.tsv`), and objects
    above one shard quota are rare (~1% of bytes) and stream `BYPASS`. Rejection recorded in
    ADR-0002; design details below are kept only as a future reference.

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
