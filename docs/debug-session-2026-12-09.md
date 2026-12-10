# Sessão de debug — OpenBot host Go no POCO (2026-12-09)

Nota de encerramento da sessão. Cobre: fixes deployados, bugs conhecidos,
artefatos de auto-teste e o incidente de RAM/tmpfs. Referências de código no
worktree `~/Projetos/.wt/server-go` (branch `go`).

## Ambiente
- Aparelho: **POCO X7 Pro (DeiviCel)**, Android 16, kernel 6.6.163, root (Magisk/KernelSU).
- Userspace: **Arch Linux ARM** sobre o Android, compartilhando o **mesmo mount namespace** (PID 1 = `/system/bin/init`). Não é proot com userns (`uid_map` vazio); tem CAP_SYS_ADMIN.
- Host: `openbot-go-hostd 0.0.1-go-headless`, disparado por `openbot-headless` (chroot Arch).
- Fluid: Termux + opencode em split screen; app OpenBot em primeiro plano.

## Estado atual (fim da sessão)
- Host: `phase=online`, `peers=1`, `account=signed_in`, host RSS ~47 MB.
- App: reaberto (RSS ~676 MB — observar possível crescimento/leak no **cliente**).
- Temperatura: ~65 °C (render do app + systemui + Termux/opencode em split screen; não é swap).
- RAM: `MemAvailable` ~4,2 GB; `zram` físico ~1,56 GB; `/tmp` ~193 MB.

## Fixes deployados
### K1 — runtime-snapshot de conexão derrubava o peer (**CORRIGIDO e no ar**)
- Sintoma: app "desconectado"; log `malformed event`, peer cai ~1 s, loop.
- Causa: o snapshot unicast (`runtime-snapshot-request` → `HandleRequest` → `EmitMapToPeer`) era projetado **sem** o round-trip JSON que injeta `botId`; saía `latestMessages[].agentId`, e o validador v1 do app (`isV1RuntimeMessage`) exige **`botId`** → `invalid` → queda.
- Correção: `teamapi.AgentEventsFinalProjectSnapshotForPeer` normaliza o payload por JSON antes de injetar `botId` (vale para unicast **e** broadcast). Teste: `TestAgentEventsFinalProjectorInjectsWireBotID`.
- Deploy: binário arm64 em `/usr/local/bin/openbot-go-hostd`; rollback em `/root/openbot-backup-go-hostd-1796861992`; validado `remote_peers=1`, 0 `malformed`, 1 snapshot por conexão.

## Bugs conhecidos (ver `self-test-report.md`)
- **K2 — Pensamento (commentary) não aparece/não fecha.** Host Go não anuncia `conversation-delta-item-type-v1` de forma útil e o `thoughtSink` emite delta **sem `itemType:"commentary"`**. Suspeita forte: o peer do app não reivindica a capability → o `itemType` é removido no fan-out por peer.
- **K3 — Lista de tarefas (todowrite) não aparece.** O Go só preenche `planSteps` no runtime-snapshot; **não emite a mensagem de conversa `itemType:"plan"`** (`${turnId}:plan`) que o `chat-plan.tsx` renderiza. No auto-teste o Droid **narrou** o todowrite em texto (não chamou a ferramenta), então `planSteps` ficou vazio.
- **K4 — Turno "não encerra".** O host **emitiu** `turn-completed` (status `completed`), mas a UI continuou em "pensando". Último `runtime-snapshot` veio com `activeTurns` preenchido, sem snapshot de limpeza depois; bolha de streaming não finalizada.
- **K5 — Teste flaky por fuso** (`TestAnalyticsFinalRecordUsageDeltasAndDedupe`), não-runtime.

## Artefatos de auto-teste
- Prompt: `docs/self-test-prompt.md` (repo) e `.agents/self-test/prompt.md` (workspace do agente).
- Relatório: `docs/self-test-report.md` (repo) e `.agents/self-test/report.md` (o agente anexa lá).
- Skill dos agentes: `.agents/skills/openbot-self-test/SKILL.md`.
- Execução feita: Comandante Droid / `opencode-go/deepseek-v4.1-flash` (2026-12-09T21:34-03). Resultado registrado no relatório.

## Incidente de RAM / tmpfs (lição)
- **`/tmp` é tmpfs (RAM)** — mount **stock do Android**, herdado pelo chroot (`master:200000`, irmão de `/dev`; fstab do Arch vazio). **Não é erro de montagem nosso.**
- O erro foi **de uso**: 4,1 GB de build/artefatos em `/tmp/opencode`, que sob pressão foi swapado para o **zram** (~4 GB físicos).
- Ações:
  - Mover útil para disco f2fs em **`/home/deivi/.cache/openbot-debug`**: `probe-20261209-204013` (contexto!), `apkfallback`, `real-db`, `vd-mcp`, amostras.
  - Apagar lixo: `audit-rodin-display` (1,7 G), binários antigos do hostd, `zig`, `rodin-install`, `p1-fixture-real`, `go-build` temp (240 M).
  - Force-stop de 14 apps ociosos (mantidos: YouTube Music, Termux/opencode, OpenBot, teclado, GMS, systemui, launcher).
- Resultado: `/tmp` **4,4 G → 193 M**; `MemAvailable` **1,2 → 4,2 GB**; zram físico **4,16 → 1,56 GB** (~2,6 GB de RAM física recuperada).

### Regra permanente
- **Nada grande em `/tmp` (RAM).** Builds/artefatos/DBs → disco (`/home/deivi/.cache/openbot-debug`).
- Para ferramentas que respeitam `TMPDIR`:
  ```sh
  export TMPDIR=/home/deivi/.cache/tmp; mkdir -p "$TMPDIR"
  ```
- Não remontar `/tmp` (mount é compartilhado com o Android → risco). Se necessário, só em namespace privada.

## Segurança / não perder config
- Não instalar o APK fallback (`OpenBot-1.4.15.apk`) sobre o oficial: **mesmo pacote** `run.openbot.mobile`, assinatura Play → falha ou substitui/reseta.
- App oficial é **release, não debuggable** (`run-as` bloqueado).
- Backups: binário antigo do host em `/root/openbot-backup-go-hostd-1796861992`; artefatos preservados em `/home/deivi/.cache/openbot-debug`.

## Próximos passos
1. **Camada 1 (host, local, sem nuvem):** debug gateway no control socket (`/v1/debug/peer` com claims crus+expandidos, `/v1/debug/capabilities` ao vivo, `/v1/debug/events?since=`, `/v1/debug/turns`, `/v1/debug/trace/<turnId>`) + journal rotativo + trace por turno. Resolve o ponto cego de K2 (o app reivindica `conversation-delta-item-type-v1`?).
2. **K3/K2:** emitir `itemType` (commentary/final_answer) e a mensagem `plan` no `todowrite`; anunciar a capability de forma útil.
3. **APK debug (PC, sem keystore):** variante `applicationIdSuffix ".debug"` + `assembleDebug` (debug keystore auto) + DebugBridge localhost (claims/verdicts/UI). Instala ao lado do oficial.
4. **Minerar offline** o probe preservado (123 XMLs) para confirmar se "pensando"/cartão de plano chegavam a renderizar.

## Correção no OpenCode (prevenção — aplicada)
O doc do repo registra o incidente; para **impedir de repetir** no harness:
- **`~/.zshenv`**: `TMPDIR/TMP/TEMP/GOTMPDIR` agora apontam para
  `$HOME/.cache/tmp` (disco f2fs). Vale para todo shell zsh não-interativo
  (o shell tool). Verificado: novo `zsh -c 'echo $TMPDIR'` → `~/.cache/tmp`.
- **`.opencode/agents/go-orchestrator.md`**: o bloco de build/dump deixou de
  usar `/tmp/opencode` (agora `$HOME/.cache/openbot-debug`) e ganhou a regra
  “Temp/artefatos NUNCA em /tmp no POCO (é RAM); use ~/.cache/openbot-debug”.
- Efeito: novas sessões/shells já usam disco; processos antigos mantêm o env
  antigo até reiniciar. Reversível (remover o bloco do zshenv / reverter o .md).
