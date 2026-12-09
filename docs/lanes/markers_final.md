---
lane: markers_final
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3e8ebcdffbnjRevHb4t9h3SL
host: pc
updated: 2026-12-09T15:47:00-03:00
---

# Lane markers_final — emissores reais dos markers de rotina

Host: PC declarado no brief (nproc=16, x86_64; `/sys/class/thermal`
existe neste PC e o script imprimiria `phone` — prevalece o brief:
compilar/testar focado, mesmo precedente da lane routines_markers).
Fork Bun conferido @ `5221b9a`. Skills: `golang-how-to`,
`golang-context`, `golang-testing`.

## Objetivo

Fechar `routine-event-markers`, `routine-run-event-markers`,
`setting-link-markers-v1`, `hosted-site-event-markers`,
`near-payment-v1` com emissores/produtores reais onde há fonte
(scheduler/routines/settings), ou confirmar gated (hosted-site/
near-payment sem produtor). Só arquivos novos com prefixo
`markers_final_`; sem editar `routines_markers*.go`,
`routines_rest*.go`, `daemon*.go`.

## Estado inicial (evidência)

- Lane anterior `routines_markers` (done): builders puros em
  `routines` (`RoutineMarkerMessage`, `RoutineRunMarkerMessage`),
  parsers/gate/projeção near-payment em teamapi, defs declarados e
  **nada anunciado** (sem produtor). `daemon.go:843` já chama
  `WithRoutineMarkerCapabilities()` (só declara).
- Bun `routine-scheduler.ts`: `#mutateWithConversation` carimba
  `routine-event:<created|updated|deleted>:<id>` (texto=nome,
  author/source system, status completed, na thread principal do
  agente, `eventType=routine.<action>`); `#appendRunTransition`
  carimba `routine-run-event:<status>:<routineId>:<runId>` (≠queued)
  em cada transição, texto=`run.routineName`.
- Go hoje: `scheduler.go execute()` só grava run rows;
  `SaveRoutine/DeleteRoutine` não carimbam mensagens; projeção
  `projectMessageRow` esconde system rows exceto feedback cards.

## Marco: início

- Investigação Bun+Go em curso; desenho do sink/emissor e das
  linhas do coordenador a seguir.

## Marco: investigação (Bun @5221b9a + Go atual)

- **routine-event**: Bun `#mutateWithConversation` (routine-scheduler.ts:1505-1559)
  carimba `routine-event:<created|updated|deleted>:<id>` na thread
  principal do agente, dentro da mutação (create/update/delete/
  saveRecord schedule). Supressão só com `recordConversationEvent:false`
  (import/marketplace/run-place/check-scripts — rotas do desktop).
  Once (route-routines-once → createRoutine/updateRoutine) carimba.
- **routine-run-event**: `#appendRunTransition` (:1409-1431) em cada
  transição ≠queued (cancelled em stop/delete/skip, failed, reconciliação);
  queued nunca carimba. Envelope: id UUID, author/source system,
  text=routineName, status completed, createdAt=updatedAt do run.
- **setting-link**: produtor = tool `show_setting` no tool-router do
  Electron (:2918-2970, `#postSystemCard` :3778, texto i18n
  "Showed a setting: {title}."). Go: ACP opencode executa as tools;
  não há interceptador `show_setting` nem tabela de títulos (rout_ext
  tem só escopos) → **sem fonte, gated**.
- **hosted-site-event**: produtor = HostedSiteCoordinator (desktop,
  hosted-site-coordinator.ts:379,459; pending-terminal-events duráveis
  + retry). Go: daemon nem chama `WithHostedSitesCapabilities`
  (deps nil), sem publish → **gated**.
- **near-payment-v1**: projeção pura sobre mensagens carimbadas pelo
  wallet (inexistente no Go) → **gated** (projeção já existe em
  routines_markers.go).
- Go: `daemon.go:445` routines.Store e `sqlStore` compartilham o
  mesmo `*store.DB`; `SQLStore.RequireAgent` resolve a thread
  principal (`thread_id` de projection_agents); precedente de
  produtor system = `ConvExtAppendContextResetMarker` (conv_ext.go:907)
  e `turns.FeedbackCardProducer`; precedente de projeção system =
  `projectFeedbackCardRow` (branch system em conversation.go:59-63).

## Desenho (só arquivos novos `markers_final_`)

- `routines/markers_final_emitter.go`: `MarkerSink` (interface,
  ctx primeiro), `MarkerEmitter{Sink}` com `EmitRoutine`/`EmitRun`
  sobre os builders existentes, helpers best-effort
  `Scheduler.markersFinalStampRun` / `Store.markersFinalStampRoutine`
  (emissor como parâmetro — campo exported `MarkerEmitter` no
  Scheduler/Store entra por linha do coordenador, precedente
  Align/Interval).
- `teamapi/markers_final_sink.go`: adapter `MarkersFinalSink`
  (routines.MarkerSink sobre SQLStore: RequireAgent→thread,
  InsertMessage system/completed) + projeção
  `markersFinalProjectRow` (só famílias routine/run validada pelos
  parsers existentes; setting-link/hosted-site ficam ocultos).
- `teamapi/markers_final_attach.go`: `WithMarkersFinalCapabilities`
  — declara os 5 defs; anuncia routine-event + routine-run-event
  **só** com `Deps.Sink != nil` (o mesmo sink que o coordenador liga
  em Store/Scheduler); setting-link/hosted-site/near-payment nunca.
- Testes herméticos nos dois pacotes (fake sink, SQLStore temp).

## Arquivos criados (só novos, prefixo `markers_final_`)

- `go/internal/routines/markers_final_emitter.go` — `MarkerSink`,
  `MarkerEmitter.EmitRoutine/EmitRun` (sobre os builders existentes),
  hooks best-effort `Scheduler.markersFinalStampRun` /
  `Store.markersFinalStampRoutine`.
- `go/internal/routines/markers_final_emitter_test.go` — emissor,
  ctx, sink nil/erro, helpers de stamp.
- `go/internal/teamapi/markers_final_sink.go` — adapter
  `MarkersFinalSink` (RequireAgent→thread, InsertMessage) +
  projeção `markersFinalProjectRow` (só routine/run validados).
- `go/internal/teamapi/markers_final_sink_test.go` — sink
  append/projeção, recusas, skip sem thread, tabela de projeção.
- `go/internal/teamapi/markers_final_attach.go` — attach que
  anuncia só com sink real (guarda typed-nil).
- `go/internal/teamapi/markers_final_attach_test.go` — sem sink /
  typed-nil = nada; com sink = só os dois routine markers.
- `docs/lanes/markers_final.md` — este relatório.
- Nenhum arquivo existente editado por esta lane (o `daemon.go`
  modificado no worktree é de lane concorrente); sem `go.mod`.

## Decisão por marker (anunciadas / gated)

| Marker | Produtor Go nesta lane | Decisão |
|---|---|---|
| `routine-event-markers` | `EmitRoutine` + stamp pós-commit em Save/Delete/CreateOnce/UpdateOnce (coordenador) | **anuncia com sink** |
| `routine-run-event-markers` | `EmitRun` + stamp após cada FinishRun (running/succeeded/failed/cancelled-skip) (coordenador) | **anuncia com sink** |
| `setting-link-markers-v1` | nenhum: sem interceptador `show_setting` no ACP e sem tabela de títulos | gated, declarado |
| `hosted-site-event-markers` | nenhum: sem publish coordinator; daemon nem chama `WithHostedSitesCapabilities` | gated, declarado |
| `near-payment-v1` | nenhum: sem wallet carimbando `nearPayment` (projeção pura já existe) | gated, declarado |

**Anunciadas hoje: nenhuma** (attach sem sink = defs apenas, igual
ao estado anterior). Com a fiação do coordenador (sink ligado em
Store+Scheduler **e** branch de projeção), o mesmo attach anuncia
as duas routine markers — as três gated nunca.

## Linhas do coordenador (exatas, estado em 15:47)

### A. `go/internal/routines/scheduler.go`

Após a linha 73 (`OnChanged func(agentID string)`), inserir:

```go
	// MarkerEmitter stamps routine-run markers after each run
	// transition (lane markers_final). Zero value = no sink, no stamps.
	MarkerEmitter MarkerEmitter
```

`execute()`: após o bloco do FinishRun "running" (linhas 232-234),
antes de `err = sch.exec.Execute(...)`:

```go
	sch.markersFinalStampRun(ctx, sch.MarkerEmitter, routine, runID, "running")
```

Após a linha 244 (`_ = sch.store.FinishRun(ctx, runID, "failed", &msg)`):

```go
		sch.markersFinalStampRun(ctx, sch.MarkerEmitter, routine, runID, "failed")
```

Após a linha 247 (`_ = sch.store.FinishRun(ctx, runID, "succeeded", nil)`):

```go
	sch.markersFinalStampRun(ctx, sch.MarkerEmitter, routine, runID, "succeeded")
```

`fireScheduled` skip: após a linha 217
(`_ = sch.store.FinishRun(ctx, runID, "cancelled", &msg)`):

```go
			sch.markersFinalStampRun(ctx, sch.MarkerEmitter, routine, runID, "cancelled")
```

### B. `go/internal/routines/store.go`

Struct (linhas 32-35): após `agentExists ...` (linha 34), inserir:

```go
	// MarkerEmitter stamps routine-event markers after recurring
	// mutations commit (lane markers_final). Zero = no stamps.
	MarkerEmitter MarkerEmitter
```

SaveRoutine — substituir as linhas 414-417:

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
		action := MarkerActionUpdated
		if isCreate {
			action = MarkerActionCreated
		}
		s.markersFinalStampRoutine(ctx, s.MarkerEmitter, agentID, action, loaded)
	}
	return loaded, loadErr
```

DeleteRoutine — após o bloco EnsureSchema (linhas 424-426), inserir:

```go
	var deletedName string
	deletedFound := false
	if s.MarkerEmitter.Sink != nil {
		if before, loadErr := s.LoadRoutine(ctx, agentID, routineID); loadErr == nil {
			deletedName = before.Name
			deletedFound = true
		}
	}
```

e substituir o trecho final (linhas 447-452):

```go
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: commit: %w", err)
	}
	return nil
```

por:

```go
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: commit: %w", err)
	}
	if deletedFound {
		s.markersFinalStampRoutine(ctx, s.MarkerEmitter, agentID, MarkerActionDeleted, Routine{ID: routineID, Name: deletedName})
	}
	return nil
```

### C. `go/internal/routines/once.go`

CreateOnce — substituir a linha 264 (`return s.LoadOnce(ctx, owner, routineID)`,
única neste trecho; contexto: logo após o bloco
`if err != nil { return Routine{}, fmt.Errorf("routines: create once routine: %w", err) }`):

```go
	loaded, err := s.LoadOnce(ctx, owner, routineID)
	if err == nil && owner.Kind == "agent" {
		s.markersFinalStampRoutine(ctx, s.MarkerEmitter, owner.ID, MarkerActionCreated, loaded)
	}
	return loaded, err
```

UpdateOnce — substituir a linha 473 (mesma linha de return;
contexto: após `fmt.Errorf("routines: update once routine: %w", err)`)
com o mesmo corpo, `MarkerActionUpdated`.

### D. `go/internal/teamapi/conversation.go` (projeção — aplicar JUNTO com E)

Substituir as linhas 59-63:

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
		return markersFinalProjectRow(row)
```

### E. `go/internal/daemon/daemon.go`

Após o bloco do routines store (linhas 449-452 atuais):

```go
	d.routines = routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := d.sqlStore.Agent(ctx, id)
		return found, err
	})
```

inserir:

```go
	// Routine markers (lane markers_final): conversation sink for
	// the routine-event stamps; the scheduler gets the same sink
	// below. The attach announces only with this producer wired.
	markersSink := teamapi.NewMarkersFinalSink(d.sqlStore)
	d.routines.MarkerEmitter = routines.MarkerEmitter{Sink: markersSink}
```

Substituir o bloco atual (linhas 863-865 atuais):

```go
	// Routine/provider markers: defs only; no producer is wired, so
	// none is announced.
	d.router.WithRoutineMarkerCapabilities()
```

por:

```go
	// Routine markers (lane markers_final): routine-event and
	// routine-run markers announce because the sink above is wired
	// into the store and the scheduler; other marker families stay
	// gated. WithRoutineMarkerCapabilities still declares the rest.
	if announced := d.router.WithMarkersFinalCapabilities(teamapi.MarkersFinalDeps{Sink: markersSink}); len(announced) > 0 {
		d.logf("daemon: routine markers announced: %v", announced)
	}
	d.router.WithRoutineMarkerCapabilities()
```

Após `d.scheduler.OnChanged = d.emitRoutinesChanged` (linha 964 atual):

```go
	d.scheduler.MarkerEmitter = routines.MarkerEmitter{Sink: markersSink}
```

`daemon/events.go`: nenhuma linha (markers são mensagens, não eventos).

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/routines/markers_final_*.go internal/teamapi/markers_final_*.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/routines   # OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/routines     # OK
GOMAXPROCS=4 go test ./internal/teamapi ./internal/routines \
  -run 'MarkersFinal|RoutinesMarkers|RoutineMarkerMessage|RoutineRunMarkerMessage' -count=1
# ok teamapi 0.033s · ok routines 0.005s
GOMAXPROCS=4 go test ./internal/teamapi ./internal/routines -run 'MarkersFinal' -count=1 -race
# ok teamapi 1.087s · ok routines 1.022s
```

Nota honesta: entre execuções, o build da branch quebrou duas vezes
por arquivos de lanes concorrentes no mesmo worktree
(`agent_admin_final_producers.go`, `agent_events_final_snapshot.go`,
`feedback_final_memory.go`) — fora desta lane, resolvidos pelos
donos; a última bateria acima é verde nas duas packages.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane `markers_final`: fecha os 5 markers restantes com produtores
> reais onde há fonte. `routine-event-markers` e
> `routine-run-event-markers` ganham emissor completo: `MarkerSink`/
> `MarkerEmitter` em `internal/routines` (stamps pós-commit de
> Save/Delete/once e após cada transição de run no scheduler),
> adapter SQLStore + projeção `markersFinalProjectRow` em teamapi, e
> attach que só anuncia com sink real. `setting-link-markers-v1`
> (sem interceptador `show_setting` no ACP), `hosted-site-event-markers`
> (sem publish coordinator) e `near-payment-v1` (sem wallet) seguem
> gated declarados. Testes herméticos verdes (build/vet/test focados
> + race). Falta só a fiação do coordenador (campos `MarkerEmitter`,
> 4 stamps no scheduler, branch system na projeção, sink no daemon).

## Riscos/divergências honestas

- Atomicidade: Bun carimba dentro da transação de conversa; Go
  carimba pós-commit (best-effort) — crash entre commit e stamp
  perde o marker, nunca corrompe estado.
- Supressão `recordConversationEvent:false` do Bun (run-place,
  check-scripts, imports) sem equivalente: o stamp de store
  também dispara no PATCH só-runIn do rout_ext. Marker válido
  nos dois casos; corrigir = mover a emissão para os handlers.
- Projeção sem gate por peer (precedente feedback): peer que não
  reivindicou `routine-event-markers` ainda recebe a linha system
  com itemType. Gate por peer exige caps no `projectMessageRow`.
- Delete no Go não cancela runs ativos (sem lifecycle de delivery
  no store), então não há markers `cancelled` de runs no delete
  como no Bun (`beforeMutate`); só o marker `deleted`.
- One-shots de canal (`owner.Kind != "agent"`) não carimbam
  (sink resolve a thread do agente); Bun os trata como channel
  routines, conversa separada.
- Linhas do coordenador citam o estado de 15:47; o worktree tem
  lanes concorrentes editando `daemon.go` — conferir âncoras por
  snippet, não só por número.
