---
lane: markers_apply
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T16:20:00-03:00
---

# Lane markers_apply — call-sites markers_wire nas rotinas

Host: PC declarado no brief (nproc=16; `/sys/class/thermal` existe
neste PC e o script imprimiria `phone` — prevalece o brief, mesmo
precedente de markers_wire: compilar/testar focado). Skills:
`golang-how-to`, `golang-context`, `golang-testing`.

## Objetivo

Aplicar os call-sites da lane `markers_wire` nas rotinas para
anunciar `routine-event-markers`/`routine-run-event-markers`.
Exceção autorizada do coordenador: editar só
`go/internal/routines/{scheduler,store,once}.go` e
`go/internal/teamapi/conversation.go`. Não editados
`markers_wire*.go`, `markers_final*.go`, `daemon*.go`, `go.mod`.

## Arquivos alterados/criados

- `go/internal/routines/scheduler.go` (+4 linhas): stamps
  `MarkersWireStampRun` cancelled (skip, após FinishRun 217),
  running (execute, após bloco 232-234, antes de `Execute`),
  failed (após 244, indent 2 tabs), succeeded (após 247). ctx
  do caller verbatim, sem tocar transação/sequência.
- `go/internal/routines/store.go` (+10/-1): SaveRoutine —
  `return s.LoadRoutine(...)` vira load + `MarkersWireStampSave`
  só se `loadErr == nil`, retorna `(loaded, loadErr)` (mesma
  semântica); DeleteRoutine — `MarkersWireBeforeDelete` após
  EnsureSchema/antes do BeginTx (no-op se unwired) e
  `MarkersWireStampDelete` guardado por `deletedFound` após o
  commit, antes do `return nil`.
- `go/internal/routines/once.go` (+8/-2): CreateOnce (264) /
  UpdateOnce (473) — load + `MarkersWireStampOnce` com
  `MarkerActionCreated`/`Updated` só se load ok; owner guard
  (agent-only) fica no helper.
- `go/internal/teamapi/conversation.go` (+8/-4): branch
  `system` — feedback card primeiro; nil cai para
  `MarkersWireProjectRow(row)`; resto continua oculto.
- `go/internal/routines/markers_apply_test.go` (novo): testes
  herméticos dirigindo as mutações reais (sem chamar stamp na
  mão): Save create/update + Delete (+ghost delete sem marker,
  store unwired sem marker), Create/UpdateOnce (+channel sem
  marker), Tick succeeded/failed/skip-cancelled, RunNow.
- `go/internal/teamapi/markers_apply_test.go` (novo): fallback
  via `projectMessageRow` — routine-event e routine-run-event
  visíveis, feedback continua primeiro, system comum/action
  inválida/streaming ocultos.
- `docs/lanes/markers_apply.md` — este relatório.

## Implementado vs bloqueado

Implementado: os 4 stamps de scheduler, Save/Delete, once
created/updated e o fallback de projeção, exatamente nas
âncoras do relatório markers_wire (A–D), sem mudar
semântica/transação (diff conferido: só essas linhas nos 4
arquivos autorizados).

Bloqueado de propósito: **nenhum anúncio de capability nesta
lane**. Sem as linhas do coordenador no daemon, `WithMarkersWire`
não é chamado e os stamps são no-op (feature-off) — nenhum
produtor fabricado. O attach do coordenador anuncia
`routine-event-markers` + `routine-run-event-markers`.

Bloqueado por regra da lane (não editei): 3 testes legados de
`markers_wire_test.go` dirigiam os stamps na mão e agora
duplicam com os stamps reais — ver "Linhas do coordenador" §2
com o erro exato. `git diff` dos demais arquivos do worktree é
de lanes concorrentes, não desta.

## Linhas do coordenador

### 1. `go/internal/daemon/daemon.go` (obrigatórias p/ anunciar)

Âncoras reconferidas nesta lane (daemon.go anda com lanes
concorrentes — aplicar por snippet, não só por número).

Após o bloco do routines store (linhas 461-464):

```go
	// Routine markers (lane markers_wire): one shared wire over
	// the conversation sink; attached to the store here and to
	// the scheduler below. Stamps fire only with this producer.
	markersWire := teamapi.NewMarkersWireForSQLStore(d.sqlStore)
	markersWire.AttachStore(d.routines)
```

Substituir linhas 903-905:

```go
	// Routine/provider markers: defs only; no producer is wired, so
	// none is announced.
	d.router.WithRoutineMarkerCapabilities()
```

por:

```go
	// Routine markers (lane markers_wire): announces the two
	// routine markers only because markersWire carries the real
	// sink above (and the conversation.go system fallback
	// projects the rows); other families stay gated.
	// WithRoutineMarkerCapabilities still declares the rest.
	if announced := d.router.WithMarkersWire(teamapi.MarkersWireDeps{Wire: markersWire}); len(announced) > 0 {
		d.logf("daemon: routine markers announced: %v", announced)
	}
	d.router.WithRoutineMarkerCapabilities()
```

Após `d.scheduler.OnChanged = d.emitRoutinesChanged` (linha
1010):

```go
	markersWire.AttachScheduler(d.scheduler)
```

### 2. `go/internal/routines/markers_wire_test.go` (testes legados — proibido nesta lane)

Erro exato hoje (package routines):

```
--- FAIL: TestMarkersWireSaveDeleteStamps
--- FAIL: TestMarkersWireFinishRunStamps
--- FAIL: TestMarkersWireOnceStamps
    markers_wire_test.go:273: sink calls = 4, want 2
```

Causa: as mutações reais agora carimbam sozinhas; os testes
chamavam os helpers na mão (e FinishRun attachava antes do
SaveRoutine, que passa a carimbar "created"). Ajuste do
coordenador, sem mudar as asserções de contagem/texto:

- `TestMarkersWireSaveDeleteStamps`: remover as chamadas manuais
  `MarkersWireStampSave` (create/update), de
  `MarkersWireBeforeDelete`+`MarkersWireStampDelete` (manter só
  o `DeleteRoutine` e o `BeforeDelete` pós-delete de leitura);
  os itens esperados created/updated/deleted não mudam.
- `TestMarkersWireFinishRunStamps`: mover o `AttachStore`
  (linhas 164-166) para depois do `SaveRoutine` (após linhas
  169-177), para o sink começar vazio nos stamps de run.
- `TestMarkersWireOnceStamps`: remover os `MarkersWireStampOnce`
  manuais de create/update (o de channel pode ficar: é no-op);
  contagem esperada (2) não muda.

Os testes novos `markers_apply_test.go` já cobrem esse caminho
sem duplicar; se o coordenador preferir, os 3 testes legados
podem ser aposentados em favor deles (decisão do coordenador —
não apaguei nada).

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/routines/scheduler.go internal/routines/store.go \
  internal/routines/once.go internal/routines/markers_apply_test.go \
  internal/teamapi/conversation.go internal/teamapi/markers_apply_test.go
GOMAXPROCS=4 go build ./internal/routines ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/routines ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/routines -run 'MarkersApply' -count=1 -v
# ok routines 0.042s (Save/Delete/once/Tick succeeded+failed+skip/RunNow — PASS)
GOMAXPROCS=4 go test ./internal/teamapi -run 'MarkersApply' -count=1 -v
# ok teamapi 0.013s (fallback system: 2 markers visíveis, feedback primeiro — PASS)
GOMAXPROCS=4 go test ./internal/routines -run 'MarkersApply' -count=1 -race
# ok routines 1.150s
GOMAXPROCS=4 go test ./internal/routines -count=1
# FAIL só nos 3 legados de markers_wire_test.go (acima, §2) — esperado
```

Nota (concorrência no worktree): depois dos PASSs acima, lanes
paralelas quebraram o build de teamapi 2× com arquivos novos
delas (`mcp_signin_oauth.go`/`mcp_signin_attach.go` e depois
`memory_review_job.go:470`) — fora desta lane. Com
`-overlay` só-leitura esvaziando os dois `mcp_signin_*`
quebrados, `go test ./internal/teamapi -run MarkersApply`
voltou a passar (`ok 0.007s`); o gate final é do coordenador.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> Lane `markers_apply`: call-sites de `markers_wire` aplicados
> nas rotinas (exceção autorizada): stamps pós-commit no
> scheduler (running/succeeded/failed/cancelled), Save/Delete
> e once create/update, mais o fallback `MarkersWireProjectRow`
> no branch system de `conversation.go` (feedback continua
> primeiro). Testes herméticos novos dirigem as mutações
> reais e passam (build/vet/test focados + race em routines).
> Falta só o coordenador: attach no daemon
> (`NewMarkersWireForSQLStore`/`AttachStore`/`WithMarkersWire`/
> `AttachScheduler`, âncoras em `docs/lanes/markers_apply.md`)
> para anunciar routine-event/routine-run-event, e aposentar/
> ajustar os 3 testes manuais legados de `markers_wire_test.go`
> (duplicam com os stamps reais).

## Riscos/divergências honestas

- Atomicidade do Bun e supressão `recordConversationEvent:false`
  seguem as divergências já registradas em markers_final/
  markers_wire (stamp best-effort pós-commit; sink com erro
  nunca derruba a mutação — provado pelo helper, testado em
  markers_wire).
- `SaveRoutine` agora faz load nomeado antes de retornar: em
  erro de load o retorno é o mesmo de antes (`Routine{}` +
  erro) e nenhum stamp dispara; custo = 1 load que já existia.
- Delete: `BeforeDelete` faz um `LoadRoutine` extra apenas com
  wire instalado (unwired paga zero). Se a rotina sumir entre a
  captura e o delete (corrida), o marker "deleted" pode sair
  para um delete que não removeu nada — mesma janela do Bun,
  best-effort.
- Projeção sem gate por peer: herdado de markers_final/
  markers_wire (precedente feedback); gate por peer é do
  coordenador.
- Nada anunciado até §1 do coordenador entrar no mesmo commit
  — anunciar antes disso seria capability sem produtor.
