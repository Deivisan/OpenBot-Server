# Android handoff — single prompt for Astra (2026-12-12)

This is the only validation still pending: run the 0.0.5 bundle on the real
POCO X7 Pro (`rodin`), with the official Android app as the client. Everything
that can be proven on the PC is already green. This file is self-contained:
hashes, install commands, config, test matrix, evidence format, rollback and
the prompt to paste.

**Model note (researched 2026-12-12).** OpenAI released **GPT-6.3 Astra** on
2026-12-11 (`gpt-6.3-astra`): 1,050,000-token context, 128,000 max output,
text/image/audio input, computer use and persistent mode (up to 24 h in the
Responses API). The prompt below therefore allows a long chain of subprompts
and does not assume a single short turn. Sources:
<https://openai.com/index/introducing-gpt-6-3-astra/> and
<https://developers.openai.com/api/docs/models/gpt-6.3-astra>.

## Artifacts

Local folder: `~/Downloads/OpenBot-Server-0.0.5-arm64-local/` on the PC.
Copy the whole folder to the phone, e.g. `/sdcard/Download/openbot/`.

| File | SHA-256 |
|---|---|
| `openbot-module-0.0.5.zip` (KernelSU) | `283117f0204e0751bdff0e570f178e20396966a9decb646cc088659b65c5e70d` |
| `openbot-server-0.0.5-android-aarch64.tar.gz` (chroot) | `0e89cc59bb1e1f49d1a8b8a33c3cb5a7e3247e8dba50199d1163c808e105f98f` |
| daemon inside the tarball (AArch64 musl) | `91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2` |
| `SHA256SUMS` | verifies every file in the handoff folder (archives + handoff/prompt/README); the daemon hash above is separate |

The PC gates: 723 release tests, Clippy, remote e2e 463 extras, ARM64
musl/GNU smoke + ACP under QEMU. The bundle was installed in a fake root and
started by its own controller with the AArch64 host under QEMU (`start` 1 s,
`control_ok=1`, `agent_state=idle`, `stop` 1 s, no leftovers). **Do not repeat
those PC builds on the phone; the phone gate is runtime, radio, Doze, LMK and
the real agent.**

## What the phone must already have

- KernelSU Next (or a KernelSU-family manager) with root; `su -c id` = uid 0.
- An AArch64 Linux chroot, default `/data/arch`, with the Arch Linux module
  mounts (`/proc`, `/sys`, `/dev`, `/run`). The module can ask
  `/data/adb/modules/ArchLinux/bin/archctl repair --quiet` to fix mounts.
- The official OpenBot app installed, signed in to the **same account** the
  host will use. The distributed APK is 1.4.15 (build 37); the source tag
  declares 1.4.17 — do not silently replace the installed app.
- `opencode` (ACP) installed **inside the chroot** and executable by the
  `openbot` service user. If it is under `/root`, either install it in
  `/usr/local/bin` or grant the service user execute/traverse permission.
- No second host on the same phone. Stop any old Bun/controller instance
  before installing; only one process may own `control.sock`.

## Install (copy/paste, adjust paths only if yours differ)

### 1. Verify the copies

```sh
su -c 'cd /sdcard/Download/openbot && sha256sum -c SHA256SUMS'
# If toybox sha256sum lacks -c, compare manually:
# sha256sum openbot-module-0.0.5.zip openbot-server-0.0.5-android-aarch64.tar.gz
# daemon hash after unpacking (step 3):
# sha256sum /usr/local/bin/openbot-headlessd
```

### 2. Install the KernelSU module

Use the KernelSU manager UI: **Modules → Install → openbot-module-0.0.5.zip**.
Do not reboot yet. If `ksud` exists, the equivalent is:

```sh
su -c 'ksud module install /sdcard/Download/openbot/openbot-module-0.0.5.zip'
```

### 3. Install the chroot bundle

```sh
su -c 'cp /sdcard/Download/openbot/openbot-server-0.0.5-android-aarch64.tar.gz /data/arch/root/'
su -c 'chroot /data/arch /bin/sh -c "cd /root && tar -xzf openbot-server-0.0.5-android-aarch64.tar.gz && cd openbot-server-0.0.5-android-aarch64 && sh install.sh"'
```

The installer writes `/usr/local/bin/openbot-headlessd`, the controller,
`openbot-host-mode`, `/opt/openbot`, and seeds
`/etc/openbot-headless-rust.conf` / `-bun.conf`. It does **not** start a live
instance and does **not** overwrite an existing active choice.

### 4. Service user, workspace and ACP

Inside the chroot (`chroot /data/arch /bin/sh`):

```sh
id openbot >/dev/null 2>&1 || {
  SHELL_BIN=/usr/bin/nologin
  [ -x "$SHELL_BIN" ] || SHELL_BIN=/bin/false
  useradd -r -m -d /var/lib/openbot -s "$SHELL_BIN" openbot
}
install -d -o openbot -g openbot /var/lib/openbot /opt/openbot
ACP=$(command -v opencode || true)
[ -n "$ACP" ] || { echo 'opencode/ACP not found in chroot'; exit 1; }
[ -x "$ACP" ] || { echo "ACP not executable: $ACP"; exit 1; }
runuser -u openbot -- test -x "$ACP" || { echo 'openbot cannot execute ACP'; exit 1; }
```

Add the ACP path to the live config (the fresh install points the live symlink
at the Rust config):

```sh
CONF=/etc/openbot-headless.conf
grep -q '^OPENBOT_HEADLESS_ACP_BIN=' "$CONF" ||
  printf 'OPENBOT_HEADLESS_ACP_BIN=%s\n' "$ACP" >> "$CONF"
grep -q '^OPENBOT_HEADLESS_HOST_BIN=' "$CONF" ||
  printf '%s\n' 'OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd' >> "$CONF"
# Lazy ACP is already seeded; verify:
grep -E '^OPENBOT_HEADLESS_(WARMUP|AGENT_IDLE_TIMEOUT_S)=' "$CONF"
```

### 5. Account session (do not print it)

Publishing needs the encrypted session blob written by the OpenBot account
login, at the host `userData` (default
`/var/lib/openbot/.config/OpenBot/openbot-central-auth-v1.bin`). If a previous
Bun host on this chroot already had it, keep it. Otherwise the host stays
`signed_out` and local-only — **stop and ask Deivi to provision the session**;
do not invent a login, do not print the blob or a token.

```sh
ls -l /var/lib/openbot/.config/OpenBot/openbot-central-auth-v1.bin 2>/dev/null
# If it exists under another user's home, copy without printing, then:
# install -o openbot -g openbot -m600 <blob> /var/lib/openbot/.config/OpenBot/openbot-central-auth-v1.bin
```

### 6. Reboot, then boot check

```sh
su -c 'reboot'
# after boot:
su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl diag'
su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl status --json'
```

Expected: `host_impl=rust`, `running=1`, `control_ok=1`, one host and one
watchdog; `agent_state=idle` until the first turn (lazy ACP). If it fails,
read `/data/adb/openbot/module.log` and
`/var/lib/openbot/openbot-headless.log` before changing anything.

## Test matrix (mark PASS / PARTIAL / UNVERIFIED, never guess)

Run from the PC with ADB, or from a root shell on the phone. Get the host PID
with:

```sh
PID=$(su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
```

| # | Gate | Command / evidence | Pass condition |
|---|---|---|---|
| T0 | Preflight | `su -c 'id; getprop ro.product.device; getprop ro.build.version.release'`; `uname -m` in chroot | uid 0, `rodin`, `aarch64` |
| T1 | Hashes | `sha256sum -c SHA256SUMS`; daemon hash | matches the table above |
| T2 | Boot | `openbotctl diag`; `cat /data/adb/openbot/module.log` | one `start rc=0`, one host, one watchdog |
| T3 | Lifecycle | `openbotctl on` twice; `off`; `on`; `restart` | second `on` keeps the same PID; stop is clean; restart gives a new PID |
| T4 | Watchdog | `kill -9 "$PID"`; wait up to 90 s; new PID; `ps -A | grep -E 'openbot-headlessd|opencode'` | respawn, no orphan ACP, no double host |
| T5 | Manual stop | `openbotctl off`; wait 2 watchdog intervals; status | stays stopped; `on` resumes |
| T6 | Chroot down | only if reversible; otherwise mark UNVERIFIED | `status` answers with `chroot=down`, does not hang |
| T7 | Load/stale | hold the host busy or pause it; `openbotctl status --json` | answers, `stale=1` when applicable, no 60 s hang |
| T8 | Resources | sample `PID` for 3 min: `/proc/$PID/status` (VmRSS, Threads), `ls /proc/$PID/fd | wc -l`, `dumpsys meminfo`, `/proc/pressure/memory`, thermal zones, battery | RSS/threads/fds stable, no swap/OOM, temperature reasonable |
| T9 | ACP lifecycle | one real chat turn; wait for idle reaper (temporarily set 60 s, back up config, restart, restore 900); check ACP child gone | first turn works; ACP exits after idle; host PSS falls |
| T10 | Pairing | app → same account → host appears; host log `[remote] registered host=…`; status `account=signed_in` | app connects; Ed25519 auth; no loop |
| T11 | Chat | send a message, stream, interrupt, retry | text/tool flow works; no duplicate turn |
| T12 | Approval | ask the agent to run a shell/edit tool that requests permission | app shows the request; approving/cancelling works (this is the protocol-10 compression fix) |
| T13 | Attachments | upload/download a small file | bytes match; no truncation |
| T14 | Queue | send a second turn while one runs | queued/202, then delivered once |
| T15 | Badges | app sidebar with 2+ agents, unread threads | per-agent counts load in one refresh; no missing badges |
| T16 | Network | Wi-Fi ↔ mobile data during a live session; check `remote_signal`/`remote_peers` | reconnects without a host restart |
| T17 | Doze/screen off | screen off 15 min (or `dumpsys deviceidle force-idle`), then return | status and chat recover |
| T18 | Reboot again | reboot; app reconnect | host returns, one host, one watchdog, chat still there |
| T19 | Logs | `logcat -d` filtered; `dmesg | grep -i -E 'oom|lowmemory|lmk'`; host log | no panic, no fatal, no OOM kill |

If a gate is destructive (chroot down, force-idle), take a snapshot/backup
first; if you cannot restore it, mark **UNVERIFIED** and continue. Do not
factory-reset, do not wipe `/data`, do not uninstall the user's apps.

## Evidence to leave on the phone

Create one folder and keep raw output (redact tokens/emails):

```sh
mkdir -p /sdcard/Download/openbot/evidence-$(date +%Y%m%d-%H%M)
# status/diag/metrics, module.log, host log, process samples, dumpsys battery,
# thermal zones, memory pressure, logcat/dmesg filtered, app screenshots.
```

Pull it to the PC with `adb pull /sdcard/Download/openbot/evidence-…` if ADB
is available. The final report must list every gate as **PASS / PARTIAL /
UNVERIFIED**, the exact command/output that proves it, and the artifact hashes.

## Rollback

1. `openbotctl off` and confirm no host/watchdog remains.
2. Back up `openbot.db*` and `/etc/openbot-headless.conf` before any change.
3. Prefer `openbot-host-mode bun` if the Bun tree/session is still installed;
   verify `host_impl=bun` in status.
4. To remove: KernelSU manager → Modules → OpenBot → remove (or
   `ksud module remove OpenBot`), then reboot. The chroot installer leaves
   `.bak.<timestamp>` controller backups; restore one if needed.
5. Never downgrade the database blindly. If the app/database complains about a
   newer schema, restore the backup taken before the test or reinstall the
   matching app version.

## Single prompt (paste this to Astra)

```text
Você é o Astra, rodando no PC-casa do Deivi com root no POCO X7 Pro (rodin) e
acesso ao monitor virtual. Sua missão é fechar a ÚNICA validação pendente do
OpenBot-Server 0.0.5: instalar e testar o bundle no celular real, com o app
oficial como cliente. O PC já está validado; não repita builds pesados.

Autoridade e escopo:
- Você pode auditar o código-fonte como quiser (leitura, grep, testes, análise
  de segurança, runtime), encadear subprompts seus e usar modo persistente.
- Você tem root no aparelho e pode usar screencap/input/monitor virtual para
  operar o app. Não dependa do Deivi para cliques ou para ler a tela.
- Pode corrigir o que for necessário para o teste, em branch/worktree local,
  com diff e commit local. NÃO faça push, não publique release, não altere o
  repositório remoto.
- Nunca imprima tokens, session blob, senhas ou chaves em output, log, commit
  ou relatório. Redija e-mail/token.
- Não apague dados do usuário, não faça factory reset, não desinstale apps
  alheios. Testes destrutivos só com backup reversível; se não puder reverter,
  marque UNVERIFIED.
- Se algo bloquear (sem sessão de conta, sem ACP, bootloop, OOM), pare, colete
  evidência e reporte; não invente credenciais.

Artefatos (confira os SHA-256 antes de instalar):
- /sdcard/Download/openbot/openbot-module-0.0.5.zip
  283117f0204e0751bdff0e570f178e20396966a9decb646cc088659b65c5e70d
- /sdcard/Download/openbot/openbot-server-0.0.5-android-aarch64.tar.gz
  0e89cc59bb1e1f49d1a8b8a33c3cb5a7e3247e8dba50199d1163c808e105f98f
- daemon dentro do tarball:
  91b59144cd6d027e8c024eff7fdb45545d4fce546f1b09797b7095afd389e6c2

Procedimento: siga ANDROID-HANDOFF.md nesta pasta (no repo:
docs/android-astra-handoff.md) na ordem T0–T19.
Resumo: verificar hashes; instalar o ZIP do KernelSU e o tarball do chroot;
criar/ajustar o usuário openbot, /opt/openbot e OPENBOT_HEADLESS_ACP_BIN;
garantir a sessão de conta existente sem imprimi-la; reboot; confirmar um host
e um watchdog; rodar a matriz (boot, lifecycle, watchdog, stop manual, chroot
down se reversível, load/stale, recursos com ACP real, pairing, chat,
aprovação, anexos, fila, badges, rede, Doze, reboot, logs). Para o reaper,
faça backup do conf, use 60 s temporariamente, teste e restaure 900 s.

Regras de evidência:
- Para cada gate, cole o comando e a saída que prova PASS/PARTIAL/UNVERIFIED.
- Salve tudo em /sdcard/Download/openbot/evidence-<data>/ e puxe para o PC.
- Não declare "funciona" sem saída; se não testou, diga UNVERIFIED.
- No fim, entregue: tabela T0–T19, PSS/threads/fds/temperatura, logs limpos,
  problemas encontrados, diffs locais (se houver) e rollback executado ou
  pronto. O objetivo só termina quando o app oficial parear, conversar e
  sobreviver a um reboot com o host Rust no chroot.
```
