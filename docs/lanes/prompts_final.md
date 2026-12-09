---
lane: prompts_final
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3e8ebc7ffeBD7xB0nyckNyCx
host: pc
updated: 2026-12-09T15:40:17-03:00
---

# Lane prompts_final — prompt-detail/multi-select parse + reasoning legacy nos encode points

Objetivo: fechar `prompt-detail-v1`, `prompt-multi-select-v1` e
`reasoning-efforts-v1` implementando o parse de detail/multiSelect no
ACP/pending e a projeção legacy de reasoning aplicável nos encode
points, sem editar compartilhados. Arquivos novos com prefixo
`prompts_final_` em `go/internal/acp/` e `go/internal/teamapi/`.

## Marco: início (evidência)

- Ambiente: `nproc=16`, worktree PC do brief (`/sys/class/thermal`
  existe neste PC genérico, como na lane context_prompts; brief declara
  Host PC → build/test focados).
- Lidos: AGENTS.md, `docs/lanes/prompts2.md`, `docs/lanes/context_prompts.md`,
  inventário (§527-530: os três MISSING), contratos do pin `5221b9a`
  (`prompt-detail-v1.ts`, `prompt-multi-select-v1.ts`,
  `reasoning-efforts-v1.ts`), Bun `agent/prompts.ts`
  (`promptQuestions:153-170`, `promptQuestionDetail:148-151`,
  `elicitationFieldQuestions:192-219`, `isElicitationMultiSelect:98-100`,
  `elicitationChoices:85-96`) e `openbot-tools.ts:742-774` (ask_user:
  detail ≤2000, multiSelect boolean), Go `acp/pending.go`
  (registerPending parseia só toolCall+options; RawInput guardado como
  `any`), `teamapi/prompts_ext.go` (projetor combinado por peer pronto,
  não anunciado), `teamapi/context_prompts_caps.go` (projetor legacy de
  reasoning pronto sobre árvores; attach gateado, daemon com
  `LegacyReasoningProjector: false`), `teamapi/pending_inputs.go`
  (`WirePendingPrompt` força multiSelect:false, omite detail),
  `teamapi/conv_ext.go:1665-2180` (transformers puros detail/multi).
  Skills: golang-how-to, golang-testing, golang-safety carregadas.
- Furos que esta lane fecha:
  1. **Parse**: nenhum código Go derivava detail/multiSelect do ACP —
     mas `PendingRequest.RawInput` já carrega o `rawInput` do
     toolCall. Parser novo no pacote `acp` (método sobre
     `*PendingRequest` + parse de params `session/request_permission`)
     deriva as perguntas nos shapes do Bun: ask_user
     (`{questions:[...]}`), registro único de pergunta e schema de
     elicitation (`requestedSchema.properties`). Sem produtor
     fabricado: sem campo no rawInput, nada é inventado.
  2. **Wire pending**: `WirePendingPrompt` (compartilhado, intocado)
     segue stripped; helper novo em `teamapi` aplica detail/multiSelect
     parseados por peer sobre o wire fresco + projector factory com a
     assinatura de `EmitMapForPeers` + source builder para os
     projetores existentes (prompts_ext/conv_ext).
  3. **Reasoning nos encode points**: o projetor legacy existente só
     enxerga árvores decodificadas (`map[string]any`/`[]any`); bodies
     tipados (structs de agente/modelo) passavam intactos. Helpers
     novos: valor `any` (round-trip JSON só quando há effort novo —
     identidade preservada p/ peer capaz e p/ payload sem effort novo),
     projector `map` p/ `EmitMapForPeers` e forma encoded-string
     (byte-idêntico quando nada muda).
- Não muda: `prompts_ext.go`, `context_prompts_caps.go`, `acp.go`,
  `pending.go`, `pending_inputs.go`, `daemon*.go`, `go.mod`.
  Anúncio de reasoning segue no attach existente
  (`WithContextPromptCapabilities`, flag do coordenador); o attach
  novo (`WithPromptsFinalCapabilities`) anuncia detail/multi só com
  os flags de fiação do coordenador ligados.

## Marco: implementação concluída; testes em execução

Arquivos criados (todos novos, prefixo `prompts_final_`):

- `go/internal/acp/prompts_final_pending.go` — parser
  detail/multiSelect (ask_user, registro único, elicitation) +
  `(*PendingRequest).PromptsFinalQuestions/Primary` sobre o RawInput
  já guardado; limites INPUT_LIMITS (pergunta 2000/header 120/
  label 120/descrição 2000 UTF-16), detail com trim+slice como o Bun.
- `go/internal/acp/prompts_final_pending_test.go` — hermético.
- `go/internal/teamapi/prompts_final_pending.go` —
  `PromptsFinalWirePendingPromptForPeer` (list route),
  `PromptsFinalProjectPendingPromptEventForPeer(hold)` (factory p/
  EmitMapForPeers), `PromptsFinalPromptSource` (fonte p/ os
  projetores de prompts_ext/conv_ext) e o attach
  `WithPromptsFinalCapabilities` (anuncia só com flags).
- `go/internal/teamapi/prompts_final_pending_test.go` — hermético.
- `go/internal/teamapi/prompts_final_reasoning.go` — helpers de
  encode point sobre o projetor legacy de context_prompts_caps
  (any/map/encoded).
- `go/internal/teamapi/prompts_final_reasoning_test.go` — hermético.

## Implementado vs. bloqueado

| Capability | Decisão | Evidência |
|---|---|---|
| `prompt-detail-v1` | **Parse+wire prontos; anúncio gateado** no attach novo | Produtor Bun: ask_user `detail` (openbot-tools.ts:752) normalizado em `promptQuestionDetail` (prompts.ts:148-151) e elicitation (212). Agora `acp.PromptsFinalParseQuestions/ParsePendingParams` derivam detail do `toolCall.rawInput` já guardado em `PendingRequest.RawInput` (pending.go:305) e `teamapi.PromptsFinal{WirePendingPromptForPeer,ProjectPendingPromptEventForPeer,PromptSource}` projetam por peer. Sem shape no rawInput → wire stripped, nada fabricado. |
| `prompt-multi-select-v1` | **Parse+wire prontos; anúncio gateado** | Idem: `multiSelect === true` (ask_user, prompts.ts:168) e array+choices em elicitation (`isElicitationMultiSelect:98-100`). Divergência honesta: a resposta ACP segue single-select (`promptReply`, pending.go:185-212, intocado) — ver Riscos. |
| `reasoning-efforts-v1` | **Helper de encode point pronto**, sobre o port legacy existente | `context_prompts_caps.go` projeta só árvores; bodies tipados passavam. `PromptsFinalReasoningForPeer/ProjectReasoningMapForPeer/WithLegacyReasoningEffortsEncoded` aplicam em struct/slice/map/string com identidade garantida quando peer capaz ou sem effort novo. Anúncio segue no attach existente (`LegacyReasoningProjector`). |

Bloqueado/fora de alcance (não anunciado, sem produtor fabricado):
superfície conversation/`questionPrompt` persistida — o produtor de
fallback do turns (`UiBlockFallbackQuestions`) nunca seta
Detail/MultiSelect e a tool `ask_user` não existe na bridge MCP do
Go; quando existirem, as perguntas persistidas alimentam os
projetores puros existentes (conv_ext/prompts2) sem trabalho novo.

## Linhas do coordenador (fiação exata)

### A. Prompt detail/multi — superfícies pending (mesmo commit)

1. `go/internal/teamapi/pending_inputs.go:362` (listPrompts):

   ```go
   prompts = append(prompts, WirePendingPrompt(hold))
   ```
   →
   ```go
   prompts = append(prompts, PromptsFinalWirePendingPromptForPeer(hold, req.Peer))
   ```

2. `go/internal/daemon/events.go:122-127` (emitPendingInput) — hoje:

   ```go
   ev := teamapi.WirePendingPrompt(req)
   ev["type"] = "prompt"
   if d.remoteGlue != nil {
       d.remoteGlue.EmitMap(ev)
   ```
   trocar só a linha do `EmitMap` por:
   ```go
   d.remoteGlue.EmitMapForPeers(ev, teamapi.PromptsFinalProjectPendingPromptEventForPeer(req))
   ```
   (`EmitMapForPeers` já existe: remote/events.go:53; faz o
   round-trip JSON por peer que o projector espera.)

3. Attach — `go/internal/daemon/daemon.go`, logo após o bloco
   context-prompts (linhas 767-772 hoje; atenção: outra lane mexeu
   neste arquivo durante esta sessão, conferir a âncora pelo
   snippet, não só pelo número):

   ```go
   d.logf("daemon: context prompts attached: %v",
       d.router.WithContextPromptCapabilities(teamapi.ContextPromptsDeps{LegacyReasoningProjector: false}))
   ```
   inserir depois:
   ```go
   d.logf("daemon: prompts final attached: %v",
       d.router.WithPromptsFinalCapabilities(teamapi.PromptsFinalDeps{DetailProjector: true, MultiSelectProjector: true}))
   ```
   Só junto com A1+A2 no mesmo commit.

### B. Reasoning — encode points

1. `go/internal/teamapi/teamapi.go:356-357` (DispatchQuery, caminho
   de sucesso de TODAS as rotas do Router — cobre bodies tipados de
   agente/modelo/settings):
   ```go
   result = r.applyAttachmentFactsEnrichment(result)
   return result
   ```
   →
   ```go
   result = r.applyAttachmentFactsEnrichment(result)
   if result.Body != nil && result.Status >= 200 && result.Status < 300 {
       result.Body = PromptsFinalReasoningForPeer(result.Body, peer)
   }
   return result
   ```
2. `go/internal/daemon/agents_changed_fix.go:92-97` (snapshot
   `agents-changed` via EmitMap p/ todos os peers — o roster carrega
   `reasoningEffort`):
   ```go
   d.remoteGlue.EmitMap(map[string]any{
       "type":   "agents-changed",
       "agents": agents,
   })
   ```
   →
   ```go
   d.remoteGlue.EmitMapForPeers(map[string]any{
       "type":   "agents-changed",
       "agents": agents,
   }, teamapi.PromptsFinalProjectReasoningMapForPeer)
   ```
3. `go/internal/remote/feedback_wire_quiet.go:56` (cadeia dos turn
   events; completude, turn events hoje não carregam effort):
   ```go
   return turns.PromptsExtProjectTurnEventForPeer(projected, peer)
   ```
   →
   ```go
   return teamapi.PromptsFinalProjectReasoningMapForPeer(turns.PromptsExtProjectTurnEventForPeer(projected, peer), peer)
   ```
   (nil-safe: o projector devolve nil p/ payload nil.)
4. Opcional/defensivo — `go/internal/remote/rpc.go:95,99` (bodies de
   handlers REF que bypassam o Router): extrair
   `peer := g.peerContext(peerID, req)` antes do `g.dispatch(...)`
   (hoje inline no arg) e, antes do `json.Marshal(bodyOut)`, somar
   `bodyOut = teamapi.PromptsFinalReasoningForPeer(bodyOut, peer)`.
   Reaplicação sobre body já projetado é identidade (efforts legacy
   não são “new-form”), seguro nos dois caminhos.

### C. Flip dos anúncios (depois de A/B, mesmo commit)

- `go/internal/daemon/daemon.go:772`: `LegacyReasoningProjector: false`
  → `true` (só com B1+B2 no mínimo; B3/B4 por completude).
- A3 acima liga prompt-detail/multi.

### D. Futuro (sem código agora)

- Conversation/`questionPrompt`: quando turns/MCP produzirem
  perguntas com detail/multiSelect (hoje `UiBlockFallbackQuestions`
  nunca os seta), aplicar `PromptsExtWithPromptProjectionsForPeer`
  (prompts2, já pronto) nas leituras — `PromptsFinalPromptSource`
  mostra o shape de fonte p/ pending.
- Resposta multi-label no ACP (`promptReply`): só se o protocolo
  modelar múltiplas seleções; hoje o reply é single `optionId`.
- Sync transport (`syncChanged`/`EmitSyncMap`): nenhum produtor da
  collection `agents.v1` foi encontrado por grep nesta lane; se o
  coordenador confirmar frames com payload de agente, aplicar
  `PromptsFinalProjectReasoningMapForPeer` na montagem dos frames.

## Testes executados (PC, focados + pacotes)

```sh
cd go
gofmt -w internal/acp/prompts_final_pending{,_test}.go \
       internal/teamapi/prompts_final_{pending,reasoning}{,_test}.go
GOMAXPROCS=4 go build ./internal/acp ./internal/turns ./internal/teamapi  # ok
GOMAXPROCS=4 go vet ./internal/acp ./internal/turns ./internal/teamapi    # ok
GOMAXPROCS=4 go test ./internal/acp -run 'TestPromptsFinal' -count=1 -v
# PASS ok acp 0.004s (7 testes)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestPromptsFinal' -count=1 -v
# PASS ok teamapi 0.009s (6 testes, matrizes por peer detail/multi/reasoning,
#   fonte→projetores existentes, typed bodies, encoded byte-idêntico)
GOMAXPROCS=4 go test ./internal/acp ./internal/teamapi -count=1
# PASS ok acp 0.383s / ok teamapi 4.158s (pacotes inteiros, sem regressão)
```

Nota de ambiente: uma rodada intermediária falhou o build do pacote
teamapi por erro em arquivo de OUTRA lane concorrente
(`agent_admin_final_producers.go`, campo/método `registry`); a lane
dona corrigiu em seguida e a rodada final acima está verde. Nenhum
arquivo compartilhado foi tocado por esta lane (`git status`:
`daemon.go` modificado é de outra lane).

## Capabilities anunciadas / não

- **Anunciadas por esta lane: nenhuma diretamente** (nenhum arquivo
  compartilhado tocado; o daemon não foi alterado).
  `WithPromptsFinalCapabilities` anuncia `prompt-detail-v1` /
  `prompt-multi-select-v1` somente com os flags do coordenador
  (passo A3, após A1+A2) — produtor (parser sobre RawInput real) +
  projetores + testes herméticos entregues.
- `reasoning-efforts-v1`: anúncio segue no attach existente
  (`WithContextPromptCapabilities`); flip `false→true` é a linha C
  após B1+B2. O helper novo é o que faltava p/ aplicar nos encode
  points tipados.
- Não anunciadas aqui (donos intactos): context-compact/reset,
  user-answer-turn (já anunciado via prompts2 no daemon),
  context-usage/credits.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `prompts_final` (2026-12-09): parse de detail/multiSelect no
> ACP/pending + projeção legacy de reasoning aplicável nos encode
> points (`docs/lanes/prompts_final.md`). Novo
> `acp/prompts_final_pending.go`: parser das perguntas do Bun
> (ask_user `{questions}`, registro único, elicitation
> `requestedSchema`) sobre o `toolCall.rawInput` que
> `PendingRequest` já guarda — detail com trim/slice 2000 UTF-16,
> multiSelect só `=== true` (ask_user) ou array+choices
> (elicitation); sem shape no rawInput, nada é fabricado. Novos
> `teamapi/prompts_final_pending.go` (wire pending por peer,
> projector do prompt event p/ `EmitMapForPeers`, source p/ os
> projetores de conv2/prompts2, attach
> `WithPromptsFinalCapabilities` gateado) e
> `teamapi/prompts_final_reasoning.go` (helper de encode point que
> estende o port legacy de `context_prompts_caps.go` a bodies
> tipados, com identidade p/ peer capaz/sem effort novo). Fiação do
> coordenador em 3 blocos no relatório (pending list+event,
> DispatchQuery+agents-changed, flips `LegacyReasoningProjector`/
> attach). Testes herméticos verdes: focados `TestPromptsFinal*` +
> pacotes acp/teamapi inteiros.

## Riscos/divergências honestas

1. **Resposta multi-seletiva no ACP**: o wire agora pode carregar
   `multiSelect:true` (+detail) do provider p/ peers capazes, mas
   `promptReply` (pending.go, compartilhado) responde com a PRIMEIRA
   label apenas — a semântica multi-answer do Bun (valores em array
   de elicitation) não tem modelo no reply ACP single-`optionId`.
   Se o orquestrador ler “produtor completo” estritamente, segure o
   flag `MultiSelectProjector` (o attach separa os dois).
2. **Elicitation**: (a) a peça de detail “hidden options” usa i18n
   do Bun — não sintetizada (só a peça message do 1º campo);
   (b) a ordem dos campos vira sorted-key (o `RawInput` já chega
   como `map` Go decodificado pelo registerPending; o Bun preserva
   a ordem do documento) — afeta só qual campo é o “index 0” do
   detail. Ambas documentadas no header do parser.
3. **Round-trip JSON do helper de reasoning**: quando dispara o
   rewrite legacy num body tipado, o resultado é a árvore decodificada
   (números viram float64) — mesmo custo do port do Bun
   (`JSON.parse/stringify`). Mitigação: só dispara com effort novo
   presente; peer capaz/sem effort novo mantém identidade tipada.
   Aplicar no DispatchQuery central (passo B1) amplia a superfície
   desse custo a todos os bodies com effort novo — é o ponto,
   mas o orquestrador deve rodar o gate completo nesses payloads.
4. **Sync transport**: frames de collections (`syncChanged`) não
   foram auditados — nenhum produtor de `agents.v1` achado por
   grep; se existirem frames com agente, são um encode point de
   reasoning ainda aberto (passo D).
5. **Superfície conversation**: perguntas persistidas
   (`questionPrompt` via ui-blocks) seguem sem detail/multiSelect —
   produtor turns/MCP não os emite (ver Bloqueado). Os dois campos
   só fluem hoje via pending ACP parseado.
6. Linhas do coordenador conferidas contra o working tree atual;
   `daemon.go` estava sendo editado por lane concorrente (linhas
   642/772 conferidas por snippet). Nenhum commit/push feito.
