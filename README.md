# OpenBot Server

**Turn your phone into the OpenBot server — with a Go host (branch `go`).** The bot runs *on the
device*, with the access you decide to give it; you talk to it from the official Android app —
and if you want a desktop, the desktop connects to the phone. The KernelSU panel is **an extra
control surface**, not the product.

> **Self-hosted, by design.** Despite the repository name, this is **not** a cloud or a
> hosted service: the OpenBot server runs **on your own hardware** — your phone, your PC, a
> container. Your device *is* the server and your data stays on it. This is deliberately
> different from consuming the official OpenBot hosted-server offering; here the server
> lives in your hands, under your command.

> **Branch note (2026-12-09):** the Go host is **the server** — release
> [`v0.3-go`](https://github.com/Deivisan/OpenBot-Server/releases/tag/v0.3-go), branch
> `go`. The Bun host stays as the shipped protocol reference and rollback on branch `bun`
> (release `v0.1.0-bun`); the Rust host is archived as a blueprint on branch `rust`. The Go
> migration brief, phases and live progress log are in
> [`docs/go-migration-prompt.md`](docs/go-migration-prompt.md); the device validation is in
> [`docs/go-validation-2026-12-09-device.md`](docs/go-validation-2026-12-09-device.md).

<p align="center">
  <img src="docs/assets/openbot-icon.png" alt="OpenBot" width="96">
</p>

[![Release](https://img.shields.io/github/v/release/Deivisan/OpenBot-Server?color=a855f7&label=release)](https://github.com/Deivisan/OpenBot-Server/releases/latest)
[![License](https://img.shields.io/badge/license-MIT-ec4899)](LICENSE)
[![Android](https://img.shields.io/badge/android-arm64-34d399)](https://github.com/Deivisan/OpenBot-Server)
[![Host](https://img.shields.io/badge/host-Go-00ADD8)](go/)
[![Root](https://img.shields.io/badge/root-optional%20%C2%B7%20any%20manager-a855f7)](docs/access-and-control.md)
[![Landing](https://img.shields.io/badge/landing-live-22d3ee)](https://deivisan.github.io/OpenBot-Server/)

**[Landing (EN)](https://deivisan.github.io/OpenBot-Server/) · [(PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [Architecture](docs/architecture.md) · [Access & control](docs/access-and-control.md) · [Measured](docs/measured.md) · [Benchmarks (PC)](docs/benchmarks-pc-2026-12-09.md) · [Bun vs Rust](docs/rust-vs-bun.md) · [Releases](docs/RELEASES.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)**

**Status: 257 capabilities announced without an account, 266 signed in (gate
`--full` green, 2026-12-12).** The server-mode denominator is **294 codecs** (the 7
desktop-Electron-only codecs are out of scope and itemised); coverage is `p9` 124/135
(91.9%) and `p10` 179/196 (91.3%). Idle memory on the PC: **40 MB** (Electron desktop:
1.1 GB) — see [Benchmarks (PC)](docs/benchmarks-pc-2026-12-09.md). The live progress log
is in [`docs/go-migration-prompt.md`](docs/go-migration-prompt.md).

---

## The idea

OpenBot always loads a desktop UI renderer, even on a machine nobody watches. Remove that and
a phone becomes a perfectly good **server**: it is always on, always online, and it already
*is* the thing you want the bot to act on.

```
        your phone (the server)                     clients
  ┌──────────────────────────────────┐      ┌────────────────────────┐
  │  OpenBot host (Go + WebRTC)      │◄────►│ official mobile app     │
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

## The host is Go (branch `go`)

This branch ships **one** host, in Go: [`go/`](go/) (`openbot-go-hostd`). It is what pairs
with the app, streams chat, moves attachments and answers the panel. There is no Bun runtime
in the server path and no Rust in it either — the Rust host lives on branch `rust` as the
blueprint this migration was revalidated against, and the Bun host lives on branch `bun` as
the shipped reference and rollback (`openbot-host-mode bun`).

| | This host |
|---|---|
| Binary / RSS | **~31 MB arm64 binary · 23–28 MiB idle** (Bun host: ~450 MB settled) |
| Transport | Signal websocket → WebRTC answerer → Ed25519 auth → `rpc` / `events` / `files` channels |
| RPC | the app's `http.request` surface, dispatched by the `teamapi` router |
| Control | unix socket + `openbot-headless start\|stop\|restart\|status --json` |
| Agent | the external `opencode acp` process, provider `opencode` only — the agent is upstream, the host is ours |
| Verified by | `scripts/verify-go.sh` (gofmt, build, vet, hermetic tests, capability guard, arm64 cross-compile) + CI (`.github/workflows/go.yml`) |

The Bun host in the fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot) (branch
`headless-server-mode-0850`, pin `5bf596b5ad`, v0.88.0) is a **pinned dependency**: it is the protocol
reference this host was written against and the rollback path (`openbot-host-mode bun`), not a
second product. The overlay rule is checked by `scripts/check-host-sync.sh` — it may only add
files, with two known two-line browser patches (`src/backend/browser-cdp.ts`,
`src/backend/browser-host.ts`) and their changelog entry until they are upstreamed; any new
edited upstream file fails the check.

## Completion

Percentages below are the qualitative share of each area the host implements today. The
hard numbers: the Go host **announces 257 capabilities without an account and 266 when
signed in** (gate `--full` green, 2026-12-12), against a server-mode denominator of **294
codecs** (the 7 desktop-Electron-only codecs are excluded and itemised in
[`docs/go-parity-inventory.md`](docs/go-parity-inventory.md)); the parity ruler is `p9`
**124/135 (91.9%)** and `p10` **179/196 (91.3%)**. A capability is only advertised when a
real producer exists behind it — without one, the host answers honestly (400/404/empty) and
the inventory records it. The scope decisions (browser/takeover, sites, wallet,
phone-sender and live voice out of scope; media gated behind `OPENBOT_MEDIA_GATEWAY_*`; no
auto-update) are in
[`docs/go-scope-and-phone-2026-12-09.md`](docs/go-scope-and-phone-2026-12-09.md).

| Area | Done |
|---|---|
| Transport — Signal, WebRTC, Ed25519 auth, RPC, `events`, `files` | ~100% (brief) |
| Day-to-day chat — history/pagination, streaming, stop, retry, read state, queue | ~95% (brief) |
| Attachments — upload 100 MiB, download chunks, preview, delete | ~90% (brief) |
| Agents — create/edit/delete, model, memories, routines + scheduler, pins, threads, folders, session settings, limits | ~95% (brief) |
| Sidebar & UI state — folders, pins, colours, hidden agents, notification levels | ~100% (brief) |
| Search, reactions, message delete, pinned messages, "new chat" | ~95% (brief) |
| Threads / tasks / queue — branches, archived paging, task start/send/stop/close, queue→task | ~90% (brief; 15 agent-surface bugs audited 2026-12-09, 2 fixed — see issues) |
| Server config — usage, machine metrics, timezone, storage, cache/compaction, background processes | ~90% (brief) |
| Messaging — Slack/Discord/Telegram ingress, transport, files, approvals, MCP tools (`messaging_post`, `messaging_list_places`, `messaging_history`, `messaging_remember`, `messaging_forget_memory`) | ~95% (brief; WhatsApp linking still honest 400) |
| Channels, voice, browser, remote desktop | ~5% |
| **Overall — server-mode dump (no account)** | **257 capabilities** |
| **Overall — signed in** | **266 capabilities** |
| **Overall — parity ruler** | **p9 124/135 (91.9%) · p10 179/196 (91.3%)** |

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
| **Host** | unix socket + `/v1/status` JSON + the app protocol | the Go host in this repo (branch `go`); Rust is the archived blueprint (branch `rust`), Bun is the shipped host (branch `bun`) |
| **Model** | the agent's provider config | any provider/model |
| **Clients** | OpenBot protocol (v9/v10) | official mobile app, desktop app, another phone, CLI |

The Go host is **the server** (branch `go`, release `v0.3-go`); Bun stays as the protocol
reference and rollback (`openbot-host-mode bun`).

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
(cd module && zip -r ../OpenBot-Server.zip . -x '.*')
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
openbot-host-mode go       # the Go host is the server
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
| Rust host RSS (idle) | **~5 MB** (Bun host: 237 MB) — Rust branch, archived blueprint |
| Go host RSS (idle) | **41.5 MB RSS / 39.7 MB PSS** on the PC against the real 252 MB DB (Bun host: ~236 MB host; Electron desktop: 1,112 MB PSS) — see [Benchmarks (PC)](docs/benchmarks-pc-2026-12-09.md) |
| Host tree RSS (with the agent) | 686–883 MB, oscillating, no leak (threads 21→13, fds 32–41→32) |
| Idle CPU | 0.1–0.5 % of 8 cores |
| Device free RAM | 423 MB → 2.85 GB after freeing caches |

Tested on: **POCO X7 Pro 5G** (`2412DPC0AG`, `rodin`) · Dimensity 8400-Ultra · 12 GB ·
Android 17 · KernelSU Next · Arch Linux ARM chroot · Bun 1.4.5. Other roots/runtimes are
expected to work the same — the contracts are shell + socket, nothing vendor-specific.

## What does not work yet

Honest list; each item is a missing route or channel, not a bug. The prioritised queue,
with the routes and the effort behind each item, is in [ROADMAP.md](ROADMAP.md) and in the
agent-surface bug audit of 2026-12-09 (see the issues labeled `go`).

- **WhatsApp linking** — honest 400, no Baileys runtime yet.
- **Live voice / Codex** — removed from scope by the owner (2026-12-08): the Codex realtime
  endpoint answers 404 for this account. The four routes answer honest 400, like Bun with
  the flag off. Provider is `opencode` only.
- **Long tail — ~270 of 294 v1 codecs** — admin/host, memories, folders, limits,
  instructions, backup models, channels, desktop/browser, CRM/email/workflows/credits/
  mailbox. Whether "100%" means the brief's P0–P4 scope or full codec parity is an open
  scope question for the owner.
- **Bun fixture / real device turn** — data-compatibility proof against real Bun bytes is
  still pending; no deploy or restart of the device happens from here.
- **Agent-surface bugs (audited 2026-12-09)** — 15 found, 2 fixed; the rest are tracked as
  issues, worst first: `closeTask` not stopping the running turn, `agent-tasks/list` fixed
  limit 1 (Bun: 4), `queuedMessages` always empty, `agents-changed` never emitted, queue
  list under the wrong task, `PromoteQueued` failing for attachments-only deliveries.
- **Remote desktop / `desktop` channel** — a headless host has no screen to share, and the
  capability is not advertised, so the app hides the screen.
- **Browser control** — the host exposes an empty tab list and does not advertise
  `browser-control`.
- **Routine extras and chat niceties** — routine flows/results/run-command, plan cards and
  queue UI details are served; notification rules are still missing (they only make sense
  with push).
- **Host key rotation and instance transfer** — key rotation is blocked on the keystore
  decision, and instance transfer (`apply` is destructive) needs the owner's decision; both
  stay unannounced until then.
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
- **Arch Linux ARM**, **Go**, **Rust**, **Bun**, **Docker/Podman**, **Termux** — the runtimes.
- Implementation and testing: **DeiviCel** ([@Deivisan](https://github.com/Deivisan)).

Not affiliated with the OpenBot maintainers.

## License

MIT — see [LICENSE](LICENSE). Upstream OpenBot keeps its own license; the official artwork is
used for identification, not relicensed.
