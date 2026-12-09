# Zig headless host — proposed architecture (feasibility study, front F4)

> Status: design document only. No code in this study changes the shipped Bun
> host, the controller, or the module. Baseline read on 2026-12-08:
> worktree `~/Projetos/.wt/server-zig`, branch `ideias-zig` at `2db64f5`
> ("docs(readme): hyperlink the Bun 0.1 release"), in
> `Deivisan/OpenBot-Server`. Evidence legend used throughout:
> **[code]** = read in the named source file; **[doc]** = project doc;
> **[web 2026-12-08]** = external fact fetched that date (URL + date in
> `DEPENDENCIES.md`); **[unverified]** = plausible, not yet proven on the
> toolchain/device — a sibling front owns the install/build facts.

## 1. What must not change (today's contracts)

The Zig host is a *fourth implementation of the same host contract*, behind
the same controller. It does not get its own protocol.

### 1.1 Controller lifecycle — `bun/openbot-headless` [code]

The bash controller already supports any host binary via
`OPENBOT_HEADLESS_HOST_BIN` ("set it to any executable that speaks the same
CLI + control socket", `bun/openbot-headless:46-48`). The Zig host must
preserve, without controller changes except the two noted in §1.3:

| Contract | Detail [code: `bun/openbot-headless`] |
|---|---|
| Commands | `start|stop|restart|status [--json]|metrics [--json]|is-active|logs|config|enable|disable|update` (line 659-674). `is-active` exit 0 = running, 3 = stopped. |
| Launch | `setsid runuser -u openbot -- env <explicit list> sh -c "cd $WORKDIR && <host>; echo exited rc=$?" >>$LOG 2>&1 &` (291-300). Host does **not** inherit the controller's environment — everything arrives via the env list below. |
| Start lock | `flock -w 60` on `$RUNDIR/start.lock` (246-247); dirs created *before* the lock (243); log rotated at >2 MB to `.1`, appended never truncated (255-258). |
| Start confirm | Poll ≤45 s (`OPENBOT_HEADLESS_START_TIMEOUT`): process found **and** socket answers with a line starting `account=` → "online em Ns" (304-320). Alive-but-mute after timeout = failure exit 1, log tail shown. |
| Stop | Writes manual-stop marker first; `SIGTERM` to the process *group* (`-$pgid`), wait ≤20 s, then `SIGKILL` group; removes pidfile/socket/launcher.pid **only if a host was found** (331-356). |
| Pid discovery | `bun_pid()`: pidfile primary, verified via `/proc/<pid>/comm` ∈ {`bun`, `openbot-headles` (15-char truncation), `openbot-headless`} **or** cmdline grep `HOST_MATCH` (default `server-headless/src/main.ts\|openbot-headlessd\|openbot-go-hostd`), else `/proc` scan (70-103). |
| Status fields (`status_pairs`, 371-500) | `running,pid,phase,account,email,server,remote,remote_signal,remote_peers,loopback,stale,message,version,uptime_s,rss_mb,host_rss_mb,tree_rss_mb,threads,cpu_pct,manual_stop,host_impl,agent_impl,model,turn_limit,agent_state,bun_rss_mb,total_rss_mb`. Additive only — "Status/JSON is contract: don't rename what the panel reads" (`AGENTS.md`). |
| Status honesty | `stale=1` + last-good cache ≤90 s when the socket misses but the pid lives; a dead pid **never** reports stale/online (386-399). Panel must not paint "Desligado" without proof. |
| Metrics | Device fields from `/proc/meminfo`, loadavg, thermal zone 0, battery; `rss_mb/threads/cpu_pct` are 0 (honest) when stopped (525-567). |
| Tree metrics | Whole process *tree* RSS (`ps` parent walk) + live CPU% sampled over 0.4 s or from `cpu.cache` (115-167). The ACP agent child is therefore counted in `tree_rss_mb` but not in `host_rss_mb` — the panel splits them. |

Environment the controller forwards when set (270-290) — the Zig host must
read exactly these names, nothing invented:
`HOME=/var/lib/openbot`, `XDG_RUNTIME_DIR=/run/openbot-headless`,
`OPENBOT_HEADLESS_USER_DATA`, `OPENBOT_HEADLESS_CONTROL_DIR`,
`OPENBOT_HEADLESS_WORKDIR`, `OPENBOT_HEADLESS_LOG`,
`OPENBOT_HEADLESS_MODEL` (only if set; empty keeps the roster untouched —
the controller deliberately does not pin a model by default, 42-45),
`OPENBOT_HEADLESS_ACP_BIN`, `OPENBOT_OPENCODE_PATH`,
`OPENBOT_HEADLESS_LIVE_VOICE`, `OPENBOT_CODEX_PATH`, `CODEX_HOME`
(both dormant — live voice was removed from scope 2026-12-08, `AGENTS.md`),
`OPENBOT_HEADLESS_PUBLISH`, `OPENBOT_HEADLESS_SIGNAL`,
`OPENBOT_HEADLESS_DEBUG_FRAMES`.

Config file `/etc/openbot-headless.conf` is *sourced by the controller*
(25-27); the host only sees the resulting env. Defaults: userData
`/var/lib/openbot/.config/OpenBot`, log
`/var/lib/openbot/openbot-headless.log`, workdir `/opt/openbot`,
runtime `/run/openbot-headless/control.sock`, persist
`/mnt/data-android/adb/openbot` (manual-stop marker lives there).

### 1.2 Control socket — `ServerMode` dialect [code]

Unix socket `$CONTROL_DIR/control.sock`, HTTP/1.1 over it
(`curl --unix-socket … http://openbot/v1/…`), plain-text `key=value` lines
(split on first `=`), `content-type: text/plain`, `cache-control: no-store`
[`src/main/server-mode.ts`:227-265 in the fork]. Routes:

```
GET  /v1/status          version, account, email, account_issue, account_message,
                         server, server_name, server_message, memory_level,
                         memory_limit (bytes), memory_available (bytes), turn_limit
POST /v1/login/start     form: email[, name]      -> challenge, expires_at, resend_at | error=…
POST /v1/login/verify    form: challenge, code[, name]
POST /v1/login/claim     form: claim[, name]
POST /v1/name            form: name
POST /v1/mobile-connect  -> qr (base64), expires_at
POST /v1/logout
anything else            -> 404 not_found ; body too large -> 413 too_large
```

Rules to mirror [code]: a second instance must probe `GET /v1/status`,
refuse to start if it answers 200, and unlink a stale socket otherwise
[fork `packages/server-headless/src/main.ts`:101-121]; socket dir mode
`0700`. `turn_limit` from total RAM: ≤5 GiB→2, ≤10 GiB→8, else 16
[main.ts:255-260]. Memory levels `ok|low|critical` from `/proc/meminfo`
available vs total-derived thresholds [main.ts:246-253].

The Rust host shows the additive-field pattern the Zig host should copy:
extra lines `host_impl=rust`, `agent_state=…`, `agent=…`, `models=…`,
`model=…`, `config_loaded=…`, `uptime_s=…` on `/v1/status`, plus JSON
`/v1/health`, `/v1/metrics`, `/v1/models`, `/v1/chat`, `/v1/cancel`
[`rust/openbot-headlessd/src/main.rs`:93-183]. **Zig must emit
`host_impl=zig`** — the controller reads `host_impl` from the socket first
and only falls back to cmdline guessing when the line is absent
(`bun/openbot-headless`:408, 454-466).

### 1.3 Two integration notes for the day a Zig host ships (not done here)

1. **Binary name / pid discovery.** A binary named e.g. `openbot-zig-hostd`
   has `comm` truncated to `openbot-zig-hos`, which matches neither the
   `comm` list nor default `HOST_MATCH`. Naming the binary
   **`openbot-headlessd`** makes `comm` truncate to `openbot-headles`
   (matched) — the same name the Rust host uses, so `HOST_BIN` just points
   elsewhere. Recommended for the study binary too. If a distinct name is
   wanted, integration needs a one-line `HOST_MATCH` addition and a
   `host_impl` cmdline branch in `status_pairs` — flagged, out of scope for
   `experiments/zig/`.
2. **Panel badge.** `host_impl` is already dynamic (`bun|rust|go` today);
   `zig` is a new additive value. `agent_impl` (`rodin|opencode`) is derived
   controller-side from the configured agent path, not from the host.

### 1.4 userData persistence — file compat is a hard requirement [code]

The Zig host opens the *same* `OPENBOT_HEADLESS_USER_DATA` directory and
must read/write the Bun host's files byte-compatibly:

- **SQLite `openbot.db`** (`$userData/openbot.db`) — canonical state:
  orchestration events + projections (`projection_agents`,
  `projection_agent_threads`, turns, mailbox, provider sessions, pins,
  search FTS…), schema gated by `schema_migrations(version, applied_at)`,
  `PRAGMA journal_mode=WAL`, `busy_timeout=5000`
  [`src/backend/database/database-core.ts`:52,61-67]. Writes go through
  command-id dispatch (idempotent commands, sequences)
  [`openbot-database.ts`:151-161]. **A Zig host that invents its own schema
  is dead on arrival**: it must run the same migration SQL sequence and the
  same projection writes, or it must refuse to open a DB it doesn't
  understand. This is the single largest correctness risk in the study (§5).
- **Shared agent tables** `agent-data.db` under the shared root, owned in
  Bun by a supervisor + separate host child process
  [`src/backend/agent-data/agent-tables.ts:42`, main.ts:611-630]. A Zig
  prototype may simplify to a second connection in-process, but must keep
  the file format and table-metadata contract identical.
- **Encrypted stores** over the `obk1` file-key cipher (pure `node:crypto`,
  no keyring/dbus): provider credentials
  (`openbot-provider-credentials-v1.json`), vault, password-manager
  connectors, messaging credentials, ingress queue key [main.ts:380-398,
  473-610, 800-803]. [unverified] Zig std can reproduce this (ChaCha20-Poly1305
  / AES-GCM + HKDF in `std.crypto`) — the exact obk1 envelope bytes must be
  pinned from `secret-storage-cipher.ts` before any write path is enabled.
  Read-only-first is the safe rollout: never write a store format you have
  only reverse-engineered from one sample.
- **Plain JSON stores**: team identity `openbot-team-server-v2.json`
  (hosts, members, identity incl. Ed25519 public key), account session
  `openbot-central-auth-v1.bin`, push registrations
  `openbot-push-notifications-v1.json`, sidebar layout/pins, library
  folders, dashboard, skill-learning, voice keys/preferences
  [main.ts:287-357, 428-467, 753-772, 1050-1053].
- **Attachments/mailbox files** under userData (`remote-attachments`,
  `remote-shared-files`, `remote-workspace-files`, `agent-import-uploads`
  swept at boot [main.ts:1003-1014]).

### 1.5 Team protocol & team HTTP API [code]

Transport (today): the app reaches the host only via WebRTC DataChannels;
the Bun `TeamWebRtcHostPeer` proxies RPC frames to the loopback HTTP team
API (`localApiPort`, `headless-remote-host.ts`:74-75, 221-228). The Zig host
should **invert this**: one in-process router, two adapters (loopback HTTP
for local/debug parity + WebRTC RPC framing). No self-HTTP calls.

Wire facts to preserve [code: `packages/contracts/src/team-protocol/webrtc-framing.ts`]:

```
channels (labels):  rpc    = openbot-team-v2-rpc
                    events = openbot-team-v2-events
                    files  = openbot-team-v2-files
                    desktop= openbot.remote-desktop.signal.v1   (refused: no desktop)
limits:  JSON frame ≤ 2 MiB · binary frame ≤ 64 KiB · file ≤ 100 MiB · file set ≤ 250 MiB
         bufferedAmount low-water 1 MiB / high-water 4 MiB (send drain)
auth frames: auth-init{ticket, clientPublicKey, clientNonce, signature}
             auth-ready{clientNonce, hostNonce, signature}
             auth-complete{…} → auth-confirmed{…}
rpc frames:  {version:2,type:"request",requestId,operation,payload}
             {version:2,type:"response",requestId,result|error{code,message,retryable,status?}}
event frames:{version:2,type:"event",sequence,payload} · event-ack{throughSequence}
             event-reset{nextSequence} · event-control{…}
file frames: file-open{transferId,name,size,mimeType,sha256,requestId?}
             file-ack{transferId,receivedThrough} · file-complete{…} + binary chunks
```

Hard-won invariants from the 2026-12-08 device bugs (`AGENTS.md`
"Debugging no aparelho", `docs/device-bugs-2026-12-08.md`) — these are
protocol law for any reimplementation:

- Emit **`event-reset{nextSequence}` before the first event of every peer**;
  flush/deliver events **only after auth**; purge pending `rpc` when a
  connection drops; an auth failure closes **only that peer**, never the
  Signal socket. (Unified symptom was: peer died ~1 s after authenticating
  on every sidebar burst.)
- **Every wire string limit is in UTF-16 units** (JS `.length`) — truncate
  and validate by code units, never by Unicode scalar count.
- `routine_wire` emits **`botId`** (the client projection discards
  `agentId`); the recurring-listing excludes `kind:"once"` (one-shots live
  only under `routines-once/*` with their own builder).
- sqlite access must never spawn the `sqlite3` CLI per query (burst
  latency); persistent connection with `busy_timeout`.

**Team HTTP surface the headless Bun actually serves** — enumerated from
`TeamApiServer` wiring in fork `main.ts` (1088-1167), not from the desktop
app. The server imports ~120 route modules (`src/main/team-api-server.ts`:
506-660+); which ones *answer* depends on the dependency handles passed in
`main.ts`. Present handles ⇒ routes announce capabilities and serve:

`agents` (AgentService), `mailbox`, `browser` (**HeadlessBrowserHost —
refuses every call**, main.ts:646), `routineRunPlaces`
(`agentService.routineRecords`), `vault` + `passwordManagers` +
`onePasswordConnector` + `bitwardenConnector` (capabilities
`vault-v1..v4`, `password-managers-v1`, `*-connector-v1`),
`connectors{github, messaging}` (`connectors-v1`, `channel-chats-v1`),
`channels`, `sidebarLayout`, `sidebarPins`, `libraryFolders`,
`dashboard`, `agentImport`, `hermesImport`, `voiceTranscription`
(`POST /v1/voice/transcribe`, `voice-transcription-v1`),
`pushNotifications` (+ `android-registration` route), `skills` +
`admin{agentTemplates, voiceModel, skills, skillLearning}`.
`liveVoice` is present **only** with `OPENBOT_HEADLESS_LIVE_VOICE=1`
(capability `live-voice-v1`, `POST /v1/live-voice/{start,stop}`) — dormant
by default, and #23 left scope 2026-12-08 (owner decision, `AGENTS.md`).

Absent handle ⇒ the route answers its honest unavailable shape
(400 unsupported / 404), and the capability is **not announced**. The Zig
rule is identical and stricter: *announce only what is implemented*
(the Rust guard `scripts/check-capability-routes.py` enforces exactly
this for capabilities; copy the discipline).

Known-missing routes on device today (app calls, host 400s —
`docs/device-bugs-2026-12-08.md`): `push-notifications/android-registration`
(now served post-wave2), `workflows/list`, `admin/host/local-servers`,
`GET analytics`, `admin/skills/list`, `usage-credits/list`,
`admin/providers/accounts/*`, `mcp-servers`, `host/personality`,
`connectors/*` (partially landed wave2). A Zig P0 does not need to fix
these; it needs to not regress the served set it claims.

### 1.6 ACP to the external agent [code]

The agent is **not** part of the host: OpenCode-Rodin (Rust binary,
opencode 2.4.6) via the shim `/var/lib/openbot/bin/opencode-rodin` +
`OPENBOT_OPENCODE_PATH` [AGENTS.md]. The Bun host's provider layer
(`parseOpencodeVersion` in `cli.ts` accepts only `opencode vX.Y.Z`, which
is why the shim exists) is Bun-specific plumbing. For Zig:

- Resolve the executable from `OPENBOT_OPENCODE_PATH` ≻
  `OPENBOT_HEADLESS_ACP_BIN` ≻ `PATH=opencode`; exec it **verbatim** — no
  version-string gate (the shim, when pointed at, already translates).
- Spawn per session over stdio pipes; JSON-RPC 2.0, newline-delimited:
  `initialize` → `session/new` (with `configOptions` carrying models) →
  `session/prompt` (streaming `session/update` notifications, filter
  `agent_message_chunk` for chat text) → `session/cancel`;
  agent→client requests (`session/request_permission`) must be answered,
  not dropped [AGENTS.md Rust-ACP notes; `rust/.../acp.rs`].
- The ACP pair is **lazy**: spawned per session, host reaps the idle CLI
  after ~11 min in Bun [AGENTS.md, measured]. Idle-RSS measurements must
  state which side of that reap they sampled (§`BENCHMARK_PLAN.md`).
- Never attribute agent RSS/CPU to the host: controller `tree_*` vs
  `host_*` split exists precisely for this.

### 1.7 Signal + account publish flow [code]

1. `POST /v2/remote/hosts/register` (hostId, name, ownerMembershipId,
   devicePublicKey, automatic) — idempotent, stores machine token in the
   account session file [`headless-remote-host.ts`:170-188].
2. `POST /v2/remote/hosts/{id}/ticket` → `{signalUrl, ticket}` (215-220).
3. Signal WS handshake: client hello `{type:"hello", version,
   peer:"host", token, multiplex:true, goAway:true}`; server messages
   `ready|host-waiting|go-away|sessions-ended|account-profile-changed|
   account-servers-changed|peer-ready|offer|answer|ice-candidate|
   ice-restart|disconnect|error` [`headless-webrtc-bridge.ts`:431-847].
4. Host **answers** offers (phone is always offerer): apply remote SDP,
   create answer, send it *immediately* (trickle — do not wait for ICE
   gathering against an unreachable STUN/TURN), hold local candidates
   until the answer is sent, then trickle; start transports without
   waiting (761-798). Queue remote candidates until remote description
   exists (807-824).
5. Ticket verification binds the peer: `verifyRemoteSessionTicket`;
   DTLS fingerprints from local/remote SDP gate the `connected` report
   (1026-1033).
6. Housekeeping that must be mirrored: reconnect backoff 1 s→30 s with
   jitter; `rate_limited` ⇒ 60 s hold (+5 s spread); ready deadline 30 s;
   TURN refresh interval (546-561); terminal codes
   `session_revoked|authentication_required|host_busy` and WS close 4000
   end the host connection (85-86); `go-away`/home-move replaces only the
   Signal socket — peers whose `rpc` channel isn't open are dropped,
   healthy peers survive (252-293); client reconfirm grace
   (`SIGNAL_CLIENT_RECONNECT_GRACE_MS + 60 s`, counted in Signal-*online*
   time, paused while disconnected) drops ghost sessions (568-634);
   `/health/ready` probe (10 s timeout) decides home-staleness, 3 strikes
   ⇒ move [`headless-remote-host.ts`:123-136].
7. Publish loop: retry with backoff 5 s → ×2 → 300 s cap, waits 30 s for
   sign-in; `OPENBOT_HEADLESS_PUBLISH=0` disables (loopback-only harness)
   [main.ts:1277-1315]. Path lost/restored/closed drive push-notification
   registration lifecycle [main.ts:1182-1188].

## 2. Boot / shutdown shape (mirror `main.ts`)

```
1. parse env (§1.1) → ensure userData + socketDir (0700) → probe socket, refuse/stale-unlink
2. control socket LISTENING FIRST (CLI/panel must answer during slow init)
3. team router up (loopback HTTP adapter) → port known → apiUrl in status
4. background: account init → publish loop (§1.7) · agent service init → messaging start
5. prewarm shared-tables; reconcile sidebar/library/dashboard (warn-only on failure)
shutdown (SIGINT/SIGTERM/SIGHUP): stop publish → remote/Signal → team API →
  connectors/messaging → tables → voice → push → control socket → unlink socket → exit(0)
  with a 5 s failsafe timer forced at entry [main.ts:1392-1430]
```

Every store load is **warn-and-continue** in the headless host (a broken
vault file must never take the host down at boot, main.ts:287-313) — with
the exceptions: agent store init failure and team identity configuration
failure are fatal (281-284, 766-772). Keep that asymmetry.

## 3. Proposed module layout (`experiments/zig/src/`)

```
experiments/zig/
  build.zig            # targets: host (aarch64-linux, musl/glibc per spike), webrtc-spike
  src/
    main.zig           # boot order §2, signal handlers, shutdown sequence
    config.zig         # env (§1.1) + conf defaults; single source of names
    log.zig            # line log to OPENBOT_HEADLESS_LOG (append, ISO ts); DEBUG_FRAMES gate
    control.zig        # unix-socket HTTP server, ServerMode dialect (§1.2), status lines
    cli.zig            # optional: status/login/logout subcommands over control.zig client
    router.zig         # team operation dispatch: (operation,payload,ctx) -> result|error
    capabilities.zig   # announced set == implemented set (compile-time list + guard test)
    team_http.zig      # loopback HTTP adapter over router (127.0.0.1, ephemeral port)
    peer.zig           # WebRTC peer state machine: auth frames, event-reset, sequence/ack
    events.zig         # event log, per-peer sequences, backpressure (1 MiB low / 4 MiB high)
    files_xfer.zig     # §1.5 file frames: streaming sha256, 64 KiB chunks, ack/resume
    acp.zig            # Rodin child: spawn, pipes, JSON-RPC, session/prompt/cancel, reap idle
    account.zig        # central auth REST: register/ticket/verify/push send (HTTPS client)
    signal_ws.zig      # Signal client state machine (§1.7.3-6) over ws_client
    ws_client.zig      # RFC6455 client: handshake, masked frames, fragments, ping/pong, close
    webrtc.zig         # libdatachannel C-API binding (scenario A) behind a small interface
    store/
      sqlite.zig       # thin C-API wrapper over amalgamation (prepared stmts, txn, busy_timeout)
      db_core.zig      # openbot.db: migrations (same SQL!), dispatch/command-id, WAL
      projections.zig  # agents/threads/messages/mailbox/pins/search reads+writes
      json_stores.zig  # team identity, push regs, sidebar, library, dashboard (atomic write)
      secrets.zig      # obk1 envelope read/write (pinned format, §1.4) — read-only until proven
    domain/
      agents.zig  threads.zig  routines.zig  queue.zig  memories.zig  folders.zig  limits.zig
    vendor/            # pinned C sources (sqlite3.c/.h, libdatachannel+deps) — see DEPENDENCIES.md
```

Threading model (proposal, [unverified] against the pinned Zig std.Io):
single evented core thread owns router/store/ACP state; worker threads
only where blocking is unavoidable — ACP stdout reader (one per session),
Signal WS reader, storage scans (the Rust host runs `df`/scans off the
async runtime for exactly this reason), and libdatachannel's own callback
threads, whose callbacks **copy** payload bytes into a bounded queue and
return — a C callback must never allocate through the Zig allocator or
touch core state. SQLite: one connection owned by the core thread;
long scans on a worker with its own read-only connection.

## 4. Scenario A vs Scenario B (study §6)

**Scenario A — own code 100% Zig, justified C/C++ deps linked.**
All domain/protocol/integration code above is Zig. Linked externals:
SQLite amalgamation (C), libdatachannel + libjuice + usrsctp (C++) and
mbedTLS (C) — details and licences in `DEPENDENCIES.md`. TLS 1.3 client
for Signal/account traffic: std (prototype) with mbedTLS as the escape
hatch (§5.3 there). This is the recommended evaluation configuration.

**Scenario B — strict: no C/C++/Rust runtime code at all.** Everything in
`vendor/` must be replaced by Zig implementations. Component breakage:

| Component | Breaks in B? | What pure-Zig replacement costs (estimate, [unverified]) |
|---|---|---|
| SQLite (`openbot.db`, WAL, migrations, FTS) | **Yes — hard** | A byte-compatible SQLite file-format engine (WAL, b-tree, overflow, FTS5, `sqlite3` semantics the migrations rely on) is a multi-month project with correctness risk on *user data*. No shortcut: format compat is the requirement (§1.4). Effort: **very high** (person-months, plus a permanent differential-test burden vs real SQLite). |
| WebRTC media path (ICE/STUN/TURN, DTLS, SRTP, SCTP, SDP) | **Yes — hard** | Full stack from scratch: ICE agent + TURN client, DTLS 1.2 handshake/record layer (std has TLS 1.2/1.3 *client* pieces, no DTLS [web 2026-12-08, §5.3]), SCTP (ordered/unordered, fragmentation, retransmit), SRTP keying if media ever needed, SDP parse/generate trickle semantics. Effort: **very high**; this alone likely exceeds the whole rest of the port. |
| TLS client (Signal `wss`, account HTTPS) | Partially | `std.crypto.tls` client exists but is TLS 1.3-centric in community libs built on it ("Zig only supports TLS 1.3" — karlseguin/websocket.zig README [web 2026-12-08]); CA-bundle rescan per connection unless managed [code in that README]. Workable for prototype, fragile vs TLS-1.2-only endpoints. Effort: **medium** (hardening, bundle caching, SNI/ALPN edge cases). |
| DTLS (for WebRTC, distinct from TLS) | **Yes** | No DTLS in Zig std found [web 2026-12-08]. Building it on std TLS primitives is possible but is security-critical hand-rolled crypto protocol code. Effort: **high**, risk: **high**. |
| WebSocket client | No | ~170-400 lines of own Zig over a TLS stream (handshake, masking, fragments, ping/pong, close) — the shape is documented and small [web 2026-12-08]. Effort: **low**. |
| JSON, HTTP server/client, SHA-256, Ed25519/X25519, zlib-class compression | No | std covers these (`std.json`, `std.http.*` server-side WS upgrade included, `std.crypto.hash.sha2`, `std.compress`). Caveats in `DEPENDENCIES.md`. Effort: **low**. |
| libjuice (ICE) alone | Yes (inside WebRTC row) | ICE without libdatachannel still needs STUN/TURN/consent-freshness — counted in the WebRTC row. |

Scenario B verdict for the decision doc: **not viable as a production
host** without accepting (a) a from-scratch SQLite-compatible engine and
(b) a from-scratch WebRTC stack — i.e. re-implementing the two hardest,
most correctness-sensitive components in the system, in Zig, with no
upstream to patch-security through. B remains useful as a *measurement*
question ("how much of the host is left when the C deps are stripped?")
for the prototype core (control socket, router, ACP, JSON) — the
benchmark plan keeps B-shaped components measurable without pretending
the full host exists in B.

## 5. WebRTC stack options (the hard part, expanded)

| Option | Stack | Pros | Cons / risks |
|---|---|---|---|
| **A1 (recommended)** | libdatachannel C API (NO_MEDIA, NO_WEBSOCKET) + libjuice ICE + usrsctp + **mbedTLS 4.1+** static | Purpose-built C API (`rtcCreatePeerConnection`, data-channel callbacks, `rtcSetLocalDescription`…); Android is a listed platform; both TLS backends maintained (mbedTLS 4.1 support landed in libdatachannel 0.25.0 [web 2026-12-08]); NO_MEDIA drops SRTP/media entirely — we are datachannel-only, and the bridge already refuses the browser-egress channel [code:981-985] | C++ build inside a Zig build (CMake or direct file list — spike decides); callback threading discipline (§3); MPL-2.0 file-level copyleft on the library (manageable, `DEPENDENCIES.md`); DTLS via mbedTLS (no DTLS 1.3 — fine, peers negotiate 1.2) |
| A2 | Same, with **OpenSSL** backend (system `.so` in chroot, or vendored static) | Most-tested libdatachannel backend; Arch ARM ships openssl aarch64 [web 2026-12-08]; DTLS 1.3 available in OpenSSL 4.1 | Dynamic-to-system = pacman upgrade can change ABI under the host (the chroot is a living Arch install); vendored static adds MBs and a manual security-update duty; OpenSSL 4.x churn already visible in libdatachannel changelogs [web 2026-12-08] |
| A3 | Pure-Zig WebRTC (hand-rolled over std) | Scenario-B purity | No mature Zig WebRTC library found [web 2026-12-08, unverified-negative]; is Scenario B's WebRTC row — months of work, cryptographic-protocol risk. Reject for the study; revisit only if A1 spike fails on Android linking specifically. |
| A4 | Process split: Zig host + tiny native WebRTC sidecar (the Go-host pattern in this repo: sidecar skeleton) | Isolates C++ build/threading from Zig core | Two binaries/processes to supervise; IPC framing of frames between them is new protocol surface; contradicts "one binary" simplicity the study wants to measure. Keep as fallback if A1 linking into the Zig binary fails. |

Whichever option: the Signal state machine (§1.7) and peer auth/event
semantics (§1.5) stay **own Zig code** — the library only owns
ICE/DTLS/SCTP/SDP mechanics. That boundary is what makes the benchmark
fair (§`BENCHMARK_PLAN.md`): component costs separate cleanly.

## 6. Explicit non-goals

- Electron/desktop parity, renderer UI, browser host (refuses today, stays
  refused), remote desktop (`desktop` channel closed), live voice /
  Codex delegation (removed from scope 2026-12-08 by owner decision),
  WhatsApp/Slack/Discord/Telegram drivers (Bun-host wiring exists; Zig
  prototype marks messaging **unsupported honestly**, announces nothing).
- Providers/MCP/skills admin beyond the opencode-only backend (out of
  scope by project decision, `AGENTS.md`); custom-agent spawner;
  Mobile Connect endpoint returns null exactly as today
  (`getMobileConnectHost: () => null`, main.ts:1236) — a registered open
  item, not a Zig task.
- Rewriting the controller, panel, module, or `verify-headless.sh` gates;
  touching the Bun fork; two hosts on one `control.sock` (ever).
- Compiling on the device by default (owner policy: build in cloud/PC,
  deploy artifact — `AGENTS.md`); the benchmark runs the artifact.
- Scenario B as a shipping configuration (§4).

## 7. Open spike questions (hand to the toolchain/prototype fronts)

1. Exact installed Zig version + `std.Io` shape; does `std.http.Client`
   expose any WS upgrade? (Expected answer per §`DEPENDENCIES.md`: no —
   own `ws_client.zig` regardless.) [unverified until sibling front reports]
2. libdatachannel with `NO_MEDIA=1 NO_WEBSOCKET=1 USE_MBEDTLS=1` linking
   into a Zig `aarch64-linux` (musl) binary: CMake-driven prebuilt static
   libs vs compiling the C++ file list from `build.zig`. glibc-vs-musl
   target for the chroot (the chroot is Arch ARM glibc — target triple
   must match what runs there; `aarch64-linux-android`/Bionic is **not**
   the deployment target, the chroot is).
3. mbedTLS 4.1 (PSA Crypto API path) vs 3.6 LTS for the DTLS backend —
   libdatachannel 0.25.0 added 4.1 support [web 2026-12-08]; pick by spike
   result, pin by hash either way.
4. obk1 envelope format (§1.4) — byte-level spec from
   `secret-storage-cipher.ts` + a fixture encrypted by Bun, decrypted by
   Zig, before any secrets-writing code.
5. Migration SQL provenance: extract the ordered migration list from
   `database-core.ts` + friends as data files the Zig host executes
   verbatim; prove open-bun-db → zig-read → bun-read round-trip on a copy.
