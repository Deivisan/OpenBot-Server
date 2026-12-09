---
lane: docs_progress
status: done
model: opencode-go/muse-ember-1.1-free (Muse Ember 1.1 Free)
session: ses_da3d2c434ffeWJYBRaVYwI2Njb
host: pc
updated: 2026-12-09T16:01:13-03:00
---

# Lane docs_progress — entrada de Progresso das ondas 6/7 (docs-only)

## Objetivo (brief)

Apender em `docs/go-migration-prompt.md` uma entrada datada de **Progresso**
cobrindo as ondas 6/7, com: 249→250 capabilities, p9 120/135 (88,9%),
p10 171/194 (88,1%), gate `--full` verde, inventário 189 DONE/51 PARTIAL/47
MISSING, commits `57e9dcc`/`de68bd6`/`a794947`. Listar o que fechou
(ui-block 5 facets, context compact/reset/chat-history, agent-create/import,
marketplace remoto, email IMAP/sync/suggest/files, MCP servers/access/sign-in,
routine markers, whatsapp working, channel picture/file-request, providers
markers) e o que segue gated/honesto (media generator/video, host destrutivo,
providers reais sob lock, live-activity nativa, queue-hold sign-in,
memory/delta writers sem fonte, browser secret headless,
near-payment/hosted-site). Só docs; sem commit.

## Detecção e leitura (feito)

- Host: brief diz **PC**; `nproc=16` e worktree no caminho do PC
  (`~/Projetos/OpenBot-Server-worktrees/go`, branch `go`). O probe
  `test -d /sys/class/thermal` existe nesta máquina (imprimiu `phone`), mas
  vale o brief + `nproc` + caminho. Lane docs-only: sem build/teste de Go.
- `AGENTS.md` lido (via instruções da sessão); skill `golang-documentation`
  carregada. Inventário: `docs/go-parity-inventory.md` §3–§4, nota de
  re-auditoria das ondas 6/7, §10–§11. Prompt: cauda do arquivo (2517 linhas;
  última entrada = onda 3) — a nova entrada é append no fim, em `### 2026-12-09 — ...`.
- Commits verificados em `git log`: `57e9dcc` (waves 6-7, 249, ui-block/
  context/marketplace/email), `de68bd6` (250 — queue-hold provider + baseline
  reaudit; diff toca `daemon/admin.go`/`daemon.go` ligando
  `WithQueueHoldProvider`), `a794947` (docs AGENTS state). HEAD=`a794947`.
- Árvore já tem WIP de outras lanes (arquivos `go/internal/...` modificados e
  untracked em `docs/lanes/`) — esta lane não toca nesses arquivos.

## Conferência de números (brief × inventário)

- Inventário (dump 249, gate `--full` EXIT 0 em 2026-12-09 15:56 -03:00):
  **DONE 189 · PARTIAL 51 · MISSING 47** (=287) ✓ = brief.
- Dump 249 sem conta / 250 com a ponte (`sync-v1`) no §4 do inventário;
  `de68bd6` soma `queue-hold-v1` via provider → progressão **249→250** do
  brief. A entrada usa a forma "249 no dump (`57e9dcc`) → 250 com o provider
  (`de68bd6`)" para não confundir com o `sync-v1` condicional.
- p9 **120/135 (88,9%)** idêntico nos dois. p10: §4 do inventário (dump 249)
  diz 170/194 (87,6%, faltam 24, incl. `queue-hold-v1` e `remote-desktop`
  ELECTRON-ONLY); pós-`de68bd6` (`queue-hold-v1` anunciado) = **171/194
  (88,1%)** do brief. A entrada segue o brief (estado pós-`de68bd6`); esta
  nota fica para o orquestrador reconciliar o §4 se quiser.

## Arquivos

- `docs/go-migration-prompt.md` (modificado, +51 linhas): append da entrada
  `### 2026-12-09 — ondas 6/7: 250 capabilities (p10 88,1%), gate --full
  verde` (linhas 2519–2568) com métricas, fechadas, gated/honestos e commits.
- `docs/lanes/docs_progress.md` (novo): este relatório.

## Implementado vs. gated (o que a entrada registra)

- Fechadas: ui-block 5 facets (`UiBlockFinalWiring`);
  `context-compact/reset` + `chat-history` (`ContextSessionWiring`, +
  prompts/reasoning); agent-create/import (+`-v2`/`hermes`/`turn-retry`);
  marketplace remoto (conta/bearer; import/hermes DONE); email IMAP/SMTP
  sync/suggest/files (8/9; core/`crm`/`drafts` retidos); MCP 4/4
  (servers/access/sign-in/sign-in-app + OAuth); routine markers
  (flows/recovery/results DONE + event markers; 3 servidos não anunciados);
  WhatsApp working (condicional ao producer Live); channel picture +
  `file-request-id-v1`; providers markers (sem anunciar contas reais).
- Gated/honestos: media generator/video (seams nil); host destrutivo
  (decisão do dono); providers reais sob lock opencode-only; live-activity
  nativa (nunca anunciada por política); `queue-hold-sign-in-v1` gated
  (`queue-hold-v1` fechou via provider); memory/delta sem fonte completa
  (delta Lote C, context-usage sem token usage; `memory-changes` fechou,
  `agent-memory-source` PARTIAL); browser secret headless (sem
  registry/takeover); near-payment/hosted-site (sem wallet NEAR / sem
  método sites no CentralAuth).
- Nenhuma capability anunciada por esta lane (docs-only, sem código).

## Linhas do coordenador

Nenhuma. Só apendar/commit dos 2 docs pelo orquestrador; nenhum arquivo
compartilhado de código foi tocado.

## Testes/validação

- Lane docs-only por brief: nenhum `go build`/`go test` executado. Validação:
  `git diff -- docs/go-migration-prompt.md` = +51 linhas, único hunk no fim
  do arquivo a partir da linha 2515; `grep` confirma heading, `120/135`,
  `171/194`, `DONE 189` e os 3 commits na cauda (linhas 2519–2565).
  Demais modificações na árvore são WIP de lanes irmãs, intocadas aqui.
  Gate completo é do orquestrador; sem commit por esta lane.

## Rascunho para docs/go-migration-prompt.md (Progresso)

Já apendado nesta lane (é a própria entrada acima); nada pendente de draft.
