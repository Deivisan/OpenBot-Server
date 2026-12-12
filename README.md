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

**[Landing (EN)](https://deivisan.github.io/OpenBot-Server/) · [(PT-BR)](https://deivisan.github.io/OpenBot-Server/pt-br.html) · [Architecture](docs/architecture.md) · [Access & control](docs/access-and-control.md) · [Measured](docs/measured.md) · [Bun vs Rust](docs/rust-vs-bun.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)**

**Status: 135 capabilities advertised in `GET /v1/compatibility` (guard PASS,
135 capabilities / 248 routes, 2026-12-12).** 38 contract routes of the official
v0.88.0 release (41 of upstream `main`) have no Rust dispatch arm and stay
unadvertised. Local PC gates ran green on 2026-12-12: **723 release tests**,
Clippy, remote e2e with **463 extras**, and AArch64 musl/GNU smoke + ACP under
QEMU; the official client decoder accepts the explicit list with no baseline
expansion. Remote GitHub Actions has not been re-run. Version of record:
**0.0.5** (Cargo workspace, `module/module.prop`, and the local AArch64 bundle);
published release binaries remain 0.0.4. **The final AArch64 binary already ran
on the phone in an isolated runtime** (4,836 KiB PSS, Go host untouched); what
remains is the official-app pairing, radio, Doze and reboot gate — see
[`docs/android-arm64-validation.md`](docs/android-arm64-validation.md) and the
ready-to-run [`docs/android-astra-handoff.md`](docs/android-astra-handoff.md).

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

## The host on this branch is 100% Rust

This branch ships the Rust host: [`rust/openbot-headlessd`](rust/openbot-headlessd).
It is what pairs with the app, streams chat, moves attachments and answers the panel. There is
no Bun runtime in its server path.

**Hosts and branches (2026-12-11).** This branch (`rust`) carries the Rust host,
the host of record for this tree. It is not the only host implementation in the
project: the Bun host lives in the pinned fork (protocol reference and rollback,
`openbot-host-mode bun`), and a separate Go host exists on the diverged `go`
branch — it is not in this tree, is not merged, and no merge/archival decision
is recorded yet; its development was paused by the owner on 2026-12-09 while
focus is on `rust`. The repository has several branches (`master`, `rust`,
`go`, `bun`, `main`, topic branches); no document should claim a single
`master` branch. CI state, honestly: GitHub Actions previously confirmed only
3 of 8 Rust crates (core, queue, signal) by parts and the Claude review's
`cargo check` covered 6 of 8; the **2026-12-12 local review** ran the full
workspace suite (723 tests), Clippy, the remote e2e and AArch64 musl/GNU
smoke + ACP green on the owner's PC. Remote Actions was not re-run, so no
remote gate is claimed green for this commit. See
[`docs/README.md`](docs/README.md) for which documents are living vs snapshots.


| | This host |
|---|---|
| Binary / RSS | **AArch64 musl static: 14,401,880 B** (`91b59144…337a3`); GNU/glibc: 15,162,496 B; x86_64 release: 17,423,232 B. Host PSS measured on the PC with a **fake** ACP: 9.5 MiB idle, 16.9 MiB during a turn, 9.9 MiB after the 900 s idle reaper. The real OpenCode agent is heavier and was **not** measured on the phone (see `docs/measured.md`) |
| Transport | Signal websocket → WebRTC answerer → Ed25519 auth → `rpc` / `events` / `files` channels |
| RPC | the app's `http.request` surface, dispatched in `src/rpc.rs` |
| Control | unix socket + `openbot-headless start\|stop\|restart\|status --json` |
| Agent | the external `opencode acp` process — the agent is upstream, the host is ours |
| Verified by | `scripts/verify-headless.sh` (build, unit tests, contract, ACP, offline remote e2e) plus the 2026-12-12 suite: 723 release tests, Clippy, 463 e2e extras, ARM64 musl/GNU smoke + ACP. Local green; remote CI not re-run; phone gate pending (`docs/android-astra-handoff.md`) |

The Bun host in the fork [`Deivisan/openbot`](https://github.com/Deivisan/openbot) (branch
`headless-server-mode-0850`) is a **pinned dependency**: it is the protocol reference this host
was written against and the rollback path (`openbot-host-mode bun`), not a second product. The
overlay rule is checked by `scripts/check-host-sync.sh` — it may only add files.

## Completion

Measured numbers only — no daily-use / every-screen percentage is published
anymore (see [Superseded figures](#superseded-figures)). Current recount:
2026-12-12 against the official `v0.88.0` contracts (and `upstream/main`):
**135 advertised**, guard PASS 135/248; **38 of 609** contract routes (41 of
610 on main) have no matching Rust dispatch arm and stay unadvertised. The
older 570/587 and 191/195 figures were measured 2026-12-11 at `0cfe876`
against the pinned fork before the wire fixes; they are kept as dated history,
not presented as current measurements.

Method: the `capabilities` array is counted directly in
`rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs` (`GET /v1/compatibility`
handler); dispatch arms are counted with the same match-arm parsing as
`scripts/check-capability-routes.py`, applied to `dispatch_part1`–`4`
(`dispatch_http` itself holds no arms — it tries the four parts in order);
contract routes come from the official `packages/contracts/src`. A capability
is only advertised when every route behind it exists.

| Measure | Count |
|---|---|
| Capabilities advertised in `GET /v1/compatibility` | **135** (2026-12-12) — 122 names ending in `-v1` + 13 non-`-v1` (10 markers — `media-attachments`, `eml-attachments`, `zip-attachments`, `mp4-attachments`, `svg-attachments`, `any-file-attachments`, `conversation-pagination`, `agent-runtime-snapshots`, `conversation-unread`, `agent-activity` — plus `local-providers`, `local-providers-v2`, `local-providers-v3`). Guard PASS (135 capabilities, 248 routes). Was 134 after fix phase 2, 147 before |
| Dispatch arms (`dispatch_part1`–`4`) | **716** (method, path-template) pairs parsed by the guard; 135 advertised capabilities |
| Contract routes with a matching dispatch arm | **571 / 609** distinct (method, template) pairs of official `v0.88.0` (**93.8%**); **38 without**. On `main`: 569 / 610 (41 without). Structural match only — it does not prove payloads or producers |
| v1 codecs fully dispatched | **191 / 195** with attributed contract routes (**97.9%**) — last recount 2026-12-11 at `0cfe876`, not re-run |
| Useful coverage | ~50–55% — estimate from 2026-12-08, not re-measured; the served count above counts honest-400/empty-shape arms as served, so it is not a useful-coverage figure |
| Local PC suite | **723** release tests, Clippy `-D warnings`, remote e2e **463** extras, AArch64 musl/GNU smoke + ACP under QEMU (2026-12-12) |
| Phone gate | **pending** — the only validation not done; procedure and prompt in [`docs/android-astra-handoff.md`](docs/android-astra-handoff.md) |

What is missing is listed under [What does not work yet](#what-does-not-work-yet); a capability
is only advertised in `GET /v1/compatibility` when the route behind it exists, so the app hides
what this host cannot do instead of failing in front of the user.

### Superseded figures

Retired 2026-12-10, kept here so the history is not silently rewritten:

- **"85% of daily use / 63% of every screen"** (former header) and **"~90% / ~75%"**
  (former Completion table, 2026-12-08), including the per-area percentages
  (Transport 90%, chat 95%, attachments 85%, agents 94%, sidebar/UI 100%,
  search 99%, threads/tasks ~95%, server config ~90%, channels/voice/browser/
  desktop 5%): **no reproducible measurement** — estimates, retired, not
  replaced by new percentages. The measured counts above are the replacement.
- **"118 capabilities"** (former header/table, 2026-12-08): stale — the count
  was already **135** at the 2026-12-08 audit; 118 predates the Rust 100%
  migration landing providers/MCP/skills admin and host admin.
- **2026-12-08 audit figures kept as history: 526/749 routes (70.2%),
  146/294 codecs (49.7%).** The numerator **146 reproduced exactly** at HEAD
  `bea0a5a` (2026-12-10 recount) and is **191** at this HEAD; the denominators
  **749 and 294 never reproduced** with the repo's own guard method (this
  recount: 587 distinct contract routes, 195 v1 codecs with attributed routes
  — see `AGENTS.md`). The old denominator **274** counted 79 capabilities with
  no parsed contract route; the guard method attributes routes to 195 v1
  codecs. They stay as the audit's figures, not as current measurements, until
  an audit re-derives them.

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
- **Everything published for users is English.** Code, comments, commit messages, issues, pull
  requests, release notes, `CHANGELOG.md`, this README and the living reference docs
  (`docs/README.md` lists which). Internal operations/handoff/audit documents may be PT-BR
  (they are written for the owner, e.g. `docs/compile-handoff.md`, `docs/REPOS.md`,
  `docs/RELEASES.md`, dated audits) — that is the policy, not drift. Mirrored documents stay in sync:
  [`README.pt-BR.md`](README.pt-BR.md), [`docs/pt-br.html`](docs/pt-br.html),
  [`module/README.pt-BR.md`](module/README.pt-BR.md).

Every new user-facing string ships with an English translation in the panel's `I18N` table.

## Install (the Rust host)

The install below builds and installs the **Rust host from this branch**.
Prerequisites: a Rust toolchain (pinned in `rust-toolchain.toml`), a C
compiler (`cc` — the bundled SQLite in `rusqlite` is compiled from C), `git`,
and the external ACP agent (`opencode`) the host spawns. Full build/validation
order, including the commit pin: [`docs/compile-handoff.md`](docs/compile-handoff.md).

### A. Phone as the server, with the panel

Two artifacts: the KernelSU ZIP (panel) and the chroot bundle (host +
controller). To package locally, see
[`docs/android-arm64-validation.md`](docs/android-arm64-validation.md).

```sh
# on the PC, with the AArch64 binary already built
sh scripts/package-android.sh rust/openbot-headlessd/target/aarch64-unknown-linux-musl/release/openbot-headlessd ./dist
# inside the Arch chroot (as root)
tar -xzf openbot-server-0.0.5-android-aarch64.tar.gz
cd openbot-server-0.0.5-android-aarch64 && sh install.sh   # daemon + controller + mode switch
openbot-host-mode status
openbot-headless start
openbot-headless status --json
# install the KernelSU ZIP separately (through the module manager)
sh /data/adb/modules/OpenBot/bin/openui.sh
```

Or build inside the chroot:

```sh
git clone -b rust https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server
(cd rust/openbot-headlessd && cargo build --release && sudo sh install.sh)
openbot-headless start
openbot-headless status --json
(cd module && zip -r ../OpenBot-Android-Server.zip . -x '.*')
```

`install.sh` in `rust/openbot-headlessd/` installs the built
`openbot-headlessd` binary to `/usr/local/bin/` (it takes an explicit binary
path as `$1`, e.g. a release/CI artifact, instead of building). The module does
not require a specific KernelSU version — it needs a root manager that runs
module scripts and (for the panel) the KernelSU-style WebUI bridge. Without
that bridge the panel is simply not available; everything else keeps working
from a shell.

If the phone already has a **go-capable** `openbot-host-mode` (the DeiviCel
case), do not run the tarball's `install.sh`: it would overwrite that script
with the Rust-branch version, which does not know `go`. Copy only
`openbot-headlessd` and `openbot-headless` and keep the installed host-mode —
see [`docs/android-astra-handoff.md`](docs/android-astra-handoff.md).

### B. Phone/desktop as the server, no panel

```sh
git clone -b rust https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server
(cd rust/openbot-headlessd && cargo build --release && sudo sh install.sh)
openbot-headless start
openbot-headless status --json
```

### C. Container / Termux (legacy Bun-host paths — not the Rust host)

`container/` and `termux/` predate the Rust host and run the Bun host from the
old layout; they do **not** install `openbot-headlessd`. They stay for the
rollback/reference path only — do not use them to install the Rust host.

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
| Rust host RSS (idle) | **5 MB early host (2026-12-06); current host not measured on this phone.** PC fake-ACP PSS on 2026-12-12: 9.5 MiB idle, 16.9 MiB in a turn. The real-agent phone run is the pending gate (Bun host: 237 MB then) |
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
- **Routine extras and chat niceties** — routine flows/results/run-command, plan cards and
  queue UI details are served; notification rules are served too (4 routes) but not
  announced — they only make sense with push, and this host has no push sender yet.
- **Host key rotation and instance transfer** — key rotation is blocked on the keystore
  decision, and instance transfer (`apply` is destructive) needs the owner's decision; both
  stay unannounced until then.
- **Voice (live)** — the routes exist but answer honest 400 (no voice engine, no
  audio path); the live-voice account is always null. None of the voice
  capabilities is announced. Side questions are real and announced
  (`side-question-v1` + `side-question-threads-v1`: a disposable tool-less agent
  process answers out-of-band), as is context compaction (`context-compact-v1`,
  host-side handoff rotation).
- **Agent waits** — `agent-waits-v1` list/cancel are served but not announced:
  a wait is opened only by the agent's `openbot.await_event` tool, which this
  host does not expose, so there is no producer.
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
