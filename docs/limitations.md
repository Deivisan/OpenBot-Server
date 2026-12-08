# Known limitations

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

## Remote desktop and browser on the headless host (issue #15 resolution)

- **Remote screen is not wired, by evidence, not by omission.** The upstream
  `RemoteScreenGateway` needs Sunshine/Moonlight runtime binaries and captures the screen
  through KMS/X11/Wayland. The reference device (POCO X7 Pro, rodin) Arch chroot has neither:
  no Sunshine binary ships in `provider-runtimes`, and there is no display server to capture
  from — the host is a server process (openbot user), not an Android app holding a
  MediaProjection session. Announcing `remoteScreen` without a capture source would be a
  dead capability, so the option stays unset. The follow-up is an Android-side capture
  companion (the scrcpy/virtual-display path already used by NetHunTech's VirtualDisplay-MCP)
  feeding the host; tracked as its own issue.
- **Browser stays an honest refusal.** `HeadlessBrowserHost` returns the contract shapes
  (`{sessions: []}`, `{tabs: [], activeTabId: null}`) and refuses actions with a clear error —
  never a crash, never an empty 200 pretending to work. The Electron browser engine is not
  ported (RAM decision). The browser path is an OpenCode-Rodin extension driving an external
  Chrome over CDP; tracked as its own issue in the Rodin repo backlog.

## Device automation: depends on access

| Level | Can drive the phone? |
|---|---|
| Full root | yes — `am`, `input`, `screencap`, `dumpsys`, files, services |
| ADB / Shizuku-style shell (uid 2000) | yes for device control; no access to other apps' data |
| Termux (app uid) | no `am`/`input`; own APIs only (notifications, clipboard, sensors) |
| Container | no |

Full matrix: [`access-and-control.md`](access-and-control.md).

## Not implemented here (upstream work)

Connectors (WhatsApp/Telegram/Discord), MCP wiring, storage/attachments, voice and vault are
OpenBot-side features. This repository drives the host; it does not fake what the host lacks —
the panel only shows what actually exists.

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
