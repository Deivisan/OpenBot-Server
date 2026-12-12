#!/bin/sh
# acp.sh — checks the ACP client against a fake agent, no provider needed.
#
#   sh crates/openbot-headlessd/tests/acp.sh             # uses target/release (build first)
#   sh crates/openbot-headlessd/tests/acp.sh --build     # cargo build --release, then run
#
# Covers the 2026-12-06 audit findings in acp.rs:
#   * an agent -> client permission request must be cancelled without an approval UI;
#   * its id must never resolve one of our pending calls (the fake agent reuses the
#     prompt id on purpose);
#   * agent_thought_chunk must not leak into the reply text.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin="${SMOKE_BIN:-$here/../../../target/release/openbot-headlessd}"
wrap="${SMOKE_WRAP:-}"
run=$(mktemp -d /tmp/openbot-headlessd-acp.XXXXXX)
sock="$run/control.sock"
log="$run/fake-agent.log"
fail=0

say() { printf '%s\n' "$*"; }
run_bin() { if [ -n "$wrap" ]; then "$wrap" "$bin" "$@"; else "$bin" "$@"; fi; }
ok() { say "ok   $*"; }
no() { say "FAIL $*"; fail=1; }
get() { curl -sS --max-time 10 --unix-socket "$sock" "http://x$1"; }

[ "${1:-}" = "--build" ] && (cd "$here/../../.." && cargo build --release)
[ -x "$bin" ] || { say "missing $bin (run with --build)"; exit 1; }
command -v python3 >/dev/null 2>&1 || { say "python3 not found"; exit 1; }
: >"$log"

cleanup() {
  if [ -n "${pid:-}" ]; then kill -TERM "$pid" 2>/dev/null || true; fi
  if [ -n "${pid2:-}" ]; then kill -TERM "$pid2" 2>/dev/null || true; fi
  rm -rf "$run" "${run2:-}"
}
trap cleanup EXIT INT TERM

# The daemon runs `<acp_bin> acp`; a shell wrapper keeps the python file unexecutable.
cat >"$run/fake-agent" <<EOF
#!/bin/sh
exec python3 "$here/fake-agent.py" "\$@"
EOF
chmod +x "$run/fake-agent"

OPENBOT_HEADLESS_CONTROL_DIR="$run" \
OPENBOT_HEADLESS_WORKDIR="$here/.." \
OPENBOT_HEADLESS_ACP_BIN="$run/fake-agent" \
OPENBOT_HEADLESS_LOG="$run/host.log" \
FAKE_AGENT_LOG="$log" \
${wrap:+$wrap} "$bin" >"$run/daemon.log" 2>&1 &
pid=$!

i=0
while [ ! -S "$sock" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i + 1)); done
[ -S "$sock" ] && ok "socket up" || { no "socket not created"; cat "$run/daemon.log"; exit 1; }

i=0
while [ "$i" -lt 60 ]; do
  get /v1/status | grep -q '^agent_state=ready' && break
  sleep 0.5; i=$((i + 1))
done
get /v1/status | grep -q '^agent_state=ready' && ok "fake agent session ready" || {
  no "agent_state never ready"; cat "$run/daemon.log"; exit 1
}

code=$(curl -sS --max-time 30 -o "$run/chat.json" -w '%{http_code}' \
  -X POST -H 'content-type: application/json' \
  -d '{"text":"hello","timeout_s":20}' --unix-socket "$sock" http://x/v1/chat || true)
[ "$code" = "200" ] && ok "chat answered 200" || no "chat answered $code: $(cat "$run/chat.json")"

grep -q '"reply":"REPLY-OK"' "$run/chat.json" && ok "reply keeps the agent message chunk" ||
  no "reply body: $(cat "$run/chat.json")"
grep -q 'THOUGHT-MUST-NOT-APPEAR' "$run/chat.json" && no "thought chunk leaked into the reply" ||
  ok "thought chunk filtered out"

# Without an approval UI, the agent request must receive a written
# cancellation, not an auto-approval or our own pending call resolved with {}.
grep -q 'permission-reply' "$log" && ok "agent request answered" || no "agent request unanswered"
if python3 - "$log" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as log:
    replies = [json.loads(line.split("permission-reply ", 1)[1])
               for line in log if "permission-reply " in line]
assert replies and all(reply["result"]["outcome"] == {"outcome": "cancelled"}
                       for reply in replies)
PY
then
  ok "permission cancelled without an approval UI"
else
  no "permission was not cancelled"
fi

# The prompt itself must still return its own result (the agent's stopReason), which
# only happens if the colliding id was not consumed by the request branch.
grep -q '"stop_reason":"end_turn"' "$run/chat.json" && ok "prompt resolved by the agent" ||
  no "stop_reason: $(cat "$run/chat.json")"

kill -TERM "$pid" 2>/dev/null || true
while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done
pid=""

# --- interrupt: session/cancel ends the running turn (POST /v1/cancel) -------
run2=$(mktemp -d /tmp/openbot-headlessd-cancel.XXXXXX)
sock2="$run2/control.sock"
cat >"$run2/fake-agent" <<EOF
#!/bin/sh
exec env FAKE_AGENT_HANG=1 python3 "$here/fake-agent.py" "\$@"
EOF
chmod +x "$run2/fake-agent"

OPENBOT_HEADLESS_CONTROL_DIR="$run2" \
OPENBOT_HEADLESS_WORKDIR="$here/.." \
OPENBOT_HEADLESS_ACP_BIN="$run2/fake-agent" \
OPENBOT_HEADLESS_LOG="$run2/host.log" \
${wrap:+$wrap} "$bin" >"$run2/daemon.log" 2>&1 &
pid2=$!
i=0
while [ ! -S "$sock2" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i + 1)); done
i=0
while [ "$i" -lt 60 ]; do
  curl -sS --max-time 5 --unix-socket "$sock2" http://x/v1/status | grep -q '^agent_state=ready' && break
  sleep 0.5; i=$((i + 1))
done

# start a turn that the fake agent holds until cancelled
curl -sS --max-time 30 -o "$run2/chat.json" -w '%{http_code}' \
  -X POST -H 'content-type: application/json' \
  -d '{"text":"hold","timeout_s":20}' --unix-socket "$sock2" http://x/v1/chat >"$run2/code" &
chat_pid=$!
sleep 1
cancel_body=$(curl -sS --max-time 5 -X POST --unix-socket "$sock2" http://x/v1/cancel || true)
printf '%s' "$cancel_body" | grep -q '"cancelled":true' && ok "cancel sent to the agent" ||
  no "cancel body: $cancel_body"
wait "$chat_pid" 2>/dev/null || true
code=$(cat "$run2/code")
[ "$code" = "200" ] && ok "cancelled chat answered 200" || no "cancelled chat answered $code: $(cat "$run2/chat.json")"
grep -q '"stop_reason":"cancelled"' "$run2/chat.json" && ok "stop reason is cancelled" ||
  no "cancelled body: $(cat "$run2/chat.json")"
kill -TERM "$pid2" 2>/dev/null || true
while kill -0 "$pid2" 2>/dev/null; do sleep 0.1; done
pid2=""

[ "$fail" -eq 0 ] && say "PASS" || { say "FAILED"; exit 1; }
