---
lane: memory_changes_apply
status: done
model: Muse Ember 1.1 Free
session: ses_da3dbe25effeBDZ1smVF2lQKuE
host: pc
updated: 2026-12-09T15:55:25-03:00
---

# Lane memory_changes_apply

Objetivo: fechar `memory-changes-v1` aplicando o writer/call-sites da
lane `feedback_final` (L2–L4 + seam L5). Exceção autorizada: editar
`go/internal/teamapi/memory_review_job.go`, `store.go`,
`conversation.go` e `go/internal/turns/turns.go`. NÃO editar
`feedback_final_*.go`, `agent_*.go`, `daemon*.go`, `go.mod`.

## Início (2026-12-09)

- Ambiente: brief declara Host PC (`nproc=16`; `/sys/class/thermal`
  existe, mas prevalece o brief — build/test focado, como na lane
  `feedback_final`). Skills: golang-how-to, golang-database,
  golang-testing.
- Estado: writer já existe (`feedback_final_memory.go`:
  `WriteMemoryChangesMessage` idempotente + collector + projetor da
  linha). Faltam L2 (review), L3 (campo no store), L4 (branch system)
  e o seam por turno (L5). `daemon.go:853-859` já passa
  `MemoryChangesWriter: d.sqlStore` — falta só a cert (+ hook do
  review + attach no driver, linhas do coordenador).
- `conversation.go` já tem diff de outra lane (markers): preservar;
  inserir projector memory-changes antes do fallback
  feedback/markers. `turns.go` já tem diff (ContextWiring): preservar.
- Fork @`: applyReview` (agent-memories.ts) guarda pré-stage ⇒ sem
  entrada; `finishTurn` commit/staged recusado ⇒ `notChanged`;
  merge/duplicado ⇒ sem entrada; status != completed ⇒ sem stamp.

## Marco: implementação aplicada (2026-12-09)

- L3 `store.go`: campo `MemoryChanges` em `ConversationMessage`.
- L4 `conversation.go`: branch system tenta o projector
  memory-changes antes de feedback/markers (diff de markers
  preservado).
- L2 `memory_review_job.go`: `OnMemoryChanges` no deps;
  `loadExcerpt` devolve threadID; `applyReview` devolve
  `(changed, changes)` via `FeedbackFinalMemoryChangesCollector`
  (saved/updated/forgotten; erro de store pós-guard ⇒ `notChanged`;
  guard recusado/merge/duplicado sem entrada — paridade com o
  pré-stage/commit do fork); `reviewAgent` carimba
  `memory-review-<uuid>`.
- L5 (seam) `turns.go` + novo `turns/memory_changes_apply.go`:
  writer no Options/Driver (+attach), collector por turno no
  `beginTurn`, `RecordTurnMemoryChange`, flush no `finishTurn`
  só em completed (paridade `finishTurn` do Bun). Sem produtor
  de staging hoje no driver (execução de memory tools mora fora
  do contexto do turno) — seam real, produtor futuro.

## Plano

1. `store.go` (L3): `ConversationMessage.MemoryChanges`.
2. `conversation.go` (L4): branch system tenta
   `projectFeedbackFinalMemoryChangesRow` primeiro.
3. `memory_review_job.go` (L2): `OnMemoryChanges` no deps;
   `applyReview` devolve `(changed, changes)` via collector;
   `reviewAgent` gera `memory-review-<uuid>` e chama o hook.
4. `turns.go` (seam L5): writer no Options/Driver, collector por
   turno no `turnRecord`, flush em `finishTurn` (só completed);
   lógica em `turns/memory_changes_apply.go` (novo).
5. Testes novos `memory_changes_apply_test.go` (teamapi + turns).

## Entrega (2026-12-09)

Arquivos alterados/criados:

- `go/internal/teamapi/store.go` (L3) — `ConversationMessage.MemoryChanges`.
- `go/internal/teamapi/conversation.go` (L4) — branch system roda
  `projectFeedbackFinalMemoryChangesRow` antes de
  feedback/markers (diff alheio de markers preservado).
- `go/internal/teamapi/memory_review_job.go` (L2) —
  `OnMemoryChanges` no deps; `loadExcerpt` devolve threadID;
  `applyReview` devolve `(changed, []RoutExtConversationMemoryChange)`
  via collector; `reviewAgent` carimba `memory-review-<uuid>`.
- `go/internal/turns/turns.go` (seam L5) — Options/Driver
  `MemoryChangesWriter`, collector no `turnRecord` (init no
  `beginTurn`), 1 linha de flush no `finishTurn`. Diff alheio de
  ContextWiring preservado.
- `go/internal/turns/memory_changes_apply.go` (novo) —
  `AttachMemoryChangesWriter`, `RecordTurnMemoryChange`,
  `flushMemoryChanges` (só completed; typed-nil seguro).
- `go/internal/teamapi/memory_changes_apply_test.go` (novo) —
  4 testes: round-trip review→stamp→projeção, no-ops sem stamp,
  erro de store ⇒ `notChanged`, projeção malformada oculta +
  anúncio com writer+cert.
- `go/internal/turns/memory_changes_apply_test.go` (novo) — 2
  testes: flush por status/writer (7 subcasos) + record/Options.

Implementado vs bloqueado:

- **Implementado**: L2, L3, L4 completos; writer idempotente já
  existia (`feedback_final_memory.go`, intocado) e é exercitado
  ponta-a-ponta pelo teste de round-trip. Seam por turno real
  (collector + flush), mas **sem produtor de staging no driver
  hoje** (memory tools executam fora do contexto do turno) —
  nenhum `RecordTurnMemoryChange` é chamado em produção ainda;
  quando existir staging, filtra sem mudar o driver.
- **Não anunciado nesta lane**: `memory-changes-v1` só anuncia
  com as linhas C1+C2 do coordenador (writer já está no daemon;
  faltam cert + hook do review). C3 ativa o seam por turno.
- Divergência consciente do atalho L2 do relatório anterior
  ("recusa de guarda ⇒ notChanged"): no fork, guarda recusada no
  `applyReview` retorna antes do stage ⇒ **sem entrada**; quem
  gera `notChanged` é o commit recusado no `finishTurn`. Mapeei
  assim: guard/merge/duplicado sem entrada; erro de store
  pós-guard (update/forget) ⇒ `notChanged` com texto anterior.

## Linhas do coordenador (daemon.go, âncoras de hoje)

**C1 — cert do anúncio** (linhas 859–863), antes:
```go
	if announced := d.router.WithFeedbackFinalCapabilities(teamapi.FeedbackFinalDeps{
		Store:               d.sqlStore,
		MediaApproval:       mediaRegistry,
		MemoryChangesWriter: d.sqlStore,
	}); len(announced) > 0 {
```
depois: somar `MemoryChangesProjectionWired: true,` ao literal.

**C2 — hook do review** (linhas 1053–1063), somar ao
`MemoryReviewJobDeps`:
```go
		OnMemoryChanges: func(ctx context.Context, threadID, turnID string, changes []teamapi.RoutExtConversationMemoryChange) {
			if err := d.sqlStore.WriteMemoryChangesMessage(ctx, threadID, turnID, changes); err != nil {
				d.logf("daemon: memory changes stamp thread=%s turn=%s: %v", threadID, turnID, err)
			}
		},
```

**C3 — writer do seam por turno** (após linha 682,
`AttachRoutineThreadTurnHook`):
```go
	d.turns.AttachMemoryChangesWriter(d.sqlStore)
```
(Alternativa equivalente: `MemoryChangesWriter: d.sqlStore` no
`turns.Options` da linha 639.)

## Testes executados (PC, focados)

- `GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns` — limpo.
- `go test ./internal/teamapi -run 'TestMemoryChangesApply|TestFeedbackFinal|TestMemoryReview' -count=1 -v`
  → **ok 0.139s** (4 novos + vizinhos PASS).
- `go test ./internal/turns -run 'TestMemoryChangesApply' -count=1 -v`
  → **ok 0.011s** (2 novos, 7 subcasos PASS).
- Vizinhos: `-run 'TestConversation|TestRoutExt|TestMarkersWire|TestFeedback|TestSQLStore'`
  → ok 0.140s; `-race` nos testes novos das duas packages → ok.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane memory_changes_apply: fiação L2–L4 do memory-changes-v1 —
> review job coleta saved/updated/forgotten/notChanged por passe
> e carimba `memory-review-<uuid>` via `OnMemoryChanges`; campo
> `MemoryChanges` + branch system projetam o stamp; seam por
> turno no driver (collector + flush no finishTurn, completed
> only) sem produtor de staging ainda. Anúncio aguarda C1–C3 no
> daemon (cert + hook + attach).

## Riscos/divergências honestas

- Stamp por turno segue sem produtor: turns reais nunca chamam
  `RecordTurnMemoryChange`; só review passes geram stamps hoje.
  Anunciar (C1) afirma projeção de stamps existentes — verdade
  via review; o caminho por turno é seam testado, não produtor.
- `previousText` em update vem do snapshot vivo pré-op; merge por
  duplicidade e add duplicado não geram entrada (paridade Bun).
- Erro de store em add só loga (sem id durável p/ `notChanged`);
  em forget/update vira `notChanged` (análogo ao commit recusado).
- Flush do turno usa `context.Background()` (ctx do turno pode
  estar encerrando); escrita é local e curta.
