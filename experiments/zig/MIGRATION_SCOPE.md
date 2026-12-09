# Migration Scope — OpenBot Headless Host → Zig (Front F3)

> Study input: `/mnt/data-android/media/0/Download/openbot-zig-investigation.md` §5.
> Baseline verified during this front (2026-12-08): this worktree is branch
> `ideias-zig` at `2db64f5`; the shipped Bun host is the fork clone
> `~/Projetos/openbot-0850` (`headless-server-mode-0850` @ `5221b9a222`, pin
> confirmed by `git rev-parse`); the controller is `bun/openbot-headless` in
> this repository; Rust is **archived** (branch `rust`), Go is in progress on
> branch `go` — neither is the shipped host, and neither is a code base a Zig
> host could reuse. They appear below only as scope precedent (what had to be
> built once already, and what was deliberately excluded).
>
> Paths below are relative to the fork root unless prefixed `server:` (this
> repository, `OpenBot-Server`). Line numbers were read, not inferred.

## Ground rules for the classification

- **P0** — a Zig host without it is not *functional and compatible*: the phone
  app cannot pair/authenticate/chat, the panel/controller cannot drive it, or
  it would corrupt/reject state the current Bun host created.
- **P1** — parity with the current Bun host (pin `5221b9a222`, wave2 complete):
  surfaces the app uses today that a P0 host can honestly refuse (capability
  unannounced → honest 400) but that full replacement requires.
- **P2** — future/optional; nothing in today's deployed flow breaks without it.
- **OUT** — out of scope for this migration: preserved externally (controller,
  module, agent binary, cloud), or declared non-features of the headless host.

Deployment nuance that shapes several rows: **the host does not run on bare
Android.** It runs as user `openbot` inside an Arch Linux ARM chroot on the
POCO X7 Pro (`docs/measured.md:7-9`: KernelSU Next, Arch chroot, Bun 1.4.5).
The KernelSU module (boot, watchdog, WebUI panel, `openbotctl`) and the bash
controller (`server:bun/openbot-headless`) are the Android-facing layer and
stay external to the host binary — the controller already launches *any*
executable that speaks the same contract via `HOST_BIN`
(`server:bun/openbot-headless:46-48,225-227,291-294`). Therefore "Android"
items below mean *chroot-Linux file-system/process reality* (`/run/...` 0700
runtime dir, `/proc/meminfo`, service-user paths), not Android APIs, Bionic
targets, Termux, or `aarch64-linux-android`. Screencap/`/proc/1/root` access
is operator debugging tooling (`AGENTS.md`, "Debugging no aparelho"), not host
runtime — OUT for the Zig binary.

Effort scale (relative, one competent engineer, excluding F4 dependency
evaluation): **baixo** = days; **médio** = 1–3 weeks; **alto** = 1–3 months;
**muito alto** = flagship, a quarter or more, dominated by surface area or an
unavoidable external stack.

## Summary table

| Subsystem | Priority | Effort | Dominant cost / unavoidable dep (flagged for F4) |
|---|---|---|---|
| CLI & lifecycle (host process) | P0 | baixo–médio | Signal/shutdown ordering; bash controller itself is OUT (reused) |
| Control socket (`ServerMode`) | P0 | baixo | HTTP/1.1 over unix socket + `key=value` lines; Zig std plausible |
| HTTP/JSON — Team API core routes | P0 | alto | Route handlers + auth/capability negotiation; std HTTP plausible |
| HTTP/JSON — full Team API parity | P1 | muito alto | ~161 route modules, 380 codec files, 4,248-line server |
| Configuration (env + conf compat) | P0 | baixo | Same env names/defaults; no new config format |
| Logs / diagnostics | P0 | baixo | stdout→file, rotation is controller-side; debug-frames flag |
| Process supervisor | P0 | médio–alto | ACP child + DB child (or in-process), pipes/reaping/shim probe |
| ACP client (single flavor: opencode/Rodin) | P0 | alto | Streaming session state machine, cancel/resume; agent binary external |
| Signal client | P0 | alto | WS client + register/ticket flow + reconnect; TLS dep |
| Authentication (central + local team) | P0 | alto | HTTPS client, JWT ES256/JWKS, Ed25519 identity, encrypted session store |
| WebRTC (host bridge) | P0 | **muito alto** | Whole ICE/DTLS/SRTP/SCTP stack; `libdatachannel` C candidate |
| RPC (DataChannel dispatch/framing) | P0 | médio–alto | v2 framing + error/limits mapping onto Team API handlers |
| Events | P0 core / P1 full | alto | Per-peer capability-filtered sequences, reset/backpressure |
| Files (HTTP ranges + DataChannel transfer) | P0 | médio–alto | Chunked transfer w/ SHA-256, spool limits; std fs/crypto plausible |
| Chat/agent core | P0 | alto | Send→stream→interrupt over ACP; minimal agent/thread/message stores |
| Chat/agent full surface | P1 | muito alto | Queue semantics, memories, waits, retries, search… (`agent-service.ts`: 9,077 lines) |
| Persistence — SQLite core compat | P0 | alto | Existing `openbot.db` in-place takeover; `sqlite3` C candidate |
| Persistence — full schema/stores parity | P1 | muito alto | Every store + migration the TS code owns |
| Android environment (chroot reality) | P0 compat / P2–OUT rest | baixo | Paths + `/proc/meminfo` only; module/watchdog/panel OUT |
| Routines & tasks | P1 | alto | Own scheduler (tz, fires w/o app), records/flows/once/webhooks |
| Browser control (functional) | OUT | — | Declared discard today: honest refusals are the parity (P0 stub in HTTP row) |
| Remote screen / remote desktop | OUT (P2 skeleton) | — | `remoteDesktopReady: false` today; channel label binding only |
| Voice — STT + voice models | P1 | médio–alto | Honest-refusal core is cheap; real engines are external addons |
| Voice — live voice | OUT | — | Owner decision (#23 removed): Codex gone from device, flag off = unannounced |
| Voice — TTS/speech | OUT (P2) | — | No route consumer exists in the host today |
| Push notifications | P1 | médio | Registration store + relay send; FCM/relay external |
| Vault & password managers | P1 | médio–alto | Encrypted-at-rest store format compat; crypto dep |
| Connectors (GitHub/messaging/channels) | P1 | médio–alto | Honest disconnected shapes cheap; real flows need accounts/relay |
| Skills / marketplace (local library) | P1 | médio–alto | Bundle zip install into workspaces; zip dep candidate |
| Extras (dashboard/sidebar/imports/templates) | P1 | médio | File stores + import staging; zip dep candidate |
| Providers/MCP admin long tail | P2 | alto–muito alto | Only `opencode` is used on device; credential-envelope *format* is P0 compat |
| Electron/Chromium surfaces, mobile-connect QR | OUT | — | `getMobileConnectHost: () => null` today (`main.ts:1236`) |

**Hardest subsystem: WebRTC (host bridge)** — the only P0 row whose cost is a
whole protocol stack with no Zig-stdlib answer, and the one where hermetic
loopback success proves least about real-network behaviour (see its entry).

## Per-subsystem scope

### CLI & lifecycle — P0 (host process) / OUT (controller)

The bash controller (`server:bun/openbot-headless`) owns start/stop/restart,
flock, manual-stop, watchdog interplay and status JSON; it launches the host
with an explicit environment array and confirms boot by polling the control
socket until it answers with an `account=` line
(`server:bun/openbot-headless:270-300,304-328`). That layer is reused as-is —
the Zig binary replaces only what `HOST_BIN` points at. Inside the host,
lifecycle means: env-driven boot (`main.ts:32-35,58-66`), control-socket-first
then Team-API-then-background-init order (`main.ts:1252-1265`), never stealing
a live socket (`main.ts:101-121`), and an ordered SIGINT/SIGTERM/SIGHUP
shutdown that stops remote publish, the Team API, connectors, tables, voice,
push, control socket and auth, then removes the socket file (`main.ts:1392-1429`).
Effort is baixo–médio: signals, an exit path that cannot hang, and log lines
the controller/operator greps. Risk: shutdown *ordering* against half-torn-down
state (the API must stop accepting work first, `main.ts:1397-1400`). Integration
note for whoever wires `HOST_BIN`: the controller's process adoption matches
`comm` names `bun|openbot-headles|openbot-headless` (15-char truncation,
`server:bun/openbot-headless:70-102`) and `HOST_MATCH` cmdlines (`:50`) — a Zig
binary name needs one additive entry there during integration, not host code.
**Validate:** `quality-gates.ts` gates 5 (boot ≤10 s), 8 (single instance),
9 (SIGTERM removes socket, no hang); `connectors-check.ts` item 5 (SIGTERM
cleanliness); controller `status`/`is-active` against the Zig host.

### Control socket — P0, baixo

This is not a custom framing protocol: it is HTTP/1.1 over a unix socket whose
bodies are `key=value` lines (`src/main/server-mode.ts`). Routes:
`GET /v1/status`, `POST /v1/login/start|verify|claim`, `POST /v1/name`,
`POST /v1/mobile-connect`, `POST /v1/logout` (`server-mode.ts:245-270`), with a
4 KiB body cap → `413 too_large` (`server-mode.ts:20,400`), the runtime
directory required private/owned-by-service-user (`server-mode.ts:102`), socket
mode `0600` (`server-mode.ts:132`), and memory figures **in bytes** (`#memoryLines`,
`server-mode.ts:279-292`) — the panel multiplies from MiB again, so units are
contract. The controller consumes exactly `GET /v1/status` via
`curl --unix-socket http://openbot/v1/status` and parses `account=`, `server=`,
`host_impl=`, `turn_limit=`, `agent_state=`… (`server:bun/openbot-headless:177-188,371-500`;
start confirmation greps `^account=` at `:309`). Two corrections to older docs:
the current Bun `ServerMode` does **not** serve `/v1/metrics|models|logs` on
this socket (that was the archived Rust host) — don't port what isn't there;
and `mobile-connect` exists as a route but its host hook is `null` today
(`main.ts:1236`), so it is P2-dormant, not P0. Zig stdlib plausibly suffices
(unix stream + hand-rolled minimal HTTP/1.1 request parsing). **Validate:**
`quality-gates.ts` gates 5–8 (boot, `/v1/status` native keys + memory in bytes,
p50 <10 ms, single-instance); `cli.ts` (`status|login|logout`) as a second
consumer; `openbot-headless status --json` end-to-end.

### HTTP/JSON — Team API: core P0 (alto), full parity P1 (muito alto)

The Team API is an HTTP server bound to loopback (`listenLoopback`,
`team-api-server.ts:472,906-979`) behind bearer-token auth, with a
`/v1/compatibility` handshake, protocol-version and per-capability negotiation,
hidden-agent filtering, rate limits, and honest `400` when a client announces a
capability the host has no handler for (the pattern every `*-check.ts` boot
proves). Its scale is the scope problem: the server file alone is 4,248 lines,
`src/main/team-api/` holds ~161 route/dependency modules, and
`packages/contracts/src/team-protocol/` holds 380 codec files
(`TEAM_API_ROUTES` itself is small — `packages/contracts/src/team-api-routes.ts:9-132`
— the *codecs* behind the side-routes are the mass). The WebRTC peer does not
invent a second API: it forwards RPC payloads as HTTP to
`http://127.0.0.1:<teamApiPort>` (`team-webrtc-host-peer.ts:790-795,912`) and
bridges the events WebSocket the same way (`:1044`). A Zig host may collapse
that internal hop, but then it owns route/status/limit semantics directly —
either way the handlers are the cost. P0 core = `compatibility`, `identity`,
local auth (`/v1/auth/*`, `/v1/join/*` minimal), agents list/status/models,
conversation/messages/interrupt/retry/queue-cancel, events WS upgrade
(`team-api-server.ts:916-960`), and the honest-refusal shapes for everything
else. The hard parts are not JSON (Zig std parses it) but semantics: capability
gating per peer, UTF-16 string limits (the 2026-12-08 device bugs: wire limits
are JS `.length` units — count UTF-16 code units, never bytes/chars), and
error-code fidelity. **Validate:** every `packages/server-headless/scripts/*-check.ts`
boots this server and logs in over loopback — they are ready-made oracles per
slice (see Validation matrix); `free-model-turn.ts` drives the real
`POST /v1/agents/{id}/messages` route (non-hermetic: live free gateway).

### Configuration — P0, baixo

There is no config file format to migrate: the controller sources
`/etc/openbot-headless.conf`, then passes an explicit env allow-list to the host
(`server:bun/openbot-headless:25-52,270-290`) — `OPENBOT_HEADLESS_{USER_DATA,CONTROL_DIR,WORKDIR,LOG,MODEL,PROVIDER,ACP_BIN,PUBLISH,SIGNAL,DEBUG_FRAMES}`,
`OPENBOT_OPENCODE_PATH`, `HOST_BIN`, service-user vars. The host reads the same
names (`main.ts:32-66,1279-1297,1356-1358`). P0 = honour exactly these names
and defaults (empty `MODEL` = do not pin/never rewrite the user's agent model,
`server:bun/openbot-headless:42-45`), including `OPENBOT_HEADLESS_PUBLISH=0`
(loopback-only, the offline harness) and `DEBUG_FRAMES`. Structured config
*files inside userData* belong to Persistence, not here. **Validate:** all
`*-check.ts` boots run on scratch env/userData — config compat is exercised by
construction; add a boot-diff against the env list above.

### Logs & diagnostics — P0, baixo

Host logging is stdout/stderr lines (`account=…`, `remote=online host=…`,
`agents=ready`, `model=… agent=…`) captured by the controller into an
append-only log file with 2 MB rotation (`server:bun/openbot-headless:254-260`);
`openbot-headless logs` is a tail. The one load-bearing diagnostic feature is
`OPENBOT_HEADLESS_DEBUG_FRAMES=1` forcing `[signal] app-in/app-out kind=…`
lines for frame forensics (controller forwards it,
`server:bun/openbot-headless:290`; `AGENTS.md` debugging section). Team-API
sync logs under `userData/logs/{remote,update,providers,agents,main}`
(`main.ts:337-343`) are P1. Zig stdlib suffices (line-buffered writes; no
logging framework needed; keep secrets out of lines — tickets/tokens never
printed, per `push-check.ts` header). **Validate:** boot checks assert on
captured output; debug-frames is a manual/device procedure, marked as such.

### Process supervisor — P0, médio–alto

The host supervises: (1) the ACP agent child (opencode, or Rodin via the
`/var/lib/openbot/bin/opencode-rodin` shim — the shim exists because
`parseOpencodeVersion` accepts only `opencode vX.Y.Z` while Rodin prints
`ocd v… (opencode 2.4.5)`; `AGENTS.md` state-known), resolved via
`OPENBOT_OPENCODE_PATH` or newest-runtime scan (`main.ts:39-58`); (2) the
SQLite database host child speaking frozen JSON-lines over stdio
(`packages/server-headless/src/headless-database-host.ts:1-11`, gate 12) —
a Zig host should simply link SQLite in-process and *not* replicate this
child, but must then serve the same shared-tables tool surface to the agent;
(3) voice fork children (P1, `headless-voice-host.ts`). The 60 s watchdog
respawn is module-side and OUT. Zig `std.process.Child` + pipes plausibly
suffice; the real work is lifecycle correctness: env scrubbing (controller
already passes an explicit array — the host must not leak its own env into the
agent), pipe-drain discipline (a child filling stderr must never deadlock;
cf. `headless-voice-host.ts:35-40`), reaping, and the version-probe shim
contract above. **Validate:** `quality-gates.ts` gate 12 (tables child
round-trip), `free-model-turn.ts` tool turn (model → tool router → supervisor
→ database host), `voice-check.ts` item 5 (fork adapters never hang).

### ACP — P0 single-flavor (alto), full flavor parity P1/likely OUT

ACP is JSON-RPC over the agent child's stdio, via `@agentclientprotocol/sdk`
in TS (`src/backend/acp-client.ts`, 6,134 lines: initialize, `session/new`/
load/resume, prompt streaming as `session/update` notifications, permission &
elicitation callbacks, cancel, model `configOptions`, history replay, subagent
folding, steering). The deployed device uses exactly one flavor — opencode
(Rodin binary) as the only provider (`main.ts:1356-1358` default provider
`opencode`; `AGENTS.md`: "só provider opencode"). P0 = that flavor's happy
path plus cancel/interrupt and session resume semantics sufficient for
restart survival; antigravity/other flavors are P1 at best and arguably OUT
for this device. The agent binary itself is external — never migrated.
**Validate:** honestly, there is **no hermetic ACP `*-check.ts`** in
`packages/server-headless/scripts/`: `free-model-turn.ts` is the end-to-end
oracle but touches the live free gateway (shape oracle, not hermetic). The
fork's many `scripts/acp-*-e2e.ts` (permission-stop, stale-turn-restart,
subagents, turn-stall…) are the parity checklist for P1; P0 needs a fake-agent
stdio harness built for the purpose (gap flagged, not hidden).

### Signal — P0, alto

Remote reachability starts offline: register the host with the account
(`POST /v2/remote/hosts/register`), take a Signal ticket
(`POST /v2/remote/hosts/{id}/ticket`), then hello on the Signal WebSocket as
`host` with the ticket and stay multiplexed
(`packages/server-headless/src/headless-remote-host.ts:1-15,170-225`).
Reconnect is internal and opinionated: 1 s→30 s backoff, 30 s ready deadline,
rate-limit hold 60 s, terminal codes (`session_revoked`,
`authentication_required`, `host_busy`, close code 4000) stop retrying, TURN
credentials refresh on an interval, and signal-home probing moves away after
three failures (`headless-webrtc-bridge.ts:74-90`, `headless-remote-host.ts:118-158`).
Zig work: a WebSocket *client* (manual framing over std HTTP client is
plausible) plus TLS to the signal endpoint — the TLS stack is the flagged
external dependency (F4). **Validate:** `headless-remote-host-check.ts` —
fake account + fake Signal server proving register-once, ticket use, hello,
`ready → online`, and reconnect-on-drop; hermetic and directly reusable as the
Zig oracle spec.

### Authentication — P0, alto

Two layers, both load-bearing. **Central (cloud) auth:** obk1 session persisted
through the file-key secret-storage cipher (`main.ts:381-392` stores;
`quality-gates.ts` gates 3/4/11 prove cipher round-trip, session restore, and
credential-envelope reload across instances), `registerRemoteHost` and
`issueRemoteHostTicket` (`central-auth-manager.ts:658,824`), and remote-session
ticket verification as JWT **ES256** against the account JWKS
(`/.well-known/jwks.json`, audience-checked, cached, with
`ERR_JWKS_NO_MATCHING_KEY` → refetch-and-retry-once,
`central-auth-manager.ts:1312-1428`). **Local team auth:** `TeamStore` owner
login/invites/session tokens plus the host's Ed25519 identity keypair generated
and stored in `openbot-team-server-v2.json` (`team-store.ts:442-458,1789-1797`;
identity proof at `team-api-server.ts:1458-1464`), with key rotation support
(`team-store.ts:651-716`). Format compatibility is P0-critical in both layers:
a Zig host that cannot read the existing encrypted session/credential files or
the existing Ed25519 identity silently signs the device out and rewrites its
remote identity. Dependencies to flag for F4: TLS client, ES256 verify
(ECDSA-P256+SHA-256), Ed25519 — Zig `std.crypto` may cover the primitives;
JWT/JWKS plumbing is own code either way. **Validate:** `quality-gates.ts`
gates 3, 4, 11; `headless-remote-host-check.ts` (register/ticket);
`push-check.ts` item 4 (no identity → named failure, not a crash);
every `*-check.ts` boot login.

### WebRTC — P0, muito alto (hardest subsystem)

Host-role only: the phone always offers; the host answers, binds **four**
DataChannels (`rpc`, `events`, `files`, `openbot.remote-desktop.signal.v1`),
decodes v2 framing and emits data (`headless-webrtc-bridge.ts:1-50`). Today
this is `werift` 0.29.0, a pure-TypeScript WebRTC stack
(`packages/server-headless/package.json:24`), replacing Chromium's
`RTCPeerConnection`. The Zig host must supply SDP offer/answer, ICE gathering
against STUN/TURN servers delivered by Signal, DTLS handshake (cert fingerprint
bound into the authenticated session — the "vínculo com DTLS" of study §5),
SRTP/SCTP transport, SCTP message-size negotiation (`remoteMaxMessageSize`,
64 KiB fallback, protocol ceiling — `headless-webrtc-bridge.ts:51-74`), send
drain/backpressure (1 MiB buffered-amount-low, 60 s drain timeout, `:85-90`),
ICE-restart handling, and ghost-peer reaping (`CLIENT_RECONFIRM_MS`, `:56-60`).
There is no credible Zig-stdlib answer; the candidate is `libdatachannel` (C,
typically over OpenSSL) — flagged for F4, not evaluated here. Writing
ICE/DTLS/SCTP from scratch is not a scope option. **Validate:**
`webrtc-bridge-check.ts` is an excellent hermetic oracle (local Signal server +
werift client playing the phone: hello→ready→peer-ready→offer/answer→ICE→four
channels→v2 framing), and `quality-gates.ts` runs it in the fork gate — but it
proves loopback interop, not NAT/TURN behaviour on real networks; device
pairing against the real app remains the acceptance gate that no hermetic
check replaces.

### RPC — P0, médio–alto

"RPC" here is the DataChannel carrying the same Team API request/response
payloads the loopback HTTP server serves (peer forwarding,
`team-webrtc-host-peer.ts:790-912`); there is no separate method registry to
port beyond the v2 framing (`encodeTeamWebRtcPayload`/`TeamWebRtcPayloadDecoder`,
`headless-webrtc-bridge.ts:43`), frame ceilings, and the mapping of handler
errors to wire errors with the same status codes/limits (§5's "métodos,
parâmetros, respostas, erros e limites" are the Team API's). Effort is
médio–alto *on top of* the HTTP/JSON handlers — counted separately here only
to avoid double-counting handler work in the table. Auth rule that must
survive any transport collapse: a client whose `rpc` channel is not open
cannot survive (`headless-webrtc-bridge.ts:268-271`); post-auth-only flush and
peer-scoped failure isolation are device-proven bugs (2026-12-08, `AGENTS.md`:
auth failure closes only the peer, never the Signal socket; pending `rpc`
purged on disconnect). **Validate:** `webrtc-bridge-check.ts` (framing +
channels), `headless-remote-host-check.ts` (peer lifecycle).

### Events — P0 core (alto), full parity P1

Events ride both the DataChannel `events` channel and the loopback
WS `/v1/events` (256 KiB payload cap, `team-api-server.ts:686,819`; upgrade
auth via `openbot-token.` subprotocol, `:916-960`). The expensive part is not
transport but the per-peer view: every event is re-encoded/filtered against
that peer's protocol version and declared capabilities
(`team-api-server.ts:2064-2121` and dozens of similar gates), hidden agents
excluded, plus sequencing/reset semantics (device-proven: `event-reset`
with `nextSequence` before a peer's first event; held events flush to push on
path loss and drop on reconnect — hooks at `main.ts:1178-1187`). Zig needs an
own sequenced queue with replay/reset and backpressure; stdlib has no opinion
to reuse. **Validate:** partial today — `voice-check.ts` item 6 (events socket
with declared capability), `push-check.ts` item 3 (turn-completed → push),
`webrtc-bridge-check.ts` (channel open). There is **no dedicated events
oracle**; parity work must derive one from the contracts (gap flagged).

### Files — P0, médio–alto

Two distinct paths. (1) Loopback HTTP: attachments/workspace/shared files with
Range reads (`src/main/team-api/route-files.ts:70-164`,
`attachment-ranges-v1`). (2) DataChannel transfer protocol v2
(`src/main/team-webrtc-file-transfer.ts`, 998 lines): 60 KiB chunks, ack every
1 MiB, SHA-256 manifest + verify-on-complete (`:20,180,610`), spool
reservations capped by `TEAM_PROTOCOL_V2_MAX_FILE_BYTES/SET_BYTES`, transfer
resume window 10 min, stopped-transfer watch 60 s. Zig stdlib plausibly
suffices for the mechanics (`std.fs` streaming + `std.crypto` SHA-256); the
cost is protocol fidelity (control frames, resume, abort). Imports reuse this
path: chunked agent-import uploads land in `userData/agent-import-uploads`
(`main.ts:1119-1125`). **Validate:** `extras-check.ts` item 6 (zip import
round-trip), `skills-check.ts` (bundle.zip publish/install), bridge check for
channel plumbing; no dedicated file-transfer `*-check.ts` exists — derive
from the v2 codec (gap flagged).

### Chat/agent — core P0 (alto), full surface P1 (muito alto)

The Bun host reuses the *real* `AgentService` (`src/backend/agent-service.ts`,
9,077 lines) and `AcpClient` — a Zig host reuses nothing and must reimplement
the semantics the app drives daily: agents roster, threads/conversations,
turns with streamed deltas mapped to events, interrupt, retry (incl. on-model),
queue (cancel at minimum for P0; edit/steer/reorder for P1), reactions,
memories, pins, search, waits/prompts/approvals, plan cards, usage. The
archived Rust host is the calibration precedent: reaching "85% of daily use"
took 82 announced capabilities and a full audit cycle (`AGENTS.md` state-known,
2026-12-07) — in a mature ecosystem. P0 core is therefore deliberately
narrow: model pin/roster-minimum, list agents, conversation read+page+read
state, send message → ACP stream → events, interrupt, basic retry, models from
ACP session setup. **Validate:** `free-model-turn.ts` (plain reply turn + tool
turn end-to-end; non-hermetic), boot halves of `skills/extras/vault/connectors`
checks (roster/login only). Chat semantics beyond one turn have **no hermetic
oracle today** — the fork's `scripts/agent-*-e2e.ts` / `acp-*-e2e.ts` suites
are the P1 checklist, and a fake-ACP harness is prerequisite work.

### Persistence (SQLite) — core compat P0 (alto), full parity P1 (muito alto)

State lives in `userData/openbot.db` (`OpenBotDatabase`/`AgentStore`/
`MailboxStore`, `main.ts:279-285`) plus the shared-tables database served
through the supervisor/DB-host child (`node:sqlite` `DatabaseSync`,
`src/backend/agent-data/agent-database-host.ts:4,99-135`) with schema-version
gating via `PRAGMA user_version`, `trusted_schema = OFF`, page-count caps,
authorizer allow-lists, busy-timeout and hot-journal rollback handling
(`:113-135,321-401`). The takeover requirement is concrete: the controller
already reads `projection_agents.model` from the live DB with
`sqlite3 … mode=ro` as a status fallback (`server:bun/openbot-headless:448-450`)
— the schema is a cross-host contract, and a Zig host must open a
Bun-created DB in place, read/write the P0 stores, and refuse newer schemas
honestly. Zig has no stdlib SQLite; the `sqlite3` C amalgamation is the
unavoidable candidate (F4). The P1 tail is every store the TS owns (threads,
tasks, memories, routines, waits, pins, baselines, provider sessions…) plus
its migrations — the fork carries a `*-migration.test.ts` beside nearly every
store, which is the honest size signal. JSON-file state rides along:
`openbot-team-server-v2.json` (TeamStore), provider-credentials envelope,
sidebar/dashboard/library/pins stores (`main.ts:297-310,385-392`) — format
compat for these is P0 wherever Auth/Chat core touches them.
**Validate:** `quality-gates.ts` gates 11 (credential envelope reload) and 12
(TABLES create/insert/select), `vault-check.ts` item 4 (encrypted file
round-trips a restart), `free-model-turn.ts` (reads back `agent-data.db` after
a tool turn).

### Android environment — P0 path-compat only (baixo); rest P2/OUT

Scoped per the deployment nuance above: the host needs chroot-Linux realities
only — service-user home `/var/lib/openbot`, runtime dir
`/run/openbot-headless` mode 0700 (`server:bun/openbot-headless:190-194`),
`/proc/meminfo` for memory level and `turn_limit` (2/8/16 by RAM tier,
`main.ts:234-259` — the same figures `status --json` publishes), and
`HOME`/`XDG_RUNTIME_DIR` from the controller's env (`:270-277`). Thermal,
battery, `getprop` fields are computed by the controller/module, not the host
(`server:bun/openbot-headless:525-547`; `server:module/bin/openbotctl:186-210`).
OUT: KernelSU module, watchdog, WebUI panel, launcher icon, governor policy,
Termux/container execution modes (separate repo trees, P2 at most), and any
bare-Android/Bionic targeting — the binary targets the chroot's Linux ABI;
which libc (glibc-dynamic vs musl-static) is an F4/toolchain decision forced
by the SQLite/WebRTC linkage, not by "Android". **Validate:**
`memory-check.sh` (device gate; host/tree RSS budgets 500/700 MB,
`docs/measured.md:147-155`) and `openbot-headless status --json` field parity.

### Routines & tasks — P1, alto

Routines today are a native scheduler inside `AgentService`
(`RoutineScheduler` + `RoutineTimer` + records/flows, `agent-service.ts:699-703,988-989`)
with routes for CRUD, once-schedules, flows, results, run-command/run-place,
pause-reasons and webhook events (`route-routines-once`, `route-events`).
The archived Rust host ran its own 30 s scheduler firing in the routine's
timezone without the app connected (`AGENTS.md`) — that is the shape P1 must
reach. Tasks are the thread-projection surface (`agent-tasks-v1` over
`projection_agent_threads`) and arrive with chat parity. P0 justification for
exclusion: nothing in pair/chat/files breaks when routines answer honest
400/`capability-not-announced`; what breaks is the routines screens, which is
the definition of P1. **Validate:** no `*-check.ts` covers routines — the
oracle must be built from the contracts (`routines-once-v1`, `routine-flows-v1`,
`events-v1` webhook routes) plus a fake-clock/fake-agent harness (gap flagged).

### Optional resources

**Browser control — OUT (functional), P0 honest stub.**
`HeadlessBrowserHost` "implements every browser surface … with clear refusals"
and the header declares the project decision verbatim: *"This is the declared
'discarte browser' of the project"* (`headless-browser-host.ts:1-14,16-24`).
Parity = refusal shapes, above all the empty states the app polls
(`{sessions: []}`, `{tabs: [], activeTabId: null}`, `:56-66`) — these ride the
HTTP row at P0. A functional browser (Chromium/CDP) contradicts the device's
RAM budget (`docs/measured.md`: host 382–473 MB is already the budget) and the
owner decision recorded in `AGENTS.md` (#15/#21: browser via OpenCode extension
in an external Chrome, not a bundled Electron). Revisit only as P2 via that
external path.

**Remote screen / remote desktop — OUT today, P2 skeleton.**
The headless host reports `remoteDesktopReady: false`, zero sessions, max 0
(`main.ts:1206-1211`), and no remote-screen handle is wired in `main.ts`.
Parity therefore needs only that the `desktop` DataChannel label from the
framing table binds without crashing the bridge (the bridge check expects four
channels including the desktop signal, `webrtc-bridge-check.ts:20-34`).
Functional remote desktop is a desktop-host feature with no phone-host
producer — P2 at most.

**Voice STT + voice models — P1, médio–alto.**
Wave2 #16 shipped and proves: `POST /v1/voice/transcribe`, voice-model
snapshot/change, honest 409 `runtime-unavailable`/`notSetUp`/`preparing`
refusals without any sherpa-onnx addon (`headless-voice-host.ts:1-24,124-144`;
`voice-check.ts` items 1–5). The honest-refusal core + Groq cloud path are
cheap; real local engines need the external sherpa-onnx runtime/models under
`userData/runtimes` (`main.ts:452-460`) — external, not ported. **Validate:**
`voice-check.ts` (fully hermetic, in-process).

**Live voice — OUT.** Owner decision 2026-12-08 (#23 removed from scope,
`AGENTS.md`): Codex realtime requires a plan tier the owner lacks (proven 404
on device), Codex was uninstalled, and the wiring stays dormant — flag off ⇒
capability unannounced, route answers honest 400 (`main.ts:60-66,1139-1158`;
`voice-check.ts` item 6 proves both branches). A Zig host replicates exactly
that: nothing. Implementing Codex delegation in either host is explicitly
superseded.

**TTS/speech — OUT (P2).** The speech fork adapter exists but is "deliberately
NOT instantiated by `main.ts` yet: no team-API route consumes
`VoiceSpeechService`" (`headless-voice-host.ts:86-95`) — there is no wire
surface to migrate. P2 only if a consumer route appears upstream.

**Push notifications — P1, médio.**
Wave2 #17 proven end-to-end on device. Host side: registration store
(`POST /v1/push-notifications/android-registration`), end-of-turn send through
the account relay with real 10 s/60 s resends, disconnect→flush-to-push and
reconnect→drop-held-events wiring (`main.ts:1178-1187`; `push-check.ts` items
1–4, ~75 s of real timers). The app calls the registration route on every
burst (`AGENTS.md` debugging), so the *route + store* are parity-critical even
though transports are external. Deps: HTTPS to the relay (Auth row). No FCM
client in the host — FCM lives app-side. **Validate:** `push-check.ts`.

**Vault & password managers — P1, médio–alto.**
Wave2 #13: encrypted local vault (save/list/reveal, plaintext never on disk,
restart round-trip) plus Bitwarden/1Password/manager routes answering honest
`disconnected` without CLIs/accounts (`vault-check.ts` items 1–4; handles wired
at `main.ts:1101-1107`). Cost driver is crypto-format compatibility with the
existing encrypted `VaultStore` files (flag for F4 alongside Auth) — getting
this wrong destroys user secrets, worse than refusing. Real manager account
flows need external CLIs/accounts (integrator scope, per the check header).

**Connectors — P1, médio–alto.**
Wave2 #14: GitHub connector + messaging (Slack/Discord/Telegram overviews) +
channels pass-through, all answering honest disconnected/empty shapes over
loopback in <10 s, 400 without the announced capability
(`connectors-check.ts` items 1–5; wiring at `main.ts:1108-1112`). Real device
flows (GitHub device sign-in, relay authorize, WhatsApp linking) need real
accounts and the central relay — external by construction. Zig P1 = shapes +
token plumbing; flows stay integrator/device work. **Validate:**
`connectors-check.ts`.

**Skills — P1, médio–alto.**
Wave2 #12: `LocalSkillLibrary` + managed-skill sync + marketplace service +
admin routes (`/v1/admin/skills/list`, install, set-enabled, library) proven
hermetically with a fixture `SKILL.md` bundle (`skills-check.ts` items 1–2;
wiring at `main.ts:1164-1175`). Zig cost: bundle.zip handling (flag zip dep
for F4), workspace install layout, learning-preference store — format compat
with the on-disk publish format (`bundle.zip` per revision) is the contract.
GitHub-sourced skills need network/token plumbing (Auth/HTTPS row).
**Validate:** `skills-check.ts`; `quality-gates.ts` gate 13 runs it as a child.

**Extras — P1, médio.**
Wave2/#18 slice: dashboard, sidebar layout/pins, library folders, agent import
(chunked zip), Hermes import, template preview/publish
(`extras-check.ts` items 1–7; wiring at `main.ts:1113-1129,1168-1175`).
Mostly file stores + honest-empty shapes; zip dep shared with Skills.
**Validate:** `extras-check.ts` (gate 16).

**Providers/MCP admin long tail — P2, alto–muito alto.**
The Rust scope decision excluded providers/MCP/skills-admin (45 codecs) and
host-admin (30) because the backend is only `opencode` (`AGENTS.md`,
2026-12-07). Bun passes real handles through `AgentService`, so *parity* would
include them — but on this device only the opencode provider is used, and the
load-bearing compat item (the encrypted provider-credential **envelope file**,
gate 11) is already P0 under Persistence/Auth. Classify the admin routes P2;
revisit only if a second provider is ever deployed to the phone.

## Zig P0 core — the minimal list

A host with exactly these is functional (phone pairs, chats, transfers files)
and compatible (controller/panel drive it; Bun-created state survives):

1. Host lifecycle: env boot, control-socket-first ordering, signal-ordered
   shutdown, never-steal-live-socket.
2. Control socket: all `ServerMode` routes except dormant `mobile-connect`;
   `key=value`, memory **in bytes**, 0600 socket / 0700 dir, 4 KiB cap.
3. Config compat: the controller's env names/defaults incl.
   `OPENBOT_HEADLESS_PUBLISH=0` and `DEBUG_FRAMES`; log lines to stdout.
4. Supervisor: ACP child spawn/pipes/reaping (opencode/Rodin via shim env),
   env scrubbing; SQLite in-process (no DB child).
5. ACP single-flavor (opencode): initialize, session new/load/resume, prompt
   streaming, cancel, permission/elicitation basics, models from config.
6. Auth: central session **restore** from existing encrypted store,
   `registerRemoteHost` + ticket issue; ticket JWT ES256/JWKS verify with
   refetch-once; local TeamStore owner login + **existing Ed25519 identity**
   read/write; `/v1/compatibility` + `/v1/identity`.
7. Signal client: hello-as-host, ready tracking, reconnect w/ backoff +
   terminal codes, TURN refresh.
8. WebRTC host bridge: answer-only peer, ICE (STUN/TURN), DTLS, SCTP,
   4 channels bound, v2 framing, SCTP-size frame ceiling, drain/backpressure,
   ICE-restart, ghost-peer reap.
9. RPC dispatch onto the internal Team API core + peer-scoped auth-failure
   isolation (close peer, never Signal).
10. HTTP/JSON core: agents list/status/models, conversation/messages,
    interrupt, basic retry, queue-cancel; WS `/v1/events` upgrade; bearer
    auth; capability-gated honest refusals for everything not yet built.
11. Events core: chat/turn/task events, per-peer sequence + `event-reset`,
    capability filtering, held-flush/drop on path change.
12. Files core: HTTP attachment/workspace reads w/ Range; DataChannel v2
    transfer (60 KiB chunks, acks, SHA-256 verify, spool caps, abort).
13. Persistence core: open existing `openbot.db` in place (schema-version
    gate, busy-timeout), roster/thread/message stores for the core above,
    `openbot-team-server-v2.json` + secret-storage/credential envelope format
    compat, `/proc/meminfo` memory level + turn_limit.

Explicitly **not** P0: full Team API/codecs, queue edit/steer/reorder, waits/
approvals depth, routines/tasks, skills, vault routes (file-format compat
only if Auth core reads them), connectors/push/voice/extras routes,
providers/MCP admin, browser function, remote desktop, live voice, TTS.

## Parity list (P1, in dependency order)

Full Team API routes + all codecs (380 files) with per-peer capability views
→ full chat surface (queue semantics, retries, reactions, memories, pins,
threads branches/archive, search, folders, waits/approvals/plan-cards) →
routines/tasks (scheduler, once, flows, webhooks) → events full parity +
dedicated oracle → push (#17) → voice STT/models (#16) → vault/password
managers (#13) → connectors/channels (#14) → skills (#12) → extras (#18) →
providers/MCP admin tail (P2 boundary).

## Honest stdlib assessment (summary for F4)

Plausibly sufficient in Zig std (verify versions in F4, don't re-derive here):
JSON parse/serialize (with per-request arena + custom UTF-16 limit checks),
loopback HTTP server/client mechanics, unix-socket streams, subprocess/pipes/
signals, fs streaming + SHA-256, timers/queues. Does **not** plausibly suffice:
WebRTC (entire stack), SQLite (no std), TLS client maturity for account/Signal
endpoints (must be proven, not assumed), WebSocket client (manual framing =
own code), zip bundles. Candidate external deps flagged wherever they arise
above: `sqlite3` C amalgamation, `libdatachannel` C (+ its TLS), OpenSSL or
mbedTLS for TLS/ES256/DTLS, zlib/minizip-class inflate. External *processes*
never migrated: the ACP agent (opencode/Rodin + shim), controller/module
(bash), account & Signal cloud services, FCM (app-side), sherpa-onnx (voice).

## Validation — existing hermetic oracles (fork `packages/server-headless/scripts/`)

| Oracle | Covers | Hermetic? | Caveats |
|---|---|---|---|
| `quality-gates.ts` (18 gates) | lifecycle, control socket, cipher/session/credential formats, `/v1/status` parity+latency, single-instance, shutdown, tables child; spawns skills/push/vault/extras/connectors/voice checks (gates 13–18) | Yes (scratch userData) | Gate 1 pins Bun 1.4.5 — for Zig this becomes a *negative* check (host must not need Bun) |
| `webrtc-bridge-check.ts` | Signal handshake, offer/answer, ICE, 4 channels, v2 framing | Yes (local signal + werift client) | Loopback interop only; no NAT/TURN/field proof |
| `headless-remote-host-check.ts` | register, ticket, hello, ready, reconnect | Yes (fake account + fake Signal) | — |
| `push-check.ts` | registration route/store, turn-completed→relay send, no-identity honesty | Yes (stub relay) | ~75 s: real 10 s+60 s resend timers |
| `skills-check.ts` | in-process library + boot admin routes | Yes | — |
| `vault-check.ts` | vault save/reveal, capability gating, disconnected managers, restart round-trip | Yes | Real manager flows out of scope by construction |
| `connectors-check.ts` | GitHub/messaging/channels honest shapes, SIGTERM | Yes | Real account flows out of scope |
| `extras-check.ts` | dashboard/sidebar/folders/imports/templates honest shapes | Yes | No provider turn driven |
| `voice-check.ts` | STT honesty (409s), voice-model round-trip, live-voice dormant honesty | Yes (in-process) | No sherpa addon in this tree — by design |
| `free-model-turn.ts` | real `POST /v1/agents/{id}/messages` turn + shared-table tool turn | **No** — live free gateway | Shape/E2E oracle only; never a CI gate |
| `server:scripts/verify-headless.sh --fork` | runs quality-gates + bridge + remote-host + overlay sync | Yes on PC | `memory-check.sh` SKIPs without a device host — device run is the real memory gate |

**Gaps with no existing oracle** (P0/P1 work must build them, derived from
`packages/contracts`): fake-ACP stdio harness (cancel/resume/permission/
elicitation semantics); events ordering/reset/backpressure; DataChannel
file-transfer resume/abort; routines scheduler (fake clock); JWKS rotation;
real-network ICE/TURN (device-only). The fork's `scripts/*-e2e.ts` suites
(ACP/agent/account) are reference checklists for these, not runnable oracles
against a Zig binary without harness work.

## Risks that cut across rows

1. **State-format takeover is the migration.** The device's `userData`
   (encrypted session + credentials, Ed25519 identity, `openbot.db`,
   `openbot-team-server-v2.json`) was written by Bun/TS. Any format drift in
   P0 silently signs out, re-identities, or corrupts the deployed host —
   worse than a missing feature. Gates 3/4/11/12 exist precisely to pin this.
2. **Wire-limit semantics are UTF-16.** Every string limit on the wire counts
   UTF-16 code units (JS `.length`); Zig counting bytes/scalars reproduces
   the 2026-12-08 "peer dies ~1 s after auth" class of bug (`AGENTS.md`).
3. **Capability honesty is a protocol rule, not politeness.** Announce only
   what a handler backs; refuse with the established 400 shapes. The app's
   sidebar burst probes dozens of routes at connect — a Zig host that
   advertises without handling (or 500s) will die the same death the Rust
   host's bugs documented.
4. **WebRTC field behaviour is unproven by hermetic checks.** Budget for
   device pairing campaigns (real app, real NAT) as acceptance, and for
   `libdatachannel`+TLS linkage deciding the chroot libc story.
5. **Chat surface is the long tail.** `agent-service.ts` at 9,077 lines is
   the parity cost; the Rust precedent (82 capabilities, months) is the
   floor, not the ceiling, for a Zig rewrite with a thinner ecosystem.
