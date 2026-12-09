---
lane: routines2
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: unknown
updated: 2026-12-09T13:00:00Z
---

# Lane routines2 (`rout_ext_*`) — relatório

Write-only cumprido: nenhum build/vet/test/commit; só `gofmt -w` nos
arquivos da lane. Arquivos compartilhados NÃO editados
(`teamapi.go`, `tasks.go`, `daemon.go`, `store.go`, `sqlstore.go`,
`routines*.go`, `go.mod`, inventário intactos; `git status` mostra
`daemon.go` modificado por outra lane — não toquei).

## Arquivos criados
- `go/internal/teamapi/rout_ext.go` — `WithRoutExt(store Store, deps RoutExtDeps) []string`:
  12 rotas (run-places list/set, pause-reasons, check-scripts list/remove Admin,
  workspace-directory, media read/respond/hold/muted/muted-read, recap), métodos
  RoutExt* no `*SQLStore` (check-scripts + pause-reasons sobre tabelas reais),
  projeções puras memory-changes/video-generation e tipos de evento
  thread-turn/model-switch/library-folders + fatos setting-link/large-agent-lists/quiet.
- `go/internal/teamapi/rout_ext_test.go` — herméticos: fakes de seam, SQLite real
  em `t.TempDir()` (fixture própria), árvore de workspace temporária. Zero rede.
- `docs/lanes/routines2.md` — este relatório.

## Implementado vs. adiado (evidência do pin `5221b9a222`)
Anunciadas SOMENTE com deps wired (rota+produtor+teste):
- `routine-run-place-v1` — `run_in` real do routines store
  (Bun `route-routine-run-place.ts`; Go `routines/store.go:62`).
- `routine-pause-reasons-v1` — lê `orchestration_events` `routine.paused-by-run`
  (Bun `routine-store.ts:198-203,825,1501`); agendador Go ainda não emite a marca
  (lista vazia honesta em DB Go-only; linhas do Bun no DB compartilhado são servidas).
- `routine-check-scripts-v1` — lê/limpa coluna `check_script` com guard PRAGMA
  (Bun `routine-tables.ts:21` agent:true/`routine-store.ts:1239-1255`); nenhum
  produtor Go seta o campo ainda (create recorrente rejeita a chave,
  `routines_recurring.go:174`) — valores escritos pelo Bun são listáveis/removíveis.
- `workspace-directory-v1` — FS real confinado ao workspace resolvido via
  `AgentWorkspaceResolver` (Bun `workspace-paths.ts:293`, limite 500 `ipc-attachments.ts:126`);
  symlink só aparece se o alvo ficar dentro da raiz (simplificação documentada).
- `large-agent-lists-v1` — anunciada com `store != nil` (ListAgents cap 500 real,
  `sqlstore.go` LIMIT 500 > codec 100 `large-agent-lists-v1.ts:3-9`). O close 1008
  de peers sem a capability é follow-up do bridge/remote (helper exportado).
- `media-approval-choice-v1` / `server-recap-v1` — rotas+seams completos; SEM seam
  no daemon = 400 honesto pós-gates, NÃO anunciadas (sem produtor de mídia/recap
  no Go: holds ACP genéricos em `pending_inputs.go`; recap Bun lê
  `agent_usage_activity` `agent-usage.ts:307`, tabela que nenhuma lane Go escreve).

Não anunciadas (sem produtor/emissor; puro + condição de ativação no header do arquivo):
- `routine-quiet-answers-v1` (turn driver não carimba `routine_quiet_answer`;
  `ConversationMessage` sem itemType), `routine-thread-turn-v1` (turns carrega
  `Routine` interno, nenhum emissor embrulha p/ peers — só push notices),
  `memory-changes-v1` + `video-generation-v1` (projeções puras c/ budget 1_000_000;
  nenhum produtor grava os campos e a struct wire não os tem),
  `library-folders-events-v1` (extras não tem hook de changed; Bun emite em
  `agent-service.ts:3359`), `setting-link-markers-v1` (nenhum produtor posta
  cards `setting-link:`), `model-switch-error-v1` (turns loga falha de SetModel
  e segue, `turns.go:650`; Bun emite em `agent-service.ts:5518`).
- `feedback-withdraw-v1`/`phone-feedback-v1`: JÁ implementados por lane anterior
  (`feedback_routes.go:125 WithFeedbackRoutes`, seams + testes) — não duplicados;
  `rout_ext` só garante as defs vazias não-anunciadas. Sem sender GitHub/feedback
  holds no host (paridade headless Bun, `feedback_outbound.go:51-55`), seguem
  não-anunciadas até o produtor existir — decisão do coordenador abaixo.

Evidência completa (arquivo:linha do pin): codecs em
`packages/contracts/src/team-protocol/{routine-check-scripts-v1:7-45,
routine-pause-reasons-v1:5-31, routine-quiet-answers-v1:1, routine-run-place-v1:7-35,
routine-thread-turn-v1:9-71, feedback-withdraw-v1:9-25, phone-feedback-v1:7-33,
memory-changes-v1:10-51, library-folders-events-v1:5-10, setting-link-markers-v1:1,
large-agent-lists-v1:3-9, model-switch-error-v1:7-28, media-approval-choice-v1:16-173,
video-generation-v1:10-54, workspace-directory-v1:16-46, server-recap-v1:8-38}.ts`;
gates Bun `team-api-server.ts:3820-3822` + headless `main.ts:1096`.

## Coordinator wiring (linhas exatas, arquivos compartilhados)
Em `go/internal/daemon/daemon.go`, logo após a linha 332
(`d.router.WithRoutinesRecurring(d.routines, d.emitRoutinesChanged)`):

```go
	attachedRoutExt := d.router.WithRoutExt(d.sqlStore, teamapi.RoutExtDeps{
		Routines:          d.routines,
		CheckScripts:      d.sqlStore,
		PauseReasons:      d.sqlStore,
		WorkspaceResolver: teamapi.NewAgentWorkspaceResolver(d.sqlStore, d.cfg.WorkDir),
	})
	d.logf("daemon: rout_ext attached: %v", attachedRoutExt)
```
Efeito: anuncia routine-run-place-v1, routine-pause-reasons-v1,
routine-check-scripts-v1, workspace-directory-v1, large-agent-lists-v1.
`MediaApproval`/`Recap` ficam nil de propósito (400 honesto) até existirem
produtor de mídia pendente e writer de `agent_usage_activity`.

Opcional (feedback, decisão do coordenador): chamar em `daemon.go` New
`d.router.WithFeedbackRoutes(teamapi.FeedbackRoutesDeps{Store: d.sqlStore})`
p/ as rotas existirem (400 honesto, não anunciadas) em vez de 404; anunciar
só com sender GitHub real (paridade headless: Bun nem anuncia efeito — ver
`feedback_outbound.go`).

Follow-ups de ativação (outras lanes, NÃO feitos aqui):
- emissor `library-folders-changed`: hook no extras (`extras/service.go`
  `handleLibraryActions` após `Mutate`) + `emitLibraryFoldersChanged` em
  `daemon/events.go` (padrão `emitMemoriesChanged`) usando
  `teamapi.NewRoutExtLibraryFoldersChangedEvent()`.
- emissor `model-switch-error`: turns/driver registrar falha de `SetModel`
  (`turns.go:650` hoje só loga) → daemon emitir
  `teamapi.NewRoutExtModelSwitchErrorEvent(...)`.
- wrapper `routine-thread-turn-v1`: sink de eventos do daemon embrulhar
  `turn-completed` com `Routine=true` via
  `teamapi.NewRoutExtRoutineThreadTurnEvent(...)` p/ peers com a capability.
- projeções memory-changes/video-generation: campo na wire `ConversationMessage`
  (`store.go`, coordenador) + fiação nos snapshots usando os helpers puros.
- bridge: fechar peer 1008 `RoutExtLargeAgentListsCloseReason` quando
  `RoutExtNeedsLargeAgentLists(count)` e peer sem a capability.

## Testes escritos (NÃO executados — via de regra write-only)
`rout_ext_test.go` (10 funções): nil-deps (só large anunciada, 400 honesto,
404 agente), all-producers (anúncio+Validate), run-place (shown filter
member/admin, set 403 member, save idempotente, 404 once/desconhecida),
check-scripts rotas (Admin 403 member, filtro de nome inválido, remove 404),
check-scripts SQL (coluna presente/ausente, remove found/no-op),
pause-reasons SQL+rota (payload real, rotina ativa excluída, webhook só admin),
workspace (confinamento, symlink in/out, ordenação dirs-first, truncamento 500,
404 missing/outside, 400 arquivo), media-choice (read/respond/hold/muted,
validações de choice, 403/409 do seam, 404 agente), recap (edição 2026, seam),
projeções puras + tipos de evento (truncamento UTF-16, decoders, setting-link).

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)
### 2026-12-09 — Lane routines2 (rout_ext): rotinas extras + miúdos misc
`WithRoutExt` anexa 12 rotas e anuncia só com produtor wired:
routine-run-place-v1 (run_in real), routine-pause-reasons-v1 e
routine-check-scripts-v1 (leitores RoutExt* sobre orchestration_events/
check_script do DB compartilhado), workspace-directory-v1 (FS confinado),
large-agent-lists-v1 (ListAgents cap 500). Media-approval-choice e
server-recap ganham rotas+seams honestos (400 sem produtor, não anunciadas).
Eventos/markers sem emissor (thread-turn, model-switch, library-folders,
setting-link, quiet-answers) e projeções memory-changes/video-generation
ficam como tipos/projeções puras com condição de ativação documentada;
feedback-withdraw/phone-feedback já eram da lane feedback_routes (só defs
vazias aqui). Testes herméticos escritos (fakes + SQLite temporário +
workspace temporário), não executados nesta lane (write-only).

## Riscos/divergências honestas
- Set de run-place em rotina webhook passa pelo `SaveRoutine` de schedule;
  pode recusar 400 onde o Bun grava via store direto (documentado no header).
- Pause-reasons/check-scripts leem marcas que só o Bun escreve hoje; em DB
  criado pelo Go, listas vazias corretas (não fabricadas).
- Workspace: symlink p/ fora da raiz é omitido (Bun mostra via mayAccess de
  paths compartilhados); ordenação por nome é `<` simples, não localeCompare.
- Media/recap: shapes de leitura são tipados espelhando o codec, mas sem
  produtor real os caminhos 200 só foram provados com fake hermético.
- Large-agent-lists anunciada sem o close 1008 do bridge: cliente capaz vê
  a lista >100 (correto); cliente incapaz hoje recebe a lista em vez do
  close — comportamento já vigente antes desta lane, só não anunciado.
- Não compilado nesta lane por regra (write-only); conferência manual de
  assinaturas + `gofmt -w` limpo nos dois arquivos. Um typo `map[string}`
  foi pego pelo gofmt e corrigido antes da entrega.
