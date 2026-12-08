# Access and control

The host is just a process. **What the bot can do is exactly what its uid can do.** Nothing in
this project forces root, and nothing forces a sandbox — you choose the level, per install (and
per bot, if you run more than one).

## The four levels

| Level | Who you are | Typical setup | Can | Cannot |
|---|---|---|---|---|
| **Full system** | uid 0 | KernelSU, KernelSU Next, Magisk, APatch, any root that gives a shell | everything a root shell can | nothing — that is the point (and the risk) |
| **Controlled (shell)** | uid 2000 `shell` | ADB over Wi-Fi (`adb tcpip`), wireless debugging, Shizuku-style bridge | `am`, `input`, `screencap`, `dumpsys`, `pm`, `settings`, logs | other apps' `/data`, kernel, most system files |
| **Isolated (app)** | your app uid | Termux without root | own files, Termux APIs (notification, clipboard, sensors, share), network | `am`/`input`, other apps, `/data/adb` |
| **Container** | unprivileged user | Docker/Podman | only mounted volumes + network | the phone at all |

### Capability matrix

| Capability | Full root | ADB/Shizuku shell | Termux (no root) | Container |
|---|---|---|---|---|
| Run shell commands | ✅ | ✅ | ✅ (own uid) | ✅ (inside image) |
| Launch apps / activities (`am start`) | ✅ | ✅ | ❌ | ❌ |
| Send touch/keys (`input`) | ✅ | ✅ | ❌ | ❌ |
| Take screen captures (`screencap`) | ✅ | ✅ | ❌ | ❌ |
| Read system state (`dumpsys`, `getprop`) | ✅ | ✅ | parcial (`getprop` ok) | ❌ |
| Read other apps' data | ✅ | ❌ | ❌ | ❌ |
| Notifications / clipboard / sensors | ✅ | ✅ | ✅ (Termux:API) | ❌ |
| Install/remove APKs (`pm`) | ✅ | ✅ | ❌ | ❌ |
| Toggle radios / reboot | ✅ | parcial (`svc`) | ❌ | ❌ |
| Network access | ✅ | ✅ | ✅ | ✅ |
| Survive reboot (auto-start) | ✅ (module) | ✗ | parcial (Termux:Boot) | política do container |

> A *renderer* is not in this table on purpose: the host has no desktop UI and no browser
> engine. Device automation (intents, input, captures) is a different thing and **does** work —
> that is how the bot acts on the phone.

## Setting each level

### Full system (root)

Any manager that runs module scripts or just gives a shell works; nothing is pinned to a
particular project or version.

```sh
su -c 'id'                     # uid=0(root)
su -c 'am start -a android.intent.action.VIEW -d https://example.com'
su -c 'screencap -p /data/local/tmp/s.png'
```

If you want to run the host as root permanently, start it once with `su -c` and let the module
supervise it — or let `service.sh` do it at boot.

### Controlled (ADB shell, uid 2000)

The middle ground: **no root, real device control.** Enable wireless debugging, pair once, then
keep a shell open (or point the agent at it):

```sh
adb pair <ip>:<port>            # once
adb connect <ip>:<port>
adb shell am start -n com.example/.MainActivity
adb shell input tap 540 1200
adb shell screencap -p /sdcard/s.png
```

Wireless debugging resets on reboot; re-pair or use a bridge (Shizuku-style) that keeps the
shell alive. Nothing here needs the host to run as root.

### Isolated (Termux, no root)

The bot keeps everything in its own sandbox. Good default for "read my files, summarise,
answer, notify me" without giving it the phone.

```sh
pkg install termux-api
termux-notification --title "OpenBot" --content "job done"
```

### Container

Only what you mount exists. Useful to run the bot for a *different* machine's tasks, or to
keep it away from the phone entirely.

## Least privilege, if you want it

Full root is convenient, not required. Two patterns that keep the power but bound it:

**1. Allow-list wrapper** (the bot calls `su -c openbot-run <verb>`, and only listed verbs work):

```sh
#!/system/bin/sh
# openbot-run — allow-list wrapper: the bot calls `su -c openbot-run <verb>`
# and only the listed verbs run. `open` takes exactly one URL (http/https
# only) and `tap` takes exactly two integers; anything else is denied.
deny() { echo "negado: $*" >&2; exit 1; }

is_int() {
  case "$1" in
    ''|*[!0-9]*) return 1 ;;
    *) return 0 ;;
  esac
}

case "${1:-}" in
  tap)
    [ "$#" -eq 3 ] || deny "tap precisa de x e y"
    is_int "$2" && is_int "$3" || deny "tap precisa de inteiros"
    exec input tap "$2" "$3"
    ;;
  open)
    [ "$#" -eq 2 ] || deny "open precisa de uma URL"
    case "$2" in
      http://*|https://*) ;;
      *) deny "open aceita só http(s)" ;;
    esac
    exec am start -a android.intent.action.VIEW -d "$2"
    ;;
  shot)
    [ "$#" -eq 1 ] || deny "shot não aceita argumentos"
    exec screencap -p /data/local/tmp/shot.png
    ;;
  battery)
    [ "$#" -eq 1 ] || deny "battery não aceita argumentos"
    exec dumpsys battery
    ;;
  *) deny "$*" ;;
esac
```

Shipped as `module/bin/openbot-run` (made executable by `post-fs-data.sh`).
The previous version passed `"$@"` through to `am`/`input`, so extra arguments
were interpreted as flags (argument injection); the fixed version takes exactly
one URL / two integers and validates them first.

**2. Per-bot isolation.** Give each bot its own runtime dir + userData
(`OPENBOT_HEADLESS_CONFIG`, `OPENBOT_HEADLESS_RUNTIME`, `OPENBOT_HEADLESS_USER_DATA`) and its own
entry point: one with root, one without. They do not see each other's state.

Either way, log what runs: the module already keeps `/data/adb/openbot/module.log` and the host
log in append mode, and the panel shows the last action.

## Secrets and API keys

Provider API keys live in `/var/lib/openbot/.config/opencode/opencode.json`
in plaintext (audit 2026-12-07 §5), and the `opencode-go` key is in the host
environment. All agents run as uid 0, so any agent can read both — treat
this as defense in depth, not a boundary:

- The module tightens `opencode.json` to mode 600 at every boot
  (`post-fs-data.sh`, best-effort). opencode itself writes the file, so the
  mode cannot be set at creation from this repo.
- The Rust host writes its own settings files with mode 0600
  (`settings.rs` and the modules that use its save helper).
- The host and the controller never log keys: the host logs only paths,
  counts and states, and the opt-in debug frame capture
  (`OPENBOT_HEADLESS_DEBUG_FRAMES=1`) masks secret-looking JSON fields
  (`apiKey`, `token`, `password`, `secret`, ...) before printing.
- Durable fix (follow-up, not implemented here): move the keys out of the
  JSON into the host keystore and have opencode read them from there, so a
  plaintext file with live keys stops existing on disk.

## Running several bots

The controller is per-instance by configuration, not by code:

```sh
# bot A — full access, own state
OPENBOT_HEADLESS_CONFIG=/etc/openbot-a.conf openbot-headless start

# bot B — isolated, own state
OPENBOT_HEADLESS_CONFIG=/etc/openbot-b.conf openbot-headless start
```

Each conf needs its own `OPENBOT_HEADLESS_RUNTIME`, `OPENBOT_HEADLESS_USER_DATA`,
`OPENBOT_HEADLESS_WORKDIR` (if you run different trees) and `OPENBOT_PERSIST_DIR`. The CLI and
the socket contract are identical, so any control surface can drive any instance.

## Honest caveats

- SELinux and OEM ROMs (HyperOS, One UI, …) restrict what even root-module scripts can do at
  boot; the module repairs its own paths but will not fight the ROM.
- Wireless debugging drops on reboot — a "controlled" setup needs a re-pair or a bridge app.
- The panel is a KernelSU-family WebUI. On a root manager without that bridge you lose the
  panel, never the host.
- Anything with `am`/`input` can drive the phone unattended. That is powerful: grant it
  deliberately, not by accident.
