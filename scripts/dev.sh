#!/usr/bin/env bash
# dev.sh — build, seed, validate, and run a foreground `cached` instance
# on loopback TCP with a fixture/config that exercises most features.
#
# Usage: scripts/dev.sh
# Env overrides:
#   DEV_SERVER_ADDR   loopback host:port for serving (default 127.0.0.1:8080)
#   DEV_ADMIN_ADDR    loopback host:port for admin   (default 127.0.0.1:9090)
#   DEV_AUTOINDEX     html | json | off              (default html)
#
# Every run rebuilds bin/cached with `make build`, regenerates .dev/root and
# .dev/config.yaml from scratch, validates the config, prints a cheat sheet,
# then execs the server in the foreground (logs on stderr, Ctrl-C to stop).

set -euo pipefail

REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
STATE="$REPO/.dev"
ROOT="$STATE/root"
CONFIG="$STATE/config.yaml"
BIN="$REPO/bin/cached"

SERVER_ADDR=${DEV_SERVER_ADDR:-127.0.0.1:8080}
ADMIN_ADDR=${DEV_ADMIN_ADDR:-127.0.0.1:9090}
AUTOINDEX_MODE=${DEV_AUTOINDEX:-html}

die() {
  printf 'dev.sh: %s\n' "$*" >&2
  exit 1
}

validate_loopback() {
  local name=$1 addr=$2 port
  if [[ ! $addr =~ ^(127\.0\.0\.1|localhost|\[::1\]):([0-9]{1,5})$ ]]; then
    die "$name must be a loopback host:port (127.0.0.1:PORT, localhost:PORT, or [::1]:PORT), got '$addr'"
  fi
  port=${BASH_REMATCH[2]}
  if (( 10#$port < 1 || 10#$port > 65535 )); then
    die "$name port out of range in '$addr'"
  fi
}

validate_loopback DEV_SERVER_ADDR "$SERVER_ADDR"
validate_loopback DEV_ADMIN_ADDR "$ADMIN_ADDR"
[ "$SERVER_ADDR" != "$ADMIN_ADDR" ] || die "serving and admin addresses must differ (both '$SERVER_ADDR')"

case "$AUTOINDEX_MODE" in
html | json | off) ;;
*) die "DEV_AUTOINDEX must be html, json, or off, got '$AUTOINDEX_MODE'" ;;
esac

# YAML single-quoted scalar: double any embedded single quote.
yaml_sq() {
  local s=$1
  s=${s//\'/\'\'}
  printf "'%s'" "$s"
}

ROOT_YAML=$(yaml_sq "$ROOT")
SERVER_YAML=$(yaml_sq "$SERVER_ADDR")
ADMIN_YAML=$(yaml_sq "$ADMIN_ADDR")
SERVE_URL="http://$SERVER_ADDR"
ADMIN_URL="http://$ADMIN_ADDR"

# ---------------------------------------------------------------------------
# Build (always)
# ---------------------------------------------------------------------------
printf '==> building %s\n' "$BIN"
make -C "$REPO" build >/dev/null
[ -x "$BIN" ] || die "build did not produce executable $BIN"

# ---------------------------------------------------------------------------
# Regenerate the deterministic origin tree
# ---------------------------------------------------------------------------
printf '==> generating fixture in %s\n' "$ROOT"
rm -rf "$ROOT"
mkdir -p \
  "$ROOT/repo/dists/stable/main/binary-amd64" \
  "$ROOT/repo/nested/child" \
  "$ROOT/empty" \
  "$ROOT/mutable" \
  "$ROOT/packages" \
  "$ROOT/large" \
  "$ROOT/sync" \
  "$ROOT/pinned" \
  "$ROOT/oversized" \
  "$ROOT/stream/keep" \
  "$ROOT/immutable" \
  "$ROOT/window" \
  "$ROOT/suffix" \
  "$ROOT/regex" \
  "$ROOT/glob/nested" \
  "$ROOT/sizes" \
  "$ROOT/frozen" \
  "$ROOT/tail"

# Tiny hot metadata and listing/traversal material.
printf 'Origin: cached local dev fixture\nSuite: stable\nCodename: dev\n' \
  >"$ROOT/repo/dists/stable/Release"
printf '%s\n' '-----BEGIN PGP SIGNED MESSAGE-----' 'Hash: SHA256' \
  >"$ROOT/repo/dists/stable/InRelease"
printf 'fixture Packages.xz placeholder\n' \
  >"$ROOT/repo/dists/stable/main/binary-amd64/Packages.xz"
printf 'dotfile: served on direct GET, hidden from listings\n' >"$ROOT/repo/.hidden"
printf 'nested file\n' >"$ROOT/repo/nested/child/note.txt"
printf 'alpha\n' >"$ROOT/mutable/data.txt"

# 256KiB package files for MISS/HIT, Range, and conditional requests.
truncate -s 262144 "$ROOT/packages/hello_1.0.deb"
truncate -s 262144 "$ROOT/packages/libfoo_2.0.deb"
truncate -s 262144 "$ROOT/packages/bar_3.1.deb"

# Fill-mode, rule, and cap cases.
truncate -s 1048576 "$ROOT/large/archive.bin"   # >512KiB sync cutoff; rule fill: async
truncate -s 1048576 "$ROOT/sync/cached.bin"     # rule cache: always + fill: sync
truncate -s 3145728 "$ROOT/pinned/disk.bin"     # >2MiB max entry, fits 4MiB shard
truncate -s 41943040 "$ROOT/oversized/huge.iso" # 40MiB > 32MiB hard cap
truncate -s 262144 "$ROOT/stream/payload.bin"   # rule cache: never
printf 'exact-match exception under /stream/\n' >"$ROOT/stream/keep/keep.txt"
truncate -s 262144 "$ROOT/immutable/fixed.bin"  # rule revalidate: never
truncate -s 262144 "$ROOT/window/watched.txt"   # rule revalidate: 5s

# Matcher demos.
printf 'suffix matcher demo\n' >"$ROOT/suffix/demo.never"
printf 'regex matcher demo\n' >"$ROOT/regex/item.never"
printf 'glob matcher demo (top-level .never)\n' >"$ROOT/glob/skip.never"
printf 'glob does not cross slash, so this caches normally\n' >"$ROOT/glob/nested/keep.never"
truncate -s 1572864 "$ROOT/sizes/big.bin"       # >1MiB: size_above rule -> cache never
truncate -s 32768 "$ROOT/sizes/small.txt"       # <64KiB: size_below rule -> revalidate never

# Frozen directory listing (path_type: dir + revalidate: never).
printf 'frozen listing seed\n' >"$ROOT/frozen/inside.txt"

# One-hit tail: 140 x 256KiB (~35MiB), larger than the 32MiB cap.
for i in $(seq -w 0 139); do
  truncate -s 262144 "$ROOT/tail/$i.deb"
done

# Fixed mtimes make stat/revalidation behavior deterministic.
find "$ROOT" -exec touch -d '2025-01-01T00:00:00Z' {} +

# ---------------------------------------------------------------------------
# Write the generated config
# ---------------------------------------------------------------------------
printf '==> writing config %s\n' "$CONFIG"
cat >"$CONFIG" <<EOF
# Generated by scripts/dev.sh — rerun the script to regenerate.
server:
  listen: $SERVER_YAML
  root: $ROOT_YAML

http:
  h2c: true
  read_timeout: 30s
  write_timeout: 0s
  idle_timeout: 120s
  max_header_bytes: 16KiB
  shutdown_timeout: 30s

log:
  level: debug
  format: console

autoindex:
  mode: $AUTOINDEX_MODE

admin:
  listen: $ADMIN_YAML

cache:
  max_size: 32MiB
  max_entry_size: 2MiB
  sync_fill_max: 512KiB
  shards: 8
  revalidate_ttl: 0s
  reconcile_interval: 5s
  integrity_check: true
  integrity_interval: 10s

rules:
  # Exact file first: wins over the /stream/ prefix below (first match wins).
  - match:
      path_exact: /stream/keep/keep.txt
    cache: always
    revalidate: never
    fill: sync
  # Dedicated matcher demos.
  - match:
      path_regex: '^/regex/.*\.never\$'
    cache: never
  - match:
      path_glob: '/glob/*.never'
    cache: never
  - match:
      path_prefix: /suffix/
      path_suffix: .never
      path_type: file
    cache: never
  # Policy/aspect demos.
  - match:
      path_prefix: /stream/
      path_type: file
    cache: never
  - match:
      path_prefix: /immutable/
      path_type: file
    revalidate: never
  - match:
      path_prefix: /window/
      path_type: file
    revalidate: 5s
  - match:
      path_prefix: /large/
      path_type: file
    fill: async
  - match:
      path_prefix: /sync/
      path_type: file
    cache: always
    fill: sync
  - match:
      path_prefix: /pinned/
      path_type: file
    cache: always
  - match:
      path_prefix: /oversized/
      path_type: file
    cache: always
  # Size matchers combined with the /sizes/ prefix (conditions AND together).
  - match:
      path_prefix: /sizes/
      path_type: file
      size_above: 1MiB
    cache: never
  - match:
      path_prefix: /sizes/
      path_type: file
      size_below: 64KiB
    revalidate: never
  # Directory listings are matched as path_type: dir.
  - match:
      path_prefix: /frozen/
      path_type: dir
    revalidate: never
EOF

# ---------------------------------------------------------------------------
# Validate before serving
# ---------------------------------------------------------------------------
printf '==> validating config\n'
"$BIN" --check-config --config "$CONFIG"

# ---------------------------------------------------------------------------
# Cheat sheet, then foreground exec
# ---------------------------------------------------------------------------
cat <<EOF

cached local dev instance
  origin : $ROOT
  config : $CONFIG
  serve  : $SERVE_URL  (h2c + HTTP/1.1)
  admin  : $ADMIN_URL  (loopback only, no auth)
  logs   : stderr (console, debug)

Shell shortcuts used below:
EOF
printf '  U=%q\n' "$SERVE_URL"
printf '  A=%q\n' "$ADMIN_URL"
printf '  R=%q\n' "$ROOT"
cat <<'CHEAT'

--- serving basics ---
curl -si "$U/" | head -20                         # html listing
curl -si "$U/repo/dists" | head -8                # 301 -> /repo/dists/
curl -si "$U/repo/.hidden" | head -8              # dotfile served directly
curl -si "$U/does-not-exist" | head -8            # 404
curl -sD - -o /dev/null "$U/mutable/data.txt" | grep -i cached-status  # MISS
curl -sD - -o /dev/null "$U/mutable/data.txt" | grep -i cached-status  # HIT
curl -s --http2-prior-knowledge -D - -o /dev/null "$U/mutable/data.txt" | head -3  # h2c

--- freshness: STALE vs revalidate: never / 5s ---
printf 'beta\n' >>"$R/mutable/data.txt"           # change size+mtime
curl -sD - "$U/mutable/data.txt" | grep -i cached-status  # STALE, body is fresh
curl -sD - -o /dev/null "$U/immutable/fixed.bin" | grep -i cached-status  # MISS
printf 'changed\n' >>"$R/immutable/fixed.bin"
curl -sD - -o /dev/null "$U/immutable/fixed.bin" | grep -i cached-status  # HIT old bytes (never revalidates)
curl -s -o /dev/null "$U/window/watched.txt"      # prime
printf 'changed\n' >>"$R/window/watched.txt"
curl -sD - -o /dev/null "$U/window/watched.txt" | grep -i cached-status  # HIT (within 5s)
sleep 6
curl -sD - -o /dev/null "$U/window/watched.txt" | grep -i cached-status  # STALE after window

--- Range and conditional requests ---
curl -s -o /dev/null "$U/packages/hello_1.0.deb"  # prime cache
curl -sD - -o /dev/null -r 100-199 "$U/packages/hello_1.0.deb" | head -8  # 206
LM=$(curl -sD - -o /dev/null "$U/packages/hello_1.0.deb" | awk 'tolower($1)=="last-modified:" {print substr($0, index($0,$2))}' | tr -d '\r')
curl -s -o /dev/null -w '%{http_code}\n' -H "If-Modified-Since: $LM" "$U/packages/hello_1.0.deb"  # 304

--- fill modes and cache rules ---
curl -sD - -o /dev/null "$U/large/archive.bin" | grep -i cached-status   # BYPASS (async loader starts)
sleep 1
curl -sD - -o /dev/null "$U/large/archive.bin" | grep -i cached-status   # HIT
curl -sD - -o /dev/null "$U/sync/cached.bin" | grep -i cached-status     # MISS (rule fill: sync waits)
curl -sD - -o /dev/null "$U/pinned/disk.bin" | grep -i cached-status     # BYPASS (async, cache: always)
sleep 1
curl -sD - -o /dev/null "$U/pinned/disk.bin" | grep -i cached-status     # HIT (over max_entry_size, fits shard)
curl -sD - -o /dev/null "$U/oversized/huge.iso" | grep -i cached-status  # BYPASS (hard cap refusal)
curl -sD - -o /dev/null "$U/stream/payload.bin" | grep -i cached-status  # BYPASS (cache: never)
curl -sD - -o /dev/null "$U/stream/payload.bin" | grep -i cached-status  # BYPASS always
curl -sD - -o /dev/null "$U/stream/keep/keep.txt" | grep -i cached-status # MISS (exact rule wins)
curl -sD - -o /dev/null "$U/stream/keep/keep.txt" | grep -i cached-status # HIT

--- matcher demos ---
curl -sD - -o /dev/null "$U/suffix/demo.never" | grep -i cached-status   # BYPASS (prefix+suffix)
curl -sD - -o /dev/null "$U/regex/item.never" | grep -i cached-status    # BYPASS (regex)
curl -sD - -o /dev/null "$U/glob/skip.never" | grep -i cached-status     # BYPASS (glob)
curl -sD - -o /dev/null "$U/glob/nested/keep.never" | grep -i cached-status # MISS (* does not cross /)
curl -sD - -o /dev/null "$U/glob/nested/keep.never" | grep -i cached-status # HIT
curl -sD - -o /dev/null "$U/sizes/big.bin" | grep -i cached-status       # BYPASS (size_above)
curl -s -o /dev/null "$U/sizes/small.txt"        # prime; rule size_below + revalidate: never
printf 'changed\n' >>"$R/sizes/small.txt"
curl -sD - -o /dev/null "$U/sizes/small.txt" | grep -i cached-status     # HIT old bytes

--- frozen directory listing (path_type: dir, revalidate: never) ---
curl -s "$U/frozen/" | grep -E 'inside\.txt|added\.txt'   # only inside.txt
touch "$R/frozen/added.txt"
curl -s "$U/frozen/" | grep -E 'inside\.txt|added\.txt'   # still only inside.txt (listing frozen)
curl -s -o /dev/null -w '%{http_code}\n' "$U/frozen/added.txt"  # 200 direct

--- one-hit tail / eviction workload ---
for i in $(seq -w 0 139); do curl -s -o /dev/null "$U/tail/$i.deb"; done
for i in $(seq -w 0 139); do curl -s -o /dev/null "$U/tail/$i.deb"; done
curl -s "$A/api/entries?sort=recent&limit=10"
curl -s "$A/api/stats"

--- admin API (loopback only, no auth) ---
curl -s "$A/healthz"
curl -s "$A/api/config"
curl -s "$A/api/stats"
curl -s "$A/api/entries?sort=bytes&limit=20"
curl -s "$A/api/entries?sort=hits&limit=20"
curl -s "$A/api/entries?sort=size&limit=20"
curl -s "$A/api/entries?sort=recent&limit=20"
curl -s -X POST "$A/api/refresh?path=/mutable/data.txt"
curl -s -X POST "$A/api/evict?path=/mutable/data.txt"
curl -s -X POST "$A/api/flush"

--- Prometheus metrics ---
curl -s "$A/metrics" | grep -E '^(cached_responses_total|cached_request_duration_seconds_(count|sum)|cached_bytes_served_total|cached_(entries|accounted_bytes|reserved_bytes|evictions_total|fills_total|rule_decisions_total|reconcile_drift_total|integrity_failures_total)|cached_shard_|cached_build_info)'

Config/rules are restart-only; rerunning scripts/dev.sh rebuilds the binary,
regenerates .dev/root and .dev/config.yaml, and starts with an empty cache.
CHEAT

printf '\n==> starting cached (Ctrl-C to stop)\n'
exec "$BIN" --config "$CONFIG"
