# Zig headless host — dependencies (feasibility study, front F4)

> Evidence date: **2026-12-08**. Every external fact below was fetched that
> date; URLs are the source, not memory. Claims I could not verify from a
> fetched page are marked **[unverified]**. Size figures are *estimates*
> (order-of-magnitude, pre-spike) unless marked measured — no Zig binary
> exists in this study yet, and a sibling front owns toolchain installs, so
> nothing here was built by F4.
>
> Target reminder: the deployment is **not** Android/Bionic. The host runs
> inside the Arch Linux ARM chroot (glibc, system libraries, `/usr/local/bin`
> controller) as user `openbot`. Every "Android" note below therefore means
> "aarch64 Linux in that chroot", happy to be corrected by the toolchain
> front's `zig targets` output. [unverified until that front reports]

## 1. Summary table

| # | Dependency | Lang | Licence | Latest release found (2026-12-08) | Role in Scenario A stack |
|---|---|---|---|---|---|
| D1 | Zig std (`std.json`, `std.http.*`, `std.crypto.*`, `std.Io`) | Zig (own toolchain) | MIT (Zig) | **0.17.1, 2026-11-02** [ziglang.org/download] | JSON, HTTP, hashes/signatures, WS server-side upgrade (unused: we are a WS *client*) |
| D2 | SQLite amalgamation (`sqlite3.c/.h`) | C | Public domain | 3.54.1 listed 2026-10-16; 3.55.0 exists 2026-12-08 [sqlite.org] | §1.4 persistence — **mandatory, format-compat** |
| D3 | libdatachannel (C API, `NO_MEDIA`, `NO_WEBSOCKET`) | C++ (C bindings) | MPL-2.0 (since 0.18) | **0.25.0, 2025-11-29** [GitHub releases] | WebRTC peer: SDP, ICE (via D4), DTLS (via D6/D7), SCTP (via D5) |
| D4 | libjuice (submodule or system) | C | BSD-2-Clause [unverified — confirm in-tree] | bundled 1.7.x in libdatachannel 0.24.x-0.25.0 [web] | ICE/STUN/TURN agent |
| D5 | usrsctp (submodule) | C | BSD-3-Clause | rolling submodule ("Update usrsctp" in 0.24.8) [web] | SCTP for DataChannels (RFC 8831) |
| D6 | mbedTLS 4.1 LTS (alt: 3.6.8 LTS) | C | Apache-2.0 **or** GPL-2.0-or-later (dual) | **4.3.0 / 4.1.2 / 3.6.8, all 2026-11-16** [GitHub releases] | DTLS + TLS backend for D3 (recommended) |
| D7 | OpenSSL (system in chroot, or vendored) | C | Apache-2.0 (since 3.0) | 4.1.1 (x86_64 pkg 2026-12-01); Arch ARM aarch64 pkg 3.6.5-1 listed [web] | Alternative D3 backend — **not** recommended primary (§3.4) |
| D8 | wolfSSL | C | GPL-3.0 (open source) / commercial | **5.9.4, 2026-09-25** [wolfssl.com/download] | Rejected for primary stack (§3.5) |
| D9 | libsrtp (cisco/libsrtp) | C | BSD-3-Clause | 2.8.0 (bundled target in libdatachannel 0.24.3+) [web] | **Dropped** with `NO_MEDIA=1` — datachannel-only host [unverified in spike] |
| D10 | karlseguin/websocket.zig | Zig | **MIT** | tracks Zig 0.17.0 (branch per version) [GitHub, fetched 2026-12-08] | Optional WS client; own `ws_client.zig` preferred (§3.6) |
| D11 | zlib | C | zlib licence | 1.3.x line; site copyright 1995-2026 [zlib.net] | **Not in P0 stack** — see §3.7 (files path needs SHA-256, not compression) |
| D12 | GnuTLS | C | LGPL-2.1+ [unverified] | (not fetched — not a candidate) | Third libdatachannel backend; not evaluated, listed for completeness |

## 2. Per-dependency notes

### 2.1 Zig std — what exists, what doesn't [web 2026-12-08]

- Latest stable **0.17.1 (2026-11-02)**; 0.18.0-dev builds exist
  (2026-12-04). The study must pin one and record `zig version` from the
  *installed* toolchain — F4 did not run it. Source:
  <https://ziglang.org/download/> (fetched 2026-12-08).
- **HTTP client + WebSocket:** `std.http.Client` has **no WebSocket
  support** — a WS client must hand-roll the upgrade handshake and framing
  over its own (TLS) stream. Source: Zig Guide Live, "Zig WebSocket
  Client" (verified against 0.18.0-dev.1180, updated 2026-10-26):
  <https://www.ziglang.in/learn/networking/websocket-client/> and the
  handshake page <https://www.ziglang.in/learn/networking/websocket-handshake>
  (both fetched via search 2026-12-08). Server side is different:
  `std.http.Server` **does** have WS upgrade (`upgradeRequested()` /
  `respondWebSocket()`) in current std [web: ziglang.in websocket-server
  page; `lib/std/http/Server.zig` on GitHub master]. We are a WS *client*
  (Signal), so server-side WS does not help us. **[unverified]** against
  the exact pinned stdlib source — sibling front to confirm by grepping
  the installed `lib/std/http/Client.zig`.
- **TLS client:** community libraries on std report *"Zig only supports
  TLS 1.3"* for `std.crypto.tls` (karlseguin/websocket.zig README, fetched
  2026-12-08: <https://github.com/karlseguin/websocket.zig> — "Only TLS 1.3
  is supported… If no `ca_bundle` is provided, the library will create a
  default bundle per connection", and its perf note recommending a managed
  `std.crypto.Certificate.Bundle`). Other 2026 sources describe std TLS
  1.2+1.3 *client* work in flight/refined across 0.16→0.17 [web,
  conflicting]. Resolution: **[unverified]** — the prototype must probe
  the pinned stdlib (`std.crypto.tls.Client` options, `std.http.Client`
  TLS verification behaviour, rescan cost) before trusting std TLS for
  Signal `wss://` or account HTTPS. Design consequence: keep the TLS
  stream behind our own `ws_client`/account interface so mbedTLS (§2.4)
  can replace std TLS without touching protocol code.
- **JSON:** std.json (typed `parseFromSlice` + dynamic `Value` + streaming
  scanner/stringify). Team-protocol payloads: JSON frames ≤2 MiB, deeply
  nested snapshots (conversation snapshots with messages/attachments),
  numbers that must survive round-trip (sequences, byte counts up to
  250 MiB — fits in f64 integer precision exactly, but prefer integer
  parsing paths where the schema is known), and **UTF-16 length semantics**
  on string limits (§1.5 architecture — std.json gives UTF-8 strings;
  UTF-16-unit counting is our code on top). Caveats: (a) dynamic `Value`
  materialises the whole 2 MiB frame — fine, but streaming ACP output
  should use the scanner/`parseFromTokenSource` path, not whole-buffer
  parse per chunk; (b) duplicate-key and trailing-data strictness must
  match the TS decoders' behaviour on malformed frames — pin with fixture
  tests from the fork's contract validators; (c) output nesting limits
  exist in stringify (256 in recent std [web: GitHub std/json/stringify.zig
  snippet]) — real snapshots are far shallower, but error paths must map
  `error.WouldBlock`/depth errors to protocol `400`-style errors, not
  crash. (d) Key order: TS objects preserve insertion order and the app's
  projection is order-insensitive for objects it parses — but signature
  inputs (auth frames) must be byte-exact constructions, never
  re-serialised maps. Build those frames by template.
- **Crypto primitives:** SHA-256 (`std.crypto.hash.sha2.Sha256`) for file
  frames, Ed25519 (`std.crypto.sign.Ed25519`) / X25519 / ECDSA P-256 for
  peer auth + ticket binding — present in std [unverified per-version;
  probe in spike]. No DTLS in std (no page found claiming one [web
  2026-12-08, negative search]).

### 2.2 SQLite amalgamation

- Single-file C (`sqlite3.c` + `sqlite3.h`, ~2.85 MiB zip for 3.54.1
  [sqlite.org/download, fetched 2026-12-08]); public domain
  (<https://www.sqlite.org/copyright.html>, page updated 2026-01-12).
  Latest listed 3.54.1 (2026-10-16); 3.55.0 also reported 2026-12-08
  [web] — pin one, record its SHA3-256 from the download page, vendor it.
- **Zig integration:** compile `sqlite3.c` as a C translation unit in
  `build.zig` (`addCSourceFile`), and get declarations via the build
  system's translate-C step
  (`b.addTranslateC(.{ .root_source_file = b.path("vendor/sqlite3.h") })`),
  imported as a named module — `@cImport` no longer exists in current Zig
  [web: ziglang.in "SQLite From Zig" recipe + "Zig translate-c" page,
  fetched 2026-12-08]. Wrap the C API in a thin own-Zig layer
  (prepare/bind/step/column, transactions, `busy_timeout=5000`, WAL).
  Community Zig wrappers exist (vrischmann/zig-sqlite,
  der-teufel-programming/zqlite.zig [web]) but a ~200-line own wrapper
  over the amalgamation removes a supply-chain variable; decide in spike,
  either way **the amalgamation version is pinned by hash**.
- **Build notes (chroot):** compile with
  `-DSQLITE_THREADSAFE=1 -DSQLITE_ENABLE_FTS5` (message search uses FTS —
  confirm exact compile options the Bun `node:sqlite` build uses
  [unverified]) `-DSQLITE_DEFAULT_WAL_SYNCHRONOUS=NORMAL`? — match Bun's
  pragma behaviour by test, not by assumption: Bun sets
  `journal_mode=WAL` + `busy_timeout=5000` at open [code]; synchronous
  level is whatever the library default is there. Differential test:
  same DB file, Bun writes, Zig reads/writes, Bun reads — the round-trip
  in `ARCHITECTURE.md` §7.5 is the gate.
- **Size/RSS estimate [unverified]:** ~0.6-1.0 MiB stripped code in the
  binary; page cache is the RSS-relevant part, bounded by
  `PRAGMA cache_size` (set explicitly, e.g. −2000 KiB, and measure).
- **Risk:** low (format stability is SQLite's core promise; the risk is
  *our* migration-SQL fidelity, not the library).

### 2.3 libdatachannel (+ libjuice/usrsctp/plog submodules)

- C++17 library with C bindings; MPL-2.0 since 0.18
  (<https://github.com/paullouisageneau/libdatachannel>, fetched
  2026-12-08). Latest release **0.25.0 (2025-11-29)**; 0.24.9 (2025-11-29)
  immediately before [GitHub releases page, fetched 2026-12-08:
  <https://github.com/paullouisageneau/libdatachannel/releases>].
  Very active through Nov 2025 (0.24.1→0.25.0 in ~10 months) — healthy
  maintenance, single core maintainer + contributors.
- Android is a listed platform (README); build is CMake
  (`USE_MBEDTLS` / `USE_GNUTLS` select backend, default OpenSSL;
  `USE_NICE` swaps libjuice→libnice, default libjuice submodule;
  `PREFER_SYSTEM_LIB` + per-dep `USE_SYSTEM_*` flags; **`NO_MEDIA=1`**
  drops media transport (and libsrtp), **`NO_WEBSOCKET=1`** drops its WS
  stack) [BUILDING.md, fetched 2026-12-08:
  <https://github.com/paullouisageneau/libdatachannel/blob/master/BUILDING.md>].
  0.25.0 changelog includes "Add support for mbedTLS 4.1, use PSA Crypto
  API" [web] — the mbedTLS-4 path is current, not legacy.
- **Zig integration options (spike decides):** (a) prebuild static archives
  with CMake (cross toolchain file for `aarch64-linux-gnu`/musl as the
  toolchain front dictates), link from `build.zig`, translate-C the
  `rtc.h` C API; (b) compile the C++ sources directly from `build.zig`
  (file list is large; CMake `NO_MEDIA` pruning is easier to trust).
  Either way callbacks arrive on library threads: copy-and-queue (§3
  architecture). `rtcSetThreadPoolSize` exists (0.24.1+) — cap library
  threads to keep idle thread count/RSS honest in benchmarks.
- **Size estimate [unverified]:** NO_MEDIA+NO_WEBSOCKET build with mbedTLS
  static: order 1.5-3 MiB of the final stripped binary; with system
  OpenSSL dynamic: library-proper ~1 MiB + shared OpenSSL accounted to
  the chroot, not the binary. The spike must report `size`-tool sections
  per archive so this stops being an estimate.
- **Licence care:** MPL-2.0 is file-level copyleft — keep libdatachannel
  sources unmodified in `vendor/`, our Zig glue in separate files; this
  satisfies MPL notice requirements alongside the MIT product licence.
  Submodule licences (usrsctp BSD-3, plog, libjuice) to be recorded
  verbatim from `vendor/` at pin time.
- **Risk:** medium — the main unknowns are build-system friction
  (CMake→Zig) and callback/lifetime discipline, not protocol maturity
  (browser interop is the project's headline claim).

### 2.4 mbedTLS (recommended TLS/DTLS backend)

- Dual licence **Apache-2.0 or GPL-2.0+-or-later**; ship under Apache-2.0
  (SPDX `Apache-2.0`). Latest found: **4.3.0, 4.1.2 (LTS), 3.6.8 (LTS) —
  all 2026-11-16** [GitHub releases, fetched 2026-12-08:
  <https://github.com/Mbed-TLS/mbedtls/releases>]. Support windows stated
  there: 3.6.x ends 2027-03-28; 4.1.x LTS supported ≥2029-03. Features:
  TLS 1.2 + 1.3 (experimental per comparison tables), **DTLS 1.2** (no
  DTLS 1.3) [web: Wikipedia "Comparison of TLS implementations", fetched
  2026-12-08] — DTLS 1.2 is what browser/app peers negotiate.
- 4.x split: TF-PSA-Crypto is a required subtree/submodule ("can only be
  built with this included version TF-PSA-Crypto" — 4.1.0 release notes
  [web]). Pin the release tarball (checksummed), not a git submodule
  float. libdatachannel 0.25.0 supports mbedTLS 4.1 via PSA [web] — but a
  4.3.0 pairing is **[unverified]**; spike picks 4.1.2 LTS vs 4.3.0.
- **Chroot build:** pure C, static-link cleanly into a Zig binary
  (it is already the libdatachannel backend, so one build serves DTLS
  *and* can serve `wss://`/HTTPS if the std-TLS probe (§2.1) fails).
  Config: trim to TLS1.2/1.3 client+server(DTLS), ECDHE, AES-GCM/
  ChaCha20-Poly1305, X25519/P-256, Ed25519 — disable CBC legacy suites
  the peers don't need [unverified suite list; derive from a captured
  app↔Bun handshake, don't guess].
- **Size estimate [unverified]:** ~0.3-0.6 MiB stripped static in our
  config. **Risk:** low-medium (API churn 3.6→4.x is the known hazard;
  pinning + LTS choice contains it).

### 2.5 OpenSSL (alternative backend — not primary)

- Apache-2.0 [openssl.org/license, web 2026-12-08]. **4.1.1** is current
  upstream (x86_64 Arch pkg 4.1.1-1 dated 2026-12-01 [web]); Arch Linux
  **ARM** aarch64 listing found: `openssl 3.6.5-1` (installed ~14 MiB,
  provides `libssl.so=4-64`/`libcrypto.so=4-64`) and a compat
  `openssl-3 3.5.9-2` [web: archlinuxarm.org/packages/aarch64/openssl,
  fetched 2026-12-08]. *Which of these the device chroot actually has is
  **[unverified]*** — check on device (`pacman -Q openssl`, `ldconfig -p`)
  before any dynamic-link design.
- Options: (a) **dynamic vs system** — smallest binary, but a pacman
  upgrade in the chroot can change the ABI beneath a running fleet; the
  module's Arch is user-managed, so this couples host survival to chroot
  hygiene. (b) **vendored static** — reproducible, but +size (several MiB
  even trimmed), and *we* own OpenSSL security updates forever.
- libdatachannel's OpenSSL backend is its default and most-exercised path,
  and OpenSSL 4.0→4.1 deprecation churn already generated fix commits in
  0.24.3-0.25.0 [web]. DTLS 1.3 exists in OpenSSL 4.1 [web: openssl-library
  blog 2026-09-09] — irrelevant: our peers negotiate DTLS 1.2.
- Verdict: keep as **fallback backend** if the mbedTLS-4 pairing fails in
  the spike. Do not dynamic-link in the study.

### 2.6 wolfSSL (rejected for primary)

- Small/fast embedded TLS, TLS 1.3 + DTLS 1.3 support claimed
  [wolfssl.com, fetched 2026-12-08]. Latest **5.9.4 (2026-09-25)**
  [<https://www.wolfssl.com/download/>]. Licence: **GPLv3** open source
  (5.8.2 release notes: "wolfSSL is now GPLv3 instead of GPLv2") or
  commercial [web: GitHub releases]. Our product is MIT-licensed
  (`LICENSE`, repo root) — GPLv3 linking would copyleft the combined
  work and force a commercial licence conversation. Additionally
  libdatachannel has **no wolfSSL backend** (OpenSSL/GnuTLS/MbedTLS only
  [web]), so wolfSSL would mean hand-writing DTLS glue — all downside,
  no upside for this stack. Rejected; revisit only under A3 (which is
  rejected anyway).

### 2.7 WebSocket client options

| Option | Lang/Licence | Zig version fit | Notes |
|---|---|---|---|
| `std.http.Client` | Zig std | 0.17.1 | **No WS client support** (§2.1). Server-side upgrade exists but unused. |
| karlseguin/websocket.zig | Zig, **MIT** | tracks 0.17.0 [web] | Full client+server, Autobahn-tested upstream claim; client TLS is std-TLS-1.3-only with per-connection CA rescan unless managed (README perf notes [web, fetched 2026-12-08]). Threading: read-loop thread + handler callbacks — fits our copy-and-queue rule. ~530 stars, actively version-tracking [web]. |
| libdatachannel WebSocket | C++, MPL-2.0 | — | Available if D3 built without `NO_WEBSOCKET`; couples Signal to the WebRTC library and forfeits the size saving. Fallback only. |
| **Own `ws_client.zig`** (recommended) | Zig (ours) | pinned std | RFC6455 client is small: upgrade handshake + Sec-WebSocket-Accept check (SHA-1+base64, std has both), masked client frames, fragmentation reassembly, ping→pong between fragments, close handshake with codes (1008 rate-limit hold and 4000 terminal semantics are *ours* to preserve, §1.7). Estimate 250-450 lines + tests against a fake Signal (§ benchmark plan). Keeps TLS behind our interface (§2.1). |

Recommendation: own client for the host; websocket.zig as the benchmark
oracle for WS component cost (build both in the spike, measure, keep the
better-fitting — licence allows either).

### 2.8 zlib — not needed where the brief assumed

File transfer (§1.5) needs **SHA-256 + chunking**, both std/own code; no
compression is on the wire. zlib's plausible uses are all P1/OUT for this
study: `agent-import` zip staging, skill installs from zip, ops-scribe/
voice payloads. If P1 needs zip: prefer Zig std decompressors first;
zlib (1.3.x, zlib licence [zlib.net, web 2026-12-08]) or minizip-ng
[unverified maturity] only on measured need. **Not in the P0 link.**

### 2.9 libsrtp / usrsctp (submodule detail)

- libsrtp 2.8.0 (BSD-3-Clause, cisco/libsrtp [web 2026-12-08]): only
  needed with media tracks. Our host is datachannel-only and the bridge
  *refuses* the browser-egress channel today [code] — `NO_MEDIA=1`
  should compile libsrtp out. **[unverified]** that NO_MEDIA fully
  excludes it and that no DTLS-SRTP export path is required for
  datachannel-only WebRTC — spike must confirm by symbol inspection
  (`nm` on the archive: no `srtp_*` symbols in the host binary).
- usrsctp (BSD-3-Clause [web]): SCTP userland stack, kept as the
  libdatachannel submodule (pin the submodule commit libdatachannel
  0.25.0 vendors). No separate maintenance burden beyond the pin.

## 3. Recommended Scenario-A stack (pin list for the spike)

```
Zig 0.17.1 (pin exact toolchain hash per toolchain front) ── own code: everything in src/
├─ SQLite amalgamation 3.54.1 (pinned SHA3-256)            [C, public domain]     vendor/
├─ libdatachannel 0.25.0  NO_MEDIA=1 NO_WEBSOCKET=1         [C++, MPL-2.0]        vendor/
│   ├─ libjuice (vendored commit)                          [C, BSD-2]            vendor/
│   ├─ usrsctp (vendored commit)                           [C, BSD-3]            vendor/
│   └─ mbedTLS 4.1.2 LTS (tarball, Apache-2.0)             [C]                   vendor/
├─ own ws_client.zig over std TLS (mbedTLS fallback behind same interface)
└─ std.json / std.http server (loopback adapter) / std.crypto (SHA-256, Ed25519)
```

Single static-ish aarch64 binary for the chroot (glibc target per
toolchain front; fully static musl only if the front proves the chroot
runs it happily — the rest of the chroot is glibc, so glibc-targeted
dynamic-libc or static-everything-except-libc are the realistic shapes
[unverified until spike]).

## 4. "What percentage is own Zig code?" (study §6 definitions)

Study §6 defines Scenario A as: *all domain/host/protocol/integration
code written in Zig; external libraries (incl. C/C++) allowed when
justified; no reimplementing crypto/complex protocols for purity.* By
that definition, three honest percentages (estimates until the spike
reports `size` sections — **[unverified]** numbers):

| Metric | Scenario A estimate | Basis |
|---|---|---|
| **First-party authored code** | **100% Zig** by construction | Everything under `src/` is ours; `vendor/` is unmodified upstream pinned by hash. |
| **Linked binary bytes** (stripped .text+.rodata attribution) | ~35-55% own Zig, ~45-65% external C/C++ | SQLite ~0.6-1.0 MiB + mbedTLS ~0.3-0.6 MiB + libdatachannel/juice/usrsctp ~0.8-1.6 MiB vs own Zig (router, ACP, stores, protocol state machines — the *bulk of the logic*) ~1-2 MiB. Wide range pending spike `size` output. |
| **Runtime components by count** | 5 external libraries vs ~15 own modules | SQLite, mbedTLS, libdatachannel, libjuice, usrsctp(+plog header) — all confined behind §3's interfaces (`sqlite.zig`, `webrtc.zig`, TLS stream). |

And the sentence that must accompany any "% Zig" claim in the decision
doc: *"100% of first-party code is Zig; the linked binary carries three
vendored C/C++ libraries (SQLite, libdatachannel stack, mbedTLS) totalling
roughly half its bytes, each behind a narrow own-Zig interface, each
pinned by hash, each replaceable without touching protocol code."*
Scenario B (§4 architecture) would push first-party share to ~100% of
bytes too — by reimplementing SQLite-format and WebRTC in Zig, at the
costs tabled there. That trade is the decision, stated plainly.
