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
git clone https://github.com/Deivisan/OpenBot-Server
cd OpenBot-Server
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

## Language

Two languages, one rule each.

- **Everything published for users is English:** code, comments, commit messages, issues, pull
  requests, release notes, `CHANGELOG.md`, READMEs and the living reference docs
  (`docs/README.md` lists which). Internal operations/handoff/audit documents may be PT-BR —
  they are written for the owner (e.g. `docs/compile-handoff.md`, `docs/REPOS.md`,
  `docs/RELEASES.md`, dated audits, `AGENTS.md`). A non-English issue, PR or release is still
  a review blocker.
- **The interface is PT-BR:** the panel, the `module.prop` description and the strings the user
  reads on the phone. Each new user-facing string ships with its English translation in the
  panel's `I18N` table — the footer switch covers PT-BR (default) and EN.
- **Mirrored documents move together:** `README.md` ↔ `README.pt-BR.md`,
  `docs/index.html` ↔ `docs/pt-br.html`, `module/README.md` ↔ `module/README.pt-BR.md`. A change
  on one side without the other is an incomplete change.

## Efficiency

The host runs on a phone, so memory and wakeups are part of the contract, not a nice-to-have.

- No new dependency and no new resident process unless the PR explains why the existing pieces
  cannot do it.
- A PR that touches the host reports the tree RSS, thread and fd delta before/after
  (`ps -e -o pid=,ppid=,rss=,nlwp=` over the host tree, see `docs/measured.md`).
- Output still has to be one line of JSON; do not add a polling loop where an event will do.

## Style

- **POSIX sh** in `module/` (`#!/system/bin/sh`), **bash** only in `bun/openbot-headless`
  (`#!/bin/bash`). No GNU-only flags in the module.
- Everything the panel needs must come from one `openbotctl` call — no new paths hardcoded in
  the HTML beyond the `OPENBOT_CONFIG` fallbacks.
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
- **`openbotctl metrics --json`**: expose the raw numbers already computed for a machine-readable
  scrape.
- **Termux end-to-end test script**: install, start, assert `status --json`, stop — runnable in
  CI with a fake workdir.
- **Another runtime doc**: how to run the controller under `runit`/`systemd` on a desktop.
- **Access level: `systemd` sandbox** — a unit file using `ProtectSystem`, `PrivateTmp`,
  `NoNewPrivileges` as the "controlled" example for desktops.
- **Memory**: cut the host tree footprint (see issue #6) — lazy MCP startup, model listing on
  demand, and a budget check in CI.

Open an issue saying which one you want, so two people don't do the same thing.

## Legal

MIT for this repository. The OpenBot name and artwork belong to the OpenBot project; do not add
their assets beyond the identification use already present in `docs/assets/`.
