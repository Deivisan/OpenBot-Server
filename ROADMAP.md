# Roadmap — Rust host (`rust/openbot-headlessd`)

State at 2026-12-12 (branch `rust`, code `3555fa3`/`7a85c5c` + docs): the
remote path is implemented and was validated offline (pairing → auth → RPC →
streaming chat → attachments → interrupt → queue). **Local PC gates are
green**: 723 release tests, Clippy, remote e2e with 463 extras, and AArch64
musl/GNU smoke + ACP under QEMU. Remote GitHub Actions was not re-run, so no
remote CI gate is claimed. Hosts: Rust on this branch is the host of record; Bun (pinned fork) is
protocol reference/rollback; Go exists on the diverged `go` branch, paused
2026-12-09, no merge/archival decision recorded. The exact final AArch64 binary
already ran **on the phone** in an isolated runtime (4,836 KiB PSS, 10 threads,
10 fds) while the Go host kept serving; app pairing, radio, Doze and reboot are
still the phone gate.
The host advertises **135 capabilities** in `GET /v1/compatibility`
(guard PASS 135/248 in the 2026-12-12 review; 134/217 after fix phase 2;
`rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs`). **38** contract
routes of official `v0.88.0` (**41** of `main`) have no Rust dispatch arm and
stay unadvertised. The older 570/587 route recount and 191/195 codec figure
were measured 2026-12-11 at `0cfe876` against the pinned fork, before the wire
fixes, and are kept as dated history. **The only validation still pending is
on the phone** ([`docs/android-astra-handoff.md`](docs/android-astra-handoff.md)).
No daily-use / every-screen percentage is published anymore: the old
"~90% / ~75%" had no reproducible measurement (see
[`README.md`](README.md#superseded-figures)).
The 2026-12-07 batches (task/thread remainder, routines, chat/UI) landed, and the
2026-12-08 Rust 100% migration added providers/MCP/skills admin and host admin; each
with a unit test and a `remote-e2e` step; the queue persists pending deliveries and
`scripts/check-capability-routes.py` fails the gate when an advertised capability misses a
route.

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
**Audit result: P0.1–P0.11 are done — see below.**

| # | Problem | Where | Fix | Effort | Status (evidence) |
|---|---|---|---|---|---|
| P0.1 | `storage::usage` walks the workdir and runs `df` on the async runtime; a huge workdir pins a worker thread | `src/storage.rs` | `spawn_blocking` for the walk and `df` | S | **done** — `usage` hands the walk to `spawn_blocking` (`storage.rs:644`); `disk` runs its `df` probe the same way (`storage.rs:653`) |
| P0.2 | `threads` runs one `sqlite3` process per query (N+1 on many threads) | `src/threads.rs` | cache `table_exists`, batch the reads into one query | S | **done** — `existing_tables_checked` resolves every table in one `sqlite3` spawn (`threads.rs:52`) and callers resolve the flag once per operation; the listing joins the registry in a single query (`live_threads`, `threads.rs:215`). Read states are batched too: `batch_thread_read_states` (`threads.rs:484`) answers every thread in one `sqlite3` spawn (VALUES list + newest-reads-row resolution + the same two scalar subselects), so `list_thread_reads` (`threads.rs:585`) is one live-threads query + one batch query, and `thread_read_state` (`threads.rs:571`) rides the batch (one spawn, zero state on DB failure). **Superseded 2026-12-11 (round 2, `4d610e0`): the hot path no longer spawns at all — reads go through a persistent `rusqlite` connection (`crates/openbot-rpc/src/rpc.rs`, "Persistent `rusqlite` connections"); the single-spawn batching above is the fallback shape. Direct `sqlite3` spawns still exist in `openbot-features-a`.** |
| P0.3 | read-state monotonicity is read-then-write in Rust; two concurrent `agent-threads/read` can move the cursor backwards | `src/threads.rs` | put the comparison in the SQL `WHERE` (`last_read_at < ?`) | S | **done** — one UPSERT under `BEGIN IMMEDIATE` (`threads.rs:563`) whose `NOT EXISTS` guard compares the requested order key against the stored cursor in SQL (`threads.rs:573`); `changes()` gates the announcement |
| P0.4 | deleting an **agent** leaks its threads: `DELETE /v1/agents/<id>` removes only `projection_agents` and `projection_threads`, leaving `projection_thread_messages`, `projection_thread_reads`, `projection_pinned_thread_messages` and `projection_agent_threads` orphaned. `threads::delete_thread` already cleans children for one thread — the agent route does not. A `PRAGMA foreign_keys=ON` is a dead end here: the fixtures (`threads.rs:707`, `rpc.rs:6339`) declare no `REFERENCES`, so the pragma would be a no-op | `src/rpc.rs:753` (agent DELETE) | reuse the single-thread cleanup for every thread of the agent inside one `BEGIN IMMEDIATE`; test that deleting an agent leaves zero child rows | M | **done** — the agent route calls `threads::delete_agent` (`rpc.rs:809`); it deletes attachments, pins, reads, messages and registry rows for every thread of the agent inside one `BEGIN IMMEDIATE` (`threads.rs:1122`, script at `threads.rs:1170`), probed in a single spawn (`threads.rs:1128`) |
| P0.5 | a queued turn that fails is dropped from the queue without telling the app; the sync path emits `error` with `turn_failed` + `retry` (`rpc.rs:1960`), the worker only logs (`rpc.rs:1620`) | `src/rpc.rs` worker arm | emit the same frame from the worker, reusing the sync shape | S | **done** — `emit_queued_turn_failure` (`rpc.rs:2357`) emits the sync `error`/`turn_failed` + `retry` shape (and the matching `turn-completed`); the worker calls it on `Failed` when the turn did not already emit one (`rpc.rs:2312`) and on `TimedOut` (`rpc.rs:2325`) |
| P0.6 | if the worker task panics or `send_chat` never returns, `worker_running` stays claimed and the head stays `running` forever — that agent's queue is stuck. The store is in-memory (`queue.rs:52`), so a restart is not the cure and "reap on boot" is meaningless | `src/rpc.rs` `ensure_queue_worker` + `src/queue.rs` | drop guard that releases the worker and resets the entry, plus a per-turn deadline | M | **done (both halves)** — `QueueWorkerGuard` (`rpc.rs:2042`) records cleanup in `Drop` (`rpc.rs:2069`) for the next claim to apply; the per-turn deadline comes from `queued_turn_timeout_s` (`rpc.rs:2086`) and is enforced by `run_queued_turn` (`rpc.rs:2168`) |
| P0.7 | `storage`'s attachment `path` check is lexical (`starts_with` + parent name) | `src/storage.rs` | canonicalise both sides before comparing | S | **done** — `is_deletable_attachment` canonicalises both sides and refuses on any failure (`storage.rs:420`, canonicalise at `storage.rs:422`) |

### P0.8 group — bridge parity with the 2026-12-06 audit

The audit's P0 list was written against the Bun bridge. Verified against
`src/signal.rs` on 2026-12-07: P0.8, P0.9 and P0.10 are done. P0.11 was closed the
same day: the original line was stale — it claimed `permission_denied` must be
non-terminal for the host, but the code, its test and `docs/rust-remote-protocol.md`
§1.5 all pin it as terminal, and the only non-terminal case in that section is
`permission_denied` during a home move (§1.6), not the bridge handler. The
comments at `signal.rs:1625` and `signal.rs:1656` now say terminal, matching the
behaviour.

| # | Item | Check | Effort | Status (evidence) |
|---|---|---|---|---|
| P0.8 | `peer-ready` with `resumed: true` re-keys the connection by `sessionId` instead of opening a second one | `src/signal.rs` | M | **done** — the `peer-ready` arm re-keys the live connection by `sessionId` (`signal.rs:1464`, via `rekey_connection_by_session`, `signal.rs:691`), covered by tests (`signal.rs:2295`) |
| P0.9 | `hello.goAway = true`; backoff + jitter; 60 s hold on `rate_limited`/1008 | `src/signal.rs` reconnect loop | M | **done** — hello declares `"goAway": true` (`signal.rs:1761`); exponential backoff 1 s→30 s with ±20 % jitter (`signal.rs:1643`, `signal.rs:1673`); fixed 60 s hold for `rate_limited`/1008 (`signal.rs:1645`, `signal.rs:1667`) |
| P0.10 | `ready` deadline (30 s) and periodic `turn-refresh` (4 min) | `src/signal.rs` (`remote.rs` holds no such loop; the socket lives here) | M | **done** — 30 s `READY_DEADLINE` armed at hello and enforced in the 1 s tick (`signal.rs:1648`, `signal.rs:1987`); `turn-refresh` probe every 240 s once ready (`signal.rs:1650`, `signal.rs:1996`) |
| P0.11 | ~~`permission_denied` is not terminal for the host; `host_busy` is~~ — **the line was wrong**: `permission_denied` is terminal, `host_busy` is not | `src/signal.rs` | S | **done** — the comments now match the code: the handler (`signal.rs:1625`) and the doc comment (`signal.rs:1653`) list `permission_denied` as terminal alongside `session_revoked`/`authentication_required` (`signal.rs:1660`), and the test pins terminal (`signal.rs:2243`) with non-terminal `host_busy` (`signal.rs:2247`); `docs/rust-remote-protocol.md` §1.5 agrees and reserves the non-terminal case for a home move (§1.6). No behaviour change: comments and this line only |

## P1 — the task/thread surface (L)

**All three slices are served** (2026-12-07): the task object, the seven task routes,
the archive listing, branches, queue→task, replies, with-files, the request list and the
wait records. The fork has **only the contracts** for this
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
2. **Files, replies, archive — done.** `list-archived` pages closed tasks;
   `agent-thread-replies-v1`, `agent-thread-files-v1` and
   `agent-thread-requests-v1` are advertised (`agent-waits-v1` was un-announced
   in round 3 — served, but no producer opens a wait on this host), validated
   in `src/thread_send.rs` /
   `src/thread_requests.rs` / `src/waits.rs` and exercised by the remote e2e.
3. **Branches, requests, waits, queue→task — done.** Branch links carry
   `sourceTaskId`/`sourceMessageId`/`throughMessageId` and copy history;
   `/v1/agent-tasks/from-queued-message` promotes a delivery and removes it from the
   queue. Requests are derived from the live queue; waits persist in
   `projection_agent_waits` (no producer opens one yet, so the list is honestly empty
   and `cancel` answers 404 for an unknown id).

Each slice advertises its capabilities only when its routes are in and covered by a
test (unit + `tests/remote-e2e.sh` where the transport is crossed).

Effect with P1 closed: the Tasks tab is populated (tasks/threads/replies/with-files/requests/waits all served). The old "~95 %" figure had no reproducible measurement and is retired with the other unmeasured percentages; measured numbers stay in `docs/measured.md`.

## P1.5 — capability coverage and producers (audited 2026-12-07)

Measured against the pinned fork: **546 route literals** in `team-protocol`, of which
**210 survive** the refused families. A second audit (2026-12-07) checked *every* route of
every advertised capability and found four holes (`agent-memories-v1` page/selection/
inclusion and `agent-fast-mode-v1` models); they are served now, and
`scripts/check-capability-routes.py` (wired into `scripts/verify-headless.sh`) keeps that
class of bug from coming back. The remaining in-scope surface is grouped by *whether the
host has a producer for it*:

| Area | Routes / capability | Producer |
|---|---|---|
| ~~Agent access~~ **done** | `agent-access-v1` (`/v1/agent-access`, `/set`) | agent settings store |
| ~~Chat colors~~ **done** | `chat-colors-v1` | settings store |
| ~~Unread counts~~ **done** | `conversation-unread-from-v1` | `projection_thread_reads` + messages |
| ~~File search~~ **done** | `conversation-file-search-v1` | message/attachment projections |
| ~~History delete~~ **done** | `chat-history-v1` (channel routes → honest 404) | thread cleanup |
| ~~Pending prompts~~ **done** | `pending-prompts-v1` — held `session/request_permission` calls projected as question cards | pending registry (`src/pending_registry.rs`) |
| ~~User files~~ **done** | `storage-user-files-v1` | attachment/draft store |
| ~~New chat / builtin memory~~ **done** | `agent-new-chat-v1`, `agent-builtin-memory-v1` | agent settings store |
| Custom agents | `custom-agents-v1` → **honest 400**, not advertised (the Bun host does the same without a spawner) | no spawner |
| ~~Thread search~~ **done** | `thread-message-search-v1` | message projections |
| ~~Memory pages~~ **done** | `agent-memories-v1` page/selection/inclusion + `DELETE` clear-all | `projection_agent_memories` + `agent_memory_selections` |
| ~~Fast-mode models~~ **done** | `agent-fast-mode-v1` `/models` → `{models: []}` (ACP has no service tiers) | ACP model cache |
| ~~Approvals~~ **done** (`pending-approval-v1`; `phone-feedback-v1` still open) | `pending-approval-v1` — held `session/request_permission` calls, read + respond routes | pending registry (`src/pending_registry.rs`) |
| ~~Context compaction~~ **done** (round 3) | `context-compact-v1` announced | host-side handoff rotation; `compact-availability` reports the true value |
| Queue window | `queue-window-v1` | **no route**: the contract only marks the capability; the snapshot already carries `position` |
| Model visibility kept | `model-visibility-kept-v1` | **no producer**: `kept()` filters the app's model registry by `listing === "kept"`; the ACP catalog carries no `listing` metadata, so the only honest answer is an empty list — the capability stays unadvertised |
| Notification rules | `notification-rules-v1` | **served but not announced** (4 routes): the rules only make sense with push (§5.6, lane running); this host has no push sender or registration store yet |

**No producer, so never advertised until one exists:** `ui-blocks-v1`/`agent-task-ui-blocks-v1`/`ui-block-*` (agent tool calls),
`context-usage-v1` (token accounting),
`routine-results-whatsapp-v1`, `agent-activity`/`conversation-unread`/`queue-window`
route variants that only aggregate analytics. (`queue-hold-v1`, `agent-background-work-v1`
and `routine-quiet-answers-v1` left this list in round 2 — they are announced with a
producer, see `792992f`.)

The remaining unadvertised capability files belong to families still in progress
(channels/push, desktop/browser/protocol, CRM/email/workflows/credits/mailbox — lanes
running) or to refused families (marketplace install/publish, events/webhooks,
feedback). Local servers, audit,
safe mode and connectors left this list on 2026-12-08 — they are served now (HA-4, HA-6,
HA-8, routes-400-fix). Round 2 delivered the bulk of the in-progress families
(connectors, sign-in relay/OAuth, import/export/transfer, workflows media/CRM/email,
host/misc/provider — 126 new dispatch arms); what is left unserved is 17 routes
(instance-transfer family 12, telegram 3, watch-relay 2), all unadvertised
(measured 2026-12-11 at HEAD `0cfe876`, same guard method as `README.md`).
Round 3 then landed the code-100% batch: context compaction and side questions
real and announced, instance-transfer summary/export served unannounced, and
`agent-waits-v1` un-announced for lack of a producer — 147 advertised then; fix phases 1–2 later un-announced no-consumer capabilities down to **134** (guard PASS 134/217).

## P2 — providers and host admin — REVERSED (2026-12-08, Rust 100%)

**Decision 2026-12-07: refused. Decision 2026-12-08 (owner): migrate everything to Rust,
including what P2 refused.** The agent backend stays `opencode` (its config is the source
of truth, keys never travel to the app), but the host now serves the admin screens for it,
and the phone's own admin surface too. Both blocks landed in the Rust 100% migration:

- **providers/MCP/skills (45 codecs)** — provider settings/default/use/environment/
  detection/model-sources, provider accounts (honest empty/400s), custom providers CRUD,
  MCP servers CRUD + probe, skills admin/library/learning, library folders, mcp-access.
  Code-login, MCP sign-in OAuth and runtime downloads stay honest 400s (they need a
  browser or a download the headless host has none of) and `providers-v1..v8` stay
  unannounced because they bundle code-login.
- **host admin (30 codecs)** — `host-restart` (served, unannounced until validated on the
  device), `host-update`/`release` (release announced; update start/cancel honest 400 —
  no install path), `host-appearance`, `host-personality`, `host-turn-limits`,
  `host-voice-model` (settings real, change honest 400 — no voice engine), `host-signal-home`,
  `workspace-directory`, `local-servers` (registry), server audit, host analytics (real
  activity aggregation, unannounced — token/cost has no producer yet). `host-key-rotation`
  stays blocked on the keystore decision; instance transfer stays a separate project.

Kept from the old slice B because they are served and useful: `agent-admin-v1`,
`agent-host-settings-v1`, `agent-defaults-v1`, `agent-instructions-v1`,
`agent-session-settings-v1`, `agent-backup-models-v1`, `agent-folders-v1`, the per-agent
limits, `background-processes-v1`, `storage-channel-v1` and the cache/compaction windows.

What this does to the remaining work: with providers and host admin done, the in-scope
queue is the §5.6–§5.10 areas (channels/push/voice, desktop/browser/protocol,
CRM/email/vault/workflows/credits/mailbox, security, release/docs) plus the producer-less
capabilities (`ui-blocks-v1`/
`context-usage-v1` need agent tool-call data; `host-analytics` token/cost needs ACP usage
capture), which stay unadvertised until a source exists instead of shipping a hollow field.
The percentages in `README.md` measure the app, so they move as those areas land — the
*target* is now 100%.

## P3 — optional

- **Voice** — `agent-voices-v1` (voice model per agent) and live voice. The live-voice
  routes exist but answer honest 400 (no voice engine, no audio path — see
  `src/live_voice.rs`); the live-voice account is always null. Side questions left
  this list in round 3: real (disposable tool-less agent process) and announced.
  Most of live voice is a client-side audio path, so the host may only need the settings
  half. Estimate after that reading, not before.
- **Channels / connectors** — `GET /v1/channels` already answers from
  `projection_channels`, but nothing populates it. A Telegram/WhatsApp bridge is a
  separate project (the fork ships `packages/whatsapp`), not a route to add here.
- ~~**`attention-queue-v1`** — nice for a phone that runs many agents; depends on P1.~~ **done (round 2)** — announced, `POST /v1/attention-queue/list` served.

## Out of scope (refused on purpose)

| Item | Reason |
|---|---|
| `desktop` channel, remote screen | a headless host has no screen to share; the capability stays unadvertised |
| `browser-control`, `browser-view` | no engine on the host; a visible page is the opposite of headless |
| protocol 4–8 adapters | peers below protocol 9 get `client_update_required` (426) by design |
| teams, invites, `/v1/direct/*`, `/v1/identity`, `/v1/me` | single-user host; identity is the paired phone |
| mailbox store writes beyond the projections | the host owns agents, threads, messages, reads, attachments, memories, routines, pins, reactions, UI state — and nothing else |

(Providers/MCP/skills admin and host admin left this table on 2026-12-08 — the Rust 100%
migration serves them; see P2 above. CRM/email/vault/workflows/credits/mailbox is in
progress under the same migration, not refused.)

## Infra, deploy, release

| # | Item | Detail |
|---|---|---|
| I.1 | ~~Rust as the shipped default~~ | **done (2026-12-07)**: `bun/install.sh` seeds `/etc/openbot-headless-rust.conf` and `-bun.conf` and points the live conf at rust when the daemon is installed; `openbot-host-mode` seeds both on demand (and honours `OPENBOT_ROOT`). Covered by the `host mode` block in `scripts/verify-headless.sh`. |
| I.2 | ~~`module/bin/selftest.sh`~~ | **done**: `module/bin/selftest.sh` runs read-only checks after an update (host answers, socket, agent state) and exits non-zero on the first failure |
| I.3 | **Release** | Local 0.0.5 bundle is ready (module ZIP + chroot tarball + `SHA256SUMS`; `module/module.prop` now 0.0.5). Still pending: the phone gate, then tag/publish — published binaries remain 0.0.4. Do not tag before the device report (`docs/RELEASES.md` §1.4). Remote CI has not been re-run; local gates are green (723 tests, Clippy, e2e 463 extras, ARM64 musl/GNU) |
| I.4 | **Doc mirrors** | `README.md`/`README.pt-BR.md` and `docs/index.html`/`pt-br.html` move together; this roadmap stays single-language unless a PT-BR mirror is asked for |
| I.5 | ~~`docs/rust-vs-bun.md` "Status"/"Why we did not do it"~~ | **done**: the file opens with "Status: the Rust host is the shipped server" and the scoreboard is current |

## Tracking

Order of work: **§5.6–§5.10 areas (channels/push, desktop/browser/protocol, CRM/email/
vault/workflows/credits/mailbox, security, release/docs) → release**, with P3 folded in
when it is cheap. Each slice is its own branch/worktree, one atomic
`feat`/`fix`/`docs` commit per unit, and the gate (`scripts/verify-headless.sh`)
run before the merge. The 2026-12-12 local run is green on the PC; the device
gate in [`docs/android-astra-handoff.md`](docs/android-astra-handoff.md) is the
only validation still owed.

| Measure | Now (2026-12-12, 135 capabilities; official `v0.88.0` contracts) |
|---|---|
| Capabilities advertised in `GET /v1/compatibility` | 135 (122 `-v1` + 13 non-`-v1`: 10 markers + `local-providers`, `local-providers-v2`, `local-providers-v3`); guard PASS (135 capabilities, 248 routes) |
| Dispatch arms (`dispatch_part1`–`4`) | 716 (method, path) pairs parsed by the guard |
| Contract routes with a dispatch arm | 571 / 609 distinct (93.8%); 38 without. On `main`: 569 / 610 (41 without). Structural match only |
| v1 codecs fully dispatched | 191 / 195 with attributed routes (97.9%) — last recount at `0cfe876`, not re-run |
| Local PC suite | 723 release tests, Clippy, e2e 463 extras, ARM64 musl/GNU smoke + ACP (2026-12-12) |
| Phone gate | **pending** — the only validation left |

The "After P2" column is gone: P2 was reversed on 2026-12-08 (Rust 100%) and its target is
now the whole app — 100%. The "Now" column is measured against the app; channels/voice/
browser/desktop is the remaining gap (lanes running). The old per-area percentages
(Transport 90%, chat 95%, agents 94%, …, daily use ~90%, every screen ~75%) were
retired 2026-12-10 with the rest of the unmeasured figures — see
[`README.md`](README.md#superseded-figures).
