# Plan: replay-tuning follow-ups (remaining unchecked items)

Status: plan proposed

## Context

`plans/24h-replay-tuning.md` completed the first three follow-ups (config validation/docs,
tracked replay tool + parity test, size-aware admission negative result) and left five items
open. This plan addresses them, using the decisions confirmed for this round:

- Production capacity target is **64 GiB** (`64G / 8 shards / 6.25 GiB max_entry / hybrid /
  bits 23`; requires `GOMEMLIMIT=66GiB` and container limit `72g`).
- Sketch aging gets an explicit **count-based** control (no wall-clock interval).
- Variable shard sizes are **closed as not required**, based on the replay evidence.
- The nibble-mask fix stays **evidence-gated**.
- Admission-weight normalization is prototyped **sim-only**; production changes only if a
  mode wins on the replay matrix or an explicit SLA names the sacrificed metric.

Local site findings and result matrices remain untracked under `.dev/replay-24h/`; only the
tool, methodology docs, policy/ADR text, and generic config/docs are committed.

## Approach

### 1. Sketch increment nibble mask (evidence-gated)
- First measure, don't change production: add a sim-only audit mode (`scripts/replay
  -sketch-audit`, documented in `docs/replay.md`) that counts even-cell increments polluted
  by a nonzero odd nibble and compares the buggy estimate against the masked estimate over
  the real event stream. Run it on the existing 24h dataset and a fresh window.
- Adoption criterion: fix in `internal/infra/memorycache/sketch.go` (mask the nibble before
  adding: `((*b >> shift) & 0x0F) + inc`) **only if** the replay hit-rate shift is material
  (>0.5 pp on request or byte hit) or the audit shows frequent estimate saturation.
- If adopted, change `sketch.go` and `scripts/replay/sim.go` `add` in the same slice, add a
  targeted unit test for nibble isolation (even cell increments by `inc` when odd neighbor is
  nonzero), keep parity test green, re-run the matrix into a new `results-*.tsv`, and update
  ADR-0001 + `docs/replay.md` (remove the "packing quirk" note). If not adopted, record the
  measurements in the plan/docs and leave the parity-pinned behavior unchanged.

### 2. Decouple sketch aging from width (count-based)
- Add an explicit per-shard aging threshold: `cache.sketch_aging_adds` (weighted additions
  between halvings). Thread it `config` → `memorycache.Options` → `retentionOptions` →
  `newWTinyLFU` → `countMinSketch`. `countMinSketch` stores `agingAdds` and halves when
  `adds >= agingAdds` instead of `cells/2`.
- Unset/zero preserves the legacy `cells/2` pace until the sweep selects a value; then promote
  the chosen value to the documented default so `sketch_width_bits` becomes a pure collision
  accuracy knob. Validate bounds/typos in config; expose in `/api/config` (existing dump of
  effective config) and document in `config.example.yaml` + README.
- Mirror the field in `scripts/replay` (`simConfig`, spec parsing, `sketch.add`) and pin it in
  `parity_test.go` (test with an explicit aging value, not only the legacy path).
- Re-run width sweeps at fixed aging (e.g. bits 18–25 at 64G/8/6.25G/hybrid) to find the
  collision/accuracy knee, and aging sweeps at fixed width to choose the new default. Update
  comments in `sketch.go`, `wtinylfu.go`, `config.go`, README, ADR-0001, `docs/replay.md`.

### 3. Admission-weight normalization for small-file reuse (sim-only)
- Add sim-only admission-weight modes to `scripts/replay` (spec field 3 or a new optional
  field), leaving production `domain.AdmissionWeight` untouched:
  - `hybridcapK`: `1 + log2(size/64KiB)` capped at K (sweep K=2..6).
  - `invlog`: inverse-size weight, e.g. `clamp(round(15 / (1 + log2(units))), 1, 15)`, so small
    files rank above large ones.
  - `smallbudgetF`: prototype small-object admission budget (e.g. a share of shard quota or
    eviction floor reserved for entries ≤ a size threshold such as 64KiB/256KiB), applied on
    top of the existing single-victim admission test.
- Run each variant against `requests`/`bytes`/`hybrid` on the 64G profile and both 24h
  windows, reporting request hit, byte hit, RAM bytes, fill/evict/reject counters, per-shard
  skew, and cap monotonicity.
- Adoption rule: only if a mode wins on both axes or the user names an explicit SLA. If
  adopted, move it into `domain.AdmissionWeight` + config validation + `memorycache` +
  sim parity test + ADR-0001, keeping `requests`/`bytes`/`hybrid` as fallbacks. Otherwise
  record the negative result in `docs/replay.md` methodology / local findings and leave the
  prototypes in the sim.

### 4. Variable shard sizes — close as not required
- Per `.dev/replay-24h/findings.md`, uniform 8-shard quotas outperform two-tier variants at
  40 GiB and 64 GiB. Record the decision in ADR-0002 (uniform per-shard quotas stay; variable
  quotas rejected unless an oversized-object requirement appears) and mark the item done in
  `plans/24h-replay-tuning.md` with a pointer to the replay evidence that lives locally.
- No implementation work; `results-var*.tsv` stay gitignored.

### 5. Choose and validate the 64 GiB production profile locally
- Profile: `max_size: 64GiB`, `shards: 8`, `max_entry_size: 6.25GiB` (per-shard quota 8 GiB;
  admits the ~6.16/6.20 GiB ISOs with margin), `sketch_width_bits: 23`, `admission_weight:
  hybrid`, `window_ratio: 0.01`, `protected_ratio: 0.80`, `sync_fill_max: 4MiB`,
  `revalidate_ttl: 0s`, plus the aging default chosen in step 2.
- Use the corrected matrix (`results-tracked.tsv`) and re-run the 64G profile after any
  adopted policy change (steps 1–3). Extract a **second** 24h window from `clickhouse-m1`
  (`mirrorlog.access_log`, same filter/contract in `docs/replay.md` if possible) into
  `.dev/replay-24h-w2/` and replay to confirm stability; re-extract if anti-abuse/status-mix
  changed.
- Pin rules only for verifiably immutable exact paths (`cache: always`, `revalidate: never`),
  never mutable metadata (`Release`, `InRelease`, `repomd.xml`, `Packages*`). Verify with the
  replay `-pin` path and by checking each pinned object fits an 8 GiB shard and co-located
  pinned objects do not sum past the shard quota (the findings note the two main ISO paths
  hash to shards 4 and 5 at 8 shards).
- Scale the three-layer memory scheme and docs with the 64 GiB target: `cache.max_size 64GiB <
  GOMEMLIMIT 66GiB < container limit 72g`. Update README, `config.example.yaml` comments,
  and `deploy/docker-compose.yml` examples to this profile (keeping the general formula).
- Shadow/canary deploy and compare `/metrics` against replay expectations over 24–48h:
  `Cached-Status` decision mix, bytes from cache vs disk, `request_duration_seconds`
  histograms, fills/evictions/cap-refusals, per-shard accounted/reserved gauges, reconcile
  drift and integrity counters, sweep counters. Roll back on divergence from the hardened
  invariants (drift, integrity) or worse hit/byte-hit than the 40 GiB baseline.

## Files to modify

- `internal/infra/memorycache/sketch.go` — nibble mask (if adopted), `agingAdds` field.
- `internal/infra/memorycache/wtinylfu.go` — aging option, resolve/validate, default.
- `internal/infra/config/config.go` — `sketch_aging_adds` YAML/validation/docs.
- `config.example.yaml` — aging knob + 64 GiB profile/scheme comments.
- `scripts/replay/sim.go`, `scripts/replay/main.go`, `scripts/replay/parity_test.go` — aging
  mirror, sketch-audit mode, sim-only weight normalization modes, parity pin.
- `docs/adr/0001-wtinylfu-admission.md`, `docs/adr/0002-reserve-before-read-hard-cap.md`,
  `docs/replay.md`, `README.md` — policy/ADR/config updates, variable-shard closure, 64 GiB
  memory scheme.
- `deploy/docker-compose.yml` — 64 GiB example numbers.
- `plans/24h-replay-tuning.md` — tick the resolved items and record local-evidence pointers.
- Operator-local (never committed): fresh `.dev/replay-24h-w2/`, updated result matrices,
  production rules config.

## Reuse

- `internal/infra/memorycache/sketch.go` `countMinSketch.add/halve` and `wtinylfu.go`
  `accessWeight`/`sketchWidthFor` — extend in place; no new policy types.
- `internal/infra/config/config.go` `parseCacheSize`/validation hooks and existing
  `EffectiveMaxEntryBytes` check.
- `scripts/replay` shared constants (`memorycache.WeightUnit`, `domain.EntryOverhead`),
  packed-sketch mirror, `simConfig` parsing, and `parity_test.go` live-cache oracle.
- `docs/replay.md` extraction contract / `make replay` / `scripts/replay -pin`; `clickhouse-m1`
  MCP server for the second window.
- Existing `/metrics` and `/api/entries` counters for the canary diff; no new metrics planned
  unless the sim adoption needs a counter label.

## Steps

- [x] **1a.** Add sim-only sketch audit mode (`scripts/replay -sketch-audit`); run on
  24h data and fresh window; record nibble-pollution frequency and estimate inflation.
- [x] **1b.** Decide by the >0.5 pp / frequent-saturation criterion; if adopted, fix
  `sketch.go` + `sim.go` together, add nibble-isolation unit test, re-baseline matrix, update
  ADR-0001 + `docs/replay.md`. If not, document and stop.
- [x] **2a.** Add `sketch_aging_adds` (zero = legacy `cells/2`) through config, `Options`,
  policy/sketch, and the simulator; extend parity test with explicit aging.
- [x] **2b.** Sweep width at fixed aging and aging at fixed width on the 64G profile; choose
  the new default, promote it, and update comments/docs/ADR/tests.
- [x] **3a.** Implement sim-only `hybridcapK`, `invlog`, and small-object-budget prototypes;
  sweep on both windows and record request/byte hit + cap monotonicity.
- [x] **3b.** Adopt only on a dual-axis win or explicit SLA; otherwise record negative result
  and keep production modes unchanged.
- [x] **4.** Record variable-shard rejection in ADR-0002 and tick the plan item.
- [x] **5a.** Configure the 64G/8/6.25G/hybrid/23 profile with verified exact-path pins for
  immutable objects; validate shard fit/co-location; update memory-scheme docs and examples.
- [x] **5b.** Extract and replay a second 24h window into `.dev/replay-24h-w2/`; run the full
  matrix (both caps/cap sweep and pins) and confirm the profile is stable.
- [x] **5c.** Shadow/canary deploy 64 GiB; compare `/metrics` against replay expectations over
  24–48h; document final profile and any rollback.

## Verification

- `go test -race ./...` — policy invariants, hard cap, accounting drift, admission/eviction
  order, protected preservation, new nibble-isolation/aging tests.
- `go test ./scripts/replay/ -run Parity -v` — sim and live `memorycache` decision-for-decision
  parity including explicit aging config; update both in the same commit on any policy fix.
- `go vet ./...` and `go test ./internal/infra/config/ ./internal/infra/memorycache/`.
- Replay matrix on 24h and second windows: request and byte hit, RAM bytes, cap monotonicity,
  per-shard usage/skew, fill/evict/cap-refusal counters; `make replay` with explicit configs.
- `--check-config` validates the 64 GiB profile and warns if `max_entry_size` exceeds the
  per-shard quota; verify pins with `scripts/replay -pin`.
- Canary: `/metrics` decisions, cache-vs-disk bytes, latency histograms, fills, evictions,
  per-shard accounted/reserved gauges, sweep/reconcile/integrity counters against replay
  expectations for 24–48h; RSS plateaus under the `64GiB < 66GiB GOMEMLIMIT < 72g` scheme.
