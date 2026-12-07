# Roadmap — Rust host (`rust/openbot-headlessd`)

State at `bcc528d` (2026-12-07): the remote path is complete and validated offline
(pairing → auth → RPC → streaming chat → attachments → interrupt → queue), the gate is
green (`cargo build`, 70 unit tests, smoke 26, acp, remote-e2e, `VERIFY PASS`), and the
host answers **80 % of daily use / 58 % of every screen**.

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

## P0 — solid ground

Found in review. None of these loses a message today, but each one is a real trap.

| # | Problem | Where | Fix | Effort |
|---|---|---|---|---|
| P0.1 | `storage::usage` walks the workdir and runs `df` on the async runtime; a huge workdir pins a worker thread | `src/storage.rs` | `spawn_blocking` for the walk and `df` | S |
| P0.2 | `threads` runs one `sqlite3` process per query (N+1 on many threads) | `src/threads.rs` | cache `table_exists`, batch the reads into one query | S |
| P0.3 | read-state monotonicity is read-then-write in Rust; two concurrent `agent-threads/read` can move the cursor backwards | `src/threads.rs` | put the comparison in the SQL `WHERE` (`last_read_at < ?`) | S |
| P0.4 | deleting an **agent** leaks its threads: `DELETE /v1/agents/<id>` removes only `projection_agents` and `projection_threads`, leaving `projection_thread_messages`, `projection_thread_reads`, `projection_pinned_thread_messages` and `projection_agent_threads` orphaned. `threads::delete_thread` already cleans children for one thread — the agent route does not. A `PRAGMA foreign_keys=ON` is a dead end here: the fixtures (`threads.rs:707`, `rpc.rs:6339`) declare no `REFERENCES`, so the pragma would be a no-op | `src/rpc.rs:753` (agent DELETE) | reuse the single-thread cleanup for every thread of the agent inside one `BEGIN IMMEDIATE`; test that deleting an agent leaves zero child rows | M |
| P0.5 | a queued turn that fails is dropped from the queue without telling the app; the sync path emits `error` with `turn_failed` + `retry` (`rpc.rs:1960`), the worker only logs (`rpc.rs:1620`) | `src/rpc.rs` worker arm | emit the same frame from the worker, reusing the sync shape | S |
| P0.6 | if the worker task panics or `send_chat` never returns, `worker_running` stays claimed and the head stays `running` forever — that agent's queue is stuck. The store is in-memory (`queue.rs:52`), so a restart is not the cure and "reap on boot" is meaningless | `src/rpc.rs` `ensure_queue_worker` + `src/queue.rs` | drop guard that releases the worker and resets the entry, plus a per-turn deadline | M |
| P0.7 | `storage`'s attachment `path` check is lexical (`starts_with` + parent name) | `src/storage.rs` | canonicalise both sides before comparing | S |

### P0.8 group — bridge parity with the 2026-12-06 audit

The audit's P0 list was written against the Bun bridge. Verify each one in
`src/remote.rs` / `src/signal.rs` before assuming it is done; `resumed` is **not**
handled today (`grep resumed src/` is empty), so at least that one is open.

| # | Item | Check | Effort |
|---|---|---|---|
| P0.8 | `peer-ready` with `resumed: true` re-keys the connection by `sessionId` instead of opening a second one | absent in `remote.rs` | M |
| P0.9 | `hello.goAway = true`; backoff + jitter; 60 s hold on `rate_limited`/1008 | `src/signal.rs` reconnect loop | M |
| P0.10 | `ready` deadline (30 s) and periodic `turn-refresh` (4 min) | `src/remote.rs` | M |
| P0.11 | `permission_denied` is not terminal for the host; `host_busy` is | `src/signal.rs:1568` treats it as fatal today | S |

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

## P2 — providers and admin

The app gates **31 capabilities this host does not advertise**, 16 of them `provider-*`.
The domestic filter removes the enterprise ones; what is left is genuinely useful at
home, because the providers and the agent defaults are configured on this host.

### Slice A — providers and models (M)

| Capability | Why it matters here |
|---|---|
| `providers-v2` … `providers-v8` | API-key state/set/clear, code-login start/submit/cancel, runtime status/download/cancel/check-updates |
| `provider-accounts-v1`, `provider-account-keys-v1`, `provider-account-code-v1`, `provider-account-api-keys-v1`, `provider-account-pool-v1`, `provider-account-pool-strategy-v1`, `provider-use-v1`, `provider-default-v1`, `provider-environment-v1`, `provider-sign-out-v1`, `provider-usage-reset-v1` | account switching and usage on the phone |
| `agent-model-inputs-v1` | which models take image/PDF |
| `model-visibility-v1` | which models appear in the picker |
| `prompt-cache-ttl-v1`, `prompt-cache-ttl-pi-v1` | cache lifetime per provider |
| `context-compaction-sizes-v1`, `claude-compact-window-v1`, `cache-expiry-compaction-v1` | compaction sizes |
| `acp-registry-v1` | install/remove ACP agents |
| `custom-agents-v1`, `custom-provider-harness-v1`, `custom-provider-edit-v1` | hand-written agent/provider definitions |

Keys never enter git: they live in `userData` with `0600`, and only the shape is
mirrored in `Banco-Api/config-templates/opencode/`.

### Slice B — agent and host settings (M)

| Capability | Routes |
|---|---|
| `agent-admin-v1` | `/v1/admin/agents/settings[/update]` (access, autoApprove) |
| `agent-host-settings-v1` | `/v1/admin/agents/host-settings[/update]` (computerUse, allowAutomation, busyMessageMode) |
| `agent-defaults-v1` | `/v1/admin/agents/defaults[/update,/choice]` |
| `agent-instructions-v1` | `/v1/admin/agents/instructions[/save]` (AGENTS.md / CLAUDE.md, expected-hash) |
| `agent-session-settings-v1` | `/v1/admin/agents/session-settings[/set,/reset]` |
| `agent-backup-models-v1` | `/v1/admin/agents/backup-models[/update]` |
| `background-processes-v1` | `/v1/admin/background-processes/{list,stop}` |
| `agent-usage-limit-v1`, `agent-memory-limit-v1`, `agent-task-limit-v1`, `agent-speed-v1`, `agent-fast-mode-v1` | per-agent limits and speed |
| storage channel files (`storage-channel-v1`) | listing of the files a channel owns (the codec has no quota route) |

Everything above is served. Measured after the batch: **Server config 45 % → 62 %**,
**every screen 58 % → 63 %** (the remaining share is Slice A and the screens P3 lists).

Known gap, recorded because it is invisible on the wire: the settings stores
(`session-settings.json`, `agent-settings.json`, `limits.json`, …) load, mutate and save
without a per-file lock, so two concurrent `set` calls can lose one write. The fix belongs in
`settings.rs` as a serialised `mutate`, not as a lock in every route.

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
| mailbox store writes beyond the projections | the host owns agents, threads, messages, reads, attachments, memories, routines, pins, reactions, UI state — and nothing else |

## Infra, deploy, release

| # | Item | Detail |
|---|---|---|
| I.1 | **Rust as the shipped default** | `openbot-host-mode` requires `/etc/openbot-headless-rust.conf` and `-bun.conf` and symlinks `openbot-headless.conf` to the chosen one, but the repo ships **neither file** — on a fresh device `openbot-host-mode rust` answers "sem rust.conf". Add both templates (rust = the `HOST_BIN` line, bun = without it) and have the installer default to rust. Docs already say Rust is the default; the install path does not yet make it true. |
| I.2 | ~~`module/bin/selftest.sh`~~ | **done**: `module/bin/selftest.sh` runs read-only checks after an update (host answers, socket, agent state) and exits non-zero on the first failure |
| I.3 | **Release** | bump version, tag, and run `scripts/verify-headless.sh --fork` so both hosts are green before publishing. Not done on purpose: the batch is local until the owner approves the push |
| I.4 | **Doc mirrors** | `README.md`/`README.pt-BR.md` and `docs/index.html`/`pt-br.html` move together; this roadmap stays single-language unless a PT-BR mirror is asked for |
| I.5 | ~~`docs/rust-vs-bun.md` "Status"/"Why we did not do it"~~ | **done**: the file opens with "Status: the Rust host is the shipped server" and the scoreboard is current |

## Tracking

Order of work: **I.1 → P2A (providers/MCP admin) → P1 remainder (replies/files/requests/waits) → host admin → release**, with P3 and I.5
folded in when they are cheap. Each slice is its own branch/worktree, one atomic
`feat`/`fix`/`docs` commit per unit, and the gate (`scripts/verify-headless.sh`) green
before the merge — the same rule that produced `bcc528d`.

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
