# Changelog

## 0.0.2 — 2026-12-05 · host base OpenBot 0.85.0

- **Host base:** fork branch `headless-server-mode-0850`, merge do upstream
  **v0.85.0** (802 commits desde a 0.81.3). Host reporta `0.0.4-headless`.
- **Controlador:** soma de CPU não quebra mais quando um filho sai entre a
  leitura de `ps` e `/proc` (o `status` cuspia `arithmetic syntax error`).
- **Qualidade:** gate de boot usa runtime dir `0700` — exigência nova do
  `server-mode` a partir da 0.82.
- **Turno real:** o teste espera o turno de criação do agente terminar e amarra
  a resposta ao `turnId` da mensagem enviada (antes lia a resposta errada).
- **Sem Electron:** o host continua 100% Bun; 12/12 gates e turno real
  (texto + ferramenta de banco) medidos no rodin.
- **Painel:** seletor **EN / PT-BR** no rodapé. A escolha segue
  `OPENBOT_CONFIG.lang` → preferência salva → idioma do navegador (padrão
  pt-BR), e fica gravada no `localStorage`. Texto estático e dinâmico passam
  pelo mesmo dicionário — inclusive o primeiro paint, antes do primeiro
  `status`. IDs de elemento e a bridge de ações não mudaram.
  (contribuição de @NginxL, PR #5 — fecha a issue #1)
- **Instalação:** `bun/install.sh` voltou a funcionar na árvore do repo (ele
  apontava para `bun/bin/`, `bun/etc/` e `bun/VERSION`, que só existem no
  tarball) e agora aceita os dois layouts, lendo a versão do `module.prop`
  quando não há `VERSION`.

## 0.0.1 — 2026-11-30 · first public release

The server mode OpenBot never had: the host runs **on the phone**, clients connect **to the
phone**, and the KernelSU panel is one more control surface.

### Host & lifecycle

- `openbot-headless` controller: `start | stop | restart | status --json | metrics | logs`,
  pidfile, `flock` start lock, spawn as a dedicated user, log in append mode with rotation and
  `host saiu rc=N` on unexpected exit.
- Background actions (`on|off|restart --bg`) answer in **~31 ms** and write the result to
  `last-action.json`; the panel follows the real stages (`parando…` → `subindo…` → `Online`).
- `status` never depends on the runtime: if the chroot is unmounted it still answers from
  `/proc`, `meminfo`, `power_supply`, `thermal_zone`.
- CPU reported as **0–100 % of all cores** (per-core percentages were a visual bug).
- CPU sampling reuses the previous sample (`cpu.cache`): status **4 s → 0.06 s** with the host
  stopped.
- Watchdog double-checks before respawning (a start can take tens of seconds); no two hosts.
- Sticky `manual-stop`, `Auto: on/off`, boot service.

### Panel (KernelSU-family WebUI)

- Power card with confirm-on-stop, live device RAM (used/total/free/%), host tree RSS, CPU,
  load, threads, swap, battery, temperature, cores, account block, logs, auto-start.
- First paint from the last known values; real latency in the footer; staged progress with
  indeterminate bar and elapsed chip; skeleton before the first data.
- Only the **async** bridge form (`ksu.exec(cmd, '{}', cb)`) — the 1-arg overload is synchronous
  and returns just the last line.
- `window.OPENBOT_CONFIG = { module, ctl, state }` — works under any module id/state dir.

### Access levels

Root optional: full system (any Root manager), controlled (ADB/Shizu-style shell, uid 2000),
isolated (Termux) or container. Capability matrix, allow-list wrapper and multi-bot isolation
in `docs/access-and-control.md`.

### Runtimes

KernelSU-family module · any chroot/distro · Termux (no root) · Docker/Podman (same compose
file) · plain desktop. Nothing pinned to a version.

### Reliability fixes

- Tree RSS walked only direct children (missed the agent's grandchild).
- `to_json` emitted an empty key for lines without `=`; `json_out` broke on backslashes.
- `restart --json` reported success even when the start failed.
- `logs abc` broke `tail`.
- Stopping without the chroot left the agent child orphaned.
- `post-fs-data` made only one script executable.

### Measured (POCO X7 Pro 5G · Android 17 · Arch chroot · Bun 1.4.5)

31 ms per action · start 6–9 s · `status` 0.17 s · host tree 686–883 MB with no leak
(threads 21→13, fds 32–41→32) · idle CPU 0.1–0.5 % of 8 cores.

### Boot fix (2026-12-02)

- A real reboot wipes `/run` (tmpfs), so `/run/openbot-headless` disappeared and
  `openbot-headless start` died on `start.lock: No such file or directory`
  before `ensure_dirs`. The runtime directory is now created **before** the
  lock; `openbot-start` and the module `service.sh` recreate it too.
- Regression guard: `tests/openbot-boot-runtime.sh` (DevSan-Zsh) checks the
  order and the boot recreation.
