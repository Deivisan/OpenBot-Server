---
lane: markers_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T15:47:59-03:00
---

# Lane markers_wire — fiação de markers_final sem editar compartilhados

Host: PC declarado no brief (nproc=16; `/sys/class/thermal` existe
neste PC e o script imprimiria `phone` — prevalece o brief, mesmo
precedente de markers_final: compilar/testar focado). Skills:
`golang-how-to`, `golang-context`, `golang-testing`.

## Objetivo

Entregar a fiação da lane `markers_final` sem editar arquivos
compartilhados: helper que injeta `MarkerEmitter` no
`Scheduler`/`Store` e aplica os stamps pós-commit
(Save/Delete/once/FinishRun), com testes herméticos. Só arquivos
novos com prefixo `markers_wire_` em `go/internal/routines/` e
`go/internal/teamapi/`. Não editar `markers_final_*.go`,
`routines*.go`, `daemon*.go`.

## Estado inicial (evidência, lido nesta lane)

- `routines/markers_final_emitter.go`: `MarkerSink`,
  `MarkerEmitter.EmitRoutine/EmitRun`, hooks best-effort
  **não-exportados** `markersFinalStampRun/Routine` que recebem o
  emitter por parâmetro — os structs `Scheduler`/`Store` **não têm**
  campo `MarkerEmitter` (scheduler.go:53-74, store.go:32-35). As
  linhas do coordenador de markers_final propunham adicionar esses
  campos + chamar os hooks.
- `teamapi/markers_final_sink.go`: adapter SQLStore
  (`MarkersFinalSink`, typed-nil com store nil) +
  `markersFinalProjectRow` não-exportado.
- `teamapi/markers_final_attach.go`: `WithMarkersFinalCapabilities`
  anuncia routine-event + routine-run-event só com sink não-nil;
  o resto gated.
- `scheduler.go execute()` (232-249) e skip (217); `store.go`
  SaveRoutine (414-417)/DeleteRoutine (447-452); `once.go`
  CreateOnce (264)/UpdateOnce (473): nenhum stamp hoje.
- `teamapi/conversation.go:59-63`: branch system só feedback cards.
- `daemon/daemon.go`: store 449-452, markers 868-870 (só declara),
  scheduler 971-972. Nenhum sink ligado.

## Desenho entregue (só arquivos novos `markers_wire_`)

Problema: campo novo em `Scheduler`/`Store` exige editar
compartilhado — proibido nesta lane. Solução (precedente
`turns/uiBlockFinalWiringStates`): registry `sync.Map` por
ponteiro `*Store`/`*Scheduler` → `*MarkersWire` imutável, e stamps
**exportados** que o coordenador chama com **uma linha** no ponto
pós-commit existente. Nenhum campo novo, nenhuma mudança de
assinatura nos compartilhados.

- `go/internal/routines/markers_wire.go` — `MarkersWire` (emitter
  sobre `MarkerSink`; `NewMarkersWire(nil|typed-nil)` = nil via
  reflect), `Ready/Sink/Emitter` (true-nil-safe), `AttachStore/
  AttachScheduler/Attach` + métodos `AttachMarkersWire` em
  Store/Scheduler, stamps best-effort exportados:
  `Store.MarkersWireStampSave`, `MarkersWireBeforeDelete` +
  `MarkersWireStampDelete`, `MarkersWireStampOnce` (só owner
  agent), `Scheduler.MarkersWireStampRun` (fallback p/ wire do
  store). Retornam `posted bool`, nunca erro; ctx do caller vai
  verbatim ao sink.
- `go/internal/routines/markers_wire_test.go` — Save
  create/update, BeforeDelete+Delete (e re-delete sem ghost),
  FinishRun running/succeeded/failed/cancelled (+queued nunca),
  once agent/channel, unwired=nada, nil/typed-nil, erro de sink
  best-effort, ctx cancelado. Store temp real + fake sink.
- `go/internal/teamapi/markers_wire.go` — `MarkersWireDeps{Wire,
  Sink}`, `Router.WithMarkersWire` (delega a
  `WithMarkersFinalCapabilities`; anuncia **só com sink real**:
  wire ready não-nil vence o Sink; wire não-pronto resolve nil;
  typed-nil = nada), `NewMarkersWireForSQLStore` (nil com store
  nil), `MarkersWireProjectRow` (wrapper exportado da projeção).
- `go/internal/teamapi/markers_wire_test.go` — attach sem
  produtor/typed-nil/nil-store = nada anunciado (defs presentes);
  com wire = só as 2 routine markers; wire não-pronto vence sink;
  end-to-end SQLStore: wire emite, linha system persiste,
  `MarkersWireProjectRow` relê.
- `docs/lanes/markers_wire.md` — este relatório.
- Nenhum arquivo existente editado; sem `go.mod`.

## Anúncio de capability

`WithMarkersWire` **existe e anuncia só com sink real** (mesma
regra de markers_final): hoje, sem as linhas do coordenador, o
daemon não chama nada disto e **nada é anunciado** — nenhum
produtor fabricado. Com A–E abaixo no mesmo commit, anuncia
`routine-event-markers` + `routine-run-event-markers`;
setting-link/hosted-site/near-payment seguem gated (sem fonte,
evidência em markers_final.md).

## Linhas do coordenador (exatas, âncoras conferidas nesta lane)

### A. `go/internal/routines/scheduler.go` — 4 stamps, nenhum campo

Skip drop, após a linha 217 (`_ = sch.store.FinishRun(ctx, runID, "cancelled", &msg)`):

```go
			sch.MarkersWireStampRun(ctx, routine, runID, "cancelled")
```

`execute()`: após o bloco 232-234 (`FinishRun "running"`), antes de `err = sch.exec.Execute(...)`:

```go
	sch.MarkersWireStampRun(ctx, routine, runID, "running")
```

Após a linha 244 (`_ = sch.store.FinishRun(ctx, runID, "failed", &msg)`), antes do `return runID, err` (indentação de 2 tabs, dentro do `if err != nil`):

```go
		sch.MarkersWireStampRun(ctx, routine, runID, "failed")
```

Após a linha 247 (`_ = sch.store.FinishRun(ctx, runID, "succeeded", nil)`):

```go
	sch.MarkersWireStampRun(ctx, routine, runID, "succeeded")
```

### B. `go/internal/routines/store.go`

SaveRoutine — substituir linhas 414-417:

```go
	if err := tx.Commit(); err != nil {
		return rollback(fmt.Errorf("routines: commit: %w", err))
	}
	return s.LoadRoutine(ctx, agentID, routineID)
```

por:

```go
	if err := tx.Commit(); err != nil {
		return rollback(fmt.Errorf("routines: commit: %w", err))
	}
	loaded, loadErr := s.LoadRoutine(ctx, agentID, routineID)
	if loadErr == nil {
		s.MarkersWireStampSave(ctx, agentID, isCreate, loaded)
	}
	return loaded, loadErr
```

DeleteRoutine — após o bloco EnsureSchema (linhas 424-426), antes do `tx, err := s.db.SQL.BeginTx`:

```go
	deletedName, deletedFound := s.MarkersWireBeforeDelete(ctx, agentID, routineID)
```

após o commit (linhas 447-450), antes do `return nil` final:

```go
	if deletedFound {
		s.MarkersWireStampDelete(ctx, agentID, routineID, deletedName)
	}
```

### C. `go/internal/routines/once.go`

CreateOnce — substituir a linha 264 (`return s.LoadOnce(ctx, owner, routineID)`, contexto: após `fmt.Errorf("routines: create once routine: %w", err)`):

```go
	loaded, err := s.LoadOnce(ctx, owner, routineID)
	if err == nil {
		s.MarkersWireStampOnce(ctx, owner, MarkerActionCreated, loaded)
	}
	return loaded, err
```

UpdateOnce — substituir a linha 473 (mesmo return; contexto: após `fmt.Errorf("routines: update once routine: %w", err)`) com o mesmo corpo e `MarkerActionUpdated`.

### D. `go/internal/teamapi/conversation.go` (projeção — aplicar JUNTO com E)

Substituir linhas 59-63:

```go
	case "system":
		// Feedback cards (feedback-sent/withdrawn) are the only
		// system rows projected to the chat; anything else stays
		// hidden.
		return projectFeedbackCardRow(row)
```

por:

```go
	case "system":
		// Feedback cards and routine markers are the system rows
		// projected to the chat; anything else stays hidden.
		if message := projectFeedbackCardRow(row); message != nil {
			return message
		}
		return MarkersWireProjectRow(row)
```

### E. `go/internal/daemon/daemon.go`

Após o bloco do routines store (linhas 449-452):

```go
	// Routine markers (lane markers_wire): one shared wire over
	// the conversation sink; attached to the store here and to
	// the scheduler below. Stamps fire only with this producer.
	markersWire := teamapi.NewMarkersWireForSQLStore(d.sqlStore)
	markersWire.AttachStore(d.routines)
```

Substituir linhas 868-870:

```go
	// Routine/provider markers: defs only; no producer is wired, so
	// none is announced.
	d.router.WithRoutineMarkerCapabilities()
```

por:

```go
	// Routine markers (lane markers_wire): announces the two
	// routine markers only because markersWire carries the real
	// sink above (and D projects the rows); other families stay
	// gated. WithRoutineMarkerCapabilities still declares the rest.
	if announced := d.router.WithMarkersWire(teamapi.MarkersWireDeps{Wire: markersWire}); len(announced) > 0 {
		d.logf("daemon: routine markers announced: %v", announced)
	}
	d.router.WithRoutineMarkerCapabilities()
```

Após `d.scheduler.OnChanged = d.emitRoutinesChanged` (linha 972):

```go
	markersWire.AttachScheduler(d.scheduler)
```

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/routines/markers_wire*.go internal/teamapi/markers_wire*.go
GOMAXPROCS=4 go build ./internal/routines ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/routines ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/routines -run 'MarkersWire' -count=1 -v
# ok routines 0.024s (Save/Delete/FinishRun/once/nil/ctx — PASS)
GOMAXPROCS=4 go test ./internal/teamapi -run 'MarkersWire' -count=1
# ok teamapi (attach sem/com produtor + E2E SQLStore — PASS)
GOMAXPROCS=4 go test ./internal/routines ./internal/teamapi -run 'MarkersWire|MarkersFinal|RoutineMarker' -count=1
# ok routines · ok teamapi (sem regressão em markers_final)
GOMAXPROCS=4 go test ./internal/routines -count=1                # ok 0.192s (package inteira)
GOMAXPROCS=4 go test ./internal/routines ./internal/teamapi -run 'MarkersWire' -count=1 -race
# ok routines 1.106s · ok teamapi 1.059s
```

Nota: no meio da lane, lanes concorrentes no mesmo worktree
quebraram o build de testes de teamapi 2× (`marketplace_remote_
test.go` com ciclo de import; arquivo sumindo) — usei
`-overlay` só-leitura para isolar e, ao final, `go vet`/testes
plain das duas packages passaram. Fora desta lane.

Bug real pego pelo teste: wire nil + sink — campo `Wire` nil é
indistinguível de "não fornecido"; semântica final documentada no
código (wire **não-nil** não-pronto vence e resolve nil; `Wire`
nil cai para o `Sink`). Teste ajustado para a semântica correta.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane `markers_wire`: fiação de `markers_final` sem editar
> compartilhados. `MarkersWire` (routines) injeta o
> `MarkerEmitter` em Store/Scheduler via registry sync.Map e
> expõe os stamps pós-commit exportados (`StampSave`,
> `BeforeDelete`/`StampDelete`, `StampOnce`, `StampRun` —
> best-effort, typed-nil-safe); `WithMarkersWire` (teamapi)
> anuncia routine-event/routine-run-event só com sink real e
> `MarkersWireProjectRow` cobre a projeção. Testes herméticos
> verdes (Save/Delete/FinishRun/once/attach, build/vet/race
> focados). Falta só o commit do coordenador: 4 stamps no
> scheduler, stamps em Save/Delete/once, branch system na
> projeção e o sink no daemon (linhas exatas em
> `docs/lanes/markers_wire.md`).

## Riscos/divergências honestas

- Os stamps **só disparam com as linhas A–C** do coordenador:
  sem elas, `execute`/`SaveRoutine` não chamam os helpers (os
  testes dirigem a sequência commit→stamp manualmente, que é
  exatamente a integração da lane). Não há campo `MarkerEmitter`
  novo — o registry por ponteiro é invisível fora do package.
- Atomicidade e supressão `recordConversationEvent:false` do
  Bun: mesmas divergências registradas em markers_final
  (stamp pós-commit best-effort; PATCH só-runIn também carimba).
- Projeção sem gate por peer (precedente feedback): herda-se de
  markers_final; gate por peer é trabalho do coordenador.
- Registry `sync.Map` nunca limpa entradas de Store/Scheduler
  descartados: vida útil = vida do processo host (Store único
  no daemon); aceitável, mas é vazamento se stores forem
  criados em loop (não é o caso dos testes: 1 por TempDir).
- Linhas do coordenador conferidas contra o worktree em edição
  concorrente (daemon.go já andou 863→868 nesta lane): aplicar
  por snippet/âncora, não só por número.
