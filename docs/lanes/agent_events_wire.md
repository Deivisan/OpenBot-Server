---
lane: agent_events_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da401eb36ffeT4tjRLyJ13lMnc
host: pc
updated: 2026-12-09T15:10:52-03:00
---

# agent_events_wire — fiação do tracker agent_events

## Início (2026-12-09T15:08-03:00)
- Host declarado pela lane: PC (nproc=16). Worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Objetivo: SOMENTE arquivos novos `agent_events_wire_*` em `go/internal/turns/` e/ou `go/internal/teamapi/`:
  wrapper `ObserveAgentEventsToolCall` (composable: fold existente + tracker, sem quebrar sink),
  adapter tracker→`EmitMapForPeers` (projetor por peer) e `AgentEventsWiring` com `Attach(router, store)`.
- Não editar: `agent_events.go`, `uiblocks_ext.go`, `turns.go`, `daemon*.go`, `remote/events.go`, `go.mod`.
- Não anunciar capability sem hook ligado pelo coordenador.
- Próximo: ler `docs/lanes/agent_events.md`, `go/internal/turns/agent_events.go`,
  `go/internal/turns/uiblocks_ext.go`, `go/internal/teamapi/agent_events.go`,
  `go/internal/remote/events.go`, `go/internal/daemon/daemon.go`.

## Leitura + desenho (2026-12-09)
- `turns/agent_events.go` já tem tracker + `AttachAgentEventsTracker/Hook` + `observeAgentEventsToolCall` (não-editado); falta só ligá-lo no sink.
- `turns/uiblocks_ext.go:185`: `uiBlockToolCallSink` hoje só faz `foldToolCall` + producer ui-block. O wrapper novo **substitui** essa linha (fold+tracker), senão o fold roda 2x.
- `teamapi/agent_events.go`: `WithAgentEventCapabilities` anuncia `agent-activity` só com `ActivityHook != nil`; projetor `AgentEventsProjectTurnProgressForPeer` casa `remote.Glue.EmitMapForPeers` (remote/events.go:53).
- Ciclos: `turns` importa `teamapi`; `remote` importa ambos. Logo: adapter (interface do emitter) em `teamapi`, wiring (`Driver`+tracker+router) em `turns`, nenhum importa `remote`.
- Glue remoto nasce DEPOIS dos pontos de attach no daemon (~linha 890 vs 595/746): hook precisa de resolver lazy (`ResolveEmitter`) consultado por evento, senão captura nil prematuro.
- Entregáveis: `teamapi/agent_events_wire_adapter.go` (hook imediato/lazy + guarda nil tipado), `turns/agent_events_wire_hook.go` (`ObserveAgentEventsToolCall`, `WrapAgentEventsToolCallSink`, `AgentEventsWiring.Attach(router, store)`), testes herméticos nos dois pacotes.

## Arquivos criados (somente novos, prefixo `agent_events_wire_`)

- `go/internal/teamapi/agent_events_wire_adapter.go` — interface `AgentEventsPeerEmitter` (satisfeita por `*remote.Glue`), `AgentEventsEmitForPeers` (chama `EmitMapForPeers` com `AgentEventsProjectTurnProgressForPeer`), `AgentEventsPeerHook` (emitter imediato; nil/tipado-nil ⇒ hook nil ⇒ sem anúncio) e `AgentEventsPeerHookFromResolver` (lazy, para o glue construído tarde no daemon).
- `go/internal/teamapi/agent_events_wire_test.go` — 3 testes herméticos (gate por peer com emitter fake, nil/tipado-nil não anuncia, resolver lazy).
- `go/internal/turns/agent_events_wire_hook.go` — `Driver.ObserveAgentEventsToolCall` (fold existente + tracker, nessa ordem), `WrapAgentEventsToolCallSink` (composable p/ feed ACP cru), `AgentEventsWiring` + `Attach(router, store)` + conveniência `AttachAgentEventsWiring`.
- `go/internal/turns/agent_events_wire_test.go` — 5 testes herméticos (fold+tracker ponta a ponta, composição base-first/quiet/nil, attach sem emitter não anuncia, lazy anuncia-já/entrega-depois, feed concorrente).

## Implementado vs. bloqueado

- **Implementado e testado:** wrapper do sink, adapter tracker→`EmitMapForPeers` com projetor por peer, wiring com attach ordenado (tracker+hook antes do anúncio) anunciando só `agent-activity`.
- **Não anunciado ainda (honesto):** o binário atual não anuncia `agent-activity` — falta a fiação do coordenador abaixo ligar sink+daemon. Sem hook ligado, nada anuncia (provado em teste).
- **Segue gateado (sem produtor novo):** `agent-background-work-v1`/`agent-plan-steps-v1`/`agent-runtime-snapshots` — o `Attach` não passa `SnapshotSink` (ver lane `agent_events`).
- **Sem mudança:** `remote/events.go`, `agent_events.go` (ambos), `uiblocks_ext.go`, `turns.go`, `daemon*.go`, `go.mod` (conferido: só os 4 arquivos novos + este relatório são desta lane; diffs pré-existentes em `daemon.go`/`events.go` são de outras lanes na worktree compartilhada).

## Linhas do coordenador (exatas — substituem as da lane agent_events)

### 1. `go/internal/turns/uiblocks_ext.go:185` — SUBSTITUIR (não adicionar; senão fold/tracker rodam 2x)

Antes:
```go
		d.foldToolCall(rec, upd)
		if p := d.uiBlocksExt().producerNow(); p != nil {
```
Depois:
```go
		d.ObserveAgentEventsToolCall(rec, upd)
		if p := d.uiBlocksExt().producerNow(); p != nil {
```

### 2. `go/internal/daemon/daemon.go` — após `d.router.WithTurnDriver(d.turns)` (linha 605 na leitura final)

```go
	// Agent events wire (lane agent_events_wire): the lazy resolver
	// reads remoteGlue at event time because the bridge is built
	// below (~line 911); nil until then drops events (no peers yet).
	agentEventsWiring := &turns.AgentEventsWiring{
		Driver: d.turns,
		ResolveEmitter: func() teamapi.AgentEventsPeerEmitter {
			if d.remoteGlue == nil {
				return nil
			}
			return d.remoteGlue
		},
	}
```

### 3. `go/internal/daemon/daemon.go` — após o bloco `WithAnalyticsExt` (linhas 767–769)

```go
	if announced := agentEventsWiring.Attach(d.router, d.sqlStore); len(announced) > 0 {
		d.logf("daemon: agent-event capabilities announced: %v", announced)
	}
```
(`turns`/`teamapi` já importados em daemon.go:42-43. Não aplicar também o snippet antigo da lane `agent_events` — duplicaria o observe.)

## Testes executados (PC, focados — resultado real)

```sh
cd go
gofmt -w internal/teamapi/agent_events_wire_adapter.go internal/teamapi/agent_events_wire_test.go \
         internal/turns/agent_events_wire_hook.go internal/turns/agent_events_wire_test.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns     # VET_OK (limpo)
GOMAXPROCS=4 go test ./internal/teamapi -run TestAgentEvents -count=1 -v
# ok 0.031s — 12/12 PASS (9 da lane agent_events + 3 wire)
GOMAXPROCS=4 go test ./internal/turns -run TestAgentEvents -count=1 -v
# ok 0.010s — todos PASS (8 da lane agent_events + 5 wire)
GOMAXPROCS=4 go test ./internal/turns ./internal/teamapi -run TestAgentEventsWire -count=1 -race
# ok turns 1.051s · ok teamapi 1.042s
```

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> Lane `agent_events_wire`: fiação pronta do tracker de agent-events sem editar arquivos compartilhados — `ObserveAgentEventsToolCall` (fold de subagentes + tracker no sink multiplexado), adapter tracker→`EmitMapForPeers` com gate por peer (hook imediato e lazy p/ o glue tardio, guarda contra nil tipado) e `AgentEventsWiring.Attach(router, store)` anunciando só `agent-activity` com hook real; 8 testes herméticos novos (fake emitter/sink, prova de fold+tracker, quiet, concorrência com `-race` limpo). capability **não** anunciada até o coordenador aplicar as 3 linhas (1 no sink `uiblocks_ext.go:185` substituindo o fold; declarar o wiring após `WithTurnDriver` e `Attach` após `WithAnalyticsExt` no daemon) — detalhe em `docs/lanes/agent_events_wire.md`.

## Riscos/divergências honestas

- Âncoras de linha deslizam (daemon já foi 595→605 entre lanes; worktree compartilhada com outras lanes editando `daemon.go`): re-verificar por snippet no merge.
- O wrapper **substitui** a linha do fold; aplicar o passo antigo da lane `agent_events` junto duplicaria fold/observe. Documentado no código e aqui.
- Eventos de `turn-progress` antes do bridge existir são descartados em silêncio (sem peers possíveis ainda); o `Emit` do driver loga nesse caso, o tracker não — mesma escolha do desenho da lane anterior.
- `ResolveEmitter` deve devolver nil puro enquanto o glue não existe (snippet acima faz); mesmo um tipado-nil seria contido pelo guarda por reflexão do adapter, mas não confiar nisso.
- Ordem dos updates ACP concorrentes segue best-effort como no fold existente (`running` pode piscar em rajadas paralelas).
