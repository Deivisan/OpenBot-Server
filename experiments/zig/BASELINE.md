# BASELINE — Zig feasibility study (front F1)

Recorded 2026-12-08 (device local time, UTC-03:00) by front F1. Scope: isolation
baseline and device identification only (study doc §§2, 8-device-ID). Toolchain
evidence lives in `ZIG_TOOLCHAIN.md`. No commits were made by F1.

## 1. Isolation and commit-base

| Item | Value |
|---|---|
| Worktree (only writable place for F1) | `~/Projetos/.wt/server-zig` |
| Branch | `ideias-zig` |
| HEAD at start | `2db64f5380ad15e0b83532e7ae8310f97f95d1a4` |
| HEAD subject | `docs(readme): hyperlink the Bun 0.1 release (bun + main)` |
| HEAD date | 2026-12-08 |
| `git status` at start | `## ideias-zig...origin/bun`, clean working tree |

The commit-base `2db64f5` is the tip of `origin/bun` — confirmed both from the
local tracking ref and from a live `git ls-remote` (§2). `experiments/zig/`
existed at start with empty `results/`, `scripts/`, `src/`, `tests/`
subdirectories. F1 wrote only `experiments/zig/BASELINE.md` and
`experiments/zig/ZIG_TOOLCHAIN.md`; all other files under `experiments/zig/`
belong to parallel fronts of the study.

## 2. Branch inventory (OpenBot-Server)

Method (read-only, run in `/home/deivi/Projetos/OpenBot-Server`):

```sh
git ls-remote --heads https://github.com/Deivisan/OpenBot-Server.git bun main master go rust
git log -1 --format='%H %cs %s' <ref>    # per local/tracking ref
```

Live `ls-remote` output (2026-12-08):

```
2db64f5380ad15e0b83532e7ae8310f97f95d1a4	refs/heads/bun
59d8b52d4372354b78169ed53369138f8e262a8a	refs/heads/go
2db64f5380ad15e0b83532e7ae8310f97f95d1a4	refs/heads/main
e796314292c49da4c9b47894b5f6c49e4a455f0f	refs/heads/master
bea0a5a550d4fb822c6b2f9c1007f793df8141f1	refs/heads/rust
```

| Branch | Local tip | `origin/` tracking tip | Live remote tip | Local tip subject (date) |
|---|---|---|---|---|
| `bun` | `2db64f5` | `2db64f5` | `2db64f5` | docs(readme): hyperlink the Bun 0.1 release (bun + main) (2026-12-08) |
| `main` | — (no local branch) | `2db64f5` | `2db64f5` | same commit as `bun` |
| `master` | `e796314` | `e796314` | `e796314` | docs(device): document peer lifecycle bugs, missing routes and debug recipes (2026-12-08) |
| `go` | `84d22ff` | `84d22ff` | `59d8b52d4372354b78169ed53369138f8e262a8a` | docs(go): supersede live-voice item - removed from scope by owner (2026-12-08) |
| `rust` | `bea0a5a` | `bea0a5a` | `bea0a5a` | chore(branches): rename fronts to rust/go/bun (100% each) (2026-12-08) |
| `ideias-zig` | `2db64f5` | — | — | created from `origin/bun` tip; study branch |

Notes:

- `main` and `bun` currently point at the same commit (`2db64f5`), locally,
  on the remote-tracking refs, and live on the remote.
- **`go` divergence:** the live remote tip (`59d8b52`) is ahead of the local
  tracking ref (`84d22ff`). F1 did not fetch (read-only constraint on the main
  repo), so the subject of `59d8b52` was not read. Any comparison against
  `origin/go` must re-fetch first.
- Remote: `origin = https://github.com/Deivisan/OpenBot-Server.git`.

## 3. Device identification

All values read on-device, 2026-12-08, from inside the execution environment
described in §4. Commands shown are the exact ones used.

### 3.1 Android properties (`getprop`)

```sh
for p in ro.product.model ro.build.version.release ro.build.version.sdk \
         ro.product.cpu.abi ro.product.cpu.abilist ro.hardware \
         ro.board.platform ro.product.device ro.build.version.codename; do
  printf '%s=' "$p"; getprop "$p"; done
```

| Property | Value |
|---|---|
| `ro.product.model` | `2412DPC0AI` |
| `ro.product.device` | `rodin` |
| `ro.hardware` / `ro.board.platform` | `mt6899` / `mt6899` |
| `ro.build.version.release` | `17` |
| `ro.build.version.sdk` | `37` |
| `ro.build.version.codename` | `REL` |
| `ro.product.cpu.abi` | `arm64-v8a` |
| `ro.product.cpu.abilist` | `arm64-v8a` |

The marketing name (POCO X7 Pro, Dimensity 8400-Ultra) is as stated in the
study doc §1; the props above are what the device itself reports (`mt6899`
is the MediaTek platform code for that SoC family).

### 3.2 Kernel and CPU

```
$ uname -a
Linux DeiviCel 6.6.163-EronXCore-OSS-Kernel #1 SMP PREEMPT Mon Nov 30 14:53:09 UTC 2026 aarch64 GNU/Linux
$ hostname
DeiviCel
```

`/proc/cpuinfo` (8 `processor` entries, 0–7; no `model name` field on this
kernel — all 8 entries identical in the fields below):

```
CPU implementer	: 0x41
CPU architecture: 8
CPU variant	: 0x0
CPU part	: 0xd87
CPU revision	: 1
Features	: fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics fphp asimdhp
cpuid asimdrdm jscvt fcma lrcpc dcpop sha3 sm3 sm4 asimddp sha512 sve asimdfhm
dit uscat ilrcpc flagm sb paca pacg dcpodp sve2 sveaes svepmull svebitperm
svesha3 svesm4 flagm2 frint svei8mm svebf16 i8mm bf16 dgh bti mte ecv afp mte3 wfxt
BogoMIPS	: 26.00
```

`lscpu` (available at `/usr/bin/lscpu`) names the CPU directly:

```
Architecture:                            aarch64
CPU(s):                                  8
Vendor ID:                               ARM
Model name:                              Cortex-A725
Model:                                   1
Core(s) per cluster:                     8
Cluster(s):                              1
Stepping:                                r0p1
CPU max MHz:                             3250.0000
CPU min MHz:                             300.0000
```

Caveat: `lscpu` reports a single 8-core cluster, but cpufreq exposes three
policies with different ceilings (§3.3); §3.3 is the authority for per-cluster
frequency caps. F1 records readings only and draws no SoC-topology conclusion.

### 3.3 cpufreq governor and ceilings (read-only sysfs)

```
$ for f in /sys/devices/system/cpu/cpufreq/policy*/scaling_governor; do echo "$f: $(cat $f)"; done
/sys/devices/system/cpu/cpufreq/policy0/scaling_governor: sugov_ext
/sys/devices/system/cpu/cpufreq/policy4/scaling_governor: sugov_ext
/sys/devices/system/cpu/cpufreq/policy7/scaling_governor: sugov_ext

$ for f in /sys/devices/system/cpu/cpufreq/policy*/cpuinfo_max_freq; do echo "$f: $(cat $f)"; done
/sys/devices/system/cpu/cpufreq/policy0/cpuinfo_max_freq: 2100000
/sys/devices/system/cpu/cpufreq/policy4/cpuinfo_max_freq: 3000000
/sys/devices/system/cpu/cpufreq/policy7/cpuinfo_max_freq: 3250000
```

Governor on all three policies: `sugov_ext`. Ceilings: 2.1 / 3.0 / 3.25 GHz.

### 3.4 Memory

First reading of the session (2026-12-08 23:42 -03:00):

```
MemTotal:       11137144 kB
MemFree:          718800 kB
MemAvailable:    3485536 kB
```

`MemAvailable` moved during the session (3,537,720 kB before the first probe
compile; 2,065,896 kB at the last reading) — other work runs on this device
in parallel with the study. F1 kept all Zig activity to tiny sequential
probes (`-j1`, one at a time; see `ZIG_TOOLCHAIN.md` §5).

## 4. Execution environment — which userspace a Zig binary runs in

This is the load-bearing clarification for target selection. Two userspaces
coexist on this device; they are not interchangeable.

### 4.1 This session: Arch Linux ARM chroot on the Android kernel

Evidence:

```
$ cat /etc/os-release
NAME="Arch Linux ARM"
PRETTY_NAME="Arch Linux ARM"
ID=archarm
ID_LIKE=arch
BUILD_ID=rolling
...
$ uname -a
Linux DeiviCel 6.6.163-EronXCore-OSS-Kernel #1 SMP PREEMPT Mon Nov 30 14:53:09 UTC 2026 aarch64 GNU/Linux
$ id
uid=0(root) gid=0(root) groups=0(root)
$ ldd --version | head -1
ldd (GNU libc) 2.43
$ echo $PATH
/home/deivi/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/bin:/usr/sbin:/sbin:/system/bin:/system/xbin:/vendor/bin
```

So the session rootfs is **Arch Linux ARM (glibc 2.43)** running on the
Android kernel — the KernelSU-module chroot in which the OpenBot host
actually runs on-device (per `AGENTS.md`: root/KernelSU + chroot Arch).

Android tools are reachable from inside the chroot because the Android
partitions are mounted into the chroot view:

```
$ ls -l /usr/local/bin/getprop /system/bin/getprop
/usr/local/bin/getprop -> /system/bin/getprop
/system/bin/getprop -> toolbox
$ ls /system/build.prop /system/lib64/libc.so /apex/com.android.runtime/bin/linker64
(all three exist; /system/bin/linker64 -> /apex/com.android.runtime/bin/linker64)
```

`getprop` therefore works from inside the chroot (it is the Android
`toolbox` ELF, reached through the mounted `/system`), which is how §3.1 was
read. `/proc/1/root/system/bin/getprop` resolves to the same path.

### 4.2 Bare Android userspace (for contrast)

Outside the chroot, an Android-native executable runs against **Bionic**:
dynamic linker `/system/bin/linker64` (→ `/apex/com.android.runtime/bin/linker64`),
libraries in `/system/lib64` and APEXes. That loader/libc stack belongs to
the Android side, not to the chroot's glibc `/lib` loader.

### 4.3 Precise statement for this deployment

- **In the OpenBot deployment (module chroot):** the host process runs in the
  **Arch Linux ARM glibc userspace**. A Zig binary built for
  `aarch64-linux-musl` (static) or natively for `aarch64-linux-gnu` runs there
  with no Android loader involved. This is the userspace F1 executed probes
  in, and it is the userspace the shipped host occupies.
- **For a bare-Android deployment** (no chroot — e.g. an app-bundled binary
  or a Termux-style launch): the correct Zig target is
  `aarch64-linux-android` (Bionic). From inside the chroot those absolute
  Android paths happen to be visible through the mounts, but a
  *dynamically linked* Bionic binary executing from within the chroot was
  **not** tested by F1 — Zig's Android hello came out statically linked and
  never touched the linker (evidence in `ZIG_TOOLCHAIN.md` §4). Visibility
  of `/system` in the chroot mount view must not be read as proof that
  dynamic Bionic execution inside the chroot works.
- A static `aarch64-linux-musl` binary is userspace-agnostic between the two
  (no loader, no dynamic libc) — and empirically ran in the chroot; see
  `ZIG_TOOLCHAIN.md` §4.

## 5. What F1 did not measure here

- Temperatures, live frequencies, battery/charger state (benchmark fronts).
- `lscpu` topology beyond the verbatim output in §3.2.
- Any performance number. Compilation/execution evidence is in
  `ZIG_TOOLCHAIN.md`.
