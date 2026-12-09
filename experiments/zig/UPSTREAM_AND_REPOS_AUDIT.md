# Upstream and Repos Audit — OpenBot Electron original vs OpenBot-Server (Bun / Rust / Go)

Front F2 (audit) of the isolated Zig feasibility study. Scope: study doc
§1 (context), §3 (Electron audit questions), §4 (own-repos audit). This file
answers, per subsystem: what it does, who calls it, what contract must be
preserved, where it runs, whether it is in headless-Android scope, its §3
classification (**Migrar / Preservar externamente / Fora de escopo /
Futuro opcional**), the Bun / Rust / Go equivalent (file path), and the Zig
implication (dependencies needed).

## Claim labels

Every load-bearing claim is one of:

- **verified-in-code** — opened/grepped at `path:line` in the ref named in §1.
- **docs-only** — stated in a doc/README, not re-verified in code by this audit.
- **inference** — deduced from filenames, manifests or surrounding code.
- **hypothesis** — plausible, not verified; needs the prototype/other fronts.

Method (per brief): read-only everywhere except this file; upstream read via
`git -C ~/Projetos/openbot-0850 show upstream/main:<path>` and `ls-tree`
(no checkout/branch switching in any main clone); Go read in the existing
read-only worktree `~/Projetos/.wt/server-go`; Rust read via
`git show rust:<path>`; Bun host read in the fork clone working tree, which
is checked out at the deployed pin. Light grep/read only — **no builds, no
tests were run by this front** (§7 lists what was not verified).

---

## 1. Exact commits / refs examined

| Ref | Value | How verified |
|---|---|---|
| Upstream Electron app, `upstream/main` | `35b1a4a6ebb2e5c72930a36f4ddbabec53ebd356` (2026-12-08, "Do not send account email to mistyped or dead mail domains (#26684)") | `git rev-parse upstream/main` + `log -1` in fork clone. This is exactly the sha the brief predicted. |
| Upstream version string | `"version": "0.87.0"` in `package.json` @ `upstream/main` | `git show upstream/main:package.json \| grep -m1 version` |
| Fork remote | `upstream = https://github.com/nightly-labs/openbot.git`, `origin = Deivisan/openbot` | `git remote -v` in fork clone |
| Fork deployed pin | `headless-server-mode-0850` @ `5221b9a222177185f6e1cb730af90d8a96a125ba` | `git rev-parse headless-server-mode-0850`; also documented at `docs/REPOS.md:36-44` |
| Fork previous pin | `e65d5921e7` (`integration/wave2`), wave2 on v0.87 base | `docs/REPOS.md:45-49` (docs-only) |
| OpenBot-Server `bun` tip (= `origin/main`, = `origin/bun`, = `ideias-zig` base) | `2db64f5380ad15e0b83532e7ae8310f97f95d1a4` ("docs(readme): hyperlink the Bun 0.1 release") | `git rev-parse bun origin/main origin/bun`; `git status` in this worktree shows `ideias-zig...origin/bun` |
| OpenBot-Server `master` | `e796314292c49da4c9b47894b5f6c49e4a455f0f` | `git rev-parse master` — historical base, **not** current default (`origin/HEAD -> origin/main`) |
| OpenBot-Server `rust` (= `origin/rust`) | `bea0a5a550d4fb822c6b2f9c1007f793df8141f1` ("chore(branches): rename fronts to rust/go/bun (100% each)") | `git rev-parse rust origin/rust` — **archived blueprint, not main** |
| OpenBot-Server `go` (= `origin/go`) | `84d22ff2b7b804d80fb781d199f01ca161090da4` (2026-12-08) | `git rev-parse origin/go`; worktree `server-go` log agrees |
| Rodin context | `opencode-rust-lts` @ `15df2d065b3c24f78693d1daab5f64557d22b4d1`, branch `lts/2.4.6` | `git rev-parse HEAD` + `git status -b`; crates listed (`oc-core`, `oc-backend`, …) — **not audited beyond existence** |
| `rodin-binaries` repo | **Absent locally** | `find ~/Projetos -maxdepth 2 -iname "*rodin-binaries*"` → no match; `ls ~/Projetos/*binaries*` → none. `Rodin-Benchmarks/` and `Rodin-Keyboard/` exist but are different things. |

Study-doc premise check (§1: "the Rust host is the most advanced/main
implementation per previously consulted documentation — do not assume this
still holds"): **stale — verified-in-code/docs.** On the `bun` branch the
shipped default host is Bun (`AGENTS.md:21-22`, `bun/install.sh:33-48`,
`scripts/openbot-host-mode:3-4,60`); Rust is archived on its own branch;
Go is the active cloud-agent migration (P0/P1/P2 components landed, daemon
wiring incomplete — §4). `/mnt/data-android/media/0/Download/openbot-zig-investigation.md:20`
itself warns against presuming the old state.

---

## 2. Module tree of the relevant host subsystems in the Electron original

Counts are files at `upstream/main` (`ls-tree -r | wc -l`, verified-in-code):

```
upstream/main @ 35b1a4a6eb (package.json version 0.87.0)
├── src/main/            753 files — Electron main process: host services + IPC + team API
│   ├── index.ts                  app lifecycle/boot (Electron app/window/session/screen…)
│   ├── server-mode.ts            control socket (CONTROL_SOCKET_FILE :19, MAX_BODY_BYTES :20)
│   ├── team-api-server.ts        TeamApiServer (node:http :1, TEAM_API_ROUTES :34)
│   ├── team-api/        162 files route-*.ts implementation of every team route
│   ├── host-service.ts, team-store.ts, hosted-server-*.ts, local-servers/
│   ├── team-webrtc-*.ts          bridge/gateway/host-peer/file-transfer (renderer-owned PC)
│   ├── signal-ingress.ts         messaging ingress over Signal (Discord/Slack/Telegram…)
│   ├── central-auth-*.ts, account-*.ts   account session (obk1), link-auth, mobile-connect
│   ├── ipc/                      ~30 handler files (renderer→main IPC, not headless surface)
│   ├── browser-*.ts, client-browser-hub.ts, remote-desktop-*.ts, remote-screen-gateway.ts
│   ├── push-notifications.ts, live-activity-push.ts, desktop-notifications.ts
│   ├── voice-*-host-process.ts, host-voice-model.ts
│   └── *-connector-service/store.ts (bitwarden, github, onepassword), managed/local skills…
├── src/backend/         618 files — domain core, Electron-free by design
│   ├── agent-service.ts          AgentService (agents, turns, queue, tasks, waits…)
│   ├── agent/ (turn-lifecycle, conversation-runtime, memories, pins, routines…)
│   ├── acp-client.ts / acp-connection.ts / acp-flavor-*.ts   ACP client (@agentclientprotocol/sdk :28)
│   ├── provider-*.ts, pi-*.ts, muse-*.ts, agent-client.ts   provider drivers/processes
│   ├── openbot-database.ts       SQLite via node:sqlite (:2) + database/ query modules
│   ├── migrations/0008…0076 + openbot-database-schema.ts (LATEST_SCHEMA_VERSION :20)
│   ├── routine-*.ts, routine-flows/, routine-results/, agent-tasks/, agent-threads/
│   ├── agent-data/               database-host child protocol (JSON-lines, stdio fallback)
│   ├── password-vault.ts, vault-items.ts, workflows/, browser-host.ts, browser-cdp.ts
│   └── process-launch.ts, process-confinement.ts, provider-processes.ts (supervisor primitives)
├── src/preload/          48 files — typed bridge renderer↔main (index.ts + *-decoding.ts)
├── src/renderer/       1251 files — SolidJS UI (classify-only per brief: UI, not host)
├── packages/contracts/  674 files — wire schemas: ipc-*, signal-protocol/*, team-protocol/*,
│                          team-api-routes, input-limits…  ← the contract source of truth
├── packages/team-client/, packages/logging/, packages/whatsapp/ (Signal repo) …
├── remote/api/           29 files — CLOUD Signal relay (signal-service.ts, ingress-queue,
│                          turn-relays, coturn config) — runs server-side, not on the phone
└── apps/auth-api/      1469 files — CLOUD account/auth service (mostly content + auth) —
                         issuer of JWTs/sessions; host only verifies
```

Key structural fact (verified-in-code): Electron owns only the *shell* —
windows, tray, screen capture, a hidden `BrowserWindow` that owns the
`RTCPeerConnection` (`packages/server-headless/src/headless-webrtc-bridge.ts:4-10`
describes exactly this split), utility processes for DB/voice, keyring.
Everything domain-shaped (`src/backend`, most of `src/main/team-api`,
`src/main/team-webrtc-host-*`) is plain TypeScript over `node:*` APIs,
which is why the Bun fork can lift it unchanged (§3, Bun column).

---

## 3. Per-subsystem classification

Reading guide: **Bun equivalent** = fork pin `5221b9a222`
(`Deivisan/openbot`, mostly *reused upstream files* wired by
`packages/server-headless/src/*`) or OpenBot-Server `bun` branch files.
**Rust equivalent** = branch `rust` tip `bea0a5a` (archived blueprint —
paths are under `rust/openbot-headlessd/crates/…`). **Go equivalent** =
branch `go` tip `84d22ff` (paths under `go/…`; "in-progress" where the
daemon states it is not wired). "Runs in" uses study §3 vocabulary:
host / renderer / cloud / agent.

| Subsystem | What it does | Who calls | Contract to preserve | Runs in | Android headless scope? | Classification | Bun equivalent | Rust equivalent (archived) | Go equivalent | Zig implication (deps needed) |
|---|---|---|---|---|---|---|---|---|---|---|
| Lifecycle / CLI | Boot order, start/stop/status, signals, clean shutdown, pidfile | KSU module, `openbotctl`, panel, systemd-ish service scripts | `openbot-headless start\|stop\|restart\|status --json`; pidfile in rundir; exit codes | host | Yes — core | **Migrar** | `bun/openbot-headless` (controller, flock :247, socket poll :182) + fork `packages/server-headless/src/main.ts`, `cli.ts:1-10` | `crates/openbot-headlessd/src/main.rs` + `remote.rs` | `go/cmd/openbot-go-hostd/main.go:8-11` + `go/internal/daemon/daemon.go` | std only: signal handling, pidfile, `flock` via posix. Low risk. |
| Control socket | Unix-socket HTTP control plane (`control.sock`) | controller, CLI, panel | HTTP over UDS, `GET /v1/status` etc.; body cap 4096 B upstream (`server-mode.ts:19-20`); one host per socket | host | Yes — core | **Migrar** | Reused `ServerMode` (`src/main/server-mode.ts`), wired `main.ts:1215`; CLI speaks it via `curl --unix-socket` (`cli.ts:22-27`) | axum server in `crates/openbot-rpc` / `openbot-headlessd` (same socket) | `main.go` listens + `/v1/status\|health\|metrics\|models\|logs`; stale-socket rules mirror Rust (`main.go:8-11`) | Own HTTP-over-UDS parser in Zig std; framing/error shape must match `curl`-based callers. |
| HTTP team API (local) | Serves team routes over localhost HTTP (setup page, local dev) and is the dispatch core behind the WebRTC `rpc` channel | mobile/desktop app via WebRTC; browser via local HTTP | `TEAM_API_ROUTES` (`team-api-server.ts:34`), `@openbot/contracts/team-api-routes`; UTF-16 string limits (docs, §4) | host | Yes — core | **Migrar** | Reused `TeamApiServer` (`main.ts:208,1088`) + 162 upstream `route-*.ts` | `crates/openbot-rpc/src/rpc.rs` dispatching the app's `http.request` surface (README:78, docs) | `go/internal/teamapi/*.go` (router + sqlstore) | HTTP server + router + JSON. Needs care: request limits, error shapes. |
| Config | Env/conf files, userData dir, model/provider pinning, per-agent settings | host boot; module conf (`/etc/openbot-headless*.conf`) | `OPENBOT_HEADLESS_*` env names; status JSON fields are additive-only (repo convention) | host | Yes | **Migrar** | Env read in `main.ts:32-35,58` (`OPENBOT_HEADLESS_USER_DATA`, `…_CONTROL_DIR`, `OPENBOT_OPENCODE_PATH`); conf via `bun/openbot-headless.conf.example` | `crates/openbot-core/src/settings.rs`, `…/openbot-features-b/src/opencode_config.rs` | `go/internal/store/paths.go`, `daemon.Config` (`daemon.go:46-54`) | Env + small INI/JSON parser (std.json). Must keep env names byte-identical. |
| Logs / diagnostics | Structured log file, `/v1/logs` tail, frame-debug env flag | panel, support flows, `openbotctl` | `/v1/logs` tail semantics; `OPENBOT_HEADLESS_DEBUG_FRAMES=1` frame lines (AGENTS, docs-only) | host | Yes | **Migrar** | Inherited upstream logging (`@openbot/logging`); log file per conf | `/v1/logs` in rpc crate (docs) | `OPENBOT_HEADLESS_LOG` → `/v1/logs` (`main.go:40,43`) | std.log → file + tail reader. Trivial; cap/rotate manually. |
| Process supervisor / ACP client | Spawns/pipes/env/kill of provider & agent-database children; ACP JSON-RPC over stdio (sessions, streaming chunks, cancel, permissions) | AgentService; DB host child | ACP v1 JSON-RPC on stdio; `agent_message_chunk` filtering (Rust docs); session resume ids | host → **agent** (external process) | Yes — core | **Migrar** (client+supervisor); agent binary **Preservar externamente** | Reused `src/backend/acp-client.ts` (`@agentclientprotocol/sdk :28`) via `AgentService` (`main.ts:647`); DB child replaced in `headless-database-host.ts:1-7` | `crates/openbot-core/src/acp.rs` (hand-written client) | `go/internal/acp/{client,pending,settings,path}.go` | `std.process.Child` + pipes + own JSON-RPC. Agent (`opencode`/Rodin) stays external — never port it (§4 of study). |
| Signal WS (host side) | Connects to cloud Signal relay with a ticket, heartbeat/reconnect, home-watch/move | remote publish loop; phone reaches host through it | Signal protocol v (`SIGNAL_PROTOCOL_VERSION`, contracts/signal-protocol); ticket from account API; serialized send, resume tokens | host ↔ **cloud** relay | Yes — core | **Migrar** (host client); relay **Preservar externamente** | `headless-remote-host.ts:1-22` (register→ticket→gateway, reuses `TeamWebRtcHostGateway` unchanged) | `crates/openbot-signal/src/signal.rs` (tokio-tungstenite, `webrtc 0.11`) | `go/internal/webrtc/{signal,peer,bridge,framing}.go` exist but **not wired into daemon** (`daemon.go:14-16`) — in-progress | WS client over TLS: frame codec own-code possible, but TLS stack is the dep (see Auth row). Reconnect/backoff semantics are the real work. |
| Auth (JWT / Ed25519 / DTLS binding) | Verifies phone identity: JWT/JWKS from account, Ed25519-signed hello bound to the DTLS fingerprint, nonce freshness | WebRTC peer handshake, before any rpc/events | Failure closes **only the peer**, never the Signal socket (device-bug fix, AGENTS docs); event-reset before first event per peer | host verifies; **cloud** issues (`apps/auth-api`) | Yes — core | **Migrar** (verify); issuer **Preservar externamente** | Reused `CentralAuthManager` (`main.ts:164,273`) + account access layer | `ed25519-dalek 2` + `jsonwebtoken 9` (`openbot-signal/Cargo.toml`) | `go/internal/e2e/{auth,jwt}.go` (harness-grade today); production wiring pending with bridge | Ed25519 verify exists in Zig std.crypto (inference — toolchain front must confirm for pinned version); JWT/JWKS = JSON + signature verify + HTTPS fetch. **Never** weaken: no unsigned fallback. |
| WebRTC peer (host/answerer) | SDP/ICE/DTLS/SRTP/SCTP answerer; 4 data channels `rpc/events/files/desktop`; v2 framing + drain/backpressure | Signal signaling; phone is always offerer | Channel labels + framing limits mirror renderer (`headless-webrtc-bridge.ts:12-17`); host-only role | host | Yes — core for phone reachability | **Migrar** (hardest item; prototype may defer, parity may not) | `headless-webrtc-bridge.ts` (1098 lines) using **werift** pure-TS (`:45`), same gateway/peer classes as Electron (`:8-17`) | `webrtc 0.11` crate via openbot-signal | **pion/webrtc v4** (`go.mod`), `peer.go:10`, drain constants "Bun parity" (`peer.go:13-21`) | **No mature pure-Zig WebRTC stack is known to this audit (hypothesis — toolchain front to verify).** Realistic dep: C/C++ libdatachannel or a pion port; this is the single biggest Zig risk. |
| Team RPC / events | Method dispatch (`http.request` surface), realtime event stream with ordering/backpressure, projections | phone/desktop app over `rpc`+`events` channels | Route shapes + capability gating: a capability is advertised only if its routes exist (repo guard, docs); UTF-16 limits | host | Yes — core | **Migrar** | Reused upstream `team-webrtc-host-gateway/peer` + `route-*.ts` (`main.ts:1169-1193` comments) | `crates/openbot-rpc/src/rpc.rs` + features crates a/b/c (294 codecs claimed, 82 capabilities — docs) | `go/internal/teamapi/*.go` + `go/internal/e2e/{host,frames,phone}.go` | Own dispatcher + bounded queues. Contract risk ≫ code size: ordering, reset/resume, honest-404/400 semantics. |
| Files | Chunked upload/download, checksums, cancel, previews, limits (100 MiB class) | app attachments over `files` channel; agent tools | Chunk framing + limits from contracts (`attachment-files`, `input-limits`) | host | Yes | **Migrar** | Reused `team-webrtc-file-transfer.ts` + `route-files.ts` | `crates/openbot-core/src/files.rs` | `go/internal/files/{files,download,validate,summary}.go` | std.fs streaming + std.crypto.sha256. Chunked/cancel semantics own-code. |
| Chat / agent service | Agent roster, turns, streaming, interrupt/retry/steer, history projection, queue→task | Team API routes; ACP client underneath | Conversation/event shapes in contracts (`ipc-agent-*`, `conversation-*`); turn state machine (queued≠running ghost after restart — Rust docs) | host (orchestration); **agent** executes model | Yes — core | **Migrar** (host side); model/agent **Preservar externamente** | Reused `AgentService` (`src/backend/agent-service.ts`, `main.ts:647`) | `crates/openbot-core/src/{acp,threads}.rs`, features `thread_send.rs` etc. (archived) | `go/internal/turns/turns.go` + `teamapi/{turns,tasks,threads}.go`; turn driver wired (`daemon.go:188`) | Session/turn state machine own-code over ACP client + SQLite. Substantial but no exotic dep. |
| Persistence (SQLite) | userData SQLite: agents, threads, messages, routines, queue deliveries; migrations; WAL/integrity | every host subsystem; DB-host child process in Electron design | On-disk schema compatibility with Bun-written userData (Go migration brief calls this P0, docs); migration chain 0008–0076 upstream | host | Yes — core | **Migrar** | Reused `OpenBotDatabase` (`node:sqlite`, `openbot-database.ts:2`; `main.ts:279`) in a Bun child speaking the frozen JSON-lines protocol (`headless-database-host.ts:1-7,19-21`) | `rusqlite 0.37` **bundled** (`openbot-rpc/Cargo.toml`) | `modernc.org/sqlite` pure-Go (`go.mod`) | **C sqlite3 amalgamation via `@cImport`/translate-c** is the proven shape (inference); pure-Zig SQLite is not production-mature (hypothesis). Schema/migration port is the work, not the driver. |
| Routines / tasks | Scheduler (recurring + once), task lifecycle over threads, queue persistence across restart | app routes; scheduler fires with no app connected | Routine wire shape (`botId`, recurring excludes `kind:"once"` — device-bug docs); tz-aware firing | host | Yes | **Migrar** | Reused upstream `routine-store/timer`, `agent-tasks` via AgentService | `crates/openbot-core/src/routines.rs`, `openbot-queue/src/queue_store.rs`, features `tasks.rs`/`routines_once.rs` | `go/internal/routines/{scheduler,store,wire,once}.go`, `go/internal/queue/*.go` | Timer + SQLite rows own-code; tz database is a dep question (IANA data). |
| Browser host | Electron `BrowserView`/CDP browsing tools for agents; egress mux; browser profiles | agent tools; app browser routes | Electron-bound; headless contract is *refusal*, not emulation | host (desktop) / **external Chrome** (Android direction) | No (no Chromium on phone) | **Fora de escopo** (Electron browser); **Futuro opcional** (CDP bridge to external Chrome, issue #21) | `headless-browser-host.ts:4-7` — every call refuses cleanly (`refuse() :16-18`); 9 Electron files never load | `crates/openbot-features-b/src/browser_{profiles,proxies}.rs`, `features-c/src/browser.rs` (exist; depth not opened — inference) | **Absent**: no `go/internal/browser*` in tree (verified by listing) | Only if target scope grows: CDP over WebSocket to external Chrome. Excluded from Zig P0/P1. |
| Remote screen / desktop | Screen capture + input relay (`desktop` channel), remote-desktop runtime | desktop app viewing/controlling host screen | Channel label `openbot.remote-desktop.signal.v1` (`headless-webrtc-bridge.ts:49`) | host (desktop) | Partial: Android capture is issue #20, not in deployed pin | **Futuro opcional** | Pin: bridge binds `desktop` channel but capture host is Electron; fork branch `feat/remote-screen-android-contract` @3075026 (ahead 1 of upstream) exists **outside the pin** (verified via branch list) | `crates/openbot-features-c/src/remote_screen.rs` (archived) | Absent in tree (verified by listing) | Capture+encode pipeline (MediaCodec/H.264) = large native dep surface. Defer. |
| Voice (STT / TTS / live) | Batch/stream transcription (Groq/local sherpa), TTS (ElevenLabs/local), live-voice relay to a realtime provider | app voice routes; agent `ask_agent` relay | Honest `runtime-unavailable` when local addon missing (`headless-voice-host.ts:16-20`); live voice gated off when flag unset | host → **cloud** STT/TTS engines; local engines on host | Yes for cloud STT/TTS; live voice **removed from scope 2026-12-08** (owner; ChatGPT-Go 404, REPOS.md:42-44) | **Migrar** (cloud STT/TTS); **Futuro opcional** (local sherpa, live voice — dormant gated code in pin) | `headless-voice-host.ts` (fork child processes; cloud paths in main process `:18-20`) + `scripts/voice-check.ts` | `crates/openbot-features-c/src/live_voice.rs`, `host_voice_model.rs` (archived) | `go/internal/voice/{transcribe,speech*,livevoice,groq,elevenlabs}.go` (wired per `daemon.go:8-13`) | HTTPS multipart/streaming clients own-code; audio decode deps only if local engines attempted. |
| Push notifications | Device registration, end-of-turn push via cloud APNs/FCM relay, live-activity, badge count (#24 app-side) | app registers token; host sends on turn end | Registration route must exist (its absence caused phone-visible failures — device-bugs docs) | host → **cloud** push relay → OS push service | Yes | **Migrar** (registration + send trigger); relay **Preservar externamente** | Wave2 in pin: `scripts/push-check.ts` exists; registration-200 confirmed on device (REPOS.md:45-49, docs-only) | `crates/openbot-features-c/src/push_notifications.rs` (archived) | `go/internal/push/{push,relay,seal,store}.go`; routes declared but unserved until bridge lands (`daemon.go:16-19`) | HTTPS client + sealed-payload crypto (keys from account). Small. |
| Vault / connectors / skills / extras (wave2) | Password vault, connector CLIs (GitHub/Bitwarden/1Password/WhatsApp…), skill library/learner, dashboard/folders/pins/templates/import | app routes; agent tools; external connector CLIs | Honest-errors when CLI absent; vault envelope encryption at rest; UTF-16 checks on wire creates | host; connector CLIs **external** | Yes (wave2 shipped on Bun) | **Migrar** (host routes/stores); connector CLIs & marketplaces **Preservar externamente** | Upstream `src/backend/password-vault.ts`, `src/main/*-connector-*.ts` reused; checks `scripts/{vault,connectors,skills,extras}-check.ts` in pin (listed, verified) | `crates/openbot-features-a/src/skills.rs`, `features-c/src/{vault,connectors}.rs` (archived; historical scope decision excluded some admin surfaces — AGENTS, docs) | `go/internal/{vault,connectors,skills,extras}/*.go` (all present in tree) | Mostly JSON/HTTPS + subprocess glue own-code; vault needs an AEAD dep (AES-GCM). No exotic dep. |
| Renderer / preload / desktop UI | SolidJS app, windows/tray/dock/dynamic-island, IPC bridge decoders | local desktop user | Preload decoders are a *specification* of IPC shapes — reference only | **renderer** (desktop) / mobile app | No | **Fora de escopo** (UI); **Preservar externamente** (official mobile/desktop clients are the consumers) | Not shipped headless (Electron stub `electron-stub.cjs` in fork) | Not applicable (never ported) | Not applicable | None. Zig host must satisfy the *clients*, not reimplement them. |
| Cloud services (account, Signal relay, TURN) | Issues JWTs/tickets, relays Signal messages between phone and host, TURN allocation, push relay | host + app | `remote/api` protocol (contracts/signal-protocol); ticket/turn endpoints | **cloud** | No — external dependency of the host | **Preservar externamente** | Same cloud (host registers per `headless-remote-host.ts:170-177` docs/code) | Same cloud (fake in Rust e2e: `fake_account_signal.rs`) | Same cloud (fake in `go/internal/e2e/fake_signal.go`) | Host needs only HTTPS+WS clients. Never self-host these in the experiment. |

Additional verified structural notes:

- The Bun host is **not a rewrite**: `main.ts:1-8` states it runs the REAL
  `CentralAuthManager`, `ServerMode`, `OpenBotDatabase`/`AgentStore`,
  `AgentService`, `TeamStore`, `TeamApiServer` — i.e. upstream files
  imported from `../../../src/...` (`main.ts:138,158,202,208`). The fork's
  own new code is only ~3,254 lines in 8 files (`wc -l` on
  `packages/server-headless/src/*.ts`). This is the single most important
  fact for Zig scoping: **the thing to port is the upstream TS surface,
  and Bun's advantage is reuse, not headless-specific code.**
- The ACP *agent* (OpenCode / Rodin) is external in all three hosts
  (Bun: provider resolver in `main.ts:37-58`; Rust README: "The agent stays
  TypeScript"; Go: `OPENBOT_HEADLESS_ACP_BIN`, `main.go:39`). Rodin
  (`opencode-rust-lts`, branch `lts/2.4.6`) is context for the agent side
  only — confirmed present locally, not audited (§7).

---

## 4. README/docs vs code divergences (verified)

**D1 — Headline "100% Rust host" vs shipped Bun host (biggest divergence).**
- `README.md:3` (bun branch tip): "**Turn your phone into the OpenBot
  server — with a 100% Rust host.**"; badge `README.md:15` "host-100% Rust";
  section `README.md:68-72`: "**The host is 100% Rust** … This repository
  ships **one** host, in Rust … There is no Bun runtime in the server path";
  also `README.md:133` "The Rust host is the default".
- Same file, contradicting itself: `README.md:19` announces "**Latest
  release: [OpenBot headless Bun 0.1]** … wave2 consolidated on the Bun
  host, fork pin `5221b9a222`".
- Code/config truth (verified-in-code): `AGENTS.md:21-22` "**Branch `bun`
  (2026-12-08): host 100% Bun.** … o Rust está arquivado na branch `rust`";
  `bun/install.sh:33-48` seeds bun conf as live and rust conf only as
  archived rollback, printing `mode="bun (padrao nesta branch…)"`;
  `scripts/openbot-host-mode:3-4` "bun … host padrao nesta branch (100%
  Bun)" and `:60` "padrao: bun (100% Bun nesta branch); rust = arquivado".
- Conclusion: the README body is the pre-2026-12-08 Rust-era text carried
  onto the bun branch unchanged except line 19 (the tip commit is literally
  only that hyperlink). Anyone reading the README headline would conclude
  the opposite of what the branch ships. The Zig study must treat **Bun
  (fork pin) as the reference host**, Rust as archived blueprint, Go as
  in-progress — exactly as the brief ordered, and opposite to the README.

**D2 — `docs/REPOS.md` is internally stale on the bun branch.**
`REPOS.md:8` still describes OpenBot-Server as shipping the Rust host;
`:22-24` rule 4 says a release needs **both** hosts green; `:28` says
"**uma branch**, `master` (default)"; `:29-32` pins the fork at
`7ca17a9b41` synced to upstream `f0e05f8ef1`.
But the same file's later section (`:36-54`) correctly documents pin
`5221b9a222` and the wave2 deploy — and reality now: branches `bun`
tip = `origin/main`, `rust`/`go` fronts exist, upstream is at
`35b1a4a6eb`. Also `verify-headless.sh:12-14,54` on this branch
auto-selects **bun mode and skips every cargo step**, contradicting
REPOS rule 4 as written. (Class: docs-only staleness, verified by line
citations above.)

**D3 — Completion percentages are Rust-era numbers on a Bun branch.**
`README.md:23` "85% of the app's daily use … 63% of every screen" and
`:33-34` "82 capabilities are advertised in `GET /v1/compatibility`" sit
inside the "host is 100% Rust" section (`:68-81`, including "~5 MB idle"
Rust RSS at `:76`). On the bun branch those numbers describe the archived
Rust host (AGENTS.md attributes the capability audit to Rust, 2026-12-07),
not the shipped Bun host — whose wave2 surface (skills/vault/push/voice/
extras, `REPOS.md:45-49`) postdates the Rust audit. Do not reuse 85/63 as
a Bun-parity target without re-measurement. (inference from cited lines)

**D4 — Go: "Signal bridge does not exist yet" vs landed WebRTC code.**
`go/internal/daemon/daemon.go:14-19` (tip `84d22ff`): "the Signal bridge
and the account client do not exist yet, so the router is not reachable
from a phone — the daemon serves the control socket only until the bridge
lane lands." Yet `go/internal/webrtc/{peer,signal,bridge,framing}.go`
(pion-based, `peer.go:10-21`) and `go/internal/e2e/*` fake-Signal harness
exist in the same tip, and the migration log records P2 entries
(`docs/go-migration-prompt.md:322,477`). Resolution: the *transport
components* landed; the *daemon wiring* (account client + bridge attach)
did not. State Go as "P0+P1 landed, P2 components landed, production
phone path not wired" — not "bridge missing" and not "phone-ready".
(verified-in-code)

**D5 — Study-doc premise (self-corrected).** The investigation doc §1
(`:20`) says Rust was "the most advanced/main implementation per
documentation consulted previously" and warns to confirm. Confirmation:
it no longer holds (D1). Also §4's branch list mentions "branch Bun
(respeitar a capitalização real)" — actual name is lowercase `bun`.
Minor, but the Zig baseline must be recorded against `bun@2db64f5`.

**D6 — Overlay rule vs named exceptions.** `REPOS.md:62-66` states the
fork script fails if the fork touches *any* upstream file, then `:68-78`
lists three bounded exceptions (`browser-cdp.ts` ≤10 lines,
`browser-host.ts` ≤30 lines, changelog fragment). Not a contradiction of
fact but of wording: "only adds files" (`README.md:85-87`) is true only
modulo those exceptions. (docs-only)

**D7 — Fork sync claim aging.** `REPOS.md:80` records a past sync result
("ahead=70, behind=0") and `:17-18` upstream @ `f0e05f8ef1`; upstream has
since moved to `35b1a4a6eb` (2026-12-08) while the deployed pin stays
`5221b9a222`. The pin is deliberate (docs `:36`), but "synced with
upstream/main" is no longer literally true at the refs in §1.
(verified-in-code refs; behind-count not recomputed — no fetch performed)

---

## 5. What could NOT be accessed / verified (explicit)

1. **No builds or tests run** (brief: light audit only). All "works /
   passes" statements are docs-only unless a `path:line` citation is given.
2. **Upstream sampled, not fully read**: 753 `src/main` + 618 `src/backend`
   + 674 `packages/contracts` files were listed; bodies opened only for
   `index.ts`, `server-mode.ts`, `team-api-server.ts`, `signal-ingress.ts`,
   `acp-client.ts`, `openbot-database.ts`, `agent-service.ts`,
   `preload/index.ts` heads and listings. Per-route depth inside the 162
   `team-api/route-*.ts` files was **not** verified line-by-line.
3. **Renderer not audited** (1,251 files, classify-only per brief): the
   "UI only" judgement is by directory role + brief instruction, not a
   file-by-file read. Any host logic hiding in renderer WebRTC code was
   assessed only via the Bun bridge's own description of it
   (`headless-webrtc-bridge.ts:4-17`).
4. **`apps/auth-api` (1,469 files) and `remote/api` internals**: only
   top-level listing + head of `signal-service.ts`. JWT issuance details,
   TURN credential flow, and APNs/FCM relay specifics are **not verified**;
   the table labels them cloud-preserved on architectural grounds.
5. **Rust depth**: manifests (`Cargo.toml` of rpc/signal/headlessd crates)
   and file listings verified; bodies of `rpc.rs`, `acp.rs`, `signal.rs`
   were not opened. Rust "equivalent" cells rest on filenames + manifests
   + README/docs claims (labelled accordingly). The 82-capability figure
   is docs-only.
6. **Go depth**: `main.go`, `daemon.go:1-60`, `peer.go:1-30`, `go.mod`
   opened; the remaining ~180 files were listed, not read. P2/P3 status
   relies on `daemon.go` comments + migration-log headings.
7. **Bun fork depth**: `packages/server-headless/src/*.ts` headers + grep
   landmarks read; upstream files the fork imports were sampled as in (2).
   Whether every wave2 route is actually reachable in pin `5221b9a222`
   was **not** executed (checks exist as scripts; results are docs-only).
8. **`rodin-binaries` absent** from this machine (§1): cross-compilation
   reference could not be examined. `opencode-rust-lts` verified only to
   exist at `lts/2.4.6`; no crate-level audit (out of F2 scope anyway).
9. **No device, no network**: upstream/main is the fork clone's
   remote-tracking ref as of its last fetch (unknown date; no fetch run).
   Android version/API, POCO X7 Pro CPU names, and Zig target support are
   other fronts' deliverables — Zig-implication cells depending on stdlib
   crypto/HTTP maturity are **inference/hypothesis**, flagged as such.
10. **Mobile app contract** (the actual offerer/client half of WebRTC and
    Signal) is not in any local repo audited here; its behaviour is known
    only through host-side code and device-bug docs.

---

## 6. One-paragraph summary for the orchestrator

Upstream Electron `35b1a4a6eb` (v0.87.0) splits into a thin Electron shell
over a large portable TS core; the shipped Android host is that core run
headless by Bun at fork pin `5221b9a222` (reusing upstream files almost
verbatim), the Rust host is an archived full reimplementation on branch
`rust` (`bea0a5a`), and Go (`84d22ff`) has P0/P1 + P2 transport components
landed but its daemon is not yet phone-reachable. The biggest divergence
found: the bun-branch README still headlines "100% Rust host / Rust is the
default" (`README.md:3,68-72,133`) while the branch's own install/host-mode
scripts and the same README's release line prove Bun is the shipped
default (`install.sh:33-48`, `openbot-host-mode:3-4,60`, `README.md:19`) —
the Zig feasibility work must benchmark against Bun, treat Rust as a
blueprint, and expect WebRTC + SQLite + TLS to be the dependency crux.
