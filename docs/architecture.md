# Architecture

```
┌────────────────────────────── Android (KernelSU Next app) ──────────────────────────────┐
│  WebUI (WebView)  ── ksu.exec(cmd, '{}', cb) ──► root shell                             │
│      │  https://mui.kernelsu.org/index.html  (served by SuFilePathHandler from          │
│      │  /data/adb/modules/OpenBot/webroot, read through the root shell)                 │
│      ▼                                                                                  │
│  /data/adb/modules/OpenBot/bin/openbotctl   (pure sh, never needs the chroot to answer)  │
│      │   status --json | on|off|restart [--bg] | logs --json | autostart | action       │
│      ▼                                                                                  │
│  chroot /data/arch  →  /usr/local/bin/openbot-headless                                   │
│      │   start | stop | restart | status --json | metrics | logs                        │
│      ▼                                                                                  │
│  runuser -u openbot -- bun run packages/server-headless/src/main.ts                      │
│      │                                                                                  │
│      ├── unix socket  /run/openbot-headless/control.sock   (/v1/status, /v1/*)           │
│      ├── child: opencode acp  →  opencode serve  (the agent runtime)                     │
│      └── WebRTC (werift)  ⇄  OpenBot mobile app                                          │
└──────────────────────────────────────────────────────────────────────────────────────────┘

   watchdog (module, every 60 s) ──► openbotctl status ──► respawn if down
   boot (service.sh) ──► openbot-headless start ──► watchdog
```

## Components

| Path | Language | Job |
|---|---|---|
| `module/bin/openbotctl` | POSIX sh | single entry point for the panel and shells; JSON out; never depends on the chroot |
| `module/bin/watchdog.sh` | POSIX sh | respawns the host, respects `manual-stop` / `Auto: off`, avoids racing a start |
| `module/service.sh` | POSIX sh | boot: start host + watchdog |
| `module/post-fs-data.sh` | POSIX sh | repairs webroot permissions/SELinux context (a bad context shows a **blank** page) |
| `bun/openbot-headless` | bash | lifecycle of the host: pidfile, start lock (`flock`), metrics, log rotation |
| `module/webroot/index.html` | HTML/CSS/JS | the panel; talks only through `ksu.exec` |
| `container/` | Dockerfile | same host on a server |
| `termux/` | sh | same host in Termux, no root |

## Design decisions (and why)

**All panel → Android calls are asynchronous and single-line JSON.**
The KernelSU bridge exposes three overloads: `exec(cmd)`, `exec(cmd, cb)` and
`exec(cmd, options, cb)`. The 1-argument version is **synchronous** and returns
only the **last line** of stdout (it is `ShellUtils.fastCmd`). Using it freezes
the WebView's JS thread and silently truncates anything multi-line, so the panel
only uses the 3-argument form and every command answers with one line of JSON
(logs travel base64-encoded).

**Actions return in ~30 ms and run in the background.**
`openbotctl on|off|restart --bg` spawns the real work detached (stdout/stderr
redirected to a file) and answers immediately. The panel then polls `status`
every 1.2 s and shows the stages it observes — this is why "Reiniciar" now shows
*parando → subindo → online* instead of hanging.

**`status` must never depend on the chroot.**
If the chroot is unmounted the panel still has to work. `openbotctl` reads
`/proc`, `/proc/meminfo`, `power_supply` and `thermal_zone` directly and falls
back to `kill_tree`-style process discovery when the chroot path fails.

**CPU is reported as a share of all cores (0–100 %).**
Per-core percentages (166 %, 140 %) look like a rendering bug. The controller
divides the tick delta by the real core count and clamps at 100.

**The host log is append-only (with rotation).**
It used to be truncated on every start, which erased the reason the previous
host died. Now the wrapper also prints `host saiu rc=N`.

**`manual-stop` beats everything.**
The watchdog and `service.sh` both check it; a stop from the panel survives
reboots. `Auto: off` does the same for the boot path only.

**Watchdog double-checks.**
A start can take up to 45 s before the control socket answers; the first version
saw `running=0` and started a *second* host on top of the first. Now it waits 5 s
and re-reads, and the controller keeps a `flock` as a second barrier.

## Versioning

`module/module.prop` (`version`, `versionCode`) and the panel footer carry the
same number. The controller reports its own host version through the control
socket (`0.0.3-headless` at the time of writing) — the panel shows both, and
never pretends the host is newer than it is.
