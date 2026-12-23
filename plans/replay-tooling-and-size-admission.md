# Plan: promote the replay tooling (#2) and prototype size-aware admission (#3)

Implements items #2 and #3 of `plans/24h-replay-tuning.md`.

Status: ready for review

Confirmed scope decisions:
- #3 stays sim-only; adopting a winning mode in `wtinylfu.Admit` + ADR-0001 is a
  separate follow-up after the validation matrix is reviewed.
- All three size-aware families (`hot` / `thF:T` / `protF`) are swept.
- Parity test oracle is the live `memorycache.Cache` (no checked-in golden traces).
- `make replay` default configs stay generic; site-tuned profiles remain local-only.

*Superseded later:* this slice kept production `wtinylfu.Admit` / ADR-0001 / defaults
unchanged (the scope gate below); `plans/cache-tuning-followups.md` subsequently
adopted greedy byte-density admission over the full eviction set + `bytes` default
weight (`cedaf59`) and updated ADR-0001. The size-aware guard modes here stay
sim-only.

## Context

The 24h replay ran from a local scratch simulator (`.dev/replay-24h/sim.go`, gitignored)
that mirrors `internal/infra/memorycache` behavior by hand. Two follow-ups are now due:

1. **#2 — the replay tooling is disposable scratch.** The simulator, its dataset contract,
   and the extraction/re-run flow exist only in gitignored files. If `wtinylfu.go` changes,
   nothing catches the sim drifting from the real policy. The tooling needs a tracked home
   (without the production datasets/results/findings, which stay untracked).
2. **#3 — large-object admission is not size-aware.** A multi-GiB candidate passes the
   single-victim sketch compare (`wtinylfu.Admit`) and then evicts hundreds of small entries
   in `reserve`. Findings (`findings.md` §"Important observations" #2) show the fallout:
   non-monotonic cap behavior, request hit collapse after the storm hours, byte-hit-only
   large-object bias. The fix must be prototyped and validated in replay **before** any
   ADR-0001 or default-behavior change.

Facts established by exploration (verified in code, not assumptions):

- `sim.go` already matches the real package where it matters: `hash64s`/`hash32` are
  byte-identical to `memorycache.hash64` and the `shard()` routing; the window→probation
  spill, protected-demote loops, victim order, `Admit` single-victim compare, and
  reserve-before-read eviction sequence all mirror `wtinylfu.go`/`shard.go` exactly.
- The real cache's test seam is `memorycache.New` + `Fill`/`FillAlways`/`Lookup`/`Stats`/
  `Usage` with a `fakeFile` (see `internal/infra/memorycache/wtinylfu_test.go`,
  `cache_test.go`) — a parity test can use the same seam.
- `scripts/soak/main.go` sets the layout precedent for a tracked dev tool
  (`go run ./scripts/soak`, `package main`, doc comment up top).
- One replay config over the 24h dataset takes ~6.4s (4.2M events, single-threaded), so a
  20–30 row matrix is ~2–3 minutes — sweeps are cheap.
- Item #1 (shard/max-entry coupling docs, commit 2e08781) is done; ADR-0001 still carries
  pre-replay wording in places but is untouched by this slice.

## Approach

### #2 — `scripts/replay` tool + parity test + replay workflow doc

**Tool layout** (mirrors `scripts/soak/`, all `package main` so the test reaches
unexported sim internals directly):

- `scripts/replay/main.go` — flags (`-dir`, `-pin`, `-skip-prefix`), TSV.gz dataset
  loading with format validation (bad-line errors like today), matrix runner, result and
  hourly printing. Doc comment states the dataset contract and that datasets/results are
  operator-local, never committed.
- `scripts/replay/sim.go` — the replay core moved from `.dev/replay-24h/sim.go`:
  `fileInfo`/`node`/`list`/`sketch`/`shard`, the per-event HIT/MISS/fill loop, and
  `run()`/`result` as today (including the two-tier shard experiment fields — they are
  already written and cost nothing to keep). Constants shared with the real package are
  taken from it: `domain.EntryOverhead` instead of a local 256; export
  `memorycache.WeightUnit` (64KiB sketch increment unit, currently unexported
  `weightUnit`) and use it in the sim so the contract is single-sourced.
- `scripts/replay/parity_test.go` — the synthetic parity test (below).
- No production data, query results, credentials, or site findings are committed; the
  `.gitignore` already covers `.dev/`.

**Parity test — real cache as the runtime oracle.** A deterministic seeded synthetic
workload (hot metadata with Zipf-ish reuse, a two-request tail, one-hit junk, a few
objects above a fraction of the shard quota, one object above `max_entry_size`, one
pinned path exercised via `FillAlways`, one pinned-but-over-quota refusal) is driven
through both:

- the sim core (same event loop as the dataset replay), and
- a real `memorycache.Cache` (multi-shard, hybrid weight, small quotas — both sides use
  the same FNV-32a routing, already identical),

asserting per-event decision classes (HIT / stored fill / rejected fill / cap-refused),
the final resident key set, total evictions, and per-shard accounted bytes
(`Cache.Usage()` vs the sim's per-shard `held()`). The oracle is the live package, not a
checked-in golden trace, so the test fails only on *drift between sim and policy* — an
intentional policy change shows up as a parity failure that tells you to update the sim
(and regenerate the site profiles), which is exactly the invariant we want.

**`make replay` target.**

```make
REPLAY_DIR ?= .dev/replay-24h
REPLAY_CONFIGS ?= <baseline + tuned candidate specs>
replay:
	go run ./scripts/replay -dir $(REPLAY_DIR) $(REPLAY_CONFIGS)
```

Default configs cover the generic baseline matrix shape (cap/shards/max_entry/weight/bits
sweeps); site-specific profiles stay in the operator's local notes. Missing dataset dir →
the tool prints the extraction pointer (see doc below) instead of a bare `panic`.

**`docs/replay.md` — the repeatable flow.** Records:

- the dataset TSV contract (`files.tsv.gz`: path, repo, size_bytes, requests,
  bytes_served, unique_clients, hourly_requests; `events.tsv.gz`: ts_ms, path,
  body_bytes; both gzipped, both with header rows);
- extraction instructions kept out-of-tree: the MCP `clickhouse-m1` query template
  (GET 200/206 filter, window bounds, exclusions 403/404/499/HEAD/304) and/or a
  `clickhouse-client` one-liner with DSN via env — no credentials committed;
- the re-extract trigger: anti-abuse/policy changes (e.g. the 403 mix shifts) mean old
  windows under-model current traffic; re-extract, then re-run the matrix;
- the re-run commands (`make replay`, `go test ./scripts/replay/ -run Parity`);
- what must stay untracked (datasets, `results*.tsv`, `findings.md`).

`plans/24h-replay-tuning.md` item #2 gets checked off with a pointer to the tool.

### #3 — size-aware admission, prototyped in the simulator only

**Scope gate (explicit):** production `wtinylfu.Admit` / ADR-0001 / defaults are **not**
changed in this slice. The deliverable is the sim knob + a validated matrix + a
recommendation; adopting a mode in the policy is a separate, evidence-gated follow-up
(the plan file's own wording: "Validate … before changing ADR-0001 or default behavior").

The sim gains a size-admission mode (new optional spec field, so matrix rows stay
one-line; default `off` = today's single-victim compare, which stays what the parity
test pins):

- `off` — current behavior (baseline / parity anchor).
- `hot` — pure multi-victim guard: when the candidate requires evictions, peek the
  eviction set it would cause (walk victims in order without evicting, until
  `held + need <= quota`) and require the candidate's estimate to beat the **max**
  estimate in that set — "don't evict anyone hotter than you". O(victims) per large
  admission, fine offline.
- `thF:T` — fraction threshold: candidates with `need > F × shard quota` must reach
  sketch estimate ≥ T (in addition to the usual victim compare). Tunable strictness,
  no eviction-set walk.
- `protF` — protected shield: candidates with `need > F × shard quota` may only displace
  window/probation; if the eviction set would touch protected, reject (protected entries
  are the proven ones; a large unproven candidate cannot demote them).

**Validation matrix** (run on the local 24h datasets; results land in
`.dev/replay-24h/results-sizeaware.tsv`, untracked):

- Profiles: 40G/8/4.5G/hybrid/23 (tuned candidate) and 64G/8/6.2G/hybrid/23, plus the
  40G/32/1G baseline for reference.
- Each mode × a few parameters (F ∈ {0.05, 0.10, 0.25}, T ∈ {3, 5, 8}) — trim after
  first rows if a mode is clearly dominated.
- Cap monotonicity: with the best mode, sweep cap {32, 40, 48, 64}G at fixed
  shards/max_entry and confirm no non-monotonic dips (structural quota-crossing steps
  noted as such).
- Per-shard skew (`maxShardGB`) and fill/evict/reject counters recorded per row, as the
  tool already prints.

**Report:** update `.dev/replay-24h/findings.md` (untracked) with the size-aware
section. Committed conclusions only: a short methodology note in `docs/replay.md`
(modes + how to sweep), and the tracked plan update — item #3 checked off with the
outcome and a new gated follow-up item ("adopt size-aware admission in
`wtinylfu.Admit` + ADR-0001 revision") if evidence supports one, or a wontfix note if
the replay says the current compare is already at the right trade-off point.

## Files to modify

- **New** `scripts/replay/main.go`, `scripts/replay/sim.go`,
  `scripts/replay/parity_test.go` (core moved/refactored from
  `.dev/replay-24h/sim.go`, which stays as the local historical artifact).
- **New** `docs/replay.md`.
- `Makefile` — `replay` target (+ `.PHONY`).
- `internal/infra/memorycache/sketch.go` or `wtinylfu.go` — export `WeightUnit`
  (rename `weightUnit`, keep unexported alias or update the two use sites).
- `internal/infra/memorycache/wtinylfu_test.go` — no behavior change needed; the parity
  harness reuses its helpers' pattern (`fakeFile` lives in `cache_test.go`; replicate a
  minimal one in `scripts/replay` since tests can't import test-files across packages).
- `plans/24h-replay-tuning.md` — check off #2 and #3 with outcomes/pointers.

## Reuse

- `memorycache.New/Fill/FillAlways/Lookup/Stats/Usage` seam and `domain.EntryOverhead`
  (`internal/domain/entry.go`) — parity test driving surface, same as
  `wtinylfu_test.go`.
- Existing sim core from `.dev/replay-24h/sim.go` — moved, not rewritten; hashes,
  spill/demote loops, and admission sequence already verified byte-identical in behavior
  to `wtinylfu.go`/`shard.go`/`cache.go`.
- `scripts/soak/main.go` layout/doc-comment convention for the new tool.
- `docs/agents/issue-tracker.md` conventions if follow-up items are filed.

## Steps

- [x] Export `WeightUnit` from memorycache; sim uses it + `domain.EntryOverhead`.
- [x] Move sim core to `scripts/replay/sim.go` (package main), dataset loader/flags to
      `scripts/replay/main.go`; replace `panic` on missing dir with the extraction
      pointer message; keep two-tier experiment fields.
- [x] Write `scripts/replay/parity_test.go`: seeded synthetic workload, both engines,
      compare decisions / final key set / evictions / per-shard accounted.
- [x] Add `make replay` with overridable `REPLAY_DIR`/`REPLAY_CONFIGS`.
- [x] Write `docs/replay.md` (dataset contract, MCP/clickhouse-client extraction
      templates, re-extract triggers, re-run flow, untracked-artifacts list).
- [x] Re-run the tracked-tool matrix on the local datasets to confirm identical numbers
      to `results.tsv` rows (tool-move regression check).
- [x] Implement size-aware modes (`off`/`hot`/`thF:T`/`protF`) in the sim's admission
      step; parity test keeps pinning `off`.
- [x] Run the validation matrix → `.dev/replay-24h/results-sizeaware.tsv`; evaluate
      request hit, byte hit, cap monotonicity, per-shard skew.
- [x] Update `.dev/replay-24h/findings.md` (untracked) with the size-aware section;
      write the methodology note in `docs/replay.md`.
- [x] Update `plans/24h-replay-tuning.md`: check off #2/#3; add the gated follow-up item
      (policy adoption) with the evidence summary, or record the negative result.

## Verification

- `go test -race ./...` stays green (no production code changes beyond the `WeightUnit`
  export rename).
- `go test ./scripts/replay/ -run Parity -v` green: sim matches the real cache
  decision-for-decision on the synthetic workload.
- `go vet ./... && gofmt -l .` clean.
- `make replay` on the local datasets reproduces the known rows (e.g. 40G/8/4.5G/23 →
  16.44% req / 51.96% byte; 40G/32/1G/22 → 16.57% / 33.26%) — proves the move kept
  behavior identical.
- Size-aware matrix: every row reports request hit AND byte hit AND ram bytes AND
  maxShardGB AND fill/evict/reject counters; monotonicity sweep documented; the
  recommendation cites rows, per the verification gates in
  `plans/24h-replay-tuning.md`.
- Nothing site-specific enters git: `git status` shows only the tracked files above;
  datasets/results/findings remain under gitignored `.dev/`.
