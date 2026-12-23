# Default config path: `/etc/cached/config.yaml` → `./config.yaml`

## Context

The service currently probes `/etc/cached/config.yaml` when `-c/--config` is omitted. Moving the default to `./config.yaml` keeps a deployment's config in the working directory / repo root and aligns with the repo-root `config.yaml` already ignored by `.gitignore` (`/config.yaml`). The change must be consistent across runtime code, current docs, examples, and deployment manifests; historical planning records keep their original snapshot and gain an appended note.

## Approach

- Change `config.DefaultPath` in `internal/infra/config/config.go` from `"/etc/cached/config.yaml"` to `"./config.yaml"`. Update its doc comment to note relative paths resolve against the process working directory. The flag help text in `cmd/cached/main.go` is interpolated from `config.DefaultPath`, so it follows automatically.
- Update current, authoritative references in `README.md`, `config.example.yaml`, and `deploy/docker-compose.yml` directly to the new path.
- Keep the explicit `--config` command in `deploy/docker-compose.yml`: mount `./config.yaml` at `/config.yaml:ro` and run `command: ["--config", "/config.yaml"]` (no default-path reliance in the container).
- Preserve `Load` semantics: empty path probes `DefaultPath`; absent file falls back to flags/defaults.
- Leave historical snapshots in `plans/init.md` and `.scratch/cached/issues/02-config-foundation.md` unmodified and append a short update note to each explaining the new default.

## Files to modify

- `internal/infra/config/config.go` — `DefaultPath = "./config.yaml"`, doc comment.
- `README.md` — Quickstart path/Comment, `--config` validation and run examples, and the sentence describing the default (note relative-to-cwd resolution).
- `config.example.yaml` — header commands and default-path note (`cp config.example.yaml config.yaml`, run with default / `--config ./config.yaml`).
- `deploy/docker-compose.yml` — `command: ["--config", "/config.yaml"]`, volume `./config.yaml:/config.yaml:ro`, adjust nearby comment wording that mentions `/etc/cached` context.
- `cmd/cached/main_test.go` — update stale comment referencing the host's real `/etc/cached/config.yaml`; the `TestMain` guard behavior stays the same.
- `plans/init.md` — append a note that the default config path is now `./config.yaml`; original references left as historical snapshot.
- `.scratch/cached/issues/02-config-foundation.md` — append a `Comments` bullet noting the default path changed to `./config.yaml`; original bullet left intact.

## Reuse

- `config.DefaultPath` (`internal/infra/config/config.go`) remains the single source of truth; `cmd/cached/main.go` help text already interpolates it.
- Existing test isolation via `withDefaultPath` (`internal/infra/config/config_test.go`) and `TestMain` (`cmd/cached/main_test.go`) already redirects the probed path; no test logic changes required.
- `.gitignore` already ignores `/config.yaml` at the repo root, so no ignore change is needed.

## Steps

- [x] Set `DefaultPath = "./config.yaml"` and update its comment.
- [x] Update README Quickstart and default-path description to `./config.yaml` (mention cwd-relative resolution).
- [x] Update `config.example.yaml` header comments and default-path note.
- [x] Update `deploy/docker-compose.yml`: explicit `--config /config.yaml`, mount `./config.yaml:/config.yaml:ro`.
- [x] Update stale `/etc/cached` comment in `cmd/cached/main_test.go`.
- [x] Append update notes to `plans/init.md` and `.scratch/cached/issues/02-config-foundation.md` (no direct edits to their historical references).

## Verification

- `go test ./...` passes.
- `grep -rn "/etc/cached" --exclude-dir=.git .` returns only the intentionally preserved historical references in `plans/init.md` and `.scratch/cached/issues/02-config-foundation.md` (each accompanied by the appended update note).
- Smoke test from a temp dir containing `config.yaml`: `bin/cached --check-config` with no `--config` loads the file; after removing it, flags/defaults still apply.
- `bin/cached --help` shows the default `./config.yaml`.
