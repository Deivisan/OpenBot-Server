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

## Team-API surfaces wired in the fork (wave 2)

This repository drives the host; it does not fake what the host lacks — the panel only shows
what actually exists. The surfaces below are wired in the fork
(`Deivisan/openbot`, branch `integration/wave2`, on top of the sync pin `cc0641efd4`);
**device deploy follows the gate suite** — nothing here is claimed deployed until the
orchestrator's final gates run. "Wired" means the route exists and answers the contract
shapes; the right column is what remains honest about each one.

| Front | Surface wired in the fork | Honest remainder |
|---|---|---|
| #12 skills + skill-learning | Local/managed skills in `AgentService`, skills on the team API, skill-learning preference and review callbacks (`issue/12-skills: d90ab00596, 8777a55dd0, 46ea39c873`) | **Not merged yet** — still on `issue/12-skills`, merge into `integration/wave2` in progress. Install-from-template (#18) depends on this landing first. |
| #13 vault + password managers | Local vault plus Bitwarden / 1Password / Proton Pass connectors | No real account has been exercised against the device yet; until then the vault is proven hermetically, not against a live provider account. |
| #14 connectors + messaging | GitHub connector, messaging drivers (Slack / Discord / Telegram / WhatsApp) and channels | No account is linked on the device (no WhatsApp number enrolled); drivers answer, but nothing is connected to a real workspace until credentials are provisioned. |
| #16 voice | Voice transcription: cloud STT (Groq / ElevenLabs) and an honest local-IPC adapter when no native addon is present | No STT key is provisioned on the device, so cloud transcription is unwired in practice. TTS has an adapter ready but **no team-API consumer route** — it is not announced. |
| #17 push | End-of-turn push via the central relay, with registration and logged send failures | Delivery depends on the relay and a registered device token; without enrolment the sender logs the failure instead of pretending to deliver. |
| #18 extras | Dashboard / sidebar pins and layout, library folders, agent templates with preview-publish, agent import and Hermes import | Template install-from-template flows depend on #12 (above); everything else is hermetic until a device pass. |

Still out of scope here, unchanged: remote desktop and the browser engine (see the #15
section above — not repeated). MCP wiring and storage/attachments remain host-side concerns
of the fork, not of this repository.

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
