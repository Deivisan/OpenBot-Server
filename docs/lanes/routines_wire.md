---
lane: routines_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3fee91dffeBRllNh7klr2gh8
host: pc
updated: 2026-12-09T15:13:39-03:00
---

# Lane routines_wire — relatório

## Início (2026-12-09T15:12:23-03:00)

- Objetivo: fiação da lane `routines_rest` sem editar compartilhados —
  helper `NewRoutinesRestWiring` montando `WithRoutinesRestCapabilities`
  a partir de `*routines.Store`/webhook store/automation root, mais
  emissor composable de `routine-flows-changed`. Só arquivos novos com
  prefixo `routines_wire_` em `go/internal/teamapi/` (e/ou
  `internal/routines/`). Não editar `routines_rest_*.go`, `daemon*.go`,
  `events.go`.
- Lido: `AGENTS.md`; `docs/lanes/routines_rest.md` completo;
  `go/internal/teamapi/routines_rest_caps.go` (`RoutinesRestDeps`,
  `WithRoutinesRestCapabilities`, anúncio de run-command exige
  `AutomationServer=true`); `go/internal/routines/routines_rest_store.go`
  (`AutomationRoot(userData)`); `go/internal/daemon/daemon.go` (linhas
  426-441 attaches de routines; webhookStore só na 877, `d.turns` só na
  564); `go/internal/daemon/events.go` (`emitRoutinesChanged` linhas
  71-83, padrão a espelhar). Skills: `golang-how-to`, `golang-testing`,
  `golang-context`.
- Desenho: `RoutinesRestWiring{Deps}` + `NewRoutinesRestWiring(deps)`
  + `Attach(router)` espelhando `FeedbackWiring`/`WorkflowProducerWiring`;
  `AutomationServer` é bool zero (false por padrão — nunca anunciar
  `routine-run-command-v1` sem o automation server); evento
  `routine-flows-changed` como projector puro + emitter composable
  (inclusive variante com resolver para o glue tardio do daemon,
  guard de typed-nil como em `agent_events_wire_adapter.go`).
- Armadilha de fiação detectada: anexar na linha 431 (após
  `WithRoutinesOnce/Recurring`) com `Webhook=nil` fixaria os handlers
  de recovery sem webhook para sempre (o attach é idempotente por
  pattern). O ponto exato recomendado fica no relatório final.

## Marco: fontes criadas (antes dos testes)

- `go/internal/teamapi/routines_wire_attach.go` — `RoutinesWireDeps`
  → `NewRoutinesRestWiring` → `RoutinesRestWiring{Deps}` +
  `Attach(router)` (padrão FeedbackWiring/WorkflowProducerWiring):
  `Routines` alimenta Flows+Recovery (campos explícitos vencem),
  `AutomationRoot` explícito vence, senão
  `routines.AutomationRoot(UserData)`; `AutomationServer` é bool
  zero (false por padrão, nunca anuncia run-command sem ele).
- `go/internal/teamapi/routines_wire_events.go` — projector puro
  `RoutinesWireRoutineFlowsChangedEvent` (`routine-flows-changed`,
  agentId≤128 UTF-16, `botId` junto), emitter
  `RoutinesWireEmitter` (estrutural; `*remote.Glue` satisfaz),
  `RoutinesWireEmitRoutineFlowsChanged(+FromResolver)` com dedupe e
  guard de typed-nil, e os hooks `OnRoutineFlowsChanged(+FromResolver)`
  no formato `func([]string)` do seam `OnFlowsChanged`.

## Arquivos criados (só novos, prefixo `routines_wire_`)

- `go/internal/teamapi/routines_wire_attach.go` — `RoutinesWireDeps`
  (Store/Settings/Defaults, Routines+Flows/Recovery, Webhook,
  Stopper, OnFlowsChanged, UserData/AutomationRoot,
  AutomationServer, platform, allowed-gate, Now) →
  `NewRoutinesRestWiring(deps) RoutinesRestWiring{Deps}` +
  `Attach(router) []string` sobre `WithRoutinesRestCapabilities`.
  Derivação: `Routines` alimenta Flows e Recovery salvo override
  explícito; root explícito vence, senão
  `routines.AutomationRoot(UserData)`; `AutomationServer` é bool
  zero (false por padrão).
- `go/internal/teamapi/routines_wire_events.go` — projector puro
  `RoutinesWireRoutineFlowsChangedEvent` →
  `{type:"routine-flows-changed", agentId, botId}` (id ≤128
  UTF-16); `RoutinesWireEmitter` (estrutural, `*remote.Glue`
  satisfaz); `RoutinesWireEmitRoutineFlowsChanged` e
  `...FromResolver` (dedupe por agente, inválidos logados e
  descartados, sem emitter só loga, guard de typed-nil via
  reflect); hooks `RoutinesWireOnRoutineFlowsChanged(+FromResolver)`
  no formato `func([]string)` do seam.
- `go/internal/teamapi/routines_wire_test.go` — 8 testes
  herméticos (`t.TempDir()`, stores reais locais, fakes de
  stopper/emitter, zero rede).

## Implementado vs adiado/bloqueado

- **Implementado**: helper de attach com todos os deps;
  `AutomationServer=false` por padrão (run-command nunca anuncia
  sem a flag explícita + root + Recovery — provado em teste);
  projector/emitter de `routine-flows-changed` composable,
  incluindo resolver para o glue tardio do daemon.
- **Não anunciado por esta lane**: `routine-run-command-v1` sem
  automation server (o servidor HTTP de automation não existe no
  Go — deferral herdado da lane routines_rest, risco 5 dela);
  `routine-results-whatsapp-v1` idem.
- **Bloqueado no daemon (coordenador)**: o attach em si e o método
  `emitRoutineFlowsChanged` — linhas exatas abaixo. Nenhum arquivo
  compartilhado foi editado.
- **Stopper**: só passthrough. Sem cancel por run no Go
  (`turns.CancelTurn` cancela o turno corrente do agente, não as
  deliveries do run — risco 2 da lane routines_rest). Recomendado
  `Stopper: nil` na fiação inicial: `routine-flow-stop-v1` fica
  não anunciada e a rota responde 400 honesto até existir cancel
  endereçado por run/delivery.
- **Sweep de handoff de flows**: continua adiado (herdado; esta
  lane não cria produtor).

## Linhas do coordenador (exatas)

Âncoras conferidas em 2026-12-09T15:13:39-03:00.

1. `go/internal/daemon/daemon.go` — **não** logo após
   `WithRoutinesOnce`/`WithRoutinesRecurring` (linhas 430-431):
   ali `webhookStore` ainda não existe (só na linha 877) e
   `d.turns` só na 564; anexar ali com `Webhook=nil` fixaria os
   handlers de recovery sem webhook (o attach é idempotente por
   pattern). Inserir no bloco do webhook, após `WithEventsRoutines`
   (linhas 879-881) e antes de `webhookDomain` (linha 882),
   reaproveitando a MESMA instância `webhookStore`:
   ```go
   		// Routine flows/recovery/run-command (lanes routines_rest +
   		// routines_wire): AutomationServer stays false (zero) until
   		// the automation HTTP server exists in Go, so
   		// routine-run-command-v1 is NOT announced.
   		attachedRoutinesRest := teamapi.NewRoutinesRestWiring(teamapi.RoutinesWireDeps{
   			Store: d.sqlStore, Settings: d.sqlStore,
   			Routines: d.routines, Webhook: webhookStore,
   			// Stopper: nil — flow-stop unannounced until a per-run
   			// cancel exists (see docs/lanes/routines_wire.md).
   			OnFlowsChanged: d.emitRoutineFlowsChanged,
   			UserData:       userData,
   		}).Attach(d.router)
   		d.logf("daemon: routines_rest attached: %v", attachedRoutinesRest)
   ```
   Com isso anunciam flows + recovery (e flow-stop só se um
   Stopper real for passado); run-command NÃO anuncia.
   Alternativa sem o método do item 2: trocar `OnFlowsChanged` por
   `teamapi.RoutinesWireOnRoutineFlowsChangedFromResolver(...)`
   inline — mas o método é o padrão de `events.go`.
2. `go/internal/daemon/events.go` — após `emitRoutinesChanged`
   (termina na linha 83), antes do comentário de
   `emitMemoriesChanged` (linha 85); `teamapi` já é importado:
   ```go
   // emitRoutineFlowsChanged broadcasts one `routine-flows-changed`
   // event per touched agent after a routine flow mutation (the
   // OnFlowsChanged seam of routines_rest). Invalid ids are logged
   // and dropped; without a bridge the events go to the log. The
   // glue is resolved per call: the attach runs before remoteGlue
   // is built.
   func (d *Daemon) emitRoutineFlowsChanged(agentIDs []string) {
   	teamapi.RoutinesWireEmitRoutineFlowsChangedFromResolver(func() teamapi.RoutinesWireEmitter {
   		if d.remoteGlue == nil {
   			return nil
   		}
   		return d.remoteGlue
   	}, agentIDs, d.logf)
   }
   ```
   Sem `syncChanged`: não há collection sync para flows (só
   `routines.v1` de recurring/once) — se um dia houver, é aqui.

## Testes executados (PC, focados)

```
gofmt -w internal/teamapi/routines_wire_*.go                     # ok
GOMAXPROCS=4 go build ./internal/teamapi ./internal/routines     # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/routines       # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestRoutinesWire' -count=1 -v
ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.019s  (8 testes)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestRoutinesRest|TestRoutinesWire' -count=1
ok teamapi 0.036s
GOMAXPROCS=4 go test ./internal/routines -run 'TestFlow|TestAutomationRunCommand' -count=1
ok routines 0.020s
```
Nota: a primeira corrida de teste falhou por erro transitório de
outra lane em edição paralela (`email_wire_imap.go`: import não
usado); na reexecução, verde sem tocar nesse arquivo.

Cobertura dos testes da lane: derivação Routines→Flows/Recovery e
de root por UserData; default sem run-command; opt-in explícito
com root; override Flows/Recovery; root vazio segura o anúncio
mesmo com a flag; Attach nil/zero; `OnFlowsChanged` disparando
pela rota real (positions/save); projector (vazio/128/129 UTF-16/
astral); emitter (dedupe, inválido logado, nil e typed-nil sem
panic, logf nil); resolver tardio (antes/depois da bridge).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `routines_wire` (Ember, PC): fiação composable da
> `routines_rest` sem tocar arquivos compartilhados —
> `NewRoutinesRestWiring`/`RoutinesRestWiring.Attach` montando
> `WithRoutinesRestCapabilities` a partir do `*routines.Store`
> único, webhook store e automation root derivado do userData
> (`AutomationServer=false` por padrão: run-command nunca anuncia
> sem o servidor de automation), mais o projector/emitter de
> `routine-flows-changed` (resolver para o glue tardio, dedupe,
> guard de typed-nil). Attach no daemon e `emitRoutineFlowsChanged`
> em `events.go` ficam como linhas exatas do coordenador no
> relatório da lane (ponto certo é o bloco do webhookStore, não a
> linha 431). Testes focados verdes em teamapi+routines.

## Riscos / divergências honestas

1. **Ponto de attach**: a recomendação diverge da leitura literal
   "logo após WithRoutines" (430-431) pelo motivo estrutural
   acima; se o coordenador preferir a linha 431, precisa içar a
   construção do webhookStore (cipher + executor `d.turns`, hoje
   linhas 564/877) para antes — mudança maior no `New`, não feita
   aqui.
2. **Stopper nil**: flow-stop fica honesto-400/não anunciada; o
   adapter óbvio (`turns.CancelTurn` no turno corrente) não é o
   `stopRoutineRun` do Bun — não foi fabricado.
3. **Anúncio de flows sem sweep** (herdado da routines_rest):
   anunciar `routine-flows-v1` expõe canvas/links/positions, mas
   run executado pelo Go não gera steps de handoff.
4. **Evento sem sync**: `routine-flows-changed` vai só pelo
   bridge (sem collection `routines.v1`-style); coerente com o
   contrato atual, registrado para o coordenador.
5. Concorrência de lanes no mesmo worktree: arquivos de outras
   lanes podem quebrar `go test` do package transitoriamente
   (observado com `email_wire_imap.go`); nada aqui depende deles.
