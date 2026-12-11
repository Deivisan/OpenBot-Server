# Handoff — próxima sessão (host Go / app OpenBot)

**Leia primeiro este arquivo.** Detalhe dos bugs: [`bugs-current.md`](bugs-current.md).
Histórico da sessão: [`debug-session-2026-12-09.md`](debug-session-2026-12-09.md).

## Estado (2026-12-10 ~22:55 -03)
- Worktree: `~/Projetos/.wt/server-go` (branch `go`); `origin/go` = `b0af99a`
  + `1ec46b6` (fix ingress) pushed this session.
- Host: `openbot-go-hostd 0.0.1-go-headless`, binário **sha256 `93b40c10…`**
  (contém logs de debug temporários). Conf do módulo aponta pro Go.
  Backup do binário anterior: `/usr/local/bin/openbot-go-hostd.bak-ingressfix-20261210`.
- **Reboot provado** (2026-12-10 14:08:12, auto-start KSU→Go no minuto do boot).
- **Ingress corrigido** (`1ec46b6`): socket Signal dos conectores não cai
  mais a cada ~28s (3.152 quedas em ~25h → 0 em 164s no aparelho). Detalhe
  em `bugs-current.md` §CORRIGIDO.
- KSU: `/data/adb/modules/OpenBot` (acessível via `adb shell su -c …`).
- Log do host: `/var/lib/openbot/openbot-headless.log`.
- DB: `/var/lib/openbot/.config/OpenBot/openbot.db` (tabela `projection_thread_messages`).
- ACP: `/var/lib/openbot/bin/opencode-rodin` (opencode 2.4.6);
  config do host em `/var/lib/openbot/.config/opencode/opencode.json` (`experimental.todo:true`).
- Aparelho: POCO X7 Pro (DeiviCel), Android 16, root (KernelSU). NÃO reiniciado ainda.

## Não regredir (fixes já no `go`)
- `0debe58` — página serve `item_type='commentary'` (pensamento do Bun).
- `4619527` — commentary escrito em segmentos `<turnId>:thought[:N]` + mensagem `plan`.
- `668d622` — testes.
- `e017bca` — plano do **`rawInput.todos`** (opencode) + remove flood de sync.
- `3fd7cb9` — tracker + módulo `host_impl=go`.
- Antes: `84810c8/0c41221/e89969e` (claims V10, thought/plan/active-turn, botId),
  `a7cc433/f975151` (temp no disco + docs).
- **Lista de tarefas (K3) confirmada funcionando** pelo usuário; **conexão estável** (K1).

## Fila de trabalho (em ordem, ponta a ponta)
1. **B1 (ALTA) — scroll pro topo + flicker ao enviar/a cada passo.**
   Throttle do snapshot-por-passo (B4) já deployado (`796bed1`, binário
   `cebf4ae8…`); falta o **veredito visual**: abrir o app (estava congelado
   pelo Android nesta sessão: `do_freezer_trap`, `remote_peers=0`), rodar
   `capture.sh` num turno com todowrite e comparar frames. Se persistir,
   é client-side puro (`chat-message-list.tsx`,
   `mobile-workspace-context.tsx`, `sync-client.ts:565`) e o host sai da fila.
2. **B2 (ALTA) — "pensando" não fecha (Muse).** **Provado client-side**
   (2026-12-10, turno `7bb4b844`): host serve `activeTurns: []` pós-turno.
   Nada a fazer no host; correção é no app (`agent-activity.ts`).
3. **B3 (MÉDIA) — raciocínio ao vivo (DeepSeek).** **Fechado sem mudança de
   host**: o APK (protocolo 10) não reivindica
   `conversation-delta-item-type-v1` (provado via `/v1/debug/peer`: 74
   claims crus → 329 expandidas, sem a capability). Aceitar ou atualizar o app.
4. **B4 (MÉDIA)** — throttle do runtime-snapshot por passo. **Feito**
   (`796bed1`); só falta o veredito visual do B1.
5. **B5 (BAIXA)** — teste flaky por fuso. **Corrigido** (`796bed1`).
6. **Teste de reboot** (KSU → Go auto-start). **Provado** 2026-12-10 14:08:12.
7. **Depois que o B1 fechar**: remover a instrumentação temporária
   (§Debug em `bugs-current.md`) e fazer a amostra longa de RAM ociosa
   assentada (host-only, par ACP encerrado) — pendência antiga do #25.

## Gateway de debug (Camada 1, implementado em `796bed1`)
No control socket (`/run/openbot-headless/control.sock`), adicionar:
- `GET /v1/debug/peer` → claims do último peer (crus + expandidos), protocolo, sessão;
- `GET /v1/debug/capabilities` → set anunciado ao vivo;
- `GET /v1/debug/events?since=&limit=` → ring buffer (type/seq/bytes/itemType);
- `GET /v1/debug/turns` → ativos + último status.
Resolve B3 sem depender da tela. Local, sem nuvem, reversível.

## Ambiente / regras
- **`/tmp` é tmpfs (RAM)** — nunca builds/artefatos grandes lá. Use
  `~/.cache/openbot-debug`; `TMPDIR/GOTMPDIR` já apontam para `~/.cache/tmp`
  (`~/.zshenv`). OpenCode global avisa disso.
- Compilar: no PC (`GOMAXPROCS=8`) ou no celular (`GOMAXPROCS=2 taskset -c 0-3`).
  Gate: `gofmt -l`, `go vet ./...`, `go test` focado (o K5 flaky é conhecido).
- App oficial é **release, não-debuggable**; **não** instalar o APK fallback
  (`OpenBot-1.4.15.apk`, mesmo pacote `run.openbot.mobile`).
- Instalar/atualizar módulo: `adb push … /data/local/tmp/` + `adb shell su -c 'cp …'`.
- **Instrumentação temporária a remover** quando B1–B3 fecharem:
  `turns: todo-update …` (`go/internal/turns/agent_events_final_producer.go`) e
  `evt seq=…` (`go/internal/remote/events.go`).

## Como reproduzir/capturar
```sh
# reiniciar app do zero
adb shell am force-stop run.openbot.mobile
adb shell monkey -p run.openbot.mobile -c android.intent.category.LAUNCHER 1
# probe (log host + dumps de tela), saída em ~/.cache/openbot-debug/cap*
bash ~/.cache/openbot-debug/capture.sh ~/.cache/openbot-debug/cap-manual
# eventos / DB
grep 'evt seq=' /var/lib/openbot/openbot-headless.log
sqlite3 /var/lib/openbot/.config/OpenBot/openbot.db "SELECT turn_id,author,item_type,status,substr(message_json,1,60) FROM projection_thread_messages ORDER BY created_at DESC LIMIT 20;"
```

## Critério de pronto
Lista de tarefas renderiza; "pensando" fecha após a resposta; chat **não**
sobe/pisca ao enviar; com DeepSeek o raciocínio aparece ao vivo (ou fica claro
que é limitação do APK); gate verde; commits atômicos; reboot sobe o Go.
