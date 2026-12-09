---
lane: agent_events_final
status: done
model: Muse Ember 1.1 Free
session: ses_da3e8ebcdffcjIKZTf6LBSYm0b
host: pc
updated: 2026-12-09T18:47:42Z
---

# Lane agent_events_final — emissores finais (background/plan/error-link/snapshot/analytics)

Escopo: fechar `agent-background-work-v1`, `agent-plan-steps-v1`,
`agent-error-link-v1`, `agent-runtime-snapshots`, `agent-analytics`,
`host-analytics`. Somente arquivos novos `agent_events_final_*` em
`go/internal/teamapi/` e `go/internal/turns/`. Fork pin `5221b9a`.

## Recon (evidência)

- Estado atual: `agent-activity` já anunciada (tracker ACP fiação no
  daemon.go:643-649,847); `agent-analytics`/`host-analytics` anunciadas
  só com schema v15 (`WithAnalyticsExt`, daemon.go:850) mas **sem
  escritor Go** — leitura agrega só linhas escritas pelo Bun.
- Inventário §6/linha 642: background/plan/error-link/runtime-snapshots
  MISSING — tracker fiado, deps (`SnapshotSink`, `BackgroundFeed`,
  `PlanFeed`, `ErrorLinkSource`) que ninguém fornece.
- **Plan producer real (novo achado)**: no fork, flavor OpenCode tem
  `planTool: "todowrite"` (`acp-flavor-opencode.ts:319`); `acp-client.ts:4144`
  lê `rawOutput.metadata.todos[{content,status}]` de update `todowrite`
  completed via `acpToolPlanSteps` (`plan-updates.ts`), filtra
  `cancelled`, e `#applyPlan` emite runtime-snapshot quando o passo muda.
  O stream ACP Go já carrega esse update (`ToolCallUpdate.RawOutput`) —
  produtor alcançável sem mudar `acp`.
- **Error link**: Bun tem 2 fontes — (1) `params.link` de notificação
  `error` restrito a `https://accounts.google.com`
  (`turn-lifecycle.ts:294-297`); (2) harness `accountLink` só do flavor
  Antigravity (`acp-flavor-antigravity.ts:477`). Flavor OpenCode **não**
  define harness ⇒ sem produtor fabricável neste host; porta-se o gate
  puro da fonte (1) e o anúncio exige fonte injetada.
- **Runtime snapshot (fork)**: `buildRuntimeSnapshot`
  (`runtime-snapshot.ts:159-243`) + emissores: `#emitRuntimeSnapshot`
  (agent-service.ts:8872), pós `turn-completed` por peer
  (team-api-server.ts:2535) e sob demanda em `runtime-snapshot-request`
  com claim `agent-runtime-snapshots` (team-api-server.ts:2836). Shape
  exigido em `ipc-agent-runtime.ts:221` (campos obrigatórios + validador).
- **Analytics writer (fork)**: `AgentUsage.record/startTurn/reroute/
  recordSkillLoad` (`agent-usage.ts`) alimentado por `openbot/usage`
  (`usage-collection.ts`), cuja fonte OpenCode é `response.usage` da
  resposta `session/prompt` (`acp-client.ts:3263 #reportPromptUsage`).
  O client Go **descarta** `usage` hoje (só lê `stopReason`,
  `acp/client.go:852`) — linha do coordenador, não desta lane.
  Tabelas `agent_usage_*` não têm CREATE no store Go (vêm da migração
  Bun v15) — escritor é no-op honesto sem schema.

## Plano (arquivos novos)

1. `go/internal/turns/agent_events_final_producer.go` — parser todowrite
   (plan producer), sink composto final, leitores de estado do driver
   (activeTurns/failedTurns/subagentTurns/work), flag de plano vivo e
   glue do recorder de analytics (startTurn/usage/activity via seam).
2. `go/internal/teamapi/agent_events_final_snapshot.go` — builder do
   snapshot (roster de `projection_agents`, latestMessages, pendentes,
   background/plan do tracker), emissor com projeção por peer, handler
   de `runtime-snapshot-request`, attach gateado das 6 capabilities e
   gate puro do error-link.
3. `go/internal/teamapi/agent_events_final_analytics_writer.go` —
   escritor `agent_usage_*` portado de `AgentUsage` (digest/checkpoint/
   delta), no-op sem schema v15.
4. Testes herméticos dos três (fakes + SQLite `t.TempDir()`).

Host: brief diz PC (nproc 16); `/sys/class/thermal` existe neste
ambiente, mas a instrução da lane é PC — rodar build/teste focado.

## Conclusão (2026-12-09T18:47:42Z)

### Arquivos criados (somente novos, prefixo `agent_events_final_`)

- `go/internal/turns/agent_events_final_producer.go` (750 ln) —
  produtor real de plano (parser todowrite `metadata.todos`, porte
  de `acpToolPlanSteps`/`planFromNotification`), sink composto
  `ObserveAgentEventsFinalToolCall` (fold+tracker+plano, hook de
  snapshot na mudança de passo), leitores de estado do driver
  (activeTurns/failedTurns/subagentTurns/work da fila), regra
  failedTurns do Bun, glue do recorder de analytics
  (startTurn/prompt-usage/message) e parser `response.usage`.
- `go/internal/teamapi/agent_events_final_snapshot.go` (820 ln) —
  builder do `runtime-snapshot` (roster `projection_agents`,
  latestMessages, pendentes compactados, background/plan do
  tracker, fit de bytes), projetor por peer, emissor
  (broadcast + request unicast), gate puro do error-link
  (https + accounts.google.com) e `AttachAgentEventsFinal`.
- `go/internal/teamapi/agent_events_final_analytics_writer.go`
  (549 ln) — escritor `agent_usage_*` portado de `AgentUsage`
  (digest sha256, checkpoints, delta por contador, custo
  reportado com basis, recordUsageMessage com guarda v15,
  skill loads), no-op honesto sem schema Bun.
- Testes: `agent_events_final_producer_test.go` (turns, 8),
  `agent_events_final_snapshot_test.go` (teamapi, 7),
  `agent_events_final_analytics_writer_test.go` (teamapi, 5);
  herméticos (fakes + SQLite `t.TempDir()`), zero rede/chaves.

### Implementado vs. bloqueado

| Capability | Estado após fiação do coordenador | Evidência |
|---|---|---|
| `agent-runtime-snapshots` | **ANUNCIA** (emissor real) | builder sobre roster/driver/tracker + testes; gatilhos: turn-completed, mudança de plano, `runtime-snapshot-request` |
| `agent-background-work-v1` | **ANUNCIA** | tracker ACP (sinais reais) + transporte snapshot novo; linhas botId do codec v1 |
| `agent-plan-steps-v1` | **ANUNCIA** | produtor todowrite real do stream OpenCode (flavor `planTool`, acp-client.ts:4144); sem ele, gate fecha |
| `agent-error-link-v1` | **NÃO anuncia — sem produtor neste host** | Bun: link de notificação restrito a accounts.google.com + harness só do flavor Antigravity; flavor OpenCode não tem harness. Gate puro + attach prontos: anuncia quando uma fonte real for injetada |
| `agent-analytics` | anunciada só com schema v15 (gate existente) | **escritor Go entregue**: turnos da era Go alimentam `agent_usage_*` nas linhas do coordenador; sem tabelas Bun (DB Go-novo) escritor é no-op e o gate segue fechado |
| `host-analytics` | idem | idem |

Sem fiação (hoje): nada muda no comportamento — attach com deps
zeradas só assegura defs. Divergências documentadas no código:
writer sem dispatch de aggregate-events nem fallback de pricing
(para opencode o fallback do Bun também é null); produtor de
plano só na forma todowrite (forma `sessionUpdate=="plan"` não é
superficada pelo client ACP Go); `work` sem linhas de falha
corrente (a fila Go não as retém); fit de bytes só nos primeiros
estágios do Bun (oversized édropado, como no send do Bun).

### Linhas do coordenador (exatas)

Âncoras conferidas no worktree em 2026-12-09 (linhas deslizam ±2
com as outras lanes; os snippets são a âncora).

**1. `go/internal/turns/uiblocks_ext.go:185`** — trocar a chamada:

Antes:
```go
		d.ObserveAgentEventsToolCall(rec, upd)
```
Depois:
```go
		d.ObserveAgentEventsFinalToolCall(rec, upd)
```

**2. `go/internal/turns/turns.go` — `finishTurn`** (após `rec.result = result`, linha 733):

```go
	rec.result = result
	d.NoteAgentEventsFinalTurnFinished(rec, result.Status)
```

**3. `go/internal/turns/turns.go` — `runTurn`, após o prompt** (âncora: `reply, stopReason, err := d.promptTurn(ctx, rec, text, opts)`):

```go
	reply, stopReason, err := d.promptTurn(ctx, rec, text, opts)
	d.RecordAgentEventsFinalTurnStarted(ctx, rec)
	d.RecordAgentEventsFinalPromptUsage(ctx, rec, rec.client.LastPromptUsage(), "")
```

**4. `go/internal/acp/client.go` — `promptBlocksOnce`** (âncora: leitura de `stopReason` em resultMap, linhas 850-856): guardar o mapa de uso da resposta e expor o acessor usado na linha 3:

```go
	if json.Unmarshal(result, &resultMap) == nil {
		if reason, _ := resultMap["stopReason"].(string); reason != "" {
			stop = reason
		}
		c.setLastPromptUsage(resultMap) // NOVO: guarda usage/cost da resposta
	}
```
+ método novo no mesmo arquivo:
```go
// LastPromptUsage returns the usage record of the last prompt
// answer (nil before the first). The analytics recorder parses it
// (turns.AgentEventsFinalParsePromptUsage).
func (c *Client) LastPromptUsage() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPromptUsage
}
```
(com campo `lastPromptUsage map[string]any` no Client e setter sob `c.mu`.)

**5. `go/internal/turns/turns.go` — mensagens** (activity user/assistant):
- após o insert user sem anexos (âncora `d.store.InsertMessage(ctx, threadID, turnID, turnID, "user", ...)` sucesso, ~linha 631): `d.RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))` — repetir nos dois outros ramos de sucesso de insert user (~616 reply-core e ~622 anexos, com o messageID daquele ramo);
- após o insert assistant (âncora ramo else ~linha 718 e ramo anexos ~713): `d.RecordAgentEventsFinalAssistantMessage(ctx, rec)`.

**6. `go/internal/remote/events.go`** — após `EmitMapForPeers` (~linha 89), unicast para o request:

```go
// EmitMapToPeer sends one payload to one peer (post-auth only,
// via sendEvent's own gate). Used by the runtime-snapshot
// request handler (lane agent_events_final).
func (g *Glue) EmitMapToPeer(peerID string, payload map[string]any) {
	g.sendEvent(peerID, payload)
}
```

**7. `go/internal/remote/remote.go`** — campo no Glue (âncora `syncTransport *SyncTransport`, linha 129) + setter (âncora `SetSyncTransport`, sync_transport.go:329):

```go
	// snapshotRequestHandler, when set, serves
	// runtime-snapshot-request control frames (lane
	// agent_events_final).
	snapshotRequestHandler func(peerID string, peer teamapi.PeerContext) bool
```
```go
// SetSnapshotRequestHandler registers the runtime-snapshot
// request handler (nil detaches).
func (g *Glue) SetSnapshotRequestHandler(fn func(peerID string, peer teamapi.PeerContext) bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.snapshotRequestHandler = fn
	g.mu.Unlock()
}
```

**8. `go/internal/remote/sync_transport.go` — `handleSyncEventsFrame`** (linha 417): antes de `handled, fatal := g.syncTransport.HandleFrame(...)`, decodificar o envelope e servir o request:

```go
	if g.snapshotRequestHandler != nil && agentEventsFinalIsSnapshotRequest(data) {
		g.mu.Lock()
		p := g.peers[peerID]
		g.mu.Unlock()
		if p != nil && p.authenticated {
			g.snapshotRequestHandler(peerID, teamapi.PeerContext{
				SessionID: p.sessionID, MemberID: p.membershipID, Role: p.role,
				Protocol: peerProtocol, Capabilities: append([]string(nil), p.caps...),
			})
		}
		return true
	}
```
+ helper no mesmo arquivo (mesmo envelope de `DecodeSyncControlFrame`):
```go
func agentEventsFinalIsSnapshotRequest(data any) bool {
	var raw []byte
	switch v := data.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return false
	}
	var envelope struct {
		Version int             `json:"version"`
		Type    string          `json:"type"`
		Control json.RawMessage `json:"control"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Version != 2 || envelope.Type != "event-control" {
		return false
	}
	var control struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(envelope.Control, &control) == nil && control.Type == "runtime-snapshot-request"
}
```

**9. `go/internal/daemon/daemon.go`**:
a) declarar o emissor antes do driver (âncora: bloco do `agentEventsWiring`, ~linha 643, onde `agentEventsWiring.ResolveEmitter` é montado) e ligar o hook + recorder nos mesmos arredores:

```go
	var agentEventsFinalEmitter *teamapi.AgentEventsFinalSnapshotEmitter
	d.turns.AttachAgentEventsFinalUsageRecorder(d.sqlStore)
```
b) no closure `Emit` do driver (âncora `d.remoteGlue.EmitTurnEvent(ev)`), após ele:
```go
			if ev.Type == "turn-completed" && agentEventsFinalEmitter != nil {
				agentEventsFinalEmitter.Emit(d.ctx)
			}
```
c) logo após o bloco `agentEventsWiring.Attach` (~linha 869; antes do `WithAnalyticsExt`/`WithHostAnalytics`). O hook é armado ANTES do attach (ele marca o plano vivo para o gate) e captura a variável do emissor, preenchida logo depois:
```go
	{
		d.turns.AttachAgentEventsFinalSnapshotHook(func() {
			if agentEventsFinalEmitter != nil {
				agentEventsFinalEmitter.Emit(d.ctx)
			}
		})
		finalSources := teamapi.AgentEventsFinalSourcesFromStore(d.sqlStore)
		finalSources.ActiveTurns = d.turns.AgentEventsFinalActiveTurns
		finalSources.FailedTurns = d.turns.AgentEventsFinalFailedTurns
		finalSources.SubagentTurns = d.turns.AgentEventsFinalSubagentTurns
		finalSources.WorkItems = d.turns.AgentEventsFinalWorkItems
		finalSources.BackgroundWork = d.turns.AgentEventsFinalBackgroundWork
		finalSources.PlanSteps = d.turns.AgentEventsFinalPlanSteps
		finalSources.Pending = d.turns
		finalAttach := d.router.AttachAgentEventsFinal(teamapi.AgentEventsFinalDeps{
			Store:          d.sqlStore,
			Sources:        finalSources,
			Emitter:        agentEventsFinalEmitterAdapter{d: d},
			Unicast: func(peerID string, payload map[string]any) bool {
				if d.remoteGlue == nil {
					return false
				}
				d.remoteGlue.EmitMapToPeer(peerID, payload)
				return true
			},
			BackgroundFeed: d.turns.AgentEventsFinalBackgroundFeedLive,
			PlanFeed:       d.turns.AgentEventsFinalPlanFeedLive,
			Logf:           d.logf,
		})
		if finalAttach.Emitter != nil {
			agentEventsFinalEmitter = finalAttach.Emitter
			if d.remoteGlue != nil {
				d.remoteGlue.SetSnapshotRequestHandler(func(peerID string, peer teamapi.PeerContext) bool {
					return agentEventsFinalEmitter.HandleRequest(d.ctx, peerID, peer)
				})
			}
			d.logf("daemon: agent events final attached: %v", finalAttach.Announced)
		}
	}
```
Notas: o adapter resolve o glue preguiçosamente (mesmo padrão do `ResolveEmitter` do agent_events_wire):
```go
// agentEventsFinalEmitterAdapter resolves the late-built remote
// glue at call time (daemon.New builds it after the attaches).
type agentEventsFinalEmitterAdapter struct{ d *Daemon }

func (a agentEventsFinalEmitterAdapter) EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	if a.d.remoteGlue != nil {
		a.d.remoteGlue.EmitMapForPeers(payload, project)
	}
}
```
`ErrorLinkSource` fica nil de propósito (sem produtor neste host). Opcional depois: passar `SnapshotBaseFunc` ao `usage.NewEmitter` (daemon ~1056) usando `teamapi.AgentEventsFinalBuildSnapshot(ctx, finalSources)` — destrava a metade snapshot do Poll do usage (context-usage-v1 continua gateado pela lane usage).

### Testes executados (PC, focados)

```
gofmt -w <6 arquivos da lane>                                  # limpo
GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns      # OK (plain, após convergência das lanes vizinhas)
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns        # limpo com overlay*; 1 erro alheio em plain (abaixo)
GOMAXPROCS=4 go test ./internal/turns -run TestAgentEventsFinal -count=1 -race
# ok github.com/Deivisan/OpenBot-Server/go/internal/turns 1.035s (8/8)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentEventsFinal|TestAnalyticsFinal' -count=1
# ok .../go/internal/teamapi (7+5 PASS; -v conferido caso a caso)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentEvents|TestAnalyticsExt' -count=1  # ok, sem regressão
```
* Durante a lane, arquivos de outras lanes em voo quebraram o
build plain intermitentemente (`feedback_final_*` sem
`feedbackFinalPresent`, `mcp_producers_store.go` com import não
usado, `turns.go` com campo `contextTurn` pendente,
`marketplace_remote_test.go` com ciclo de import em teste).
Verificação feita com `-overlay` substituindo SOMENTE esses
arquivos alheios (sem editá-los); o erro original desta lane
(`WorkItems` 2-valores em agent_events_final_snapshot.go:322) foi
corrigido na origem e o build plain voltou a passar. O gate
completo do orquestrador roda sobre a árvore convergida.

### Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `agent_events_final` (2026-12-09): emissores reais das
> superfícies event-only de agente. `agent-plan-steps-v1`:
> produtor todowrite do stream OpenCode (parser de
> `metadata.todos`, mudança de passo dispara snapshot).
> `agent-runtime-snapshots` + `agent-background-work-v1`:
> builder/emissor do evento a partir de fontes vivas (roster,
> driver, tracker, pendentes), projeção por peer, resposta a
> `runtime-snapshot-request` — as três anunciam com a fiação.
> `agent-error-link-v1`: gate accounts.google.com portado,
> segue NÃO anunciada (host opencode-only sem harness de link —
> sem produtor fabricado). `agent/host-analytics`: escritor
> `agent_usage_*` portado (digest/checkpoints/delta) alimentado
> pelo glue de turnos; anúncio segue condicionado ao schema v15
> do DB compartilhado. Testes herméticos verdes (turns 8 com
> -race, teamapi 12; build/vet limpos). Fiação: 9 pontos
> exatos em docs/lanes/agent_events_final.md.

### Riscos/divergências honestas

- Plano só via todowrite: a forma `sessionUpdate=="plan"` do ACP
  não é superficializada pelo client Go; se o OpenCode passar a
  emiti-la, o plano não aparece (gate anuncia com o feed vivo,
  mas linhas só nascem de todowrite — comportamento observável
  correto, cobertura menor que o Bun).
- Snapshot: `work` sem falhas correntes e sem status "starting"
  (fila Go não retém failed nem distingue starting); `failedTurns`
  exato após a linha do coordenador em finishTurn.
  `latestMessages` lê até 50 linhas por agente (Bun lê a conversa
  carregada inteira) — agente com >50 mensagens não-assistentes no
  topo pode perder a linha (documentado no builder).
- Analytics: escritor depende das linhas 3-5 do coordenador
  (client ACP expor `usage`); sem elas, só startTurn/message
  escrevem (turns sem tokens = missingUsageTurns, como no Bun
  sem samples). DB Go-novo sem schema v15: escritor no-op e
  rotas 500 — criar o schema é lane de store/migração.
- Erros de gravação de usage são logados sem payload (tokens
  nunca em log — regra do pacote usage).
