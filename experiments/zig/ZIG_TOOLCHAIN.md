# ZIG_TOOLCHAIN — version, targets and stdlib evidence (front F1)

Recorded 2026-12-08 (device local time, UTC-03:00) on the device identified
in `BASELINE.md`. Every command below was run with the installed tool and its
output recorded verbatim (truncated only where noted). Nothing here relies on
memory of other Zig versions. All probes were tiny, sequential (`-j1`), in
`/tmp/opencode/zigprobe` — no files were added to the repository by the probes.

## 1. Latest stable version and install

Source of truth for "latest stable": <https://ziglang.org/download/> fetched
2026-12-08. The page's "Latest Stable Version" section reads:

```
Latest Stable Version (0.17.1)
- 2026-11-02
- Release Notes: https://ziglang.org/download/0.17.0/release-notes.html
- Linux / aarch64: zig-aarch64-linux-0.17.1.tar.xz (51MiB)
```

The bleeding-edge build listed on the same page (`0.18.0-dev.1452+1261d08ff`,
2026-12-04) was **not** used: the study requires the latest *stable*.

### 1.1 Artifact and checksum verification

Published checksum from <https://ziglang.org/download/index.json>, entry
`0.17.1` → `aarch64-linux`: `shasum = a1546d5646eb184437918d6635ca6b762a0e889eac09cef720ee7a1ed3fe7795`, `size = 52977364`.

```sh
curl -fL -o /tmp/opencode/zig-dl/zig-aarch64-linux-0.17.1.tar.xz \
  https://ziglang.org/download/0.17.1/zig-aarch64-linux-0.17.1.tar.xz
$ ls -l /tmp/opencode/zig-dl/zig-aarch64-linux-0.17.1.tar.xz
-rw------- 1 root root 52977364 Dec  8 23:42 zig-aarch64-linux-0.17.1.tar.xz
$ sha256sum /tmp/opencode/zig-dl/zig-aarch64-linux-0.17.1.tar.xz
a1546d5646eb184437918d6635ca6b762a0e889eac09cef720ee7a1ed3fe7795  zig-aarch64-linux-0.17.1.tar.xz
```

Size and SHA-256 match the published values exactly.

### 1.2 Install

```sh
mkdir -p ~/.local/zig-0.17.1
tar -xJf /tmp/opencode/zig-dl/zig-aarch64-linux-0.17.1.tar.xz \
    -C ~/.local/zig-0.17.1 --strip-components=1
ln -sfn ~/.local/zig-0.17.1/zig ~/.local/bin/zig
$ which zig && zig version
/home/deivi/.local/bin/zig
0.17.1
```

Install path: `~/.local/zig-0.17.1/` (`HOME=/home/deivi`), symlink
`~/.local/bin/zig -> /home/deivi/.local/zig-0.17.1/zig`.

Pre-existing system Zig (context, not used for probes): `/usr/bin/zig` is
`0.16.0`. It remains installed; `~/.local/bin` precedes `/usr/bin` in `PATH`
(see `BASELINE.md` §4.1), and every probe below ran `0.17.1` via the symlink.
The two versions must not be mixed: `/usr/bin/zig version` → `0.16.0`,
`zig version` → `0.17.1`.

## 2. What the real tool reports: `zig targets`

`zig targets` on 0.17.1 prints a Zig struct literal (not JSON triples). The
relevant sections, verbatim excerpts:

- `.arch` includes `"aarch64"`; `.os` includes `"linux"`; `.abi` includes
  `"android"`, `"androideabi"` and `"musl"`.
- `.libc` list contains (line numbers from the printed output):

  ```
  "aarch64-linux-gnu",
  "aarch64-linux-musl",
  ```

  and **no** `aarch64-linux-android` entry: `zig targets | grep -c aarch64-linux-android` → `0`; the only `android` hits in the whole output are the two `.abi` names above. (Absence from the `.libc` list
  does not mean the target is rejected — see the empirical compile in §4.)
- Native triple of this machine, as printed:

  ```
  .triple = "aarch64-linux.6.6.163...6.6.163-gnu.2.43",
  ```

- `.cpus.aarch64` contains a `.cortex_a725` model entry (underscore
  spelling), with this feature set:

  ```
  .cortex_a725 = .{
      "alu_lsl_fast",
      "cmp_bcc_fusion",
      "enable_select_opt",
      "ete",
      "fp16fml",
      "fpac",
      "fuse_adrp_add",
      "fuse_aes",
      "fuse_csel",
      "fuse_cset",
      "mte",
      "perfmon",
      "predictable_select_expensive",
      "spe",
      "sve_bitperm",
      "use_postra_scheduler",
      "v9_2a",
  },
  ```

  (The same model also appears under `.cpus.aarch64_be`. Neighbours in the
  list include `.cortex_a720` and `.cortex_a720ae`.)

## 3. CPU-model discovery and the Cortex-A725 verdict

`zig build-exe --help` documents only `-mcpu [cpu]  Specify target CPU and
feature set`. The discovery command that actually works on 0.17.1 is
`-mcpu=list` passed to a compile:

```sh
$ zig build-exe hello.zig -mcpu=list -femit-bin=/dev/null
info: available CPUs for architecture 'aarch64':
 a64fx
 ampere1
 ...
 cortex_a720
 cortex_a720ae
 cortex_a725
 cortex_a73
 ...
```

Verdict — tested by compiling the probe in §4 (`hello.zig`, musl target):

| Spelling tried | Result |
|---|---|
| `-mcpu=cortex_a725` | **Accepted.** Compile exit 0; binary runs in the chroot, prints `hello zig`, exit 0. |
| `-mcpu=cortex-a725` | **Rejected**, exit 1. Output ends with the available-CPU list and `error: unknown CPU: 'cortex'` — the hyphenated tail is parsed as a feature suffix, so the CPU name seen by the tool is just `cortex`. No binary produced. |

**Exact accepted spelling: `cortex_a725`.** Hyphenated `cortex-a725` is not
available. This matches the device report (`lscpu`: `Model name: Cortex-A725`,
`BASELINE.md` §3.2) — F1 validated the tool's acceptance empirically rather
than assuming either spelling (study §9).

## 4. Empirical target test (key evidence)

Probe source (`/tmp/opencode/zigprobe/hello.zig`):

```zig
const std = @import("std");
pub fn main() void {
    std.debug.print("hello zig\n", .{});
}
```

Every build below: `zig build-exe hello.zig -j1 -target <triple> [-mcpu=…] [-O…] -femit-bin=<out>`, run inside the Arch chroot (`./<out>`). Sizes are `ls -l` bytes.

| # | Target triple (exact) | `-mcpu` | `-O` | Bytes | `file` result | Run in chroot |
|---|---|---|---|---|---|---|
| 1 | *(native, no `-target`)* | — | Debug (default) | 4,236,496 | — | `hello zig`, exit 0 |
| 2 | `aarch64-linux-musl` | generic | Debug | 4,181,896 | `statically linked, with debug_info, not stripped` | `hello zig`, exit 0 |
| 3 | `aarch64-linux-musl` | `cortex_a725` | Debug | 4,236,576 | `statically linked, with debug_info, not stripped` | `hello zig`, exit 0 |
| 4 | `aarch64-linux-android` | generic | Debug | 4,229,840 | `statically linked, with debug_info, not stripped` | `hello zig`, exit 0 |
| 5 | `aarch64-linux-android.29` | generic | Debug | 4,229,840 | `statically linked, with debug_info, not stripped` | `hello zig`, exit 0 |
| 6 | `aarch64-linux-musl` | generic | `ReleaseSmall` | 131,528 | `statically linked, stripped` | `hello zig`, exit 0 |
| 7 | `aarch64-linux-musl` | generic | `ReleaseFast` | 3,770,808 | `statically linked, with debug_info, not stripped` | `hello zig`, exit 0 |
| 8 | `aarch64-linux-musl` | `cortex_a725` | `ReleaseSmall` | 134,464 | — | compiled (size recorded) |

### 4.1 Android target: spelling facts

- `aarch64-linux-android` (no version): **accepted**, builds and runs (#4).
- `aarch64-linux-android29` (API glued on, no dot): **rejected** —
  `error: unable to parse target query 'aarch64-linux-android29': UnknownApplicationBinaryInterface`.
- `aarch64-linux-android.29` (dot form): **accepted**, same size as the
  unversioned form for this probe (#5). The probe that F1 verified end-to-end
  is the dot form; the unversioned form also built and ran.

### 4.2 Why the Android binary ran inside the chroot (and what it does not prove)

`readelf` on binary #4: **no `INTERP` segment and no dynamic section**
(`There is no dynamic section in this file`); `file` reports statically
linked. Zig 0.17.1 emitted a static ELF for this probe, so direct execution
(`./hello_android` → `hello zig`, exit 0) never invoked
`/system/bin/linker64` — neither the chroot-visible Android path nor
`/proc/1/root/system/bin/linker64` was needed, and no linker invocation was
attempted. Per the task constraints, F1 did not go beyond this one
straightforward exec.

Limits of this evidence, stated plainly:

- The probe only calls `std.debug.print` (a `write` to fd 1). **No Bionic
  libc function was exercised** by the Android binary; nothing here proves
  dynamic Bionic linking/loading works, in the chroot or bare Android.
- musl binary #2 is likewise static and ran in the chroot userspace, which
  is the deployment userspace of `BASELINE.md` §4.3.

### 4.3 `-O` spellings and sizes

`zig build-exe --help` lists `-O [mode]` with modes `debug` (default),
`fast`, `safe`, `small`. On the CLI, `-OReleaseSmall` and `-OReleaseFast`
were both accepted as used above. For this hello: Debug ≈ 4.18 MB →
ReleaseSmall 131,528 B (stripped) vs ReleaseFast 3,770,808 B (debug_info
kept). `cortex_a725` + ReleaseSmall: 134,464 B (+2,936 B over generic
ReleaseSmall). F1 records sizes only; no performance claim is made from a
hello-world (benchmarks are a separate front, on the device per study §8).

Relevant `--help` lines (verbatim, 0.17.1):

```
-target [name]            <arch><sub>-<os>-<abi> see the targets command
-O [mode]                 Choose what to optimize for
-mcpu [cpu]               Specify target CPU and feature set
-fstrip                   Omit debug symbols
-dynamic                       Force output to be dynamically linked
-static                        Force output to be statically linked
-j<N>                     Limit concurrent jobs (default is to use all CPU cores)
```

## 5. Zig stdlib notes for study §6 (verified in the installed headers)

Library inspected: `~/.local/zig-0.17.1/lib/std`. Claims below are limited
to what was verified by reading those headers and by one compile+run probe
(§5.5). External ecosystem libraries were **not** assessed by F1.

### 5.1 HTTP server and client — present in std

- `std/http.zig:7-8`: `pub const Client = @import("http/Client.zig");` /
  `pub const Server = @import("http/Server.zig");`
- `std/http/` contains `Client.zig`, `Server.zig`, `ChunkParser.zig`,
  `HeadParser.zig`, `HeaderIterator.zig`.
- Client surface (`http/Client.zig`): `fetch` (line 1815), `request`
  (line 1691), `connectTcp` (1433), `connectUnix` (1497), `connect` (1607).

### 5.2 WebSocket — server-side in std; no WS client in std's HTTP client

- Server side exists in `std/http/Server.zig`: upgrade detection
  (`sec-websocket-key`, line 512–520),
  `pub fn respondWebSocket(request: *Request, options: WebSocketOptions) …!WebSocket`
  (line 533), `pub const WebSocket = struct` (line 655) with
  `readSmallMessage` (707), `writeMessage` (756), `flush` (806).
- Client side: `grep -in websocket std/http/Client.zig` returns **nothing**.
  There is no WebSocket client in std's HTTP client in 0.17.1 (verified by
  grep over the installed file). A host that must *connect* to a WebSocket
  (Signal, in the OpenBot host) cannot take a WS client from std here.

### 5.3 TLS — client in std; no TLS server in std

- `std/crypto/tls.zig:39`: `pub const Client = @import("tls/Client.zig");`
  — the only TLS endpoint type re-exported.
- `std/crypto/tls/` contains exactly one file, `Client.zig` (88,835 bytes):
  `pub const Options` (line 87), `pub fn init(input, output, options) …!Client`
  (line 195), built on std `Io` reader/writer.
- `grep Server std/crypto/tls.zig` finds only a `ServerHello` comment — no
  TLS server type in std.crypto.tls. (This F1 note is about std only; it says
  nothing about third-party libraries, which this front did not evaluate.)

### 5.4 JSON — present in std, exercised

- `std/json.zig`: `pub const Value` (line 65, from `json/dynamic.zig`),
  `pub const parseFromSlice` (line 83) / `parseFromSliceLeaky` (84), from
  `json/static.zig` (`pub fn parseFromSlice(comptime T, allocator, s, options)`,
  line 74); `pub const Stringify` (94) and `pub fn fmt(...)` (97).

### 5.5 Probe: types compile, JSON actually runs

```zig
const std = @import("std");
pub fn main() !void {
    _ = std.http.Server;
    _ = std.http.Client;
    _ = std.http.Server.WebSocket;
    _ = std.crypto.tls.Client;
    const parsed = try std.json.parseFromSlice(std.json.Value,
        std.heap.page_allocator, "{\"a\":1}", .{});
    defer parsed.deinit();
    std.debug.print("json a={d}\n", .{parsed.value.object.get("a").?.integer});
}
```

Result: `zig build-exe probe2.zig -j1 -target aarch64-linux-musl -OReleaseSmall`
→ 179,240 B; run → `json a=1`, exit 0. This compiler-verifies the existence
of `std.http.Server`, `std.http.Client`, `std.http.Server.WebSocket` and
`std.crypto.tls.Client` in 0.17.1 and exercises JSON parsing for real.
**Not** exercised end-to-end by F1: HTTP request/response, WebSocket
handshake/messages, TLS handshake. Those remain header-verified only.

## 6. Memory discipline during probes

`MemAvailable` was read before the download (3,474,508 kB) and before probe
compiles; all compiles were single tiny files with `-j1`, run sequentially.
Readings declined during the session (3,537,720 kB → 2,065,896 kB) due to
other parallel work on the device; no parallel or heavy Zig jobs were run.
No `zig build` project, cache-warming or benchmark was attempted by F1.

## Addendum 2026-12-09 — Zig 0.18.0-dev (master) + glibc 2.43 (Arch chroot)

Installed side-by-side with 0.17.1: `0.18.0-dev.1452+1261d08ff`
(2026-12-04 master snapshot, latest dev at install time; there is no
0.18 stable and no beta channel — stable remains 0.17.1). Tarball
sha256 verified against index.json (`53b39060…c7498ce`), installed to
`~/.local/zig-0.18.0-dev.1452+1261d08ff`, `~/.local/bin/zig` repointed;
0.17.1 remains at `~/.local/zig-0.17.1/zig`.

Owner directive: glibc deployment target, not musl. Empirical results
on this device (chroot glibc 2.43, `ldd (GNU libc) 2.43`):

| Build | Result |
|---|---|
| 0.18 native default (`-OReleaseSmall -fstrip`) | static (Zig bundled glibc), 134,112 B, runs |
| 0.17.1 native gnu small | static, 134,464 B |
| 0.18 `-target aarch64-linux-gnu.2.43` (static) | accepted, static, runs |
| 0.18 `-dynamic -lc` (system glibc) | **dynamic vs `/usr/lib/libc.so.6`**, max symbol GLIBC_2.36, 119,352 B, runs |
| 0.18 `-target aarch64-linux-gnu.2.43 -dynamic -lc` | dynamic, max symbol still GLIBC_2.36 (floor is what zig references, ≤ host 2.43), runs |
| `-dynamic` alone | rejected: "dynamic linking with lld requires at least one shared library" — needs `-lc` |

So under glibc deployment the binary dynamically links the Arch
2.43 libc at ~119 KB ReleaseSmall for hello. The 2.43 triple suffix
does not raise the required-symbol floor (2.36) — compatibility is
windowed by referenced symbols, both ≤ host.

Prototype (`zig build test`) under 0.18.0-dev: **inconclusive** —
the run was stopped by the orchestrator at the owner's thermal alarm
(CPU junction reported ~90 °C under full-core compile; cores read
66–68 °C seconds after kill). No compile errors were captured before
the stop. Compat verdict for the layer-1 prototype on 0.18 remains
open; recommended re-run pinned to little cores (`taskset -c 0-3`)
after cooldown. 0.18 changelog-level changes were not separately
researched beyond version/channel verification — the empirical
deltas above are the measured subset.
