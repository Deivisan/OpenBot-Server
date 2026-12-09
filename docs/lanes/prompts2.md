---
lane: prompts2
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
updated: 2026-12-09T17:00:00-03:00
---

# Lane prompts2 — context compact/reset, prompt detail/multi-select, user-answer-turn

Objetivo: decidir com evidência do pin `5221b9a222` se o ACP Go expõe
compactação de sessão (adaptador `ConvExtContextOps` com busy-store/refusals
do Bun), ligar ou documentar detail/multiSelect, e emitir/anunciar
`user-answer-turn-v1` a partir do `turn-completed` do driver Go.

## Marco: início (evidência coletada antes de codar)

- Lidos: `docs/lanes/conv2.md`, `docs/lanes/agents2.md`,
  `go/internal/teamapi/conv_ext.go` (seam `ConvExtContextOps` L177-182,
  rotas compact/clear com busy-check `ConvExtThreadBusy` e refusals
  `ErrConvExtWaitCompact`/`ErrConvExtCompactUnavail`/
  `ErrConvExtWaitClearContext`), `agent_ext.go`, `acp/{client,pending,
  settings}.go`, `turns/turns.go` (`Event.Map` carrega `origin` em
  turn-started/turn-completed e `answersUser:true` só no turn-completed,
  L181-188; `finishTurn` emite ambos). Skills: golang-how-to,
  golang-testing, golang-error-handling, golang-context.
- Fork Bun (pin): contracts `prompt-detail-v1.ts` (81 linhas),
  `prompt-multi-select-v1.ts` (138), `user-answer-turn-v1.ts` (36),
  `context-compact-v1.ts`, `context-reset-v1.ts`; rotas
  `route-context-compact.ts`/`route-context-reset.ts` (409 em
  `ContextCompactRefusedError`/`ContextResetBusyError`);
  `agent-service.ts:5647-5693` (`compactAgentContext`/`compactTaskContext`:
  busy → `waitBeforeCompactContext`; sem sessão ou `reserve()` falso →
  `compactContextUnavailable`; depois `#compaction.request`);
  `agent/context-compaction.ts:603-688` (request: modo `handoff` →
  `#rotate`; `request` → `thread/compact/start`).
- **Descoberta central:** o flavor opencode do Bun é
  `contextCompaction: "handoff"` (`acp-flavor-opencode.ts:383`) — compactar
  = `rotateProviderSession` (thread-lifecycle.ts:1632): aposentar a sessão
  de provider e abrir uma nova sobre o cliente ACP long-lived + store
  `activeProviderSession`. NÃO é um método ACP (`session/compact` é o
  protocolo do muse-client, outro provider). O cliente ACP Go não tem
  método de compactação (só `Request` genérico + `ResetSession` local) e
  os turns Go usam cliente ACP efêmero por turno (`Shutdown` no fim do
  turno, `turns.go` runTurn defer) — não há sessão de provider long-lived
  para rotacionar/compactar. `projection_provider_sessions` existe no
  schema compartilhado mas o Go só a limpa em delete; nunca lê/escreve a
  sessão ativa de turno.
- **prompt-detail/multiSelect:** nascem na tool `ask_user`
  (`openbot-tools.ts:752,768`) e em elicitations MCP, normalizados em
  `agent/prompts.ts:148-218` (`promptQuestions`, `detail` ≤2000,
  `multiSelect:true`), carregados em `questionPrompt` das mensagens e em
  `pendingPrompts` do runtime-snapshot (`compactRuntimeQuestion`,
  runtime-snapshot.ts:25-41). No Go: `acp.PendingRequest` não parseia
  questions/detail/multiSelect (pending.go:233-249 só toolCall+options);
  `WirePendingPrompt` grava `multiSelect:false` e omite `detail`
  (pending_inputs.go:272-299); `ConversationMessage` não tem campo
  `questionPrompt` (store.go:261-269). Projeções puras de conv2 prontas.
- **user-answer-turn:** Bun marca no turn-lifecycle
  (`#answersUser`, turn-lifecycle.ts:1085-1092, aplicado em 3936-3952:
  completed + 1º delivery de agente + sem teammate aguardando + reply
  encadeando a pedido do usuário) e o team-api-server substitui o evento
  por peer capaz (team-api-server.ts:2394-2406, shape exato sem `botId`).
  No Go o *carrier* existe (`Event.AnswersUser`/`Origin`, `Map()`), mas
  nenhum caminho de produção seta `AnswersUser:true` (só testes) — a
  maquinaria de teammate/mailbox que computa `#answersUser` não existe.
  O fan-out por peer existe: `remote.Glue.EmitMapForPeers`.
- Plano: (1) adaptador `ConvExtContextOps` atrás de porta ACP estreita +
  busy/reserve store com refusals do Bun — SEM port real não há ops (nil),
  logo compact/reset NÃO anunciam (bloqueio documentado); (2) projetor
  combinado detail+multiSelect por peer reutilizando os helpers de
  conv_ext — sem produtor ACP, NÃO anuncia; (3) emissor/seam
  `user-answer-turn-completed` em `turns/prompts_ext.go` (projetor
  `EmitMapForPeers`) + anúncio gated em `WithPromptsExt` quando o
  coordenador ligar o projetor no fan-out.

## Marco: arquivos escritos (gofmt ok; sem build/teste, por regra da lane)

- `go/internal/teamapi/prompts_ext.go` — adaptador
  `PromptsExtContextOps` (implementa `ConvExtContextOps`) sobre a porta
  `PromptsExtSessionPort`, reserve store por (agent, thread) com os
  refusals do Bun (`ErrConvExtCompactUnavail` =
  compactContextUnavailable, `ErrConvExtWaitClearContext` =
  waitBeforeClearContext; sentinel `ErrPromptsExtSessionUnavailable`),
  projetor combinado detail+multiSelect por peer
  (`PromptsExtWithPromptProjections{,Tree}ForPeer`, reutiliza os helpers
  puros de conv_ext), `PromptsExtPeerHasCapability` e o attach gated
  `WithPromptsExt` (anuncia só user-answer-turn com o projetor ligado).
- `go/internal/turns/prompts_ext.go` — emissor do evento dedicado:
  `PromptsExtUserAnswerTurnMap(Event)` (shape exato do Bun, sem botId) e
  `PromptsExtProjectTurnEventForPeer(payload, peer)` (assinatura exata
  do `remote.Glue.EmitMapForPeers`; gate via
  `teamapi.ConvExtShouldEmitUserAnswerTurn`, sem duplicar a regra).
- `go/internal/teamapi/prompts_ext_test.go` e
  `go/internal/turns/prompts_ext_test.go` — herméticos (fakes em
  memória, canais, zero rede/store/cliente ACP).
- Nenhum arquivo existente foi editado.

## Implementado vs. adiado (evidência do pin)

| Capability | Decisão | Evidência |
|---|---|---|
| `context-compact-v1` | **NÃO anunciada**; adaptador+seam prontos | Bun opencode = `handoff`: compactar é rotacionar a sessão de provider (`rotateProviderSession`, thread-lifecycle.ts:1632) sobre cliente long-lived + `activeProviderSession`. Go: cliente ACP efêmero por turno (Shutdown ao fim), sem método compact no `acp.Client`, sem store de sessão ativa lida/escrita pelo turno. `session/compact` é protocolo do muse, não ACP. |
| `context-reset-v1` | **NÃO anunciada** (mesmo adapter) | Reset de verdade exigiria sessão long-lived para dropar; hoje cada turno já nasce em sessão nova efêmera. O marker de reset do store já é do conv2; falta o fim de contexto no provider. |
| `prompt-detail-v1` | **NÃO anunciada**; projetor pronto | Produtor Bun = tool `ask_user`/elicitation (`openbot-tools.ts:752`, `prompts.ts:148-218`). Go: `acp.PendingRequest` não carrega detail; `WirePendingPrompt` o omite; `ConversationMessage` sem `questionPrompt`. |
| `prompt-multi-select-v1` | **NÃO anunciada**; projetor pronto | Idem (`multiSelect` nasce em `prompts.ts:168,215`); `WirePendingPrompt` grava `multiSelect:false` fixo. |
| `user-answer-turn-v1` | **Anunciável com o wiring do coordenador** (gate no attach) | Carrier real no driver (`Event.AnswersUser`+`Origin` no `turn-completed`, turns.go:181-188,703-722) + emissor por peer entregue nesta lane. O cálculo `#answersUser` (Bun turn-lifecycle.ts:1085) segue sem produtor — só afeta a frequência do evento dedicado, nunca peer sem a capability. |

Adaptador de contexto (o que o port precisa entregar quando existir):
`CompactSession` = compactação/rotação REAL da sessão viva de
(agent, thread); `ResetSession` = drop/rotação (shape do
`acp.Client.ResetSession`), sessão ausente = nil. O busy (turno ativo/
fila) já é checado pelas rotas do conv2 (`ConvExtThreadBusy`) antes do
seam; o store desta lane cobre a metade que é do Bun
`ContextCompaction.reserve` manual: um hold por (agent, thread) —
segundo compact = `compactContextUnavailable` (409), clear durante o
hold = `waitBeforeClearContext` (409), hold liberado ao fim da chamada
ao port.

## Coordinator wiring (linhas exatas)

Tudo em `go/internal/daemon/daemon.go`. Dois blocos, no mesmo commit
(o anúncio só é verdade com os dois):

1. **Attach** — âncora atual (leitura desta lane, linhas 370-380):
   ```go
   d.router.WithConversationUnreadFrom(d.sqlStore)
   // Conversation extensions (lane conv2): file search, history extent
   // ...
   attachedConvExt := d.router.WithConvExt(d.sqlStore, teamapi.ConvExtDeps{
       Channels: channelStore,
       OnChannelChanged: func(id string, rev int64) {
           d.emitChannelsChanged(id, rev)
       },
   })
   ```
   Antes do `WithConvExt`, inserir:
   ```go
   // Prompt/context extensions (lane prompts2): user-answer-turn
   // fan-out (item 2 abaixo). ContextPort stays nil until a real
   // provider-session port exists — compact/reset unannounced.
   attachedPromptsExt := d.router.WithPromptsExt(teamapi.PromptsExtDeps{
       UserAnswerTurnProjector: true,
   })
   d.logf("daemon: prompts ext attached: %v", attachedPromptsExt.Announced)
   var promptsContextOps teamapi.ConvExtContextOps
   if attachedPromptsExt.ContextOps != nil {
       promptsContextOps = attachedPromptsExt.ContextOps
   }
   ```
   e no deps do `WithConvExt` somar a linha `ContextOps: promptsContextOps,`
   (hoje nil → rotas honestas 400, como já está).
   **Armadilha typed-nil (importante):** NUNCA passar
   `attachedPromptsExt.ContextOps` (um `*PromptsExtContextOps` nil)
   direto para o campo interface `ConvExtContextOps` — interface com
   ponteiro nil tipado é `!= nil` em Go e ligaria o anúncio de
   compact/reset sem produtor. O bloco `if` acima é obrigatório; os
   métodos do adapter são nil-safe por defesa extra, mas o anúncio
   nasceria errado.
2. **Fan-out por peer** — âncora atual (linhas 464-476), o closure
   `Emit:` do `turns.New`. Antes:
   ```go
   			if d.remoteGlue != nil {
   				d.remoteGlue.EmitTurnEvent(ev)
   				return
   			}
   ```
   Depois:
   ```go
   			if d.remoteGlue != nil {
   				if ev.Type == "turn-completed" && !ev.Quiet {
   					d.remoteGlue.EmitMapForPeers(ev.Map(), turns.PromptsExtProjectTurnEventForPeer)
   					return
   				}
   				d.remoteGlue.EmitTurnEvent(ev)
   				return
   			}
   ```
   `EmitMapForPeers` já projeta por peer autenticado com as
   capabilities declaradas (remote/events.go:53), preserva sequência/
   canal; eventos não-turn-completed e quiet seguem o caminho atual.
   Sem o item 1 (`UserAnswerTurnProjector: true`), o item 2 sozinho
   também é correto (peer capaz recebe o evento dedicado), mas a
   capability não anuncia — os dois andam juntos.

3. **Compact/reset (futuro, sem código agora):** quando a lane de
   sessões ACP long-lived implementar `PromptsExtSessionPort`, basta
   `ContextPort: <port real>` no deps do item 1: o adapter passa a
   existir, o `if` do typed-nil o entrega ao `WithConvExt`, e
   compact/reset anunciam com produtor. Nada mais muda.
4. **Prompt detail/multi-select (futuro, sem código agora):** quando
   `acp.PendingRequest`/tool `ask_user` carregar detail/multiSelect e
   `WirePendingPrompt`/`ConversationMessage` projetarem
   `questionPrompt`, aplicar `PromptsExtWithPromptProjectionsForPeer`
   (rotas/listas/eventos já codificados) nos encode points (pending
   list, prompt event, conversation page, channel read, agent-task
   read/events) e inverter o gate do anúncio em `WithPromptsExt`.
   Erros do projetor (flag inválida) no fan-out devem derrubar só o
   evento daquele peer (precedente: catch do team-api-server.ts:2389).

## Testes escritos (não executados — regra write-only)

- `TestPromptsExtContextOpsRequiresPort` — sem port: construtor nil;
  ops nil responde refusals 409 sem tocar nada.
- `TestPromptsExtContextOpsCompactRefusals` — agent/task/channel
  chegam ao port; thread vazia = unavailable sem chamar o port;
  sentinel → `ErrConvExtCompactUnavail`; erro genérico embrulhado
  (`errors.Is`) e hold liberado para a tentativa seguinte.
- `TestPromptsExtContextOpsReserveHold` — compact bloqueado no port:
  segundo compact no mesmo (agent, thread) = unavailable sem chamar o
  port; clear durante o hold = `ErrConvExtWaitClearContext`; outra
  thread é outro hold; após liberar, volta a funcionar.
- `TestPromptsExtContextOpsClear` — reset ok; sentinel = nil (sessão
  já limpa); erro genérico embrulhado.
- `TestPromptsExtPromptProjectionsForPeer` — matriz de capabilities
  (ambas/detail/multi/nenhuma; nenhuma = byte-idêntico sem parse);
  flag inválida só erra para peer capaz; payload malformado idem.
- `TestPromptsExtPromptProjectionsTreeForPeer` — árvore projetada com
  ambas; árvore do chamador nunca mutada; peer sem capability intacto.
- `TestPromptsExtAnnounceMatrix` — sem deps nada anuncia e ops é nil;
  com projetor anuncia só `user-answer-turn-v1` (+ idempotência);
  com port, `WithPromptsExt` não anuncia contexto mas o ops passado
  ao `WithConvExt` anuncia compact/reset; `Validate()` ok nos casos.
- `TestPromptsExtUserAnswerTurnMap` — shape exato do Bun (5 chaves);
  quiet/não-marcado/tipo errado/campos faltantes = false.
- `TestPromptsExtProjectTurnEventForPeer` — peer capaz recebe o
  evento dedicado do `Event.Map()` real; sem capability mantém
  `turn-completed`+`answersUser`+`origin`; quiet e outros tipos
  intactos; identidade malformada intacta; nil intacto.
- `TestPromptsExtCapabilityConstant` — constante = `user-answer-turn-v1`
  = `teamapi.ConvExtUserAnswerTurnCapability`.

## Rascunho de entrada para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Lane prompts2: context ops adapter, prompt projections, user-answer emitter
>
> - `context-compact-v1`/`context-reset-v1`: evidência do pin — o Bun
>   opencode compacta por **rotação** (`handoff` →
>   `rotateProviderSession`), não por método ACP; o Go não tem sessão
>   de provider long-lived nem método de compactação. Entregue o
>   adaptador `PromptsExtContextOps` (reserve store + refusals
>   `waitBeforeCompactContext`/`compactContextUnavailable` do Bun)
>   atrás da porta `PromptsExtSessionPort`; **não anunciado** — sem
>   port real o construtor devolve nil e as rotas seguem no 400
>   honesto do conv2. Ativação: lane de sessões long-lived implementar
>   o port (compactação/rotação real).
> - `prompt-detail-v1`/`prompt-multi-select-v1`: produtor Bun é a tool
>   `ask_user`/elicitations; `acp.PendingRequest`, `WirePendingPrompt`
>   e `ConversationMessage` não carregam detail/multiSelect/questionPrompt.
>   Entregue o projetor combinado por peer
>   (`PromptsExtWithPromptProjectionsForPeer`) sobre os helpers puros
>   do conv2; **não anunciadas** até o produtor ACP existir.
> - `user-answer-turn-v1`: emissor por peer em
>   `turns.PromptsExtProjectTurnEventForPeer` (gate do Bun:
>   turn-completed + answersUser + !quiet + capability; shape exato
>   sem botId), reutilizando o carrier que o driver já emite.
>   `WithPromptsExt` anuncia **somente** com o projetor ligado no
>   fan-out do daemon (wiring de 2 blocos em
>   `docs/lanes/prompts2.md`, incl. a armadilha typed-nil no
>   `ContextOps`).
> - Testes herméticos em `teamapi/prompts_ext_test.go` e
>   `turns/prompts_ext_test.go` (não executados nesta lane).
>   `gofmt -w` aplicado nos 4 arquivos; nenhum arquivo existente editado.

## Riscos/divergências honestas

1. **Anúncio de user-answer-turn sob julgamento estrito:** o carrier
   (driver emite `answersUser`/`origin`) e o emissor são reais, mas
   nenhum caminho de produção seta `AnswersUser:true` — a maquinaria
   de teammate deliveries que computa `#answersUser` no Bun não
   existe no Go. Na prática o evento dedicado nunca dispara até lá;
   peer capaz recebe o `turn-completed` comum (comportamento atual).
   Se o orquestrador preferir a leitura estrita da regra
   "rota+produtor", o gate já é uma linha: não passar
   `UserAnswerTurnProjector: true` até o marking existir.
2. **Typed-nil no seam:** ver wiring item 1 — passar o
   `*PromptsExtContextOps` nil direto para a interface anunciaria
   compact/reset sem produtor. O snippet do coordenador usa o `if`;
   os métodos também são nil-safe, mas isso não salva o anúncio.
3. **Reserve store em memória:** paridade com o Bun (holds são
   transientes de processo); restart perde holds em voo — o port, ao
   voltar, re-reserva. Nada persistido (correto: `compacting` do Bun
   também é só memória).
4. **Splitter do projetor em árvore:** faz round-trip JSON (cópia
   protetora, porque o helper de detail muta in-place) — valores fora
   do universo JSON e precisão de inteiros grandes deveriam usar a
   variante em string codificada, preferível nos caminhos de wire.
5. **Compact de canal:** o hold é por (agent, thread) do membro — um
   compact de canal e um de agente concorrendo pela mesma sessão se
   bloqueiam (paridade com o reserve por sessão do Bun); o
   `channelID` entra no seam mas não no escopo do hold.
6. **Port síncrono:** `CompactSession` bloqueia até a compactação/
   rotação terminar ou ser aceita; um port futuro de rotação rápida
   deve resolver no start (o Bun resolve no `thread/compact/start` e
   acompanha o fim pelo ciclo de vida do turno de compactação).
7. Não compilei nem rodei testes/vet (regra da lane): conferi
   manualmente assinaturas usadas (`ConvExtWithPromptQuestion-
   Details`, `ConvExtWithEventPromptMultiSelect`,
   `ConvExtAddPromptQuestionDetails`,
   `ConvExtShouldEmitUserAnswerTurn`, `EmitMapForPeers`,
   `NewRouter`/`sqlStoreFixture`/`Capabilities`/`Validate`),
   colisões de nome nos dois pacotes e a armadilha de atribuição
   multi-valor no teste. Erros residuais são do merge do orquestrador.

## Marcos

- 2026-12-09T16:00:00-03:00 — início: docs/skills/Go/Bun lidos, evidência do pin registrada.
- 2026-12-09 — `teamapi/prompts_ext.go` + `turns/prompts_ext.go` criados.
- 2026-12-09 — `teamapi/prompts_ext_test.go` + `turns/prompts_ext_test.go` criados; `gofmt -w` nos 4 arquivos; relatório fechado.
