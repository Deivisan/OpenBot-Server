# Known limitations

These are intentional. If something here looks like a bug, read the reason first.

## By design

- **No browser.** The headless host has no renderer: `browser-control` and
  `browser-view` do not exist, there is no remote screen and no way to "open a
  page". Anything that needs a visible page — scraping through a real window, a
  screenshot of a site, a UI automation flow — will not work. This is the whole
  point: not loading a renderer is what makes the host affordable on a phone.
- **No desktop UI.** The panel is the KernelSU WebUI. There is no window to mirror,
  and no Electron in this path (`openbot-up mode electron` remains available in the
  author's private setup, not part of this repo).
- **No screen mirroring.** The phone's display is never captured.
- **Connectors, MCP wiring, storage/attachments and voice** are upstream work in
  progress. This repository does not implement them; the panel only shows what
  actually exists (it never fakes a button).

## Environment limits

- **Root is required** for the KernelSU module path (KernelSU Next v3.4.2 tested).
  The container and Termux paths do not need root, and do not need the chroot.
- **The chroot is required** for the module path: `/data/arch` with a working
  Arch Linux ARM and the OpenBot checkout. Without it the panel still answers
  (it reads `/proc`) but cannot start the host.
- **Docker/Podman on the phone itself** needs kernel namespaces that stock Android
  kernels do not expose. Use the container on a PC/server, and the module or
  Termux on the phone.
- **Termux has no root**: `openbot-headless` works, the KernelSU panel does not.

## Behaviour worth knowing

- `loadavg` on MediaTek devices sits around 20 even when idle: kernel threads
  (`wdtk-*`, `mitee_worker`, `cmdq_buffer_usage`, …) stay in `D` state and Linux
  counts them. Look at `%Cpu(s) idle` or `/proc/pressure/cpu`.
- **CPU is 0–100 %** across all cores. If you see 166 % anywhere, it is a bug —
  report it (that was fixed in 0.2.0).
- **Stop is sticky.** "Desligar" writes `manual-stop`; the host will not come back
  on boot, login or watchdog until you press "Ligar".
- **The watchdog is not a supervisor of a broken setup.** If the chroot is not
  mounted it stays quiet instead of logging an attempt every minute.
- **First paint may be stale by a few seconds.** The panel renders the last known
  values from `localStorage` and then refreshes; the footer shows the real latency.
