# Bun vs Rust — would Rust save memory and resources?

Short answer: **yes for the transport, but not for the total.** The dominant cost
of this stack is the agent runtime (`opencode` + `opencode.exe`, 433 MB), which is
TypeScript and would stay TypeScript. The measured part: the same server needs
**6.6 MB in Rust and 39.3 MB in Bun** — and the numbers below are what we actually
ran, with the projections labelled as projections.

## Status: the Rust host is the shipped server on the `rust` branch (`rust/openbot-headlessd`)

> Living measurements document; figures are dated. A Go host also exists on
> the diverged `go` branch (paused 2026-12-09, not merged, not measured
> here). The current 135-capability host was measured on the PC on 2026-12-12
> with a fake ACP: 14,401,880 B AArch64 musl and 9.5 MiB idle PSS; the real
> agent and the phone were not measured (see `measured.md`).

The scenario B below is no longer a projection — it is implemented and measured on
the same desktop, same agent, same workload:

| | Bun host | Rust host |
|---|---|---|
| Host process RSS | 237 MB | **5 MB** |
| Whole tree with the TS agent (no MCP) | 670 MB | **469 MB** |
| Socket ready | 2 s | **1 s** |
| SIGTERM to exit | 1–3 s | **1 s** |
| Artifact | Bun + 21.8 MB bundle | **14.4 MB AArch64 musl static (0.0.5 local); early host was 1.2 MB** |

The Rust host keeps `opencode acp` exactly as it is, so the agent's 464 MB stays.
It serves the local control socket (`/v1/status` key=value, `/v1/health`,
`/v1/metrics`, `/v1/models`, `/v1/model`, `/v1/chat`, `/v1/logs`) **and** the app's
remote path — Signal/WebRTC pairing, the Ed25519 auth handshake, the `http.request`
RPC surface the app calls, the `events` channel and the `files` channel — and the
existing controller drives it with one variable (`OPENBOT_HEADLESS_HOST_BIN`).
The remote path is implemented natively in `src/{signal,rpc,remote}.rs` (not a proxy
to the Bun host) and validated offline end to end (`tests/remote-e2e.sh`: pairing →
auth → RPC → streaming chat → attachment → interrupt). The Bun host in the fork
(`Deivisan/openbot`, branch `headless-server-mode-0850`) is the protocol reference this
host was written against and the rollback path (`openbot-host-mode bun`), not a second
product. On the phone the projection recorded with the first measurements below was
686–883 MB → **~305–505 MB**, using the measured 380 MB host delta; the measured
Rust-only tree on the phone is **~503 MB** (see "On the phone" below) — the difference
is the agent, which is the same TypeScript runtime in both trees. For what the host
answers today and what is still missing, see the "Completion" table in the root
`README.md` and the prioritised queue in `ROADMAP.md`; this document keeps the
measurements, not a percentage that changes with every release.

## What we measured

```
host tree total .................. 700–880 MB RSS (3 processes)
  bun run server-headless ........ ~385 MB
  opencode serve --stdio ......... ~294 MB   ← agent runtime (TS)
  opencode acp ................... ~137 MB   ← agent bridge (TS)
idle CPU ......................... 0.1–0.5 % of 8 cores
cold start to control socket ..... 6–9 s (warm: 1–3 s)
```

So **~52 % of the footprint is the agent**, not the transport. The Bun process
itself carries: the Bun runtime, the host's JS heap (control API, config, state
machine, WebRTC signalling) and `werift` (pure-TS WebRTC).

## Same workload, both stacks (measured 2026-12-06)

To isolate the runtime cost instead of guessing it, the same minimal server was
written twice and measured on the same machine (Arch x86_64, Ryzen 7 5700G,
16 cores, Bun 1.4.5, rustc 1.100.1):

- unix socket serving `GET /v1/status` (small JSON) and `GET /v1/models`
  (453 items, 55 KB);
- SQLite in WAL mode: one table, 1000 rows written at boot, one row read per
  request;
- 200 status requests + 20 model requests, then 2 s idle before reading
  `/proc/<pid>/status`.

| | RSS | peak (VmHWM) | threads | socket ready |
|---|---|---|---|---|
| **Rust** (`axum` + `tokio` + `rusqlite`) | **6.6 MB** | 6.6 MB | 17 | 8–11 ms |
| **Bun** (`Bun.serve` + `bun:sqlite`) | **39.3 MB** | 39.3 MB | 13 | 15–21 ms |
| binary / bundle | 2.9 MB (stripped, LTO) | — | — | — |

Same bytes served (55,891 B vs 55,886 B), same fds (10), no growth between RSS and
peak in either one. The Rust thread count is higher only because tokio spawns one
worker per core; on the 8-core phone it is ~9.

**Reading:** for the same job, Rust needs ~6× less memory. The Bun process is not
bloated by JS itself — 39 MB for a working socket+SQLite server is respectable —
it is the *host* that is big, and the extra 198 MB over that baseline is the state,
the model list and `werift`.

## What the host actually carries

`bun build --target=bun packages/server-headless/src/main.ts`:

| Metric | Value |
|---|---|
| modules in the graph | 2,273 |
| files from this repository | 1,791 |
| source lines from this repository | 328,649 |
| transpiled bundle | 21.8 MB, 367,185 lines |

## What Rust would change

The runtime baseline is measured now (6.6 MB vs 39.3 MB for the same server). The
rest is projected from the host we measured here, and labelled as such:

| Part | Bun | Rust | Basis |
|---|---|---|---|
| Runtime baseline | 39 MB | 7 MB | **measured**, same server |
| State + model list + `werift` | 198 MB (237 − 39; not split by us) | ~20–55 MB | projection: no JS object per message, no GC reserve, `webrtc-rs` instead of `werift` |
| **Host process** | **237 MB** | **~25–60 MB** | sum of the two lines above |
| Cold start to socket | 15–21 ms (minimal) / 1–3 s (host) | 8–11 ms (minimal) | **measured** on the minimal pair; the host's seconds are ACP + model probing, not the runtime |
| Idle CPU | 0.1–0.5 % | ~equal | TLS/network dominated |
| Binary | 2.9 MB (minimal server) | 12–25 MB (full host) | measured / projected |

**Saves ~180–210 MB on the host process.** The agent's 433 MB stays.

> Phone check (2026-12-06): on the POCO X7 Pro the saving held *while the agent is
> warm* — Bun 722 MB tree vs Rust 503 MB, i.e. ~219 MB — but only because the Rust
> host starts the agent at boot. Bun with the agent not yet started is 351 MB, so
> the comparison flips depending on whether a turn already happened. See
> "On the phone" below.

## The three scenarios, with the measured baseline

Totals use the desktop tree measured today (bun 237 + ACP 126 + ACP child 307 +
browser 7 = 677 MB):

| Scenario | Host | Agent | Total | Saves | Effort | Risk |
|---|---|---|---|---|---|---|
| **A. Today (Bun host)** | 237 MB | 433 MB | **677 MB** | — | — | — |
| **B. Rust host, same agent** | **5 MB (measured)** | 464 MB (measured) | **469 MB (measured)** | **~201 MB (30 %)** | done and shipping: `rust/openbot-headlessd` speaks Signal/WebRTC, the auth handshake, the RPC surface, `events` and `files`; it is the host this repository ships | low: the contract is `control.sock` + one line of JSON, so the panel, module and watchdog do not change |
| **C. Rust host + Rust agent** | 25–60 MB | ~60–90 MB (estimate; nothing to port yet) | **~90–150 MB** | **~530 MB (78 %)** | a different project: no ACP/OpenCode ecosystem in Rust, MCP servers would need Rust equivalents | high |

Read it as: **B is the shipped host, and it buys ~200 MB — not 78 %.** The dominant
cost stays the agent runtime (~430 MB, TypeScript), so scenario C is still a
different project: only a Rust agent (or another native agent) would take the
78 % line, and there is nothing to port to yet. C's precondition is still worth
doing (do not start MCP servers the host never calls — that alone was 330 MB on
the desktop). The "trim Bun with `--smol`" idea from this first draft was
**measured on the phone and refuted** (it made the host 5 MB heavier, see below).

If the goal is "minimum RAM on the phone", the honest ranking after the phone
measurements:

1. **Replace the agent runtime** (~430 MB) — biggest win, biggest cost: you lose
   the OpenCode/ACP ecosystem, MCP servers and the model tooling.
2. **Do not keep host + agent alive when idle** (~350–720 MB) — no code; needs the
   app or a timer to start the host on demand.
3. **Swap the host for the Rust one** (already built and shipped) — saves ~220 MB
   while the agent is warm (722 → 503 MB tree), and the app pairs and chats against
   it today (see the update and scoreboard below). The remaining gaps are enumerated
   in the root `README.md` ("What does not work yet") and ordered in `ROADMAP.md`;
   the Bun host stays as the protocol reference and rollback, not as the default.
4. **Port only the WebRTC transport** — **5 MB idle / 23 MB connected**, measured;
   rejected (below the 40 MB bar).
5. **`--smol` and Bun flags** — **0, and 5 MB worse** measured; rejected.
6. **The Android app** (~900 MB) is the largest block on the phone and is not this
   repository's code.

## Why Rust also helps on Android specifically

We measured the host being killed repeatedly while the device had 122 MB free and
4.8 GB of swap: a 400 MB RSS process with a GC heap that can grow is exactly the
first target of Android's reclaim. A 40 MB process with a stable working set would
not have been killed. That is a *reliability* argument, not just a footprint one.

## Why we did it, and what it cost

We did it. The Rust host (`rust/openbot-headlessd`) is the shipped server: it pairs
with the app over Signal/WebRTC, answers the `http.request` RPC surface natively,
streams over `events` and moves attachments over `files` — the whole remote path the
Bun host used to own, reimplemented in `src/{signal,rpc,remote}.rs`. That is a
rewrite of the *host*, contained by the contract that made it possible:

- `werift` is mature and pure TypeScript; `webrtc-rs` is a different maturity curve,
  and the interop work (ticket/JWKS verification, Ed25519 handshake, channel caps)
  is what the notes under "Porting the WebRTC transport" and
  `docs/rust-remote-protocol.md` record. It cost days, measured against a 40 MB bar
  for the transport alone — the full-host numbers above are what justified it.
- The control contract was already socket+JSON, so the port never touched the
  Android side: panel, module, watchdog and container are runtime-agnostic and talk
  to `openbot-headless`, not to a runtime. Swapping hosts is one config value
  (`OPENBOT_HEADLESS_HOST_BIN` → any executable that speaks the same CLI + socket
  contract), which is also the rollback (`openbot-host-mode bun`).
- The Bun host in the fork (`Deivisan/openbot`, branch `headless-server-mode-0850`)
  stays first-class as the protocol reference and the rollback path — it is a pinned
  dependency (`scripts/check-host-sync.sh` enforces the additive overlay), not a
  second product, and a release is only green with both hosts passing. What is true
  and unchanged: the Rust gain is the host's ~200 MB. The agent runtime (~430 MB,
  TypeScript) is the dominant cost in both trees, and scenario C — a Rust agent —
  remains a separate project.

## What the Rust port looks like (as built)

```
openbot-headlessd (Rust)
├── axum + hyper over unix socket   (same /v1/status, /v1/* routes)
├── tokio                            (lifecycle, cancellation)
├── webrtc-rs + sctp                 (data channels, ICE)
├── serde_json                       (same payloads)
└── spawn(agent)                     (opencode acp — unchanged, as today)
```

CLI compatibility matters more than the language: `start|stop|restart|status --json|
metrics|logs` and the `control.sock` contract are what the module, the watchdog and
the panel depend on. Anything that implements them can replace `bun run main.ts`
without touching a single line of the Android side — which is how the Rust host
took over: same controller, same panel, same watchdog, one config value.

## The agent is pluggable: measured with `ocd` (opencode in Rust)

`OPENBOT_HEADLESS_ACP_BIN` takes any ACP agent, so the runtime below the host can be
swapped too. [sphinxid/ocd](https://github.com/sphinxid/ocd) is opencode v2 rewritten
in Rust (drop-in CLI/data, ACP included) and it **works against `openbot-headlessd`
with no code change**: `agent_state=ready`, 490 models, one turn in 3.76 s.

Memory, same machine, same workload, summing the **whole process tree** (host + ACP
wrapper + its server child + plugins + MCP servers):

| | opencode 2.4.5 | ocd 0.5.4 |
|---|---|---|
| Empty config, no turn | 436 MB | **399 MB** |
| Real config (plugins + 6 MCPs), after one turn | **845 MB** | 1004 MB |
| One turn, warm | **2.3 s** | 3.8 s |

So: with a plain config `ocd` saves ~37 MB (it is the `opencode acp` wrapper that
shrinks, 121 MB → 37 MB); with this project's plugin/MCP-heavy config it is **heavier**
than opencode, because ocd runs plugins in a Bun helper process of its own. The ~350 MB
saving that matters is the host itself, not the agent. Worth retesting when the plugin
host lands, and on a phone config without the desktop MCP set.

## Porting the WebRTC transport: measured prize (2026-12-06)

The question was whether moving only the remote transport (pairing/WebRTC) to Rust
pays for itself in RAM. Measured on the Bun host, same tree, empty userData, idle 20 s
after boot, RSS median of 3 runs × 5 samples:

| Bun host | RSS |
|---|---|
| with the remote transport (today) | 246 MB |
| remote host + bridge removed at import (stub in `main.ts`) | **241 MB** |

**5 MB, 2 %.** The transport's module graph costs ~63 MB in a bare Bun
(`import werift`), but inside this host it does not add RSS: the JSC heap already
committed that slack, and removing the import does not return it. A connected session
adds its own state: a loopback `werift` pair with the three data channels costs
**+18 MB**, and after moving 30 MB of frames it holds ~85 MB of send buffers that are
not returned on close — those are SCTP buffers, so a Rust stack would hold comparable
memory.

So the prize is ~5 MB idle and ~23 MB with a phone connected — below the 40 MB bar
that would justify a second WebRTC implementation. The 350 MB that matters is the host
process. (If the phone's complaint becomes CPU in ICE/DTLS rather than RAM, that is a
different measurement.)

### Protocol map (as implemented in the Rust host)

- Host ticket: `POST /v2/remote/hosts/{hostId}/ticket` with the account bearer and
  `{ machineToken, signalHome: false }` → `{ signalUrl, ticket }`.
- Signal socket: `new WebSocket(signalUrl)`, then JSON
  `{"type":"hello","version":1,"peer":"host","token":<ticket>,"multiplex":true}`.
  The server answers `ready` with `resumeToken` and `iceServers`; a `null`
  `connectionId` means the host is published.
- Ticket: an **ES256 JWT**, audience `openbot-remote`, protocol 2, verified against
  `<apiUrl>/.well-known/jwks.json` (cached). Claims must carry `sessionId`, `hostId`,
  `userId`, `membershipId`, `role`, `authEpoch`, `sessionExpiresAt`,
  `clientPublicKey`.
- Handshake: the client sends `auth-init(ticket, clientPublicKey, clientNonce,
  signature)` over the `rpc` channel. The host checks that the ticket matches the
  Signal connection (host, session, user, membership, role, key, expiry) and verifies
  the client's **Ed25519** signature over
  `JSON.stringify(["openbot-team-v2-auth", hostId, sessionId, ticket, clientPublicKey,
  clientNonce, hostNonce ?? "", clientFingerprint, hostFingerprint])`, where the
  fingerprints are the SDP `a=fingerprint:sha-256` of both DTLS certificates. It then
  answers `auth-ready(clientNonce, hostNonce, signature)` signed with the host key in
  `openbot-team-server-v2.json`; the client replies `auth-complete`.
- Channels: `openbot-team-v2-rpc`, `openbot-team-v2-events`, `openbot-team-v2-files`
  (+ `openbot.remote-desktop.signal.v1`), frames capped at 64 KiB.
- ICE servers come from the signal `ready` message only — the repository has no
  `stun:`/`turn:` constant, so a relay is whatever central hands out.

## On the phone: POCO X7 Pro (`rodin`), 2026-12-06

Hardware and environment: Dimensity 8400-Ultra, 10.86 GB RAM + 12.58 GB zram,
ColorOS 17 (Android 17), chroot Arch Linux ARM in `/data/arch`, Bun 1.4.5 pinned in
the host userData. Everything below was measured through `adb` on the device, not
projected.

### Same workload, three runtimes

Unix socket serving `GET /v1/status` (small JSON) and `GET /v1/models` (453 items,
~55 KB); 200 status + 20 model requests, 2 s idle, then `/proc/<pid>/status`.
Two runs each, arm64 native.

| Runtime | Start to socket | RSS idle | RSS after 220 req | Peak (VmHWM) | Threads | Artifact |
|---|---:|---:|---:|---:|---:|---:|
| **Rust** (`rustc -O`, std only) | 19 ms | **1.72 MB** | **1.92 MB** | 1.92 MB | **1** | **526 KB** static |
| **Go** (1.27, stdlib, static) | 18–20 ms | 5.05–5.16 MB | 8.02–8.07 MB | 8.07 MB | 5 | 6.10 MB |
| **Bun** (1.4.5, same TS server) | 30–32 ms | 29.6–31.6 MB | 31.2–32.9 MB | 32.9 MB | 11–12 | 107 MB runtime |

Rust is ~3× smaller than Go and ~17× smaller than Bun for the same bytes served.
Go grows ~3 MB under load (GC headroom) and keeps 5 runtime threads; Rust stays at
one thread and does not grow. The runtime choice is worth **3–6 MB between Rust and
Go**, against a 350 MB Bun host, a ~430 MB agent and a ~900 MB app.

### The full host, same device

| | Bun host (default) | Rust host (`openbot-headlessd` 0.0.5) |
|---|---:|---:|
| Host process RSS | 341–354 MB | **1.0 MB** |
| Whole tree (host + `opencode acp` + `serve`) | **722–728 MB** | **~503 MB** |
| Start until control socket | 6–9 s cold, 1–3 s warm | **1.2 s** by the controller |
| `/v1/status` latency | tens of ms (controller) | **~1 ms** |
| App pairing / agents in the app | **yes** | **no at measurement time (2026-12-06)** — since implemented; see the 2026-12-07 update below |
| Agent warm at boot | no (starts on first turn) | **yes, always** |

The Rust tree is smaller only because the agent is warm; the Bun tree with the agent
not yet started is 351 MB. Since 2026-12-10 the warm-up is optional:
`OPENBOT_HEADLESS_WARMUP=0` keeps the agent down until the first turn, and
`OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S` stops it after N seconds idle (both
opt-in; see `rust/openbot-headlessd/README.md`, "Warm-up off / idle shutdown").
The "Agent warm at boot" row above is the default, not the only mode.

### `--smol` on the phone (refuted)

| Run | Bun default | `--smol` |
|---|---:|---:|
| 1 | 270.3 MB | 274.5 MB |
| 2 | 269.8 MB | 275.9 MB |

`--smol` is ~5 MB *heavier*. There is no JSC flag that removes the ~350 MB: that is
product state (database, stores, model list, JSC heap), not configuration.

### Controller 0.0.4 (official, replaces the phone patch)

> Historical release record (2026-12-07). The current source and the local
> bundle are 0.0.5; no 0.0.5 release has been tagged/published yet.

Release: <https://github.com/Deivisan/OpenBot-Server/releases/tag/v0.0.4-rust>

- `start` now passes `OPENBOT_HEADLESS_ACP_BIN` (conditional), `OPENBOT_HEADLESS_WORKDIR`
  and `OPENBOT_HEADLESS_LOG` to **both** env blocks (`runuser` and unprivileged).
  Without `WORKDIR`, `session/new` fails with `LocationNotFoundError` (default
  `/opt/openbot`); without `ACP_BIN`, the host falls back to `opencode` in `PATH`.
- `status` gained `host_rss_mb` and `tree_rss_mb`; `rss_mb` keeps the old meaning
  (whole tree) so the panel and watchdog do not change.
- Install over any local patch: `sha256sum -c sha256sums.txt && sudo sh install.sh
  ./openbot-headlessd-0.0.4-aarch64-linux` (the installer backs up the previous
  controller as `openbot-headless.bak.<timestamp>`).
- Operational note: running `openbot-headless status` by hand inside the chroot
  needs the Arch `PATH` (`/usr/bin/env PATH=/usr/local/sbin:/usr/local/bin:/usr/bin:/bin
  /usr/local/bin/openbot-headless status`), otherwise `curl` is not found and the
  status shows `phase=starting` with empty account. The module sets `PATH` itself.

## Update (2026-12-07): the Rust host pairs, chats, and is the shipped server

The transport milestone landed and then some: Signal + WebRTC + the Ed25519 auth
handshake + the `http.request` RPC surface, the `events` channel with live streaming,
and the `files` channel for attachments (`src/{signal,rpc,remote}.rs`). The app can
pair, chat, stream, stop, retry, attach and manage agents against the Rust host
alone — and since then: search/reactions/message delete (also task-scoped and around
a pinned message), read state, memories, message pins, threads (rename/delete/read
state/paging/archive/branches), the Tasks tab (start/send/stop/close/reopen, queue→
task), an in-memory message queue with edit/steer/reorder, agent folders, session
settings driven through the ACP `configOptions`, per-agent limits, backup models,
instructions, admin/host settings, storage/machine metrics/host timezone, cache and
compaction windows, background processes, and routines with a real scheduler. The path
is validated offline end to end (`tests/remote-e2e.sh`: pairing → auth → RPC →
streaming chat → attachment → interrupt; see `docs/rust-remote-protocol.md` §7).
The Rust host is what this repository ships; the Bun host in the fork is the
protocol reference and the rollback path. What is still missing is tracked where
it moves: the "Completion" table and "What does not work yet" in the root
`README.md`, the prioritised queue in `ROADMAP.md`, and
`rust/openbot-headlessd/README.md`.

### Parity scoreboard (2026-12-07)

Area → Rust (`openbot-headlessd`) vs Bun (fork `packages/server-headless`).
The percentages move with every release, so they are not restated here: the
breakdown lives in the root `README.md` (section "Completion") and the queue of
what closes the gaps in `ROADMAP.md`.
"Yes" means the surface works against that host alone; the Rust column is the
native dispatch in `src/rpc.rs`, not a loopback proxy.

| Area | Rust | Bun |
|---|---|---|
| Local control socket (`/v1/status`, `health`, `metrics`, `models`, `model`, `chat`, `cancel`, `logs`) | Yes | Yes |
| ACP agent (any `OPENBOT_HEADLESS_ACP_BIN`) | Yes (pluggable, measured with `ocd`) | Yes |
| Signal publish + WebRTC answerer | Yes | Yes |
| Ed25519 auth handshake (ticket/JWKS, fingerprints) | Yes | Yes |
| Compatibility probe + protocol floor | Yes (min 9; 426 below) | Yes (9/10, adapters below) |
| Agents: list/status/create/edit/delete | Yes | Yes |
| Conversation + pagination, send/interrupt/retry-turn | Yes (202 receipt + `events`) | Yes |
| Streaming events (`turn-started`, deltas, `runtime-snapshot`) | Yes | Yes |
| Files channel + attachments (upload/preview/delete) | Yes | Yes |
| Search, reactions, message delete | Yes | Yes |
| Read state (read/unread, conversation-reads) | Yes | Yes |
| Agent memories | Yes | Yes |
| Message pins + sidebar pins | Yes | Yes |
| Sidebar/UI state (folders, hidden, colours, notification levels) | Yes | Yes |
| Model picker (per-agent model, model lists, steering) | Yes | Yes |
| Routines (CRUD, test run, history) | Yes, with a 30 s scheduler | Yes |
| "New chat" (context reset) | Yes | Yes |
| Channels list | Yes (rows + real counters from the channel projections) | Yes |
| Host update status | Yes (live release check; remote install disabled) | Yes |
| Desktop channel (remote screen/browser) | No (per-stream `unsupported`) | Yes |
| Threads: rename, delete, read state, older pages | Yes | Yes |
| Message queue (enqueue while busy, edit, cancel, steer, reorder) | Yes (persisted) | Yes (persisted) |
| Tasks (`agent-tasks`: list/read/start/send/stop/close/reopen, queue→task) | Yes | Yes |
| Thread branches (`agent-threads/branch`, provenance + history copy) | Yes | Yes |
| Thread replies, start/send with files, cross-agent thread requests, waits | Yes | Yes |
| Direct member threads, identity routes | No | Yes |
| Storage (usage/clear/delete-file/disk), machine metrics, host timezone | Yes (timezone writes need `OPENBOT_HEADLESS_ALLOW_HOST_WRITES=1`) | Yes |
| Agent admin: folders, session settings, per-agent limits, backup models, instructions, admin/host settings | Yes | Yes |
| Host admin: restart/update/release, appearance, personality, turn limits, voice model, key rotation, notification rules | Partial (all served except key rotation, blocked on the keystore, and notification rules, deferred to push) | Yes |
| Providers/MCP/skills/plugins admin (`provider-*`, `mcp-*`, `skills-*`) | Yes | Yes |
| Protocol 4–8 wire adapters | No (426 below protocol 9) | Yes |
| Home moves (`go-away`), reconnect backoff/jitter, `resumed` peer-ready | Yes | Yes |

**Reading the scoreboard:** 32 areas, Rust completes 26, 3 are partial (channels list,
host update status, host admin) and 3 are not served at all. The scope is now Rust 100%
— every area — after the owner reversed the 2026-12-07 P2 refusal on 2026-12-08:
providers/MCP/skills and host admin landed in that migration. The remaining gaps are the
desktop channel, direct/identity routes and protocol 4–8 adapters (lanes running), plus
the three partials (channels list counters are zero until Rust traffic populates the
projections; host update has no install path; host admin waits on the keystore and push).

## Decision (2026-12-06, revised): Rust is the shipped host

- **The Rust host is the server.** Same control contract, **5 MB of host RSS
  (measured)** and the start the tables above measure at 1 s against 2 s, plus the
  app-facing protocol — pairing, chat, attachments and agent management run against
  it alone (scoreboard above).
- **Bun stays the reference implementation and the rollback path.** Switch is one
  config line plus `restart` (`openbot-host-mode rust|bun`); a release is green
  only with both hosts passing.
- **Porting the transport is closed by measurement**: 5 MB idle / 23 MB connected,
  below the 40 MB bar. Porting the *whole* Bun team API stays a separate project
  (4,926 files / 1.02 M lines in the graph) and is not started; the Rust host
  instead serves the subset in the scoreboard above natively. What remains is
  tracked in `ROADMAP.md` (P0 → P1 → P2), not here.
- **Open cheap item** (recorded 2026-12-06): warm-up off / idle timeout in
  `openbot-headlessd`, then the Rust tree falls from ~503 MB to ~5 MB (the host
  alone) when no turn is running.

### Switch and rollback on the device

```sh
# use the Rust host
printf 'OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd\n' >> /etc/openbot-headless.conf
/usr/local/bin/openbot-headless restart

# back to Bun
sed -i '/^OPENBOT_HEADLESS_HOST_BIN=/d' /etc/openbot-headless.conf
/usr/local/bin/openbot-headless restart
```

With the Rust host selected, the app pairs and chats over Signal/WebRTC as it
does against Bun (scoreboard above). The gaps are the current-state lists in the
root `README.md` ("What does not work yet") and `ROADMAP.md` — desktop channel,
tasks/branches, providers/MCP admin, host admin, voice, channels/connectors and
protocol 4–8 adapters — where an unimplemented screen still needs the Bun host.
The percentages above are a snapshot; they are maintained in the root `README.md`
("Completion"), not here.
