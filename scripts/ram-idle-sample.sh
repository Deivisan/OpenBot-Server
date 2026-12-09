#!/bin/bash
# ram-idle-sample — sample the Go host idle RSS/threads vs the Bun baseline.
#
#   scripts/ram-idle-sample.sh [--host-bin PATH] [--interval SECS]
#                              [--samples N] [--settle SECS]
#                              [--target-mb MB] [--keep-tmp]
#   scripts/ram-idle-sample.sh --help
#
# What it does (host-only, no turn, no agent):
#   1. Builds openbot-go-hostd (unless --host-bin is given) and starts it in
#      a fresh tmp runtime dir (OPENBOT_HEADLESS_CONTROL_DIR), so it never
#      touches a live host's control socket.
#   2. Samples RSS (MiB) and threads from /proc/<pid>/status every
#      --interval seconds, from the moment the socket is up, for the settle
#      window plus --samples samples.
#   3. Prints min/mean/max RSS and threads for the settled window, the peak
#      RSS seen since start (boot), and compares with the Bun baseline
#      (host-only settled ~150 MB, boot ~450 MB) and the Go target (<=80 MB).
#   4. Exits 0 when settled max RSS <= target, 1 otherwise. The host it
#      started is always stopped and the tmp dir removed (unless --keep-tmp).
#
# Works on a PC and on the device: only POSIX shell + /proc + awk + curl
# (best effort, for a /v1/metrics cross-check). No jq, no bun, no node.
# On the device, Go may not be installed: pass --host-bin with the
# linux/arm64 artifact from the CI instead of building.
#
# Baseline (docs/go-migration-prompt.md P4, docs/measured.md): Bun host-only
# settled 418–470 MB post-wave2 (budget 500 MB), boot ~500 MB; Go target
# <= 80 MB. P0 measured 8 MB RSS, 8 threads (2026-12-08).
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
GO_DIR="$ROOT/go"

HOST_BIN=""
INTERVAL=5
SAMPLES=12
SETTLE=10
TARGET_MB=80
KEEP_TMP=0
BUN_SETTLED_MB=450
BUN_BOOT_MB=500

usage() { sed -n '2,29p' "$0" | sed 's/^# \{0,1\}//'; }

while [ $# -gt 0 ]; do
  case "$1" in
    --host-bin) shift; HOST_BIN=${1:-} ;;
    --interval) shift; INTERVAL=${1:-} ;;
    --samples) shift; SAMPLES=${1:-} ;;
    --settle) shift; SETTLE=${1:-} ;;
    --target-mb) shift; TARGET_MB=${1:-} ;;
    --keep-tmp) KEEP_TMP=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ram-idle-sample: invalid argument: $1" >&2; usage >&2; exit 2 ;;
  esac
  shift
done

for v in "$INTERVAL" "$SAMPLES" "$SETTLE" "$TARGET_MB"; do
  case "$v" in
    ''|*[!0-9]*) echo "ram-idle-sample: numeric flag expected, got: $v" >&2; exit 2 ;;
  esac
done
[ "$INTERVAL" -ge 1 ] || { echo "ram-idle-sample: --interval must be >= 1" >&2; exit 2; }
[ "$SAMPLES" -ge 1 ] || { echo "ram-idle-sample: --samples must be >= 1" >&2; exit 2; }

RUNTIME=$(mktemp -d "${TMPDIR:-/tmp}/ram-idle-sample.XXXXXX")
HOST_LOG="$RUNTIME/host.log"
HOST_PID=""
cleanup() {
  if [ -n "$HOST_PID" ] && kill -0 "$HOST_PID" 2>/dev/null; then
    kill "$HOST_PID" 2>/dev/null
    for _ in 1 2 3 4 5; do
      kill -0 "$HOST_PID" 2>/dev/null || break
      sleep 1
    done
    if kill -0 "$HOST_PID" 2>/dev/null; then
      kill -9 "$HOST_PID" 2>/dev/null
      wait "$HOST_PID" 2>/dev/null
    fi
  fi
  if [ "$KEEP_TMP" = 0 ]; then
    rm -rf "$RUNTIME"
  else
    echo "ram-idle-sample: tmp runtime kept at $RUNTIME" >&2
  fi
}
trap cleanup EXIT

if [ -z "$HOST_BIN" ]; then
  HOST_BIN="$RUNTIME/openbot-go-hostd"
  (cd "$GO_DIR" && go build -o "$HOST_BIN" ./cmd/openbot-go-hostd) || {
    echo "ram-idle-sample: go build failed" >&2; exit 2
  }
fi
[ -x "$HOST_BIN" ] || { echo "ram-idle-sample: host binary not executable: $HOST_BIN" >&2; exit 2; }

OPENBOT_HEADLESS_CONTROL_DIR="$RUNTIME" \
OPENBOT_HEADLESS_USER_DATA="$RUNTIME/userData" \
OPENBOT_HEADLESS_WORKDIR="$RUNTIME" \
OPENBOT_HEADLESS_VERSION="ram-idle-sample" \
  "$HOST_BIN" >"$HOST_LOG" 2>&1 &
HOST_PID=$!

SOCK="$RUNTIME/control.sock"
tries=0
while [ ! -S "$SOCK" ] && [ "$tries" -lt 30 ]; do
  if ! kill -0 "$HOST_PID" 2>/dev/null; then
    echo "ram-idle-sample: host exited early; log:" >&2
    cat "$HOST_LOG" >&2
    exit 2
  fi
  sleep 0.5
  tries=$((tries + 1))
done
if [ ! -S "$SOCK" ]; then
  echo "ram-idle-sample: control socket never appeared" >&2
  cat "$HOST_LOG" >&2
  exit 2
fi

# read_proc <pid>: prints "rss_kib threads" from /proc/<pid>/status.
read_proc() {
  awk '/^VmRSS:/ {rss=$2} /^Threads:/ {th=$2} END {printf "%s %s\n", rss+0, th+0}' "/proc/$1/status" 2>/dev/null
}

# kib_to_mib <kib>: prints MiB with one decimal.
kib_to_mib() {
  awk -v kib="$1" 'BEGIN {printf "%.1f", kib/1024}'
}

SETTLE_SAMPLES=$(( (SETTLE + INTERVAL - 1) / INTERVAL ))
[ "$SETTLE_SAMPLES" -ge 1 ] || SETTLE_SAMPLES=1
TOTAL_SAMPLES=$(( SETTLE_SAMPLES + SAMPLES ))

rss_min_kib=0 rss_max_kib=0 rss_sum_kib=0 rss_n=0
th_min=0 th_max=0 th_sum=0 th_n=0
peak_kib=0
settled_rss=()
i=0
while [ "$i" -lt "$TOTAL_SAMPLES" ]; do
  [ "$i" -gt 0 ] && sleep "$INTERVAL"
  if ! kill -0 "$HOST_PID" 2>/dev/null; then
    echo "ram-idle-sample: host died during sampling; log:" >&2
    cat "$HOST_LOG" >&2
    exit 2
  fi
  read -r rss_kib threads <<< "$(read_proc "$HOST_PID")"
  case "$rss_kib" in
    ''|*[!0-9]*|0) echo "ram-idle-sample: could not read RSS for pid $HOST_PID" >&2; exit 2 ;;
  esac
  case "$threads" in
    ''|*[!0-9]*|0) echo "ram-idle-sample: could not read threads for pid $HOST_PID" >&2; exit 2 ;;
  esac
  [ "$rss_kib" -gt "$peak_kib" ] && peak_kib=$rss_kib
  if [ "$i" -ge "$SETTLE_SAMPLES" ]; then
    settled_rss+=("$rss_kib")
    if [ "$rss_n" -eq 0 ] || [ "$rss_kib" -lt "$rss_min_kib" ]; then rss_min_kib=$rss_kib; fi
    if [ "$rss_kib" -gt "$rss_max_kib" ]; then rss_max_kib=$rss_kib; fi
    rss_sum_kib=$((rss_sum_kib + rss_kib)); rss_n=$((rss_n + 1))
    if [ "$th_n" -eq 0 ] || [ "$threads" -lt "$th_min" ]; then th_min=$threads; fi
    if [ "$threads" -gt "$th_max" ]; then th_max=$threads; fi
    th_sum=$((th_sum + threads)); th_n=$((th_n + 1))
  fi
  i=$((i + 1))
done

rss_mean_kib=$((rss_sum_kib / rss_n))
th_mean=$((th_sum / th_n))
settled_max_mib=$(kib_to_mib "$rss_max_kib")

# Settled drift: max-min of the last 3 settled samples (<= 2 MiB = settled).
drift_kib=0
n_settled=${#settled_rss[@]}
if [ "$n_settled" -ge 3 ]; then
  last3_min=${settled_rss[$((n_settled - 3))]}
  last3_max=$last3_min
  for v in "${settled_rss[@]:$((n_settled - 3))}"; do
    [ "$v" -lt "$last3_min" ] && last3_min=$v
    [ "$v" -gt "$last3_max" ] && last3_max=$v
  done
  drift_kib=$((last3_max - last3_min))
fi
if [ "$drift_kib" -le 2048 ]; then settled="yes"; else settled="no (drift $(kib_to_mib "$drift_kib") MiB over last 3 samples)"; fi

# Best-effort cross-check against the host's own /v1/metrics.
cross=""
if command -v curl >/dev/null 2>&1; then
  metrics=$(curl -s --max-time 5 --unix-socket "$SOCK" http://openbot/v1/metrics 2>/dev/null || true)
  m_rss=$(printf '%s' "$metrics" | grep -o '"rss_mb":[0-9]*' | grep -o '[0-9]*' | head -1)
  m_th=$(printf '%s' "$metrics" | grep -o '"threads":[0-9]*' | grep -o '[0-9]*' | head -1)
  if [ -n "$m_rss" ] && [ -n "$m_th" ]; then
    cross="/v1/metrics cross-check: rss_mb=$m_rss threads=$m_th"
  fi
fi

echo "== ram-idle-sample (host-only, no turn)"
echo "host: $HOST_BIN (pid $HOST_PID)"
echo "samples: $rss_n settled (+ $SETTLE_SAMPLES during settle), interval ${INTERVAL}s"
echo "RSS settled: min $(kib_to_mib "$rss_min_kib") MiB, mean $(kib_to_mib "$rss_mean_kib") MiB, max $settled_max_mib MiB"
echo "RSS peak since start (boot): $(kib_to_mib "$peak_kib") MiB"
echo "threads settled: min $th_min, mean $th_mean, max $th_max"
echo "settled: $settled"
[ -n "$cross" ] && echo "$cross"
echo "Bun baseline: settled ~${BUN_SETTLED_MB} MB, boot ~${BUN_BOOT_MB} MB"
echo "Go target: <= ${TARGET_MB} MB"

if [ "$rss_max_kib" -le $((TARGET_MB * 1024)) ]; then
  echo "PASS settled max $settled_max_mib MiB <= ${TARGET_MB} MB (Bun settled ~${BUN_SETTLED_MB} MB)"
  exit 0
else
  echo "FAIL settled max $settled_max_mib MiB > ${TARGET_MB} MB (Bun settled ~${BUN_SETTLED_MB} MB)" >&2
  exit 1
fi
