# 02: Config foundation — YAML + CLI precedence

**What to build:** The service reads its behavior from a YAML config file: `--config` selects it, CLI
flags override it, defaults sit underneath. Size strings ("1GiB") and durations ("30s") parse humanly;
invalid config aborts startup with clear errors; `--check-config` validates a file without serving. This
slice wires the `server`, `http`, and `log` sections; later feature slices add their own keys to the same
schema.

**Blocked by:** 01 (walking skeleton).

**Status:** resolved

- [x] YAML drives listen address, root, Unix socket mode, and the HTTP knobs (h2c toggle, read/idle timeouts, write timeout 0 = unlimited, max header bytes, shutdown drain deadline)
- [x] Size and duration strings parse with binary units and Go durations; malformed values fail startup with a clear message naming the key
- [x] Precedence is observable: flag > config > default (e.g. `--listen` beats the YAML listen)
- [x] `--check-config` validates a config (and exits 0) without starting the server; an invalid config exits non-zero
- [x] Omitted optional sections fall back to defaults; the service still runs with flags only
- [x] Config file loading is logged at startup (zerolog) with the effective listen address

## Comments

- 2026-12-23 (ticket 02 implementation): config foundation complete on branch `ticket/02-config-foundation`, 8 commits, all TDD-first. New package `internal/infra/config`: `Load(path, CLI)` resolves flag > file > default and validates everything it returns; `ParseSize` is exported (binary/IEC units plus plain byte counts) for reuse by later tickets (rules `size_above`/`size_below`).
- Extensibility mechanism for later slices: `fileConfig` declares `cache`, `admin`, `autoindex`, `rules` as `yaml.Node` fields — the top-level decode stays strict (unknown top-level sections and unknown keys inside `server`/`http`/`log` fail fast naming the field), but unshipped sections load raw and unknown keys inside them are tolerated. A slice later replaces its `yaml.Node` with a typed struct; ticket 03 will do exactly that for `cache`.
- `cache.max_size` and `--cache-size` are parsed-but-unconsumed plumbing (flag > file, 0 = unset, no default applied) so validation is honest today; ticket 03 owns the semantics and the 1GiB default. Structurally invalid unshipped sections (`cache: [1,2]`, `cache: 40GiB`) still fail with a `cache:`-prefixed error; null sections (`cache:`, `cache: ~`) load fine.
- go.yaml.in/yaml/v4 API notes for later tickets: `Decoder`+`KnownFields(true)` behaves like v3 and errors as `yaml: construct errors: line N: field X not found in type config.fileConfig`; custom `UnmarshalYAML(*yaml.Node)` errors are wrapped with the line by the decoder, so custom unmarshaler messages must NOT include their own `line N:` prefix (it doubles); `TypeError` is deprecated in favor of `LoadErrors` — do not match on error type, match on text.
- Known limitation, deliberate: wrong-node-kind values (`read_timeout: [1,2]`, `h2c: maybe`) get line-located decoder errors, not key-named ones — the unmarshaler only receives the value node, never the key. Every malformed *string* form (bad duration, bad size, bad mode, bad level/format) is key-named via the parse/validate pass, per the ticket's contract.
- `log.level`/`log.format` validation is intentionally duplicated (small switches) between `config` and `logging` so `--check-config` is complete without constructing a logger; `logging.New` remains the enforcement point at construction (defense in depth, no drift can deploy).
- `--check-config` validates config only — no fs probing, no bind attempt; root reachability and bindability stay serve-time errors. It also rejects a config that could never serve (e.g. missing root anywhere).
- `config.DefaultPath` is a package var; `cmd/cached`'s `TestMain` pins it to a nonexistent temp path so flags-only test runs never probe the host's real `/etc/cached/config.yaml` (child processes inherit the guard via their own `TestMain`).
- `config.example.yaml` documents the shipped schema (server/http/log + a note that cache/admin/autoindex/rules keys are accepted but owned by later slices); verified live via `cached --config config.example.yaml --check-config` → `config OK`.
- Update: the default config path is now `./config.yaml` (relative to the process working directory), changed from `/etc/cached/config.yaml`; original record above left intact.

## Answer

Config foundation merged to `spec/cached` in merge commit `6522fd5` ("merge: ticket 02 — config foundation"). All checklist items done TDD-first (9 commits on `ticket/02-config-foundation`); `go build`/`go vet`/`go test -race` green at the merge. Key facts for later tickets: unshipped sections (`cache`, `admin`, `autoindex`, `rules`) are captured as raw `yaml.Node`s — typed structs replace them per ticket; `config.ParseSize` is exported for size matchers; yaml v4 gotchas (line-prefixed decoder errors, `LoadErrors` not `TypeError`, empty file → `EOF`) recorded in `## Comments` above.
