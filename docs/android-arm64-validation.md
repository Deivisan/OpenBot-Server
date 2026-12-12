# Android server: headless runtime and verification

The Android app is a remote client. The KernelSU module starts the Rust host
inside an existing AArch64 Linux chroot; the host runs an ACP agent on demand.
Neither the Rust host nor the chroot installer needs Electron. The desktop app
on the PC can connect as another client, independently of the phone module.

## Package and install

`sh scripts/package-android.sh <aarch64-openbot-headlessd> <output-dir>` produces:

- `openbot-module-<version>.zip` for KernelSU (module at the ZIP root);
- `openbot-server-<version>-android-aarch64.tar.gz` with the daemon, controller,
  host-mode switch, config example and installer;
- `SHA256SUMS` for the archives (the handoff folder extends it to the docs).

Verify the checksums. Unpack the tarball **inside the chroot** and run
`sh install.sh` there as root. Install the ZIP through KernelSU separately.
The installer does not start a live instance. It leaves an existing active
host choice in place; an existing Rust config only gains the lazy ACP keys
when they are absent (an explicit WARMUP/IDLE value is never overridden). Use
`openbot-host-mode rust` to switch explicitly.
The daemon runs as the `openbot` service user, which needs a writable workspace,
working ACP executable, and provisioned OpenBot state if it will publish itself
to the account service. The controller enables publishing (and the Signal
socket) automatically once `userData/openbot-central-auth-v1.bin` exists,
unless `OPENBOT_HEADLESS_PUBLISH`/`OPENBOT_HEADLESS_SIGNAL` say otherwise; a
signed-out host stays local-only. Set `OPENBOT_HEADLESS_ACP_BIN` to the absolute
executable path as seen by the chroot service user, not the Android or PC path.
Bun rollback additionally requires the compatible Bun tree and runtime.

The fresh Rust config disables ACP warm-up and shuts idle ACP down after 900
seconds. Existing `OPENBOT_HEADLESS_WARMUP` and
`OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S` values are not overridden. First-turn
latency includes launching ACP; Rust itself stays available. The module leaves
the device's CPU governor alone unless `performance-governor` in the module
state directory explicitly contains `sugov_ext`. The watchdog waits for
confirmed socket failures on the same live PID before restarting, backs off on
repeat failures and respects manual stop.

## Interoperability boundaries

The official mobile app uses account discovery, a session ticket and
Signal/WebRTC with host identity verification. Co-location on one phone does
not turn the app into a client of `/run/openbot-headless/control.sock`; the
local socket is for the controller and panel. The default account origin is
`https://api.openbot.run`. An alternate account origin still needs a compatible
account, pairing, ticket and signal service; forwarding `OPENBOT_AUTH_API_URL`
is not a substitute for any of these.

Rust negotiates protocol 9–10. It does not advertise `sync-v1` and the mobile
client uses HTTP RPC instead of sync collections. A route or codec discovered
in the APK does not establish operational support: push delivery, live voice,
connectors and desktop/browser functions need actual producers. Do not
advertise them based on a matching stub response.

## Validated local bundle (2026-12-12)

`~/Downloads/OpenBot-Server-0.0.5-arm64-local/`:

| File | SHA-256 |
|---|---|
| `openbot-module-0.0.5.zip` | `283117f0204e0751bdff0e570f178e20396966a9decb646cc088659b65c5e70d` |
| `openbot-server-0.0.5-android-aarch64.tar.gz` | `0e89cc59bb1e1f49d1a8b8a33c3cb5a7e3247e8dba50199d1163c808e105f98f` |
| daemon inside the tarball (AArch64 musl) | `91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2` |

The ZIP is byte-identical to `module/` in the tree; the tarball's controller,
installer and host-mode switch match the committed files. The bundle was
extracted, installed in a fake root and driven by its own controller with the
AArch64 host under QEMU: `start` online in 1 s, `status --json` with
`host_impl=rust`, `control_ok=1`, `agent_state=idle`; `stop` in 1 s, no
leftover process, clean log. The exact final binary also ran **on DeiviCel**
in an isolated runtime (4,836 KiB PSS, 10 threads, 10 fds) while the Go host
kept serving. Local PC gates: 723 release tests, Clippy, e2e 463 extras,
musl/GNU smoke + ACP. **The remaining phone run is app pairing, radio, Doze and
reboot** — use [`android-astra-handoff.md`](android-astra-handoff.md), which
contains the single prompt, exact commands, evidence to collect and rollback.

## Evidence and gates

- `sh scripts/test-android-host.sh` verifies isolated installation, config
  preservation, a relocatable mode symlink, and watchdog recovery/backoff.
- **Device-specific warning (DeiviCel, 2026-12-12):** the installed KernelSU
  module is **0.1/versionCode 10**; the 0.0.5 ZIP is **versionCode 5**. Do not
  install that ZIP there (downgrade). The installed `openbot-host-mode` also
  supports `go`; the tarball's version does not. Do **not** run `install.sh`
  there — copy only `openbot-headlessd` and `openbot-headless` from the tarball
  and keep the existing host-mode. Use the live config symlink / host-mode to
  switch between Go and Rust, and restore Go after the test. The handoff has the
  exact phone paths.
- The pinned Rust toolchain can build `aarch64-unknown-linux-musl` with a
  musl-targeting C compiler for bundled SQLite and `ring`. Local AArch64 musl
  smoke and ACP tests can run under `qemu-aarch64-static`. As of this audit,
  the repository's remote CI job still builds `aarch64-unknown-linux-gnu`;
  this local musl build does not validate that separate published pipeline.
- Match capabilities and wire shapes against the released Android APK as
  well as official source. A route guard is only a structure check.
- Validate real account pairing, ICE/TURN on cellular/Wi-Fi, reboot, PSS, and
  background transitions on the phone before releasing. QEMU and a simulated
  Android client do not exercise KernelSU mounts, LMK, Doze, or mobile radios.
