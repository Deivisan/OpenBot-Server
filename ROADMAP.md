# Roadmap — Rust host (`rust/openbot-headlessd`)

State at `27a8db5` (audited against the code on 2026-12-07): the remote path is complete
and validated offline (pairing → auth → RPC → streaming chat → attachments → interrupt →
queue), the gate is green, and the host answers **85 % of daily use / 63 % of every
screen**, advertising **59 capabilities** in `GET /v1/compatibility` (`src/rpc.rs:717`).
The four P1-remainder capabilities (task/thread replies, with-files, requests, waits) are
**not** in that array yet — they are in flight and must not be counted until their routes
land.

This file is the queue of what is left, ordered by what a person notices first. It is
not a wish list: every item names the route or the file it touches.

## How to read this

- **P0** — correctness of what already ships. Small, no new surface.
- **P1** — the biggest daily-use hole: the task/thread surface.
- **P2** — the config/admin screens, split in two slices.
- **P3** — optional; decide when the rest is done.
- **Out of scope** — refused on purpose, with the reason.
- **S** ≤ 2 h · **M** ≤ 1 day · **L** several days.

Rule that already holds and must keep holding: **a capability is advertised in
`GET /v1/compatibility` only when every route behind it exists.** The remote e2e now
treats a `SKIP` as a failure, so a route that regresses to `unsupported` breaks the
gate instead of passing silently.

## P0 — solid ground (audited 2026-12-07)

Found in review. None of these loses a message today, but each one is a real trap.
**Audit result: P0.1–P0.10 are done. P0.11 is contradictory in the code — see below.**

| # | Problem | Where | Fix | Effort | Status (evidence) |
|---|---|---|---|---|---|
| P0.1 | `storage::usage` walks the workdir and runs `df` on the async runtime; a huge workdir pins a worker thread | `src/storage.rs` | `spawn_blocking` for the walk and `df` | S | **done** — `usage` hands the walk to `spawn_blocking` (`storage.rs:644`); `disk` runs its `df` probe the same way (`storage.rs:653`) |
| P0.2 | `threads` runs one `sqlite3` process per query (N+1 on many threads) | `src/threads.rs` | cache `table_exists`, batch the reads into one query | S | **done (probe half)** — `existing_tables_checked` resolves every table in one `sqlite3` spawn (`threads.rs:52`) and callers resolve the flag once per operation (e.g. `threads.rs:329`, `threads.rs:552`); the listing joins the registry in a single query (`live_threads`, `threads.rs:209`). **Open remainder:** `list_thread_reads` still loops per thread (`threads.rs:494`) and `thread_read_state` spawns up to three queries per thread (`threads.rs:440`) — batch those into one query with a `LEFT JOIN` if thread counts grow |
| P0.3 | read-state monotonicity is read-then-write in Rust; two concurrent `agent-threads/read` can move the cursor backwards | `src/threads.rs` | put the comparison in the SQL `WHERE` (`last_read_at < ?`) | S | **done** — one UPSERT under `BEGIN IMMEDIATE` (`threads.rs:563`) whose `NOT EXISTS` guard compares the requested order key against the stored cursor in SQL (`threads.rs:573`); `changes()` gates the announcement |
| P0.4 | deleting an **agent** leaks its threads: `DELETE /v1/agents/<id>` removes only `projection_agents` and `projection_threads`, leaving `projection_thread_messages`, `projection_thread_reads`, `projection_pinned_thread_messages` and `projection_agent_threads` orphaned. `threads::delete_thread` already cleans children for one thread — the agent route does not. A `PRAGMA foreign_keys=ON` is a dead end here: the fixtures (`threads.rs:707`, `rpc.rs:6339`) declare no `REFERENCES`, so the pragma would be a no-op | `src/rpc.rs:753` (agent DELETE) | reuse the single-thread cleanup for every thread of the agent inside one `BEGIN IMMEDIATE`; test that deleting an agent leaves zero child rows | M | **done** — the agent route calls `threads::delete_agent` (`rpc.rs:809`); it deletes attachments, pins, reads, messages and registry rows for every thread of the agent inside one `BEGIN IMMEDIATE` (`threads.rs:1122`, script at `threads.rs:1170`), probed in a single spawn (`threads.rs:1128`) |
| P0.5 | a queued turn that fails is dropped from the queue without telling the app; the sync path emits `error` with `turn_failed` + `retry` (`rpc.rs:1960`), the worker only logs (`rpc.rs:1620`) | `src/rpc.rs` worker arm | emit the same frame from the worker, reusing the sync shape | S | **done** — `emit_queued_turn_failure` (`rpc.rs:2357`) emits the sync `error`/`turn_failed` + `retry` shape (and the matching `turn-completed`); the worker calls it on `Failed` when the turn did not already emit one (`rpc.rs:2312`) and on `TimedOut` (`rpc.rs:2325`) |
| P0.6 | if the worker task panics or `send_chat` never returns, `worker_running` stays claimed and the head stays `running` forever — that agent's queue is stuck. The store is in-memory (`queue.rs:52`), so a restart is not the cure and "reap on boot" is meaningless | `src/rpc.rs` `ensure_queue_worker` + `src/queue.rs` | drop guard that releases the worker and resets the entry, plus a per-turn deadline | M | **done (both halves)** — `QueueWorkerGuard` (`rpc.rs:2042`) records cleanup in `Drop` (`rpc.rs:2069`) for the next claim to apply; the per-turn deadline comes from `queued_turn_timeout_s` (`rpc.rs:2086`) and is enforced by `run_queued_turn` (`rpc.rs:2168`) |
| P0.7 | `storage`'s attachment `path` check is lexical (`starts_with` + parent name) | `src/storage.rs` | canonicalise both sides before comparing | S | **done** — `is_deletable_attachment` canonicalises both sides and refuses on any failure (`storage.rs:420`, canonicalise at `storage.rs:422`) |

### P0.8 group — bridge parity with the 2026-12-06 audit

The audit's P0 list was written against the Bun bridge. Verified against
`src/signal.rs` on 2026-12-07: P0.8, P0.9 and P0.10 are done. P0.11 does **not** match
its roadmap line — the code, its tests and `docs/rust-remote-protocol.md` §1.5 all treat
`permission_denied` as terminal, while the comments at `signal.rs:1625` and
`signal.rs:1653` still claim it is deliberately non-terminal. One of the two must give:
either drop `permission_denied` from `signal_error_is_terminal` (`signal.rs:1658`) or fix
the comments and this line to say terminal. Until then P0.11 stays open as a
code/comment contradiction, not as missing behaviour.

| # | Item | Check | Effort | Status (evidence) |
|---|---|---|---|---|
| P0.8 | `peer-ready` with `resumed: true` re-keys the connection by `sessionId` instead of opening a second one | `src/signal.rs` | M | **done** — the `peer-ready` arm re-keys the live connection by `sessionId` (`signal.rs:1464`, via `rekey_connection_by_session`, `signal.rs:691`), covered by tests (`signal.rs:2295`) |
| P0.9 | `hello.goAway = true`; backoff + jitter; 60 s hold on `rate_limited`/1008 | `src/signal.rs` reconnect loop | M | **done** — hello declares `"goAway": true` (`signal.rs:1761`); exponential backoff 1 s→30 s with ±20 % jitter (`signal.rs:1643`, `signal.rs:1673`); fixed 60 s hold for `rate_limited`/1008 (`signal.rs:1645`, `signal.rs:1667`) |
| P0.10 | `ready` deadline (30 s) and periodic `turn-refresh` (4 min) | `src/signal.rs` (`remote.rs` holds no such loop; the socket lives here) | M | **done** — 30 s `READY_DEADLINE` armed at hello and enforced in the 1 s tick (`signal.rs:1648`, `signal.rs:1987`); `turn-refresh` probe every 240 s once ready (`signal.rs:1650`, `signal.rs:1996`) |
| P0.11 | `permission_denied` is not terminal for the host; `host_busy` is | `src/signal.rs` | S | **open — code/comment contradiction:** the handler comment says non-terminal (`signal.rs:1625`) and the doc comment repeats it (`signal.rs:1653`), but `signal_error_is_terminal` lists `permission_denied` (`signal.rs:1661`), the test pins terminal (`signal.rs:2241`) and non-terminal `host_busy` (`signal.rs:2245`), and `docs/rust-remote-protocol.md` §1.5 agrees with the code. Decide which behaviour is intended, then align the losing side (code+test or comments+doc). Note the roadmap line itself may be the stale side: §1.5 documents only the home-move case as non-terminal |

## P1 — the task/thread surface (L)

**Slices 1 and 3 are served** (2026-12-07): the task object, the seven task routes,
the archive listing, branches and queue→task. What remains from slice 2 is replies,
with-files and the request/wait records — the four capabilities listed below that are
still not advertised. The fork has **only the contracts** for this
(`packages/contracts/src/team-protocol/`), no reference implementation, so it was
design + build, not a port.

### What the contract asks for

| Capability | Routes |
|---|---|
| `agent-tasks-v1` | `/v1/agent-tasks/{list,read,start,send,stop,close,reopen}` |
| `agent-thread-replies-v1` | `/v1/agent-threads/send-reply` |
| `agent-thread-files-v1` | `/v1/agent-threads/{start-with-files,send-with-files}` |
| `agent-archived-threads-v1` | `/v1/agent-threads/list-archived` |
| `agent-thread-branches-v1` | `/v1/agent-threads/{branch,branches}` |
| `agent-thread-requests-v1` | `/v1/agent-thread-requests/list` |
| `agent-waits-v1` | `/v1/agent-waits/{list,cancel}` |
| `agent-queue-task-v1` | `/v1/agent-tasks/from-queued-message` |

### Slices

1. **Task core — done.** The task object lives on `projection_agent_threads` (the
   app's own task table: `legacy_task_id`, `origin`, `outcome`, `archived_at`,
   `branch_source_*`, `routine_id`), not a new schema. Seven routes in `src/tasks.rs`;
   `start` opens the thread, writes the row and runs the turn, `send` posts into it,
   `stop` interrupts, `close`/`reopen` move the state.
2. **Files, replies, archive — archive done, the rest open.** `list-archived` pages
   closed tasks; `agent-thread-replies-v1`, `agent-thread-files-v1`,
   `agent-thread-requests-v1` and `agent-waits-v1` are not advertised yet.
3. **Branches, requests, waits, queue→task — branches and queue→task done.** Branch
   links carry `sourceTaskId`/`sourceMessageId`/`throughMessageId` and copy history;
   `/v1/agent-tasks/from-queued-message` promotes a delivery and removes it from the
   queue. The request and wait records are the two open items.

Each slice advertises its capabilities only when its routes are in and covered by a
test (unit + `tests/remote-e2e.sh` where the transport is crossed).

Measured effect: **Threads/tasks/queue 60 % → 74 %**, and the Tasks tab is populated.

## P2 — providers and host admin — REFUSED (2026-12-07)

**Decision: the agent backend is `opencode` and nothing else, and the phone is managed
through the KernelSU panel, `openbotctl` and the module updater.** That removes the two
blocks this section used to plan, without writing a route:

- **providers/MCP/skills (45 codecs)** — `provider-accounts-v1` is sign-in/pool/usage of
  *other* backends (Claude, Codex, Mistral, Antigravity), `custom-provider-*` writes
  hand-made provider definitions, `mcp-v1` edits the agent's MCP servers, `skills-*` and
  `library-folders-*` are the skills marketplace. With one ACP agent those screens have
  nothing to manage: the agent's own config (`opencode.json`) is the source of truth, and
  keys never need to travel to the app.
- **host admin (30 codecs)** — `host-restart`, `host-update`/`release`, `host-appearance`,
  `host-personality`, `host-turn-limits`, `host-voice-model`, `host-key-rotation`,
  `host-signal-home`, `workspace-directory`, `local-servers`, `mac-apps-limit`. The panel
  already does restart/stop/logs/metrics and the module updater does releases; these
  screens would duplicate a surface that exists and is tested on the device.

Kept from the old slice B because they are served and useful: `agent-admin-v1`,
`agent-host-settings-v1`, `agent-defaults-v1`, `agent-instructions-v1`,
`agent-session-settings-v1`, `agent-backup-models-v1`, `agent-folders-v1`, the per-agent
limits, `background-processes-v1`, `storage-channel-v1` and the cache/compaction windows.

What this does to the remaining work: the in-scope queue drops from 140 codecs to **~65**
(routine extras 12, task/thread extras 6, and ~47 small UI/chat ones of which roughly half
are marketplace/app-side and go too). The missing screens drop from ~9 to **2–3**: the
Tasks tab remainder, the routine extras, and chat niceties (notification rules, queue UI,
plan cards). The percentages in `README.md` still measure the app, not this scope, so they
do not move — the *target* does.

## P3 — optional

- **Voice** — `agent-voices-v1` (voice model per agent), live voice and side questions.
  Read the routes first: most of live voice is a client-side audio path, so the host
  may only need the settings half. Estimate after that reading, not before.
- **Channels / connectors** — `GET /v1/channels` already answers from
  `projection_channels`, but nothing populates it. A Telegram/WhatsApp bridge is a
  separate project (the fork ships `packages/whatsapp`), not a route to add here.
- **`attention-queue-v1`** — nice for a phone that runs many agents; depends on P1.

## Out of scope (refused on purpose)

| Item | Reason |
|---|---|
| `desktop` channel, remote screen | a headless host has no screen to share; the capability stays unadvertised |
| `browser-control`, `browser-view` | no engine on the host; a visible page is the opposite of headless |
| protocol 4–8 adapters | peers below protocol 9 get `client_update_required` (426) by design |
| teams, invites, `/v1/direct/*`, `/v1/identity`, `/v1/me` | single-user host; identity is the paired phone |
| CRM, email, vault, analytics, workflows/credits | enterprise surface; nothing here uses it |
| provider/MCP/skills admin (45 codecs) | `opencode` is the only agent backend; its config is the source of truth and keys never travel to the app (P2, 2026-12-07) |
| host restart/update/appearance/personality/turn-limits/voice/key-rotation (30 codecs) | the panel, `openbotctl` and the module updater already own that surface on the device |
| mailbox store writes beyond the projections | the host owns agents, threads, messages, reads, attachments, memories, routines, pins, reactions, UI state — and nothing else |

## Infra, deploy, release

| # | Item | Detail |
|---|---|---|
| I.1 | ~~Rust as the shipped default~~ | **done (2026-12-07)**: `bun/install.sh` seeds `/etc/openbot-headless-rust.conf` and `-bun.conf` and points the live conf at rust when the daemon is installed; `openbot-host-mode` seeds both on demand (and honours `OPENBOT_ROOT`). Covered by the `host mode` block in `scripts/verify-headless.sh`. |
| I.2 | ~~`module/bin/selftest.sh`~~ | **done**: `module/bin/selftest.sh` runs read-only checks after an update (host answers, socket, agent state) and exits non-zero on the first failure |
| I.3 | **Release** | bump version, tag, and run `scripts/verify-headless.sh --fork` so both hosts are green before publishing. Not done on purpose: the batch is local until the owner approves the push |
| I.4 | **Doc mirrors** | `README.md`/`README.pt-BR.md` and `docs/index.html`/`pt-br.html` move together; this roadmap stays single-language unless a PT-BR mirror is asked for |
| I.5 | ~~`docs/rust-vs-bun.md` "Status"/"Why we did not do it"~~ | **done**: the file opens with "Status: the Rust host is the shipped server" and the scoreboard is current |

## Tracking

Order of work: **P1 remainder (replies/with-files/requests/waits) → routine extras → chat/notification niceties → release**, with P3 and I.5
folded in when they are cheap. Each slice is its own branch/worktree, one atomic
`feat`/`fix`/`docs` commit per unit, and the gate (`scripts/verify-headless.sh`) green
before the merge — the same rule that produced `27a8db5`.

| Area | Now | After P1 | After P2 |
|---|---|---|---|
| Transport | 90 % | 90 % | 90 % |
| Day-to-day chat | 93 % | 95 % | 95 % |
| Attachments | 85 % | 90 % | 90 % |
| Agents | 88 % | 95 % | 98 % |
| Sidebar & UI state | 100 % | 100 % | 100 % |
| Search, reactions, pins | 95 % | 95 % | 95 % |
| Threads / tasks / queue | 60 % | ~95 % | ~95 % |
| Server config | 45 % | 45 % | ~85 % |
| Channels, voice, browser, desktop | 5 % | 5 % | 5 % |
| **Daily use** | **80 %** | **~88 %** | **~95 %** |
| **Every screen** | **58 %** | **~65 %** | **~75 %** |

The last two columns are estimates with a stated basis (routes in the contract, screens
that gate on them); the "Now" column is measured against the app.
