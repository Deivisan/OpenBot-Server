---
lane: agent_events
status: done
model: Muse Ember 1.1 Free
session: ses_da406efb9ffedUCgBdbfG0Rb9b
host: pc
updated: 2026-12-09T15:40:00-03:00
---

# Lane agent_events — decisão/emitores das capabilities event-only de agente

Escopo: `agent-activity`, `agent-background-work-v1`, `agent-create-operation-v1`,
`agent-error-link-v1`, `agent-plan-steps-v1`, `agent-welcome-v1`,
`agent-runtime-snapshots`, `agent-analytics` (se ainda não anunciada).
Fork pin: `5221b9a` (`/home/deivi/Projetos/openbot-0850`). Inventário §agents + §10.10.

## Arquivos criados (somente novos, prefixo `agent_events_`)

- `go/internal/turns/agent_events.go` — tracker ACP→eventos: `turn-progress` (activity), entradas de background work, builder/slot de plan steps; attach via sync.Map (precedente `sync_msg_hooks.go`); `Driver.AgentEventsBackgroundWork/PlanSteps` com resolução de taskId via seam existente.
- `go/internal/turns/agent_events_test.go` — 8 testes herméticos (shape running/reviewing, failed+error, shell/delegate/description, ciclo de background, metadata+child terminal, tabela do builder de plano, glue no Driver, nil-safety).
- `go/internal/teamapi/agent_events.go` — `AgentEventsDeps` + `WithAgentEventCapabilities` (defs idempotentes + gates por capability) + projeções por peer (snapshot background/plan, error link, gate de fan-out do turn-progress) e builders de source (`AgentEventsBackgroundSource`, `AgentEventsPlanStepsSource`, `AgentEventsApplyErrorLink`).
- `go/internal/teamapi/agent_events_test.go` — 9 testes herméticos (matriz de gates das 8, idempotência, welcome delegate, gate analytics, projeções).

## Implementado vs. bloqueado (com evidência)

| Capability | Estado | Evidência / condição |
|---|---|---|
| `agent-activity` | **DESTRAVADA (emissor real pronto)** | Bun: `#emitTurnProgress` (`turn-lifecycle.ts:4902`, gate `team-api-server.ts:4242`). Go: tracker consome o mesmo feed ACP `tool_call`/`tool_call_update` do sink multiplexado (`uiblocks_ext.go:180`), deriva detail/activity (textos `en/status/agent.ts` verbatim) e `running` só com tool aberta. Anuncia só com tracker+hook (coordenador, abaixo). |
| `agent-background-work-v1` | Produtor pronto; **transporte bloqueado** | Bun: `turn.backgroundWork` sobre `#waitingThreads` (`turn-lifecycle.ts:585`). Go: tracker registra os sinais reais já usados pelo fold de subagentes (`rawInput.background`, `metadata.status=="running"`+sessionID) e sobrevive ao `FinishTurn`. Mas o transporte é o evento `runtime-snapshot`, **sem produtor no daemon** (`daemon.go` comentário do usage emitter). Gate exige sink+feed. |
| `agent-plan-steps-v1` | Builder puro; **sem produtor, não anunciada** | Bun deriva de mensagem plano (`ipc-conversation-plan.ts:46`). No Go não há produtor de plano (sem itemType `plan`, sem kind ACP plan). `AgentEventsConversationPlanStep` verbatim + slot `SetPlan` prontos para o produtor futuro. |
| `agent-error-link-v1` | Projeção pronta; **sem fonte, não anunciada** | Bun: `link` de notificação restrito a `accounts.google.com` (`turn-lifecycle.ts:294`, Codex). Host opencode-only nunca produz. Gate: `ErrorLinkSource` ligado. |
| `agent-create-operation-v1` | Decoder/registry já existiam (`agent_ext.go`); **sem rota/produtor de criação, não anunciada** | Gate espelha `agent_tail_caps.go:892`: produtor + `POST /v1/agents` servida. |
| `agent-welcome-v1` | Produtor já existia (`turns.DeliverWelcome`); **sem caller de criação, não anunciada** | Delega a `WithAgentWelcome` só com `WelcomeDriver` (coordenador só passa com o caller). |
| `agent-runtime-snapshots` | **Sem produtor, não anunciada** | Nenhum emissor de `runtime-snapshot` no daemon; bridge trata request como outros transportes. Gate: `SnapshotSink` ligado a produtor real. |
| `agent-analytics` | **Já anunciada — decidida, sem mudança** | `WithAnalyticsExt` (daemon) com gate v15+rota; esta lane só re-checa o mesmo gate idempotente (teste cobre os dois lados). |

## Linhas do coordenador (exatas)

### 1. `go/internal/turns/uiblocks_ext.go:185` — feed do tracker

Antes:
```go
		d.foldToolCall(rec, upd)
		if p := d.uiBlocksExt().producerNow(); p != nil {
```
Depois:
```go
		d.foldToolCall(rec, upd)
		d.observeAgentEventsToolCall(rec, upd)
		if p := d.uiBlocksExt().producerNow(); p != nil {
```

### 2. `go/internal/daemon/daemon.go` — após `d.router.WithTurnDriver(d.turns)` (linha 595 na leitura final)

```go
	// Agent events (lane agent_events): turn-progress from the ACP
	// tool stream. The hook reads d.remoteGlue at call time, so
	// attaching before the glue exists is safe (events.go precedent).
	agentEvents := turns.NewAgentEventsTracker()
	d.turns.AttachAgentEventsTracker(agentEvents)
	emitAgentEvents := func(ev map[string]any) {
		if d.remoteGlue != nil {
			d.remoteGlue.EmitMapForPeers(ev, teamapi.AgentEventsProjectTurnProgressForPeer)
		}
	}
	d.turns.AttachAgentEventsHook(emitAgentEvents)
```
(`turns` e `teamapi` já são importados no daemon.go — conferir no merge.)

### 3. `go/internal/daemon/daemon.go` — após o bloco `WithAnalyticsExt` (linha 746)

```go
	// Agent-event capabilities (lane agent_events): announces
	// agent-activity now (real ACP producer above); the snapshot
	// family, error-link, create-operation and welcome stay
	// declared-but-unannounced until their producers land.
	if announced := d.router.WithAgentEventCapabilities(teamapi.AgentEventsDeps{
		Store:          d.sqlStore,
		ActivityHook:   emitAgentEvents,
		BackgroundFeed: func() bool { return agentEvents != nil },
	}); len(announced) > 0 {
		d.logf("daemon: agent-event capabilities announced: %v", announced)
	}
```
Nota: `BackgroundFeed` sem `SnapshotSink` continua gateado (defensivo); quando o produtor de runtime-snapshot existir, basta passar `SnapshotSink` real (e `PlanFeed` só quando houver produtor de plano).

Sem mudança em `remote/events.go`: o projetor `AgentEventsProjectTurnProgressForPeer` casa a assinatura de `EmitMapForPeers` (remote/events.go:53) e faz o gate por peer (o `EmitMap` puro entregaria a todos — divergência evitada).

## Testes executados (PC, focados — resultado real)

```sh
gofmt -w go/internal/turns/agent_events.go go/internal/turns/agent_events_test.go \
         go/internal/teamapi/agent_events.go go/internal/teamapi/agent_events_test.go
cd go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns   # OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns     # OK (limpo)
GOMAXPROCS=4 go test ./internal/turns -run TestAgentEvents -count=1
# ok  github.com/Deivisan/OpenBot-Server/go/internal/turns 0.007s
GOMAXPROCS=4 go test ./internal/teamapi -run TestAgentEvents -count=1 -v
# 9/9 PASS (NoProducers, ActivityGate, SnapshotGates, ErrorLinkAndCreateOperation,
#  WelcomeDelegates, AnalyticsGate, SnapshotProjections, TurnProgressPeerGate, ErrorLinkProjection)
GOMAXPROCS=4 go test ./internal/turns ./internal/teamapi -run TestAgentEvents -count=1 -race
# ok turns 1.033s · ok teamapi 1.104s
```
Uma falha intermediária foi corrigida no desenho: título ACP `task: research` caía no branch web pelo substring "search"; no shape ACP o nome da tool é estruturado, então o branch delegate classifica pelo nome antes dos families fuzzy (adaptação documentada no código).

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> Lane `agent_events`: emissores reais de `agent-activity` (tracker ACP→`turn-progress` no turns, gate por peer no fan-out) prontos e testados (9+8 testes herméticos, race limpo); `agent-background-work-v1` tem produtor (sinais ACP de background) mas segue desanunciada até existir produtor de `runtime-snapshot`; `agent-plan-steps-v1`/`agent-error-link-v1`/`agent-create-operation-v1`/`agent-welcome-v1`/`agent-runtime-snapshots` ficam declaradas e gateadas (sem produtor fabricado); `agent-analytics` já era anunciada (gate v15) — só re-checagem idempotente. Fiação pendente: 1 linha no sink do turns + attach no daemon (linhas exatas em `docs/lanes/agent_events.md`).

## Riscos/divergências honestas

- Derivação detail/activity adaptada do shape Bun (`ThreadItem`) para o ACP (`ToolCallUpdate`): branches openBot/browser/computer-use do Bun não têm produtor ACP hoje e foram omitidos (documentado); delegate classifica pelo nome estruturado antes do descriptor fuzzy.
- Ordem dos updates ACP é best-effort (forwarder em goroutine por update, precedente do fold de subagentes): `running` pode piscar em rajadas paralelas — mesma tolerância do Bun fold.
- Background: se um filho nunca reporta terminal, a entrada vive até `ForgetAgent`/capacidade dura de 1000 (evicção oldest) — o Bun limpa por ciclo de thread, que o Go não reproduz aqui.
- `turn-progress` silencia em turnos quiet (convenção de chunks/subagentes do driver Go); o Bun emite para o hook e suprime no bridge — efeito observável igual para rotinas quiet.
- Worktree compartilhada: durante a lane, outras lanes editaram `daemon.go`/`events.go` concorrentemente; âncoras re-verificadas na leitura final (podem deslizar ±linhas no merge).
