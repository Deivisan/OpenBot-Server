---
lane: routines_rest
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T12:00:00-03:00
---

# Lane routines_rest — relatório final

## Arquivos criados (só novos, prefixo `routines_rest_`)

- `go/internal/routines/routines_rest_store.go` — store Bun-shaped das
  tabelas `routine_flow_links`/`positions`/`steps` (migration 0031):
  graph (`FlowDepths`/`FlowConnectProblem`: same-agent/into-owner/
  not-on-path/duplicate/cycle, limite 50), links com cascata de
  stranded, positions, steps (add/settle/stop), `agentsOf*`,
  `FlowUpcomingRuns` (7d/400) e o builder puro
  `AutomationRunCommand` (curl POSIX / Invoke-RestMethod win32,
  espelhando `automation-command.ts`, com `encodeURIComponent`).
- `go/internal/teamapi/routines_rest_caps.go` — attach
  `WithRoutinesRestCapabilities(deps)` (idempotente, retorna as
  anunciadas): 11 rotas (flows×6, flow-stop, recovery×3 admin,
  run-command admin) com canvas/memberCanvas (hidden, released,
  url webhook p/ não-admin, clip 4000, budget 1,5MiB→413), recovery
  schedule+webhook (secret ao mintar), run-command com gates Bun, e o
  codec puro de `routine-results-whatsapp-v1` (sem rotas).
- `go/internal/routines/routines_rest_test.go` — graph, links/cascata,
  positions, stop-steps, command shapes (posix/win32/escape).
- `go/internal/teamapi/routines_rest_test.go` — canvas/connect/
  position, flow-stop via fake stopper, recovery list/save
  (schedule+webhook)/runs, run-command (409 gates), unwired honesto,
  codec whatsapp puro.

## Implementado vs adiado/bloqueado

- **flows**: canvas/positions/links reais (store). ADIADO: sweep de
  handoff (`advance`/`sweep` do Bun — executar o passo do próximo
  agente via delivery/turno); steps só de linhas existentes + stop.
  Sem produtor fabricado.
- **flow-stop**: real com seam `Stopper`; sem ela, 400 honesto.
- **recovery**: real (schedule via `SaveRoutine`, webhook via
  `SaveWebhookRoutine` com secret). Owner `channel` = 404 honesto.
  `requestMessageId` omitido (sem coluna no Go; codec opcional).
- **results**: NÃO re-registrado — produtor já existe em
  `workflow_producers_routines.go` (lane workflow_producers), ainda
  sem fiação no daemon (ver coordenador).
- **run-command**: builder+gates reais, mas o automation server
  (arquivos url/token/headers + endpoint `/run`, Bun
  `automation-server.ts`) não existe no Go → rota renderiza, capability
  só anuncia com `AutomationServer: true` (coordenador NÃO deve ligar
  até o servidor existir).
- **results-whatsapp**: def declarada + filtro/validador puros;
  **não anunciada** (produtor atual filtra whatsapp fora).

## Anúncio (só com produtor+teste)

| capability | anunciada quando | nesta lane |
|---|---|---|
| routine-flows-v1 | `Flows != nil` | sim (sweep adiado, ver risco) |
| routine-flow-stop-v1 | `Flows` + `Stopper` | sim nos testes |
| routine-recovery-v1 | `Recovery` + `Webhook` | sim nos testes |
| routine-run-command-v1 | `Recovery` + root + `AutomationServer` | sim nos testes; daemon deve deixar false |
| routine-results-whatsapp-v1 | — | **não** (sem produtor whatsapp) |
| routine-results-v1 | attach da lane workflow_producers | fora desta lane |

## Testes executados (PC, focados)

```
GOMAXPROCS=4 go build ./internal/teamapi ./internal/routines   # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/routines     # ok
GOMAXPROCS=4 go test ./internal/teamapi ./internal/routines -run 'TestRoutinesRest|TestFlow|TestAutomationRunCommand' -count=1
ok teamapi / ok routines
# regressão vizinha focada também ok:
go test ./internal/routines -run 'TestFlow|TestAutomationRunCommand|TestScheduler|TestNextOccurrence'
go test ./internal/teamapi -run 'TestRoutinesRest|TestRoutinesOnce|TestRoutinesRecurring|TestRoutine|TestWorkflowProducer'
```

## Linhas do coordenador (fiação no daemon)

1. `go/internal/daemon/daemon.go` — após a linha 441
   (`d.logf("daemon: rout_ext attached: %v", attachedRoutExt)`), ou
   junto aos attaches de routines (linhas 430-431), antes do uso do
   `webhookStore` hoje criado só na linha 864
   (`routines.NewWebhookStore(d.routines, cipher, nil, d.turns, d.emitRoutinesChanged)`)
   — ou seja: subir essa construção para antes do attach e passar a
   mesma instância:
   ```go
   attachedRest := d.router.WithRoutinesRestCapabilities(teamapi.RoutinesRestDeps{
       Store: d.sqlStore, Settings: d.sqlStore,
       Flows: d.routines, Recovery: d.routines, Webhook: webhookStore,
       Stopper: <adapter de stop, ver risco 2>,
       OnFlowsChanged: d.emitRoutineFlowsChanged, // item 2
       AutomationRoot: routines.AutomationRoot(userData),
       // AutomationServer: false (default) até o automation server existir
   })
   d.logf("daemon: routines_rest attached: %v", attachedRest)
   ```
   Com isso: flows+recovery anunciam; flow-stop só com Stopper;
   run-command NÃO anuncia (sem AutomationServer).
2. `go/internal/daemon/events.go` — novo emissor após
   `emitRoutinesChanged` (~linha 84), espelhando-o, com
   `ev := map[string]any{"type":"routine-flows-changed","agentId":agentID,"botId":agentID}`
   via `d.remoteGlue.EmitMap` (validar id ≤128 UTF-16 como no
   `routineFlowsEvent` do contrato; sem bridge, só logar).
3. `routine-results-v1` (lane workflow_producers, ainda sem fiação):
   no mesmo bloco do daemon, chamar
   `d.router.WithWorkflowProducerCapabilities(teamapi.WorkflowProducersDeps{Store: d.workflowStore, RoutineResults: &teamapi.RoutineResultsProducer{Store: d.workflowStore, Provider: <seu provider de connections/manage>}})`
   — o provider é do coordenador (registro de connectors do daemon);
   sem ele, options/setDestination respondem honesto e a capability
   não anuncia. NÃO ligar whatsapp nessa fiação sem antes afrouxar o
   filtro de plataformas do produtor (item 4).
4. (Opcional, p/ ativar whatsapp depois) `workflow_producers_routines.go`:
   `routineResultPlatforms` (linhas 56-58) ganhar `whatsapp` apenas
   quando o peer reivindicou a variante — isso exige plumb da
   capability reivindicada até `Options()`; fora do escopo desta lane.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `routines_rest` (Ember, PC): store Bun-shaped de routine-flows
> (links/positions/steps + graph) e attach `WithRoutinesRestCapabilities`
> com canvas/memberCanvas, positions/links, flow-stop (seam), recovery
> list/save/runs (schedule+webhook com secret) e run-command (builder
> puro; anúncio travado até o automation server existir). routine-results
> já tinha produtor (workflow_producers) — não duplicado; whatsapp
> declarado e não anunciado. Testes focados verdes em teamapi+routines.
> Fiação no daemon pendente (linhas no relatório da lane); sweep de
> handoff de flows adiado (sem produtor de entrega entre agentes).

## Riscos / divergências honestas

1. **Anúncio de flows sem sweep**: com `Flows` ligado, o host anuncia
   `routine-flows-v1`, mas um run Go não gera steps de handoff (só
   canvas/links/positions e steps de linhas Bun/stop). Se o
   orquestrador preferir anúncio só com o sweep, basta não passar
   `Flows` até lá (rotas ficam 400 honestas) — decisão dele.
2. **Stopper sem alvo por run**: não há cancel por run no Go;
   `d.turns.Interrupt(agentID)` (daemon.go:792) cancela o turno
   corrente do agente — próximo, não idêntico ao `stopRoutineRun` do
   Bun (cancela deliveries do run). O adapter honesto deve documentar
   isso ou esperar um cancel endereçado por run/delivery.
3. **Manage gate simplificado**: rotas mutantes de flows exigem
   admin p/ peer remoto não-admin (precedente rout_ext), não o
   manage-por-agente do Bun.
4. **Recovery list** junta schedule (cap 200 do `ListRoutines`) +
   webhook sem teto global de 10k além do corte de saída; owner
   channel = 404 (sem channel routines store).
5. **run-command**: sem automation server, o comando renderizado não
   tem arquivos nem endpoint no host Go; por isso o anúncio exige a
   flag `AutomationServer` (default false).
