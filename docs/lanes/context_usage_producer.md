---
lane: context_usage_producer
status: done
model: Muse Ember 1.1 Free
session: ses_da3d36d70ffeDetrn8rRGlzBWS
host: pc
updated: 2026-12-09T16:06:00-03:00
---

# Lane context_usage_producer — produtor real de `context-usage-v1` (+ gate de créditos)

Objetivo (brief): destravar `context-usage-v1` e `openbot-credits-events-v1`
usando `LastPromptUsage`/recorder das lanes `agent_events*` e o emitter
`usage/context_usage.go`. Arquivos **novos** com prefixo
`context_usage_producer_` em `go/internal/usage/` e `go/internal/teamapi/`.
Sem editar `context_usage.go`, `agent_events_*`, `daemon*.go`, `go.mod`.

## Recon (evidência, 2026-12-09)

- Host: brief diz PC (nproc 16); `/sys/class/thermal` existe neste
  ambiente, mas a instrução da lane é PC — build/teste focado com
  `GOMAXPROCS=4`. Árvore em movimento: durante a leitura o coordenador
  aplicou a fiação `agent_events_apply` (acp `LastPromptUsage`,
  turns.go:701 `RecordAgentEventsFinalPromptUsage`, daemon
  `agentEventsApplyWiring` + `AttachGlue`) — re-conferido no disco.
- Emitter (`usage/context_usage.go`, lane context_usage): seams
  `ContextStatesFunc`/`SnapshotBaseFunc` existem mas ficam nil no
  daemon hoje (`daemon.go:1147-1150`, `usage.NewEmitter` só com
  Snapshot+Sink); campos do Emitter são privados e **não há setter**
  — injeção só via `NewEmitter(EmitterOptions{...})` reconstruído.
- Produtor Bun (fork `~/Projetos/openbot-0850` @5221b9a):
  `ContextCompaction.snapshot()` (`context-compaction.ts:218`) =
  por agente com sessão de provedor ativa, display[chave =
  externalSessionId]; fallback `UNKNOWN_CONTEXT =
  {usage:null, compaction:null}` quando o flavor compacta sob
  demanda (`:139,226`). `observeUsage` (`:262`) só é alimentado por
  `thread/tokenUsage/updated` (turn-lifecycle.ts:2333, Codex):
  `used=tokenUsage.last.totalTokens`, `window=modelContextWindow`,
  `nativeManaged = native||compactsItself`. Flavor OpenCode =
  `contextCompaction:"handoff"` (`acp-flavor-opencode.ts:383`) ⇒ em
  Bun **display.usage fica null** para opencode; `openbot/usage`
  (response.usage do prompt, acp-client.ts:3259) alimenta só o
  analytics (`usage-collection.ts`), nunca o display.
- Go hoje: `response.usage` chega via `acp.Client.LastPromptUsage()`
  (client.go:849) e o parser entregue
  `turns.AgentEventsFinalParsePromptUsage` (inputTokens→uncached,
  cachedRead→cached, cachedWrite→creation, output+thought→output).
  **Não há `windowTokens` em lugar nenhum do host Go** (grep:
  nenhum contextLimit/modelContextWindow; o default 200000 de
  misc_admin é *setting* de tamanho de compactação, não janela).
  Sem janela real, `ContextState.Usage` não pode ser fabricado
  (`Valid()` exige window>0) — paridade Bun/handoff =
  `{usage:null, compaction:null|observada}`.
- Créditos: `openbot-credits-changed` só tem produtor no Electron
  (media `agent-service.ts:830` + socket de conta
  `main/index.ts:1660`) — inexistentes no host Go headless. O flip
  `usage-credits-changed` (#noteCredits) já está no emitter, mas o
  reader OpenCode Go nunca define `creditsAvailable`. Logo:
  `openbot-credits-events-v1` **não** pode ser anunciada só com
  snapshot+base; o gate exige produtor de créditos injetado
  explicitamente (desvio honesto do brief, registrado aqui).
- SnapshotBase real já existe: `teamapi.AgentEventsFinalBuildSnapshot`
  (builder completo) + sources montadas em
  `remote/agent_events_apply_wiring.go:360-367` (store roster +
  readers do Driver). O daemon já liga esse wiring.

## Plano (arquivos novos)

1. `go/internal/usage/context_usage_producer.go` — `ContextUsageProducer`:
   store de fatos observados (`ObservePromptUsage` com tokens já
   parseados pelo parser entregue; `ObserveContextUsagePrompt`
   package-level para a linha do coordenador em turns.go),
   `TurnFactsFunc` opcional, classificação main/thread via roster
   do store (`AgentEventsFinalRoster`), builder puro de estados
   (usage só com janela real injetada no fato; `estimated:true`,
   `nativeManaged:false`, `autoCompactAt:nil` — semântica handoff),
   `SnapshotBaseFunc` construída de Store+seam do Driver+Pending,
   `EmitterOptions(base)` (injeção por reconstrução), `Attach`
   (constrói emitter + anuncia via teamapi) e
   `EmitOpenBotCreditsChanged` (seam do futuro produtor media/conta).
2. `go/internal/teamapi/context_usage_producer_attach.go` —
   `Router.WithContextUsageProducer(deps)`: garante defs e anuncia
   `context-usage-v1` só com contexto+base prontos;
   `openbot-credits-events-v1` só com produtor de créditos injetado.
3. Testes herméticos nos dois pacotes (fakes + SQLite `t.TempDir()`).

Anúncio esperado: `context-usage-v1` anuncia **com** a fiação do
coordenador (snapshot+base reais); `openbot-credits-events-v1`
segue **não anunciada** até um produtor media/conta real chamar o
seam (gate pronto e testado).

## Marco: início registrado; implementação em seguida.

## Marco: fontes criadas (2026-12-09)

- `go/internal/usage/context_usage_producer.go` — `ContextUsageProducer`:
  facts observados por (agente,thread), pull func opcional,
  classificação main/thread pelo roster, usage só com janela real,
  `SnapshotBase` via `AgentEventsFinalBuildSnapshot`,
  `EmitterOptions`/`Attach`/`WithContextUsageProducer`,
  `EmitOpenBotCreditsChanged` forward, hook ativo p/ turns.go.
- `go/internal/teamapi/context_usage_producer_attach.go` —
  `Router.WithContextUsageProducer`: anuncia context-usage só com
  contexto+base; credits só com produtor declarado.

## Conclusão (2026-12-09)

### Arquivos criados (somente novos, prefixo `context_usage_producer_`)

- `go/internal/usage/context_usage_producer.go` — produtor real:
  `TurnUsageFact`/`TurnFactsFunc`, store de fatos via
  `ObservePromptUsage` (+ hook package-level
  `ObserveContextUsagePrompt`/`SetActiveContextUsageProducer`),
  `States` (classificação main/thread pelo roster, usage só com
  janela real, fatos inválidos descartados), `SnapshotBase` real
  (`AgentEventsFinalBuildSnapshot` sobre store+Driver+Pending),
  `EmitterOptions`/`Attach`/`WithContextUsageProducer` (injeção por
  reconstrução + announce) e `EmitOpenBotCreditsChanged` (seam).
- `go/internal/teamapi/context_usage_producer_attach.go` —
  `Router.WithContextUsageProducer(deps)`: defs garantidos;
  `context-usage-v1` só com `ContextReady`; `openbot-credits-events-v1`
  só com `CreditsReady` (produtor real declarado).
- Testes: `context_usage_producer_test.go` (usage, 7) e
  `context_usage_producer_attach_test.go` (teamapi, 2 c/ matriz);
  herméticos (fakes + SQLite `t.TempDir()`), zero rede/chaves.

### Implementado vs. bloqueado

| Capability | Após fiação | Por quê |
|---|---|---|
| `context-usage-v1` | **ANUNCIA** com as linhas 1–3 | estados de fatos reais (prompt usage parseado do `LastPromptUsage`) + base real (`AgentEventsFinalBuildSnapshot`); usage fica `null` (paridade Bun handoff: sem `modelContextWindow`/`thread/tokenUsage/updated` no host) até uma fonte real injetar `WindowTokens` no fato |
| `openbot-credits-events-v1` | **NÃO anuncia** | sem produtor media/conta no host headless (evidência acima); gate pronto: `CreditsProducer:true` + chamada a `producer.EmitOpenBotCreditsChanged()` anuncia e emite |

Sem as linhas do coordenador, nada muda (Attach nunca é chamado;
`ObserveContextUsagePrompt` é no-op sem produtor ativo).
Divergências honestas: (a) tokens são **por prompt**, não total
de contexto acumulado — `usedTokens` só sai com janela real e
marcado `estimated:true`; (b) compaction display fica `null`
(client ACP Go não superficializa eventos de compactação);
(c) estados via poll de 5 min do emitter (o snapshot imediato do
`agent_events_apply` não carrega contextStates — território da
fiação do apply, não desta lane).

### Linhas do coordenador (exatas; âncoras conferidas no disco)

**1. `go/internal/turns/turns.go:701`** — logo após
`d.RecordAgentEventsFinalPromptUsage(ctx, rec, rec.client.LastPromptUsage(), "")`:

```go
	if usageTokens, _, usageOK := AgentEventsFinalParsePromptUsage(rec.client.LastPromptUsage()); usageOK {
		usage.ObserveContextUsagePrompt(rec.agentID, rec.threadID, rec.id, rec.client.SessionID(), usageTokens)
	}
```
+ import `"github.com/Deivisan/OpenBot-Server/go/internal/usage"`
na lista de imports de turns.go (sem ciclo: usage importa só
teamapi). Sem produtor ativo é no-op.

**2. `go/internal/daemon/daemon.go`** — campo ao lado de
`usageEmitter` (linha atual 109):

```go
	// contextUsageProducer feeds context-usage states from real
	// per-prompt tokens (nil until the remote bridge is built).
	contextUsageProducer *usage.ContextUsageProducer
```

**3. `go/internal/daemon/daemon.go:1141-1150`** — substituir o
bloco atual (comentário + `usage.NewEmitter`) por:

```go
			d.contextUsageProducer = usage.NewContextUsageProducer(usage.ContextUsageProducerDeps{
				Store:   d.sqlStore,
				Driver:  d.turns,
				Pending: d.turns,
				// CreditsProducer stays false: no media/account
				// credits producer exists in this host yet, so
				// openbot-credits-events-v1 stays unannounced.
			})
			var usageAnnounced []string
			d.usageEmitter, usageAnnounced = d.contextUsageProducer.Attach(d.router, usage.EmitterOptions{
				Snapshot: opencodeUsageSnapshot,
				Sink:     d.remoteGlue,
			})
			if len(usageAnnounced) > 0 {
				d.logf("daemon: context usage producer attached: %v", usageAnnounced)
			}
```
(manter o goroutine do ticker logo abaixo como está).

**4. Futuro (não agora):** quando um produtor media/conta real
existir, ligar `CreditsProducer: true` na linha 3 e chamar
`d.contextUsageProducer.EmitOpenBotCreditsChanged()` no ponto do
gasto — aí `openbot-credits-events-v1` anuncia junto.

### Testes executados (PC, focados)

```
gofmt -w <4 arquivos>                                             # limpo (-l vazio)
GOMAXPROCS=4 go build ./internal/usage ./internal/turns ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/usage ./internal/turns ./internal/teamapi     # limpo
GOMAXPROCS=4 go test ./internal/usage -count=1                    # ok (pacote inteiro)
GOMAXPROCS=4 go test ./internal/usage -run TestContextUsageProducer -race -count=1  # ok
GOMAXPROCS=4 go test ./internal/teamapi -run TestContextUsageProducer -count=1 -v   # ok (matriz 4/4)
GOMAXPROCS=4 go test ./internal/teamapi -count=1                  # ok 5.9s (pacote inteiro)
GOMAXPROCS=4 go test ./internal/turns -run 'TestAgentEventsFinal|TestContextUsage' -count=1  # ok
```
Nota: durante a lane o coordenador commitou a árvore
(`4d37f16`, 253 caps) incluindo estes arquivos; testes rodados
sobre o disco atual, sem overlay.

### Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `context_usage_producer` (2026-12-09): produtor real dos
> seams do emitter de contexto — fatos por agente/thread do
> `LastPromptUsage` parseado (hook em turns.go ao lado do recorder
> de analytics), classificação main/task pelo roster, `SnapshotBase`
> via `AgentEventsFinalBuildSnapshot` e attach
> `WithContextUsageProducer` injetando no emitter reconstruído.
> `context-usage-v1` anuncia com a fiação (estados `usage:null`
> em paridade com o Bun/handoff — sem janela de contexto real no
> host, nada é fabricado; `usedTokens` sai só com janela real
> injetada, `estimated:true`). `openbot-credits-events-v1` segue
> não anunciada: sem produtor media/conta no headless; gate e
> seam `EmitOpenBotCreditsChanged` prontos. Testes herméticos
> verdes (usage com -race, teamapi pacote inteiro). Fiação:
> 3 pontos exatos em docs/lanes/context_usage_producer.md.

### Riscos/divergências honestas

- `usedTokens` por prompt ≠ total do contexto: se uma fonte
  futura injetar `WindowTokens` sem ser `modelContextWindow`
  (total), o número rotulado `estimated:true` continua sendo a
  entrada do último prompt — documentado no código.
- Primeira sequência de estados é baseline silencioso (regra do
  emitter entregue): clientes recebem o estado pelo
  runtime-snapshot imediato do apply (sem contextStates hoje) e
  pelo poll seguinte com contextStates.
- Snapshot imediato (`agent_events_apply`) e poll do emitter são
  dois caminhos de runtime-snapshot; unificar (sources.ContextStates
  no builder) é trabalho de fiação do coordenador, fora do
  prefixo desta lane.
