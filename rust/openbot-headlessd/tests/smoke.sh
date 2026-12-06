#!/bin/sh
# smoke.sh — starts openbot-headlessd, checks the control socket contract and stops it.
#
#   sh tests/smoke.sh            # uses target/release (build first)
#   sh tests/smoke.sh --build    # cargo build --release, then run
#
# The agent is forced to a binary that does not exist, so the test never needs a
# provider, credentials or network. Chat must fail with a JSON error, not hang.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin="${SMOKE_BIN:-$here/../target/release/openbot-headlessd}"
wrap="${SMOKE_WRAP:-}"
run=$(mktemp -d /tmp/openbot-headlessd-smoke.XXXXXX)
sock="$run/control.sock"
fail=0

say() { printf '%s\n' "$*"; }
ok() { say "ok   $*"; }
no() { say "FAIL $*"; fail=1; }

[ "${1:-}" = "--build" ] && (cd "$here/.." && cargo build --release)
[ -x "$bin" ] || { say "missing $bin (run with --build)"; exit 1; }

cleanup() {
  if [ -n "${pid:-}" ]; then kill -TERM "$pid" 2>/dev/null || true; fi
  rm -rf "$run"
}
trap cleanup EXIT INT TERM

OPENBOT_HEADLESS_CONTROL_DIR="$run" \
OPENBOT_HEADLESS_WORKDIR="$here/.." \
OPENBOT_HEADLESS_ACP_BIN="/nonexistent-acp-agent" \
${wrap:+$wrap} "$bin" >"$run/host.log" 2>&1 &
pid=$!

i=0
while [ ! -S "$sock" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i + 1)); done
[ -S "$sock" ] && ok "socket created" || { no "socket not created"; exit 1; }

mode=$(stat -c '%a' "$sock" 2>/dev/null || echo "?")
[ "$mode" = "600" ] && ok "socket mode 600" || no "socket mode $mode"

get() { curl -sS --max-time 5 --unix-socket "$sock" "http://x$1"; }

status=$(get /v1/status)
printf '%s' "$status" | grep -q '^version=' && ok "status version" || no "status version"
printf '%s' "$status" | grep -q '^account=' && ok "status account (controller online check)" || no "status account"
printf '%s' "$status" | grep -q '^server=online' && ok "status server=online" || no "status server"
printf '%s' "$status" | grep -q '^memory_limit=' && ok "status memory fields" || no "status memory"

get /v1/health | grep -q '"ok":true' && ok "health" || no "health"
get /v1/metrics | grep -q '"rss_mb"' && ok "metrics" || no "metrics"
get /v1/models | grep -qE '^[\[{]' && ok "models" || no "models"

code=$(curl -sS --max-time 30 -o "$run/chat.json" -w '%{http_code}' \
  -X POST -H 'content-type: application/json' \
  -d '{"text":"ping","timeout_s":5}' --unix-socket "$sock" http://x/v1/chat || true)
[ "$code" = "502" ] && ok "chat without agent answers 502" || no "chat without agent answered $code"
grep -q '"error"' "$run/chat.json" 2>/dev/null && ok "chat error is JSON" || no "chat error body"

t0=$(date +%s)
kill -TERM "$pid"
while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done
slow=$(( $(date +%s) - t0 ))
[ "$slow" -le 3 ] && ok "SIGTERM in ${slow}s" || no "SIGTERM took ${slow}s"
[ -e "$sock" ] && no "socket left behind" || ok "socket removed"
pid=""

[ "$fail" -eq 0 ] && say "PASS" || { say "FAILED"; exit 1; }
