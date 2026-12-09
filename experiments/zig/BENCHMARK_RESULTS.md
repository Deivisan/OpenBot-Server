# Benchmark results — Zig prototype (component level)

Measured on POCO X7 Pro (`rodin`), 2026-12-08 night, by the orchestrator.
Component-vs-component only (per `BENCHMARK_PLAN.md`): the prototype
implements lifecycle, HTTP status, unix control socket, JSON, subprocess
ACP probe, RPC dispatch skeleton and chunked transfer — **not** the full
host (no Team API surface, no SQLite, no Signal/WebRTC, no agent service).
No number below claims full-host equivalence.

## Conditions

- Governor `sugov_ext` (3 policies), temp ~37 °C at baseline capture,
  MemAvailable 3.5–3.7 GB during runs, sequential measurements, no parallel
  builds. Battery state recorded in `results/baseline-bun.md`.
- Zig host binary: `zig-out/bin/openbot-headlessd`, ReleaseSmall,
  **150,752 B** (Debug: 4,652,040 B), target native aarch64 (chroot musl
  path; see `ZIG_TOOLCHAIN.md`), `-mcpu` not applied in this build.

## Compile (on device, aarch64)

| Metric | Value | Notes |
|---|---|---|
| Clean project build (ReleaseSmall, warm global cache) | 16.9 s | `.zig-cache` deleted |
| Incremental (cache hit) | 63 ms | |
| `zig build test` (13 tests, uncached run) | 206 ms | per F6 log |

Ryzen 7 5700G compile time was **not measurable here** (no PC in this
environment) — do not extrapolate as a result; see DECISION.md §9.

## Runtime components

| Metric | Zig prototype | Bun host baseline (same device) | Notes |
|---|---|---|---|
| Binary | 150,752 B (ReleaseSmall) | bun runtime 107,405,304 B (runtime only, host code is TS) | different accounting: Zig embeds everything |
| Cold start to first OK response | 24 ms (`serve` → `/health`) | controller start → online 1–3 s warm (docs/measured.md) | proto starts 2 listeners only |
| Idle RSS (settled, seconds) | **2,036 kB**, 2 threads | 179–191 MiB @ ~7,600 s uptime (F5 baseline, pair exited); 417–473 MB plateaus earlier post-activity | proto has no services/DB; subset caveat dominates |
| Idle CPU | 0 ticks / 5 s | 0.0–0.1 % | both effectively zero |
| `GET /v1/status` latency (n=50 sequential) | TCP loopback: median **0.844 ms**, p95 1.281 ms, max 2.443 ms. Unix socket: median **0.397 ms**, p95 0.628 ms, max 1.094 ms | Unix control socket: median 0.954 ms, p95 2.497 ms, max 5.364 ms (n=50) | same-device, same day; transports differ (see baseline limits) |
| Shutdown (SIGTERM → exit) | 136 ms, socket file removed | controller stop ~1 s (docs) | proto has no child to reap beyond probe |
| ACP probe (`cat` child, JSON-RPC round-trip) | OK, child reaped, exit 0 | — | component only |
| ACP probe stretch (real Rodin shim `initialize`) | OK first try, 0.37 s | production path daily | one-shot, not a turn benchmark |

Rust figures (historical, **different machine/context — docs only**):
idle host ~14 MB class and ~11 MB aarch64 binary per repo records
(`docs/measured.md`, AGENTS.md); not re-measured here and the Rust host
is archived. Treat as orientation, not comparison.

## Interpretation

- The Zig prototype's **startup, idle RSS and status latency are in a
  different class from the Bun runtime** (150 KB vs 102 MiB binary,
  ~2 MB vs ~180–470 MB RSS) — but this compares a 2-listener skeleton
  against a full host. The honest claim is component-level: the
  lifecycle/HTTP/unix/JSON/subprocess layer is cheap in Zig, with
  headroom of roughly two orders of magnitude before services fill it.
- Status latency: Zig unix (0.40 ms median) beats Bun control socket
  (0.95 ms) on same device/day; TCP loopback Zig (0.84 ms) also beats
  the Bun unix number, which no native stack should lose on transport
  alone — the Bun cost is interpreter/dispatch overhead per request.
- **Not measured (named, not forgotten)**: WebRTC/Signal end-to-end,
  SQLite open/compat, concurrent load (only sequential curls),
  throughput of chunked transfer beyond functional 1 MiB test,
  long-run soak/leak behaviour, TURN/NAT, push latency (#25).

Raw series: `results/baseline-bun.md` (Bun), shell transcripts in
orchestrator log (Zig latencies above are n=50 curl loops).
