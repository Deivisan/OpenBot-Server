---
lane: uiblock_final
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3e8ebe5ffeQm4hUg73Ioeaya
host: pc
updated: 2026-12-09T15:43:26-03:00
---

# Lane uiblock_final — relatório

## Objetivo
Fechar as 5 facets ui-block ligando `uiblock_wire`/`uiblock_bridge` ao daemon sem editar compartilhados: helper `UiBlockFinalWiring` (monta hold/registry/consumers/tools, aplica binding token/agent nos pontos de turno, responde A/B, expõe `Attach`/`Close`). Só arquivos novos `uiblock_final_*`; nada de `uiblock_*.go`/`turns.go`/`pending_inputs.go`/`daemon*.go`/`go.mod` editado nesta lane.

## Arquivos criados
- `go/internal/turns/uiblock_final_wiring.go` — `NewUiBlockFinalWiring(deps)`: delega a construção ao `NewUiBlockDaemonWiring` da lane wire (hold, registry, consumers A/B via fanout hold+ACP, producer facetado com persist+freeze) e troca as tools por Surface **token-aware** (`UiBlockFinalSurfaceHookForTool`: ctx-binding → token → agent único fail-closed). Vault saver dinâmico K8 (`VaultProvider` resolvido na hora da resposta → `NewVaultUiBlockASaver`; precedência saver explícito > provider > vault estático; sem fonte = nil honesto). `Attach(router, bridge)` com gate completo (`Ready()` nomeia cada peça faltante: hold aberto, consumers A/B, producer, registry+slot final instalados no driver, registro 6/6 sem `request_api_key`) anunciando via `mcp.WithUiBlockCapabilities` só então; idempotente/retryable. `Close()` via inner (B.Close → RevokeAll → Hold.Close → detach). Binding: `BindTurn`/`BindToken`/`RevokeToken`, `Driver.ApplyUiBlockFinalBinding` (fallback pro wrapper wire) e **`Driver.ApplyUiBlockFinalIdentity(client, agent, thread, turn)`** (K7: minta o token via `ServersForAgent`, `BindToken`+`BindAgent`, revoke combinado idempotente; sem bridge no Attach cai pro hook plain + agent-only; binding inválido = só identity, pro title-ask). Resposta: `RespondLegacy`/`RespondWithInfo` no wiring + `Driver.RespondUiBlockFinalPrompt` (alvo K4).
- `go/internal/mcp/uiblock_final_token.go` — ctx do token por-turno (`WithUiBlockToken`/`UiBlockTokenFromContext`, chave não-exportada, token nunca logado) + `(*Server).UiBlockFinalHandler()`: superset do identity handler injetando agent **e** token resolvidos do registry host-side; todo o resto delega intocado (401/404/405 idênticos).
- `go/internal/teamapi/uiblock_final_respond.go` — `UiBlockFinalRespondPrompt(ctx, src, req, requestID, answers)`: chunk K5 p/ o `respondPrompt` (assert `UiBlockPromptBridge`, responder de `UiBlockBridgeResponderForRequest`, mapa 403 forbidden/400 invalid/409 conflict; handled=false preserva o caminho ACP byte a byte).
- `go/internal/turns/uiblock_final_test.go` — 9 testes herméticos (construção/Ready/Attach, gates, bind turn/token/ambíguo, ApplyIdentity com bridge real em loopback, fluxo B token-aware com ambiguidade agent-only→recusa, fluxo A via legado, danger 403 fail-closed, vault dinâmico com vault real em `t.TempDir()`, Close).
- `go/internal/teamapi/uiblock_final_respond_test.go` — assert/derivaçao de responder (member vs owner) + tabela 403/400/409 + passthrough.
- `go/internal/mcp/uiblock_final_token_test.go` — plumbing do ctx + handler final (token emitido injeta agent+token; shared token anônimo; forged 401; spoof de header ignorado).

## Implementado vs. pendente/bloqueado
- **Implementado e testado**: montagem completa (hold/registry/A/B/producer/6 tools), binding agent+token (incl. desambiguação de 2 turnos do mesmo agente pelo token), resposta A (legado local-privilegiado pré-existente) e B (info privilegiada; legado fail-closed 403 em danger), vault saver tardio (K8), gate de anúncio, `Close`.
- **Pendente do coordenador** (nenhum arquivo compartilhado tocado aqui): F0–F7 abaixo. Sem elas o daemon nunca chama `Attach` (grep vazio conferido) — comportamento idêntico ao atual.
- **Bloqueado fora do escopo**: `acknowledge_request` segue recusando por falta do seam `PlanCard` no producer (registrado na lane wire; recusa honesta, sem hang). Sem essa seam a tool existe mas nunca persiste card.

## Linhas do coordenador (âncoras re-conferidas 2026-12-09T15:43; daemon.go/pending_inputs.go foram editados por outras lanes durante a sessão — conferir por snippet)
F0. Struct `Daemon` (daemon.go:118, após `mcpBridge *mcp.Server`):
```go
	// uiBlockWiring is the final ui-block bridge (hold +
	// binding registry + consumers A/B + facet producer).
	uiBlockWiring *turns.UiBlockFinalWiring
```
F1. daemon.go:675 — SUBSTITUIR `d.turns.NewPersistentUiBlockProducer(...)` por:
```go
	d.uiBlockWiring = turns.NewUiBlockFinalWiring(turns.UiBlockFinalWiringDeps{
		Driver: d.turns,
		Store:  d.sqlStore,
		// K8: d.vault é atribuído tarde (daemon.go:1018); o
		// provider resolve o vault na hora da resposta.
		VaultProvider: func() *vault.Vault { return d.vault },
		Logf:          d.logf,
	})
```
Manter o `WithUiBlocksExt` seguinte (:676-677) como está.
F2. daemon.go, logo APÓS o bloco `WithUiBlocksExt` (:677):
```go
	d.logf("daemon: ui-block final attached: %v",
		d.uiBlockWiring.Attach(d.router, d.mcpBridge))
```
Manter o bloco `AttachMCPIdentityHook` (:750-752) como está (title-ask + fallback). **Não** chamar o `Attach` do wiring interno (`*UiBlockWiring`) — só o final registra/anuncia. Se `d.mcpBridge` for nil, o Attach anuncia nada (facets dark, honesto).
F3. turns.go:570, thread_files.go:342, welcome_naming.go:301 — SUBSTITUIR o bloco `applyMCPIdentity` existente por:
```go
	if revoke := d.ApplyUiBlockFinalIdentity(client, agentID, threadID, turnID); revoke != nil {
		turnCancel := cancel
		cancel = func() { turnCancel(); revoke() }
	}
```
(Todos têm agentID/threadID/turnID e `cancel` em escopo.) welcome_naming.go:665 (title ask) **não** trocar: sem thread/turn, mantém `applyMCPIdentity`.
F4. turns.go:1951, topo de `RespondToPrompt`:
```go
	if handled, err := d.RespondUiBlockFinalPrompt(id, answers); handled {
		return err
	}
```
F5. teamapi/pending_inputs.go `respondPrompt` (:417), ANTES de `s.src.RespondToPrompt(requestID, answers)` (:439):
```go
	if handled, result, berr := UiBlockFinalRespondPrompt(ctx, s.src, req, requestID, answers); handled {
		if berr != nil {
			return Result{}, berr
		}
		s.resolved("prompt", requestID, agentID)
		return result, nil
	}
```
F6. mcp/mcp.go:99 (`Listen`): `_ = http.Serve(ln, s.identityHandler())` → `_ = http.Serve(ln, s.UiBlockFinalHandler())`. Sem esta linha o ctx do token vem vazio e a Surface cai no agent-keyed único (fallback honesto, ambíguo recusa); com ela, o token desambigua turns concorrentes.
F7. daemon.go `Close()` (:1097), antes do bloco `if d.mcpBridge != nil {`:
```go
		if d.uiBlockWiring != nil {
			d.uiBlockWiring.Close()
		}
```
Ordem no mesmo commit: F0+F1+F2+F3+F4+F5+F7 (+F6 p/ token-keyed completo).

## Testes executados (PC, GOMAXPROCS=4, em go/)
- `gofmt -w` nos 6 arquivos (limpo); `go build ./internal/turns ./internal/teamapi ./internal/mcp` OK **sem overlay**; `go vet` mesmos pacotes OK.
- `go test ./internal/turns -run TestUiBlockFinal -count=1` → ok (9/9). `-race` → ok 1.040s.
- `go test ./internal/teamapi -run TestUiBlockFinal -count=1` → ok (3 testes + 4 subcasos).
- `go test ./internal/mcp -run TestUiBlock -count=1` → ok (novos + regressão do transport).
- Regressão de pacote: turns inteiro ok (1.084s), mcp inteiro ok; teamapi inteiro **FAIL só em `TestFeedbackFinalMediaAttachAnnouncement`** (lane feedback_final paralela, arquivo alheio em voo no worktree compartilhado — nada de uiblock). Durante a sessão, arquivos in-flight de lanes `_final` paralelas quebraram o build algumas vezes; a verificação final acima foi rodada **sem overlay**, após convergirem, com build/vet/test verdes nos meus arquivos.
- Cobertura-chave: fluxo B token→Surface→persist thread1→pending→resposta privilegiada→tool devolve preview editado+freeze, com agent-only recusando por ambíguo antes; fluxo A `request_location`→resposta legada→tool devolve coordenadas; danger legado 403 com pending preservado; vault: provider nil→erro honesto, depois vault real→item salvo com ID conferido no state.

## Anunciadas?
**NÃO — 0 das 5 pelo host.** O gate está implementado e provado (fake announcer recebe as 5 só com binding armado+hold+consumers+registro 6/6; `*teamapi.Router` satisfaz o announcer por prova compile-time da lane wire), mas o daemon não chama `Attach` até o coordenador aplicar F0–F7. Anunciar antes disso = cards cujas respostas não chegam ao agente. `ui-blocks-v1`/`agent-task-ui-blocks-v1` intocados (DONE anterior).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- `uiblock_final`: fiação final das 5 facets ui-block entregue em arquivos novos — `UiBlockFinalWiring` sobre o builder da lane wire (hold/registry/A/B/producer/6 tools token-aware), binding por-turno token+agent (`ApplyUiBlockFinalIdentity`, K7), vault saver tardio via provider (K8), ponte de resposta A/B legada+com-info (K4/K5 helpers) e handler MCP com token no ctx; 14 testes herméticos verdes (build/vet/test/-race focados sem overlay; únicos FAILs do pacote teamapi são de lanes paralelas em voo). **Nenhuma facet anunciada ainda**: falta o coordenador aplicar F0–F7 (linhas exatas em docs/lanes/uiblock_final.md); com elas, o gate anuncia vault/health/location/auto-answer/preview-edit juntas.

## Riscos/divergências honestas
- Sem F6, turnos concorrentes do mesmo agente recusam cards MCP-originados (ambíguo) — honesto, mas o coordenador deve aplicar F6 junto; com F6, o token desambigua.
- `Attach` com bridge já em `Listen` (factory de turno rodou antes, ex.: via `Servers()` do startup) registra 0 tools e anuncia nada — sintoma visível no log `attached: []`, nunca anúncio falso; re-chamar `Attach` tardiamente **não** ajuda (a recusa é do bridge, por design da lane wire).
- Cadeia de anúncio provada por peças (Router real na lane bridge, fake announcer aqui, prova compile-time da interface); não há um único teste com Router real + wiring final juntos — o gate completo do orquestrador deve conferir `Caps` após F1/F2.
- `UiBlockFinalHandler` duplica a lógica do identity handler num arquivo novo (sem editar compartilhado): se uma lane futura mudar `serveWithAgentIdentity`, as duas cópias divergem — o coordenador pode, ao aplicar F6, preferir mover a injeção do token para dentro do handler original e aposentar esta cópia.
- Worktree compartilhado: outras lanes editaram daemon.go/pending_inputs.go e publicaram arquivos durante a sessão; âncoras F0–F7 re-conferidas por snippet ao fim, mas devem ser re-conferidas antes de aplicar. `d.sqlStore` satisfaz `turns.UiBlockDaemonStore` (mesma premissa da lane wire).
