# OpenBot Android Server

**Run the [OpenBot](https://github.com/nightly-labs/openbot) host as a headless server on Android** — no desktop UI renderer, no Electron, no screen. Bun + WebRTC inside an Arch Linux chroot, controlled from a **KernelSU Next** module panel, with a container image for Docker/Podman and a native Termux path.

> Status: **0.2.0** — first public release. Tested end-to-end on a real phone (see [Tested configuration](#tested-configuration)).


[![Release](https://img.shields.io/github/v/release/Deivisan/openbot-android-server?color=a855f7&label=release)](https://github.com/Deivisan/openbot-android-server/releases/latest)
[![License](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/openbot-android-server)
[![KernelSU Next](https://img.shields.io/badge/KernelSU-Next%20v3.4.2-a855f7)](https://github.com/KernelSU-Next/KernelSU-Next)
[![Landing page](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/openbot-android-server/)

**[ Landing page (EN)](https://deivisan.github.io/openbot-android-server/) · [(PT-BR)](https://deivisan.github.io/openbot-android-server/pt-br.html) · [Docs](docs/architecture.md)**

---

## Why

Upstream OpenBot always loads the desktop renderer (`loadRenderer` → `window.loadURL`) even when the host runs on a machine where nobody can see a window. On a phone that costs RAM, GPU and battery for nothing, and there is no supported "server mode" runtime.

This repository is an independent implementation of that missing mode:

- **`bun/`** — `openbot-headless`, a lifecycle controller for the OpenBot host (start/stop/restart/status/metrics/logs, JSON output, watchog-friendly).
- **`module/`** — a KernelSU Next module that turns the controller into a one-tap panel with live metrics, in the KernelSU WebUI.
- **`container/`** — Dockerfile + compose (Docker **and** Podman) to run the same host on a PC/server.
- **`termux/`** — native Termux install (no root, no chroot) for people who don't want either.

It is not a fork of OpenBot. It runs the upstream (or your fork's) `packages/server-headless` entrypoint and adds the lifecycle, the Android integration and the UI around it.

## Features

**Panel (KernelSU WebUI)**

- Power card with **Ligar/Desligar** (confirm on stop) — actions answer in **~30 ms** and run in the background while the panel shows every stage it sees (stopping → starting → online, with elapsed seconds).
- Live: device RAM (used/total/free/%), host tree RSS, CPU as a **0–100 %** share of all cores, load average, threads, swap, battery, temperature, core count.
- Account block: email, server, remote state, last Signal message.
- **Restart**, **Logs** (host log + module log, base64-decoded) and **Auto: on/off** (start on boot).
- First paint from the last known values — the page never opens empty.
- Real status latency shown in the footer.

**Lifecycle**

- `manual-stop` marker: a stop from the panel survives reboots and logins.
- Watchdog: restarts the host within ~60 s if it dies, never against a manual stop or `Auto: off`, and never races a start that is still in progress.
- Host log in append mode with rotation, and `host saiu rc=N` when the host exits by itself.

## Requirements

| Piece | Needs |
|---|---|
| Module | KernelSU Next with working root, Android 12+ |
| Controller | Arch Linux ARM chroot at `/data/arch` (module `ArchLinux`), `bun` runtime for the host |
| Host | a checkout with `packages/server-headless` (upstream `nightly-labs/openbot` or your fork) |
| Container | Docker or Podman (x86-64 or arm64) |
| Termux | Termux + `bun` (no root) |

## Install

### 1. KernelSU module (recommended on a phone)

```sh
# from this repo
zip -r OpenBot-Android-Server.zip module/*
# install the zip in KernelSU → Modules → Install, then reboot
```

The module expects the chroot controller in place:

```sh
# inside the Arch chroot, as root
sh bun/install.sh
openbot-headless status --json
```

Open the panel with `sh /data/adb/modules/OpenBot/bin/openui.sh` (or the module card in KernelSU).

### 2. Container (Docker / Podman)

```sh
cd container
docker build -t openbot-android-server .          # or: podman build
docker compose up -d                              # or: podman-compose up -d
```

The image clones OpenBot at build time (`OPENBOT_REPO`, `OPENBOT_REF`) and runs
`packages/server-headless/src/main.ts` as a non-root user, with `/data` as the
userData volume and the control socket in `/run/openbot-headless`.

### 3. Termux (no root)

```sh
pkg install bun git
sh termux/install.sh
~/.local/bin/openbot-headless start
```

See [`termux/README.md`](termux/README.md) for the `termux-services` unit.

## Configuration

`/etc/openbot-headless.conf` (chroot) or environment variables — see
[`bun/openbot-headless.conf.example`](bun/openbot-headless.conf.example).

| Variable | Default | Meaning |
|---|---|---|
| `OPENBOT_HEADLESS_WORKDIR` | `/opt/openbot` | tree with `packages/server-headless` |
| `OPENBOT_HEADLESS_BUN` | runtime pinned by OpenBot, then `bun` in `PATH` | Bun binary |
| `OPENBOT_HEADLESS_MODEL` | `opencode/deepseek-v4.1-flash-free` | default model |
| `OPENBOT_HEADLESS_USER_DATA` | `~/.config/OpenBot` | userData dir |
| `OPENBOT_PERSIST_DIR` | `/data/adb/openbot` | state (manual-stop, autostart, logs) |
| `OPENBOT_HEADLESS_START_TIMEOUT` | `45` | seconds to wait for the control socket |

## Measured (real device)

| Metric | Value |
|---|---|
| Cold start → control socket online | 6–9 s |
| Panel action response (`--bg`) | **31 ms** |
| `status` (chroot) | 0.17 s · via KernelSU bridge 0.19–0.30 s |
| Host tree RSS (bun + ACP + MCP) | 700–880 MB, oscillating |
| Host CPU, idle | 0.1–0.5 % of 8 cores |
| Memory stability over 3 min (30 s sampling) | RSS 702–883 MB, threads 21–23, fds 32–41 → **no leak** |
| Device free RAM after freeing caches | 423 MB → 2.85 GB |
| Swap used after | 4.86 GB → 2.47 GB |

Full numbers and method: [`docs/measured.md`](docs/measured.md).

### Tested configuration

| | |
|---|---|
| Phone | **POCO X7 Pro 5G** (`2412DPC0AG`, codename `rodin`) |
| SoC / RAM | MediaTek Dimensity 8400-Ultra, 8 cores · 12 GB LPDDR5X (10.6 GiB visible) · 480 GB |
| Android | 17 (HyperOS 3.0), SELinux enforcing |
| Root | **KernelSU Next v3.4.2** (`com.rifsxd.ksunext`) |
| Runtime | Arch Linux ARM chroot at `/data/arch`, Bun 1.4.5 |
| Versions | module **0.2.0** · controller **0.2.0** · OpenBot host **0.0.3-headless** · opencode runtime 2.4.3 |

## Known limitations (by design)

- **No browser.** `browser-control` / `browser-view` are not part of the headless
  host: there is no desktop renderer and no remote screen. Anything that needs a
  visible page will not work — this is intentional, not a bug.
- **No desktop UI at all.** The panel is the KernelSU WebUI; there is no window.
- **Connectors** (WhatsApp/Telegram/Discord), MCP wiring and storage/attachments
  are upstream work in progress; this repository does not add them.
- **The phone screen is not mirrored.** Use the mobile app to talk to the host.
- KernelSU module needs a real root solution; the container/Termux paths do not.

## Credits

- **OpenBot** — the app and the `server-headless` package, by [nightly-labs/openbot](https://github.com/nightly-labs/openbot). This project only drives it.
- **KernelSU Next** — the WebUI bridge (`ksu.exec`) and module framework.
- **Arch Linux ARM** — the chroot.
- Idea, implementation and testing: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Not affiliated with the OpenBot maintainers.

## License

MIT — see [LICENSE](LICENSE). Upstream OpenBot keeps its own license.
