# Known limitations

> **Validation status (2026-12-12):** the PC side is validated (723 release
> tests, Clippy, remote e2e 463 extras, AArch64 musl/GNU smoke + ACP). The
> final host binary also ran on the phone in an isolated runtime (4,836 KiB
> PSS), with the Go host untouched. The items below are **product limits or
> deliberate scope**, not untested PC code. The remaining gate is the official
> app pairing/radio/Doze/reboot:
> [`android-astra-handoff.md`](android-astra-handoff.md).

Separate two things that are easy to confuse:

- **renderer** — a GUI: Electron window, browser view, a desktop interface. The host has none.
- **device automation** — acting on the phone: launching apps, sending input, capturing the
  screen, reading state. That works, and it depends on the access level you grant.

## By design: no renderer

- **No desktop UI.** No Electron window, no remote screen, no VNC-style mirror.
- **No browser engine.** `browser-control` and `browser-view` do not exist in the headless host:
  there is no page to render, so nothing that needs a visible page works.
- Removing the renderer is the reason the phone can be a server at all: no GPU, no compositor,
  no UI process.

## Device automation: depends on access

| Level | Can drive the phone? |
|---|---|
| Full root | yes — `am`, `input`, `screencap`, `dumpsys`, files, services |
| ADB / Shizuku-style shell (uid 2000) | yes for device control; no access to other apps' data |
| Termux (app uid) | no `am`/`input`; own APIs only (notifications, clipboard, sensors) |
| Container | no |

Full matrix: [`access-and-control.md`](access-and-control.md).

## Served as honest shapes vs still absent

Round 2 (2026-12-11) changed what this section used to say: connectors, MCP
admin, storage and vault are now *served* — as honest shapes, not full
surfaces. A route can answer its codec's empty shape (`[]`,
`{enabled: false}`) where the empty state is true, or an honest 400 where
the host has no producer behind the route (the four shapes are defined in
"Honest shapes" in [`rust-remote-protocol.md`](rust-remote-protocol.md)).
An arm existing is not a claim of a full surface, and the route counts in
[`measured.md`](measured.md) count honest-400/empty-shape arms as "served".
What round 2 added, family by family, is in the "Round 2 surfaces" table in
[`rust-remote-protocol.md`](rust-remote-protocol.md).

Still absent, only partly served, or served with a caveat — no arm, an honest 400/404 with no producer behind it, or a real surface whose limits are the ones named:

- **Push sender** — `push-notifications/android-registration` answers an
  honest 400; the host has no push sender.
- **Live voice engine** — no audio pipeline; voice-model admin routes exist
  only as honest shapes.
- **Keystore** — no secret storage; `host-key-rotation` answers an honest
  400 and is never announced.
- **Instance transfer `apply`/import** — out of scope by owner
  decision (the `apply` is an additive, irreversible merge). `summary`
  and the export v1 are served but **not announced**: real counts
  (tables and filesystem), export without settings — asking for
  settings, history, channel data or server prefs is refused per
  request (400), and the avatar is the one `userData` file that does
  enter the package.
- **Telegram / watch relay** — wrong layer: served by the relay
  (`remote/api`), not by the Team API the host serves.
- **Context compaction** — no longer an honest 400: `context-compact-v1`
  is served and announced as a host-side handoff (rotate the session,
  seed the new one with the history rendered from the database, 32k
  character budget). `compact-task` refuses 409 only for an open task;
  invalid bodies are 400 and unknown tasks 404. The channel
  `compact-availability` route is served but not announced, and its
  `available` value is a constant `false` (since `d181a3e`): no host
  gate or channel state flips it, because this host has no per-agent
  channel context threads for channel compact to compact. It stays
  `false` until channel compact exists.
- **NEAR wallet** — `near-wallet-v1` (16 routes) answers an honest 400; no
  NEAR Intents SDK, gateway, passkey or encrypted state on this host. The
  Bun headless also answers 400 here (R3-A6).
- **Side question** — no longer an honest 400 either: `side-question-v1`
  (and `side-question-threads-v1`) are served and announced, via a
  second, disposable `opencode acp` process — tool-less, permission
  requests answered cancelled during the run, process killed at the
  end — so the shared session history is not polluted and nothing
  persists in the conversation (R3-A17, superseding R3-B2). It is still
  not the Bun's direct provider profile client; it is a throwaway ACP
  process per question.
- **Browser engine** — by design (see above); `browser-control` and
  `browser-view` do not exist in the headless host.

## Environment

- **Root is optional, module is optional.** The panel needs a KernelSU-family manager with a
  WebUI bridge; the host does not. Termux and the container need no root at all.
- **Docker/Podman on the phone itself** needs kernel namespaces a stock Android kernel does not
  expose. Use the container on a PC/server; the phone uses the module or Termux.
- **Wireless debugging resets on reboot** — a "controlled access" setup needs a re-pair (or a
  bridge app that keeps the shell).
- **`loadavg` lies on MediaTek**: `wdtk-*`, `mitee_worker`, `cmdq_buffer_usage` and friends stay
  in `D` state, and Linux counts them. Use `%Cpu(s) idle` or `/proc/pressure/cpu`.
- **No version pinning anywhere.** If a piece is missing (no chroot, no bridge, no root), the
  feature that needs it disappears — the rest keeps working.
