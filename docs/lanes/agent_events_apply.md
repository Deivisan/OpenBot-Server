---
lane: agent_events_apply
status: done
model: Muse Ember 1.1 Free
session: ses_da3dd5cefffeIpJOS1Q8br5L02
host: pc
updated: 2026-12-09T18:53:49Z
---

# Lane agent_events_apply — fiação de agent_events_final sem editar compartilhados

Objetivo: helper que compõe o sink ACP (fold+tracker+plan), registra o
recorder de analytics, monta o snapshot/emissor e o handler de
`runtime-snapshot-request`, entregando os 9 pontos do relatório
`agent_events_final.md` como **uma** chamada idempotente
`AgentEventsApplyWiring.Attach(router, glue, store)` + linhas exatas
para o coordenador nos arquivos compartilhados.

## Recon (evidência, 2026-12-09)

- `agent_events_final` entregou produtores reais sem fiação:
  `turns/agent_events_final_producer.go` (sink composto
  `ObserveAgentEventsFinalToolCall` = fold+tracker+plan, hook de
  snapshot, feed-live gates, recorder glue) e
  `teamapi/agent_events_final_snapshot.go` (builder/emissor,
  `AttachAgentEventsFinal` com announce gateado) +
  `agent_events_final_analytics_writer.go` (`*SQLStore` implementa
  `AgentEventsFinalUsageRecorder`).
- Fiação atual no daemon: `agentEventsWiring` (turns) criado em
  `daemon.go:671` com `ResolveEmitter` preguiçoso, `Attach` em
  `daemon.go:917`; `remoteGlue` só nasce em `daemon.go:1087`
  (depois dos attaches) — por isso o wiring aplicador precisa de
  resolver de glue preguiçoso + `AttachGlue` tardio.
- Sink hoje: `uiblocks_ext.go:185` chama `ObserveAgentEventsToolCall`
  (fold+tracker, sem plan).
- `remote`: `Glue` não tinha `EmitMapToPeer` nem handler de
  snapshot-request; `OnEvent` ChannelEvents → `handleSyncEventsFrame`
  (sync_transport.go:417), que devolve `false` sem syncTransport.
  Arquivo novo no pacote pode adicionar métodos ao `Glue` e guardar
  o handler em `sync.Map` chaveado por `*Glue` (precedente turns),
  sem editar `remote.go`/`sync_transport.go`/`events.go`.
- Pacote do wiring central: só `remote` importa `turns`+`teamapi`
  (turns→teamapi, remote→turns/teamapi; o inverso cicla). Logo
  `AgentEventsApplyWiring` vive em `remote/`; sink/recorder em `turns/`.
- ACP: `promptBlocksOnce` (acp/client.go:850-856) lê só `stopReason`;
  usage da resposta segue descartado → linha do coordenador (ponto 5).

## Conclusão (2026-12-09T18:53:49Z)

### Arquivos criados (somente novos, prefixo `agent_events_apply_`)

- `go/internal/turns/agent_events_apply_sink.go` (139 ln) — compositor
  do sink: `ObserveAgentEventsApplyToolCall` (delega ao sink final
  fold+tracker+plan), `AgentEventsApplyToolCallSink(rec)` (closure),
  `WrapAgentEventsApplyToolCallSink` para feeds puros
  (next→tracker→plan→hook; quiet dobra estado, suprime só o hook) e
  `AttachAgentEventsApplyUsageRecorder` idempotente (primeiro vence;
  nil e typed-nil nunca registram — probe via reflect).
- `go/internal/remote/agent_events_apply_wiring.go` (429 ln) —
  `AgentEventsApplyWiring` + `Attach(router, glue, store)` idempotente:
  garante tracker sem substituir o do daemon, arma o snapshot hook
  ANTES do attach do router (plano vivo no gate), registra o recorder
  a partir do store, monta sources (store+driver), chama
  `router.AttachAgentEventsFinal` com emitter adapter preguiçoso +
  unicast via glue, expõe `EmitSnapshot`, `HandleSnapshotRequest`,
  `SnapshotHook`, `AttachGlue` tardio e `Announced`.
- `go/internal/remote/agent_events_apply_frame.go` (141 ln) —
  `Glue.EmitMapToPeer`, `Glue.SetSnapshotRequestHandler` (registry
  `sync.Map`, sem campo novo no Glue), decoder puro
  `AgentEventsApplyIsSnapshotRequest` e dispatch
  `handleAgentEventsApplySnapshotRequestFrame` (gate post-auth,
  PeerContext com cópia dos caps).
- Testes: `agent_events_apply_sink_test.go` (turns, 3),
  `agent_events_apply_wiring_test.go` (remote, 6); herméticos
  (fakes + SQLite `t.TempDir()`), zero rede/chaves/userData real.

### Implementado vs. bloqueado

| Capability | Estado com as linhas do coordenador | Por quê |
|---|---|---|
| `agent-runtime-snapshots` | **ANUNCIA** | emitter construído com fonte de transporte + roster; gate em `AttachAgentEventsFinal` |
| `agent-background-work-v1` | **ANUNCIA** | idem + `BackgroundFeed` vivo (tracker) |
| `agent-plan-steps-v1` | **ANUNCIA** | idem + `PlanFeed` vivo (hook armado antes do gate; linhas nascem do todowrite) |
| `agent-error-link-v1` | **NÃO anuncia** | sem produtor neste host (flavor opencode sem harness); wiring nunca injeta `ErrorLinkSource` |
| `agent-analytics` / `host-analytics` | anunciadas só com schema v15 + rota (gate existente, re-decidido idempotente) | recorder registrado pelo Attach; escritor é no-op honesto sem as tabelas Bun |

Sem as linhas do coordenador, nada muda no daemon (nenhum Attach novo
é chamado). Com Attach sem fonte de transporte (glue nil, sem
resolver/emitter/unicast), nada é anunciado e a chamada fica
retryable após `AttachGlue` (teste cobre). Divergências herdadas do
final: plano só via todowrite; `work` sem falhas correntes; escritor
sem dispatch de aggregate-events nem fallback de pricing (null para
opencode, como no Bun).

### Linhas do coordenador (exatas)

Âncoras conferidas no worktree em 2026-12-09T18:53Z (linhas deslizam
±2 com as outras lanes; os snippets são a âncora). Esta lane
consolida os 9 pontos do final: os pontos 1, 6, 7, 8 e 9 do final são
substituídos pelos entregues aqui (sink Apply + frame/registry no
pacote remote + um Attach); os pontos 2–5 do final seguem como 2–5
abaixo.

**1. `go/internal/turns/uiblocks_ext.go:185`** — trocar a chamada
(substitui o ponto 1 do final; NÃO somar as duas — o fold rodaria 2×):

Antes:
```go
		d.ObserveAgentEventsToolCall(rec, upd)
```
Depois:
```go
		d.ObserveAgentEventsApplyToolCall(rec, upd)
```

**2. `go/internal/turns/turns.go` — `finishTurn`, após `rec.result = result` (linha 747):**
```go
	rec.result = result
	d.NoteAgentEventsFinalTurnFinished(rec, result.Status)
```

**3. `go/internal/turns/turns.go` — `runTurn`, após o prompt (linha 697):**
```go
	reply, stopReason, err := d.promptTurn(ctx, rec, text, opts)
	d.RecordAgentEventsFinalTurnStarted(ctx, rec)
	d.RecordAgentEventsFinalPromptUsage(ctx, rec, rec.client.LastPromptUsage(), "")
```

**4. `go/internal/turns/turns.go` — mensagens (activity):**
- inserts user (ramos de sucesso de 636 `InsertMessageWithAttachments`
  e 641 `InsertMessage`): `d.RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))`
  (messageID é o `turnID` usado nesses inserts);
- inserts assistant (ramos de sucesso de 724 e 729):
  `d.RecordAgentEventsFinalAssistantMessage(ctx, rec)`.

**5. `go/internal/acp/client.go` — `promptBlocksOnce` (âncora linhas 850-856):**
```go
	if json.Unmarshal(result, &resultMap) == nil {
		if reason, _ := resultMap["stopReason"].(string); reason != "" {
			stop = reason
		}
		c.setLastPromptUsage(resultMap) // NOVO
	}
```
+ campo `lastPromptUsage map[string]any` no Client, setter sob
`c.mu`, e:
```go
// LastPromptUsage returns the usage record of the last prompt
// answer (nil before the first).
func (c *Client) LastPromptUsage() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPromptUsage
}
```

**6. `go/internal/remote/sync_transport.go` — `handleSyncEventsFrame`
(linha 417), primeira linha do corpo, ANTES do nil check do
syncTransport (linha 418)** (substitui os pontos 6–8 do final; nada a
mudar em `events.go`/`remote.go`):
```go
	if g.handleAgentEventsApplySnapshotRequestFrame(peerID, data) {
		return true
	}
```

**7. `go/internal/daemon/daemon.go`:**
a) declarar a variável antes do driver e preencher após a criação
(o closure `Emit` de `turns.Options` precisa capturá-la já
declarada; `d.turns` só existe depois do `New`):
- antes de `d.turns = turns.New(turns.Options{` (linha 641):
```go
	var agentEventsApplyWiring *remote.AgentEventsApplyWiring
```
- logo após `d.router.WithTurnDriver(d.turns)` (linha 667):
```go
	agentEventsApplyWiring = remote.NewAgentEventsApplyWiring(d.turns)
	agentEventsApplyWiring.ResolveGlue = func() *remote.Glue { return d.remoteGlue }
	agentEventsApplyWiring.Logf = d.logf
```
O nil-guard do item (b) cobre a janela do boot (nenhum evento
dispara entre o `New` e a atribuição, no mesmo goroutine).
b) no closure `Emit` do driver (âncora `d.remoteGlue.EmitTurnEvent(ev)`,
linha 660), logo antes do `if d.remoteGlue != nil`:
```go
			if ev.Type == "turn-completed" && agentEventsApplyWiring != nil {
				agentEventsApplyWiring.EmitSnapshot(d.ctx)
			}
```
c) logo após o bloco `agentEventsWiring.Attach` (linhas 917-919;
manter a linha `WithHostAnalytics` seguinte como está):
```go
	if attached := agentEventsApplyWiring.Attach(d.router, nil, d.sqlStore); len(attached.Announced) > 0 {
		d.logf("daemon: agent events apply attached: %v", attached.Announced)
	}
```
`glue=nil` aqui é proposital: o `ResolveGlue` resolve o glue tardio e
é a fonte de transporte que libera o announce; o handler é fiado no
item (d).
d) no bloco `if cfg.Account != nil` (âncora
`d.remoteGlue.SetPeerCapabilitiesHook(...)`, logo após
`d.remoteGlue = remote.NewGlue(...)` linha 1087):
```go
			agentEventsApplyWiring.AttachGlue(d.remoteGlue)
```

### Testes executados (PC, focados)

```
gofmt -w <5 arquivos da lane>                                        # limpo
GOMAXPROCS=4 go build ./internal/turns ./internal/remote ./internal/teamapi  # OK
GOMAXPROCS=4 go vet ./internal/turns ./internal/remote ./internal/teamapi    # limpo
GOMAXPROCS=4 go test ./internal/turns -run TestAgentEventsApply -count=1     # ok (3/3)
GOMAXPROCS=4 go test ./internal/remote -run TestAgentEventsApply -count=1 -v # ok (6/6)
GOMAXPROCS=4 go test ./internal/turns ./internal/remote -run TestAgentEventsApply -count=1 -race  # ok
GOMAXPROCS=4 go test ./internal/turns -run TestAgentEvents -count=1          # ok (sem regressão)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentEventsFinal|TestAnalyticsFinal|TestAgentEvents' -count=1  # ok
```
Nota: durante a lane, `teamapi/memory_review_job.go` (lane alheia)
esteve temporariamente quebrado e depois corrigido pela lane dona;
build/vet/test acima são plain, na árvore já convergida, sem overlay.

### Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `agent_events_apply` (2026-12-09): fiação idempotente da
> lane `agent_events_final` sem editar compartilhados.
> `AgentEventsApplyWiring.Attach(router, glue, store)` (pacote
> remote) garante o tracker, arma o snapshot hook antes do gate,
> registra o recorder de analytics do store e monta
> sources/emissor/handlers; o sink ACP composto (fold+tracker+plan)
> vira `ObserveAgentEventsApplyToolCall` e o transporte de
> `runtime-snapshot-request` ganha `EmitMapToPeer` +
> `SetSnapshotRequestHandler` + dispatch no frame do events channel
> (arquivos novos, registry `sync.Map` — Glue intacto).
> `agent-runtime-snapshots`/`agent-background-work-v1`/
> `agent-plan-steps-v1` anunciam só com snapshot+feeds vivos;
> `agent-error-link-v1` segue sem produtor e não anunciada.
> Testes herméticos verdes com -race (turns 3, remote 6;
> build/vet limpos). Fiação: 7 pontos exatos em
> docs/lanes/agent_events_apply.md.

### Riscos/divergências honestas

- O item 7a exige a forma `var` + atribuição tardia com nil-guard no
  closure Emit: durante o boot, eventos não disparam antes da
  atribuição (mesmo goroutine), mas o guard é o preço da captura.
  Se o coordenador preferir, pode declarar o wiring antes de
  `turns.New` passando `d.turns` via campo após a criação — mesma
  forma efetiva.
- Attach cacheia após o primeiro emitter construído: trocar router/
  store depois não re-decide (startup chama uma vez, como os demais
  wirings). Sem transporte, não cacheia — retry após `AttachGlue`
  funciona (testado).
- O handler de snapshot-request é registrado no glue mesmo antes de
  existir emitter (no-op até o Attach): frames pré-auth são
  consumidos/dropped sem tocar o sync transport, precedente dele.
- Herdado do final: linhas de plano só nascem de todowrite; cliente
  ACP ainda não expõe `usage` (ponto 5); sem schema v15 o recorder
  não escreve e analytics não anuncia.
