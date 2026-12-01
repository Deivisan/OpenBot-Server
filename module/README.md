# KernelSU Next module — OpenBot Android Server

A control panel for the headless OpenBot host, rendered in the KernelSU WebUI.

## What it gives you

- Power card: **Ligar / Desligar** (stop asks for confirmation and is sticky —
  it survives reboots and logins).
- Live device RAM (used/total/free), host tree RSS, CPU as 0–100 % of all cores,
  load, threads, swap, battery, temperature, core count.
- Account: email, server, remote state, last Signal message.
- **Reiniciar**, **Logs**, **Auto: on/off** (boot).
- Actions answer in ~30 ms; the panel shows every stage it observes.
- First paint from the last known values; real latency in the footer.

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
bin/liberar-ram.sh frees RAM (kill-all + drop_caches), prints before/after
bin/restart-watchdog.sh  leaves exactly one watchdog running
webroot/           index.html + icon + banner (the panel)
```

## Requirements

- KernelSU Next (tested v3.4.2) with working root.
- Arch Linux ARM chroot at `/data/arch` with `bun/install.sh` already applied
  (`/usr/local/bin/openbot-headless`).
- An OpenBot checkout with `packages/server-headless`.

## Install

```sh
zip -r OpenBot-Android-Server.zip . -x '.*'
# KernelSU -> Modules -> Install, then reboot
```

The panel opens from the module card, or:

```sh
sh /data/adb/modules/OpenBot/bin/openui.sh
```

## State

| Path | Meaning |
|---|---|
| `/data/adb/openbot/manual-stop` | stopped by the user (sticky) |
| `/data/adb/openbot/autostart` | `1`/`0` — Auto button |
| `/data/adb/openbot/module.log` | boot, repairs, watchdog actions |
| `/data/adb/openbot/last-action.json` | result of the last background action |
| `/data/adb/openbot/webui.log` | panel diagnostics (opened / errors / actions) |

## KernelSU WebUI bridge notes

Measured on KernelSU Next v3.4.2 (`manager/app/src/main/java/com/rifsxd/ksunext/ui/webui/`):

- The activity requires the extras **`id`** and **`name`**; without them it calls
  `finishAndRemoveTask()` immediately (looks like "the interface doesn't open").
- `ksu.exec(cmd)` with **one** argument is synchronous and returns only the **last
  line** of stdout (`ShellUtils.fastCmd`). Always use `ksu.exec(cmd, '{}', cb)`.
- The page is served through `SuFilePathHandler` from `webroot/`, read via the root
  shell — wrong SELinux context (`system_file`) or mode shows a **blank** page.

## License

MIT. Panel/scripts by DeiviCel; KernelSU Next and OpenBot are separate projects.
