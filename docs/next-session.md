# Handoff — próxima sessão (host Go / app OpenBot)

**Leia primeiro este arquivo.** Detalhe dos bugs: [`bugs-current.md`](bugs-current.md).
Histórico da sessão: [`debug-session-2026-12-09.md`](debug-session-2026-12-09.md).

## Estado (2026-12-11 ~01:10 -03)
- Worktree: `~/Projetos/.wt/server-go` (branch `go`); commits da sessão:
  `1ec46b6` (ingress), `6f1282f`+`757855a` (B1/B2 completion), `e9780d8`
  (E3 logs gateados + E4 status vivo), `867a39b` (race voz).
- Host: `openbot-go-hostd 0.0.1-go-headless`, binário **sha256 `34e06990…`**
  (gate `--full` verde; B1/B2 retestados no virtual-display).
  Backups em `/usr/local/bin/openbot-go-hostd.bak-*`.
- **B1/B2 fechados no host** (ver `bugs-current.md` §CORRIGIDO/B1/B2).
  Virtual-display opera com a tela principal desligada (`ensure_awake`
  acende a lockscreen sem desbloquear por ação; screencap direto em
  Dozing = preto — o virtual pausa no sono profundo).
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
1. **Sync upstream v0.88.0** (lançado 2026-12-10; **zero breaking**:
   +7 capabilities V10 aditivas, denominador 294→301). Merge do fork
   `Deivisan/openbot` (`headless-server-mode-0850` ← tag `v0.88.0`
   `8d840bf6c5`) em worktree isolado + gates Bun; conflitos esperados só
   em `src/backend/browser-{cdp,host}.ts`. No Go: portar
   `agent-thread-unread-v1` (Bun anuncia pós-sync) e `credits-hold-own-v1`;
   `gemini-live-voice-v1`/`workflow-builder-v1`/`google-apps-usage-v1`/
   `host-shared-instructions-v1` ficam **gated-off** (paridade Bun).
   Recomputar a régua (287→~294) e atualizar `docs/REPOS.md` (stale).
2. **3 caps em escopo faltantes** (signed-in, pós-renormalização):
   `agent-error-link-v1` (fonte Bun é Codex-only — decisão),
   `openbot-credits-events-v1`, `queue-hold-sign-in-v1` (sinal de auth
   no ACP ausente). Produtor real ou não anuncia.
3. **E5 — verificar fechamento sem registro**: file-transfer
   (download/upload) e push-registration por peer — teste no
   virtual-display (protocolo em `vdplan.py` + plans em
   `~/.cache/openbot-debug/`).
4. **Amostra longa de RAM ociosa assentada** (host-only, par ACP
   encerrado) — pendência antiga do #25.
5. **B3** segue fechado sem mudança no host (APK não reivindica
   `conversation-delta-item-type-v1`); decisão é aceitar vs atualizar o app.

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
