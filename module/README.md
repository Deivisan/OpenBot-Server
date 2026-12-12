# KernelSU-family module — OpenBot Server

A **panel adapter** for the headless OpenBot host. The host runs on the phone; the panel is one
of several ways to manage it (shell, action button, control socket and your own client do the
same).

## Versions

The module and the host version independently:

| Piece | Version |
|---|---|
| KernelSU module (panel + lifecycle) | **0.4** (versionCode **40**) |
| Rust host shipped by this tree | **0.0.5** |

The panel's pill is the module version; the `host` chip is the running implementation and its
version (for example `rust 0.0.5`). Do not use one number for the other.

## What it is not

- It is **not** the product and **not** the only way to control the bot — it only wraps
  `openbotctl`, which you can call by hand.
- It is **not** tied to a specific KernelSU version. It needs a root manager that runs module
  scripts; the WebUI panel additionally needs the KernelSU-style WebUI bridge (`ksu.exec`).
  Without the bridge you lose the panel, never the host.
- It does **not** add a browser or a desktop renderer. Device automation (intents, input,
  captures) is a different thing and comes from the access level you grant.

## What it gives you

- Power card: **Ligar / Desligar** (stop asks for confirmation and is sticky — it survives
  reboots and logins).
- Device health card: phone RAM used/free/percent, OpenBot tree RSS split into host and agent,
  CPU as 0–100 % of all cores, threads, load, CPU and battery temperature, battery percentage
  and charging state, plus a health dot with phone-calibrated thresholds.
- Agent/account rows: agent implementation and state, model, server, masked email and the
  simultaneous-agent limit.
- **Reiniciar**, **Logs** (follows the active host log, Rust or Bun), **Auto: on/off** (boot).
- Actions answer immediately; the panel shows every stage it observes and paints from the last
  known values before the first refresh.

## Panel languages

The panel opens in **PT-BR** and carries a **PT | EN | ZH** switch in the header. The choice
follows `window.OPENBOT_CONFIG.lang` → the saved preference (`localStorage`, key
`openbot.lang`) → `navigator.language` → `pt-BR`, and every new string must land in the `I18N`
table with its English and Chinese translations. Besides the static text, the dynamic
status/action strings and number formatting (decimal comma in PT, dot in EN/ZH) go through the
same helpers, so the languages stay complete and readable.

Repository convention: everything published is English, the interface is PT-BR. See
[`../CONTRIBUTING.md`](../CONTRIBUTING.md#language).

## Files

```
module.prop        id · name · version · webuiIcon/banner
post-fs-data.sh    repairs webroot owner/mode/SELinux context (blank page = bad context)
service.sh         boot: start host + watchdog
action.sh          KernelSU "Action" button -> openbotctl diag
uninstall.sh       stops host and watchdog before removal
bin/openbotctl     single entry point (status/on/off/restart/logs/autostart/action/diag/version)
bin/watchdog.sh    respawns the host (respects manual-stop / Auto, never races a start)
bin/openui.sh      opens the panel with the intent extras WebUIActivity requires
bin/openbot-run    allow-listed root wrapper for tap/open/shot/battery
bin/selftest.sh    read-only post-update checks (chroot, controller, active host, socket)
bin/liberar-ram.sh frees RAM (kill-all + drop_caches), prints before/after
bin/restart-watchdog.sh  leaves exactly one watchdog running
webroot/           index.html + icon + banner (the panel; official OpenBot icon)
```

## Install

```sh
zip -r OpenBot-Server.zip . -x '.*'
# KernelSU-family manager -> Modules -> Install -> reboot
sh /data/adb/modules/OpenBot/bin/openui.sh     # or the module card
```

Everything is configurable: `OPENBOT_MODULE_STATE` (state dir), `ARCH_ROOT` (chroot path),
`OPENBOT_HEADLESS_ENTRY` (controller path), and in the panel
`window.OPENBOT_CONFIG = { module, ctl, state }` for a different module id.

## Host mode

The default host is the Rust `openbot-headlessd` **0.0.5** this repository ships
(`OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd` in
`/etc/openbot-headless.conf`). Switch with `openbot-host-mode rust|bun|status`:
`bun` is the rollback — the fork's `packages/server-headless`, kept as the
protocol reference (see [`../docs/REPOS.md`](../docs/REPOS.md)). If the device
already has a **go-capable** `openbot-host-mode`, the module still recognizes the
`openbot-go-hostd` process and reports `host_impl=go`; it does not ship or switch
to the Go host.

The chroot bundle seeds `/etc/openbot-headless-rust.conf` and
`/etc/openbot-headless-bun.conf` and selects Rust on a fresh install.
Upgrades preserve the active mode. The KernelSU ZIP does not contain the
chroot runtime. See [packaging and validation](../docs/android-arm64-validation.md).

## State

| Path | Meaning |
|---|---|
| `/data/adb/openbot/manual-stop` | stopped by the user (sticky) |
| `/data/adb/openbot/autostart` | `1`/`0` — Auto button |
| `/data/adb/openbot/module.log` | boot, repairs, watchdog actions |
| `/data/adb/openbot/last-action.json` | result of the last background action |
| `/data/adb/openbot/webui.log` | panel diagnostics (opened / errors / actions) |

## WebUI bridge notes (KernelSU family)

Measured against the KernelSU-family implementation available at the time of writing:

- The activity requires the extras **`id`** and **`name`**; without them it calls
  `finishAndRemoveTask()` immediately (looks like "the interface doesn't open").
- `ksu.exec(cmd)` with **one** argument is synchronous and returns only the **last line** of
  stdout (`ShellUtils.fastCmd`). Always use `ksu.exec(cmd, '{}', cb)`.
- The page is served from `webroot/` through the root shell — a wrong SELinux context
  (`system_file`) or mode shows a **blank** page.

If another manager implements a different bridge, keep `openbotctl` in the loop: it is the only
part the panel needs, and it works from any shell.

## Art

`webroot/icon.png` is the **official OpenBot app icon** (resized), used to identify the project
this module serves. OpenBot name and artwork belong to
[nightly-labs/openbot](https://github.com/nightly-labs/openbot); see `../LICENSE`.

## License

MIT for the module and scripts. Upstream OpenBot keeps its own license.
