# Measurements

> Living document, but every number is dated: a figure is true for the
> build/device/date stated next to it, not for the current HEAD. The old
> Rust figures (1.2 MB / 5 MB) are the early small host of 2026-12-06. The
> current 135-capability host was measured on the **PC** on 2026-12-12 with a
> fake ACP: 14,401,880 B AArch64 musl, 9.5 MiB idle PSS. The same final binary
> was then executed **on the phone** in an isolated runtime: **4,836 KiB PSS**,
> 10 threads, 10 fds, while the active Go host kept serving. The real ACP,
> app pairing, radio, Doze and reboot are still the phone gate. Index:
> [`README.md`](README.md), procedure:
> [`android-astra-handoff.md`](android-astra-handoff.md).

Everything below the 2026-12-12 section was measured on the phone, with
`/proc`, `/proc/pressure`, `zram0/mm_stat`, `dumpsys meminfo`, `logcat` and the
project's own logs — not estimated.

## 2026-12-12 — current Rust host, desktop PC, fake ACP

Build: Rust 1.100.1, `--locked --offline --release`, full workspace suite
**723 passed / 0 failed**; Clippy `-D warnings`; remote e2e **463 extras**.
The agent was `tests/fake-agent.py`, not OpenCode — these numbers measure the
host, not a real turn's model memory.

| Measure | Value |
|---|---|
| AArch64 musl static binary | **14,401,880 B** — SHA-256 `91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2` |
| AArch64 GNU/glibc binary | 15,162,496 B |
| x86_64 release binary | 17,423,232 B |
| Host PSS, cold/idle (one process) | **9,535 KiB** |
| Host PSS during/after a turn (two processes) | **16,913 KiB** |
| Host PSS after the 900 s idle reaper (one process) | **9,871 KiB** |
| Build peak (cgroup, musl) | 1.9 GiB, zero swap/OOM |
| Build wall (musl, `-j 4`) | ~105 s |

Not measured in this PC run: real OpenCode/ACP tree, radio, Doze, LMK and app
pairing. Those are the phone gate in
[`android-astra-handoff.md`](android-astra-handoff.md).

## 2026-12-12 — final Rust binary on DeiviCel (isolated runtime)

The exact AArch64 musl binary above (`91b59144…`) was copied to the phone and
run as root through SSH, with a **separate** control dir, userData and workdir
(`PUBLISH=0`, `SIGNAL=0`, `WARMUP=0`, update check off), while the active Go
host 0.3 (PID 12156) kept serving the app. No session blob was used and no ACP
was spawned.

| Measure | Value |
|---|---|
| `GET /v1/status` | `host_impl=rust`, `version=0.0.5-headless`, `agent_state=idle`, `account=signed_out`, `server=online` |
| Host PSS | **4,836 KiB** |
| Host RSS | 4,844 KiB |
| Threads / fds | **10 / 10** |
| Stop | SIGTERM, clean; no leftover process |
| Active Go host | PID 12156 untouched; `host_impl=go` after the run |
| Not tested | app pairing, real ACP turn, attachments, approval, Wi-Fi ↔ mobile, Doze, reboot, thermal under load |

This proves the final binary runs on the phone kernel and the control socket is
healthy; it does **not** replace the app/radio/reboot gates.

**Device (historical phone measurements below):** POCO X7 Pro 5G (`2412DPC0AG`, `rodin`) — Dimensity 8400-Ultra, 8 cores,
12 GB LPDDR5X (10.6 GiB visible), 480 GB, Android 17 / HyperOS 3.0, KernelSU Next
v3.4.2, Arch Linux ARM chroot, Bun 1.4.5. Those runs used the Bun host unless
stated otherwise.

## Lifecycle

| What | Time |
|---|---|
| `openbotctl restart --bg` answer | **31 ms** |
| `Ligar` → control socket online (cold) | 6–9 s |
| `Ligar` → online (warm, models cached) | 1–3 s |
| `Desligar` → process gone | 1–3 s |
| Watchdog respawn after `SIGKILL` | ~6 s (checks every 60 s, measured path) |

## Status latency

`openbotctl status --json`:

| Where | Before fixes | After |
|---|---|---|
| chroot (controller) | 820–1544 ms | **166–178 ms** |
| Android view (bridge + nsenter) | 800–1500 ms | 287–322 ms |
| Android view, host stopped | ~4000 ms | **188–192 ms** |

Two causes, both fixed:

1. `tree_metrics` slept 0.5 s on every call to sample CPU → now reuses the previous
   sample (`/run/openbot-headless/cpu.cache`) and divides ticks by real elapsed time.
2. `bun_pid` ran `cat` on every `/proc/<pid>/comm` (~600 forks per call) → now reads
   `comm` with a shell builtin and only forks for real `bun` candidates.

## Host memory (leak check)

30 s sampling while the host served the panel, 3 minutes:

| time | tree RSS | procs | threads | fds | own swap |
|---|---|---|---|---|---|
| 22:08:00 | 714 MB | 3 | 21 | 40 | 0 |
| 22:08:30 | 716 MB | 3 | 21 | 41 | 0 |
| 22:09:00 | 883 MB | 3 | 22 | 34 | 0 |
| 22:09:30 | 724 MB | 3 | 21 | 32 | 0 |
| 22:10:00 | 721 MB | 3 | 22 | 32 | 0 |
| 22:10:30 | 702 MB | 3 | 22 | 32 | 0 |
| 22:11:00 | 832 MB | 3 | 23 | 36 | 0 |

RSS oscillates (model listing / agent handshake) but **does not grow**: threads
stay at 21–23, fds at 32–41, no swap. No leak of file descriptors, threads or
memory observed. Tree split at that moment:

| Process | RSS |
|---|---|
| `bun run packages/server-headless/src/main.ts` | ~385 MB |
| `opencode serve --stdio` (agent runtime) | ~294 MB |
| `opencode acp` (bridge) | ~137 MB |

## Device memory before/after freeing

| Metric | Before | After |
|---|---|---|
| MemFree | 122–423 MB | **2.85 GB** |
| MemAvailable | 4.19 GB | 4.6 GB |
| Swap used | 4.86 GB | 2.47 GB |
| zram (real RAM held) | 1.63 GB | 1.04 GB |
| Temperature | 39.2 °C | 37.3–37.7 °C |

Done with `am kill-all` (background processes only) + `drop_caches`;
`bun/bin/liberar-ram.sh` automates it. `vm.swappiness` stays at 100 — compressed
zram is worth more than raw RAM on this device.

## Load average is not CPU

```
loadavg   21.65 20.36 20.45
cpu       707% idle of 800%     ← 88 % idle
R         1 runnable thread
D         17 threads            ← MediaTek kernel threads
```

`wdtk-0..7` (SoC watchdog), `mitee_worker/0,1`, `cmdq_buffer_usage`, `hang_detect`,
`ccci_poll`, `block2mtd_retry`, `xiaomi_touch_temp_thread`, `g_reclaim_thread`,
`lb:g_manager` sit permanently in `TASK_UNINTERRUPTIBLE`, and Linux counts D-state
in `loadavg`. Use `%Cpu(s) idle` / `/proc/pressure/cpu` instead. The panel shows
the raw number but is honest about it (tooltip on the "carga" tile).

## Battery / thermals

Idle host: 0.1–0.5 % of 8 cores, 37–38 °C, no sustained wakeups. Screen-off the
phone keeps the host alive at the same cost; the panel poll (every 5 s) is the
only regular work and it stops when the WebUI is not visible.

## Desktop baseline (2026-12-06)

Same host, same Bun 1.4.5, on Arch Linux CachyOS x86_64 (Ryzen 7 5700G, 16 cores,
30 GiB) — taken while the panel served `status` and the ACP provider had already
listed its models. This is the reference for the memory budget (issue #6), not a
phone number.

| Process | RSS | Threads |
|---|---|---|
| `bun` — the host (`packages/server-headless/src/main.ts`) | 237 MB | 21 |
| `opencode` — ACP agent | 126 MB | 6 |
| `opencode.exe` — agent runtime child | 307 MB | 14 |
| `browse` — browser host child | 7 MB | 1 |
| **host tree** | **~680 MB** | **42** |

Extra processes on that machine, **not** part of the host: the ACP agent started the
MCP servers from its own config — `git-mcp` (node 88 MB + bun 11 MB),
`playwright-mcp` (node 100 MB + bun 11 MB), `gnome-desktop` (python3 62 MB) and
`hex-mcp` (bun 56 MB), about **330 MB** more. The phone runs without them, which is
why its tree stays at 686–883 MB.

Reading: the Bun host itself is the small part; the agent runtime and whatever the
agent starts dominate. A memory budget has to measure the whole tree, not `bun`.

### The same tree with the Rust host (`rust/openbot-headlessd`)

Same desktop, same agent binary, one chat turn served:

| Process | RSS | Threads |
|---|---|---|
| `openbot-headlessd` (Rust host) | **5 MB** | 17 |
| `opencode` (ACP agent) | 131 MB | 17 |
| `opencode.exe` (agent runtime) | 326 MB | 24 |
| `browse` (browser host child) | 7 MB | 1 |
| **tree** | **469 MB** | — |

Start via the controller: `online em 1s`. Stop: 1 s. Binary: 1.2 MB. The agent is
untouched — this is the 201 MB the host process was costing.

## Rust host completeness (2026-12-12)

**Current: 135 capabilities advertised, guard PASS (135 capabilities, 248
routes); 38 contract routes of official `v0.88.0` (41 of `main`) have no
dispatch arm and stay unadvertised.** The recount below (147 advertised,
570/587, 191/195) predates the fix phases and the wire fixes; it stays as the
dated measurement it is.

Recount at HEAD `0cfe876` plus the announcement flip (147 advertised), fork
pinned at `7ca17a9b41`, with the guard's own
method (`scripts/check-capability-routes.py` applied to `dispatch_part1`–`4`
in `crates/openbot-rpc/src/rpc.rs`; the guard counts distinct (method,
path-template) pairs and attributes contract routes to capabilities from
`packages/contracts/src` in the pinned fork).

| What | Count |
|---|---|
| Capabilities advertised (`GET /v1/compatibility`) | 147 |
| Dispatch match arms in `dispatch_part1`–`4` | 509 |
| (method, path-template) pairs served | 715 (715 distinct — no duplicate pair; the duplicate from the `6918574` recount was removed by round-3 D3) |
| Distinct contract routes served | **570 / 587 (97.1%)** |
| Distinct contract routes served, counting multi-capability files | 613 / 630 (97.3%) |
| v1 codecs fully dispatched | **191 / 195 (97.9%)** |

Of the 147 capabilities advertised then, 134 ended in `-v1` and 13 did not (10
markers plus `local-providers`, `local-providers-v2`, `local-providers-v3`).

Round 3 (at the `179a9cd` recount) vs the pre-round-3 recount at HEAD `6918574` (same day, same method):
+5 advertised capabilities (the five real-capability ports —
`browsing-memory-v1`, `memory-review-v1`, `claude-user-setup-v1`,
`shared-tables-v1`, `feedback-withdraw-v1` — 9 routes), +29 distinct contract
routes served (568 vs 539), +8 v1 codecs fully dispatched (191 vs 183), and
the guard then checked 246 routes (was 237). The 4 v1 codecs still not fully
dispatched are the out-of-scope instance-transfer family
(`instance-transfer-v1`, `instance-transfer-chunks-v1`,
`instance-transfer-full-copy-v1`) plus `watch-relay-v1`; the remaining 17
unserved single-capability routes are that family (12 routes) plus `telegram`
(3 routes) and `watch-relay` (2 routes). The recount method was re-validated
against HEAD `179a9cd` before reuse: it reproduces 145 / 506 arms / 713 pairs /
568-of-587 / 191-of-195 exactly.

Retired denominators: 749 routes and 294 v1 codecs do not reproduce with the
guard's method. The old 274 counted 79 capabilities whose routes were never
parsed; the contracts declare 306 `-v1` names in total, of which 195 have
routes attributable to a single capability. The 2026-12-08 audit figures
(526/749 routes, 146/294 codecs) stay as history, not as a current
measurement.

**"Served" is not useful coverage.** The counts above count honest-400 and
empty-shape arms as served: a route that answers 400 because the host has no
producer behind it, or 200 with its codec's empty shape, still counts.
Useful coverage was estimated at ~50–55% on 2026-12-08 and has not been
re-measured since; the served-route percentage must not be read as the share
of the app that actually works against the Rust host. See "Honest shapes" in
[`rust-remote-protocol.md`](rust-remote-protocol.md).

## Code-100% batch (2026-12-11)

The batch after the `179a9cd` recount, closed by the announcement flip:

- **Context compaction real**: `context-compact-v1` served via host-side
  handoff rotation and announced (145 → 146); `compact-availability` reports
  the true value instead of always false.
- **Side question real**: `POST /v1/side-questions/ask` answered by a
  disposable tool-less agent process, `taskId` selecting that task's thread;
  `side-question-v1` + `side-question-threads-v1` announced.
- **Instance transfer, served unannounced**: `summary` with real counts and
  `export` as a v1 zip without settings; the destructive `apply` stays out,
  so the family stays unannounced (570/587 served, codecs still 191/195).
- **Secrets in export refused**: workflow export now refuses saved secrets,
  not just formatted ones.
- **Robustness**: timed-out queue turn tasks are aborted instead of detached;
  a poisoned DB connection lock recovers instead of failing forever; the ACP
  chunk sink is cleared on abort via a generation guard; the legacy
  media-approval-muted settings section migrates on read; queue tests are
  isolated with per-test namespaces/store paths.
- **Announcements flip**: side-question pair in, `agent-waits-v1` out (served,
  but its producer is the agent tool this host does not expose) — **147
  advertised**, guard PASS (147 capabilities, 246 routes) against pin
  `7ca17a9b41`.

## Deliberate divergences (round 3, 2026-12-11)

Divergences from the Bun headless host that are decided, not accidental.
Decisions in `docs/decisions-round3.md`.

### D5 — email `settings` / `set-settings` answer 200 where the Bun headless answers 400

`POST /v1/email/settings` and `POST /v1/email/set-settings` return 200 with
the real `email` settings section (`{enabled}`, default `false`), read and
written through the host's settings store. The Bun headless host answers 400
`serverTooOld` for everything under `email-v1` — it never starts the email
service — so the Rust host is here *more* capable than the headless host it
is measured against. Deliberate: the flag is a real local section, and
flipping it switches nothing on, so the 200 is honest. (Decision R3-C1.)

### A1–A4 — settings-backed 200s where the Bun headless answers 400

`POST /v1/admin/host/{browsing-memory, memory-review, claude-user-setup}`
(and `/update`) and `POST /v1/admin/shared-tables/{list, delete}` return
200 with the real settings-store preference (or its true default / true
empty). The Bun headless host answers 400 for all four capabilities — it
has no `admin` producer — so strict headless parity would mean 400. The
divergence is deliberate: parity here is with the desktop / `AgentService`,
where these are real preferences, and the Rust host has a real producer
(the settings store), so no data is faked. (Decisions R3-A1–R3-A4,
corrected F-R1; escalation to the owner in `docs/decisions-round3.md` —
if the criterion is strict headless parity, these four go back to 400.)

### F-R5 — `claude-user-setup/update` rejects a non-boolean `enabled` with 400

The Bun coerces (`body.enabled === true` — anything not `true` becomes
`false`); the Rust host rejects a non-boolean with 400 `invalid_request`
and follows the codec, which requires a boolean — a coercion would only
hide a broken client. (Decision R3-B4.)

### A7 — `context-compact-v1` honest 400: resolved in the code-100% batch

Was the biggest parity divergence of this batch: the Bun headless host served
`context-compact-v1` (2 routes) for real while the Rust host answered an
honest 400, unannounced, with `compact-availability` always false. Resolved
2026-12-11: compaction is implemented via host-side handoff rotation, the
capability is announced, and availability reports the true value. Kept here
as the record of the divergence. (Decision R3-A7.)

### D14 — error literals stay in English: wire parity, not debt

Error strings on the wire are English, matching the Bun host byte for byte
(`sourceText` returns the source string; localisation happens in the client,
and the Bun backend matches errors by their English text). Translating them
would break the app's error matching and diverge from the wire text. The
English literals in `rpc_shared.rs` are therefore parity with the Bun wire
protocol, not i18n debt. (Decision R3-C5.)
