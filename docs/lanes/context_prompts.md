---
lane: context_prompts
status: done
model: muse-ember-1.1-free
session: ses_da40f54ecffe6XMesTVz0Ka7qa
host: pc
updated: 2026-12-09T18:05:00Z
---

# Lane context_prompts — relatório final

## Início (2026-12-09T17:53:52Z)

- Ambiente: `nproc=16`, hostname `deivihome`, worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
  `/sys/class/thermal` existe neste PC (genérico), mas o brief declara
  Host PC; tratado como PC (build/test focados permitidos).
- Objetivo: fechar/decidir `context-compact-v1`, `context-reset-v1`,
  `prompt-detail-v1`, `prompt-multi-select-v1`, `user-answer-turn-v1`,
  `reasoning-efforts-v1`, `context-usage-v1`/`openbot-credits-events-v1`
  no que depender de prompt/ACP.
- Arquivos novos apenas em `go/internal/teamapi/` (ou `internal/turns/`)
  com prefixo `context_prompts_`. Nenhum arquivo compartilhado foi editado.

## Auditoria (contratos + seam ACP)

Fork `~/Projetos/openbot-0850` @ `5221b9a` (confirmado). Contratos lidos:
`context-compact-v1`, `context-reset-v1` (rotas HTTP adminWire),
`prompt-detail-v1`/`prompt-multi-select-v1` (transformers puros),
`user-answer-turn-v1` (evento), `reasoning-efforts-v1`
(`withLegacyReasoningEfforts` + `TEAM_REASONING_EFFORTS`),
`context-usage-v1`/`openbot-credits-events-v1` (projeção/evento).

Seam ACP do Go (`go/internal/acp`):

- `client.go`: sem método de compactação; `ResetSession()` (l.750) só
  zera `session` local; `SetConfigOption`/`session/set_config_option`
  existe; nenhuma contabilização de tokens/usage (grep vazio).
  Cliente efêmero por turno (`daemon.go:493` `NewClient` por turno;
  `d.acp` long-lived nunca roda turno).
- `pending.go`: `PendingRequest` parseia só toolCall{kind,title,
  rawInput,locations} + options{optionId,name,kind}; sem
  detail/multiSelect; `promptReply` usa só `labels[0]`.
- `settings.go`: effort (`thought_level`) filtrado da superfície
  session-settings; effort vive no runtime do agente
  (`agent_settings2.go:87` enum completo validado).
- Produtor de detail/multiSelect: ausente — `AgentPromptQuestion`
  tem os campos (`teamapi/uiblocks.go:370,373`) mas nenhum produtor
  em `internal/turns` os popula (grep `Detail:`/`MultiSelect:` vazio);
  `WirePendingPrompt` força `multiSelect:false`, sem detail
  (`pending_inputs.go:294-301`). Bun: `openbot-tools.ts:752,768`
  (campos do tool) → `agent/prompts.ts:148-170,192-218`.
- Compact/reset: rotas+adapter já existem (conv2/prompts2:
  `conv_ext.go`, `prompts_ext.go` `PromptsExtContextOps` sobre
  `PromptsExtSessionPort`); sem registro de sessão viva
  (agent,thread) e sem rotação estilo Bun/opencode (handoff) → não
  anunciar. Condição documentada no header do arquivo novo.
- user-answer-turn: projetor existe (`turns/prompts_ext.go`), mas o
  fan-out do daemon (`remote/events.go:23` `EmitTurnEvent`→`EmitMap`)
  não o aplica e `WithPromptsExt` nunca é chamado no daemon → não
  anunciar; linhas do coordenador abaixo.
- context-usage/openbot-credits: emitter da lane usage existe e está
  fiado no daemon (`daemon.go:803`) sem `ContextStatesFunc`/
  `SnapshotBaseFunc` (ACP não reporta tokens) → não anunciar aqui;
  anúncio é da lane usage quando o produtor de accounting existir.
- reasoning-efforts: **implementável** — o host já produz valores do
  enum completo (`AgentReasoningEfforts` + validação nas rotas de
  agente); falta só a projeção legacy por peer (port de
  `withLegacyReasoningEfforts`, `reasoning-efforts-v1.ts:20-60` +
  `legacyReasoningEffort`, `ipc-agent-identity.ts:21-24`).

## Arquivos criados

- `go/internal/teamapi/context_prompts_caps.go` — auditoria do seam ACP
  (header), port puro da projeção legacy de reasoning efforts
  (`ContextPromptsLegacyReasoningEffort`,
  `ContextPromptsWithLegacyReasoningEfforts`,
  `ContextPromptsWithLegacyReasoningEffortsForPeer`,
  `ContextPromptsTeamReasoningEfforts`) e o attach
  `WithContextPromptCapabilities` (assegura os 8 defs da família,
  anuncia só `reasoning-efforts-v1` com o projetor ligado).
- `go/internal/teamapi/context_prompts_test.go` — testes herméticos:
  mapping do enum, rewrite da árvore (dedupe, campos singulares,
  quirk de reset de chave do TS, não-mutação), gate por peer e matriz
  de anúncio (defs assegurados, anúncio só de reasoning, idempotência).

## Implementado vs. bloqueado

- **Implementado:** `reasoning-efforts-v1` — port fiel de
  `withLegacyReasoningEfforts` (none/minimal→low, ultra→max,
  dedupe de `supportedReasoningEfforts`) + attach gateado. Anúncio
  só com `LegacyReasoningProjector: true` (produtor real = enum
  validado/emittido hoje pelas rotas de agente + projetor aplicado
  nos encode points pelo coordenador).
- **Bloqueado (documentado, não anunciado, sem produtor fabricado):**
  `context-compact-v1`/`context-reset-v1` (exigem sessão ACP viva
  por (agent,thread) + rotação handoff; cliente atual é efêmero por
  turno), `prompt-detail-v1`/`prompt-multi-select-v1` (ACP pending e
  produtor turns não carregam detail/multiSelect; `promptReply`
  single-label), `user-answer-turn-v1` (projetor existe, fan-out não
  fia), `context-usage-v1`/`openbot-credits-events-v1` (sem
  accounting de contexto no driver ACP; anúncio é da lane usage).

## Linhas do coordenador (fiação)

1. `go/internal/daemon/daemon.go`, após o bloco WithUsageExt
   (linhas 607–612 hoje), anunciar reasoning com o projetor ligado
   (só depois da linha 2):
   ```go
   d.logf("daemon: context prompts attached: %v",
       d.router.WithContextPromptCapabilities(teamapi.ContextPromptsDeps{LegacyReasoningProjector: true}))
   ```
2. Encode points por peer (arquivos compartilhados do coordenador —
   glue remoto/teamapi dispatch): aplicar
   `teamapi.ContextPromptsWithLegacyReasoningEffortsForPeer(payload, peer)`
   aos payloads que carregam `reasoningEffort` /
   `defaultReasoningEffort` / `supportedReasoningEfforts` (reads de
   agente, listings de modelo, runtime snapshots), no mesmo ponto
   por-peer de `EmitMapForPeers` (`go/internal/remote/events.go:53`).
   Sem isso, o passo 1 não deve anunciar.
3. `user-answer-turn-v1`: em `go/internal/remote/events.go:23-28`,
   trocar `EmitTurnEvent` para `EmitMapForPeers(ev.Map(),
   turns.PromptsExtProjectTurnEventForPeer)`; em
   `go/internal/daemon/daemon.go` logo após
   `d.router.WithTurnDriver(d.turns)` (linha 522 hoje):
   `d.router.WithPromptsExt(teamapi.PromptsExtDeps{UserAnswerTurnProjector: true})`.
4. Compact/reset (futuro, com sessões long-lived): implementar
   `PromptsExtSessionPort` real e passar
   `ContextOps: teamapi.NewPromptsExtContextOps(port)` no
   `WithConvExt` de `daemon.go:417-422` — esse attach já anuncia as
   duas capabilities; não anunciar por aqui.
5. Prompt detail/multi-select (futuro): parsear detail/multiSelect em
   `acp/pending.go` (`registerPending`/`promptReply` multi-label),
   popular em `internal/turns` (persist de question_prompt) e
   projetar em `WirePendingPrompt` (`pending_inputs.go:294`);
   aplicar `PromptsExtWithPromptProjections*` nos encode points e só
   então anunciar (hoje nenhum attach anuncia essas duas).
6. Context usage/credits (lane usage): fornecer `ContextStatesFunc`
   + `SnapshotBaseFunc` ao `usage.NewEmitter` de `daemon.go:803`
   quando o driver ACP reportar accounting; o anúncio segue na lane
   usage (`WithUsageExt`), não aqui.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/context_prompts_caps.go internal/teamapi/context_prompts_test.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns   # exit 0
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns     # exit 0
GOMAXPROCS=4 go test ./internal/teamapi ./internal/turns -run 'TestContextPrompts' -count=1 -v
# PASS — ok teamapi 0.007s (5 testes, 24 subtestes); turns: no tests to run
```

## Capabilities anunciadas / não

- Anunciada (condicional ao projetor do coordenador):
  `reasoning-efforts-v1` — produtor real (enum completo já validado/
  emitido pelas rotas de agente) + port legacy testado.
- Não anunciadas por esta lane: `context-compact-v1`,
  `context-reset-v1` (sem sessão viva p/ rotacionar),
  `prompt-detail-v1`, `prompt-multi-select-v1` (sem produtor
  detail/multiSelect no ACP/turns), `user-answer-turn-v1` (projetor
  não fiado no fan-out), `context-usage-v1`,
  `openbot-credits-events-v1` (sem accounting/produtor de credits;
  donos são conv2/prompts2/usage).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `context_prompts` (2026-12-09): auditoria do seam ACP para
> context-compact/reset, prompt-detail/multi-select, user-answer-turn,
> reasoning-efforts e context-usage/credits concluída
> (`docs/lanes/context_prompts.md`). Novo
> `teamapi/context_prompts_caps.go`: port puro de
> `withLegacyReasoningEfforts` (none/minimal→low, ultra→max, dedupe)
> + attach `WithContextPromptCapabilities` que anuncia só
> `reasoning-efforts-v1` com o projetor legacy ligado pelo
> coordenador. Compact/reset seguem bloqueados (exigem sessões ACP
> long-lived p/ rotação handoff; adapter `PromptsExtContextOps` já
> existe), prompt-detail/multi-select sem produtor no ACP pending,
> user-answer-turn com projetor pronto mas fan-out não fiado,
> context-usage/credits aguardam accounting do driver. Testes focados
> verdes (`TestContextPrompts*`, build+vet limpos).

## Riscos/divergências honestas

- Hoje o host já emite valores novos do enum (ex.: `ultra`) a peers
  sem a capability — comportamento pré-existente das rotas de agente;
  esta lane entrega o projetor que o corrige, mas o anúncio só deve
  virar com os encode points fiados (passo 2 acima).
- O port assume árvores JSON decodificadas (`map[string]any`/`[]any`),
  como o TS; structs tipadas precisam passar pela serialização do
  encode antes do projetor (mesmo contrato dos demais projetores puros).
- Nenhum arquivo compartilhado foi tocado; gate completo/commit são
  do orquestrador.
