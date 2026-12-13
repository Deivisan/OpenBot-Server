# Device session 2026-12-12 — peer event gap and deploy of `2ad8e87`

Operational record (PT-BR) of the production pass on the POCO X7 Pro (rodin).
Host: Rust `0.0.5-headless`, commit `2ad8e87` (AArch64 musl, sha256
`826ef7fb2e0591…9db9`), module `0.4`. The Go host stays installed as the
documented rollback.

## Root cause of the blank conversation: per-peer event reset

Symptom: the official app authenticated two peers (`peers=2` on every
reconnect), then failed the new one with `The host event stream has a gap`
(`peer event-gap: expected 1, got 29`) and the open conversation went blank
while the roster kept rendering.

The reset that resyncs a fresh peer's event cursor was tracked per **Signal
connection** (`LoopState::event_reset_pending`). Once the first peer consumed
it, every later peer that became the outbound `events` target received
mid-stream sequences without an `event-reset` and was failed by the client.

Fix (`2ad8e87`): `Shared::events_reset_requested` is armed **before** an
`events` channel enters the outbound registry (`promote_channels`,
`bind_channel`) and consumed right before the next events frame or pending
flush, so each newly promoted peer is preceded by `event-reset{nextSequence}`.
After deploy the app log shows `peer event-reset: after 0, next N` on every
peer switch and zero `event stream has a gap` for the rest of the session.

## Other fixes landed in this pass

| Commit | Fix |
| --- | --- |
| `7a2bafb` | chat completion broadcast once under the send lock; no skipped sequences |
| `91f1df5` | wire capture only when `OPENBOT_HEADLESS_DEBUG_FRAMES=1` (not `0`) |
| `2d1c5ca` | `essential_memory_ids` joins `projection_agent_memories` (no `agent_id` column) |
| `cfaa45b` | `openbotctl` resolves absolute host conf symlinks inside the Arch root |
| `58222b4` | panel memory labels rendered once (`host 14 MB` / `agente 190 MB`) |
| `3d564db` | selftest accepts `agent_state=idle` on the Rust host |
| `7f08825` | runtime snapshots go through the ordered event stream |

## Validation

- Build on `DeiviHome` (cross `aarch64-unknown-linux-musl`): fmt, clippy
  `-D warnings`, workspace tests **735 passed / 0 failed**, smoke PASS,
  acp PASS, `remote-e2e` `REMOTE E2E PASS` with `PASS=463 FAIL=0`.
- Deploy with backup (`previous/`, `module.tar`, `assets.tar`, `openbot.db`
  integrity `ok`, `SHA256SUMS`), atomic install, rollback to Go prepared.
- `openbotctl selftest`: 7 ok, 0 falhas (agent idle accepted).
- Official app: replies `DROIDRUST725` (Comandante Droid), `RUSTMSG725`,
  `RUSTFIX725` and `EVT725` (Mensageiro) persisted in
  `projection_thread_messages` and reflected in the roster previews; debug
  frames showed `turn-started → turn-activity → conversation-delta →
  conversation-invalidated → agents-changed → turn-completed` delivered in
  sequence.
- Device restored: virtual display stopped, `service.adb.tcp.port` empty
  (no 5555 listener), IME list/default unchanged, watchdog running.

## Known app-side behaviour

The conversation view keeps the last scroll anchor when reopened (messages
newer than the anchor are below the fold; the down-arrow jumps to them). The
host serves `conversation-page?limit=…&before/around` correctly (latest 50 by
default, 100 max) and the newest messages are in the page; this is not
counted as a host bug.

## Round 2 — conversation flow, control routes and tool work

Audit of the app's own contracts (`apps/mobile`/`packages/contracts`) against the
host responses found three more peer-killing bugs and the queue/ordering flow:

| Commit | Fix |
| --- | --- |
| `2ad8e87`…`152caa7` | control routes answer **204 empty** like Bun (`interrupt`, `retry-turn`, `queue/cancel|steer|update|reorder`, `reactions`); a 200 JSON body has no v1 response projection and the app failed the peer with `projection is missing` |
| `97968c6` | `GET /v1/messages/search` keys results by **`botId`** (the v1 contract reads `botId`, not `agentId`); the app's search pass killed the peer with `Invalid Team protocol v1 HTTP response` |
| `238f52d` | the queued body carries the 202 `messageId`/delivery id; the turn persists the user row under those ids (the app dedupes its optimistic bubble by them) |
| `238f52d` | `persist_turn_user` bumps `projection_threads.last_event_sequence` and `send_chat` emits `conversation-invalidated` with that revision **before** the answer streams, so the user message appears in order instead of only after the turn (or as a queue-block bubble below the reply) |
| `238f52d` | ACP reader announces held `approval`/`prompt` events on the events bus and `agent-input-resolved` when answered/expired/cancelled; forwards `tool_call`/`tool_call_update` as `turn-progress` |
| `b70a7a4` | the user persist no longer leaves `active_turn_id` behind (turn id only on the runtime snapshot) |

Tests: `held_approval_is_announced_on_the_events_bus`,
`persist_user_message_keeps_queue_ids_and_bumps_the_thread`; workspace
**737 passed**, clippy, smoke/acp and `remote-e2e` (`PASS=463 FAIL=0`) green on
`DeiviHome`. Deployed binary `49303529…` (rev `97968c6`, same bits for `0db3ea1`
which only adds tests), pid 5944, selftest 7/7.

The app lost its foreground to the device keyguard during the live check; the
host side is validated, the remaining visual pass (send → bubble in order →
tool call/approval) needs the phone unlocked with the app open.

## Round 3 — the id the app actually dedupes by

The app's `conversationMessageId(receipt)` returns **`delivery.id`**, not the
receipt's `messageId` (`apps/mobile/src/features/workspace/model/conversation.ts`).
The persisted user row therefore has to use the **queue delivery id** as its
message id, or the optimistic bubble never matches the projected row and shows
the old "Não confirmada" ghost below the answer.

- `aa4fcd7` — `build_queued_entry` reserves one id and uses it for both the
  delivery and the user message; the replayed body carries it into
  `send_chat`/`persist_turn_user`.
- `1c7b4fd` — a queue row reloaded from `projection_queue_deliveries` after a
  restart keeps the receipt ids in the rebuilt replay body (they used to be
  dropped, minting a new id and orphaning the app's bubble).
- `eba872e` — an idle send no longer announces a transient `queued` snapshot
  (the app painted the message in its queue bar while the answer streamed);
  the snapshot is emitted only for a real backlog.
- `a5bae2c` — unit test pinning `entry.id == entry.message_id` and the body keys.

Diagnostic runs proved the chain: queue entry `id == body __openbotQueueMessageId
== persisted projection_thread_messages.message_id`, and the app's outbox row
stores that same id. With the final binary the receipt, the queue row and the
conversation row share one id.

The live UI pass after the final deploy was blocked by the app's own composer
going unresponsive after the long 2000-word/history turns (the host kept
serving: selftest 7/7, no protocol errors in the support log); the id chain was
verified with the diagnostic build plus the queue/core tests.
