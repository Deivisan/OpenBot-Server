# OpenBot Android Server

**Turn your phone into the OpenBot server — with a 100% Rust host.** The bot runs *on the
device*, with the access you decide to give it; you talk to it from the official Android app —
and if you want a desktop, the desktop connects to the phone. The KernelSU panel is **an extra
control surface**, not the product.

<p align="center">
  <img src="docs/assets/openbot-icon.png" alt="OpenBot" width="96">
</p>

[![Release](https://img.shields.io/github/v/release/Deivisan/OpenBot-Server?color=a855f7&label=release)](https://github.com/Deivisan/OpenBot-Server/releases/latest)
[![License](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/OpenBot-Server)
[![Host](https://img.shields.io/badge/host-100%25%20Rust-f97316)](rust/openbot-headlessd)
[![Root](https://img.shields.io/badge/root-optional%20%C2%B7%20any%20manager-a855f7)](docs/access-and-control.md)
[![Landing](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/OpenBot-Server/)

**Latest release: [OpenBot headless Bun 0.1](https://github.com/Deivisan/OpenBot-Server/releases/tag/v0.1.0-bun)** (2026-12-08) — wave2 consolidated on the Bun host, fork pin `5221b9a222`.

**[Landing (EN)](https://deivisan.github.io/OpenBot-Server/) · [(PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [Architecture](docs/architecture.md) · [Access & control](docs/access-and-control.md) · [Measured](docs/measured.md) · [Bun vs Rust](docs/rust-vs-bun.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)**

**Status: 85% of the app's daily use is served by this host, 63% of every screen.**
The breakdown is in [Completion](#completion) — it is updated with every release.

---

## The idea

OpenBot always loads a desktop UI renderer, even on a machine nobody watches. Remove that and
a phone becomes a perfectly good **server**: it is always on, always online, and it already
*is* the thing you want the bot to act on.

```
        your phone (the server)                     clients
  ┌──────────────────────────────────┐      ┌────────────────────────┐
  │  OpenBot host (Rust + WebRTC)    │◄────►│ official mobile app     │
  │   ├─ agent runtime (ACP)         │      │ desktop app             │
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

## The host is 100% Rust

This repository ships **one** host, in Rust: [`rust/openbot-headlessd`](rust/openbot-headlessd).
It is what pairs with the app, streams chat, moves attachments and answers the panel. There is
no Bun runtime in the server path.

| | This host |
|---|---|
| Binary / RSS | **1.2 MB static binary · ~5 MB idle** (the agent is the expensive part) |
| Transport | Signal websocket → WebRTC answerer → Ed25519 auth → `rpc` / `events` / `files` channels |
| RPC | the app's `http.request` surface, dispatched in `src/rpc.rs` |
| Control | unix socket + `openbot-headless start\|stop\|restart\|status --json` |
| Agent | the external `opencode acp` process — the agent is upstream, the host is ours |
| Verified by | `scripts/verify-headless.sh` (build, unit tests, contract, ACP, offline remote e2e) |

The Bun host in the fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot) (branch
`headless-server-mode-0850`) is a **pinned dependency**: it is the protocol reference this host
was written against and the rollback path (`openbot-host-mode bun`), not a second product. The
overlay rule is checked by `scripts/check-host-sync.sh` — it may only add files.

## Completion

Percentages are the share of the app's surface this host answers today. "Daily use" weights
what a person actually does (pair, chat, attach, search, manage agents); "every screen" counts
each settings/admin screen as equal. The hard number behind them: **82 capabilities are
advertised in `GET /v1/compatibility`** (73 before the 2026-12-07 chat/UI batch), and a
capability is only listed when every route behind it exists. A route-by-route audit on
2026-12-07 closed the last advertised capabilities that were missing routes
(`agent-memories-v1` pages, `agent-fast-mode-v1` models) and left
**no advertised capability without a route**; coverage, the routes still in scope and the
producer-less capabilities are tracked in
[`ROADMAP.md`](ROADMAP.md#p15--capability-coverage-and-producers-audited-2026-12-07).

| Area | Done |
|---|---|
| Transport — Signal, WebRTC, Ed25519 auth, RPC, `events`, `files` | 90% |
| Day-to-day chat — history/pagination, streaming, stop, retry, read state, queue | 95% |
| Attachments — upload 100 MiB, download chunks, preview, delete | 85% |
| Agents — create/edit/delete, model, memories, routines + scheduler, pins, threads, folders, session settings, limits | 94% |
| Sidebar & UI state — folders, pins, colours, hidden agents, notification levels | 100% |
| Search, reactions, message delete, pinned messages, "new chat" | 99% |
| Threads / tasks / queue — branches, archived paging, task start/send/stop/close, queue→task | 74% |
| Server config — usage, machine metrics, timezone, storage, cache/compaction, background processes | 62% |
| Channels, voice, browser, remote desktop | 5% |
| **Overall — daily use** | **85%** |
| **Overall — every screen in the app** | **63%** |

What is missing is listed under [What does not work yet](#what-does-not-work-yet); a capability
is only advertised in `GET /v1/compatibility` when the route behind it exists, so the app hides
what this host cannot do instead of failing in front of the user.

## Adapters — pick any, mix them

The project is deliberately a set of small pieces with narrow contracts, so nothing is
locked in:

| Piece | Contract | Options |
|---|---|---|
| **Runtime** | `openbot-headless start\|stop\|restart\|status --json` | Arch chroot, any distro chroot, Termux, container, plain desktop |
| **Root** | a shell as some uid | any manager, ADB shell, or none |
| **Control surface** | `openbotctl … --json` | KernelSU WebUI panel, KernelSU action button, shell, control socket, your client |
| **Host** | unix socket + `/v1/status` JSON + the app protocol | the Rust host in this repo (the Bun fork stays as reference/rollback) |
| **Model** | the agent's provider config | any provider/model |
| **Clients** | OpenBot protocol (v9/v10) | official mobile app, desktop app, another phone, CLI |

The Rust host is the default; Bun stays as the protocol reference and rollback
(`openbot-host-mode bun`).

Running more than one bot: give each instance its own config
(`OPENBOT_HEADLESS_CONFIG`), runtime dir and userData — they do not share state.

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
openbot-host-mode rust     # the Rust host is the server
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
binary (any executable that speaks the same CLI/socket contract can replace it).

## Measured on a real phone

| Metric | Value |
|---|---|
| Panel action answer | **31 ms** |
| Cold start → control socket | 6–9 s (warm 1–3 s) |
| `status` | 0.17 s chroot · 0.19–0.30 s through the WebUI bridge |
| Rust host RSS (idle) | **~5 MB** (Bun host: 237 MB) |
| Host tree RSS (with the agent) | 686–883 MB, oscillating, no leak (threads 21→13, fds 32–41→32) |
| Idle CPU | 0.1–0.5 % of 8 cores |
| Device free RAM | 423 MB → 2.85 GB after freeing caches |

Tested on: **POCO X7 Pro 5G** (`2412DPC0AG`, `rodin`) · Dimensity 8400-Ultra · 12 GB ·
Android 17 · KernelSU Next · Arch Linux ARM chroot · Bun 1.4.5. Other roots/runtimes are
expected to work the same — the contracts are shell + socket, nothing vendor-specific.

## What does not work yet

Honest list; each item is a missing route or channel, not a bug. The prioritised queue,
with the routes and the effort behind each item, is in [ROADMAP.md](ROADMAP.md).

- **Remote desktop / `desktop` channel** — a headless host has no screen to share, and the
  capability is not advertised, so the app hides the screen.
- **Browser control** — the host exposes an empty tab list and does not advertise
  `browser-control`.
- **Thread replies and files** — rename/delete/read state/paging, branches, task
  start/send/stop/close/reopen and queue→task exist; thread replies, start/send with files,
  cross-agent thread requests and waits do not.
- **Routine extras and chat niceties** — routine flows/results/run-command, notification
  rules, queue UI details and plan cards are still missing.
- **Providers/MCP/skills admin and host restart/update/appearance — refused by decision.**
  The agent backend is `opencode`, whose own config is the source of truth and where keys
  stay, and the phone is managed through the panel, `openbotctl` and the module updater.
  Those screens stay hidden; ~183 of the 248 app codecs this host does not serve are out of
  scope for that and for the enterprise reasons below.
- **Voice (live) and side questions** — not implemented.
- **Protocol 4–8 adapters** — peers below protocol 9 get `client_update_required` (426) by
  design; there is no down-conversion.
- **No desktop renderer on the host.** No Electron window, no browser view. That is the whole
  point: the host is a server.
- Device *automation* is different from a *renderer*: with root or an ADB shell the bot can
  still launch apps, send input and take screen captures — see
  [`docs/access-and-control.md`](docs/access-and-control.md).

## Credits & art

- **OpenBot** — the app, the agent and `server-headless` — [nightly-labs/openbot](https://github.com/nightly-labs/openbot).
  The OpenBot name, icon, wordmark and app artwork in `docs/assets/` are theirs (official art,
  used to identify the project this repository serves).
- **KernelSU / KernelSU Next** — module framework and the WebUI bridge (`ksu.exec`).
- **Arch Linux ARM**, **Rust**, **Bun**, **Docker/Podman**, **Termux** — the runtimes.
- Implementation and testing: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Not affiliated with the OpenBot maintainers.

## License

MIT — see [LICENSE](LICENSE). Upstream OpenBot keeps its own license; the official artwork is
used for identification, not relicensed.
