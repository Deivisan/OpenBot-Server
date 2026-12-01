# Changelog

## 0.3.0 — 2026-11-30

**Positioning: the phone is the server, the panel is an adapter**

- README and landing rewritten around what this actually is: the OpenBot host runs *on the
  device*; clients (official app, desktop, CLI) connect **to the phone**; the KernelSU panel is
  one more control surface, not the product.
- New `docs/access-and-control.md`: four access levels (full root · ADB/bridge shell · isolated
  Termux · container), a capability matrix, an allow-list wrapper example and multi-bot
  isolation.
- **No version pinning anywhere**: any root manager, any distro, any Bun version, any model
  provider, any host implementation that speaks the CLI + socket contract.
- `docs/architecture.md` rewritten as adapters + contracts (runtime, root, control surface,
  host, clients) with a section on extending each one.
- `docs/limitations.md` separates **renderer** (none, by design) from **device automation**
  (works, up to the access you grant).

**Official art**

- `webroot/icon.png` is now the official OpenBot app icon (resized), and `docs/assets/` carries
  the official vector + raster with attribution to nightly-labs/openbot.

**Modularity**

- Panel accepts `window.OPENBOT_CONFIG = { module, ctl, state }` — it works under any module id
  and state dir.
- `post-fs-data.sh` / `service.sh` honour `OPENBOT_MODULE_STATE`.
- `module.prop` description no longer implies a specific root manager or version.

## 0.2.0 — 2026-11-30

**Panel**

- Actions (`on`/`off`/`restart`) answer in **~31 ms** and run in the background;
  the panel watches the real stages and shows them ("parando o host… 1s" →
  "subindo de novo… 4s" → "Online") with an indeterminate progress bar, an
  elapsed chip and a shimmering button — no more silent click that "only acts at
  the end".
- CPU is reported as a 0–100 % share of all cores (166 % was a visual bug) and
  shows one decimal under 10 %.
- Animations and micro-feedback: staggered card entrance, value bump on change,
  pulsing state orb, sweep on the busy button, toast transitions, skeleton
  shimmer before the first data, `prefers-reduced-motion` respected.
- Logs panel has a header, a close button and shows the last action result.
- First paint from the last known values; footer shows the real status latency.

**Controller**

- `--bg` for `on`/`off`/`restart` + `openbotctl action` (last action result).
- `status` with the host stopped: **4 s → 0.06 s** (`bun_pid` no longer runs
  `cat` on every `/proc/<pid>/comm`).
- CPU sampling no longer sleeps 0.5 s per call (previous sample cached in
  `/run/openbot-headless/cpu.cache`).
- Host log is append-only with rotation and records `host saiu rc=N`.
- Unprivileged mode (`OPENBOT_HEADLESS_ALLOW_UNPRIVILEGED=1`) for Termux.

**Reliability**

- Watchdog double-checks before respawning (a start can take 45 s before the
  socket answers) — no more two hosts at once.
- `service.sh` starts the watchdog even when the boot start failed.
- `uninstall.sh` stops the host through `openbotctl off` (chroot or `/proc`) and
  kills the watchdog with TERM then KILL.

**Fixes**

- `host_tree_rss_mb` counted only direct children (missed `opencode serve`).
- `to_json` emitted an empty key for lines without `=`.
- `json_out` did not escape backslashes → invalid JSON broke the panel.
- `restart --json` reported `ok=1` even when the start failed.
- `logs abc` broke `tail`.
- Stopping without the chroot killed only `bun` (orphaned `opencode acp/serve`).
- `post-fs-data` only `chmod +x` on one script.

**New**

- `container/` — Dockerfile + compose (Docker and Podman).
- `termux/` — native install, no root.
- `docs/` — architecture, measurements, limitations, Bun vs Rust.

## 0.1.0 — 2026-11-30

- First versioned release: KernelSU Next module + `openbot-headless` controller +
  panel with power control, live memory/CPU/swap/battery/temperature, account,
  logs and auto-start.
- `manual-stop` marker, watchdog, boot service, `liberar-ram.sh`, `openui.sh`.
