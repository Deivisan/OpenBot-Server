# Zig prototype — benchmark plan (POCO X7 Pro, study §8 adapted)

> Companion to `ARCHITECTURE.md` / `DEPENDENCIES.md` (front F4). This plan
> measures **components**, not prototypes-vs-products. It invents no
> numbers: anything not measured on the device is recorded as a shape to
> fill, never a result. Study ref: `/mnt/data-android/.../openbot-zig-investigation.md`
> §§7-8. Repo discipline refs: `scripts/ram-idle-sample.sh`,
> `docs/measured.md`, `docs/bun-ram-idle-2026-12-08.md` (read 2026-12-08).

## 1. Fairness doctrine (study §7, "Comparação justa")

1. **Component-to-component first.** Zig prototype components are compared
   against the *same component* in the shipping Bun host (on device today)
   and, historically, the Rust host — same wire payloads, same fixtures,
   same limits, same concurrency.
2. **Never** "minimal Zig server vs full Rust host" as an efficiency
   claim. A Zig number without its Bun/Rust component counterpart is a
   data point, not a conclusion.
3. **Separate the agent.** Host cost excludes the Rodin ACP pair by
   construction: report `host_rss` and `tree_rss` side by side (the
   controller already splits them); ACP-child CPU/RSS is measured and
   subtracted in prose, never silently included or excluded.
4. **No WebRTC in the prototype ⇒ no WebRTC claims.** The libdatachannel
   stack is validated by its own spike (§6), with its own numbers. The
   prototype's idle/throughput numbers are quoted as "host without
   WebRTC transport", full-stop.
5. **Builds are not benchmarks.** No compilation, install, or heavy job
   runs concurrently with a measured run (study §8 control). On the PC:
   check `MemAvailable > 3 GiB` before any tsc/build-adjacent step —
   the project has already skipped a tsc gate for exactly this
   (`docs/REPOS.md`, pin notes).

## 2. Device identification (record once per session, study §8)

```
getprop ro.product.model / ro.build.version.release / ro.build.version.sdk
getprop ro.product.cpu.abi ; uname -a ; nproc ; grep -m1 "model name" /proc/cpuinfo
cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor  (if readable)
grep MemAvailable /proc/meminfo ; cat /sys/class/thermal/thermal_zone*/temp (if readable)
dumpsys battery | grep -E "status|level|temperature"   (distinguish plugged vs battery)
echo "env: chroot Arch ARM (KernelSU) | bun 1.4.5 host pin 5221b9a222 | kernel: $(uname -r)"
```

Known-good reference (from `docs/measured.md`, `AGENTS.md`) — re-measure,
don't trust: POCO X7 Pro (`2412DPC0AG`, `rodin`), Dimensity 8400-Ultra,
12 GB (10.6 GiB visible), Android 17/HyperOS 3.0, governor `sugov_ext`
(owner-set via XiaomiParts; sysfs writes are reverted by powerhal — do
not fight it, just record it). Governor/frequencies that aren't readable
are recorded as "not accessible", per study §8.

## 3. Controls (every measured session)

- **Plugged in** (mains, same charger/cable), screen state recorded,
  phone left unlocked-or-locked consistently — and recorded. (Project
  history: a settled idle sample was explicitly "plugged in, pair
  exited" in `docs/measured.md` #25 notes.)
- **Thermal guard:** record max thermal-zone temp before/after each
  scenario; abort-and-retry if the device throttles (temp rising across
  repeats is itself reported). No back-to-back heavy runs without a
  cool-down gap.
- **Repetitions:** **10 runs per scenario** (study §8: ≥5, ideally 10).
  Report **median + dispersion** (min/max and IQR or MAD) for every
  metric — never best-of. Interleave implementations where the rig allows
  (ABABAB…) to cancel drift; at minimum, re-run the oracle component
  after the Zig component.
- **No parallel work:** no builds, no other fronts' heavy jobs, no
  `bun install`/tsc during measurement windows. PC-side: `MemAvailable`
  check before starting.
- **CPU affinity:** `taskset` the measured process to a fixed core set
  (e.g. the prime cluster) and record the mask; unpinned runs only as a
  secondary, labelled series. (Record governor alongside — affinity
  without governor is half a control.)
- **Network:** loopback/local scenarios need no network; Signal/fake-
  Signal scenarios use the LAN fake (§5) or loopback only. Record which.
  State explicitly when a scenario is offline-harness ≠ production path.
- **State:** fresh temp `userData` copy seeded from one frozen fixture
  DB (same bytes for every implementation run — copy, never shared
  mutable), `OPENBOT_HEADLESS_PUBLISH=0`, no real account, no real
  tickets. `agent_state` must be printed for every idle sample (below).

## 4. Metrics (per run, per component)

| Metric | How (device) | Notes |
|---|---|---|
| Binary size | `stat -c %s` + `size` sections (`.text/.rodata/.data`) + `ldd` (chroot `ldd`/`readelf -d`) | Report stripped and unstripped; attribute sections per archive (§6 spike) |
| Build time (PC, separate from device runs) | `time zig build` clean + incremental, x86_64 host Ryzen 5700G | Study §8 metric; also record cache dir size. Never during device measurement |
| Cold start | time from exec → control socket answers `account=` (the controller's own definition, `bun/openbot-headless`:309) | Median of 10; also time-to-first-team-response |
| Idle RSS (settled) | `scripts/ram-idle-sample.sh` discipline (§5) | Host-only **and** tree; threads; cpu% |
| Peak RSS | sample `/proc/<pid>/status:VmHWM` at scenario end + periodic poll of tree | VmHWM is per-process; tree peak = max sampled tree sum |
| CPU idle / under load | controller `tree_metrics` method (ticks over elapsed, `cpu.cache` reuse) or direct `/proc/<pid>/stat` deltas / CLK_TCK | % of **total** cores (controller convention, avoids >100% confusion) |
| Latency p50/p95/p99 | client-side timestamps per request (harness records every sample, computes percentiles offline) | ≥1000 samples for p99 stability in throughput scenarios; report N |
| Throughput | completed requests / messages / bytes per second over a fixed window | State window + payload size; no "peak instant" numbers |
| Shutdown time | SIGTERM → process gone (controller stop semantics: TERM group, ≤20 s, then KILL) | Record whether clean-exit or KILL was needed; exit code |
| Allocations | only if instrumentation is trustworthy (Zig `std.testing` allocator in debug builds / GPA stats) | **[unverified]** on device; optional, labelled if used |
| Long-run stability | scenario S9 | RSS/threads/fds slope over ≥30 min mixed load (the `docs/measured.md` leak-check shape: 30 s sampling, flat = pass) |

## 5. Settled idle RSS — mirroring `scripts/ram-idle-sample.sh` exactly

The project's method (`scripts/ram-idle-sample.sh`, read 2026-12-08):
host already running, **no agent turn forced**, `RAM_SAMPLES=7 × 20 s`
(default), columns `t+_s uptime_s host_rss_mb tree_rss_mb threads cpu_pct
agent_state`; averages over valid samples only; **pure idle requires
`agent_state` empty in every sample** — printed on purpose so a non-idle
sample is visible instead of averaged in; exit 2 = host stopped (nothing
averaged, no invented numbers); RSS sums double-count shared pages
slightly (upper bound).

Adaptation for Zig (same discipline, controller-mediated):

1. Start the Zig host via the real controller path
   (`HOST_BIN=<zig binary> openbot-headless start`) — measures what ships,
   not a hand-launched process. Record `host_impl=zig` in status output.
2. **Pair-exited condition:** wait until the ACP pair has been reaped
   (host keeps running, `agent_state` empty, no rodin/opencode child in
   the tree) — the project's own "settled" definition (`docs/measured.md`:
   "plugged in, pair exited", ~965-1088 s uptime sample). Record uptime
   per sample; a sample taken during GC/boot settling is labelled
   boot-phase, not settled (the 450.8 MB@235 s vs 418.3 MB@~1000 s
   lesson: boot-phase marginal FAIL is GC settling, not growth).
3. Run the sampler 7×20 s, **three separate sessions** (cold boot each),
   report per-session mean+range and grand median. Compare against Bun's
   settled band host 417-473 MB / tree-with-pair 595-643 MB
   [doc: `docs/measured.md`, `AGENTS.md`] — as *context*, with the
   fairness caveat that Bun numbers include the full team API + WebRTC
   bridge this prototype lacks (§1.4 doctrine).
4. Also record the **pair-alive** idle (same method, immediately after a
   turn, before reap) as a separately-labelled series — the two numbers
   answer different questions and must never be blended.

## 6. Scenarios (executable subset now; deferred named)

Executable in the prototype (study §8 list, trimmed to what the prototype
actually implements — Layer 1 + the offline parts of Layer 2):

| ID | Scenario | Component oracle (same payloads) |
|---|---|---|
| S1 | Cold start + shutdown ×10 (exec → socket `account=`; SIGTERM → gone) | Bun host via controller (device today); Rust historical only (§7) |
| S2 | Settled idle RSS/CPU (§5), pair-exited **and** pair-alive series | `ram-idle-sample.sh` on Bun host, same device/day if possible |
| S3 | Control socket: sequential GET `/v1/status` ×1000, record p50/95/99 + req/s | Bun `ServerMode` via `curl --unix-socket` (identical bytes) |
| S4 | Loopback HTTP: the prototype's team-router subset (agents list/read on fixture DB) ×1000 sequential + 8/32-concurrent | Bun TeamApiServer loopback routes, same fixture responses compared byte-wise first (shape gate), then timed |
| S5 | JSON: parse+serialise the frozen fixtures (conversation snapshot ~2 MiB frame; agents list; a streaming ACP update burst) ×1000 | Node/Bun `JSON.parse/stringify` on same fixtures (PC micro-bench labelled as such; device run preferred) |
| S6 | SQLite: read agents+threads page, write one turn's projection (txn), `integrity_check`, on the frozen fixture copy | Bun host's `node:sqlite` same queries (via a harness route or scripted access on a *copy*) |
| S7 | ACP streaming: fake agent script (deterministic `session/update` burst, incl. `agent_message_chunk`s, permission request, cancel) through the Zig ACP client; then, separately, real Rodin one-turn (agent cost reported apart) | Rust `acp.rs` harness shape (`tests/acp.sh` pattern) / Bun provider on PC if convenient |
| S8 | Files: chunked transfer 64 KiB frames, sizes 64 KiB / 1 MiB / 16 MiB / 100 MiB cap-check, sha256 verify, ack-resume after injected drop | Bun files channel on PC harness (fake peer), same chunking |
| S9 | Long-run: 30 min mixed S3+S4+S7(fake) load, 30 s sampling of RSS/threads/fds | Shape of `docs/measured.md` leak check; flat lines = pass |
| S10 | Concurrency/backpressure: N peers × events burst, slow consumer — verify drain at 1 MiB low-water, no unbounded queue growth (RSS slope) | Bun bridge behaviour as spec (code-read), fake peer on PC + device loopback |

**Deferred (named, not silently dropped):** real Signal/WebRTC
end-to-end (needs §7 spike + a phone or the app-sim harness —
`rust/.../examples/app_sim.rs` envs `OPENBOT_SIM_TICKET` etc. are the
pattern to reuse); TURN-relay traversal; DTLS handshake timing (spike);
mixed RPC+events+files over a *real* DataChannel (study §8.9 — becomes
executable only after the spike); push/lock-screen latency (project
#25, owner/device-gated, not this study's to run destructively).

Destructive tests (stop/restart/SIGKILL/reboot/network-drop) only in an
isolated instance per `docs/test-gates/01-device-inventory.md` — the
production host is never the benchmark target for those verbs
(`AGENTS.md`).

## 7. Oracles

- **Bun host on device, today** (pin `5221b9a222`, host-only settled
  417-473 MB, tree-with-pair 595-643 MB, cold online 6-9 s / warm 1-3 s,
  status 166-178 ms in chroot [doc: `docs/measured.md`]): the primary
  oracle. Re-sample S2 on Bun in the same session as the Zig run if the
  device slot allows; otherwise quote the doc numbers **labelled**
  "historical, same device, different day".
- **Rust host numbers ONLY from `docs/measured.md`** (desktop x86_64,
  Ryzen 5700G: host 5 MB RSS one-turn tree 469 MB; device idle ~15 MB in
  `AGENTS.md`): always labelled **"different machine / historical"** —
  never placed in the same column as a POCO measurement without the
  label. The Zig-vs-Rust *size* comparison on the same PC build host is
  legitimate (same machine, artefact property); Zig-vs-Rust *runtime*
  claims are not, beyond what `docs/measured.md` froze.
- **Byte/shape gates precede timings:** for S4/S6/S7, diff Zig output
  against the oracle's on identical fixtures (the fork's
  `packages/contracts` validators via bun are the project's established
  forensic tool [AGENTS.md]). A faster wrong shape is a failed run.

## 8. The libdatachannel spike (separate task shape, study §7 Layer separation)

Minimal, standalone, **not** wired into the host prototype first:

```
spike webrtc-spike (own binary, experiments/zig/src/spike_webrtc.zig or vendor harness):
  in : offer SDP from a captured app offer (fixture, no secrets) + fake ICE servers (loopback STUN-less)
  do : create peer (libdatachannel C API via webrtc.zig binding), setRemoteDescription(offer),
       createAnswer, setLocalDescription, trickle candidates both of us,
       onDataChannel for the 4 labels, echo 1 MiB over "rpc" label with the §1.5 framing
  vs : a browser/werift peer on PC (the Bun bridge's own stack, headless-webrtc-bridge.ts)
       and/or a second libdatachannel peer — loopback first, then device↔PC over LAN
  out: handshake success/failure, time-to-connected, echo throughput p50/95/99,
       binary size attribution (nm/size per archive), thread count idle,
       RSS idle of the spike process alone
  gate: NO_MEDIA symbol check (no srtp_* in binary), mbedTLS backend pinned,
        callbacks never touch Zig allocator (stress: 10k messages, ASan build on PC)
```

Success criterion is binary + a working echo over a real DataChannel —
not performance parity with werift (different stack, different job).
Failure modes to record verbatim: CMake cross-build friction, musl/glibc
symbol gaps, mbedTLS-4 PSA config errors, callback reentrancy. Any of
these failing moves the design to fallback A2/A4 (`ARCHITECTURE.md` §5)
— that is a result, not a defeat.

## 9. Results layout (`experiments/zig/results/`)

```
experiments/zig/results/
  README.md                  # how to read everything below; session index
  <yyyymmdd>-<session-id>/   # e.g. 20261209-s01/
    env.txt                  # §2 identification block + governor + plugged state
    manifest.tsv             # scenario, impl, binary sha256, target triple, opt mode, run#
    raw/<scenario>-<impl>-run<NN>.{log,tsv,json}
    summary.tsv              # median/min/max/IQR per scenario×metric (computed, §10)
    notes.md                 # anomalies, throttling, aborts — written same day
  fixtures/                  # frozen payloads (sha256sums manifest; NO secrets/tickets/keys)
  scripts-ref/               # exact harness versions used (copies, or commit refs)
```

Rules: raw files are append-only; summaries are regenerated by script
from raw, never hand-edited; every summary cell cites `manifest.tsv`
rows. Fixtures with any credential material are a study-stopping bug
(study §11) — fixtures are captured from local/fake harnesses only.

## 10. Statistics & reporting

- Per scenario×metric: **median, min, max, IQR** (and N). Percentiles
  p50/p95/p99 over per-request samples within a run, then median-of-runs
  for the headline. No best-run cherry-picking (study §8).
- Comparisons state the delta as median-vs-median with both dispersions;
  overlapping IQRs ⇒ "indistinguishable at n=10", written that way.
- Every table carries: device state (plugged, temp range, governor),
  binary identity (sha256 + target + opt mode: ReleaseFast vs
  ReleaseSmall are *different builds* — report both if both are run,
  never blend), and oracle provenance (same-day device / historical doc).
- If the device is unavailable when the plan is executed: deliver the
  binaries + harness scripts + exact commands ("prepared for assisted
  execution", study §8) and mark results **not run** — never backfill
  from the PC numbers.

Requires from the toolchain front before S1 can start: pinned `zig
version`, target triple that runs in the chroot, opt modes available,
and whether `ReleaseSingleThreaded`/Io threading flags change the
binary — all recorded in `env.txt`, all **[unverified]** until then.
