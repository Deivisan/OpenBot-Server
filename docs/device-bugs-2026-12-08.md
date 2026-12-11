# Device bugs found 2026-12-08 — app peer lifecycle, wire shapes, missing routes

> **Snapshot — not a living document.** 2026-12-08 device bugs. Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


Forensic record from debugging the Android app (`run.openbot.mobile`) against
the Rust host on the POCO X7 Pro (rodin). Everything below was captured from
the app's own support log
(`/data/data/run.openbot.mobile/cache/support-log-v2.jsonl` on device,
reachable via `/proc/1/root/...`), the host log with frame capture, and
DB-replication + the client's TS contract validators (fork
`~/Projetos/openbot-0850`, `packages/contracts`).

**Host identity warning:** the app has two registered servers — `DeiviCel`
(`2f99b6a7-9699-448d-a6af-103175631e4a`, this Rust host) and `DeiviHome`
(`d619c241-…`, another PC). Filter every app-side analysis by the DeiviCel id;
DeiviHome lines are noise for this host.

## Bugs found and fixed (all shipped via CI artifacts, no local builds)

| # | Symptom in app | Root cause | Fix |
|---|---|---|---|
| 1 | Peer dies on any auth failure of one connection; Signal socket torn down, fresh-ticket reconnect gap | `auth_fail` ended the whole Signal `run()` via `InternalEvent::AuthFailed` | Per-connection teardown (`ConnectionGone`), like TS `#closeAfterFailure` → `160b0d9` |
| 2 | `peer event-gap: expected 1, got 5` → offline on every reconnect | Event `sequence` is a process-global counter; fresh peers expect 1. Host never sent `event-reset` | Send `event-reset{nextSequence}` before the first event of each peer (TS `#sendEvents` pump) → `30bab2d` |
| 3 | `Invalid Team protocol v1 HTTP response` in bursts | `routine_wire` emitted `agentId` but the client projects routines onto wire keys `[id, botId, …]` and requires `botId`; projection dropped `agentId` | Emit `botId` (keep `agentId` too) in `routine_wire`/`routine_run_wire` → `087269f` |
| 4 | Same error, deterministic once agent `0660e496` had routines | Its routine `0fb351d0` has schedule `{"kind":"once",…}`; the recurring-list validator has no `once` case | Filter `once` out of the recurring list (SQL + builder guard); one-shots stay on `routines-once/*` → `1f2db0e` |
| 5 | `The host returned a malformed event` ~1s after connect | Snapshot `latestMessages[].text` truncated by chars (240) but client validates JS `.length` (UTF-16 units): real message was 240 chars / 241 units (one emoji) | `truncate_utf16`/`utf16_len_ok` for every wire length limit in snapshot builders → `eb91f9f` |
| 6 | `Invalid Team protocol v2 auth frame` at channels-open, ~1s connect loop | Queued RPC responses flushed on `ChannelOpen` **before** auth; client decodes every pre-auth rpc frame as auth frame (fatal). Also stale responses survived into the next peer | Gate flush/delivery on `authenticated` (reset on rpc `ChannelBound`), purge pending `rpc` frames on `ConnectionGone` (`drop_pending_kind`) → `41e27d6` |
| 7 | Intermittent `host_error 500` (e.g. `GET /v1/compatibility`) | Concurrent `sqlite3` CLI spawns failing fast with `SQLITE_BUSY` | `-cmd ".timeout 5000"` in the shared spawn helper → `8a22681` |
| 8 | Panel “logs” showed the old Bun log | `openbotctl` hardcoded `HOST_LOG=…/openbot-headless.log` | Derive log path from live conf `OPENBOT_HEADLESS_LOG` → `9905cc7` (also persists `sugov_ext` at boot in `service.sh`) |

Verification method that found #3/#4/#5: identify the last app-bound frame
before each peer-close boundary in the debug-captured host log, replicate the
Rust builder output from a read-only DB copy in Python, and run the client's
own TS validators (transcribed) under bun. Snapshot: 240 chars vs 241 UTF-16
units. Routines: `botId` missing after projection; `kind:"once"` unknown.

## Remaining gaps (measured in common use, 2026-12-08)

App-probed routes the Rust host answers `400 unsupported_operation` for
(tolerated as warns, but retried every sync burst — implement contract-shaped
responses from `packages/contracts` when picked up; none are announced
capabilities today):

| Route | Probes |
|---|---|
| `POST /v1/push-notifications/android-registration` | 124× |
| `POST /v1/workflows/list` | 66× |
| `POST /v1/admin/host/local-servers` | 63× |
| `GET /v1/analytics` | 63× |
| `POST /v1/admin/skills/list` | 14× |
| `POST /v1/usage-credits/list`, `POST /v1/admin/providers/accounts/list`, `…/usage` | 7× each |
| `GET /v1/mcp-servers` | 6× |
| `POST /v1/host/personality` | 5× |
| `POST /v1/push-notifications/threads`, `POST /v1/client/focus`, `POST /v1/admin/connectors/messaging/overview` | 2–3× |
| `POST /v1/admin/password-managers/list`, `connectors/whatsapp/*`, `connectors/{github,onepassword,bitwarden}/status` | 1× each |

Other known issues, not yet fixed:

- **Latency under burst load**: every query spawns the `sqlite3` CLI; bursts of
  ~30 requests spawn 100+ processes and individual requests have hit the
  client's 15s path-check deadline (`desktop request timed out`). Structural
  fix = persistent connection (rusqlite). Mitigations in place: busy-timeout
  (#7), `codegen-units=8` doesn't affect runtime.
- **Chat history viewport**: opening a conversation renders correctly data-wise
  (page 200, streamed replies work) but the list can anchor wrong (void below
  the last exchange) after window resizes (keyboard/display hotplug). App-side
  rendering; data path verified correct.
- **Store page**: “Não foi possível carregar a loja” is the cloud catalog
  (`api.openbot.run`), not the host — cached cards render offline.
- Peer reconnect cycles (~every 15–20s of polling) are app design
  (connect→sync→disconnect); with the fixes above they no longer surface as
  failures. `app is in the background` failures while the app is backgrounded
  are likewise app-side by design.

## Debugging recipes (device)

- **Frame capture (on in the device conf right now)**:
  `OPENBOT_HEADLESS_DEBUG_FRAMES=1` in `/etc/openbot-headless.conf`
  (controller forwards it since `cd72d47`); host log then carries
  `[signal] app-in/app-out kind=…` lines (400/600-char prefixes, requestId
  pairing). The invalid frame is the app-out right before a
  `peer connection state=closed` boundary. Turn off by removing the line +
  `openbot-host-mode rust`.
- **Local endpoints**: `curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/{status,metrics,models,logs}`.
- **Virtual display tour**: NetHunTech `tools/virtual-display-mcp` (stdio
  JSON-RPC driver in `/tmp/opencode/vd_driver.py`): `vd_start` →
  `vd_open_app{package}` → `vd_tap{x,y}` (1220×2712 coords) → `vd_screenshot`
  → read PNG. Hex IME does not render on the virtual display; `vd_text`
  injects without IME. `vd_stop` when done.
- **Frida**: server 17.31 present at `/data/local/tmp/frida-server`
  (env in NetHunTech `scripts/frida/README_env.sh`), client installed under
  `/tmp/opencode/frida-kit`. Attach is **blocked by ptrace scope** on this
  device (server is not an ancestor; package spawn unsupported by this frida
  build) — host-side capture above supersedes it. DEX classes of interest:
  `org.webrtc.*`, `com.oney.WebRTCModule.*` (obfuscated b/c/d impls).
- **Support log**: filter by DeiviCel host id (see warning above). Request
  durations are in the `-> NNN (ms)` suffixes.

## Deploy flow (cloud builds only — owner rule)

Do not compile on the device by default. Push → GitHub Actions
(`rust-aarch64` job uploads `openbot-headlessd-aarch64-r<N>`) →
`gh run download <id>` → smoke the artifact in place
(`tests/smoke.sh` uses `target/release/openbot-headlessd`) → backup current
binary to `/root/openbot-backup-*` (pointer: `/root/openbot-backup-LATEST.txt`)
→ atomic install → `openbot-host-mode rust` → verify `status --json`
(`host_impl=rust`, `signed_in`) + app logs. Rollback = restore the backup
binary (or that dir's `openbot-headlessd.old` for the pre-Rust default) and
`openbot-host-mode rust|bun`.
