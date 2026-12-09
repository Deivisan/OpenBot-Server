# DECISION — Zig for the OpenBot headless host

Evidence base: `BASELINE.md`, `ZIG_TOOLCHAIN.md`, `UPSTREAM_AND_REPOS_AUDIT.md`,
`MIGRATION_SCOPE.md`, `ARCHITECTURE.md`, `DEPENDENCIES.md`, `BENCHMARK_PLAN.md`,
`BENCHMARK_RESULTS.md`, `AGENT_CAPABILITY.md`, prototype in `src/`.
Labels: **[FACT]** verified in code/measured · **[EST]** estimate ·
**[UNTESTED]** not yet exercised. Answers follow study §13 order.

## Recommendation (up front)

**Do not migrate. Keep Bun as the shipped host; let the in-flight Go
migration be the native successor candidate. Archive this Zig spike as
feasibility evidence.**

Zig is proven viable for the host's control/HTTP/JSON/subprocess layer
at radically smaller size/RSS than Bun, but the decisive subsystem —
WebRTC (ICE/DTLS/SRTP/SCTP) — has no stdlib answer and would arrive as
vendored C (libdatachannel + mbedTLS), while Go already has the same
problem solved with pion and P2 components landed. Zig's remaining edge
over Go (binary size, idle RSS) is real but component-measured only,
and does not pay for a second full parity re-implementation plus
pre-1.0 ecosystem churn. Revisit trigger: the libdatachannel spike
(feasibility gate in `BENCHMARK_PLAN.md`) passing, or Go missing its
size/RSS targets on device.

## §13 answers

1. **What actually needs porting?** [FACT] The P0 core in
   `MIGRATION_SCOPE.md`: lifecycle, control socket, config/logs,
   ACP supervisor+client, Signal client, auth (existing encrypted
   session restore, register/ticket, JWT ES256/JWKS, Ed25519 identity),
   WebRTC host bridge, Team API core, events core, files core, chat
   core, and SQLite persistence **byte-compatible with the current
   `openbot.db`** (breaking it logs the device out / re-identifies it).
   Parity (P1) is the wave2 surface: routines, push, voice, vault,
   connectors, skills, extras.
2. **How much can be pure-Zig?** [FACT/EST] All first-party domain and
   protocol code — lifecycle, HTTP, unix socket, JSON, ACP client,
   RPC/events, Signal framing, WS client (~250–450 lines own code) —
   is written in Zig (prototype proves the layer). By linked bytes,
   ~45–65% would be external C/C++ (SQLite amalgamation, libdatachannel
   + libjuice/usrsctp, mbedTLS) [EST, pre-spike, from DEPENDENCIES.md].
   "100% Zig" honestly means 100% of first-party code, not 100% of bytes.
3. **Native deps that remain?** [FACT] SQLite amalgamation (pinned by
   hash), libdatachannel (`NO_MEDIA=1 NO_WEBSOCKET=1`) with vendored
   libjuice/usrsctp, mbedTLS 4.1.2 LTS static for DTLS. All static,
   musl-target linkable in principle [UNTESTED on device].
4. **WebRTC in Zig viable for production Android today?** [UNTESTED]
   std has HTTP/WS-server/TLS-client but **no DTLS and no WebRTC**
   [FACT, verified in 0.17.1 headers]. The libdatachannel route is
   plausible on paper; until the echo/`nm` spike runs, production
   viability is **unproven**. This is the single largest risk item.
5. **Cost of replacing Rust with Zig?** [EST] Rust already contains a
   complete blueprint implementation (archived, gates historically
   green, 82 capabilities). A Zig port re-pays P0 from scratch —
   person-months scale for one developer [EST] — plus P1 parity at
   "muito alto" effort (`MIGRATION_SCOPE.md`), in exchange for
   ecosystem maturity Go/Rust already have. The Rust code remains
   readable as spec regardless.
6. **Measurable advantage over current Rust?** [FACT, component-level]
   Prototype: 150,752 B binary, 2,036 kB idle RSS, 24 ms cold start to
   `/health`, 136 ms shutdown — vs Rust historical ~11 MB binary /
   ~14 MB idle / ~1 s start (docs, different context). The prototype
   is a skeleton (no services), so this proves headroom, not a
   full-host delta. [UNTESTED at parity]
7. **Does the economy vs Bun still matter?** [FACT] Yes, and it is
   large: Bun pinned runtime alone is 102.4 MiB; settled host RSS
   measured 179–473 MB depending on settling/activity. Any native
   host (Rust/Go/Zig) captures most of that economy; Zig's extra edge
   over Go would be size/RSS/startup class, not kind.
8. **Correct CPU/target for POCO X7 Pro?** [FACT] `zig targets` lists
   `cortex_a725` (underscore; hyphen rejected) matching the device's
   Cortex-A725. Deployment inside the Arch chroot ⇒
   `aarch64-linux-musl` static is the proven path (ran on device);
   `-OReleaseSmall -mcpu=cortex_a725` measured 134,464 B on hello.
   Bare-Android Bionic-dynamic remains a different, unproven target.
9. **Build time/memory on Ryzen 7 5700G?** [UNTESTED] Not measurable
   in this environment (development here is the phone itself).
   On-device clean build of the prototype: 16.9 s, incremental 63 ms.
   PC numbers must be measured before any adoption decision.
10. **Can AI agents develop Zig autonomously enough?** [FACT, single
    profile] Prototype tasks: 0/6 first-compile successes in the main
    binary, converged at fix cycle 2, 13/13 tests leak-free under
    `std.testing.allocator`, zero human intervention.
    Classification (AGENT_CAPABILITY.md): prototyping **fully
    capable**, maintenance **capable with supervision**, production
    **limited** — worst surprise: 0.17.1 removed the classic
    `std.posix.socket`/`std.process.Child` surface (std.Io migration),
    forcing raw FFI in `src/capi.zig`.
11. **Where is specialized human review required?** [FACT/EST]
    Crypto/TLS integration (DTLS choices, cert validation), SQLite
    format/migration compatibility against user databases, WebRTC
    stack integration and its C dependencies, raw FFI (`capi.zig`)
    memory safety, and protocol edge cases (UTF-16 wire limits,
    auth-failure peer isolation) inherited from hard device lessons.
12. **Long-term maintenance risk?** [FACT/EST] Zig is pre-1.0: 0.16→0.17
    already broke the networking/process surface the prototype first
    reached for. Ecosystem for WebRTC/SQLite/TLS-server on Zig is
    thin; the plan depends on one C WebRTC library's longevity.
    Rust/Go ecosystems (webrtc-rs/pion, rusqlite/modernc) are deeper.
13. **Recommendation: Zig, Rust, or hybrid?** **Neither migrate nor
    revive Rust: keep Bun shipped, keep Go as the native successor in
    progress.** Rust stays the archived blueprint/spec. Zig stays
    archived on `ideias-zig` as measured feasibility evidence.
    Hybrid (Zig sidecar for control plane only) was assessed and is
    **not recommended now**: it adds a second toolchain/language to
    operate for a component Go already covers in its daemon design.
    Revisit Zig only if (a) the libdatachannel spike passes its
    feasibility gate, or (b) Go misses size/RSS targets on device —
    then re-run component benchmarks at parity scope before deciding.

## Fact / estimate / untested ledger

- **Facts:** toolchain 0.17.1 + checksum; `cortex_a725` acceptance;
  musl static runs in chroot; std surface (no WS client, no DTLS,
  TLS client only); prototype runs (HTTP/unix/JSON/RPC/chunks/ACP
  probe incl. real Rodin initialize 0.37 s); sizes/latencies/RSS in
  BENCHMARK_RESULTS.md; Bun baseline same-device (0.95 ms median
  control socket, 179–473 MB settled RSS band).
- **Estimates:** C-byte share 45–65%; P0/P1 effort classes person-scale;
  Ryzen build times; Go size/RSS expectations.
- **Untested:** libdatachannel spike (echo, NO_MEDIA `nm` gate,
  mbedTLS handshake vs real app), SQLite byte-compat opening the real
  `openbot.db`, Signal WS against the real relay, concurrent/soak
  behaviour, bare-Android (Bionic dynamic) execution, PC compile times.
