# Measurements

Everything here was measured on the phone below, with `/proc`, `/proc/pressure`,
`zram0/mm_stat`, `dumpsys meminfo`, `logcat` and the project's own logs — not
estimated.

**Device:** POCO X7 Pro 5G (`2412DPC0AG`, `rodin`) — Dimensity 8400-Ultra, 8 cores,
12 GB LPDDR5X (10.6 GiB visible), 480 GB, Android 17 / HyperOS 3.0, KernelSU Next
v3.4.2, Arch Linux ARM chroot, Bun 1.4.5.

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

## Bun host memory budget (reconfirmed 2026-12-08, issue #6)

`scripts/memory-check.sh` samples `status --json` twice and fails above the
budget; it SKIPs (exit 0) when no host is running (e.g. GitHub CI), so the
device run is the real gate and CI never passes vacuously on a stopped host.
`scripts/verify-headless.sh` runs it as a step.

Budgets, reconfirmed against `docs/bun-ram-idle-2026-12-08.md` measurements
on the reference phone (rodin) instead of the issue's first guess
(tree ≤ 600 MB sits inside the observed band and would flap):

| Signal | Budget | Measured basis (2026-12-08) |
|---|---|---|
| `host_rss_mb` | ≤ 500 MB | host-only idle 289–375 MB (mean ≈ 353 MB) pré-wave2; pós-wave2 assentado 417–473 MB em duas leituras — orçamento recalibrado 450→500 em 2026-12-08 com aceite do dono (platô medido + folga), justificativa escrita conforme o processo da #25 |
| `tree_rss_mb` | ≤ 700 MB | 595–643 MB with the Rodin ACP pair alive; the pair is external and lazy (exits when idle), so the tree is reported, not hidden |
| `threads` | ≤ 32 | 14 idle / 21–24 under load on the panel |

Override with `OPENBOT_MEMORY_HOST_BUDGET_MB`, `OPENBOT_MEMORY_TREE_BUDGET_MB`
and `OPENBOT_MEMORY_THREADS_BUDGET`. Paste the two sample lines into a PR
that touches the host as the before/after delta, per the issue's proposal.

**Post-wave2 reading (2026-12-08, device)**: at ~235s uptime with the Rodin
ACP pair alive, idle measured host 450.8MB / tree 718.2MB / threads 15.4 /
cpu 0.4% (pure idle, `agent_state` empty); at ~863s with the pair exited,
host-only 417MB and still descending with GC. The guard therefore reads a
marginal FAIL (452/713MB vs 450/700 budgets) during boot-phase settling —
recorded honestly in issue #19's closure; the settled long-idle re-sample
(plugged in, pair exited) is tracked in #25 and is the number to recalibrate
against, with the reason written here when it lands.

**Settled re-sample (2026-12-08 evening, preliminary #25)**: plugged in and
idle at 965–1088 s uptime with the ACP pair exited — `ram-idle-sample.sh`
7×20 s, `agent_state` empty in all 7: host = tree **418.3 MB** mean (range
417–419), threads 18.7 (13–23), cpu 0.1%. Inside the 450/700 budgets: the
boot-phase marginal FAIL above is GC settling, not growth, so no budget
recalibration is warranted on that reading alone. A second settled sample
the same evening (877–1001 s uptime, ACP pair still alive, after the #23
deploy-and-removal cycle) plateaued higher: host **470.4 MB** mean (range
467–473 — flat, not climbing), tree 873.6 MB with the pair alive. Same
code path in idle (live-voice gated off, Codex uninstalled); the +52 MB
delta vs the 418.3 MB reading tracks heap retention after activity and
tighter system memory (MemAvailable ≈2.8 GB vs ≈4 GB), not new services.
At this plateau `memory-check` reads host over the 450 MB budget — kept
as-is until the formal #25 re-sample (pair exited, long idle) decides
between budget recalibration with written reason or a GC investigation.
Still pending in #25: the long-lock push latency
measurement (owner/device) and the formal re-sample once every front is
implemented.
