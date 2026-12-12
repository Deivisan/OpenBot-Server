# Test gates — inventário do aparelho (rascunho 01)

> **Status 2026-12-12:** this is the 2026-12-06/07 inventory, kept as a
> reference. The ready-to-run device gate is
> [`../android-astra-handoff.md`](../android-astra-handoff.md) (hashes, install,
> T0–T19, evidence, rollback); the PC side is already green.

> Contexto coletado por subagente em 2026-12-06/07, branch `rust`, sem execução no
> aparelho. Serve de base para `docs/test-gates.md` (o plano consolidado PC + aparelho).
> Nada aqui foi rodado: comandos e caminhos são leitura de código.

## 1. Ciclo de boot e contratos

### 1.1 KSU → `service.sh` → controller → host

1. **`post-fs-data`**: o KSU executa `module/post-fs-data.sh`. Ele conserta
   dono/modo/contexto SELinux do `webroot` (se o módulo foi instalado por `adb push`,
   a página abre em branco) e deixa os scripts executáveis — `module/post-fs-data.sh:12-30`.
2. **`service`**: `module/service.sh`:
   - estado em `OPENBOT_MODULE_STATE` (default `/data/adb/openbot`), log `module.log` — `:5-12`;
   - respeita `autostart=0` e `manual-stop` — `:14-15`;
   - espera `sys.boot_completed=1` por até 300 s e depois dorme 12 s — `:17-19`;
   - espera até 60 s o chroot ter `$ARCH/usr/bin/env`; sem chroot, sai — `:21-26`;
   - se falta `/run/.devsan-mounts-ok`, pede reparo ao módulo ArchLinux — `:30-33`;
   - recria `/run/openbot-headless` (tmpfs some no reboot) — `:38`;
   - roda `chroot $ARCH ... /usr/local/bin/openbot-headless start` com timeout 120 s — `:41-44`;
   - grava `start rc=N` — `:45-46`;
   - sobe **um** watchdog via `setsid nohup` — `:51-55`.
3. **Controller** (`/usr/local/bin/openbot-headless`): lê `/etc/openbot-headless.conf`;
   `RUNDIR=/run/openbot-headless`, `control.sock`, `openbot.pid`, `start.lock`,
   `status.cache`, `cpu.cache` — `bun/openbot-headless:24-51`.
   - `start`: já rodando → imprime e sai 0; senão `flock`, limpa `manual-stop`, rotaciona
     log e lança `setsid runuser -u openbot -- env ...` — `:215-292`;
   - host = `bun run packages/server-headless/src/main.ts` ou, com
     `OPENBOT_HEADLESS_HOST_BIN`, o Rust — `:224-233, 283-292`;
   - espera até `START_TIMEOUT` (45 s) o socket responder `account=` — `:50, 296-321`.
4. **Host**: Rust escuta `control.sock` e serve `/v1/status`, `/v1/health`,
   `/v1/metrics`, `/v1/models`, `/v1/model`, `/v1/chat`, `/v1/logs` —
   `rust/openbot-headlessd/src/main.rs:31-46, 307-323`.
5. **Watchdog**: a cada `OPENBOT_WATCHDOG_INTERVAL` (60 s) respeita
   `autostart`/`manual-stop`, exige chroot, pergunta `running`, recheca após 5 s e chama
   `openbotctl on` — `module/bin/watchdog.sh:10, 30-49`.

Caminho alternativo de boot: `/data/adb/service.d/96-openbot.sh`
(`docs/rodin-rust-deploy.md:18`) e o seletor `scripts/openbot-host-mode:9-20`. Se módulo
e `service.d` coexistem, há dois caminhos de boot; `flock`/pidfile evitam dois hosts,
mas o teste deve exigir **um** host e **um** watchdog.

### 1.2 Contrato `openbotctl`

`module/bin/openbotctl` é POSIX sh e responde status sem chroot — `:1-13`.

| Ação | Efeito | Saída | Exit |
|---|---|---|---|
| `status [--json]` | `chroot ... openbot-headless status` (timeout 10 s); fallback `/proc` | key=value / JSON de uma linha | 0 |
| `on`/`start` | remove `manual-stop`, chama `start` (timeout 120 s) | texto | 0 ok; 1 chroot ausente/start falhou; 124 timeout |
| `off`/`stop` | grava `manual-stop`, chama `stop`; fallback mata a árvore | texto | 0 |
| `restart` | `off` + `on` | texto | como `on` |
| `logs [n] [--json]` | tail do log + 10 linhas do `module.log`; `--json` → `log_b64` | texto/base64 | 0 |
| `autostart on\|off` | grava `$STATE/autostart` | key=value | 0; 1 uso inválido |
| `action` | lê `$STATE/last-action.json` | JSON | 0 |
| `diag` | status + log | **texto** | 0 |
| `version` | `0.0.2` | texto | 0 |
| desconhecido | uso | stderr | 1 |
| `on\|off\|restart --bg` | dispara e responde na hora; grava `last-action.json` | `{"ok":"1","action":"...","message":"..."}` | 0 |

Referências: `:98-143` (status), `:145-163` (`--bg`), `:175-212` (on/off),
`:214-227` (logs), `:229-237` (autostart), `:239-255` (diag), `:257-267` (restart),
`:269-283` (dispatch). **Todos os valores JSON são strings** — `:89-96` e
`bun/openbot-headless:439-453`.

Exit codes úteis: o controller tem `is-active` (0 = rodando, 3 = parado) —
`bun/openbot-headless:499-505`; o `openbotctl` não expõe.

### 1.3 Painel ↔ host via `ksu.exec`

O painel **não fala com o unix socket**: executa o `openbotctl` como root pela bridge.

- forma assíncrona de 3 argumentos `bridge.exec(cmd, '{}', cb)`; a de 1 argumento é
  síncrona e devolve só a última linha — `module/webroot/index.html:525-545`;
- `status`: `sh .../openbotctl status --json` — `:701-708`;
- ações: `sh ... <on|off|restart> --bg` + `waitFor` + `sh ... action` — `:760-800`;
- logs: `logs --json` + `atob`/`TextDecoder` — `:843-846`;
- poll de 5 s enquanto visível — `:871`;
- parser aceita JSON ou key=value — `:547-558`.

Conclusão: **a UI não acrescenta capacidade**; tudo é CLI. Um harness sem IA repete as
mesmas chamadas. Para automatizar do PC: `adb shell su -c`, não HTTP.

### 1.4 Observável por ADB

`adb shell` (uid 2000) não lê `/data/adb` nem `/data/arch`: use `su -c`.

| Objeto | Caminho | Significado |
|---|---|---|
| Estado do módulo | `/data/adb/openbot/` | `autostart`, `manual-stop`, `last-action.json`, `webui.log` |
| Log do módulo | `/data/adb/openbot/module.log` | boot, `start rc=`, watchdog (texto livre) |
| Última ação bg | `/data/adb/openbot/last-action.json` | `ok`/`action`/`message` (strings) |
| Watchdog | `watchdog.pid`, `watchdog.lock/` | lock por `mkdir` — `module/bin/watchdog.sh:16-25` |
| Runtime | `/data/arch/run/openbot-headless/` | `control.sock` (600), `openbot.pid`, `launcher.pid`, `start.lock`, `status.cache`, `cpu.cache` |
| Log do host | `/data/arch/var/lib/openbot/openbot-headless.log` | `start:`, `stop: pid`, `host saiu rc=N` |
| Config | `/data/arch/etc/openbot-headless.conf` | host, workdir, userData, runtime, log, persist |
| Processo | `/proc/<pid>/` | `comm`, `cmdline`, `status`, `fd/`, `oom_score_adj` |

Não há logcat próprio do host, log JSONL, contador de restarts nem `last_exit_rc`.

### 1.5 Testes existentes

- `rust/openbot-headlessd/tests/smoke.sh` — contrato do socket, sem agente.
- `tests/acp.sh` + `tests/fake-agent.py` — ACP sem provider (novo, 2026-12-06).
- `tests/e2e-agent.sh` — turno real; **precisa de provider**.
- CI: sintaxe, estrutura do módulo, build Rust + smoke x86_64/aarch64 sob qemu;
  **nenhum job de dispositivo** — `.github/workflows/ci.yml:15, 70-109`.
- Container: healthcheck só `test -S control.sock` — `container/compose.yaml:22-27`.

**Não existe harness no aparelho.** É a maior lacuna.

## 2. Testes de dispositivo possíveis

Pré-requisitos: ADB USB (Wi-Fi cai nos testes de rede); `su -c 'id'` = 0.

### T0 — Preflight

```sh
adb devices
adb shell su -c 'id'
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl status --json'
adb shell su -c 'cat /data/adb/openbot/autostart; ls -l /data/adb/openbot/manual-stop 2>/dev/null'
adb shell su -c 'ls -A /data/adb/openbot | grep -q watchdog.pid && cat /data/adb/openbot/watchdog.pid'
adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid'
```

Oráculo: um host, um watchdog; guarde `pid`/`autostart`/`manual-stop` para o cleanup.

### T1 — `start` idempotente

```sh
adb shell su -c 'time sh /data/adb/modules/OpenBot/bin/openbotctl on; echo rc=$?'
P1=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl on; echo rc=$?'
P2=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
[ -n "$P1" ] && [ "$P1" = "$P2" ] && echo PASS || echo FAIL
```

Segunda chamada: “já está rodando”, mesmo pid, exit 0 — `bun/openbot-headless:245-246`.

### T2 — `stop` idempotente + `manual-stop` pegajoso

```sh
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl off; echo rc=$?'
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl off; echo rc=$?'
adb shell su -c 'ls -l /data/adb/openbot/manual-stop'
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl on; echo rc=$?'
adb shell su -c 'ls /data/adb/openbot/manual-stop 2>/dev/null || echo "removido"'
```

`off` grava o marcador **antes** de saber se há host (`openbotctl:190-212`;
`bun/openbot-headless:326`): um teste que falhe no meio desliga a produção no boot.

### T3 — `restart`

```sh
P1=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl restart; echo rc=$?'
P2=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
[ -n "$P2" ] && [ "$P1" != "$P2" ] && echo PASS || echo FAIL
```

`--bg` volta em ~30 ms com `ok=1`; o resultado final vai para `last-action.json`
(`openbotctl:145-163`, `docs/measured.md:15`). Não confie no `waitFor` do painel: ele
aceita “voltou com pid novo após 12 s” sem ver o down — `index.html:760-777`.

### T4 — Watchdog após `SIGKILL`

```sh
OLD=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
adb shell su -c "kill -9 $OLD"
for i in $(seq 1 90); do
  NEW=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' 2>/dev/null | tr -d '\r')
  [ -n "$NEW" ] && [ "$NEW" != "$OLD" ] && break
  sleep 1
done
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl status --json'
adb shell su -c 'tail -n 25 /data/adb/openbot/module.log'
```

Pior caso ~60 s + 5 s + start; permita 90 s. `SIGKILL` no Rust não roda `kill_on_drop`
do agente (`acp.rs:82-88`): pode deixar `opencode` órfão — o teste deve conferir e
limpar com `off` (mata o grupo).

### T5 — Chroot fora

```sh
adb shell su -c 'ARCH_ROOT=/nonexistent sh /data/adb/modules/OpenBot/bin/openbotctl status --json; echo rc=$?'
adb shell su -c 'ARCH_ROOT=/nonexistent sh /data/adb/modules/OpenBot/bin/openbotctl off; echo rc=$?'
```

`status` responde com `chroot=down` — `openbotctl:84-87, 112, 121-142`. (O fallback já
reconhece o host Rust a partir do commit `eb59b76`.)

### T6 — Status sob carga

```sh
adb shell su -c 'for i in 1 2 3 4; do timeout 30 yes >/dev/null & done'
adb shell su -c 'time sh /data/adb/modules/OpenBot/bin/openbotctl status --json'
PID=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
adb shell su -c "kill -STOP $PID"; sleep 5
adb shell su -c 'time sh /data/adb/modules/OpenBot/bin/openbotctl status --json'
adb shell su -c "kill -CONT $PID"
```

Com o host travado, o controller reusa o `status.cache` por 90 s e marca `stale=1` —
`bun/openbot-headless:381-391`. **O watchdog só olha `running`**, não `stale`: host
travado pode nunca ser ressuscitado — registrar como limitação.

### T7 — RSS / threads / fds

```sh
for i in $(seq 1 7); do
  adb shell su -c 'P=$(cat /data/arch/run/openbot-headless/openbot.pid); echo ts=$(date +%s); grep -E "^(VmRSS|Threads):" /proc/$P/status; echo fds=$(ls /proc/$P/fd | wc -l)'
  sleep 30
done
```

`fds` não existe no JSON; leia `/proc`. Baseline em `docs/measured.md:38-60, 121-134`.

### T8 — `oom_score_adj` / LMK

```sh
PID=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
adb shell su -c "cat /proc/$PID/oom_score_adj; cat /proc/$PID/oom_score"
adb shell su -c "echo -900 > /proc/$PID/oom_score_adj; echo rc=\$?; cat /proc/$PID/oom_score_adj"
adb shell su -c 'cat /proc/pressure/memory'
adb shell su -c 'dumpsys activity lmk 2>/dev/null | head -40'
```

Nenhum código ajusta `oom_score_adj` hoje. `-900` só em aparelho reserva: o kernel pode
matar a UI no lugar.

### T9 — Wi-Fi ↔ dados

```sh
P1=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
adb shell su -c 'svc wifi disable'; sleep 5
adb shell su -c 'svc data disable';  sleep 5
adb shell su -c 'svc data enable';   sleep 5
adb shell su -c 'svc wifi enable'
P2=$(adb shell su -c 'cat /data/arch/run/openbot-headless/openbot.pid' | tr -d '\r')
[ "$P1" = "$P2" ] && echo "pid estável" || echo "host reiniciou"
```

Só faz sentido no modo Bun (WebRTC); o Rust não publica.

### T10 — Reboot

```sh
adb shell su -c 'cat /data/adb/openbot/autostart; ls /data/adb/openbot/manual-stop 2>/dev/null'
adb reboot; adb wait-for-device
adb shell 'while [ "$(getprop sys.boot_completed)" != "1" ]; do sleep 2; done'; sleep 20
adb shell su -c 'sh /data/adb/modules/OpenBot/bin/openbotctl status --json'
adb shell su -c 'tail -n 40 /data/adb/openbot/module.log'
```

Variantes: `autostart off` e `manual-stop` sobrevivem ao boot; restore no `trap`.

### T11 — Concorrência

```sh
adb shell su -c '(sh /data/adb/modules/OpenBot/bin/openbotctl on >/data/local/tmp/a 2>&1 &); (sh /data/adb/modules/OpenBot/bin/openbotctl on >/data/local/tmp/b 2>&1 &); sleep 50; cat /data/local/tmp/a /data/local/tmp/b'
adb shell su -c 'ps -A -o pid=,args= | grep -Ec "[s]erver-headless|[o]penbot-headlessd"'
```

Dois `--bg` simultâneos sobrescrevem `last-action.json`: **sem `action_id`/geração** —
`openbotctl:145-163`. Corrida real.

### T12 — Socket direto (melhor oráculo JSON)

```sh
adb shell su -c 'chroot /data/arch curl -sS --max-time 3 --unix-socket /run/openbot-headless/control.sock http://x/v1/health'
adb shell su -c 'chroot /data/arch curl -sS --max-time 3 --unix-socket /run/openbot-headless/control.sock http://x/v1/metrics'
```

`/v1/health` e `/v1/metrics` são os únicos endpoints JSON estáveis; `/v1/status` é
key=value — `rust/.../main.rs:110-129`.

## 3. O que impede automação hoje

| # | Bloqueio | Onde | Mínimo |
|---|---|---|---|
| 1 | `openbotctl` entra no chroot com `env -i` (só HOME/PATH) | `openbotctl:183, 196`; `service.sh:41-44` | wrapper de entrada por `OPENBOT_HEADLESS_ENTRY` |
| 2 | Watchdog sempre usa o `openbotctl` default | `watchdog.sh:46` | mesmo wrapper no ambiente do watchdog |
| 3 | JSON todo string; sem `fds`/`oom`/`restarts`/`last_exit_rc` | `openbotctl:89-96, 121-142` | JSON tipado com `schema_version` |
| 4 | `--bg` sem correlação ação↔resultado | `openbotctl:145-163` | `action_id` + arquivo por ação |
| 5 | Watchdog ignora `stale`, sem modo “uma passada” | `watchdog.sh:10, 35` | `OPENBOT_WATCHDOG_ONCE`, intervalo propagado |
| 6 | `restart-watchdog.sh` com caminho fixo | `restart-watchdog.sh:3, 8, 9` | usar `MODDIR`/`STATE` |
| 7 | Sem `is-active`/`--wait` no `openbotctl` | `openbotctl:239-283` | expor 0/3 e `--wait estado --timeout` |
| 8 | Sem job de dispositivo no CI | `ci.yml:15, 70-109` | `scripts/device-test.sh` local (adb+jq) |
| 9 | Logs não estruturados | `service.sh:12, 45-46`; `watchdog.sh:27, 42-47`; `bun/openbot-headless:259-334` | `events.jsonl` + `openbotctl events --json` |

## 4. Isolamento no aparelho principal

Receita que funciona **hoje**, sem alterar o módulo: wrapper dentro do chroot,
`OPENBOT_HEADLESS_ENTRY` apontando para ele, `OPENBOT_MODULE_STATE` próprio, runtime e
userData separados, `ACP_BIN=/nonexistent-acp-agent` (o Rust abre o socket e responde
status sem agente — é o truque do `smoke.sh`).

```sh
# /usr/local/bin/openbot-headless-test (no chroot)
#!/bin/sh
exec env \
  OPENBOT_HEADLESS_CONFIG=/etc/openbot-headless-test.conf \
  OPENBOT_HEADLESS_RUNTIME=/run/openbot-headless-test \
  OPENBOT_HEADLESS_USER_DATA=/var/lib/openbot/.config/OpenBot-test \
  OPENBOT_HEADLESS_LOG=/var/lib/openbot/openbot-headless-test.log \
  OPENBOT_HEADLESS_WORKDIR=/var/lib/openbot/Projetos-test \
  OPENBOT_PERSIST_DIR=/var/lib/openbot/openbot-test-state \
  /usr/local/bin/openbot-headless "$@"
```

Riscos no aparelho principal: `off`/`restart`/`SIGKILL` derrubam o app e podem deixar
`opencode` órfão; `manual-stop` é pegajoso e some só com `on`; reboot sem `autostart`
correto desliga a produção; `oom_score_adj` baixo pode matar a UI; `archctl`/desmontar
chroot afeta o sistema todo. Testes read-only (T0, T7, T12) são os mais seguros na produção, mas produção **pode executar** os demais com ordem do dono (2026-12-12) — backup antes, um host por vez, `status` conferido depois.

**Regra de ouro:** teste destrutivo exploratório roda em aparelho reserva ou instância de
teste com `STATE`/`RUNTIME`/`CONTROL_DIR`/`HOME`/userData separados. Com ordem do dono,
execução em produção (matar/reiniciar host, mexer em `manual-stop`/`autostart`, trocar
rede, reiniciar aparelho, trocar de host, enviar mensagens pelo app oficial) está
**autorizada** — não é read-only. Backup antes, nunca dois hosts no mesmo
`control.sock`, e `status` conferido depois.
