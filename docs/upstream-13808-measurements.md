# Upstream #13808 — host measurements on the device (2026-12-13)

Status: **measured on the phone** (POCO X7 Pro, `rodin`). The design issue was
posted as <https://github.com/nightly-labs/openbot/issues/30269> on 2026-12-13
(open, awaiting `approved`); #13807 was closed as completed and #13808 as
superseded. This measurement note itself was not posted (it can be shared as a
comment or gist on request). Related drafts:
[`upstream-13808-issue-draft.md`](upstream-13808-issue-draft.md),
[`upstream-13808-drafts.md`](upstream-13808-drafts.md).

Question: what does a server host cost on this phone — the Electron server mode
after #24120 (renderer skipped), the same Electron with the renderer loaded, the
Bun `packages/server-headless` host, the Go host, and the Rust host?

Context: the Rust host is the owner's **personal port/adaptation** of the OpenBot
host to this device (Bun and Go variants came along the way). The goal is
efficiency on a phone that is also the server: the smallest possible RAM
footprint, the least CPU time (which is the battery cost proxy) and a cold start
fast enough to be invisible. The collection ran on the owner's **working phone**,
with **several agent sessions running in parallel** and the repository being
updated during the campaign — that is the real workload this host lives in, not
a lab. Host metrics are process-scoped; wall-clock numbers (cold start, turn) ran
under that contention and are reported as such.

## Result

Same device, same `openbot.db` copy, same 60 s idle window, one host at a time.
Idle = host up, no app connection, no turn. PSS is summed from
`/proc/<pid>/smaps_rollup` over the process tree. CPU is `utime+stime+cutime+cstime`
delta from `/proc/<pid>/stat`. n = 3 runs per host (min/median/max; a 4th run
captured raw `smaps_rollup`/`stat` samples). "MiB" = 1024² bytes.

| Host | Version / commit | Idle PSS (MiB, median [min–max]) | Idle CPU (% of one core) | Turn peak PSS (host-only / tree+agent) | Turn CPU time | Proc. | Cold start (ms) |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Electron, server mode, #24120 applied (renderer skipped) | 0.88.0 (`5bf596b5ad`) + Electron 45.3.4, #24120 `79b7562c44` | **537.5** [534.5–550.6] | **14.43%** [14.25–15.52] | n/a (no local chat route) | n/a | 6 | **9096** [9082–9102] |
| Electron, #24120 renderer gate removed (renderer loaded, pre-#24120 behavior) | same build, one line removed | **773.6** [769.7–779.4] | **14.68%** [12.72–16.02] | n/a | n/a | 7 | **9077** [8909–9151] |
| Electron 0.81.3 installed AppImage | `/opt/OpenBot/app` (patched gui-less) | n/a — asar references `app.asar.unpacked/node_modules` that is missing on disk; the app exits with "a program file is damaged or missing" | n/a | n/a | n/a | — | — |
| Bun (`packages/server-headless`) | fork `Deivisan/openbot` @ `5bf596b5ad` (v0.88.0), Bun 1.4.5 | **660.6** [655.2–663.2] tree; host-only **413.0** [410.7–413.6]; ACP agent ≈242–250 | **1.93%** tree [0.98–2.50]; host-only **1.12%** [0.50–1.37] | n/a (no local chat route) | n/a | 3 | **5813** [5459–6463] |
| Go (`openbot-go-hostd`) | 0.3 | **35.34** [35.19–35.51] | **0.03%** [0.03–0.05] | n/a (no local chat route) | n/a | 1 | **1862** [1650–1872] |
| Rust (`openbot-headlessd`) | 0.0.5, sha256 `289eb987…`, rev `aa4fcd7` | **6.60** [6.50–6.60] | **0.02%** [0.00–0.03] | **9.95 / 292.2** (agent 282.2, total 292.2) | **0.81 s** tree+agent; host ≈ 0.00 s; wall 3.65 s [2.97–5.24] | 1 | **225** [224–229] |
| Rust, production, app connected (reference) | same binary | **9.11** [8.98–9.25] | **0.25%** [0.20–0.28] | not run on production | — | 1 | — |

Rust turn peak, three runs: host-only 9.82 / 9.98 / 9.95 MiB, ACP agent
280.7 / 283.7 / 282.2 MiB, total 290.5 / 293.6 / 292.2 MiB. The `MED725` marker
came back in all three replies. RSS (end of idle window, median): Electron
server mode 796.9 MiB, renderer loaded 1125.9 MiB, Bun 686.9 MiB, Go 35.5 MiB,
Rust 6.5 MiB.

What the rows mean for the architecture question:

- **Electron server mode, even with #24120, is ~537.5 MiB PSS, 6 processes,
  ~14% of one core idle, ~9 s cold.** Skipping the UI renderer still leaves the
  Electron main process (~430 MiB), an empty page renderer (~23 MiB), the GPU
  process (~29 MiB), the network utility (~29 MiB) and zygotes.
- **#24120 does what it says for memory**: removing the renderer gate adds
  ~236–240 MiB PSS and one process on 0.88.0. The CPU delta did not reproduce
  at idle in this state (see reconciliation).
- **The no-Electron hosts remove the host-side tree**: Rust 6.6 MiB/1 process,
  Go 35.3 MiB/1 process. The turn cost is the shared ACP agent (OpenCode
  `serve` ≈281–284 MiB peak, ~0.8 s CPU for the `MED725` turn), not the host.
- **Bun is not a small host**: it loads the app backend in Bun and starts the
  ACP agent at boot, so its idle tree is 660.6 MiB / 3 processes / ~1.9% of one
  core. It is cheaper than Electron but ~100× the Rust host and ~19× the Go
  host in idle PSS.

Derived from the idle CPU column (fraction of one core, not a mAh
measurement): Electron server mode spends ~8.7 minutes of CPU per hour at idle
(~3.5 h/day); the Rust host spends ~0.7 second per hour (~17 s/day). On a phone
that is the heat/battery difference the port is chasing.

## Method

Device: POCO X7 Pro (`rodin`), Dimensity 8400-Ultra, 12 GB RAM, Android 16 /
HyperOS OS3.0.302.0, Arch Linux ARM chroot at `/data/arch`, governor
`sugov_ext`. Battery 47%, discharging, no charger; temperature 34–37 °C; screen
off, Android in Doze (`mWakefulness=Dozing`, `mScreenOn=false`); a kernel
wakelock (`openbot-measure-13808`) was held for every window so the device did
not suspend mid-window. No mAh-per-host measurement was made: CPU time is the
battery-cost proxy (the idle/CPU columns are what a host spends continuously on
a phone that lives on battery). One run on 2026-12-13 was discarded because the
device suspended before the wakelock was held (it stretched the wall clock while
host CPU stayed frozen); it is kept in the artifacts as
`rust/run1-suspend-contaminated`.

Isolation: production host stopped first (`openbot-headless stop`, which writes
`manual-stop`, so the module watchdog stays quiet); the module watchdog was not
touched otherwise. Each run used a fresh copy of the same SQLite backup
(`sqlite3 .backup`, `PRAGMA integrity_check = ok`, 282,066,944 bytes, sha256
`39eb912a…`; source DB sha256 `27d83a98…`), owned by the service account. All
hosts ran as user `openbot` (uid 0 in this chroot). Signal publish off for the
runtime comparison (`OPENBOT_HEADLESS_PUBLISH=0`, `OPENBOT_HEADLESS_SIGNAL=0`
for the headless hosts; Electron server mode ran with a scratch `HOME` whose
`userData` contained only the DB, so it stayed signed out). No app was
connected during the runtime pass. The production Rust host was measured
separately **before** stopping it, with the official app attached (connected
reference). The whole campaign ran on the owner's working phone with **several
agent sessions running in parallel** (and files being updated), so load average
stayed at 13–16 and the Android app was itself busy; metrics are process-scoped,
but cold start and turn wall time saw that contention.

ACP agent for every turn: `/var/lib/openbot/bin/opencode-rodin` (a shim to the
OpenCode Rodin binary that reports `opencode v2.4.6`), the same agent the
production host uses — not a fake. This is why the turn cost is attributed to
the agent, not to the host runtime.

Per run: cold start = spawn → `/v1/status` answering on the control socket;
settle 30 s after cold start; 60 s idle window; then the turn if the host has a
local chat route (`POST /v1/chat`, `{"text":"Responda apenas MED725","timeout_s":180}`),
sampling PSS every 200 ms and CPU ticks before/after; then stop the whole
session. The idle CPU window starts after the settle so the Bun provider probe
(877 models) and similar boot work is not counted as idle. Turn peak separates
host-only PSS (tree minus ACP) from tree+agent. Raw `smaps_rollup`, `/proc/<pid>/stat`,
cmdlines, per-run logs and the process tree are stored per run.

Electron build (newest source on the device): `openbot-0850` at `5bf596b5ad`
(= upstream v0.88.0), Electron 45.3.4 arm64, `electron-vite build` with Node
26.15.0. Packaged manually as a normal Electron layout
(`resources/app` with `package.json`, `out/`, `node_modules` symlink; real
resource dirs from `resources/`). The binary was renamed `openbot.real` — in
this layout Electron reported `app.isPackaged = true` only after the executable
stopped being named `electron` — and `openbot-rootpatch` was applied (root +
child processes). It ran under `xvfb-run` with `OPENBOT_SERVER=1` and
`--no-sandbox`, same as production did. The "pre-#24120" row is the **same
bundle** with the single `if (server) return;` line removed from `loadRenderer`
(the exact behavior of the renderer part of #24120); it is not a different app
version. Xvfb itself
(≈34–35 MiB PSS) is display infrastructure and is excluded from the app tree
and from the table; it was recorded per run.

`n/a` reasons:

- **Electron 0.81.3**: the installed AppImage at `/opt/OpenBot/app` is
  incomplete (its asar marks files as unpacked and the unpacked
  `node_modules` is missing); it cannot start. The 0.74/0.75 builds used for
  the 2026-11-21 numbers are not on the device, so the historical absolute
  rows could not be re-run; the renderer mechanism was reproduced on 0.88.0
  instead.
- **Turns for Electron, Bun, Go**: their control sockets serve the app/status
  surface (Rust and Go also serve `/v1/metrics` and `/v1/logs`) but expose no
  local chat route (`GET /v1/chat` → 404; Rust → 405 because it is POST-only).
  A turn on them needs the paired mobile app over Signal/WebRTC, and reusing
  the production Signal identity on a scratch copy was intentionally avoided;
  the Rust turn was measured over `/v1/chat` and is representative of the
  shared ACP cost.
- **Connected pass for Bun/Go**: same reason — it would need publishing the
  production account identity from a scratch copy. The Rust connected
  reference covers the Signal/WebRTC baseline (9.11 MiB PSS idle, 0.25% CPU).

## Reconciliation of 350 MB / 11% CPU vs 212 MB / ~1% CPU

The two pairs of numbers never measured the same thing:

- **212 MB / ~1% CPU** is a **delta**: `docs/headless-server-mode-update-2026-11-21.md`
  in the fork, 0.74.0 (renderer loaded) vs 0.75.0 (early return), app tree p50
  571 → 359 MB, renderer 232 → 73 MB, processes 10 → 9, measured with the
  app's own resource monitor (RSS per category, one sample/minute, idle,
  startup dropped), CPU as `/proc/<pid>/stat` deltas over 150 s: "~1% of one
  core". So 212 MB is the renderer saving, and ~1% is the CPU saving.
- **350 MB** is the **absolute** post-patch app-tree p50 (359 MB, rounded) from
  the same table, not the saving. Quoting it next to 11% made it look like a
  second, different saving.
- **11% CPU** is an **absolute stock reading** (the gui-less patch header
  describes the stock server on this phone as "~11% de CPU e ~350 MB de RAM").
  Its provenance and window are not recorded; the dated measurement above only
  claims ~1% of one core as the renderer delta.

Today, on 0.88.0, measured externally with PSS and `/proc` ticks:

- The memory delta reproduces in direction and is larger in absolute terms:
  renderer loaded 773.6 MiB vs renderer skipped 537.5 MiB → **~236 MiB** and
  one process less (the 0.88.0 tree is much bigger than 0.75.0; PSS here vs
  self-reported RSS there).
- The **CPU delta did not reproduce**: both variants idle at ~12.7–16.0% of
  one core in this unsigned, hidden-window state. The renderer is throttled
  while hidden, and the cost is in the Electron main process (DB/timers/
  syscalls), not the renderer. Neither "11%" nor "1%" is a valid description
  of today's Electron server-mode idle CPU; the honest number is
  **~13–15.5% of one core**, and #24120 does not change it here.
- "350 MB" cannot be the win: the renderer-skipped tree is 537.5 MiB today,
  and the win over renderer-loaded is ~236 MiB, not 350.

The consistent statement for upstream is therefore: #24120 removes the hidden
UI renderer and saves ~212 MB / ~1% of one core at 0.74→0.75 (self-monitored
RSS); on 0.88.0 it removes ~236 MiB PSS and one process, and it does not make
Electron a small server host — ~537.5 MiB PSS / 6 processes / ~14% of one core
idle remain.

## Limitations

- The campaign ran on the owner's working phone with several agent sessions in
  parallel and files being updated; that is the intended workload, but it adds
  background CPU/I/O. Host metrics are process-scoped; cold start and turn wall
  time are upper bounds under that load.
- Scratch DB, signed out, no app attached (except the Rust connected
  reference): pairing/remote traffic is not exercised, so these are host
  baselines, not "in use" numbers.
- No mAh measurement per host. CPU time is the battery proxy; the phone was at
  47%, discharging, 34–37 °C, and the Android app itself was spinning at ~97%
  of one core when the session started.
- n = 3 (+ raw capture runs); min/median/max is reported instead of p95 —
  with n = 3 a p95 is not meaningful.
- Electron numbers include software rendering (SwiftShader) under Xvfb, as in
  the old hosted production; Xvfb itself is excluded.
- PSS sums can double-count shared pages across processes by design; that is
  the standard trade-off and the same method for every row.

## Artifacts

Private artifacts on the device, under
`/root/openbot-0.0.5/measure-2026-12-13/`:

- `runs/<host>/run{1..4}/idle/idle.txt` — window, ticks, PSS/RSS split, proc
  count, threads, temperature, wakelock.
- `runs/<host>/run{1..4}/idle/raw/smaps_rollup.<pid>`, `stat.<pid>`,
  `cmdline.<pid>`, `system-stat` — raw samples from the capture run.
- `runs/<host>/run{1..4}/turn/{turn.txt,reply.json,samples.txt,peak.txt,tree-after.txt}`
  — Rust only.
- `runs/<host>/run{1..4}/logs/{run.txt,stdout.log,debug.txt}` and
  `status.txt`, `tree-cold.txt`.
- `bin/measure-lib.sh`, `bin/run-host.sh`, `bin/run-electron.sh` — the exact
  harness (`run-electron.sh <new|pre|legacy> <run>`).
- `master-userdata/openbot.db` (backup copy) and
  `raw/db-sha256.txt`; `logs/electron-build.log`.

Run on the device as root inside the chroot; the production host was restored
afterwards (see the handoff deliverable: Rust host on, selftest 7/7).
