# Handoff — upstream #13808: measurements, design issue, opt-in package

Prompt for a fresh session:

> Leia `docs/handoff-13808.md` e execute o plano de medições do upstream
> #13808 (Electron novo × Bun × Go × Rust). Não poste nada no GitHub sem
> aprovação do dono. Ao terminar, entregue a tabela, a issue em rascunho e o
> host Rust restaurado com selftest 7/7.

Status: the reply comment was already posted on 2026-12-13:
<https://github.com/nightly-labs/openbot/pull/13808#issuecomment-7663239629>.
Do not post again. The design issue is **open**: #30269
(<https://github.com/nightly-labs/openbot/issues/30269>, posted 2026-12-13).

Status update (2026-12-13, measurements done and posted): the table, method and
the 350/212 MB + 11/1% reconciliation are in
[`upstream-13808-measurements.md`](upstream-13808-measurements.md); the design
issue body is archived in
[`upstream-13808-issue-draft.md`](upstream-13808-issue-draft.md) and the
#13807/#13808/number correction drafts are in
[`upstream-13808-drafts.md`](upstream-13808-drafts.md). Final upstream state:
#30269 is **open** (awaiting `approved`); #13807 was **closed as completed**;
#13808 was **closed as superseded**; the reply comment on #13808 was edited to
the past tense with #30269 and the corrected numbers. Production was restored
(Rust host on, `selftest` 7/7, app peer back).

## Context (what already happened)

- `#13807` (issue, Deivisan): do not load the desktop UI renderer on a server
  host. Still open.
- `#13808` (PR, Deivisan, draft): the language-rewrite branch + `packages/
  server-headless`. Shows **9,852 files / +1.79M lines** because the branch is
  not based on upstream `main`. It will **not** be merged as-is; do not push it.
- `#24120` (PR, NorbertBodziony, **merged 2026-12-05**, 10 files, +22/−3): the
  core change of #13808, with `Co-authored-by: Deivisan`. Already upstream.
- Maintainer's asks: a focused design issue with the architecture and the
  memory numbers of a no-Electron host **vs the small change**; fix the
  inconsistency (changelog ~350 MB / 11% CPU vs PR body 212 MB / ~1% CPU).
- Owner's direction: the runtime rewrite is device-specific (this phone,
  efficiency first, no Electron renderer tree on a screenless host). The
  runtime should be proposed as an **opt-in package**, not a mainline
  replacement.

## Guardrails

- **One host per control socket, always.** Stop the current host before
  starting another; never leave two.
- Production may execute, but back up first (`openbotctl off` + DB `.backup`)
  and restore the Rust host (`openbot-host-mode rust`, `openbotctl on`,
  `selftest`) at the end.
- Do not post/close/edit anything upstream without explicit owner approval.
  Prepare drafts in the repo; the owner posts or authorizes.
- Never invent numbers. If a host/Electron cannot run on the device, document
  why and mark the row `n/a` with the reason.
- Do not print tokens or `~/.secrets`. `gh` is authenticated as **Deivisan**
  with `repo` scope.
- Keep the phone screen off/unchanged; the user uses the physical display.
  The virtual display (`vd_start`) is for UI only — not needed for these
  measurements.

## Device and current production (2026-12-12/13)

- POCO X7 Pro (rodin), Dimensity 8400-Ultra, 12 GB, Android 16/HyperOS,
  Arch Linux ARM chroot at `/data/arch`; Android control via
  `nsenter -t 1 -m --`.
- Production Rust host: binary `/usr/local/bin/openbot-headlessd`
  (rev `aa4fcd7`, sha256 `289eb987…`), version `0.0.5-headless`, pid 18592 at
  the time of writing; controller conf `/etc/openbot-headless.conf ->
  /etc/openbot-headless-rust.conf`; module 0.4; watchdog pid 25517.
- Control/status:
  `nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl status --json`
  and `.../openbotctl selftest`.
- Logs: `/var/lib/openbot/openbot-headlessd.log` (Rust), rotated on deploys.
- The app (official) uses DeiviCel (`2f99b6a7-…`); the DeiviHome server is
  another host — do not confuse them.
- Build host: `ssh -F /home/deivi/.ssh/config deivihome` (x86_64) for cargo;
  never compile on the phone unless the owner explicitly asks.
- Fork of the desktop app: `/data/arch/home/deivi/Projetos/openbot-0850`
  (inside the chroot), upstream `main` on the PC/DeiviHome for the newest
  Electron version.

## Host modes

Inside the chroot:

- `/etc/openbot-headless-rust.conf`, `-bun.conf`, `-go.conf` (paths may point
  to the trees/binaries). Inspect them (no secrets expected; do not print any
  token-looking value).
- Switch without restarting immediately:
  `OPENBOT_HOST_MODE_NO_RESTART=1 openbot-host-mode rust|bun|go`, then
  `openbotctl off` / `openbotctl on`.
- Binaries: `/usr/local/bin/openbot-headlessd` (Rust),
  `/usr/local/bin/openbot-go-hostd` (Go); the Bun host runs from the
  `packages/server-headless` tree configured in `-bun.conf`.
- Electron: find the newest built desktop app/tree and its Electron version
  (`node_modules/electron/package.json`, `electron --version`). Prefer the
  upstream `main` on DeiviHome if the phone chroot has no runnable Electron;
  state the fallback in the report. Run server mode with `OPENBOT_SERVER=1`
  (and/or `OPENBOT_HOSTED_SERVER=1`), under `Xvfb`/`--no-sandbox` if the
  chroot has no display.

## Measurement matrix

| Host | Version / commit | Idle PSS | Idle CPU | Turn peak PSS | Turn CPU time | Processes | Cold start |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Electron newest, server mode (main+renderer+GPU+utility) | | | | | | | |
| Electron pre-#24120 (renderer loaded), if reproducible | | | | | | | |
| Bun (`packages/server-headless`) | | | | | | | |
| Go (`openbot-go-hostd`) | | | | | | | |
| Rust (`openbot-headlessd` 0.0.5) | | | | | | | |

Method:

- **PSS**: sum `Pss:` from `/proc/<pid>/smaps_rollup` over the host process
  tree; also record RSS and the process count/command lines. Include the ACP
  agent child separately (label `host-only` vs `tree+agent`).
- **CPU**: `/proc/<pid>/stat` `utime+stime` delta over a fixed **60 s** idle
  window; for a turn, record wall time, CPU time and peak PSS. Do not trust
  instantaneous `%CPU` on this governor.
- **Runs**: 3 per host; report median and p95 (or min/median/max for n=3) and
  the raw values.
- **Workloads**:
  1. `idle` — host up, no app, no turn, 60 s window.
  2. `connected` — official app connected, no turn (Signal/WebRTC included).
  3. `turn` — one short prompt (`Responda apenas MED725`) via the app or the
     local `/v1/chat` control route; measure peak PSS and CPU time.
- **Isolation**: same `openbot.db` copy for every host (or scratch userData
  with a DB copy); Signal publish off for the runtime comparison
  (`OPENBOT_HEADLESS_PUBLISH`/`SIGNAL=0` in the temporary conf), then one
  connected pass for Rust and, if possible, Bun/Go.
- **Environment**: same charger state, same background apps, screen off, note
  temperature; record `uptime` and governor if relevant.
- **Artifacts**: raw `smaps_rollup`, `/proc/stat` deltas, tree listings and
  commands under `/root/openbot-0.0.5/measure-2026-12-13/`.

## Deliverables

1. `docs/upstream-13808-measurements.md`: methodology + filled table + raw
   artifact paths + the reconciliation of 350/212 MB and 11/1% CPU (what each
   number measured, why they differed).
2. `docs/upstream-13808-issue-draft.md`: the design issue text (architecture,
   opt-in package, dependency policy, maintenance, numbers vs #24120, why not
   a mainline replacement). Ask for `approved` per `CONTRIBUTING.md`.
3. Draft corrections for `#13807` (link #24120; likely close as completed) and
   `#13808` (comment the split plan; close as superseded only after the issue
   exists), plus the changelog/PR-body number fix. **Do not post without
   approval.**
4. Restore production: Rust host on, `selftest` 7 ok / 0 falhas, control
   socket alive, app reconnects, no protocol errors in the support log.

## Acceptance

- Every row has a real measurement or a documented `n/a` with the reason.
- Median/p95 and the inclusion set (host-only vs tree+agent) are stated.
- One host at a time; production restored; backup exists.
- The issue draft proposes the runtime as **opt-in**, with the measured cost
  and the maintenance/dependency trade-off — no 1.8M-line PR.
- No upstream post without the owner's approval.
