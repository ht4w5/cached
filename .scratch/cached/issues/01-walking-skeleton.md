# 01: Walking skeleton — origin streaming server

**What to build:** Run `cached` pointing at a repository directory and a listen address (TCP or Unix
socket); it serves the tree well enough for nginx to sit in front immediately. Files stream from disk with
correct download semantics (Range, conditional GETs, HEAD), the listener speaks h2c (prior knowledge) and
HTTP/1.1 on one socket, the origin cannot be escaped, and shutdown/restart are operator-safe. CLI flags
drive everything in this slice (YAML arrives in 02).

**Blocked by:** None (can start immediately).

**Status:** ready-for-agent

- [ ] `cached -r <repo> -l 127.0.0.1:8080` serves files: plain GET, `Range: bytes=0-99`, `If-Modified-Since` → 304, and HEAD all behave correctly; responses carry `Last-Modified`, `ETag` (size-mtime), `Accept-Ranges`
- [ ] h2c (prior knowledge) and HTTP/1.1 are both answered on the same listener, using native `net/http` protocol selection (the deprecated `golang.org/x/net/http2/h2c` wrapper is not used)
- [ ] Unix listen (`unix:/run/cached/cached.sock`) works: a stale socket file is unlinked before bind, and the configured socket mode (default 0660) is applied after listen
- [ ] `..` traversal, absolute-path, and symlink-escape requests get 404 — origin confinement by construction (`os.Root`)
- [ ] SIGTERM/SIGINT: stop accepting, drain active downloads within a bounded deadline, exit 0 (no hang on slow transfers)
- [ ] zerolog JSON logging honors `--log-level` / `--log-format` (console option)
- [ ] `-v/--version` prints the version; unknown flags fail startup
- [ ] Directory requests 404 in this slice (autoindex arrives in 08)
