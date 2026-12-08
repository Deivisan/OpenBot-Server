# KernelSU-family module — OpenBot Android Server

A **panel adapter** for the headless OpenBot host. The host runs on the phone; the panel is one
of several ways to manage it (shell, action button, control socket and your own client do the
same).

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
- Live device RAM (used/total/free), host tree RSS, CPU as 0–100 % of all cores, load, threads,
  swap, battery, temperature, core count.
- Account: email, server, remote state, last Signal message.
- **Reiniciar**, **Logs**, **Auto: on/off** (boot).
- Actions answer in ~30 ms; the panel shows every stage it observes, and paints from the last
  known values before the first refresh.

### Metrics for scrapes

`openbotctl metrics --json` prints **one line** of JSON with numbers only — built for healthchecks,
Prometheus-style scrapers and CI:
`{"ram_total_mb":…,"ram_used_mb":…,"ram_pct":…,"swap_used_mb":…,"rss_mb":…,"threads":…,"cpu_pct":…,"load1":…,"battery_pct":…,"temp_c":…,"cores":…}`.
Without `--json` it prints the same fields as `key=value` lines. It reads `/proc` only (never enters
the chroot): device fields come from `host_metrics`, `rss_mb` is the host **tree** RSS
(`host_tree_rss_mb`), `threads` is the host pid's `Threads:` count (the same definition the
controller's `status` uses), and `cpu_pct` is the tree's tick delta over a short 0.4 s sampling
window as a percentage of **all** cores (0–100). With the host stopped it still answers:
`rss_mb`, `threads` and `cpu_pct` are `0` and the device fields stay real — never an error,
never invalid JSON.

## Panel languages

The panel opens in **PT-BR** and carries a **PT | EN** switch in the footer. The choice follows
`window.OPENBOT_CONFIG.lang` → the saved preference (`localStorage`, key `openbot.lang`) →
`navigator.language` → `pt-BR`, and every new string must land in the `I18N` table with its
English translation. Besides the static text, the dynamic status/action strings go through the
same `t()` lookup, so both languages stay complete.

Repository convention: everything published is English, the interface is PT-BR. See
[`../CONTRIBUTING.md`](../CONTRIBUTING.md#language).

## Files

```
module.prop        id · name · version · webuiIcon/banner
post-fs-data.sh    repairs webroot owner/mode/SELinux context (blank page = bad context)
service.sh         boot: start host + watchdog
action.sh          KernelSU "Action" button -> openbotctl diag
uninstall.sh       stops host and watchdog before removal
bin/openbotctl     single entry point (status/metrics/on/off/restart/logs/autostart/action/diag/version)
bin/watchdog.sh    respawns the host (respects manual-stop / Auto, never races a start)
bin/openui.sh      opens the panel with the intent extras WebUIActivity requires
bin/liberar-ram.sh frees RAM (kill-all + drop_caches), prints before/after
bin/restart-watchdog.sh  leaves exactly one watchdog running
webroot/           index.html + icon + banner (the panel; official OpenBot icon)
```

## Install

```sh
zip -r OpenBot-Android-Server.zip . -x '.*'
# KernelSU-family manager -> Modules -> Install -> reboot
sh /data/adb/modules/OpenBot/bin/openui.sh     # or the module card
```

Everything is configurable: `OPENBOT_MODULE_STATE` (state dir), `ARCH_ROOT` (chroot path),
`OPENBOT_HEADLESS_ENTRY` (controller path), and in the panel
`window.OPENBOT_CONFIG = { module, ctl, state }` for a different module id.

## Host mode

The default host on this branch is the Bun host — the fork's
`packages/server-headless` (`bun run packages/server-headless/src/main.ts` in
`OPENBOT_HEADLESS_WORKDIR`, no `OPENBOT_HEADLESS_HOST_BIN` in the live conf).
The Rust `openbot-headlessd` is archived on the `rust` branch; switch with
`openbot-host-mode rust|bun|status` only as a manual rollback (see
[`../docs/REPOS.md`](../docs/REPOS.md)).

`bun/install.sh` seeds `/etc/openbot-headless-bun.conf` and
`/etc/openbot-headless-rust.conf` (rollback) and points the live conf at bun;
`openbot-host-mode` creates both on demand too, so the switch never answers
"sem rust.conf" on a fresh device.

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
