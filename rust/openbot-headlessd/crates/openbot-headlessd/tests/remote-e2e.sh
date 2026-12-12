#!/bin/sh
# remote-e2e.sh — offline end-to-end test of the Rust host remote path.
#
#   sh tests/remote-e2e.sh            # uses target/release (build first)
#   sh tests/remote-e2e.sh --build    # cargo build --release --examples, then run
#
# No internet, no real account, no ~/.config/OpenBot: a local fake account +
# Signal gateway (examples/fake_account_signal.rs) issues the ES256 ticket and
# relays WebRTC signalling, while app_sim plays the phone:
#
#   register -> ticket -> Signal hello -> peer-ready -> offer/answer ->
#   Ed25519 auth -> rpc http.request -> compatibility/agents/conversation-page
#   -> chat with streaming -> attachment upload+download -> interrupt
#   -> CRUD extras (memories, routines, pins, search, reactions, delete).
#
# PASS/FAIL per stage, exit code 0 only if every stage passed.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
bin="${SMOKE_BIN:-$root/target/release/openbot-headlessd}"
fake="$root/target/release/examples/fake_account_signal"
sim="$root/target/release/examples/app_sim"

[ "${1:-}" = "--build" ] && (cd "$root" && cargo build --release --bins --examples)
[ -x "$bin" ] || { echo "missing $bin (run with --build)" >&2; exit 1; }
[ -x "$fake" ] || { echo "missing $fake (run with --build)" >&2; exit 1; }
[ -x "$sim" ] || { echo "missing $sim (run with --build)" >&2; exit 1; }
for tool in openssl sqlite3 python3 curl; do
  command -v "$tool" >/dev/null 2>&1 || { echo "$tool not found" >&2; exit 1; }
done

mkdir -p /tmp/opencode
run=$(mktemp -d /tmp/opencode/remote-e2e.XXXXXX)
ud="$run/userData"
work="$run/work"
control="$run/control"
mkdir -p "$ud" "$work" "$control"
fail=0
host_pid=""
fake_pid=""

say() { printf '%s\n' "$*"; }
ok() { say "PASS $*"; }
no() { say "FAIL $*"; fail=1; }

cleanup() {
  [ -n "$host_pid" ] && kill -TERM "$host_pid" 2>/dev/null || true
  [ -n "$fake_pid" ] && kill -TERM "$fake_pid" 2>/dev/null || true
  if [ "$fail" -ne 0 ]; then
    say "--- artifacts kept in $run"
  fi
}
trap cleanup EXIT INT TERM

wait_file() {
  i=0
  while [ ! -f "$1" ] && [ "$i" -lt 200 ]; do sleep 0.1; i=$((i + 1)); done
  [ -f "$1" ]
}
wait_log() {
  i=0
  while ! grep -q "$1" "$2" 2>/dev/null && [ "$i" -lt 600 ]; do sleep 0.1; i=$((i + 1)); done
  grep -q "$1" "$2" 2>/dev/null
}
wait_socket() {
  i=0
  while [ ! -S "$1" ] && [ "$i" -lt 200 ]; do sleep 0.1; i=$((i + 1)); done
  [ -S "$1" ]
}

# --- identity: host Ed25519 key + userData store ---------------------------
openssl genpkey -algorithm ed25519 -out "$run/host-priv.pem" 2>/dev/null
openssl pkey -in "$run/host-priv.pem" -pubout -out "$run/host-pub.pem" 2>/dev/null
host_id=$(cat /proc/sys/kernel/random/uuid)

openssl rand -base64 32 | tr -d '\n' >"$ud/secret-storage.key"
"$fake" --write-session "$ud" "sim-session-token" || { no "session blob"; exit 1; }

python3 - "$run/host-pub.pem" "$run/host-priv.pem" "$host_id" "$ud/openbot-team-server-v2.json" <<'PY'
import json, sys
pub = open(sys.argv[1]).read()
priv = open(sys.argv[2]).read()
host_id = sys.argv[3]
store = {
    "activeAccountId": "acct-sim",
    "hosts": [{
        "serverId": host_id,
        "serverName": "SimHost",
        "publicKey": pub,
        "privateKey": priv,
        "members": [{"id": "member-owner", "accountId": "acct-sim", "role": "owner"}],
    }],
}
json.dump(store, open(sys.argv[4], "w"))
PY

# --- projection DB the rpc routes read/write -------------------------------
sqlite3 "$ud/openbot.db" "PRAGMA journal_mode=WAL;" >/dev/null
sqlite3 "$ud/openbot.db" <<'SQL'
CREATE TABLE projection_threads (
  thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT, active_turn_id TEXT,
  created_at TEXT, updated_at TEXT, last_event_sequence INTEGER
);
CREATE TABLE projection_agents (
  agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT, updated_at TEXT,
  sort_order INTEGER, agent_json TEXT, last_event_sequence INTEGER
);
CREATE TABLE projection_thread_messages (
  thread_id TEXT, message_id TEXT, turn_id TEXT, author TEXT, status TEXT,
  item_type TEXT, created_at TEXT, ordinal INTEGER, message_json TEXT,
  last_event_sequence INTEGER, group_start TEXT, group_first INTEGER,
  group_id TEXT, turn_rank INTEGER
);
CREATE TABLE projection_attachments (
  attachment_id TEXT, owner_kind TEXT, owner_id TEXT, name TEXT, path TEXT,
  metadata_json TEXT, created_at TEXT, last_event_sequence INTEGER
);
CREATE TABLE projection_thread_reads (
  thread_id TEXT, member_id TEXT, through_message_id TEXT, updated_at TEXT,
  UNIQUE(thread_id, member_id)
);
CREATE TABLE projection_channels (channel_id TEXT PRIMARY KEY, channel_json TEXT);
CREATE TABLE projection_pinned_thread_messages (
  thread_id TEXT NOT NULL, message_id TEXT NOT NULL, pinned_at TEXT NOT NULL,
  pinned_by_kind TEXT NOT NULL, pinned_by_id TEXT, pinned_by_name TEXT,
  PRIMARY KEY(thread_id, message_id)
);
CREATE TABLE projection_agent_memories (
  memory_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, text TEXT NOT NULL,
  normalized_text TEXT NOT NULL, origin TEXT NOT NULL, source_turn_id TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  last_event_sequence INTEGER NOT NULL, site TEXT,
  UNIQUE(agent_id, normalized_text)
);
CREATE TABLE projection_agent_routines (
  routine_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, name TEXT NOT NULL,
  instruction TEXT NOT NULL, active INTEGER NOT NULL, timezone TEXT NOT NULL,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  last_event_sequence INTEGER NOT NULL,
  limit_policy TEXT NOT NULL DEFAULT 'wait',
  missed_policy TEXT NOT NULL DEFAULT 'skip',
  run_in TEXT NOT NULL DEFAULT 'chat'
);
CREATE TABLE projection_routine_triggers (
  trigger_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL,
  schedule_json TEXT NOT NULL, next_run_at TEXT NOT NULL,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  last_event_sequence INTEGER NOT NULL, UNIQUE(routine_id)
);
CREATE TABLE projection_routine_runs (
  run_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL, agent_id TEXT NOT NULL,
  trigger_id TEXT, run_kind TEXT NOT NULL, scheduled_for TEXT NOT NULL,
  routine_name TEXT NOT NULL, instruction TEXT NOT NULL, delivery_id TEXT,
  status TEXT NOT NULL, error TEXT, created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL,
  missed_count INTEGER, missed_until TEXT, run_source TEXT
);
INSERT INTO projection_threads VALUES
  ('openbot-thread-agent-sim','agent-sim','Sim Agent',NULL,
   '2026-12-07T00:00:00.000Z','2026-12-07T00:00:00.000Z',0);
INSERT INTO projection_agents VALUES
  ('agent-sim','openbot-thread-agent-sim','fake/model','2026-12-07T00:00:00.000Z',0,
   '{"id":"agent-sim","name":"Sim Agent","provider":"fake","model":"fake/model","reasoningEffort":"medium","threadId":"openbot-thread-agent-sim","workspacePath":"","updatedAt":"2026-12-07T00:00:00.000Z","avatarSeed":"agent-sim","avatarHue":null,"avatarUrl":null}',
   0);
INSERT INTO projection_thread_messages VALUES
  ('openbot-thread-agent-sim','seed-user-1','seed-turn-1','user','completed',NULL,
   '2026-12-07T00:00:01.000Z',1,
   '{"id":"seed-user-1","author":"user","source":"user","text":"hello seed","attachments":[],"replyToMessageId":null,"delivery":{"id":"seed-delivery-1","status":"completed","position":null},"createdAt":"2026-12-07T00:00:01.000Z","status":"completed","reactions":[],"reaction":null,"turnId":"seed-turn-1"}',
   1,'2026-12-07T00:00:01.000Z',1,'turn:seed-turn-1',0);
INSERT INTO projection_thread_messages VALUES
  ('openbot-thread-agent-sim','seed-turn-1:assistant','seed-turn-1','assistant','completed','final_answer',
   '2026-12-07T00:00:02.000Z',2,
   '{"id":"seed-turn-1:assistant","turnId":"seed-turn-1","author":"assistant","text":"seed reply","createdAt":"2026-12-07T00:00:02.000Z","status":"completed","itemType":"final_answer","reactions":[],"reaction":null}',
   2,'2026-12-07T00:00:01.000Z',1,'turn:seed-turn-1',3);
UPDATE projection_threads SET last_event_sequence = 2 WHERE thread_id = 'openbot-thread-agent-sim';
SQL
[ -f "$ud/openbot.db" ] && ok "userData + projection db" || no "projection db"

# --- fake account + Signal gateway -----------------------------------------
"$fake" --host-id "$host_id" --info "$run/fake.json" >"$run/fake.log" 2>&1 &
fake_pid=$!
if wait_file "$run/fake.json"; then ok "fake account/signal up"; else
  no "fake account/signal did not start"; cat "$run/fake.log"; exit 1
fi
http_port=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["httpPort"])' "$run/fake.json")

curl -sS --max-time 10 "http://127.0.0.1:$http_port/sim/ticket" -o "$run/sim.json"
python3 - "$run/sim.json" "$run/sim.env" <<'PY'
import json, shlex, sys
d = json.load(open(sys.argv[1]))
lines = [
    ("OPENBOT_SIM_TICKET", d["ticket"]),
    ("OPENBOT_SIM_SIGNAL_URL", d["signalUrl"]),
    ("OPENBOT_SIM_SESSION_ID", d["sessionId"]),
    ("OPENBOT_SIM_CLIENT_SEED", d["clientSeed"]),
]
with open(sys.argv[2], "w") as fh:
    for key, value in lines:
        fh.write(f"export {key}={shlex.quote(value)}\n")
PY

# --- host ------------------------------------------------------------------
cat >"$run/fake-agent" <<EOF
#!/bin/sh
exec env FAKE_AGENT_HANG=1 python3 "$here/fake-agent.py" "\$@"
EOF
chmod +x "$run/fake-agent"

# The opencode config lives outside userData ($HOME/.config/opencode by
# default): point it at the run dir so the custom-provider and api-key
# route checks never write to the developer's real config.
OPENBOT_HEADLESS_USER_DATA="$ud" \
OPENCODE_CONFIG_DIR="$run/opencode-config" \
OPENBOT_AUTH_API_URL="http://127.0.0.1:$http_port" \
OPENBOT_HEADLESS_PUBLISH=1 \
OPENBOT_HEADLESS_SIGNAL=1 \
OPENBOT_HEADLESS_ACP_BIN="$run/fake-agent" \
OPENBOT_HEADLESS_CONTROL_DIR="$control" \
OPENBOT_HEADLESS_WORKDIR="$work" \
OPENBOT_HEADLESS_LOG="$run/host.log" \
OPENCODE_CONFIG="$run/opencode.json" \
"$bin" >"$run/host.log" 2>&1 &
host_pid=$!

if wait_socket "$control/control.sock"; then ok "host control socket"; else
  no "host socket not created"; cat "$run/host.log"; exit 1
fi
if wait_log "\[signal\] connected type=hello" "$run/host.log"; then
  ok "host registered + signal hello"
else
  no "host never reached signal"; tail -n 30 "$run/host.log"; exit 1
fi

# --- app simulator (phone) -------------------------------------------------
set -a
. "$run/sim.env"
set +a

sim_ok=0
if OPENBOT_USER_DATA="$ud" OPENBOT_SIM_INTERRUPT=1 timeout 150 "$sim" >"$run/sim.log" 2>&1; then
  sim_ok=1
else
  sim_ok=0
fi

say "--- app_sim ---"
cat "$run/sim.log"

check_step() {
  if grep -q "^\[sim\] PASS $1 " "$run/sim.log"; then
    ok "$1"
  elif grep -q "^\[sim\] SKIP $1 " "$run/sim.log"; then
    # A route that used to answer and now returns `unsupported` is a
    # regression, not a skip.
    no "$1 (route regressed to unsupported)"
  else
    no "$1"
  fi
}
check_step compatibility
check_step compatibility-compressed
check_step agents
check_step conversation-page
check_step chat-reply
check_step attachment-upload
check_step attachment-download
check_step interrupt
check_step extras-conversation-page
check_step extras-memories-create
check_step extras-memories-list
check_step extras-memories-patch
check_step extras-memories-delete
check_step extras-routines-create
check_step extras-routines-list
check_step extras-routines-patch
check_step extras-routines-delete
check_step extras-pins-list
check_step extras-pins-set
check_step extras-pins-unset
check_step extras-search
check_step extras-reactions
check_step extras-message-delete
check_step extras-context-clear
check_step extras-thread-files
check_step extras-thread-replies
check_step extras-thread-requests
check_step extras-waits
check_step extras-plan-card
check_step extras-routine-recovery
check_step extras-routine-actions
check_step extras-routine-run-places
check_step extras-routines-once
check_step extras-routine-flows
check_step extras-agent-active-queues
check_step extras-routine-results
check_step extras-agent-access
check_step extras-chat-colors
check_step extras-unread-from
check_step extras-file-search
check_step extras-user-files
check_step extras-pending-prompts
check_step extras-memory-page
check_step extras-memory-selection
check_step extras-memory-inclusion
check_step extras-thread-search
check_step extras-agent-new-chat
check_step extras-agent-new-chat-set
check_step extras-agent-builtin-memory
check_step extras-fast-mode-models
check_step extras-custom-agents
check_step extras-chat-history
check_step extras-push-registration
check_step extras-push-threads
check_step extras-workflows-list
check_step extras-workflows-get
check_step extras-workflows-create
check_step extras-workflows-rename
check_step extras-workflows-delete
check_step extras-workflows-save-graph
check_step extras-workflows-versions
check_step extras-workflows-version-graph
check_step extras-workflows-restore-version
check_step extras-workflows-runs
check_step extras-workflows-run
check_step extras-workflows-start-run
check_step extras-workflows-run-step
check_step extras-workflows-stop-step
check_step extras-workflows-stop-run
check_step extras-workflows-retry-step
check_step extras-workflows-decide
check_step extras-workflows-rotate-webhook-secret
check_step extras-workflows-step-settings
check_step extras-workflows-export
check_step extras-workflows-pause
check_step extras-workflows-keep-picture
check_step extras-workflows-github-catalog
check_step extras-workflows-github-options
check_step extras-workflows-github-history
check_step extras-workflows-github-run-last-event
check_step extras-local-servers
check_step extras-skills-list
check_step extras-skills-install
check_step extras-skills-uninstall
check_step extras-skills-set-enabled
check_step extras-skill-library-list
check_step extras-skill-library-delete
check_step extras-skill-learning
check_step extras-skill-learning-update
check_step extras-skill-suggestions-save
check_step extras-skills-github-read
check_step extras-library-folders-read
check_step extras-library-folders-actions
check_step extras-workflow-folders-read
check_step extras-workflow-folders-actions
check_step extras-mcp-access-read
check_step extras-mcp-access-set
check_step extras-usage-credits
check_step extras-crm-overview
check_step extras-crm-customers
check_step extras-crm-payments
check_step extras-crm-activity
check_step extras-crm-apply
check_step extras-crm-source-connect
check_step extras-crm-source-disconnect
check_step extras-crm-sync
check_step extras-crm-settings
check_step extras-crm-set-settings
check_step extras-email-settings
check_step extras-email-set-settings
check_step extras-email-overview
check_step extras-email-list
check_step extras-email-detect
check_step extras-email-add
check_step extras-email-update
check_step extras-email-remove
check_step extras-email-thread
check_step extras-email-apply
check_step extras-email-send
check_step extras-email-enhance
check_step extras-email-save-draft
check_step extras-email-delete-draft
check_step extras-email-templates
check_step extras-email-save-template
check_step extras-email-remove-template
check_step extras-email-save-signature
check_step extras-email-remove-signature
check_step extras-media-approval-credits-settings
check_step extras-media-approval-credits-update
check_step extras-provider-accounts
check_step extras-provider-usage
check_step extras-provider-account-models
check_step extras-provider-account-pool
check_step extras-provider-account-pool-strategy
check_step extras-provider-usage-reset-list
check_step extras-provider-account-sign-in
check_step extras-custom-harness-choice-list
check_step extras-custom-edit-list
check_step extras-custom-harness-list
check_step extras-custom-list
check_step extras-custom-harness-choice-save
check_step extras-custom-harness-choice-update
check_step extras-custom-harness-choice-delete
check_step extras-api-key-state
check_step extras-api-key-set
check_step extras-api-key-clear
check_step extras-api-key-v5-state
check_step extras-api-key-v8-state
check_step extras-runtimes-status
check_step extras-runtimes-v5-status
check_step extras-runtimes-v8-status
check_step extras-runtimes-check
check_step extras-runtimes-cancel
check_step extras-runtimes-download
check_step extras-code-login-start
check_step extras-code-login-v8-start
check_step extras-messaging-overview
check_step extras-password-managers
check_step extras-analytics
check_step extras-agent-analytics
check_step extras-mcp-servers
check_step extras-mcp-servers-save
check_step extras-mcp-servers-toggle
check_step extras-mcp-servers-delete
check_step extras-mcp-servers-test
check_step extras-mcp-sign-ins
check_step extras-mcp-sign-out
check_step extras-mcp-sign-in-start
check_step extras-host-personality
check_step extras-client-focus
check_step extras-whatsapp-status
check_step extras-github-status
check_step extras-onepassword-status
check_step extras-bitwarden-status
check_step extras-local-servers-create
check_step extras-local-servers-delete
check_step extras-workspace-directory
check_step extras-hosted-sites-list
check_step extras-hosted-sites-delete

say "--- extras summary ---"
grep -E '^\[sim\] (PASS|FAIL|SKIP) extras-' "$run/sim.log" || true
extras_pass=$(grep -c '^\[sim\] PASS extras-' "$run/sim.log" || true)
extras_skip=$(grep -c '^\[sim\] SKIP extras-' "$run/sim.log" || true)
extras_fail=$(grep -c '^\[sim\] FAIL extras-' "$run/sim.log" || true)
say "extras: PASS=${extras_pass:-0} SKIP=${extras_skip:-0} FAIL=${extras_fail:-0}"

[ "$sim_ok" = 1 ] && grep -q '^\[sim\] RESULT PASS' "$run/sim.log" && ok "app_sim RESULT PASS" ||
  no "app_sim did not finish cleanly"

if grep -Eiq 'panicked|fatal|thread .* panic' "$run/host.log"; then
  no "host log has a panic/fatal error"
  grep -Ein 'panicked|fatal|panic' "$run/host.log" | tail -n 10
else
  ok "host log clean (no panic/fatal)"
fi

printf '\n'
if [ "$fail" -eq 0 ]; then
  echo "REMOTE E2E PASS"
else
  echo "REMOTE E2E FAILED"
  exit 1
fi
