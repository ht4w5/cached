#!/usr/bin/env bash
# e2e.sh — operator-runnable end-to-end smoke test for cached (ticket
# 11, PLAN "Verification"). Builds the real binary and drives it with
# curl through the full decision lifecycle:
#
#   phase 1 (autoindex json): the committed nginx-golden fixture repo,
#     the root and empty/ listings byte-compared against the golden
#     captures, the directory 301, dotfile serving, and the 404.
#
#   phase 2 (autoindex html + rules + admin): MISS→HIT→(modify)→STALE→HIT,
#     a Range slice, If-Modified-Since → 304, html listing shape and
#     names, the three rule spot-checks (`cache: never` → BYPASS every
#     time, `cache: always` pinning an over-cutoff file, `revalidate:
#     never` skipping the stat — observable as HIT with the old bytes
#     after the origin changed), the admin API (entries, stats,
#     refresh `refreshed` + `not_cached` no-ops, flush → next GET
#     MISS), and the /metrics exposition (latency histogram by
#     decision, per-shard gauges, zero drift and integrity failures).
#
# Exits non-zero on any failed check and prints a PASS/FAIL summary.
# Usage: scripts/e2e.sh   (env overrides: E2E_BASE_PORT, default 27460)

set -u

REPO=$(cd "$(dirname "$0")/.." && pwd)
GOLDEN="$REPO/internal/infra/httpapi/testdata/autoindex"

BASE_PORT=${E2E_BASE_PORT:-27460}
MAIN1=$((BASE_PORT))     # phase 1 serving listener
MAIN2=$((BASE_PORT + 1)) # phase 2 serving listener
ADMIN2=$((BASE_PORT + 2)) # phase 2 admin listener
URL1="http://127.0.0.1:$MAIN1"
URL2="http://127.0.0.1:$MAIN2"
ADMIN="http://127.0.0.1:$ADMIN2"

PASS=0
FAIL=0
TMP=""
SRV1_PID=""
SRV2_PID=""

cleanup() {
  [ -n "$SRV1_PID" ] && kill "$SRV1_PID" 2>/dev/null
  [ -n "$SRV2_PID" ] && kill "$SRV2_PID" 2>/dev/null
  [ -n "$TMP" ] && rm -rf "$TMP"
}
trap cleanup EXIT

ok()  { PASS=$((PASS + 1)); printf '  ok   %s\n' "$1"; }
bad() { FAIL=$((FAIL + 1)); printf '  FAIL %s\n' "$1"; }
hdr() { printf '\n== %s ==\n' "$1"; }

# expect_eq DESC GOT WANT
expect_eq() {
  if [ "$2" = "$3" ]; then
    ok "$1"
  else
    bad "$1 — got '$2', want '$3'"
  fi
}

# expect_contains DESC HAYSTACK NEEDLE
expect_contains() {
  case "$2" in
  *"$3"*) ok "$1" ;;
  *) bad "$1 — '$3' not found" ;;
  esac
}

# cached_status URL [curl args...] — the Cached-Status header value.
cached_status() {
  local url="$1"
  shift
  curl -s -D - -o /dev/null "$@" "$url" |
    awk 'tolower($1) == "cached-status:" {print $2}' |
    tr -d '\r'
}

status_of() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
body_of() { curl -s "$@"; }

# wait_ready URL LABEL LOG — poll until the endpoint answers 200.
wait_ready() {
  local i
  for i in $(seq 1 100); do
    [ "$(status_of "$1")" = "200" ] && return 0
    sleep 0.1
  done
  echo "--- $3 (tail) ---" >&2
  tail -20 "$3" >&2
  return 1
}

# apply_golden_mtimes ROOT — the fixture mtime table from the golden
# README; the captures are only byte-exact with these applied.
apply_golden_mtimes() {
  local r="$1"
  touch -d '2024-01-02T03:04:05Z' "$r/Zebra.txt"
  touch -d '2024-01-02T03:04:06Z' "$r/apple.txt"
  touch -d '2024-01-02T03:04:07Z' "$r/.mirror-secret"
  touch -d '2024-01-05T06:07:08Z' "$r/pool/hello_1.0.deb"
  touch -d '2024-01-06T07:08:09Z' "$r/dists/stable/Release"
  touch -d '2024-03-04T05:06:07Z' "$r/dists"
  touch -d '2024-03-07T08:09:10Z' "$r/dists/stable"
  touch -d '2024-03-06T07:08:09Z' "$r/pool"
  touch -d '2024-03-08T09:10:11Z' "$r/empty"
}

TMP=$(mktemp -d)
BIN="$TMP/cached"

printf 'building cached\n'
if ! (cd "$REPO" && go build -o "$BIN" ./cmd/cached); then
  echo "build failed" >&2
  exit 1
fi

# ------------------------------------------------------------------
# Phase 1: autoindex json, byte-compatible with the nginx goldens.
# ------------------------------------------------------------------
hdr "phase 1: autoindex json vs committed nginx goldens"

ROOT1="$TMP/root-json"
cp -a "$GOLDEN/repo/." "$ROOT1/"
apply_golden_mtimes "$ROOT1"

cat >"$TMP/phase1.yaml" <<EOF
server:
  listen: "127.0.0.1:$MAIN1"
  root: "$ROOT1"
autoindex:
  mode: json
log:
  level: info
EOF

"$BIN" -c "$TMP/phase1.yaml" >"$TMP/phase1.log" 2>&1 &
SRV1_PID=$!
if ! wait_ready "$URL1/" "phase 1" "$TMP/phase1.log"; then
  bad "phase 1 server never became ready"
  exit 1
fi
ok "server up on $URL1"

# The root listing, byte-compared against the committed capture.
body_of "$URL1/" >"$TMP/root.json"
if cmp -s "$TMP/root.json" "$GOLDEN/root-golden.json"; then
  ok "root listing byte-matches root-golden.json"
else
  bad "root listing differs from root-golden.json"
  diff "$GOLDEN/root-golden.json" "$TMP/root.json" | head -10
fi

# The empty directory's listing, byte-compared.
body_of "$URL1/empty/" >"$TMP/empty.json"
if cmp -s "$TMP/empty.json" "$GOLDEN/empty-golden.json"; then
  ok "empty/ listing byte-matches empty-golden.json"
else
  bad "empty/ listing differs from empty-golden.json"
fi

# The slash-less directory 301s to the slash form, nginx-style.
expect_eq "GET /dists redirects 301" \
  "$(status_of "$URL1/dists")" "301"
expect_contains "GET /dists Location is /dists/" \
  "$(curl -s -D - -o /dev/null "$URL1/dists" | awk 'tolower($1)=="location:" {print $2}' | tr -d '\r')" "/dists/"

# Dotfiles are hidden from listings but served on direct GET.
expect_eq "dotfile served on direct GET (200)" \
  "$(status_of "$URL1/.mirror-secret")" "200"
case "$(body_of "$URL1/")" in
*mirror-secret*) bad "json root listing leaks the dotfile" ;;
*) ok "json root listing hides the dotfile" ;;
esac

# Missing paths 404.
expect_eq "GET /nope is 404" "$(status_of "$URL1/nope")" "404"

kill "$SRV1_PID" 2>/dev/null
wait "$SRV1_PID" 2>/dev/null
rc=$?
SRV1_PID=""
expect_eq "phase 1 server exits 0 on SIGTERM" "$rc" "0"

# ------------------------------------------------------------------
# Phase 2: autoindex html, rules, freshness, admin, metrics.
# ------------------------------------------------------------------
hdr "phase 2: lifecycle, rules, admin, metrics"

ROOT2="$TMP/root-html"
cp -a "$GOLDEN/repo/." "$ROOT2/"
apply_golden_mtimes "$ROOT2"

# E2E extras under /e2e/ (fixed mtimes so revalidation is decisive).
mkdir -p "$ROOT2/e2e/mutate" "$ROOT2/e2e/never" "$ROOT2/e2e/pinned" "$ROOT2/e2e/frozen"
printf 'alpha' >"$ROOT2/e2e/mutate/a.txt"
touch -d '2025-06-01T00:00:00Z' "$ROOT2/e2e/mutate/a.txt"
printf 'never-streamed' >"$ROOT2/e2e/never/x.txt"
printf 'frozen-bytes' >"$ROOT2/e2e/frozen/x.txt"
touch -d '2025-06-01T00:00:00Z' "$ROOT2/e2e/frozen/x.txt"
# 400KiB of deterministic bytes for the Range slice: under the 512KiB
# admission cutoff and the 1MiB sync-fill cutoff, so it caches and the
# slice is served from RAM.
dd if=/dev/zero bs=409600 count=1 2>/dev/null | tr '\0' 'R' >"$ROOT2/e2e/range.bin"
# 1.5MiB pinned file: over the 512KiB cutoff (proving cache: always),
# over the 1MiB sync cutoff (async fill), under the 2MiB shard quota.
dd if=/dev/zero bs=1572864 count=1 2>/dev/null | tr '\0' 'P' >"$ROOT2/e2e/pinned/big.bin"
printf 'frozen-bytes' >"$TMP/frozen-original.txt"

cat >"$TMP/phase2.yaml" <<EOF
server:
  listen: "127.0.0.1:$MAIN2"
  root: "$ROOT2"
admin:
  listen: "127.0.0.1:$ADMIN2"
autoindex:
  mode: html
cache:
  max_size: 64MiB
  max_entry_size: 512KiB
  sync_fill_max: 1MiB
  reconcile_interval: 1s
  integrity_check: true
  integrity_interval: 2s
rules:
  - match:
      path_prefix: /e2e/never/
    cache: never
  - match:
      path_prefix: /e2e/pinned/
    cache: always
  - match:
      path_prefix: /e2e/frozen/
    revalidate: never
log:
  level: info
EOF

"$BIN" -c "$TMP/phase2.yaml" >"$TMP/phase2.log" 2>&1 &
SRV2_PID=$!
if ! wait_ready "$ADMIN/healthz" "phase 2" "$TMP/phase2.log"; then
  bad "phase 2 server never became ready"
  exit 1
fi
ok "server up on $URL2 (admin $ADMIN)"

# --- MISS → HIT ---
expect_eq "first GET /e2e/mutate/a.txt is MISS" \
  "$(cached_status "$URL2/e2e/mutate/a.txt")" "MISS"
expect_eq "second GET is HIT" \
  "$(cached_status "$URL2/e2e/mutate/a.txt")" "HIT"

# --- modify → STALE → HIT ---
printf 'beta' >>"$ROOT2/e2e/mutate/a.txt"
touch -d '2025-06-02T00:00:00Z' "$ROOT2/e2e/mutate/a.txt"
curl -s -D "$TMP/stale-hdrs" -o "$TMP/stale-body" "$URL2/e2e/mutate/a.txt"
expect_eq "GET after origin change is STALE" \
  "$(awk 'tolower($1)=="cached-status:" {print $2}' "$TMP/stale-hdrs" | tr -d '\r')" "STALE"
if cmp -s "$TMP/stale-body" "$ROOT2/e2e/mutate/a.txt"; then
  ok "STALE body is the fresh origin content"
else
  bad "STALE body differs from the origin file"
fi
expect_eq "GET after the STALE refill is HIT" \
  "$(cached_status "$URL2/e2e/mutate/a.txt")" "HIT"

# --- Range (served from the cached entry) ---
expect_eq "first GET /e2e/range.bin is MISS" \
  "$(cached_status "$URL2/e2e/range.bin")" "MISS"
expect_eq "second GET /e2e/range.bin is HIT" \
  "$(cached_status "$URL2/e2e/range.bin")" "HIT"
curl -s -r 100-199 -D "$TMP/range-hdrs" -o "$TMP/range-body" "$URL2/e2e/range.bin"
expect_eq "Range bytes=100-199 answers 206" \
  "$(awk 'NR==1 {print $2}' "$TMP/range-hdrs")" "206"
expect_contains "Content-Range names the slice" \
  "$(tr -d '\r' <"$TMP/range-hdrs")" "Content-Range: bytes 100-199/409600"
dd if="$ROOT2/e2e/range.bin" bs=1 skip=100 count=100 2>/dev/null >"$TMP/range-want"
if cmp -s "$TMP/range-body" "$TMP/range-want"; then
  ok "Range slice bytes match the origin slice"
else
  bad "Range slice bytes differ from the origin slice"
fi

# --- If-Modified-Since → 304 ---
LM=$(curl -s -D - -o /dev/null "$URL2/e2e/range.bin" |
  awk 'tolower($1)=="last-modified:" {print substr($0, index($0,$2))}' | tr -d '\r')
expect_eq "If-Modified-Since with the served mtime is 304" \
  "$(status_of "$URL2/e2e/range.bin" -H "If-Modified-Since: $LM")" "304"

# --- autoindex html: shape and names ---
ROOTLIST=$(body_of "$URL2/")
expect_contains "html root listing has the h1" "$ROOTLIST" "<h1>Index of /</h1>"
expect_contains "html root listing opens with ../" "$ROOTLIST" '<a href="../">../</a>'
expect_contains "html root listing links Zebra.txt" "$ROOTLIST" '>Zebra.txt</a>'
expect_contains "html root listing links dists/" "$ROOTLIST" '>dists/</a>'
expect_contains "html root listing links e2e/" "$ROOTLIST" '>e2e/</a>'
case "$ROOTLIST" in
*'<style'*) bad "html root listing carries CSS" ;;
*) ok "html root listing has no CSS" ;;
esac
case "$ROOTLIST" in
*mirror-secret*) bad "html root listing leaks the dotfile" ;;
*) ok "html root listing hides the dotfile" ;;
esac
E2ELIST=$(body_of "$URL2/e2e/")
expect_contains "/e2e/ listing opens with ../" "$E2ELIST" '<a href="../">../</a>'
expect_contains "/e2e/ listing links pinned/" "$E2ELIST" '>pinned/</a>'
expect_contains "/e2e/ listing links range.bin" "$E2ELIST" '>range.bin</a>'

# --- rule spot-checks ---
hdr "rule spot-checks"
expect_eq "cache: never GET is BYPASS" \
  "$(cached_status "$URL2/e2e/never/x.txt")" "BYPASS"
expect_eq "cache: never GET is BYPASS again (never stored)" \
  "$(cached_status "$URL2/e2e/never/x.txt")" "BYPASS"

# cache: always pins an over-cutoff file: async fill, then HIT.
expect_eq "cache: always first GET (async fill) is BYPASS" \
  "$(cached_status "$URL2/e2e/pinned/big.bin")" "BYPASS"
PINNED=""
for i in $(seq 1 100); do
  st=$(cached_status "$URL2/e2e/pinned/big.bin")
  if [ "$st" = "HIT" ]; then PINNED="HIT"; break; fi
  sleep 0.05
done
expect_eq "cache: always entry served from RAM after the background fill" "$PINNED" "HIT"
expect_contains "pinned entry over the cutoff is in /api/entries" \
  "$(body_of "$ADMIN/api/entries?sort=size&limit=10")" "pinned/big.bin"

# revalidate: never skips the stat: modify the origin under the rule
# and the hit still serves the old bytes, unstaled.
expect_eq "frozen file first GET is MISS" \
  "$(cached_status "$URL2/e2e/frozen/x.txt")" "MISS"
expect_eq "frozen file second GET is HIT" \
  "$(cached_status "$URL2/e2e/frozen/x.txt")" "HIT"
printf 'mutated' >>"$ROOT2/e2e/frozen/x.txt"
touch -d '2025-06-03T00:00:00Z' "$ROOT2/e2e/frozen/x.txt"
expect_eq "after the origin changed, revalidate: never still says HIT" \
  "$(cached_status "$URL2/e2e/frozen/x.txt")" "HIT"
body_of "$URL2/e2e/frozen/x.txt" >"$TMP/frozen-body"
if cmp -s "$TMP/frozen-body" "$TMP/frozen-original.txt"; then
  ok "revalidate: never served the stored (old) bytes — no stat happened"
else
  bad "revalidate: never served changed bytes — the stat ran anyway"
fi

# --- admin API ---
hdr "admin API"
ENTRIES=$(status_of "$ADMIN/api/entries")
expect_eq "GET /api/entries is 200" "$ENTRIES" "200"
expect_contains "/api/entries answers a JSON array" \
  "$(body_of "$ADMIN/api/entries")" '"entries"'
STATS=$(body_of "$ADMIN/api/stats")
expect_contains "/api/stats reports hit_ratio" "$STATS" '"hit_ratio"'
expect_contains "/api/stats reports accounted_bytes" "$STATS" '"accounted_bytes"'
expect_contains "/api/stats reports the latency summary" "$STATS" '"latency"'

expect_contains "refresh of a cached unchanged path: refreshed" \
  "$(body_of -X POST "$ADMIN/api/refresh?path=/e2e/mutate/a.txt")" '"status": "refreshed"'
expect_contains "refresh of a cache: never path: not_cached no-op" \
  "$(body_of -X POST "$ADMIN/api/refresh?path=/e2e/never/x.txt")" '"status": "not_cached"'
expect_contains "refresh of an uncached path: not_cached no-op" \
  "$(body_of -X POST "$ADMIN/api/refresh?path=/e2e/nope.bin")" '"status": "not_cached"'

expect_contains "POST /api/flush answers flushed" \
  "$(body_of -X POST "$ADMIN/api/flush")" '"flushed": true'
expect_eq "after flush, the cached path serves MISS again" \
  "$(cached_status "$URL2/e2e/mutate/a.txt")" "MISS"
body_of "$URL2/e2e/mutate/a.txt" >"$TMP/flush-body"
if cmp -s "$TMP/flush-body" "$ROOT2/e2e/mutate/a.txt"; then
  ok "post-flush MISS still serves the correct origin bytes"
else
  bad "post-flush MISS served wrong bytes"
fi

# --- /metrics exposition ---
hdr "/metrics"
METRICS=$(body_of "$ADMIN/metrics")
expect_contains "latency histogram bucket for hits" \
  "$METRICS" 'cached_request_duration_seconds_bucket{decision="hit"'
expect_contains "latency histogram count for hits" \
  "$METRICS" 'cached_request_duration_seconds_count{decision="hit"'
expect_contains "per-shard accounted gauge" \
  "$METRICS" 'cached_shard_accounted_bytes{shard="0"}'
expect_contains "per-shard reserved gauge (last shard)" \
  "$METRICS" 'cached_shard_reserved_bytes{shard="31"}'
expect_contains "accounting drift stayed zero" \
  "$METRICS" 'cached_reconcile_drift_total 0'
expect_contains "integrity failures stayed zero" \
  "$METRICS" 'cached_integrity_failures_total 0'
expect_contains "never-bypass rule decisions counted" \
  "$METRICS" 'cached_rule_decisions_total{kind="never_bypass"}'

# Graceful shutdown ends the process cleanly.
kill "$SRV2_PID" 2>/dev/null
wait "$SRV2_PID" 2>/dev/null
rc=$?
SRV2_PID=""
expect_eq "server exits 0 on SIGTERM" "$rc" "0"

printf '\n'
printf 'E2E: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
