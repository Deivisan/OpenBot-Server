# Android handoff — Astra on DeiviCel (rodin), 2026-12-12

This is the only validation still pending. The PC side is green, and the final
AArch64 binary was already executed **on this phone** in an isolated runtime:
`host_impl=rust`, `version=0.0.5-headless`, `agent_state=idle`, `signed_out`,
**4,836 KiB PSS / 10 threads / 10 fds**, clean stop, while the active Go host
kept running. What remains is the official-app pairing/UI/radio/reboot run.

## Device snapshot (read this before touching anything)

| Item | Reality on this phone |
|---|---|
| SSH | From the PC: `ssh deivicel` (root, port 2222, key `~/.ssh/rodin_arch`, host `192.168.25.4`). It lands in the **Arch chroot** (`/` is Arch, kernel is Android). |
| Android/module view | The chroot's `/data` is **not** Android `/data`. Use `nsenter -t 1 -m -- <cmd>` for `/data/adb`, the module, battery, APK, etc. |
| Active host | **Go** `openbot-go-hostd 0.3`, PID **12156**, `host_impl=go`, signed in, remote online, 1 peer, ~26 MB RSS, 266 capabilities. `/etc/openbot-headless.conf -> /etc/openbot-headless-go.conf`. The official app `run.openbot.mobile` is running. **Do not kill it without restoring it in the same session.** |
| Installed module | **0.1 / versionCode 10** at `/data/adb/modules/OpenBot`. The 0.0.5 ZIP is **versionCode 5** and is a downgrade — **do not install that ZIP on this phone**. Use the chroot tarball only. |
| Rust install | `/usr/local/bin/openbot-headlessd` is an **old 11,015,912 B build** (SHA-256 starts `9255e44f…`), not the final 14.4 MB binary. `/etc/openbot-headless-rust.conf` exists but points ACP to `/var/lib/openbot/.bun/bin/opencode` (wrong) and Workdir to `/var/lib/openbot/Projetos`. |
| Account/session | `/var/lib/openbot/.config/OpenBot/openbot-central-auth-v1.bin` exists, 492 B, root 600. Never print, copy, or commit it. |
| ACP | `/var/lib/openbot/bin/opencode-rodin` (wrapper; reports `opencode v2.4.6`, delegates to `/home/deivi/.local/bin/OpenCode-Rodin`). Use this path for Rust too. |
| Service user | `openbot` exists but is **uid 0** (`openbot:x:0:0`). No user creation needed. |
| Repos | `/home/deivi/Projetos/OpenBot-Server` is on **`bun`** `a6b4739`; local `rust` is `3896a71`; `origin/rust` is the final 2026-12-12 branch tip (fetch before audit). Go worktree `/home/deivi/Projetos/.wt/server-go` is `c920d32`, clean, **0/0 with `origin/go`**. |
| Local-only work | Branches/worktrees without upstream: `chore/ram-idle-sample`, `chore/verify-bun-mode`, `docs/wave2-state`, `feat/browser-bridge-spike`, `issue/2-metrics`, `issue/3-docs-links`. Do not touch, checkout, or push them. Fork `/home/deivi/Projetos/openbot-0850` is `5bf596b5ad` with untracked `.agents/` and `teste-e5.txt`; leave it alone. |
| Monitor | `VirtualDisplay-MCP` at `/home/deivi/Projetos/VirtualDisplay-MCP`. `vd_status`, `vd_start` and `vd_stop` were **verified on this phone**: start created a 1220×2712 virtual display and enabled adbd TCP; stop removed the display. It leaves `service.adb.tcp.port=5555` enabled — after stopping, run `nsenter -t 1 -m -- sh -c "setprop service.adb.tcp.port ''; stop adbd; start adbd"` to close it. Tools: `vd_start`, `vd_screenshot`, `vd_tap`, `vd_text`, `vd_key`, `vd_stop`. |
| Watchdog | `watchdog.pid` contains only NUL bytes and **no watchdog process is running**; `module.log` says “já ativo (pid )”. Do not assume auto-restart. The new watchdog is in the ZIP/PC tests only; the installed module is old. For T4, start it manually or mark UNVERIFIED. |
| Workspace | `/home/deivi/Projetos` has ~30 repos, including `OpenBot-Server`, `openbot-0850`, `VirtualDisplay-MCP`, `DeiviCel`, `DeiviHome`. No cargo/go build was running at collection. `~/.local/bin/watch-rodin-run` is a watcher for `Deivisan/opencode-rust-lts`; **do not run it with `--help`** (it ignores help and starts a 45 s watcher; we killed the test instance). |
| Resources | 8 cores, 10.8 GB RAM, 306 GB free. At first collection: 19%/discharging, 39.9 °C; moments later **AC powered=true, 24%, 42.2 °C**. The owner is leaving it charging with the screen locked; for Doze/radio gates, unplug or `dumpsys deviceidle force-idle` and record it. |

## Where to audit the code (read-only)

The final source is `origin/rust` in
`/home/deivi/Projetos/OpenBot-Server` (the working tree is on `bun`; do not
check out over it). Extract a read-only copy:

```sh
git -C /home/deivi/Projetos/OpenBot-Server fetch origin rust
git -C /home/deivi/Projetos/OpenBot-Server archive origin/rust |
  tar -x -C /tmp/openbot-rust-final
```

Key files for the 2026-12-12 fixes and the phone behaviour:

| Area | Path |
|---|---|
| protocol floor / advertised list / compressed peer list | `rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs`, `rpc/dispatch_part1.rs` |
| batch unread route | `rpc/dispatch_part2.rs`, `crates/openbot-core/src/threads.rs` (`list_agents_unread`) |
| account session / register / ticket / Signal | `crates/openbot-headlessd/src/remote.rs`, `crates/openbot-signal/src/signal.rs` |
| ACP session and pending approvals | `crates/openbot-core/src/acp.rs`, `crates/openbot-rpc/src/rpc/helpers_agents.rs` |
| controller (auto publish, status, manual stop) | `bun/openbot-headless` |
| install/package/mode | `rust/openbot-headlessd/install.sh`, `scripts/package-android.sh`, `scripts/openbot-host-mode` |
| watchdog / boot (new script is **not** installed on this phone) | `module/bin/watchdog.sh`, `module/service.sh` |
| evidence / protocol | `docs/android-astra-handoff.md`, `docs/rust-remote-protocol.md`, `docs/measured.md` |

If you rebuild, do it in a separate target and do not disturb the Go build:
`CARGO_TARGET_DIR=/var/lib/openbot/rust-target-astra cargo build --locked
--offline --release --bin openbot-headlessd -j 4`. The final binary is already
installed/verified; rebuilding is only for audit.

## Guardrails

- The Go host is serving the app. Stage A (offline Rust) must run on a
  **separate control dir/userData/workdir** with `PUBLISH=0` and `SIGNAL=0`;
  it must not touch `/run/openbot-headless`, `/var/lib/openbot/.config/OpenBot`,
  or the Go config.
- Stage B is the only disruptive part: stop Go via `openbotctl off`, switch with
  the installed go-capable `openbot-host-mode rust`, test the app, then restore
  with `openbot-host-mode go` and `openbotctl on`.
- Do not install the KernelSU ZIP 0.0.5 (versionCode 5 < installed 10), and do
  not run the tarball's `install.sh` (it would overwrite the go-capable
  host-mode). Copy only the daemon and controller from the tarball.
- Do not checkout `rust` in the `bun` worktree. To audit the final source, use
  `git -C /home/deivi/Projetos/OpenBot-Server archive origin/rust | tar -x -C /tmp/openbot-rust-final`.
- Do not push, tag, publish, or modify remotes. Local commits/diffs only if a
  test forces a correction.
- Redact `email` from any status JSON. Never print the session blob or tokens.
- If the phone is hot, low on battery, or the app is actively in use, finish or
  defer Stage B; Stage A is safe.

## Artifacts and install (direct SCP into the chroot)

From the PC:

```sh
cd ~/Downloads/OpenBot-Server-0.0.5-arm64-local
ssh deivicel 'mkdir -p /root/openbot-0.0.5'
scp openbot-module-0.0.5.zip openbot-server-0.0.5-android-aarch64.tar.gz \
    SHA256SUMS ANDROID-HANDOFF.md PROMPT-ASTRA.txt LEIA-ME.txt \
    deivicel:/root/openbot-0.0.5/
ssh deivicel
```

The ZIP is copied only so `sha256sum -c SHA256SUMS` can verify it; **do not
install it on this phone** (installed module is 0.1/versionCode 10; the ZIP is
0.0.5/versionCode 5).

At the time of this handoff the folder was already staged and verified in
`/root/openbot-0.0.5/` on the phone; if it is there, skip the `scp` and go
straight to `sha256sum -c`.

On the phone (SSH is already the Arch chroot as root):

```sh
cd /root/openbot-0.0.5
sha256sum -c SHA256SUMS
# expected tarball: 0e89cc59bb1e1f49d1a8b8a33c3cb5a7e3247e8dba50199d1163c808e105f98f
```

Back up what the install will touch (including the **go-capable host-mode**):

```sh
mkdir -p /root/openbot-0.0.5/pre-astra
cp -an /usr/local/bin/openbot-headlessd /root/openbot-0.0.5/pre-astra/
cp -an /usr/local/bin/openbot-headless  /root/openbot-0.0.5/pre-astra/
cp -an /usr/local/bin/openbot-host-mode /root/openbot-0.0.5/pre-astra/
cp -a  /etc/openbot-headless.conf /etc/openbot-headless-rust.conf \
       /etc/openbot-headless-go.conf /etc/openbot-headless-bun.conf \
       /root/openbot-0.0.5/pre-astra/
```

**Do not run `install.sh` on this phone.** The tarball's `openbot-host-mode`
is the Rust-branch version and does **not** know the `go` mode; running
`install.sh` would overwrite the installed go-capable script. Install only the
daemon and controller, keeping the existing host-mode:

```sh
tar -xzf openbot-server-0.0.5-android-aarch64.tar.gz
cd openbot-server-0.0.5-android-aarch64
install -Dm755 openbot-headlessd /usr/local/bin/openbot-headlessd
install -Dm755 openbot-headless  /usr/local/bin/openbot-headless
sha256sum /usr/local/bin/openbot-headlessd
# expected: 91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2
grep -q 'openbot-go-hostd' /usr/local/bin/openbot-host-mode && echo 'host-mode go preserved'
```

Keep the Go live config. Fix only the Rust config:

```sh
R=/etc/openbot-headless-rust.conf
cp -a "$R" "$R.bak-astra-$(date +%Y%m%d%H%M%S)"
grep -q '^OPENBOT_HEADLESS_ACP_BIN=' "$R" &&
  sed -i 's#^OPENBOT_HEADLESS_ACP_BIN=.*#OPENBOT_HEADLESS_ACP_BIN=/var/lib/openbot/bin/opencode-rodin#' "$R" ||
  printf '%s\n' 'OPENBOT_HEADLESS_ACP_BIN=/var/lib/openbot/bin/opencode-rodin' >> "$R"
grep -q '^OPENBOT_HEADLESS_WORKDIR=' "$R" || printf '%s\n' 'OPENBOT_HEADLESS_WORKDIR=/var/lib/openbot/Projetos' >> "$R"
grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$R" || printf '%s\n' 'OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd' >> "$R"
grep -q '^OPENBOT_HEADLESS_HOST_MATCH=' "$R" || printf '%s\n' 'OPENBOT_HEADLESS_HOST_MATCH=openbot-headlessd' >> "$R"
grep -q '^OPENBOT_HEADLESS_WARMUP=' "$R" || printf '%s\n' 'OPENBOT_HEADLESS_WARMUP=0' >> "$R"
grep -q '^OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=' "$R" || printf '%s\n' 'OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=900' >> "$R"
# The old rust conf has DEBUG_FRAMES=1; keep logs small for the gate.
if grep -q '^OPENBOT_HEADLESS_DEBUG_FRAMES=' "$R"; then
  sed -i 's/^OPENBOT_HEADLESS_DEBUG_FRAMES=.*/OPENBOT_HEADLESS_DEBUG_FRAMES=0/' "$R"
else
  printf '%s\n' 'OPENBOT_HEADLESS_DEBUG_FRAMES=0' >> "$R"
fi
grep -q '^OPENBOT_HEADLESS_UPDATE_CHECK=' "$R" || printf '%s\n' 'OPENBOT_HEADLESS_UPDATE_CHECK=0' >> "$R"
grep -E '^OPENBOT_(HEADLESS_(WORKDIR|ACP_BIN|HOST_BIN|HOST_MATCH|WARMUP|AGENT_IDLE_TIMEOUT_S|DEBUG_FRAMES|UPDATE_CHECK|PUBLISH|SIGNAL)|OPENCODE_PATH)' "$R"
```

## Stage A — offline Rust on the phone, Go host untouched

This was already proven; repeat if you want fresh evidence. Separate dirs, no
publish, no Signal, no session copy.

```sh
B=/usr/local/bin/openbot-headlessd
R=/run/openbot-headless-rust-astra
U=/var/lib/openbot/.config/OpenBot-rust-astra
W=/var/lib/openbot/rust-astra-work
L=/var/lib/openbot/openbot-headless-rust-astra.log
rm -rf "$R" "$U" "$W"; mkdir -p "$R" "$U" "$W"; : >"$L"
setsid env -i HOME=/var/lib/openbot \
  PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  OPENBOT_HEADLESS_CONTROL_DIR="$R" OPENBOT_HEADLESS_USER_DATA="$U" \
  OPENBOT_HEADLESS_WORKDIR="$W" OPENBOT_HEADLESS_LOG="$L" \
  OPENBOT_HEADLESS_ACP_BIN=/var/lib/openbot/bin/opencode-rodin \
  OPENBOT_HEADLESS_PUBLISH=0 OPENBOT_HEADLESS_SIGNAL=0 \
  OPENBOT_HEADLESS_WARMUP=0 OPENBOT_HEADLESS_UPDATE_CHECK=0 \
  "$B" >>"$L" 2>&1 &
PID=
for i in $(seq 1 40); do PID=$(pgrep -f "$B" | head -1); [ -S "$R/control.sock" ] && [ -n "$PID" ] && break; sleep 0.25; done
curl -fsS --max-time 3 --unix-socket "$R/control.sock" http://openbot/v1/status
awk '/^Pss:/{print "PSS_kB="$2; exit}' /proc/$PID/smaps_rollup
awk '/^Threads:/{print "threads="$2} /^VmRSS:/{print "RSS_kB="$2}' /proc/$PID/status
ls /proc/$PID/fd | wc -l
kill -TERM "$PID"; sleep 2; kill -KILL "$PID" 2>/dev/null
pgrep -f "$B" || echo 'rust test stopped'
rm -rf "$R" "$U" "$W"
```

Expected: `host_impl=rust`, `version=0.0.5-headless`, `agent_state=idle`,
`account=signed_out`, `server=online`, PSS ~4.8 MiB. If you see `signed_in` or
a remote connection here, you used the wrong userData — stop and use the
isolated `U` above.

After Stage A, confirm Go is still untouched:

```sh
nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl status --json |
  sed 's/"email":"[^"]*"/"email":"<redacted>"/'
# running=1, pid=12156, host_impl=go, account=signed_in
```

## Stage B — official app against Rust (disruptive, reversible)

Do this in one block; restore Go even if a gate fails.

```sh
# 1. stop Go and make the stop sticky
nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl off

# 2. backup the live link + both configs (host-mode is preserved above)
cp -a /etc/openbot-headless.conf /etc/openbot-headless.conf.bak-astra
cp -a /etc/openbot-headless-go.conf /etc/openbot-headless-go.conf.bak-astra
# (rust config was already backed up above)

# 3. switch to Rust and start (installed host-mode supports rust|bun|go)
openbot-host-mode rust
nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl on
openbot-headless status --json
```

The `openbot-host-mode` here is the **installed** go-capable script; do not
replace it with the tarball's version. `openbot-host-mode status` prints
`conf -> /etc/openbot-headless-rust.conf` after the switch.

Expected on the Rust host: `host_impl=rust`, `version=0.0.5`, `account=signed_in`
after the session is read, `remote=online`, `agent_state=idle` until the first
turn. If it stays `signed_out`, the session blob/paths are wrong — stop and
reinspect; do not print the blob.

Use the virtual display for the app (main screen untouched):

```sh
cd /home/deivi/Projetos/VirtualDisplay-MCP
python3 src/server.py <<'EOF'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"vd_start","arguments":{"start_app":"run.openbot.mobile"}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vd_status","arguments":{}}}
EOF
# then vd_screenshot / vd_tap / vd_text / vd_key as needed; vd_stop at the end.
```

Run the app gates T10–T19 below. Rust advertises **135 capabilities**; the Go
host advertises **266**. Missing features in the app are expected and must be
reported as such, not as bugs.

Restore Go (always):

```sh
nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl off
openbot-host-mode go
nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl on
nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl status --json |
  sed 's/"email":"[^"]*"/"email":"<redacted>"/'
```

Expected: Go returns, `host_impl=go`, `version=0.3`, app reconnects. If the app
kept a cached Rust session, close/reopen it after the restore.

## Boot test (optional but recommended)

Only after Stage B works. The module is old (0.1/10) but boot uses the live
config symlink, so:

1. `openbot-host-mode rust` (installed go-capable script);
2. `reboot` (from Android: `nsenter -t 1 -m -- reboot`; from chroot: `reboot`);
3. after boot, verify one host, `host_impl=rust`, app connects; the watchdog is
   currently **not running**, so either start it manually or mark that gate
   UNVERIFIED;
4. `openbot-host-mode go` + `openbotctl on`; reboot again; verify Go returns.

Do **not** install the 0.0.5 module ZIP. Its `versionCode=5` is lower than the
installed `10`. The new watchdog was validated on the PC with a fake controller;
the installed one is **not running** (`watchdog.pid` is NULs). If you want T4,
start the installed script explicitly:

```sh
nsenter -t 1 -m -- sh -c 'setsid nohup sh /data/adb/modules/OpenBot/bin/watchdog.sh >/dev/null 2>&1 &'
sleep 1
nsenter -t 1 -m -- sh -c 'cat /data/adb/openbot/watchdog.pid; ps -ef | grep watchdog.sh | grep -v grep'
```

If it does not stay up, record the failure and mark T4 UNVERIFIED. Do not
replace `service.sh` or the whole module on this production phone.

## Test matrix (report PASS / PARTIAL / UNVERIFIED with command output)

T0–T9 can run with Go or Rust; T10–T19 are the Rust app gates.

| # | Gate | How | Pass |
|---|---|---|---|
| T0 | Preflight | `ssh deivicel 'id; uname -a'`; `nsenter -t 1 -m -- getprop ro.product.device` | root, aarch64, `rodin` |
| T1 | Hashes | `sha256sum -c SHA256SUMS`; `sha256sum /usr/local/bin/openbot-headlessd` | archives + `91b59144…` |
| T2 | Boot | `openbotctl diag`; `module.log` | one start rc=0, one host; watchdog only if you start it, else UNVERIFIED |
| T3 | Lifecycle | `openbotctl on` twice; `off`; `on`; `restart` | same PID on second on; clean stop/restart |
| T4 | Watchdog | `kill -9 <host pid>`; wait ≤90 s; `ps` | respawn, no orphan ACP, no double host |
| T5 | Manual stop | `openbotctl off`; wait 2 intervals | stays stopped; `on` resumes |
| T6 | Chroot down | do not break the chroot; mark UNVERIFIED unless reversible | status answers, no hang |
| T7 | Load/stale | hold the host busy; `status --json` | answers, `stale=1` when applicable |
| T8 | Resources | 3 min samples of `/proc/<pid>/status`, `smaps_rollup`, fds, `dumpsys meminfo`, `/proc/pressure/memory`, thermal | stable, no OOM/swap spike, reasonable temp |
| T9 | ACP lifecycle | one real turn; temporarily set `OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S=60` with backup, restart, restore 900 | first turn works; ACP exits; PSS falls |
| T10 | Pairing | app same account; `[remote] registered host=…`; status | connects, Ed25519 auth |
| T11 | Chat | send/stream/interrupt/retry | one turn at a time, no duplicate |
| T12 | Approval | ask for a shell/edit tool permission | app shows request; approve/cancel works (protocol-10 compression fix) |
| T13 | Attachments | small upload/download | bytes match |
| T14 | Queue | second turn while one runs | queued/202, delivered once |
| T15 | Badges | sidebar with 2+ agents | per-agent unread loads |
| T16 | Network | Wi-Fi ↔ mobile data; `remote_signal/peers` | reconnects, no host restart |
| T17 | Doze | screen off 15 min or `dumpsys deviceidle force-idle` | status/chat recover |
| T18 | Reboot | boot test above | Rust returns; then Go restore |
| T19 | Logs | `logcat -d`, `dmesg | grep -iE 'oom|lmk'`, host logs | no panic/fatal/OOM |

## Evidence

Keep raw output under `/var/lib/openbot/astra-evidence-<date>/` in the chroot,
then from the PC:

```sh
scp -r deivicel:/var/lib/openbot/astra-evidence-<date> ./
```

Redact `email`, tokens and the session blob. The final report must list every
gate, the exact command/output, artifact hashes, PSS/threads/fds/temperature,
problems and rollback performed.

## Rollback

1. `nsenter -t 1 -m -- sh /data/adb/modules/OpenBot/bin/openbotctl off`.
2. `openbot-host-mode go` + `openbotctl on`; if the installed host-mode was
   accidentally overwritten, restore
   `/root/openbot-0.0.5/pre-astra/openbot-host-mode` first.
3. Verify `host_impl=go`, `version=0.3`, app reconnects.
4. If the Rust binary/controller must be reverted, copy from
   `/root/openbot-0.0.5/pre-astra/` (installer also keeps
   `/usr/local/bin/openbot-headless.bak.<timestamp>`).
5. Never downgrade the module ZIP; never downgrade the database blindly. Back up
   `/var/lib/openbot/.config/OpenBot/openbot.db*` before any version flip.

## Single prompt (paste this to Astra)

```text
Você é o Astra, com root no DeiviCel (POCO X7 Pro, rodin), acesso ao PC-casa do
Deivi e ao monitor virtual. Sua missão é fechar a ÚNICA validação pendente do
OpenBot-Server 0.0.5 no aparelho real, com o app oficial como cliente. O PC já
está validado e o binário AArch64 final já rodou no celular em runtime isolado
(host_impl=rust, PSS 4,8 MiB, Go host intacto).

Leia primeiro o ANDROID-HANDOFF.md desta pasta (no repo:
docs/android-astra-handoff.md). Ele tem o snapshot do aparelho, paths, comandos,
matriz T0–T19, evidência e rollback. Siga-o; não improvise caminhos.

Artefatos já preparados no PC e no celular em /root/openbot-0.0.5/:
openbot-module-0.0.5.zip, openbot-server-0.0.5-android-aarch64.tar.gz,
SHA256SUMS, este handoff e este prompt. Confira com
`cd /root/openbot-0.0.5 && sha256sum -c SHA256SUMS`; o daemon dentro do tarball
é 91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2.

Contexto que você NÃO pode quebrar:
- ssh deivicel cai no chroot Arch como root. Para Android/módulo use
  `nsenter -t 1 -m -- ...` (o /data do chroot não é o /data do Android).
- Já existe um host Go ativo: openbot-go-hostd 0.3, pid 12156,
  host_impl=go, conta assinada, app conectado, 266 capabilities. A config viva é
  /etc/openbot-headless.conf -> /etc/openbot-headless-go.conf. NÃO mate o Go
  fora da Fase B; restaure-o no mesmo bloco.
- O módulo instalado é 0.1/versionCode 10. O ZIP 0.0.5 tem versionCode 5:
  NÃO instale o ZIP neste aparelho. Do tarball, copie SÓ
  openbot-headlessd e openbot-headless; NÃO rode install.sh (ele sobrescreve
  o openbot-host-mode com a versão que não conhece `go`).
- O Rust antigo em /usr/local/bin/openbot-headlessd (11 MB) será substituído
  pelo final 14,4 MB, SHA 91b59144…; copie binário, controller e configs para
  /root/openbot-0.0.5/pre-astra/ antes.
- O watch atual está sem watchdog: watchdog.pid está vazio e não há processo
  watchdog. Não conte com auto-restart; para T4, inicie o watchdog manualmente
  ou marque UNVERIFIED. O módulo novo não deve ser instalado (downgrade).
- Bateria no snapshot: 19%, mas agora AC powered=true, ~24%, 42 °C. Espere
  carregar; a tela pode estar acordada. Para Doze, use force-idle e registre.
- A config rust atual tem ACP errado (/var/lib/openbot/.bun/bin/opencode);
  use /var/lib/openbot/bin/opencode-rodin (opencode v2.4.6). openbot é uid 0.
- Sessão de conta: /var/lib/openbot/.config/OpenBot/openbot-central-auth-v1.bin
  (492 B, root 600). Nunca imprima/copie esse blob.
- Repo: /home/deivi/Projetos/OpenBot-Server está na branch bun; origin/rust do
  handoff é o fonte final. Não faça checkout por cima do bun; para auditar use
  `git archive origin/rust | tar -x -C /tmp/openbot-rust-final` (mapa dos
  arquivos no handoff).
- Não toque nos worktrees/branches locais sem upstream (chore/ram-idle-sample,
  chore/verify-bun-mode, docs/wave2-state, feat/browser-bridge-spike,
  issue/2-metrics, issue/3-docs-links), no fork openbot-0850 nem no Go
  /home/deivi/Projetos/.wt/server-go. Não faça push/tag/release.
- Não rode `~/.local/bin/watch-rodin-run` (nem com --help): ele inicia um
  watcher do repo opencode-rust-lts a cada 45 s. Nenhum build estava ativo.
- Monitor virtual: /home/deivi/Projetos/VirtualDisplay-MCP; use vd_start,
  vd_screenshot, vd_tap, vd_text, vd_key, vd_stop (scrcpy headless, tela
  principal intocada). vd_start/vd_stop foram verificados; ao terminar,
  desligue o adbd TCP com
  `nsenter -t 1 -m -- sh -c "setprop service.adb.tcp.port ''; stop adbd; start adbd"`.
  Não peça cliques ao Deivi.

Fases (pode encadear subprompts, mas mantenha os gates):
A. Copiar só openbot-headlessd e openbot-headless do tarball e rodar o Rust em
   paralelo, com control dir/userData/workdir separados e PUBLISH=0/SIGNAL=0;
   confirmar host_impl=rust, versão 0.0.5, idle, PSS baixo; parar e confirmar
   que o Go continua pid 12156.
B. Parar o Go com openbotctl off, rodar `openbot-host-mode rust` (a versão
   instalada conhece go) e `openbotctl on`, parear no app oficial via monitor
   virtual, rodar T10–T19 e RESTAURAR com `openbot-host-mode go` +
   `openbotctl on` mesmo se falhar.
C. Se pedido, testar boot com Rust e restaurar Go; nunca instalar o ZIP 0.0.5
   (versionCode menor), nunca rodar o install.sh do tarball e nunca substituir
   o módulo inteiro.

Regras:
- Para cada gate, cole o comando e a saída que prova PASS/PARTIAL/UNVERIFIED.
- Redija email/token; não declare "funciona" sem saída.
- Salve evidência em /var/lib/openbot/astra-evidence-<data>/ e puxe com scp.
- No fim entregue: T0–T19, PSS/threads/fds/temperatura, logs limpos, problemas,
  diffs locais e rollback. O objetivo só termina quando o app oficial parear,
  conversar e sobreviver a um reboot com o host Rust, e o Go voltar ao normal.
```
