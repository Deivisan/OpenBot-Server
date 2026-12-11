# Go server-mode review and B8 retest

The base is `b037d2a` on `go`. The shipped Bun rollback uses the fork
at `5221b9a222` (v0.87 base). The v0.88.0 candidate is `5bf596b5ad`,
based on `8d840bf6c5`. Electron shares the Bun backend and Team API;
the installed PC Electron app reports 0.86.0. The archived Rust
implementation at `3896a71` is the control/ACP/WebRTC blueprint.
The [codec inventory](go-parity-inventory.md) and the
[Bun capability ruler](bun-proposed-capabilities.md) cover different
denominators. This review uses the ruler for announcements and the
inventory for per-family implementation status.

The full Go gate passed with 30 tested packages, a Linux/amd64 build,
and 255 capabilities announced in the unsigned dump. The ruler reports
124/135 at protocol 9 and 179/196 at protocol 10, with one bridge-only
capability and two absent markers accounted for. No announcement changed
with the checklist fix. The PC Electron loopback compatibility read
returned HTTP 200 and protocol support 1–10 before the isolated host
test. The compiled host answered health, status and debug capabilities
over its own private Unix socket using a disposable copy of Electron's
SQLite backup. The test disabled scheduled work and denied network
access from the copied instance. With the copy open read-only, the Go
Team API returned a conversation page and resumed a v71 journal cursor
without a reset.

## Coverage and evidence

| Server surface | Go evidence on the PC | Remaining validation or gap |
|---|---|---|
| Process control and persistence | Built host, Unix health/status smoke, SQLite and obk1 compatibility tests. Shape follows Bun controller and Rust host. | PC architecture only. Device boot, thermals, process limits and hardware measurements retain their previous evidence. |
| Account, pairing, WebRTC, auth and RPC | Offline production E2E exercises compatibility, auth, requests, streaming, files, interruption and reconnect. | Real Signal/TURN, CentralAuth and an installed app peer were outside the local simulation. |
| Chat, history, sync, plan, messages and files | Router/codec tests, production plan E2E, selective sync log tests and binary REF tests. Go now accepts both native ACP plans and Rodin todowrite. | B8 visual retest below. Incremental agent-message sync requires the Bun thread journal. Older databases and channel logs still reset to the subscribed window. |
| Agents, settings, tasks, queues, routines, channels and sidebar | SQL/route and daemon tests cover the Go producers. Tasks, thread queue and unread have Go coverage beyond the Bun headless options. Rust supplies route and persistence reference behavior. | App tour for these surfaces, live task-specific plan presentation and routine run-command/WhatsApp producer gating. |
| Host/admin, skills, providers, MCP, marketplace, vault and storage | Capability-to-handler validation and hermetic store/service tests. Account, provider and OS checks gate runtime availability. | Real sign-in/marketplace, credential-backed MCP and vault providers were outside the local tests. Provider runtime remains OpenCode-only. |
| Connectors, push, speech, workflows and email/CRM | Fake relays, ingress, voice endpoints, HTTP adapters and storage/codec checks. | Real WhatsApp link/transport, device push delivery/badge, real speech vendors and account-backed integrations still need a live environment. Core CRM/email announcements and live activity remain gated. |

The remaining in-scope producer gaps are `agent-error-link-v1` (the
supported OpenCode provider supplies no matching link),
`openbot-credits-events-v1` (no credits source), and
`usage-limit-event-v1` (a usage-limit setting exists, but Bun creates the
event from its provider usage-limit gate and reset state). Go still withholds
these capabilities. `gemini-live-voice-v1`, `google-apps-usage-v1`,
`host-shared-instructions-v1`, and `workflow-builder-v1` are also gated
in Bun headless. Electron desktop-only facilities, complete browser control,
hosted sites, wallet, phone feedback sender, media generation and automatic
host updates follow the recorded [scope decisions](go-scope-and-phone-2026-12-09.md).
The tests exercise mocks and fixtures for integrations and do not promote
an announcement based solely on the availability of a handler.

The unsigned ruler has 17 gaps at protocol 10. Alongside the three
missing producers above, it reports three account-dependent announcements
(`agent-publish-v1`, `context-usage-v1`, `conversation-delta-item-type-v1`),
two browser vault takeovers, four excluded surfaces (hosted-site markers,
NEAR payment, phone feedback and remote desktop), and five media
capabilities that require an enabled generator.

## B8 event sequence

Both Bun pins mutate the same `<turnId>:plan` message in `#applyPlan`,
publish the conversation, and emit a runtime snapshot when its derived
step changes. A classic remote peer with runtime snapshots gets
`conversation-invalidated`. A subscribed Bun sync log uses the SQLite
message journal to deliver row upserts. The mobile client in the fork can apply
`conversation-page` directly. A `conversation-delta` carries append-only
text and cannot replace a structured plan. `planSteps` is separate progress
metadata for a claiming peer, with numeric current/total for a plan with at
least two steps and an outstanding item.

Go previously sent a full sync reset and a conversation invalidation for a
changed checklist. Comparison by text hid pending-to-in-progress changes.
Asynchronous todowrite callbacks could also finish out of provider order.
Go now writes the stable row in provider order, compares structured steps,
and uses one chat update path for the peer. A subscribed agent log with the
Bun journal receives a row upsert. A page-based peer receives the published
page on its events channel. The terminal plan and cleared active turn are
persisted before completion sync. The existing runtime-snapshot throttle
remains in place.

Local reproduction commands, from the Go worktree:

```sh
cd go
GOMAXPROCS=2 GOFLAGS=-p=2 go test ./internal/e2e -run '^TestRemoteDaemonPlanStreaming$' -count=1
GOMAXPROCS=2 GOFLAGS=-p=2 go test ./internal/teamapi ./internal/turns ./internal/daemon -run 'Plan|SyncAgentMessages|ConversationOnCompletion' -count=1
cd ..
GOFLAGS=-p=2 scripts/go-gate.sh --full
```

## Physical-device acceptance

Run this after the owner makes a host containing the patch available to the
phone. Use the official installed app with the exact app version, server and
negotiated claims recorded. Choose a chat with enough history to place
the viewport away from both edges.

1. Open the chat on the physical phone. Start recording the screen, keeping
   the keyboard state fixed. Ask the agent to use todowrite to create five
   named test steps, mark each in progress and then complete it, with several
   seconds between updates and the final chat reply held until the end.
2. Observe the latest message window through at least two intermediate
   updates. The same card must appear before the final reply or
   `turn-completed` and show the active and completed step states in order.
   Continue observing while reading earlier history. Record the top visible
   message before an update and after each subsequent update. The viewport
   should keep that anchor while reading and should not jump to the top when
   following the tail. Repeat with the keyboard closed if it was open.
3. Compare with the host's read-only `/v1/debug/peer`, `/v1/debug/events`
   and `/v1/debug/turns` probes on the control socket. Record capability
   claims for `sync-v1`, `conversation-pagination`,
   `agent-plan-steps-v1` and `conversation-delta-item-type-v1`.
   A paginated peer should get live pages or sync updates and no
   plan-driven `conversation-invalidated` between start and completion.
   The terminal page should have `activeTurnId:null` and the same plan ID.
   Record whether the viewport or checklist still fails even when these
   frames arrive. That result distinguishes a renderer defect from a host
   delivery regression.
