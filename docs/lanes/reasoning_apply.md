---
lane: reasoning_apply
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3dded8affe21UWvNoAeKeFI3
host: pc
updated: 2026-12-09T15:53:13-03:00
---

# Lane reasoning_apply — wrapper ReasoningApply nos encode points (HTTP/eventos)

Objetivo: fechar `reasoning-efforts-v1` aplicando a projeção legacy nos
encode points HTTP/eventos sem editar compartilhados: helper
`ReasoningApply` que envolve `Result.Body` (DispatchQuery) e maps de
evento de agente, com gate por peer, typed-nil e attach
`WithReasoningApply` que só anuncia com o wrapper ligado. Arquivos
novos prefixo `reasoning_apply_` em `go/internal/teamapi/` e
`go/internal/remote/`.

## Marco: início (evidência)

- Ambiente: `nproc=16`; `/sys/class/thermal` existe neste PC genérico
  (falso-positivo conhecido das lanes prompts_final/context_prompts);
  brief declara Host PC → gofmt/build/vet/test focados permitidos.
- Lidos: AGENTS.md; `docs/lanes/prompts_final.md` +
  `docs/lanes/context_prompts.md`; Go existente
  `teamapi/prompts_final_reasoning.go` (helpers any/map/encoded sobre
  o port legacy — **não aplicados** em DispatchQuery/events hoje,
  grep vazio fora de testes), `teamapi/context_prompts_caps.go`
  (port puro + `WithContextPromptCapabilities`, gate
  `LegacyReasoningProjector`),
  `teamapi/teamapi.go:65-105,303-358` (`Result`, `PeerContext`,
  `DispatchQuery` termina em `applyAttachmentFactsEnrichment` +
  `return result`), `remote/events.go:23-53` (`EmitTurnEvent` →
  `EmitMapForPeers(..., FeedbackWireProjectTurnEventForPeer)`;
  assinatura do projector), `daemon/agents_changed_fix.go:92-97`
  (`EmitMap` agents-changed sem projeção), `daemon/daemon.go:787`
  (`LegacyReasoningProjector: false` hoje),
  `teamapi/bridge_binary_facts.go` (precedente: campo do Router +
  helper `applyX` gateado 2xx são one-liners do coordenador; setter
  e helper moram no arquivo novo). Skills golang-how-to,
  golang-testing, golang-safety carregadas.
- Plano: `teamapi/reasoning_apply.go` — tipo `ReasoningApply`
  (valor-zero = desligado) com `ApplyValue`/`ApplyResult`/
  `ProjectEventMap` (assinatura exata de `EmitMapForPeers`),
  gates: desligado → identidade; peer com `reasoning-efforts-v1` →
  identidade; body typed-nil (reflect) → identidade sem panic;
  restante delega a `PromptsFinalReasoningForPeer`/
  `PromptsFinalProjectReasoningMapForPeer` (sem reimplementar o
  port). Attach `WithReasoningApply` guarda o wrapper no Router e
  anuncia só com `Enabled:true`. Helper do Router
  `applyReasoningApply` (snapshot + gate 2xx, espelho de
  `applyAttachmentFactsEnrichment`) p/ a linha do DispatchQuery.
  `remote/reasoning_apply.go` — compositor turn-event (inteiro
  `FeedbackWireProjectTurnEventForPeer` + reasoning) e factory
  genérica p/ outros eventos. Sem produtor fabricado: o produtor é
  o enum completo já emitido pelas rotas de agente
  (`AgentReasoningEfforts`); a lane só aplica a projeção por peer.
- Não toca: `teamapi.go`, `context_prompts_caps.go`, `events.go`,
  `daemon*.go`, `go.mod`, `bun/`, `rust/`.

## Marco: implementação concluída; testes verdes (PC)

Arquivos criados (todos novos, prefixo `reasoning_apply_`):

- `go/internal/teamapi/reasoning_apply.go` — `ReasoningApply`
  (valor-zero = desligado) com `ApplyValue`/`ApplyResult`/
  `ProjectEventMap` (assinatura exata de `EmitMapForPeers`),
  gates desligado → peer capaz → typed-nil (reflect), delegando
  ao helper de prompts_final; `applyReasoningApplyResult`
  (gate 2xx p/ DispatchQuery, espelho de
  `applyAttachmentFactsEnrichment`) e o attach
  `WithReasoningApply` (anuncia só com wrapper ligado).
- `go/internal/teamapi/reasoning_apply_test.go` — hermético.
- `go/internal/remote/reasoning_apply.go` —
  `ReasoningApplyComposeProjector(apply, inner)` (factory:
  drop terminal do inner nunca vaza) e
  `ReasoningApplyProjectTurnEventForPeer` (cadeia feedback-wire +
  reasoning, troca de 1 linha no `EmitTurnEvent`).
- `go/internal/remote/reasoning_apply_test.go` — hermético.

### Decisão honesta vs. plano inicial

O wrapper é **stateless** (`Enabled` é a atestação do chamador,
sem campo no Router): espelha `WithContextPromptCapabilities`
(que este attach complementa) e mantém o pacote compilável e os
testes executáveis **antes** da fiação do coordenador — o campo
no Router (padrão attachmentFacts) exigiria editar `teamapi.go`
para compilar. A linha do DispatchQuery fixa
`NewReasoningApply(true)` via `applyReasoningApplyResult`;
disciplina de mesmo-commit com o flip do anúncio (abaixo).
Alternativa futura registrada, não necessária: campo
`reasoningApply ReasoningApply` no Router (após `teamapi.go:178`)
+ attach guardando estado, se o orquestrador preferir gate por
attach em vez de por call site.

## Implementado vs. bloqueado

| Item | Decisão | Evidência |
|---|---|---|
| Projeção legacy em `Result.Body` | **Pronta** (`ApplyResult` + gate 2xx) | Delega a `PromptsFinalReasoningForPeer` (prompts_final_reasoning.go) sobre o port de context_prompts_caps.go; typed identity p/ peer capaz/sem effort novo/desligado/typed-nil. |
| Projeção em maps de evento | **Pronta** (`ProjectEventMap`, compositor remote) | Assinatura de `EmitMapForPeers` (remote/events.go:53); roster agents-changed e turn events por peer. |
| Anúncio `reasoning-efforts-v1` | **Gateado** em `WithReasoningApply` | Só anuncia com `Enabled:true` (atestação de fiação no mesmo commit); def assegurada sempre. Produtor real pré-existente: enum completo emitido pelas rotas de agente. |
| Fiação nos compartilhados | **Bloqueada p/ o coordenador** (não edito) | Linhas exatas abaixo; daemon hoje: `LegacyReasoningProjector: false` (daemon.go:810), DispatchQuery sem projeção (teamapi.go:356-357), agents-changed via `EmitMap` (agents_changed_fix.go:93). |

Nenhum produtor fabricado: esta lane não emite esforço algum —
aplica por peer o port legacy que as lanes anteriores entregaram
sobre o enum que as rotas de agente já emitem hoje.

## Linhas do coordenador (fiação exata; conferir por snippet)

### A. HTTP — `go/internal/teamapi/teamapi.go:356-357` (DispatchQuery)

```go
result = r.applyAttachmentFactsEnrichment(result)
return result
```
→
```go
result = r.applyAttachmentFactsEnrichment(result)
result = applyReasoningApplyResult(result, peer)
return result
```
(`applyReasoningApplyResult` é package-private no arquivo novo:
gate 2xx + typed-nil + peer capaz; identidade fora disso.)

### B. Eventos

1. `go/internal/remote/events.go:27` (EmitTurnEvent):
   ```go
   g.EmitMapForPeers(ev.Map(), FeedbackWireProjectTurnEventForPeer)
   ```
   →
   ```go
   g.EmitMapForPeers(ev.Map(), ReasoningApplyProjectTurnEventForPeer)
   ```
2. `go/internal/daemon/agents_changed_fix.go:93-96` (roster carrega
   `reasoningEffort`; exige importar teamapi no arquivo):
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
   }, teamapi.NewReasoningApply(true).ProjectEventMap)
   ```

### C. Flip do anúncio — `go/internal/daemon/daemon.go:809-810`

Apenas no mesmo commit de A+B (mínimo A+B1; B2 por completude —
o roster é o payload de agente em evento que existe hoje):

```go
d.router.WithContextPromptCapabilities(teamapi.ContextPromptsDeps{LegacyReasoningProjector: false}))
```
→ `LegacyReasoningProjector: true`, **e** logo após o bloco
(antes/depois do `WithPromptsFinalCapabilities` de 811-815):

```go
d.logf("daemon: reasoning apply attached: %v",
    d.router.WithReasoningApply(teamapi.NewReasoningApply(true)))
```
Os dois attaches anunciam a mesma capability de forma idempotente
(um basta p/ o manifesto; o segundo é a atestação do wrapper).
Não chamar `WithReasoningApply(true)` sem A+B no mesmo commit.

### D. Opcional/defensivo (sem urgência)

REF handlers que bypassam o Router (`remote/rpc.go`): antes do
marshal, `bodyOut = teamapi.NewReasoningApply(true).ApplyValue(bodyOut, peer)`.
Reaplicação sobre body já projetado é identidade.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/reasoning_apply{,_test}.go \
       internal/remote/reasoning_apply{,_test}.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/remote   # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/remote     # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestReasoningApply|TestWithReasoningApply' -count=1 -v
# PASS 6/6: IdentityGates, PeerProjection, ResultTypedNil,
#   DispatchGate, ProjectEventMap, WithReasoningApplyAnnouncesOnlyEnabled
#   ok teamapi 0.018s
GOMAXPROCS=4 go test ./internal/remote -run 'TestReasoningApply' -count=1 -v
# PASS 3/3: ProjectTurnEventForPeerSignature, ProjectTurnEventForPeer,
#   ComposeProjector — ok remote 0.008s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestPromptsFinal|TestContextPrompts' -count=1
# ok (vizinhos sem regressão)
```

Nota de ambiente: a árvore tinha 10 lanes editando em paralelo;
rodadas intermediárias falharam por erros transitórios em arquivos
de OUTRAS lanes (`routines/store.go` unused,
`turns.go:748 flushMemoryChanges undefined`, redeclarações em
`teamapi` de lanes concorrentes). Todas assentaram; as rodadas
finais acima estão verdes. Nenhum compartilhado tocado por esta
lane. Sem `go test ./...`, sem commit/push.

## Capabilities anunciadas / não

- **Anunciadas por esta lane: nenhuma diretamente** (nenhum
  compartilhado editado; daemon intacto).
  `WithReasoningApply` anuncia `reasoning-efforts-v1` somente com
  wrapper ligado (passo C, mesmo commit de A+B) — produtor (enum
  das rotas de agente) + projeção + testes herméticos entregues.
- `LegacyReasoningProjector: false` → `true` é a linha C do
  coordenador; até lá a capability segue não anunciada no daemon.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `reasoning_apply` (2026-12-09): wrapper `ReasoningApply`
> aplicável nos encode points de `reasoning-efforts-v1`
> (`docs/lanes/reasoning_apply.md`). Novo
> `teamapi/reasoning_apply.go`: `ApplyResult`/`ApplyValue`/
> `ProjectEventMap` (assinatura de `EmitMapForPeers`) sobre os
> helpers de prompts_final e o port legacy de context_prompts,
> com gates em um lugar só — wrapper desligado (valor-zero),
> peer com a capability, e body typed-nil (reflect) são
> identidade; gate 2xx p/ o DispatchQuery
> (`applyReasoningApplyResult`, espelho de
> `applyAttachmentFactsEnrichment`); attach `WithReasoningApply`
> anuncia só com o wrapper ligado. Novo
> `remote/reasoning_apply.go`: compositor turn-event
> (feedback-wire + reasoning, drop terminal preservado) e
> factory genérica de projetores. Fiação do coordenador em 3
> blocos no relatório (DispatchQuery, EmitTurnEvent +
> agents-changed, flip `LegacyReasoningProjector` + attach no
> mesmo commit). Testes herméticos verdes: 6 teamapi + 3 remote,
> build/vet focados ok. Nenhum produtor fabricado; enum completo
> já emitido pelas rotas de agente.

## Riscos/divergências honestas

1. **Wrapper stateless**: `Enabled:true` no call site do
   DispatchQuery é atestação por disciplina de commit, não por
   estado do Router — se o coordenador landar A sem C, o host
   projeta sem anunciar (wire-safe: peers capazes veem o enum
   novo, os demais o legacy que já entendem; o anúncio é a
   direção perigosa e esta fica p/ C). Alternativa com campo no
   Router registrada acima, se preferida.
2. **Round-trip JSON**: quando o rewrite legacy dispara num body
   tipado, o resultado é a árvore decodificada (float64) — mesmo
   custo do port do Bun; identidade preservada quando peer capaz,
   sem effort novo, desligado ou typed-nil. O gate 2xx no
   DispatchQuery central amplia a superfície a todos os bodies de
   sucesso com effort novo — é o ponto; gate completo do
   orquestrador nesses payloads.
3. **Turn events hoje não carregam effort**: o passo B1 é
   completude/futuro; o encode point de evento com produtor real
   hoje é o roster agents-changed (B2).
4. **Peer sem capabilities (ex.: socket local) recebe legacy**:
   mesma semântica de `PromptsFinalReasoningForPeer` (só a
   capability reivindicada libera o enum novo); enum legacy é
   subconjunto válido p/ qualquer decodificador antigo.
5. Linhas do coordenador conferidas contra o working tree atual
   (daemon.go já estava na faixa 805-815 por edições de outras
   lanes; âncoras por snippet). Nenhum commit/push feito.
