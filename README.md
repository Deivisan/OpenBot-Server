# OpenBot Android Server

**Turn your phone into the OpenBot server.** The bot runs *on the device*, with the access
you decide to give it; you talk to it from the official Android app — and if you want a
desktop, the desktop connects to the phone. The KernelSU panel is **an extra control
surface**, not the product.

<p align="center">
  <img src="docs/assets/openbot-icon.png" alt="OpenBot" width="96">
</p>

[![Release](https://img.shields.io/github/v/release/Deivisan/OpenBot-Server?color=a855f7&label=release)](https://github.com/Deivisan/OpenBot-Server/releases/latest)
[![License](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/OpenBot-Server)
[![Root](https://img.shields.io/badge/root-optional%20%C2%B7%20any%20manager-a855f7)](docs/access-and-control.md)
[![Landing](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/OpenBot-Server/)

**[Landing (EN)](https://deivisan.github.io/OpenBot-Server/) · [(PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [Architecture](docs/architecture.md) · [Access & control](docs/access-and-control.md) · [Measured](docs/measured.md) · [Bun vs Rust](docs/rust-vs-bun.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)**

---

## The idea

OpenBot always loads a desktop UI renderer, even on a machine nobody watches. Remove that and
a phone becomes a perfectly good **server**: it is always on, always online, and it already
*is* the thing you want the bot to act on.

```
        your phone (the server)                     clients
  ┌──────────────────────────────────┐      ┌────────────────────────┐
  │  OpenBot host (Bun + WebRTC)     │◄────►│ official mobile app     │
  │   ├─ agent runtime               │      │ desktop app             │
  │   ├─ control socket (HTTP/JSON)  │◄────►│ another phone / browser │
  │   └─ tools: shell, intents, …    │      │ CLI / your own client   │
  │                                  │      └────────────────────────┘
  │  access: full root · scoped · none│
  └──────────────────────────────────┘
```

- **The phone is the host.** Clients connect *to it* — including the official app running on
  the same phone, and a desktop app when you are away from it.
- **The bot acts on the system**, within the access you grant: open apps, send intents, read
  state, run commands. With full root it can do what a root shell can; without it, it is a
  normal app.
- **The panel is optional.** The KernelSU WebUI is one adapter for start/stop/restart/status/
  logs. A plain shell, the KernelSU action button, a container healthcheck or your own
  client can do the same through the same CLI/socket.

## Access levels — you choose

Nothing here forces root, and nothing forces "no root".

| Level | How | What the bot can touch |
|---|---|---|
| **Full system** | any root: KernelSU, KernelSU Next, Magisk, APatch, or whatever gives a shell as uid 0 | everything a root shell can: `am`, `input`, `screencap`, `dumpsys`, files, services, reboot |
| **Controlled** | ADB / wireless debugging shell (uid 2000), Shizuku-style bridges, or root behind an allow-list wrapper | device control without full root: intents, input, screen capture, app ops; no `/data` of other apps |
| **Isolated** | Termux with no root | its own files, Termux APIs (notifications, clipboard, sensors), network |
| **Container** | Docker / Podman | only the volumes you mount; no device access at all |

Details and the full capability matrix: [`docs/access-and-control.md`](docs/access-and-control.md).

## Adapters — pick any, mix them

The project is deliberately a set of small pieces with narrow contracts, so nothing is
locked in:

| Piece | Contract | Options |
|---|---|---|
| **Runtime** | `openbot-headless start\|stop\|restart\|status --json` | Arch chroot, any distro chroot, Termux, container, plain desktop |
| **Root** | a shell as some uid | any manager, ADB shell, or none |
| **Control surface** | `openbotctl … --json` | KernelSU WebUI panel, KernelSU action button, shell, control socket, your client |
| **Host** | unix socket + `/v1/status` JSON | upstream OpenBot, your fork, a future Rust host |
| **Model** | the host's provider config | any provider/model |
| **Clients** | OpenBot protocol | official mobile app, desktop app, another phone, CLI |

Running more than one bot: give each instance its own config
(`OPENBOT_HEADLESS_CONFIG`), runtime dir and userData — they do not share state.

## Host base

Two implementations ship together and neither is a fallback for the other: a change that
only works on one of them is not done.

| | Bun host | Rust host |
|---|---|---|
| Serves | the mobile app and the desktop client (team API, WebRTC, SQLite, ACP) | the panel, `openbotctl` and local chat/CLI |
| Footprint | ~237 MB for the host | ~1 MB idle |
| Switch | `openbot-host-mode bun` | `openbot-host-mode rust` |

The Bun host lives in the fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot),
branch `headless-server-mode-0850`, synced to `upstream/main` on 2026-12-07 (94 commits
after v0.85.0). It reports `0.0.4-headless`; while running there is no Electron process —
only Bun, the ACP provider and the agent tools.

The Rust host lives in [`rust/openbot-headlessd`](rust/openbot-headlessd): same control
socket and CLI contract, 5 MB instead of 237 MB, agent untouched. It speaks `/v1/status`,
`/v1/health`, `/v1/metrics`, `/v1/models`, `/v1/model`, `/v1/chat` and `/v1/logs`;
WebRTC/team API stay on the Bun side by design (see [`docs/rust-vs-bun.md`](docs/rust-vs-bun.md)).

Every release runs `scripts/verify-headless.sh` against both — see
[`docs/RELEASES.md`](docs/RELEASES.md) and [`docs/REPOS.md`](docs/REPOS.md) for which repo owns what.

## Language

Two rules, one per audience:

- **The interface is PT-BR.** The panel opens in Portuguese and carries an **EN** switch in the
  footer (`OPENBOT_CONFIG.lang` → saved choice → browser language → pt-BR). `module.prop`, the
  toasts and the log lines the user reads are Portuguese too.
- **Everything published is English.** Code, comments, commit messages, issues, pull requests,
  release notes, `CHANGELOG.md` and the `docs/*.md` pages. Mirrored documents stay in sync:
  [`README.pt-BR.md`](README.pt-BR.md), [`docs/pt-br.html`](docs/pt-br.html),
  [`module/README.pt-BR.md`](module/README.pt-BR.md).

Every new user-facing string ships with an English translation in the panel's `I18N` table.

## Install (pick one)

### A. Phone as the server, with the panel

```sh
# inside the chroot/distro you use (as root)
git clone https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server && sh bun/install.sh

# the KernelSU module (build the zip from inside module/, so module.prop is at the zip root)
(cd module && zip -r ../OpenBot-Android-Server.zip . -x '.*')
# install the zip, reboot, open the panel:
sh /data/adb/modules/OpenBot/bin/openui.sh
```

The module does not require a specific KernelSU version — it needs a root manager that runs
module scripts and (for the panel) the KernelSU-style WebUI bridge. Without that bridge the
panel is simply not available; everything else keeps working from a shell.

### B. Phone as the server, no panel

```sh
sh bun/install.sh          # inside the chroot
openbot-headless start
openbot-headless status --json
```

### C. Container (Docker / Podman)

```sh
cd container && docker compose up -d      # or podman-compose up -d
```

### D. Termux, no root

```sh
pkg install bun git && sh termux/install.sh
openbot-headless start
```

## Configuration

`/etc/openbot-headless.conf` or environment — see
[`bun/openbot-headless.conf.example`](bun/openbot-headless.conf.example). Everything is a
default: workdir, runtime dir, userData, state dir, model, timeouts, log path, and even the
binary (any executable that speaks the same CLI/socket contract can replace Bun).

## Measured on a real phone

| Metric | Value |
|---|---|
| Panel action answer | **31 ms** |
| Cold start → control socket | 6–9 s (warm 1–3 s) |
| `status` | 0.17 s chroot · 0.19–0.30 s through the WebUI bridge |
| Host tree RSS | 686–883 MB, oscillating, no leak (threads 21→13, fds 32–41→32) |
| Idle CPU | 0.1–0.5 % of 8 cores |
| Device free RAM | 423 MB → 2.85 GB after freeing caches |

Tested on: **POCO X7 Pro 5G** (`2412DPC0AG`, `rodin`) · Dimensity 8400-Ultra · 12 GB ·
Android 17 · KernelSU Next · Arch Linux ARM chroot · Bun 1.4.5. Other roots/runtimes are
expected to work the same — the contracts are shell + socket, nothing vendor-specific.

## What does **not** work (by design)

- **No desktop renderer on the host.** No Electron window, no browser view, no remote screen
  of a desktop app. That is the whole point: the host is a server.
- **Browser tools** (`browser-control`, `browser-view`) do not exist in the headless host.
- Device *automation* is different from a *renderer*: with root or an ADB shell the bot can
  still launch apps, send input and take screen captures. That works and is documented in
  [`docs/access-and-control.md`](docs/access-and-control.md).
- Connectors (WhatsApp/Telegram/Discord), MCP wiring, storage and voice are upstream work in
  progress; this repository does not fake them.

## Credits & art

- **OpenBot** — the app, the agent and `server-headless` — [nightly-labs/openbot](https://github.com/nightly-labs/openbot).
  The OpenBot name, icon, wordmark and app artwork in `docs/assets/` are theirs (official art,
  used to identify the project this repository serves).
- **KernelSU / KernelSU Next** — module framework and the WebUI bridge (`ksu.exec`).
- **Arch Linux ARM**, **Bun**, **Docker/Podman**, **Termux** — the runtimes.
- Implementation and testing: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Not affiliated with the OpenBot maintainers.

## License

MIT — see [LICENSE](LICENSE). Upstream OpenBot keeps its own license; the official artwork is
used for identification, not relicensed.
