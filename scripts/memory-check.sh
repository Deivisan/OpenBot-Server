#!/bin/sh
# memory-check — memory budget guard for the headless host tree (issue #6).
#
# Samples the controller status twice (MEMORY_CHECK_INTERVAL seconds apart,
# default 10) and fails when the running host exceeds the budget:
#
#   host_rss_mb  <= OPENBOT_MEMORY_HOST_BUDGET_MB   (default 500; recalibrated
#                 450->500 on 2026-12-08: post-wave2 settled plateau measured
#                 417-473MB and accepted by the owner — see docs/measured.md)
#   tree_rss_mb  <= OPENBOT_MEMORY_TREE_BUDGET_MB   (default 700)
#   threads      <= OPENBOT_MEMORY_THREADS_BUDGET   (default 32)
#
# Why these numbers (reconfirmed 2026-12-08, docs/bun-ram-idle-2026-12-08.md
# and docs/measured.md): idle host-only RSS measured 289-375 MB on the
# reference phone (rodin); tree with the Rodin ACP pair alive measured
# 595-643 MB. The issue's first guess (tree <= 600 MB) sits inside that
# normal band and would flap, so the tree ceiling is 700 MB and the host
# ceiling carries the headroom for the in-process services still being
# wired into the Bun host. The ACP agent is external and lazy (it exits
# when idle), which is why both numbers are always reported.
#
# When no host is running (e.g. GitHub CI) the check SKIPs with exit 0:
# there is nothing to measure, and a vacuous pass would be a lie. On the
# device, where the host runs, it is a real gate. Override the controller
# with OPENBOT_HEADLESS_CTL (default: bun/openbot-headless from this repo).
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
CTL=${OPENBOT_HEADLESS_CTL:-"$ROOT/bun/openbot-headless"}
HOST_BUDGET=${OPENBOT_MEMORY_HOST_BUDGET_MB:-500}
TREE_BUDGET=${OPENBOT_MEMORY_TREE_BUDGET_MB:-700}
THREAD_BUDGET=${OPENBOT_MEMORY_THREADS_BUDGET:-32}
INTERVAL=${MEMORY_CHECK_INTERVAL:-10}

sample() {
  # -> "running host_rss tree_rss threads" or empty when not running/unparsable
  line=$(bash "$CTL" status --json 2>/dev/null) || return 1
  printf '%s' "$line" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
    if d.get("running") != "1":
        sys.exit(1)
    print(d.get("host_rss_mb", "?"), d.get("tree_rss_mb", "?"), d.get("threads", "?"))
except Exception:
    sys.exit(1)
'
}

check() {
  # $1=label $2=host $3=tree $4=threads -> 0 ok, 1 over budget
  _label=$1 _host=$2 _tree=$3 _threads=$4
  echo "memory-check $_label: host_rss=${_host}MB tree_rss=${_tree}MB threads=${_threads} (budgets: host<=${HOST_BUDGET}MB tree<=${TREE_BUDGET}MB threads<=${THREAD_BUDGET})"
  _fail=0
  [ "$_host" != "?" ] && [ "$_host" -gt "$HOST_BUDGET" ] 2>/dev/null && { echo "memory-check: host_rss over budget" >&2; _fail=1; }
  [ "$_tree" != "?" ] && [ "$_tree" -gt "$TREE_BUDGET" ] 2>/dev/null && { echo "memory-check: tree_rss over budget" >&2; _fail=1; }
  [ "$_threads" != "?" ] && [ "$_threads" -gt "$THREAD_BUDGET" ] 2>/dev/null && { echo "memory-check: threads over budget" >&2; _fail=1; }
  return $_fail
}

first=$(sample) || { echo "memory-check: SKIP (host not running; nothing to measure)"; exit 0; }
fail=0
check sample1 $first || fail=1

if [ "$INTERVAL" -gt 0 ]; then
  sleep "$INTERVAL"
  second=$(sample) || { echo "memory-check: host stopped between samples" >&2; exit 1; }
  check sample2 $second || fail=1
fi

if [ "$fail" = 0 ]; then
  echo "memory-check: PASS within budget"
else
  echo "memory-check: FAIL over budget" >&2
fi
exit $fail
