# Application identity for `cached`

## Context

`cached` currently exposes build version through a single hand-rolled variable:
`cmd/cached/main.go` declares `var version = "dev"` (overridable with
`-X main.version=…`) and only uses it for `-v/--version`. Build docs in
`README.md` and the comment in `deploy/docker-compose.yml` repeat the
one-variable `-X main.version` recipe. There is no commit, build-date, dirty,
Go-version, or platform metadata anywhere.

Adopt the **Application Identity** pattern from
<https://ht4w5.github.io/blog/go-miscellaneous-patterns/#application-identity>:
one small package with linker-injected build facts, derived runtime facts
(Go version, platform), formatted `Summary` / `UserAgent` helpers, and a
shared build recipe that injects version / commit / build date / dirty flag.

Goal: one source of truth for "what binary is this?", exposed through the
existing operator surfaces, with build docs and tooling updated to match.

## Approach

### Package: `internal/identity`

A new top-level `internal/identity` package (`package identity`), matching the
blog. Not `internal/infra`: `infra` holds adapters and I/O-bearing services
(config parsing, logging writers, filesystem origin, HTTP, cache); identity is
pure stdlib metadata consumed by `cmd/cached`, `httpapi`, and logging, with no
I/O or external dependency. Keeping it top-level avoids implying an adapter.

Mirror the blog pattern in `identity.go`:

- Linker-injected vars with safe defaults: `name` = `"cached"`, `version`,
  `commit`, `buildDate`, `dirtyFlag` all `"unknown"`.
- Derived package vars: `goVersion` (`runtime.Version()`), `platform`
  (`runtime.GOOS + "/" + runtime.GOARCH`), `dirty` (`dirtyFlag == "true"`),
  `summary`, `userAgent`.
- Accessors: `Name`, `Version`, `Commit`, `BuildDate`, `Dirty`, `IsDirty`,
  `GoVersion`, `Platform`, `Summary`, `UserAgent`.
- `Summary()`: `cached <version> <commit> <buildDate> (<goVersion> <platform>)`.
- `UserAgent()`: `cached/<version> (<GOOS>; <GOARCH>) <goVersion> commit/<commit>`.
  Included for pattern parity even though `cached` has no outbound HTTP client
  today.

### Wiring into `cached`

1. **CLI `-v/--version`** — print `identity.Summary()` verbatim
   (`cmd/cached/main.go`); remove the local `var version`.
2. **Startup log** — after `logging.New` (before `config loaded`), emit one
   info line `message:"starting"` with fields `version`, `commit`,
   `build_date`, `dirty` (raw `Dirty()` value: `true`/`false`/`unknown`),
   `go_version`, `platform`. Applies to every serving start, including when no
   config file is present; `--check-config` still exits before logging.
3. **`GET /api/config`** — add an additive top-level `identity` block with
   `name`, `version`, `commit`, `build_date`, `dirty` (raw string),
   `go_version`, `platform`.
4. **`GET /metrics`** — register one constant-cardinality gauge
   `cached_build_info{version="…",commit="…",build_date="…",dirty="…",go_version="…",platform="…"} 1`
   in `NewMetrics`; one series per process, so the bounded-cardinality stance
   is preserved.

### Build recipe: root `Makefile`

Add a root `Makefile` using the blog's identity computation, with
`BINARY := bin/cached`:

- `MODULE := github.com/ht4w5/cached`
- `IDENT := $(MODULE)/internal/identity`
- `VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo unknown)`
- `COMMIT ?= $(shell git describe --always --dirty --match="" 2>/dev/null || echo unknown)`
- `DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)`
- `DIRTY ?= $(shell if ! git rev-parse --git-dir >/dev/null 2>&1; then echo unknown; elif git diff-index --quiet HEAD -- 2>/dev/null; then echo false; else echo true; fi)`
- `LDFLAGS := -X '$(IDENT).version=$(VERSION)' -X '$(IDENT).commit=$(COMMIT)' -X '$(IDENT).buildDate=$(DATE)' -X '$(IDENT).dirtyFlag=$(DIRTY)'`
- `build` target: `mkdir -p $(dir $(BINARY))` then
  `go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/cached`.
- Keep it minimal (build target only); `VERSION=… COMMIT=… DATE=… DIRTY=…`
  remain overridable from the command line.

### Documentation updates

- `README.md` Build section: `make build` → `bin/cached` with identity
  stamped; plain `go build -o cached ./cmd/cached` still works with `unknown`
  defaults; container build becomes `CGO_ENABLED=0 make build` (binary at
  `bin/cached`). Update admin section: `/api/config` includes `identity`, and
  the metrics list includes `cached_build_info`.
- `deploy/docker-compose.yml` build comment: point at `CGO_ENABLED=0 make build`
  and `bin/cached` instead of the old `-X main.version` one-liner.
- `scripts/e2e.sh` needs no change (plain build still exercises defaults);
  run it to confirm.

## Files to modify

- `internal/identity/identity.go` (new)
- `internal/identity/identity_test.go` (new)
- `cmd/cached/main.go` (drop `var version`; use `identity.Summary()`; startup
  identity log)
- `cmd/cached/main_test.go` (version output test; startup log assertion)
- `internal/infra/httpapi/admin.go` (`configJSON` + `identityJSON` block)
- `internal/infra/httpapi/metrics.go` (`cached_build_info` gauge)
- `internal/infra/httpapi/admin_test.go` (config dump and metrics assertions)
- `Makefile` (new; `build` target producing `bin/cached`)
- `README.md` (build recipe, `/api/config`, `/metrics`)
- `deploy/docker-compose.yml` (build comment)

## Reuse

- `runtime.Version()`, `runtime.GOOS`, `runtime.GOARCH` (stdlib)
- `cmd/cached/main.go` existing `-v/--version` pflag handling and `logging.New`
  zerolog logger
- `internal/infra/httpapi/admin.go` existing `configJSON` dump struct and
  `configDump()`
- `internal/infra/httpapi/metrics.go` existing `metrics.Set.NewGauge` callback
  pattern (`snapGauge`)
- Existing `go build -trimpath -ldflags …` recipes in `README.md`,
  `deploy/docker-compose.yml`

## Steps

- [x] Add `internal/identity/identity.go` with the blog pattern (name
      `cached`, unknown defaults, accessors, `Summary`, `UserAgent`) and
      `identity_test.go` covering defaults, derived runtime values, and
      summary/user-agent formats
- [x] Update `cmd/cached/main.go`: remove `var version`; print
      `identity.Summary()` for `-v/--version`; add the `starting` info log
      with identity fields
- [x] Update `cmd/cached/main_test.go` for the summary output and startup
      identity log
- [x] Add `identity` block to `/api/config` and `cached_build_info` gauge to
      `/metrics`; extend `admin_test.go` assertions
- [x] Add root `Makefile` with the identity `LDFLAGS` and `bin/cached` build
- [x] Update `README.md` and `deploy/docker-compose.yml` build/version docs
      and admin surface docs
- [x] Run gates and stamp/unstamped checks

## Verification

- `go test ./...`, `go test -race ./...`, `go vet ./...`, `gofmt -l .`
- `make build` → `./bin/cached -v` prints
  `cached <git-describe> <commit> <UTC-date> (<goVersion> <platform>)`; with a
  dirty tree the summary's commit / dirty label reflect it.
- Override check:
  `make build VERSION=1.2.3 COMMIT=abc1234 DATE=2026-12-23T00:00:00Z DIRTY=false`
  then `./bin/cached -v` shows those exact values; `/api/config` identity
  block and `/metrics` `cached_build_info` labels match.
- Plain `go build -o /tmp/cached ./cmd/cached` then `/tmp/cached -v` shows
  `unknown` defaults.
- Startup log on a real run contains `"message":"starting"` with the identity
  fields; `scripts/e2e.sh` still passes.
- If `/metrics` is scraped in admin tests, `cached_build_info` appears once
  with constant labels and no per-file series remains.
