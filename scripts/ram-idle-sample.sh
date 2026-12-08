#!/bin/sh
# ram-idle-sample — idle RAM sampling of the running headless host.
#
# Method (same as docs/bun-ram-idle-2026-12-08.md): the host is already
# running, no agent turn is started or forced, and samples are taken while
# idle. `agent_state` must be empty in every sample for a pure idle
# reading; the column is printed on purpose so a non-idle sample is
# visible instead of being silently averaged in. RSS sums double-count
# shared pages slightly; treat them as upper bounds.
#
# Usage / environment:
#   scripts/ram-idle-sample.sh
#   RAM_SAMPLES=7  RAM_INTERVAL_S=20  scripts/ram-idle-sample.sh
#   OPENBOT_HEADLESS_CTL=/path/to/openbot-headless scripts/ram-idle-sample.sh
#
# Samples `bash bun/openbot-headless status --json` (controller path
# resolved from this repo's root unless OPENBOT_HEADLESS_CTL overrides
# it) RAM_SAMPLES times (default 7), RAM_INTERVAL_S seconds apart
# (default 20). `t+_s` is the nominal scheduled offset,
# (sample-1) * RAM_INTERVAL_S, matching the doc's table. JSON parsing
# and the averages use python3 stdlib only; no new dependencies.
#
# Exit codes:
#   0  all requested samples were valid
#   2  host stopped: with zero valid samples nothing is printed as a
#      measurement and no averages are invented; if the host stopped
#      mid-run, averages cover the valid samples only and exit is 2
#   1  bad environment, missing controller/python3, or some samples
#      were unavailable/unparsable (averages cover valid samples only)
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
CTL=${OPENBOT_HEADLESS_CTL:-"$ROOT/bun/openbot-headless"}
SAMPLES=${RAM_SAMPLES:-7}
INTERVAL=${RAM_INTERVAL_S:-20}

case "$SAMPLES" in
  ''|*[!0-9]*) echo "ram-idle-sample: RAM_SAMPLES must be a positive integer, got: $SAMPLES" >&2; exit 1 ;;
esac
[ "$SAMPLES" -ge 1 ] || { echo "ram-idle-sample: RAM_SAMPLES must be >= 1, got: $SAMPLES" >&2; exit 1; }
case "$INTERVAL" in
  ''|*[!0-9]*) echo "ram-idle-sample: RAM_INTERVAL_S must be a non-negative integer, got: $INTERVAL" >&2; exit 1 ;;
esac
command -v python3 >/dev/null 2>&1 || { echo "ram-idle-sample: python3 not found in PATH" >&2; exit 1; }
[ -r "$CTL" ] || { echo "ram-idle-sample: controller not readable: $CTL (override OPENBOT_HEADLESS_CTL)" >&2; exit 1; }

ROWS=$(mktemp "${TMPDIR:-/tmp}/ram-idle-sample.XXXXXX") || { echo "ram-idle-sample: mktemp failed" >&2; exit 1; }
trap 'rm -f "$ROWS"' 0
trap 'exit 130' INT
trap 'exit 143' TERM

# One status JSON on stdin -> TSV row on stdout:
#   uptime_s host_rss_mb tree_rss_mb threads cpu_pct agent_state
# Exit 2 = host not running (running != "1"); exit 1 = unparsable/missing.
parse_sample() {
  python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
if str(d.get("running", "")) != "1":
    sys.exit(2)
try:
    uptime = int(float(d["uptime_s"]))
    host = int(float(d["host_rss_mb"]))
    tree = int(float(d["tree_rss_mb"]))
    threads = int(float(d["threads"]))
    cpu = float(d["cpu_pct"])
except Exception:
    sys.exit(1)
agent = str(d.get("agent_state", "") or "")
agent = agent.replace("\t", " ").replace("\r", " ").replace("\n", " ")
print("%d\t%d\t%d\t%d\t%.1f\t%s" % (uptime, host, tree, threads, cpu, agent))
'
}

print_header() {
  printf '%8s %10s %12s %12s %9s %8s  %s\n' \
    't+_s' 'uptime_s' 'host_rss_mb' 'tree_rss_mb' 'threads' 'cpu_pct' 'agent_state'
}

format_row() {
  # $1 = t+_s, $2 = TSV row from parse_sample
  printf '%s\t%s\n' "$1" "$2" | awk '
    BEGIN { FS = "\t" }
    { printf "%8s %10s %12s %12s %9s %8s  %s\n", $1, $2, $3, $4, $5, $6, $7 }
  '
}

printf 'ram-idle-sample: %s samples every %ss via %s (started %s)\n' \
  "$SAMPLES" "$INTERVAL" "$CTL" "$(date '+%F %T' 2>/dev/null)"
printf 'method: idle host, no agent turn forced; pure idle requires agent_state empty in every sample (docs/bun-ram-idle-2026-12-08.md)\n'

valid=0
invalid=0
stopped=0
header_printed=0
i=1
while [ "$i" -le "$SAMPLES" ]; do
  tplus=$(( (i - 1) * INTERVAL ))
  json=$(bash "$CTL" status --json 2>/dev/null) || json=""
  row=""
  rc=0
  if [ -n "$json" ]; then
    row=$(printf '%s' "$json" | parse_sample 2>/dev/null)
    rc=$?
  else
    rc=1
  fi

  case "$rc" in
    0)
      if [ "$header_printed" = 0 ]; then print_header; header_printed=1; fi
      printf '%s\t%s\n' "$tplus" "$row" >>"$ROWS"
      format_row "$tplus" "$row"
      valid=$((valid + 1))
      ;;
    2)
      stopped=1
      printf 'ram-idle-sample: sample %s/%s: host not running (running != 1 in status --json); stopping\n' "$i" "$SAMPLES" >&2
      break
      ;;
    *)
      invalid=$((invalid + 1))
      printf 'ram-idle-sample: sample %s/%s: status unavailable or unparsable; skipping\n' "$i" "$SAMPLES" >&2
      ;;
  esac

  if [ "$i" -lt "$SAMPLES" ] && [ "$INTERVAL" -gt 0 ]; then
    sleep "$INTERVAL"
  fi
  i=$((i + 1))
done

if [ "$valid" = 0 ]; then
  printf 'ram-idle-sample: host not running / no valid samples (%s/%s via %s) — nothing to average; refusing to invent numbers\n' \
    "$valid" "$SAMPLES" "$CTL" >&2
  exit 2
fi

final_rc=0
[ "$stopped" = 1 ] && final_rc=2
[ "$final_rc" = 0 ] && [ "$invalid" -gt 0 ] && final_rc=1

python3 - "$ROWS" "$SAMPLES" "$invalid" <<'PY'
import sys

path, requested, invalid = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
rows = []
with open(path, encoding="utf-8") as fh:
    for line in fh:
        parts = line.rstrip("\n").split("\t")
        if len(parts) >= 7:
            rows.append(parts)

if not rows:
    print("ram-idle-sample: no valid samples to average", file=sys.stderr)
    sys.exit(1)


def mean(idx):
    vals = [float(r[idx]) for r in rows]
    return sum(vals) / len(vals), min(vals), max(vals)


host_mean, host_min, host_max = mean(2)
tree_mean, tree_min, tree_max = mean(3)
thr_mean, thr_min, thr_max = mean(4)
cpu_mean, _, _ = mean(5)

print(
    "averages (valid %d/%d requested, invalid %d): "
    "host_rss_mb=%.1f (range %.0f-%.0f) tree_rss_mb=%.1f (range %.0f-%.0f) "
    "threads=%.1f (range %.0f-%.0f) cpu_pct=%.1f"
    % (len(rows), requested, invalid,
       host_mean, host_min, host_max,
       tree_mean, tree_min, tree_max,
       thr_mean, thr_min, thr_max,
       cpu_mean)
)

busy = [(r[0], r[6]) for r in rows if r[6].strip()]
if busy:
    detail = ", ".join("t+=%ss agent_state=%r" % (t, a) for t, a in busy)
    print("agent_state: NON-EMPTY in %d/%d valid sample(s) — not pure idle: %s"
          % (len(busy), len(rows), detail))
else:
    print("agent_state: empty in all %d valid sample(s)" % len(rows))
PY
py_rc=$?
[ "$py_rc" != 0 ] && final_rc=$py_rc

exit "$final_rc"
