# Current-device baseline — Bun host (2026-12-08 evening)

Baseline numbers for the Zig feasibility study (`BENCHMARK_PLAN.md` compares
against this file). Everything here was measured **read-only** on the running
production host: no restart/stop, no agent turns sent, no commits.

- **When:** 2026-12-08, 23:44:31–23:44:54 -03:00 (local device time)
- **Device:** POCO X7 Pro (`2412DPC0AI`, codename `rodin`), Dimensity
  8400-Ultra, 8 cores, Android 17 / HyperOS 3.0, Kernel 6.6.163, Arch Linux
  ARM chroot (measurement context, same as `docs/measured.md`)
- **Host:** Bun, `host_impl=bun`, version `0.1-headless`, `phase=online`,
  `loopback=online`, `remote=online`, `agent_impl=rodin`, uptime ~7,556–7,575 s

## 1. Binary and process sizes

| Item | Size / RSS | Method |
|---|---|---|
| Pinned Bun runtime (`…/provider-runtimes/bun/linux-arm64/1.4.5/bin/bun`) | **107,405,304 B** (102.4 MiB) | `stat` on the pinned file |
| Rodin binary (`~/.local/bin/OpenCode-Rodin`) | **103,576,432 B** (98.8 MiB) | `stat` |
| Host process RSS (pid 14544) | **179–191 MiB** across snapshots in the window (VmRSS 183,964–195,808 kB; controller `host_rss_mb` 179–191) | `bash bun/openbot-headless status --json` + `/proc/14544/status` |
| Host tree RSS (`tree_rss_mb`) | **179–193 MiB** (tree − host delta: 0–2 MiB) | controller status JSON |
| Host threads | 12–23 (varies between samples; `/proc` NLWP 19–23) | controller status + `ps` |
| Host CPU at sample time | 0.0–0.1 % | controller status JSON |

Raw status snapshot (23:44, uptime 7,575 s, email omitted):

```json
{"running":"1","pid":"14544","phase":"online","account":"signed_in",
 "server":"DeiviCel","remote":"online","loopback":"online","stale":"0",
 "version":"0.1-headless","uptime_s":"7575","rss_mb":"179",
 "host_rss_mb":"179","tree_rss_mb":"179","threads":"23","cpu_pct":"0.0",
 "manual_stop":"0","host_impl":"bun","agent_impl":"rodin",
 "model":"opencode/muse-ember-1.1-free","turn_limit":"16","agent_state":"",
 "bun_rss_mb":"2","total_rss_mb":"181"}
```

**ACP pair state: not in the host tree.** `agent_state` is empty and
tree − host ≈ 0–2 MiB, i.e. no Rodin/OpenCode child processes under the host
(`pstree` of pid 14544 shows only Bun threads). One caveat for interpreting
RAM on the device: a **standalone, orphaned** Rodin (`pid 14717`,
`OpenCode-Rodin serve --service`, PPID 1, elapsed 2 h 42 m — older than the
current host's 2 h 06 m) was alive on the box during the window with
VmRSS 376,740–407,292 kB (368–398 MiB). It is **not** counted in
`tree_rss_mb`, but it does consume device RAM. It was left untouched
(read-only window).

The 179–191 MiB host-only idle reading is below the settled plateaus recorded
earlier the same evening in `docs/measured.md` (host 417–473 MB, host-only
long-idle 418.3 MB mean) — this sample is at ~7.6 ks uptime with the pair
exited and RSS still moving between snapshots (GC phase), so treat it as
"long-idle, pair absent" rather than a new plateau.

## 2. Control-socket endpoint latency

Method: 50 sequential requests, no concurrency:

```sh
curl -s -o payload -w '%{time_total} %{size_download} %{http_code}\n' \
  --unix-socket /run/openbot-headless/control.sock http://openbot/v1/status
```

Statistics computed with python3 stdlib (`statistics.median`; p95 by linear
interpolation between closest ranks).

| Metric | Value |
|---|---|
| n | 50 (all HTTP 200, all 234 B) |
| Min | 0.729 ms |
| **Median** | **0.954 ms** |
| **p95** | **2.497 ms** |
| Max | 5.364 ms |
| Mean | 1.221 ms |

Raw sorted latencies (ms): 0.73, 0.75, 0.75, 0.78, 0.79, 0.79, 0.79, 0.81,
0.82, 0.82, 0.83, 0.83, 0.83, 0.84, 0.84, 0.84, 0.84, 0.84, 0.85, 0.86, 0.89,
0.94, 0.94, 0.95, 0.95, 0.95, 1.03, 1.03, 1.04, 1.05, 1.06, 1.12, 1.12, 1.14,
1.15, 1.17, 1.24, 1.26, 1.31, 1.31, 1.35, 1.40, 1.47, 1.49, 1.80, 1.87, 1.90,
2.98, 3.50, 5.36.

Payload: the direct `/v1/status` response is **key=value text, 234 bytes**
(not JSON; the JSON shape comes from the controller `status --json`):

```
version=0.1-headless
account=signed_in
server=online
server_name=DeiviCel
server_message=the phone can reach this host
memory_level=ok
memory_limit=11404435456
memory_available=2630131712
turn_limit=16
```

**Loopback HTTP: no comparable measurement.** `ss -ltnp` shows the host
process (pid 14544) listening on `127.0.0.1:38695` and `127.0.0.1:46105`
(plus Rodin on `127.0.0.1:49374`). Targeted plain `GET /v1/status` probes
against the two host ports (no scan, no credentials attempted) returned
426 `client_update_required` (1,102 B, 21.9 ms, one probe) and 401
`unauthorized` (24 B, 4.2 ms, one probe) — app-facing handlers behind
protocol upgrade/auth, not the plain control endpoint. Their timings are
therefore **not** comparable to the Unix-socket numbers above and are
recorded here only as identification evidence.

## 3. Runtime cold-start proxy (not host cold start)

Method: 10 sequential runs per variant, timed in-process with python3
`time.perf_counter()` around `subprocess.run` of the pinned Bun 1.4.5 binary.
This measures **runtime process startup only** (page cache warm, device
under system-wide load — see §4), not host startup. Host cold start is
already documented in `docs/measured.md` (Lifecycle): `openbotctl restart
--bg` answer 31 ms; `Ligar` → control socket online **6–9 s cold, 1–3 s
warm** (models cached). Not re-measured here (would require restarting the
production host).

| Variant | Min | Median | p95 | Max | Mean |
|---|---|---|---|---|---|
| `bun --version` | 2.03 ms | **2.58 ms** | 3.10 ms | 3.29 ms | 2.59 ms |
| `bun -e ''` | 2.01 ms | **2.80 ms** | 6.97 ms | 9.99 ms | 3.51 ms |
| `bun <empty file>` | 6.74 ms | **8.25 ms** | — | 26.83 ms | — |

Caveats: `bun -e ''` prints the full help text (exit 0) — it still exercises
runtime init + parse, but is not an empty-script run. The empty-file variant
(a 0-byte `/tmp/opencode/empty.js`) is the cleanest empty-script proxy.
Raw series (ms): `--version` 2.03, 3.29, 2.67, 2.52, 2.86, 2.84, 2.35, 2.29,
2.65, 2.37 · `-e ''` 9.99, 3.02, 3.28, 2.92, 2.69, 2.67, 2.69, 3.15, 2.67,
2.01 · empty file 26.83, 9.11, 8.29, 8.16, 8.54, 8.21, 6.74, 8.82, 6.97, 7.34
(first run of each series is the warm-up outlier).

## 4. Device state during measurements

Snapshot at 2026-12-08T23:44:54-03:00 (values drifted slightly across the
23:44:31–23:44:54 window; ranges given where relevant):

| Signal | Value |
|---|---|
| Governor (all 3 policies) | **`sugov_ext`** (policy0 max 2.1 GHz, policy4 max 3.0 GHz, policy7 max 3.25 GHz; cur freq 1.9–3.25 GHz at sample) |
| CPU temp (`temp_c`) | 36.6–37.2 °C |
| Battery | 89 %, `Discharging` |
| RAM | 10,876 MB total; 76.0–80.3 % used (8,268–8,734 MB); swap used 4,505–4,744 MB |
| MemAvailable | 2.66 GB → 2.22 GB across the window (`/proc/meminfo`) |
| Load average | 16.27 / 15.79 / 15.42 (1/5/15 min) — **system-wide** Android load on 8 cores; host CPU itself was 0.0–0.1 % |

Raw metrics snapshot:

```json
{"ram_total_mb":"10876","ram_used_mb":"8734","ram_pct":"80.3",
 "swap_used_mb":"4744","load1":"16.27","cores":"8","temp_c":"37.2",
 "battery_pct":"89","charging":"Discharging","model":"2412DPC0AI",
 "kernel":"6.6.163-EronXCore-OSS-Kernel","rss_mb":"179","threads":"23",
 "cpu_pct":"0.0"}
```

## 5. What these numbers do NOT cover

- **No WebRTC/Signal path.** Only the local Unix control socket was timed.
  The remote (Signal → WebRTC → RPC) path — pairing, auth, streaming — is
  not represented; loopback probes (§2) already show the app-facing handlers
  sit behind upgrade/auth.
- **No ACP turn.** `agent_state` was empty and no ACP pair ran inside the
  host tree (§1). No agent turn was sent (read-only rule). Turn latency,
  streaming throughput and pair spawn cost are unmeasured here; the
  orphaned standalone Rodin on the device is context, not a measurement.
- **Idle-only host.** Host CPU 0.0–0.1 %; RSS in GC-settling range at
  ~7.6 ks uptime. Under-load RSS/threads/CPU will differ (cf. plateaus in
  `docs/measured.md`).
- **Runtime proxy ≠ host cold start.** §3 is process startup of the pinned
  Bun binary with warm page cache. Host online time (6–9 s cold / 1–3 s
  warm, `docs/measured.md`) includes module loading, model listing and the
  control socket coming up — a Zig candidate must be compared against
  those documented numbers, or measured with a sanctioned restart.
- **Chroot caveats.** All measurements were taken inside the Arch chroot on
  Android (same context as the production host). Fork/exec and page-cache
  behavior inside the chroot under Android's memory pressure (MemAvailable
  ~2.2–2.7 GB, ~4.5 GB swap used, load ~16 from the rest of the system)
  are part of the baseline environment — a replacement binary inherits
  them, but absolute numbers will move with device-wide load.
- **Single device, single evening window.** One POCO X7 Pro, one ~25 s
  measurement window. Treat medians/p95s as order-of-magnitude baseline,
  not statistical proof.
