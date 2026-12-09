---
lane: context_usage_producer
status: in_progress
model: Muse Ember 1.1 Free
session: ses_da3d36d70ffeDetrn8rRGlzBWS
host: pc
updated: 2026-12-09T16:05:00-03:00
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
