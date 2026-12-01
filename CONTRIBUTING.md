# Contributing

Thanks for looking. This project is small on purpose: a few scripts with narrow contracts and
one HTML panel. That makes it easy to change one piece without touching the rest — and easy to
review.

Read [`docs/architecture.md`](docs/architecture.md) first. The five contracts you must not
break:

1. `openbotctl` prints **one line of JSON** (the KernelSU WebUI bridge only reliably returns a
   single line).
2. The panel uses **only** `ksu.exec(cmd, '{}', cb)` — the 1-argument overload is synchronous
   and truncates stdout.
3. `on|off|restart --bg` answer immediately and finish in the background.
4. `status` must answer **without** the chroot.
5. Nothing is pinned to a specific root manager, distro, Bun or host version.

## Dev environment

You do not need a phone to work on most of it.

```sh
# shell side (any Linux)
git clone https://github.com/Deivisan/openbot-android-server
cd openbot-android-server
for f in $(git ls-files '*.sh' 'module/bin/*'); do
  case "$f" in *openbot-headless) bash -n "$f" ;; *) sh -n "$f" ;; esac
done

# panel: serve the webroot and open it in any browser (the bridge is optional)
python3 -m http.server 8080 -d module/webroot
# without a bridge the page shows an explicit error instead of hanging — that is expected

# controller against a real host, no Android needed
sudo mkdir -p /opt/openbot && sudo chown "$USER" /opt/openbot   # bootstrap only
OPENBOT_HEADLESS_ALLOW_UNPRIVILEGED=1 \
OPENBOT_HEADLESS_WORKDIR=/path/to/openbot-tree \
OPENBOT_HEADLESS_RUNTIME=$HOME/.run/openbot-headless \
OPENBOT_PERSIST_DIR=$HOME/.local/state/openbot \
bun/openbot-headless start
```

On the phone, the fast loop is: edit `module/` → `zip -r m.zip .` → install in the manager →
reopen the panel. For the panel alone you can push `index.html` to
`/data/adb/modules/OpenBot/webroot/` and reload the WebUI (keep `0:0`, `644`,
`u:object_r:system_file:s0`, or the page opens blank).

## What to test before opening a PR

```sh
# 1. syntax
sh -n module/bin/openbotctl && sh -n module/bin/watchdog.sh && bash -n bun/openbot-headless

# 2. JSON contract, one line
sh /data/adb/modules/OpenBot/bin/openbotctl status --json | wc -l     # -> 1

# 3. actions answer fast and finish
time sh /data/adb/modules/OpenBot/bin/openbotctl restart --bg         # -> ~30 ms
sh /data/adb/modules/OpenBot/bin/openbotctl action                    # -> result JSON

# 4. panel
#    - opens with cached values, then refreshes
#    - Ligar / Desligar(confirm) / Reiniciar / Logs / Auto all answer
#    - footer shows a real latency

# 5. no leaks
#    watch RSS/threads/fds for a few minutes (see docs/measured.md)
```

The CI runs steps 1 and a few structural checks (module.prop fields, docs assets, container
files). If CI is red, fix it before asking for review.

## Style

- **POSIX sh** in `module/` (`#!/system/bin/sh`), **bash** only in `bun/openbot-headless`
  (`#!/bin/bash`). No GNU-only flags in the module.
- Everything the panel needs must come from one `openbotctl` call — no new paths hardcoded in
  the HTML beyond the `OPENBOT_CONFIG` fallbacks.
- **English** in code, comments, commit messages and the main docs. `README.pt-BR.md` and
  `docs/pt-br.html` are kept in sync with the English versions.
- Prefer deleting a line over adding a dependency.
- Commits: `area: what changed` (e.g. `panel: show the action stage while restarting`). Small,
  one idea per commit.

## PR flow

1. Open an issue first if the change touches a **contract** or adds a runtime.
2. Branch from `main`, keep the diff focused.
3. Fill the PR checklist; include what device/root/runtime you tested on.
4. A maintainer reviews. Squash-merge is the default; the branch is deleted after merge.

## Good first issues

Ideas that are useful, self-contained and do not require a phone:

- **`docs/` link checker** in CI (cheap, catches rot).
- **Panel i18n**: extract the strings into one object and ship `en`/`pt-BR` (the panel is
  Portuguese today; a `?lang=` switch would be welcome).
- **`openbotctl metrics --json`**: expose the raw numbers already computed for a machine-readable
  scrape.
- **Termux end-to-end test script**: install, start, assert `status --json`, stop — runnable in
  CI with a fake workdir.
- **Another runtime doc**: how to run the controller under `runit`/`systemd` on a desktop.
- **Access level: `systemd` sandbox** — a unit file using `ProtectSystem`, `PrivateTmp`,
  `NoNewPrivileges` as the "controlled" example for desktops.

Open an issue saying which one you want, so two people don't do the same thing.

## Legal

MIT for this repository. The OpenBot name and artwork belong to the OpenBot project; do not add
their assets beyond the identification use already present in `docs/assets/`.
