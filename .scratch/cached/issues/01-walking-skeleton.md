# 01: Walking skeleton — origin streaming server

**What to build:** Run `cached` pointing at a repository directory and a listen address (TCP or Unix
socket); it serves the tree well enough for nginx to sit in front immediately. Files stream from disk with
correct download semantics (Range, conditional GETs, HEAD), the listener speaks h2c (prior knowledge) and
HTTP/1.1 on one socket, the origin cannot be escaped, and shutdown/restart are operator-safe. CLI flags
drive everything in this slice (YAML arrives in 02).

**Blocked by:** None (can start immediately).

**Status:** resolved

- [x] `cached -r <repo> -l 127.0.0.1:8080` serves files: plain GET, `Range: bytes=0-99`, `If-Modified-Since` → 304, and HEAD all behave correctly; responses carry `Last-Modified`, `ETag` (size-mtime), `Accept-Ranges`
- [x] h2c (prior knowledge) and HTTP/1.1 are both answered on the same listener, using native `net/http` protocol selection (the deprecated `golang.org/x/net/http2/h2c` wrapper is not used)
- [x] Unix listen (`unix:/run/cached/cached.sock`) works: a stale socket file is unlinked before bind, and the configured socket mode (default 0660) is applied after listen
- [x] `..` traversal, absolute-path, and symlink-escape requests get 404 — origin confinement by construction (`os.Root`)
- [x] SIGTERM/SIGINT: stop accepting, drain active downloads within a bounded deadline, exit 0 (no hang on slow transfers)
- [x] zerolog JSON logging honors `--log-level` / `--log-format` (console option)
- [x] `-v/--version` prints the version; unknown flags fail startup
- [x] Directory requests 404 in this slice (autoindex arrives in 08)

## Comments

- 2026-12-22 (ticket 01 implementation): walking skeleton complete on branch `ticket/01-walking-skeleton`. Package layout per PLAN: `cmd/cached` (pflag + signals + composition), `internal/domain` (`FileSource`/`File`/`FileStat`), `internal/app` (`FileServer` use case + `Run` lifecycle over a `Server` port), `internal/infra/{fsorigin,httpapi,logging}`.
- Deviation from PLAN worth knowing: the composition root lives in `cmd/cached.run(...)` rather than `internal/app`, because `httpapi` imports `app.FileServer` (adapter → use case, the PLAN's stated direction) while `app.Run` needs no import of `httpapi` — the lifecycle drives any listener satisfying the small `Server` port. Merging the composition into `app` would create an import cycle.
- `os.Root` confinement detail: `sub/../file.bin` (dot-dot that re-enters the root) resolves and serves, matching nginx's normalize-then-serve; only actual escapes (absolute names, `..` above root, symlink out) are rejected with 404. Escape errors carry an unexported stdlib sentinel, so `fsorigin` captures the singleton once by probing and classifies it as `fs.ErrNotExist`.
- h2c server bits must include both `HTTP1` and `UnencryptedHTTP2` (`SetUnencryptedHTTP2(true)` alone stops answering HTTP/1.1); the prior-knowledge client is the inverse (UnencryptedHTTP2 without HTTP1). Verified against the Go 1.27.4 source and a live curl `--http2-prior-knowledge` smoke test.

## Answer

Walking skeleton merged to the integration branch `spec/cached` in merge commit `ff62e04` ("merge: ticket 01 — walking skeleton"). All checklist items done TDD-first (7 commits on `ticket/01-walking-skeleton`); `go build`, `go vet`, `go test -race ./...` green at the merge. Implementation notes (composition-root placement, `os.Root` sentinel capture, h2c protocol bits) recorded under `## Comments` above and in the ticket commits. Follow-up noted for later: a second `cached` instance currently steals a live Unix socket path (only stale sockets are unlinked).
