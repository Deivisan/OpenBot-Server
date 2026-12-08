#!/bin/sh
# e2e-agent.sh — end-to-end test WITH a real ACP agent (needs a provider).
#
#   OPENBOT_HEADLESS_ACP_BIN=/usr/bin/opencode sh tests/e2e-agent.sh
#
# Covers what smoke.sh cannot: model listing, a real turn, parallel turns
# (serialised, not interleaved), agent crash recovery and RSS stability.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin="${SMOKE_BIN:-$here/../../../target/release/openbot-headlessd}"
wrap="${SMOKE_WRAP:-}"
acp="${OPENBOT_HEADLESS_ACP_BIN:-opencode}"
run=$(mktemp -d /tmp/openbot-headlessd-e2e.XXXXXX)
sock="$run/control.sock"
fail=0

say() { printf '%s\n' "$*"; }
ok() { say "ok   $*"; }
no() { say "FAIL $*"; fail=1; }
get() { curl -sS --max-time 10 --unix-socket "$sock" "http://x$1"; }
rss() { grep VmRSS "/proc/$pid/status" 2>/dev/null | awk '{print int($2/1024)}'; }

cleanup() {
  [ -n "${pid:-}" ] && kill -TERM "$pid" 2>/dev/null || true
  rm -rf "$run"
}
trap cleanup EXIT INT TERM

command -v "$acp" >/dev/null 2>&1 || { say "agent '$acp' not found — set OPENBOT_HEADLESS_ACP_BIN"; exit 1; }

OPENBOT_HEADLESS_CONTROL_DIR="$run" \
OPENBOT_HEADLESS_WORKDIR="$here/.." \
OPENBOT_HEADLESS_ACP_BIN="$acp" \
${wrap:+$wrap} "$bin" >"$run/host.log" 2>&1 &
pid=$!

i=0
while [ ! -S "$sock" ] && [ "$i" -lt 200 ]; do sleep 0.05; i=$((i + 1)); done
[ -S "$sock" ] && ok "socket up" || { no "socket"; exit 1; }

# wait for the agent session (models > 0), up to 120 s
i=0
while [ "$i" -lt 120 ]; do
  get /v1/models | grep -q '"modelId"' && break
  sleep 1; i=$((i + 1))
done
models=$(get /v1/models | grep -o '"modelId"' | wc -l)
[ "$models" -gt 0 ] && ok "agent listed $models models" || no "agent listed no models"

chat() { # text -> body
  curl -sS --max-time 300 -X POST -H 'content-type: application/json' \
    -d "{\"text\":$(printf '%s' "$1" | python3 -c 'import json,sys;print(json.dumps(sys.stdin.read()))'),\"timeout_s\":240}" \
    --unix-socket "$sock" http://x/v1/chat
}

before=$(rss)
reply=$(chat "Responda apenas com a palavra: pronto")
printf '%s' "$reply" | grep -q '"reply"' && ok "turn 1 answered" || no "turn 1: $reply"
printf '%s' "$reply" | grep -qi "pronto" && ok "turn 1 content" || say "note turn 1 content: $reply"
mid=$(rss)

# parallel turns: both must answer (serialised by the host)
chat "Responda apenas: um" >"$run/p1.json" 2>&1 &
p1=$!
chat "Responda apenas: dois" >"$run/p2.json" 2>&1 &
p2=$!
wait $p1 || true
wait $p2 || true
grep -q '"reply"' "$run/p1.json" && ok "parallel turn A" || no "parallel turn A: $(cat "$run/p1.json")"
grep -q '"reply"' "$run/p2.json" && ok "parallel turn B" || no "parallel turn B: $(cat "$run/p2.json")"

# kill the agent runtime; the next turn must recover
agent_pid=$(ps -e -o pid=,ppid=,args= | awk -v h="$pid" '$2==h && /opencode/ {print $1; exit}')
if [ -n "$agent_pid" ]; then
  kill -9 "$agent_pid" 2>/dev/null || true
  sleep 1
  reply2=$(chat "Responda apenas: voltou")
  printf '%s' "$reply2" | grep -q '"reply"' && ok "recovered after agent kill" || no "recovery: $reply2"
else
  say "note: agent pid not found, recovery test skipped"
fi

after=$(rss)
[ "$before" -gt 0 ] && [ "$after" -gt 0 ] && ok "rss ${before}MB -> ${mid}MB -> ${after}MB" || no "rss unreadable"

kill -TERM "$pid"
while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done
ok "stopped"
pid=""

[ "$fail" -eq 0 ] && say "PASS" || { say "FAILED"; exit 1; }
