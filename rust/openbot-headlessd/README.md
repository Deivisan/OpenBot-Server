# openbot-headlessd — the host in Rust

The OpenBot headless host, rewritten in Rust, keeping the contract the rest of the
project depends on. The **agent stays TypeScript** (`opencode acp`): only the host
process changed.

```
openbot-headlessd 0.0.5  ·  AArch64 musl static 14.4 MB  ·  host PSS ~9.5 MiB idle with a fake ACP
(the real OpenCode agent and the phone were not measured; 1.2 MB / 5 MB / 17-thread figures below are the early small host, 2026-12-06)
```

Measured against the Bun host on the same machine and workload (see
`docs/measured.md`):

| | Bun host | Rust host |
|---|---|---|
| RSS, host process only | 237 MB | **5 MB early host; 9.5 MiB PSS idle with a fake ACP now** |
| Whole tree, with the TS agent | 670–677 MB | **~469 MB** (historical real-agent run) |
| Time to control socket | 2 s | **1 s** |
| Stop (SIGTERM) | 1–3 s | **1 s** |
| Binary / runtime | Bun + 21.8 MB bundle | **14.4 MB AArch64 musl static (0.0.5 local); early host 1.2 MB** |

## Status (2026-12-12)

**135 capabilities advertised** in `GET /v1/compatibility` (122 `-v1` + 13
non-`-v1`), guard PASS **135 capabilities / 248 routes**. 38 contract routes of
official `v0.88.0` (41 of `main`) have no Rust dispatch arm and stay
unadvertised. The **2026-12-12 local review** added the batch unread route and
removed the `absent` key that made the official client expand its baseline; it
reconstructed a compressed protocol-10 peer list so approvals are not
cancelled. The full workspace suite (**723 tests**), Clippy, the remote e2e
(**463 extras**) and the AArch64 musl/GNU smoke + ACP ran green on the owner's
PC. Remote GitHub Actions was not re-run; no remote CI gate is claimed green
at this commit (`docs/compile-handoff.md`). Version of record: **0.0.5**
(Cargo workspace, `module/module.prop` and the local AArch64 bundle); published
binary artifacts are still 0.0.4. **The only validation still pending is on the
phone** (`docs/android-astra-handoff.md`). No daily-use / every-screen
percentage is published anymore — the old "85% / 63%" (and "~90% / ~75%") had
no reproducible measurement. The full measured table lives in the root
[`README.md`](../../README.md#completion), including the retired figures.

(History: on 2026-12-07 this section said 51 capabilities advertised out of the
app's 294 v1 codecs, with providers/MCP admin (45), host admin (30), routine
extras (12), task/thread extras (6) and small UI extras (47) still missing —
those landed in the 2026-12-08 Rust 100% migration; the per-area percentages
from that date were retired with the rest of the unmeasured figures. The "294"
denominator does not reproduce: the 2026-12-11 recount with the guard's method
gives 195 v1 codecs with attributable routes — the contracts declare 306 `-v1`
names in total — and 191 of those 195 fully dispatched (97.9%). See "Rust host
completeness (2026-12-11)" in the root [`docs/measured.md`](../../docs/measured.md).)

## What it implements

The contract is a unix socket with JSON, one line per status field:

### Local control socket

| Route | Returns |
|---|---|
| `GET /v1/status` | `key=value` lines — what `openbot-headless status` and the panel read |
| `GET /v1/health` | `{"ok":true,"version":…,"uptime_s":…}` |
| `GET /v1/metrics` | pid, rss, threads, ram, load, cores |
| `GET /v1/models` | the agent's model list (`availableModels`, `currentModelId`) |
| `POST /v1/model` | `{"value":"provider/model"}` — switches the model for the session |
| `POST /v1/chat` | `{"text":"…","timeout_s":180}` → `{"reply","stop_reason","ms"}` |
| `POST /v1/cancel` | `{"cancelled":bool}` — `session/cancel` to the running turn |
| `GET /v1/logs?n=60` | tail of the host log |

### Remote transport (the phone)

`OPENBOT_HEADLESS_PUBLISH=1` publishes the host and serves the app over the same
protocol the Bun host does, implemented in `remote.rs`, `signal.rs` and `rpc.rs`:

- account session decrypt + host register + Signal ticket + Signal websocket;
- WebRTC answerer (the phone always offers), ICE trickle with pre-answer buffering;
- Ed25519 auth handshake on the `rpc` channel (ticket verified against the
  account's JWKS, claims cross-checked with `peer-ready`, `auth-ready` signed by
  the host key in `openbot-team-server-v2.json`);
- `http.request` RPC — the routes below, dispatched in `src/rpc.rs` against the
  current team-API shapes (no listening port: the dispatch is internal, over the
  WebRTC `rpc` channel);
- `events` channel with contiguous sequencing, live `turn-started` +
  `conversation-delta` streaming while the ACP agent produces text, then
  `turn-completed` / `conversation-invalidated` (or an `error` event on a failed
  turn);
- request idempotency for non-GET calls (replayed within 1000 entries / 4 Mi chars
  instead of re-running a turn).

`docs/rust-remote-protocol.md` is the wire specification this follows, including
the supported-route table (§4.5) and the offline end-to-end harness (§7).

#### RPC routes implemented today

Grouped by area (`<id>` = agent id unless noted otherwise). Anything not listed
here returns an `unsupported_operation` error frame — see "What it does not do
yet" below for the gaps that matter to the app.

**Compatibility / probe**

- `GET /v1/compatibility` → `{appVersion, protocol:{minimum:9, maximum:10},
  capabilities}`. The list is explicit, not baseline-compressed: `absent` would
  make the official app enable its local baseline. The **135 capabilities** are in the Status
  section above; the list lives in `src/rpc.rs` and is the source of truth
  (attachments, turn retry, thread pages/reads/branches/archive,
  tasks, queue, models and steering, sidebar state, memories, routines, pins, message
  delete, context reset, storage, machine metrics, agent/host settings). Peers below
  protocol 9 get `client_update_required` (426).
- `GET /v1/health`, `GET /v1/status` → `{ok:true, status:"ok"}` (RPC aliases,
  distinct from the local control socket).

**Agents**

- `GET /v1/agents` → agent summaries from `projection_agents`.
- `GET /v1/agents/status` → phase (`ready`/`starting`), chat capability
  (`ready`/`setup-required`), browser/computer use `unavailable`,
  `fullAccess:true`, `providers:[]`.
- `POST /v1/agents` → 201, the app's "new agent" flow (thread + agent rows).
- `PATCH /v1/agents/<id>` → 200, profile/runtime edit (name, model, …).
- `DELETE /v1/agents/<id>` → 204 (agent + thread rows; emits `agents-changed`).

**Conversation**

- `GET /v1/agents/<id>/conversation` → latest-messages snapshot.
- `GET /v1/agents/<id>/conversation-page?before=&around=&limit=` → anchored
  page with `references`/`pageInfo`.
- `POST /v1/agents/<id>/messages` `{text, …}` → persists the user message, runs
  the ACP turn, persists the assistant reply, answers 202 with the queued
  receipt `{messageId, deliveries}` only — the reply itself travels on the
  `events` channel and the persisted page.
- `POST /v1/agents/<id>/interrupt` → ACP `session/cancel`,
  `{ok:true, cancelled:bool}`.
- `POST /v1/agents/<id>/retry-turn` and `…/retry-turn/model`
  `{model, reasoningEffort?}` → re-runs the last user message (the `/model`
  variant first applies that model to the agent row); 404 when there is none.
- `POST /v1/agent-context/clear` `{agentId}` → "new chat": rotates the thread
  and drops the ACP session/context.

**Attachments** (bytes over the `files` channel: 100 MiB per file, 250 MiB per
set, sha256 verified)

- `POST /v1/attachments?name=…` with `bodyTransferId` (required) → 201 summary.
- `GET /v1/attachments/<attachment-id>` and `…/preview` → `{status, body:null,
  file:{transferId, name, mimeType, size}}` with the bytes streamed over `files`.
- `DELETE /v1/attachments/<attachment-id>` → 204 (404 when unknown).

**Search / reactions / delete**

- `GET /v1/messages/search?q=&limit=&cursor=offset:<n>` →
  `{results:[{agentId, message}], total, nextCursor}`.
- `POST /v1/agents/<id>/reactions` `{messageId, emoji}` → one emoji per message;
  `emoji:null` clears it.
- `POST /v1/messages/delete` `{messageId}` → deletes the message.

**Read state**

- `GET /v1/agents/conversation-reads` → read states by agent.
- `POST /v1/agents/<id>/conversation/read` `{throughMessageId?}` and
  `…/unread` → the resulting read state.

**Memories**

- `GET|POST /v1/agents/<id>/memories`, `PATCH|DELETE
  /v1/agents/<id>/memories/<memory-id>` (text ≤ 4000 chars; emits
  `memories-changed`).

**Routines** (with a scheduler)

- `GET|POST /v1/agents/<id>/routines`,
  `PATCH|DELETE /v1/agents/<id>/routines/<routine-id>` (emits
  `routines-changed`).
- `POST /v1/agents/<id>/routines/<routine-id>/test` → runs it now, returns the run.
- `GET /v1/agents/<id>/routines/<routine-id>/runs?limit=` → run history.
- A background scheduler (`scheduler_loop`, 30 s tick, spawned with the remote
  host) fires due routines even with no app connected; schedules are evaluated
  in the routine's own timezone (`src/routines.rs`: hourly, daily, weekdays,
  weekly, monthly, advanced/custom cron, interval anchor, once).

**Pins**

- Message pins: `POST /v1/message-pins/list` `{agentId}` and
  `POST /v1/message-pins/set` `{agentId, messageId, pinned}` (emits
  `message-pins-changed`).
- Sidebar pins are part of the UI state below (`/v1/sidebar-pins`).

**Sidebar / UI state** (persisted in `openbot-rust-ui-state.json`)

- `GET|POST /v1/sidebar-folders` (layout snapshot) and
  `POST /v1/sidebar-folders/actions` (create/rename/delete/move/assign/
  move-agent/nest).
- `GET|POST /v1/hidden-agents` and `POST /v1/hidden-agents/set`.
- `GET|POST /v1/agent-colors` and `POST /v1/agent-colors/set`.
- `GET|POST /v1/sidebar-pins` and `POST /v1/sidebar-pins/set|seed`.
- `GET|POST /v1/agent-notification-levels`, `POST …/set` and `POST …/server`.

**Model**

- `GET /v1/agents/models`, `GET|POST /v1/agent-speed/models`,
  `GET|POST /v1/model-steering/list` → the ACP model list in each route's shape.
- `POST /v1/agent-pending-runtime/update`
  `{agentId, provider, model, reasoningEffort?}` → persists the per-agent
  runtime and applies it to the live ACP session. (Locally, the control socket
  keeps `GET /v1/models` / `POST /v1/model`.)

**Tasks** (`agent-tasks-v1`, `agent-queue-task-v1`)

- `POST /v1/agent-tasks/{list,read,start,send,stop,close,reopen}` over
  `projection_agent_threads` (the app's task table: `legacy_task_id`, `origin`,
  `outcome`, `archived_at`, branch provenance, `routine_id`). `start` opens the thread,
  writes the row and runs the turn; `send` posts into it; `stop` interrupts; `close`
  and `reopen` move the state and feed the archive listing.
- `POST /v1/agent-tasks/from-queued-message` `{agentId, deliveryId}` — promotes a queued
  delivery into a task and removes it from the queue, so it cannot run twice.

**Threads** (`agent-threads-v1`, `-pages`, `-reads`, `-branches`, `-archived-threads`, `agent-thread-queue-v1`)

- `read`, `read-older`, `reads`, `rename`, `delete`, `list-archived` (paged),
  `branch`/`branches` with provenance and history copy.
- Per-agent queue: `list`, `reorder`, plus
  `GET|POST /v1/agents/<id>/queue`, `…/queue/{cancel,edit,steer,update,reorder}`.
  An open `queue/edit` session blocks the worker from starting that entry.

**Storage** (`storage-v1`, `storage-disk-v1`, `storage-channel-v1`)

- `POST /v1/storage/{usage,clear,delete-file}` — usage walks off the async runtime;
  `GET /v1/agents/usage` and `…/admin/background-processes/{list,stop}` cover the
  machine side (process list is limited to the host's own descendants).

**Admin settings** (`agent-admin-v1`, `agent-host-settings-v1`, `agent-defaults-v1`,
`agent-instructions-v1`, `agent-session-settings-v1`, `agent-backup-models-v1`,
`agent-folders-v1`, and the per-agent limits)

- `/v1/admin/agents/{settings,host-settings,defaults,instructions,backup-models,folders}`
  with their `/update`, `/choice`, `/save`, `/add`, `/remove`, `/exclude`, `/include`,
  `/browse` routes. `instructions` enforces the codec's expected-hash (409 on a stale
  `expected`); `folders` refuses a path that exposes the host's own user-data in either
  containment direction.
- Limits: `agent-usage-limit-v1` (`list`/`switch`), `agent-memory-limit-v1`,
  `agent-task-limit-v1`, `agent-speed-v1`, `agent-fast-mode-v1`, plus the host-wide
  `…/admin/host/{agent-memory-limit,task-limit}` variants.
- Host config: `prompt-cache-ttl`, `cache-expiry-compaction`, `context-compaction-sizes`,
  `claude-compact-window`, `model-visibility` (+ `listing`), `machine/alerts/update`,
  `timezone/update`.

**Other served routes** (mostly honest stubs, not full surfaces)

- `GET /v1/channels` → `projection_channels` rows with real counters from the channel projections (unread after the read cursor, running tasks, latest-message preview).
- `GET /v1/browser/tabs` → `[]` (no browser headless).
- `GET /v1/remote-screen/capabilities` → `{ready:false, displays:[], …}`.
- `GET|POST /v1/admin/host/update/status` → an up-to-date / remote-updates-
  disabled snapshot only (not host admin).
- `events` channel: `runtime-snapshot-request` is answered with a full
  `runtime-snapshot` event; `event-ack` is advisory and ignored.

`/v1/status` answers **without** the agent, without the chroot and without a
database: if the agent is dead or still starting, the socket still answers. That is
the same promise the Bun host makes.

## How to run it

Build:

```sh
cd rust/openbot-headlessd
cargo build --release          # or: cargo build --release --target aarch64-unknown-linux-musl
```

Use it with the **existing controller** — nothing else changes:

```sh
# /etc/openbot-headless.conf or environment
OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd
OPENBOT_HEADLESS_ACP_BIN=/usr/local/bin/opencode     # default: opencode
```

```sh
openbot-headless start
openbot-headless status --json
openbot-headless logs 40
openbot-headless stop
```

`openbot-headless` launches the binary instead of `bun run …/main.ts`, finds it by
cmdline (`OPENBOT_HEADLESS_HOST_MATCH`), and keeps the same pidfile, lock, log,
watchdog and panel. Going back is one empty variable.

Environment it reads:

| Variable | Default |
|---|---|
| `OPENBOT_HEADLESS_CONTROL_DIR` | `/run/openbot-headless` |
| `OPENBOT_HEADLESS_WORKDIR` | `/opt/openbot` (the ACP cwd) |
| `OPENBOT_HEADLESS_ACP_BIN` | `opencode` (spawned as `opencode acp`) |
| `OPENBOT_HEADLESS_LOG` | unset (enables `/v1/logs`) |
| `OPENBOT_HEADLESS_VERSION` | `0.0.5-headless` |
| `OPENBOT_HEADLESS_WARMUP` | unset (warm the agent at boot); `0` = no agent at boot |
| `OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S` | unset (never stops the agent on its own); seconds of idle before it is stopped |

## Warm-up off / idle shutdown

By default the host warms the agent at boot, so the first turn is fast and
the panel gets the model list immediately — at the cost of the whole tree
sitting at ~500 MB even with nobody chatting. Two knobs trade that RAM for
a slower first turn:

- `OPENBOT_HEADLESS_WARMUP=0` — no agent at boot: the tree stays at ~5 MB
  (host only) until the first turn. The first turn cold-starts the agent
  (`opencode acp` spawn + `session/new`), so it takes longer than usual;
  later turns are unaffected. `/v1/status` reports `agent_state=idle`
  (not `starting`) while the agent is deliberately down, and `config_loaded=0`
  / `models=0` until the first turn.
- `OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=<seconds>` — opt-in idle shutdown:
  the agent is stopped after that many seconds without a turn, and the tree
  falls back to ~5 MB. Unset or `0` (the default) never stops it on its own.
  The reaper never fires mid-turn and the cached model list is cleared on
  stop, so `/v1/models` reads empty until the next turn.

Nothing else has to know about either knob: every turn path — local
`/v1/chat` (plain and SSE), remote `send_chat`, the per-agent queue worker
and the routine scheduler — goes through `ensure_session`, so a scheduled
routine or a queued delivery wakes a stopped agent exactly like a normal
first turn. Cancelling with no agent running is a no-op (`cancelled:false`).

The remote `GET /v1/agents/status` still reports `phase: starting` /
`chat: setup-required` while the agent is down (its values predate the idle
state); the first turn wakes the agent and the values flip to `ready`.

## Requirements (measured, not assumed)

- **The controller passes these for you.** Since the 0.0.4 release, `start` forwards
  `OPENBOT_HEADLESS_ACP_BIN`, `OPENBOT_HEADLESS_WORKDIR` and `OPENBOT_HEADLESS_LOG`
  to the host (both the root and the unprivileged path). Older controllers set only
  `HOME`, `XDG_RUNTIME_DIR`, the user data dir and the model, so the daemon fell back
  to `opencode` on `PATH` and to `/opt/openbot` as the agent cwd — `agent_state=failed`
  and `LocationNotFoundError`. Update `/usr/local/bin/openbot-headless` with the one
  from the release.
- **`OPENBOT_HEADLESS_ACP_BIN`** — point it at the absolute path of the agent
  (`…/provider-runtimes/opencode/linux-arm64/2.4.3/bin/opencode`). Without it the
  daemon resolves `opencode` from its own PATH, which the module's `service.sh` does
  not guarantee. Both paths work; the absolute one is the deterministic one.
- **`OPENBOT_HEADLESS_WORKDIR`** — must be an **existing** directory: it is the
  `cwd` sent in `session/new`. It does **not** need `packages/server-headless`, a
  clone of the repo, or anything else. With a missing directory `/v1/status` keeps
  answering, but `session/new` fails with `LocationNotFoundError` and chat returns
  502 with that message.
- **The host itself needs nothing else** — the binary is static (no glibc, no Bun,
  no Node): it ran with `PATH=/nonexistent` and still answered a turn.
- **Real turns need the agent's own config** (credentials, provider). The host
  writes nothing; the agent writes its session in its userData, exactly as it does
  under the Bun host. For a read-only check, validate `/v1/status`, `/v1/health` and
  `/v1/models` and leave chat for the real switch-over.

## The agent is pluggable (tested)

`OPENBOT_HEADLESS_ACP_BIN` accepts any ACP agent; nothing in the host assumes Bun.
Tested with [ocd](https://github.com/sphinxid/ocd) 0.5.4 (`ocd acp`, opencode
rewritten in Rust): `agent_state=ready`, 490 models, a real turn in 3.8 s, no code
change. Memory is the reason to care: with an empty config the whole tree is 399 MB
against 436 MB for `opencode acp`; with this project's plugin/MCP config ocd is
heavier (1004 MB vs 845 MB) because it runs plugins in its own Bun helper. Numbers
and method in `docs/rust-vs-bun.md`.

## Install from the release

### Local 0.0.5 bundle (2026-12-12 — ready, not published)

`~/Downloads/OpenBot-Server-0.0.5-arm64-local/` contains the validated local
bundle and `SHA256SUMS`. It is the bundle the phone handoff uses; no Git tag or
GitHub release has been created for it.

| Asset | Size | sha256 |
|---|---|---|
| `openbot-module-0.0.5.zip` (KernelSU) | 214,612 B | `283117f0204e0751bdff0e570f178e20396966a9decb646cc088659b65c5e70d` |
| `openbot-server-0.0.5-android-aarch64.tar.gz` (chroot) | 6,193,045 B | `0e89cc59bb1e1f49d1a8b8a33c3cb5a7e3247e8dba50199d1163c808e105f98f` |
| daemon inside the tarball (AArch64 musl) | 14,401,880 B | `91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2` |

### Published 0.0.4 release

The last published release artifacts (0.0.4 — **not** the current 0.0.5
source; no 0.0.5 binaries have been published) were two static binaries, the
updated controller and `install.sh`:

| Asset | Target | Size | sha256 |
|---|---|---|---|
| `openbot-headlessd-0.0.4-aarch64-linux` | aarch64-unknown-linux-musl | 1 157 832 B | `50c0aea1…b0dfcc2` |
| `openbot-headlessd-0.0.4-x86_64-linux` | x86_64-unknown-linux-gnu | 1 212 288 B | `7289f858…0fed56d` |
| `openbot-headless` | controller (not a binary) | — | in `sha256sums.txt` |
| `sha256sums.txt` | — | — | verify with `sha256sum -c` |

The aarch64 build is **statically linked** (`rust-lld`, self-contained musl crt): it
runs in the Arch ARM chroot with no glibc, no Bun and no shared libraries. The
`aarch64` smoke test runs under `qemu-aarch64-static` in CI on every push.

## Safety and lifecycle

- `openbot-headlessd --version` and `--help` print and exit; **any argument is
  handled before binding**, so a typo can never start a second daemon. An unknown
  argument exits 2.
- It **refuses to take a socket from a live host**: if the pidfile points at a live
  process, or if something already answers on `control.sock`, it exits with
  `another host is running (pid …)` instead of replacing it. A stale socket (nobody
  listening) is removed and replaced.
- It writes **`openbot.pid`** in the control dir with its
  own pid and removes it on SIGTERM. That is what makes `openbot-headless stop` find
  it; the updated controller also recognises the `openbot-headles` comm (the 15-char
  `/proc` truncation) so a wrapper that rewrites `argv[0]` cannot hide it.
- `openbot-headless stop` no longer deletes `control.sock`/`openbot.pid` when it does
  not find its own host — that was the path that killed a live Bun host's socket.
- If you start the daemon by hand, use `setsid`: `stop` signals the process group,
  and without `setsid` that group is your shell.
- `/v1/status` also carries `rss_mb` (the whole tree, its historical meaning),
  `host_rss_mb` (the daemon alone) and `tree_rss_mb` (same as `rss_mb`), so the panel
  can show 5 MB for the host while the agent tree is 500 MB.
- `config_loaded=0|1` and `agent_state=starting|ready|failed|idle` are in `/v1/status`.
  The agent session is warmed at start (3 attempts, 5 s/10 s/15 s apart), so the
  panel gets the model list without waiting for someone to chat. With
  `OPENBOT_HEADLESS_WARMUP=0` there is no warm-up: `agent_state=idle` until the
  first turn cold-starts the agent. The panel only treats `starting` as busy and
  `failed` as bad, so `idle` renders as plain online.

## Persistence: what it touches

The daemon's own state is the settings/UI-state stores and the projection
tables it writes for the app (below); it keeps no separate database schema
of its own:

| Path | Read | Written |
|---|---|---|
| `$OPENBOT_HEADLESS_CONTROL_DIR/control.sock` | — | yes (removed on stop) |
| `$OPENBOT_HEADLESS_WORKDIR` | passed to the agent as cwd | no |
| `/var/lib/openbot/.config/OpenBot`, `/var/lib/openbot/OpenBot`, `/data/adb/openbot` | no | no |

That is deliberate: **the host keeps no database of its own, but the remote (RPC)
surface reads and writes the agent's existing projection tables** (`projection_*`
  in the agent's `openbot.db`, via persistent `rusqlite` connections on the
  hot path; direct `sqlite3` spawns still exist in `openbot-features-a`) —
  agents, threads, messages,
reads, attachments, memories, routines/runs, pins and reactions. UI state lives
in its own `openbot-rust-ui-state.json`. The ACP agent keeps using its own
userData exactly as it does today; nothing is migrated.

## Testing on a phone without replacing the working host

Run it beside the current host, on its own control dir, so nothing collides:

```sh
OPENBOT_HEADLESS_CONTROL_DIR=/run/openbot-headlessd-test \
OPENBOT_HEADLESS_WORKDIR=/opt/openbot \
OPENBOT_HEADLESS_ACP_BIN=/usr/local/bin/opencode \
/usr/local/bin/openbot-headlessd &

curl --unix-socket /run/openbot-headlessd-test/control.sock http://x/v1/status
curl --unix-socket /run/openbot-headlessd-test/control.sock -X POST \
  -H 'content-type: application/json' -d '{"text":"responda apenas: ok"}' http://x/v1/chat
```

Do **not** point the controller at it while the Bun host owns `/run/openbot-headless`:
two hosts on one socket directory is the only way to break the module. Switching is
one variable (`OPENBOT_HEADLESS_HOST_BIN`) and switching back is removing it.

## What the app can do today (server mode)

Everything below is served by the host itself, no Bun process involved:

- pair over Signal/WebRTC and stream chat turns (deltas while the agent writes);
- interrupt a turn, retry it (also on a chosen model), send again on a new model;
- attach files (100 MiB each / 250 MiB per set, sha256 verified) and open or
  delete them later; images preview inline;
- create, rename, re-model and delete agents; "new chat" rotates the thread and
  drops the ACP context;
- read conversation pages, search messages, react to and delete messages (also
  task-scoped), pin messages and open the thread window around a pin, read/unread
  state, sidebar folders/pins, hidden agents, colours, notification levels, agent
  memories;
- use the Tasks tab: list/read tasks, start a task (thread + first turn), send into it,
  stop it, close and reopen it, branch a thread, page the archive, and promote a queued
  message into a task;
- manage the agent's own settings: folders, session settings (driven through the ACP
  `configOptions`), per-agent limits, backup models, instructions (`AGENTS.md`), admin
  and host settings, model visibility and inputs;
- create and edit agent routines and run them on schedule (the host's own
  scheduler fires them in the routine's timezone, app connected or not) or on
  demand, with a run history;
- see and clear storage, machine metrics, host timezone, cache/compaction windows and
  the host's own background processes.

## Known rough edges

Found in review, not blocking (none of these loses a message or exposes data):

- settings writes are serialised per section: `settings::mutate`
  (`openbot-core/src/settings.rs:69`) takes the section lock for the whole
  load → mutate → save, so two concurrent `set` calls cannot lose one
  write (test `mutate_serialises_concurrent_increments`).
- `delete_thread` removes the rows this host writes (messages, pins, reads,
  attachments, thread, agent-thread) and the agent-written child tables
  (`projection_turns`, `projection_thread_activities`,
  `projection_thread_read_baselines`, `projection_provider_sessions`, plus the
  legacy `projection_read_baselines` spelling when present) —
  `AGENT_WRITTEN_THREAD_TABLES` (`openbot-core/src/threads.rs:338`), deleted
  explicitly because the persistent connection runs without
  `PRAGMA foreign_keys=ON` and there is no cascade.
- the message queue persists: pending deliveries are mirrored in
  `projection_queue_deliveries` (`openbot-queue/src/queue_store.rs`), so a
  host restart resumes what the app already saw as queued instead of
  dropping it. Nothing is silently retried after a restart without a queue
  entry.
- a cancelled queued turn gives the agent 10 s to unwind before the child is killed; a
  prompt wedged beyond that loses its turn (the app shows the retry card).

## What it does not do yet

The prioritised queue, with the routes and the effort behind each item, lives in
[`ROADMAP.md`](../../ROADMAP.md). The 2026-12-07 gaps below all landed in the
2026-12-08 Rust 100% migration and rounds 2–3; what is left is at the end:

- **Providers, MCP and skills admin** — served: 83 provider-admin pairs under
  `/v1/admin/providers/*`, 18 MCP pairs, 7 skills pairs (distinct (method, path)
  pairs, guard method). Code-login, MCP sign-in OAuth and runtime downloads stay
  honest 400s — they need a browser or a download the headless host has none of —
  and `providers-v1..v8` stay unannounced because they bundle code-login.
- **Host admin** — served: 60 pairs under `/v1/admin/host` (53 in round 2, +6
  round-3 host routes and `key/rotate`). Restart is served but not announced;
  update start/cancel answer an honest refusal because remote updates are disabled.
- **Task and thread extras** — served: agent tasks (`list`/`read`/`start`/`send`/
  `stop`/`close`/`reopen`/`from-queued-message`), thread replies, start/send with
  files, cross-agent thread requests, waits.
- **Routine extras** — served: routine CRUD/runs/test, `routines-once`, flows,
  results, run-command/run-place, pause reasons, quiet answers (decided per run),
  recovery.
- **Channels, connectors, push, browser, live voice, remote desktop** — served as
  honest stubs, not absent: channels over the real projections, connectors as
  honest 400/empty shapes, push as empty shapes, browser tabs `[]`, live voice via
  the provider-account routes, remote screen reporting `ready:false`.
- **Instance transfer, Telegram, watch relay** — not served and not announced: 19
  distinct contract routes in 6 capabilities with zero routes served (measured
  2026-12-11, same guard method; see `ROADMAP.md`).
- **Direct member-to-member routes** (`/v1/direct/*`, `/v1/identity`, `/v1/me`) — a
  single-user host has no members.
- **Wire adapters for protocol 4–8**: peers below protocol 9 get
  `client_update_required` (426) by design.

Everything else the module needs is here and tested: `sh tests/smoke.sh` starts the
host with a nonexistent agent, checks the socket contract and asserts a fast SIGTERM.
`sh tests/remote-e2e.sh` exercises the whole remote path offline (pairing → auth → RPC →
streaming chat → attachment → interrupt) against a fake account/Signal gateway
(`examples/fake_account_signal.rs`) and the app simulator (`examples/app_sim.rs`); see
`docs/rust-remote-protocol.md` §7. `scripts/verify-headless.sh` runs every PC gate in one
command (684 `#[test]`/`#[tokio::test]` markers under
`rust/openbot-headlessd/crates/*/src`, counted by grep 2026-12-11 at
`4b9822a` — smoke, ACP with a fake agent, remote e2e). That gate run is still
owed for the current HEAD on the owner's PC; it is not claimed green.

## Design notes

- `tokio` + `axum` over `UnixListener`, no TLS, no HTTP/2 — the socket is local.
- Turns are scoped per agent/thread (ACP session pool, fix phase 2) with
  Bun-faithful concurrency limits (global by RAM, per-agent, per-thread 1);
  there is no default 180 s turn timeout.
- The agent process is killed with `start_kill` (no await) so SIGTERM cannot get
  stuck behind a warm-up request.
- No polling: nothing wakes up on a timer. `/v1/status` reads `/proc` on demand.
