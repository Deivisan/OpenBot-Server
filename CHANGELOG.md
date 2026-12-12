# Changelog

## Unreleased — 2026-12-12 review, rounds 2–3 and fix phases 1–3 (branch `rust`)

Version of record: **0.0.5** (Cargo workspace version in every crate;
`OPENBOT_HEADLESS_VERSION` defaults to `0.0.5-headless`). `module/module.prop`
and the local AArch64 bundle are also 0.0.5; the last **published** binary
artifacts are 0.0.4. No release/tag is claimed for the entries below.

- **2026-12-12 — Android/wire readiness:**
  - `/v1/compatibility` sends an explicit capability list and no `absent`
    discriminator; the official decoder no longer expands 134 host
    capabilities into 284 client-side ones. Official contracts now decode
    protocol 10 (Android/Web) and 9 (legacy WebRTC) with exactly the host list
    and no phantom `push-notifications-v1`.
  - a protocol-10 peer compresses baseline capabilities out of `capabilities`;
    the host reconstructs the list, so `pending-approval-v1` survives and
    permission requests are held instead of cancelled.
  - `agent-thread-unread-v1` (`POST /v1/agent-threads/unread`) serves badges
    for every agent in one request over the same projection as
    `agent-thread-reads-v1`; announced. Capabilities: 135, guard PASS 135/248.
  - controller: auto-publish + Signal when an account session exists (stays
    local-only signed out); forwards `OPENBOT_AUTH_API_URL` and update-check;
    isolated manual-stop marker; `-fsS` socket probe.
  - chroot bundle: `OPENBOT_ROOT` staging, relative mode symlink, service
    user/workdir checks, lazy ACP defaults seeded without overriding explicit
    values, upgrade preserves the active host.
  - watchdog: only restarts a live-but-unresponsive host after confirming the
    same PID, backs off on repeat failures, respects manual stop; governor is
    opt-in. Module version read from `module.prop`.
  - validation: **723 release tests**, Clippy `-D warnings`, remote e2e
    **463 extras**, AArch64 musl/GNU smoke + ACP under QEMU; local bundle
    installed in a fake root and driven by the bundled controller. The exact
    final binary also ran **on DeiviCel** in an isolated runtime (4,836 KiB
    PSS, 10 threads, 10 fds) while the active Go host stayed up. **The only
    pending validation is the official app/radio/Doze/reboot gate**
    (`docs/android-astra-handoff.md`); the installed module is 0.1/10 and the
    0.0.5 ZIP must not be installed (versionCode downgrade).
- **Round 2:** the bulk of the remaining contract families landed (connectors,
  sign-in relay/OAuth, import/export/transfer, workflows media/CRM/email,
  host/misc/provider surfaces); persistent `rusqlite` connections replaced
  `sqlite3` spawns on the hot path.
- **Round 3 / code-100% batch:** five real-capability ports
  (`browsing-memory-v1`, `memory-review-v1`, `claude-user-setup-v1`,
  `shared-tables-v1`, `feedback-withdraw-v1`), context compaction and side
  questions made real and announced, instance-transfer summary/export served
  unannounced, `agent-waits-v1` un-announced (no producer). Recount then:
  147 advertised, 570/587 contract routes served, 191/195 v1 codecs fully
  dispatched (method and caveats in `docs/measured.md`). Decisions:
  `docs/decisions-round3.md` (snapshot).
- **Fix phase 1 (security + Claude review):** ACP no longer auto-approves
  tools without a capable client; Signal pre-auth quarantine; instance
  transfer cannot export host state; atomic private writes; honest
  un-announcement of no-consumer capabilities (147 → 144); CR-001/002/003/
  005/020/021/022/030/031/033 fixed (see `docs/review/claude/findings.json`).
- **Fix phase 2 (turn semantics):** ACP session per agent/thread with real
  agent context; concurrent turns with Bun-faithful limits; no default 180 s
  turn timeout; capabilities re-announced only with a real consumer
  (**134 advertised**, guard PASS 134/217); message POST answers 202 queued
  immediately; scheduler/channel/attachment fidelity fixes.
- **Fix phase 3 (docs):** branch/host/CI state stated honestly (Rust/Go/Bun,
  3/8 crates green in Actions, 6/8 `cargo check` in review, rest on the
  owner's PC — no gate claimed green); install docs install the Rust host;
  `docs/README.md` index (living vs snapshot) and `docs/spec.md` contract
  index added; language policy corrected to match the files.
- **CI, honestly:** GitHub Actions previously confirmed only 3 of 8 Rust crates
  (core, queue, signal) by parts, and the Claude review's `cargo check`
  covered 6 of 8. The 2026-12-12 local review ran the full workspace suite,
  Clippy, the remote e2e and AArch64 musl/GNU smoke + ACP green on the owner's
  PC; remote Actions was not re-run. The phone gate remains pending.

## 0.0.5-rust — 2026-12-07

The app's daily surface closes in this release: 73 capabilities are advertised and
`scripts/verify-headless.sh` is green at 194 tests (unit tests, fake-agent ACP and the
offline remote e2e).

- **Task/thread remainder:** `agent-thread-replies-v1`, `agent-thread-files-v1`,
  `agent-thread-requests-v1` and `agent-waits-v1` close the thread surface — replies,
  attached files, requests and waits now round-trip with the task.
- **Routines:** `routine-flows-v1`, `routine-flow-stop-v1`, `routine-run-command-v1`,
  `routine-pause-reasons-v1`, `routine-run-place-v1`, `routines-once-v1`,
  `routine-results-v1` and `routine-recovery-v1` cover flows, stopping a flow, command
  runs, pause reasons, run places, one-shot schedules, results and recovery after a
  restart.
- **Chat/admin:** `agent-plan-card-v1` and `agent-active-queues-v1` expose plan cards and
  the active queue view.
- `delete_thread`/`delete_agent` now clear `projection_turns`,
  `projection_thread_activities`, `projection_thread_read_baselines` and
  `projection_provider_sessions`, so a recreated thread starts clean.
- `settings::mutate` serialises the read-modify-write per section, so concurrent writes
  cannot lose an update.
- Pending queue deliveries persist in `projection_queue_deliveries` and come back as
  `queued` after a restart, never as a phantom `running` turn.

Five capabilities now answer end to end, validated offline by `scripts/verify-headless.sh`
(unit tests, fake-agent ACP and the remote e2e):

- **Message delete and pinned messages** (`message-delete-v1`, `message-pins-v1`) are
  advertised again: `messages/delete-task` refuses a message outside the task's thread,
  `message-pins/read-thread` returns the window the codec asks for, and
  `channels/messages/delete` answers 404 instead of a hollow 200 (this host has no channel
  message store).
- **Agent session settings** (`agent-session-settings-v1`) read the ACP `configOptions`
  snapshot and drive `set`/`reset` through the agent, hiding the model, effort, mode and
  security knobs.
- **Agent folders** (`agent-folders-v1`): read/add/remove/exclude/include/browse over the
  settings store, with the host's own data protected in both containment directions.
- **Queue to task** (`agent-queue-task-v1`): a queued delivery becomes a task and leaves the
  queue, so it cannot run twice.

Robustness in the same batch:

- A dead queue worker no longer builds a runtime inside `Drop`: it records the epoch it owned
  and the next claim applies the cleanup, so a dead worker cannot clear its replacement's slot.
- An open `queue/edit` session blocks the worker from marking that entry running, so
  `edit_save` cannot answer 404 for an edit the user already made.
- A queued-turn deadline no longer drops a live agent prompt: the turn is cancelled and
  awaited (the child is killed if it refuses to unwind), so the next turn cannot interleave.

## Repository rename — OpenBot-Server (2026-12-07)

- GitHub repository renamed from `openbot-android-server` to **`OpenBot-Server`**; the
  old URL redirects.
- One branch only: **`master`** *(true on 2026-12-07; superseded — the repo
  later gained `rust`, `go`, `bun` and topic branches; see `docs/README.md`)*.
  `main`, `rust` and `pr5` were removed then — `main` was an ancestor of the
  tree, so nothing was lost.
- Both hosts stay first-class: `openbot-host-mode rust|bun`, and
  `scripts/verify-headless.sh --fork` runs the gates of both in one command.

## Unreleased — controller: no forced model, honest status

Both changes come from the 2026-12-06 audit (`docs/audit-2026-12-06.md`, verified in
`docs/audit-2026-12-06-verificacao.md`).

- **The model is no longer forced.** `OPENBOT_HEADLESS_MODEL` used to default to
  `opencode/deepseek-v4.1-flash-free` and was exported on every start, which made the
  host call `updateAgent()` on the first real agent each boot (11 agents on the
  reference phone: a silent model rewrite on every restart/watchdog cycle). Empty by
  default now; the variable is only forwarded when set.
- **`OPENBOT_OPENCODE_PATH` and `OPENBOT_HEADLESS_PUBLISH` are forwarded.** A pinned
  agent build survives a restart instead of silently picking the newest one.
- **The host environment is an array.** A value with spaces can no longer be word-split
  into extra variables.
- **Status survives a slow answer.** Two 2 s attempts instead of one 4 s attempt, and the
  last good answer is cached for 90 s (`stale=1`) instead of regressing
  `online → starting`. A dead pid still reports `offline` first.
- **New status fields:** `remote_signal` and `remote_peers` (read from the host when it
  reports them), `loopback` (the old `remote` value, honestly named) and `stale`.
  `remote` keeps working as a compatibility alias for the panel.
- **`status --json` keeps free text.** Values are split on the first `=` only, so
  `server_message`/`message` no longer truncate at an embedded `=`.
- **Panel:** an empty answer no longer paints "Desligado" — it shows the cached state and
  says so; the remote row prefers `remote_signal`/`remote_peers`.

## 0.0.4-rust — 2026-12-06 · controller passes the host environment (branch `rust`, pre-release)

The daemon was already correct; the controller was not handing it the variables it
needs. Found on the phone with the real host switched over.

- `start` now forwards `OPENBOT_HEADLESS_ACP_BIN`, `OPENBOT_HEADLESS_WORKDIR` and
  `OPENBOT_HEADLESS_LOG` to the host, in both the root and the unprivileged path.
  Before, a Rust host started by the controller fell back to `opencode` on `PATH`
  (`agent_state=failed`) and to `/opt/openbot` as the agent cwd
  (`LocationNotFoundError`), even with the values set in `/etc/openbot-headless.conf`.
- `/v1/status` (controller) now reports `host_rss_mb` and `tree_rss_mb` besides
  `rss_mb`; `rss_mb` keeps its historical meaning (whole tree).
- No daemon behaviour changed beyond the version stamp.

## 0.0.3-rust — 2026-12-06 · host in Rust, device-tested fixes (branch `rust`, pre-release)

Three defects found by running the daemon on the phone, fixed here.

- **Arguments are handled before binding.** `--version`/`--help` print and exit; an
  unknown argument exits 2. A typo used to start a daemon on the default control dir
  and steal the socket of the live Bun host.
- **It refuses to replace a live host.** If the pidfile points at a live process, or
  something already answers on `control.sock`, it exits with `another host is
  running (pid …)`; only a stale socket is removed.
- **Pidfile.** The daemon writes `openbot.pid` in the control dir and removes it on
  SIGTERM, so `openbot-headless stop` finds it. The controller also recognises the
  `openbot-headles` comm (the `/proc` 15-char truncation), which survives wrappers
  that rewrite `argv[0]`. `stop` no longer deletes a socket/pidfile it does not own.
- **Config visibility.** `/v1/status` now reports `config_loaded=0|1` and
  `agent_state=starting|ready|failed`; the agent session is warmed at start with 3
  attempts, so the panel shows the model list without waiting for a chat.
- The controller understands both hosts (`OPENBOT_HEADLESS_HOST_BIN`,
  `OPENBOT_HEADLESS_HOST_MATCH`); unset, the Bun host runs as before.

## 0.0.2-rust — 2026-12-06 · host in Rust (branch `rust`, pre-release)

The transport, rewritten: `rust/openbot-headlessd`, same control socket and CLI
contract, **agent unchanged** (`opencode acp`).

- `/v1/status` (key=value), `/v1/health`, `/v1/metrics`, `/v1/models`, `/v1/model`,
  `/v1/chat`, `/v1/logs`. Status answers without the agent or the chroot.
- Controller support: `OPENBOT_HEADLESS_HOST_BIN` launches it,
  `OPENBOT_HEADLESS_HOST_MATCH` finds its pid. Unset = the Bun host, exactly as before.
- Measured: host **5 MB** (was 237 MB), tree **469 MB** (was 670 MB), socket in 1 s,
  stop in 1 s, **1.1 MB** static aarch64 binary.
- `tests/smoke.sh` (no agent needed) and `tests/e2e-agent.sh` (real turns, parallel
  turns, agent crash recovery); CI builds both targets and runs the aarch64 smoke
  under qemu.
- **Not yet:** WebRTC signalling and the team API (the app's transport), central
  auth, and the SQLite stores. It touches no database and no agent workspace.

## 0.0.2 — 2026-12-05 · host base OpenBot 0.85.0

- **Host base:** fork branch `headless-server-mode-0850`, merged with upstream
  **v0.85.0** (802 commits since 0.81.3). The host reports `0.0.4-headless`.
- **Controller:** the CPU sum no longer breaks when a child exits between the
  `ps` read and `/proc` (the `status` used to print `arithmetic syntax error`).
- **Quality:** the boot gate uses a `0700` runtime dir — a new requirement of
  `server-mode` since 0.82.
- **Real turn:** the test waits for the agent-creation turn to finish and ties
  the answer to the `turnId` of the message it sent (it used to read the wrong
  reply).
- **No Electron:** the host stays 100% Bun; 12/12 gates and a real turn
  (text + database tool) measured on the device.
- **Panel:** **EN / PT-BR** switch in the footer. The choice follows
  `OPENBOT_CONFIG.lang` → saved preference → browser language (pt-BR fallback)
  and persists in `localStorage`. Static and dynamic text share one dictionary,
  including the first paint before the first `status`. Element ids and the
  action bridge are unchanged. (contribution from @NginxL, PR #5 — closes #1)
- **Install:** `bun/install.sh` works again from the repo tree (it pointed at
  `bun/bin/`, `bun/etc/` and `bun/VERSION`, which only exist in the tarball) and
  now accepts both layouts, reading the version from `module.prop` when there is
  no `VERSION` file.
- **Docs:** language policy written down in `CONTRIBUTING.md`, `README.md` and
  `module/README.md` — everything published is English, the interface is PT-BR
  with an English translation. Mirrored documents: `README.pt-BR.md`,
  `docs/pt-br.html`, `module/README.pt-BR.md`.
- **Efficiency:** desktop baseline measured and recorded in `docs/measured.md`;
  the memory budget for the host tree is tracked as issue #6.

## 0.0.1 — 2026-11-30 · first public release

The server mode OpenBot never had: the host runs **on the phone**, clients connect **to the
phone**, and the KernelSU panel is one more control surface.

### Host & lifecycle

- `openbot-headless` controller: `start | stop | restart | status --json | metrics | logs`,
  pidfile, `flock` start lock, spawn as a dedicated user, log in append mode with rotation and
  `host saiu rc=N` on unexpected exit.
- Background actions (`on|off|restart --bg`) answer in **~31 ms** and write the result to
  `last-action.json`; the panel follows the real stages (`parando…` → `subindo…` → `Online`).
- `status` never depends on the runtime: if the chroot is unmounted it still answers from
  `/proc`, `meminfo`, `power_supply`, `thermal_zone`.
- CPU reported as **0–100 % of all cores** (per-core percentages were a visual bug).
- CPU sampling reuses the previous sample (`cpu.cache`): status **4 s → 0.06 s** with the host
  stopped.
- Watchdog double-checks before respawning (a start can take tens of seconds); no two hosts.
- Sticky `manual-stop`, `Auto: on/off`, boot service.

### Panel (KernelSU-family WebUI)

- Power card with confirm-on-stop, live device RAM (used/total/free/%), host tree RSS, CPU,
  load, threads, swap, battery, temperature, cores, account block, logs, auto-start.
- First paint from the last known values; real latency in the footer; staged progress with
  indeterminate bar and elapsed chip; skeleton before the first data.
- Only the **async** bridge form (`ksu.exec(cmd, '{}', cb)`) — the 1-arg overload is synchronous
  and returns just the last line.
- `window.OPENBOT_CONFIG = { module, ctl, state }` — works under any module id/state dir.

### Access levels

Root optional: full system (any Root manager), controlled (ADB/Shizu-style shell, uid 2000),
isolated (Termux) or container. Capability matrix, allow-list wrapper and multi-bot isolation
in `docs/access-and-control.md`.

### Runtimes

KernelSU-family module · any chroot/distro · Termux (no root) · Docker/Podman (same compose
file) · plain desktop. Nothing pinned to a version.

### Reliability fixes

- Tree RSS walked only direct children (missed the agent's grandchild).
- `to_json` emitted an empty key for lines without `=`; `json_out` broke on backslashes.
- `restart --json` reported success even when the start failed.
- `logs abc` broke `tail`.
- Stopping without the chroot left the agent child orphaned.
- `post-fs-data` made only one script executable.

### Measured (POCO X7 Pro 5G · Android 17 · Arch chroot · Bun 1.4.5)

31 ms per action · start 6–9 s · `status` 0.17 s · host tree 686–883 MB with no leak
(threads 21→13, fds 32–41→32) · idle CPU 0.1–0.5 % of 8 cores.

### Boot fix (2026-12-02)

- A real reboot wipes `/run` (tmpfs), so `/run/openbot-headless` disappeared and
  `openbot-headless start` died on `start.lock: No such file or directory`
  before `ensure_dirs`. The runtime directory is now created **before** the
  lock; `openbot-start` and the module `service.sh` recreate it too.
- Regression guard: `tests/openbot-boot-runtime.sh` (DevSan-Zsh) checks the
  order and the boot recreation.
