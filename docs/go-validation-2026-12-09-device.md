# Go host — device validation (2026-12-09, POCO X7 Pro)

End-to-end validation of the published `v0.0.1-go` artifacts and of the branch `go` tip
(`e0e897e`) **on the phone**, plus the first production-mode boot of the Go host with the
real userData. Nothing here is estimated; every number comes from `/proc`, the control
socket or the gate output.

**Device:** POCO X7 Pro 5G (Dimensity 8400-Ultra, 8 cores, 10.6 GiB visible, Android 17,
Arch Linux ARM chroot, `go1.27.4-X:nodwarf5 linux/arm64`). KernelSU module present; the
controller runs the host in the chroot.

**Method:** `scripts/go-gate.sh --full` (auto-detects the phone: `GOMAXPROCS=2`,
`taskset -c 0-3`), `scripts/ram-idle-sample.sh`, the released arm64 binary
(`openbot-go-hostd-0.0.1-aarch64-linux`, sha256 `5e71c280…9311`), `cmd/p1verify`
(`crossread`, `turn`), and a copy of the production SQLite database
(`/var/lib/openbot/.config/OpenBot/openbot.db`, 268 MB, 111 tables) in a throwaway
userData so the real one was never touched by the smoke runs.

## 1. Gate

`./scripts/go-gate.sh --full` — **green, first run, exit 0**:

| Step | Result |
|---|---|
| `gofmt -l ./cmd ./internal` | clean |
| `go mod verify` | all modules verified |
| `go vet ./...` | ok (40 s) |
| `go test ./... -count=1` | **30 packages ok, 0 FAIL** (82 s; `cmd/openbot-go-hostd` has no test files) |
| `go build hostd` | ok (31 s) |
| capability dump | **256 capabilities** |
| parity ruler | **p9 124/135 (91.9%)**, **p10 177/194 (91.2%)**, missing 17, extras 82 |

`-race` still cannot run on this device (ThreadSanitizer aborts with
`unsupported VMA range` under the ARM64 proot); the normal tests cover the exercised
concurrency.

## 2. Release artifacts

Both assets of [`v0.0.1-go`](https://github.com/Deivisan/OpenBot-Server/releases/tag/v0.0.1-go)
download and verify with `sha256sum -c sha256sums.txt`.

- **aarch64** runs natively; **x86_64** runs under `qemu-x86_64`.
- Both report `openbot-go-hostd 0.0.1-go-headless` and produce the **same 256-line**
  capability dump as a local build of `HEAD` (`diff` empty).
- Asset sizes: 32.7 MB (aarch64), 35.3 MB (x86_64) — stripped, static.

## 3. Memory and startup

| Scenario | RSS | Threads | Notes |
|---|---|---|---|
| `ram-idle-sample.sh` (fresh userData), 60 s settled | min 27.4 · mean 28.1 · **max 28.3 MiB** | 11 | drift 0, boot peak = settled |
| Real 268 MB DB copy, 60 s | **23.0 MiB** stable | 11 | HWM = RSS, 10 FDs, 6 CPU ticks in 60 s |
| Production userData, started by the controller | 36 MiB (3 min uptime, 13 threads) | 13 | includes the remote bridge to Signal |
| Startup exec → control socket | **58–62 ms** | — | with the 268 MB DB loaded |

The published binary therefore matches the PC measurement (`≈40 MB PSS` there includes the
full tree) and stays well under the 80 MB target on the device.

## 4. Control socket and lifecycle

- `/v1/status`, `/v1/health`, `/v1/metrics`, `/v1/models`, `/v1/logs` answer 200; an unknown
  path answers 404 in the Bun `error=…` dialect.
- A second instance on the same control dir **refuses** to start
  (`another host is running (pid …)`), exit 1.
- `SIGTERM` shuts down cleanly and removes both `control.sock` and `openbot.pid`.
- Boot log contains only the capability announcement lines plus
  `remote bridge enabled` / `remote bridge disabled: no account client`; no error or warning.

## 5. Real Bun data read by Go

`p1verify crossread` against a fixture copied from the production userData:

- `bun-db` PASS — all **111 tables** readable (12,666 thread messages, 918 turns, 45,502
  orchestration events, …), `user_version 0` accepted.
- `bun-key` PASS — the Bun `secret-storage.key` loads (32-byte file key).
- `bun-stores` PASS — 1 sealed value in the MCP OAuth store decrypted with that key.
- `go-to-bun` PASS — Go-written key/store/database (`user_version 1`, `p1_probe` row).

`account.Load` on the same copy returns **`signed_in`** (host `2f99b6a7…`, name
`DeiviCel`), i.e. the obk1 account envelope written by Bun opens in Go.

## 6. Real ACP turn

`p1verify turn` against the device agent (`/var/lib/openbot/bin/opencode-rodin`, ACP
`opencode v2.4.6`, 862 models listed):

- with `opencode/muse-ember-1.1-free`: ACP handshake and prompt dispatch work, but the
  model answers `Free usage limit reached` — a provider quota, not a host error.
- with `opencode-go/deepseek-v4.1-flash`: **`OK`**, stop reason `end_turn`, 4 s, 0 pending
  requests. The Go ACP client, streaming and model selection path is validated end to end.

## 7. Production boot (host mode `go`)

- Installed the release aarch64 binary as `/usr/local/bin/openbot-go-hostd` and the repo
  `scripts/openbot-host-mode` (the previous device script only knew `rust|bun`; the repo
  version seeds `go.conf` and adds `OPENBOT_HEADLESS_HOST_BIN`/`HOST_MATCH`).
- `/etc/openbot-headless-go.conf` derived from the live Bun conf; rollback remains
  `openbot-host-mode bun`.
- `openbot-host-mode go`: **online in 1 s** (`pid 7603`), `host_impl=go`,
  **265 capabilities announced**, `account 2f99b6a7… (DeiviCel), remote bridge enabled`,
  established TLS connections to the Signal and CentralAuth endpoints.

## 8. Findings (honest gaps)

1. **`/v1/status` was the P0 stub** (`go/internal/host/host.go`): it hardcoded
   `account=signed_out`, `agent_state=starting`, `config_loaded=0`, `models=0` and did not
   report the remote bridge. The daemon was signed in (265 capabilities, bridge enabled), so
   the panel/`openbot-headless status` showed `signed_out` while the remote actually worked.
   **Fixed in `fix(go): report live account and remote bridge in /v1/status`:** the daemon now
   overlays `account`, `remote_phase`, `remote_signal`, `remote_peers`, `remote_message` and
   `host_id`. On the device after the fix: `account=signed_in`, `remote_phase=online`,
   `remote_signal=ready`, `remote_peers=0` (no phone attached yet) and the log line
   `remote: online (Signal ready, host 2f99b6a7…)`. `remote` in the controller remains an
   alias of `server` (loopback) by design of the controller, not of the host.
2. **Version string:** the binary reports `0.0.1-go-headless`; the release tag is
   `v0.0.1-go` and the controller does not forward `OPENBOT_HEADLESS_VERSION`.
3. **Device script drift:** the phone's `openbot-host-mode` pointed to a stale
   Android-side script (`/mnt/data-android/adb/arch-host-mode`) that did not accept `go`;
   the repo copy is now installed (backup kept next to the old file).
4. **Docs:** `README.md`/`README.pt-BR.md` still said “candidate” and pinned the fork at
   `e65d5921e7` (actual pin: `5221b9a222`), and the PT-BR completion section still quoted
   the 31-capability smoke from 2026-12-08. Corrected in the same commit.
5. **Signal home mismatch (found by the first app test, fixed same day).** The Go host
   requested its ticket with `signalHome: false` (copied from the archived Rust host): the
   server then returns the entry URL with no home claim and stores nothing, while client
   session tickets are issued against the host's *stored* home (`signal1` for DeiviCel, placed
   by the Bun host). The phone therefore waited in `host-waiting` on a home the Go host never
   joined — “Reconectando” forever with the host online. The shipped Bun host asks for
   placement (`issueRemoteHostTicket(id, {})` → `signalHome: true`). Fixed in
   `fix(go): place the host on its Signal home like the Bun host`: `IssueTicket` always sends
   `signalHome: true` (plus `failedSignalUrl` on a move). After the fix the server placed
   DeiviCel on `signal-br.openbot.run`, and a client probe with the owner's session got
   `ready` + `connectionId` there with the host registering the peer.
6. **Handshake frame shapes (found by probing with the app's own support log).** The phone
   reached `authenticated`/`online` only after three shape fixes, each exposed by the app's
   next rejection (`Invalid Team protocol v2 auth frame` → `… event frame` →
   `Invalid Team protocol v1 HTTP error response`):
   - `auth-ready`/`auth-confirmed` must echo both nonces (contract decoder rejects their
     absence); the Go host omitted `clientNonce` (ready) and both (confirmed). Nonces are
     now 32 bytes like Bun's. Auth rejections are logged with the reason.
   - Events ride as `{version:2,type:"event",sequence,payload}` with the sequence at the top
     level, and `event-reset` is a standalone frame
     `{version:2,type:"event-reset",nextSequence}` — the Go host previously buried the
     sequence in the payload and wrapped the reset as an event.
   - `GET /v1/compatibility` is V10-encoded (baseline capabilities implied by omission,
     unserved baseline named in `absent`): the raw signed-in list (265) exceeds the phone
     decoder's hard 256-entry limit. Encoded probe answer: `caps=84, absent=74`.
   - HTTP errors (status ≥ 400) ride as RPC error frames
     `{code,message,retryable,status}` (Bun conversion), never as result bodies with an
     `error` object — the v1 decoder requires `error` to be a string and dropped the peer.
   - Message sends accept the app's `timezone` body key (Bun parity; previously a 400
     `unexpected key timezone` on every phone message), and the sidebar-pins read route is
     POST like every Bun sidebar-pins route (was GET → 405).
   With these, the app logs `host OpenBot 0.0.1-go-headless, protocol 9-10`, `attempt
   loaded`, `recovery online`, and serves agents/channels/reads/usage with 200s. Known
   remaining gaps found by the same audit, not yet fixed: file-transfer framing
   (download `file-open`/`transferId`, 64 KiB chunks over the 64 KiB frame cap, upload
   final ack, `file-cancel` without `transferId`) and push registration (needs the peer
   context the Router does not carry yet).
7. **Reconnect loop root causes (fixed same day, verified on device).** After item 6 the
   app still flickered online → reconnecting every few seconds. Two further shape bugs,
   each exposed only after the previous one healed:
   - Every message insert failed on the real database with `NOT NULL constraint failed:
     projection_thread_messages.last_event_sequence` — the Go inserts never stamped the
     sequence column (hermetic test schemas omitted it, so tests stayed green). All four
     production insert sites now stamp `nextThreadEventSequence` and bump the thread row;
     the two main hermetic schemas declare the column `NOT NULL` like the real thing.
   - `GET /v1/agents/conversation-reads` had no exact route, so `/v1/agents/{id}` captured
     it as an agent id and answered 404 `agent_not_found`; the app's load failed at the
     "reads" stage and looped into recovery. The exact static route now answers the Bun
     map (agentId → `{unreadCount, firstUnreadMessageId, throughMessageId}`, hidden
     agents dropped, `{}` when empty), reusing the sync collection's read-state logic.
   - Turn-failure `error` events carried the human text under the harness key `text`;
     the contract requires `message`, so the client rejected the frame as malformed and
     dropped the peer ~1 s after every failed turn (the queued-message retry made this
     fire on every reconnect). `Event.Map()` now emits `message` for `error` events.
   Verified after the fixes: support log shows `attempt loaded` + `recovery online` with
   no further churn, `conversation-reads` 200, `conversation-page` 200, and a failed turn
   (free-model quota) surfaces inline as an RPC error while the peer stays online.

## 9. Not covered by this validation

- The official app flow while the Go host is live (owner tests it), and the 266th
  signed-in capability (measured 265, as the docs allow).
- Media gateway capabilities (gated behind `OPENBOT_MEDIA_GATEWAY_*`, deliberately absent).
- Native x86_64 execution (only qemu emulation here).
- `-race` (environment limitation above).
