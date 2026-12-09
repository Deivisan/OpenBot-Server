---
lane: uiblock_apply
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3dc8863ffenMalOA7UZZenRF
host: pc
updated: 2026-12-09T15:55:59-03:00
---

# Lane uiblock_apply — relatório

## Início (2026-12-09)
- Worktree PC `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`, nproc 16 (brief declara PC; `/sys/class/thermal` existe neste desktop — prevalece o brief, como nas lanes uiblock_wire/bridge).
- Objetivo: aplicar F0–F7 de `docs/lanes/uiblock_final.md` para anunciar as 5 facets ui-block. Exceção autorizada: editar só `go/internal/daemon/daemon.go`, `go/internal/turns/turns.go`, `thread_files.go`, `welcome_naming.go`, `go/internal/teamapi/pending_inputs.go`, `go/internal/mcp/mcp.go`. NÃO editar `uiblock_*.go`/`uiblocks*.go` nem outros.
- Lidos: AGENTS.md (via contexto), `docs/lanes/uiblock_final.md` (F0–F7), `uiblock_wire.md`, `uiblock_bridge.md`, `turns/uiblock_final_wiring.go`, `teamapi/uiblock_final_respond.go`, `mcp/uiblock_final_token.go`. Skills: golang-how-to, golang-context, golang-concurrency, golang-testing.
- Estado ao iniciar: worktree compartilhado já tem edições não-commitadas de outras lanes em `daemon.go`/`turns.go`/`pending_inputs.go`/`admin.go`/`events.go` — preservar integralmente; âncoras conferidas por snippet.
- Próximo: conferir âncoras F0–F7 atuais e aplicar.

## Entrega (F0–F7 aplicados, âncoras re-conferidas por snippet)
- F0 `daemon.go` struct: campo `uiBlockWiring *turns.UiBlockFinalWiring` após `mcpBridge` (:118).
- F1 `daemon.go` (:676): `NewPersistentUiBlockProducer(...)` substituído por `turns.NewUiBlockFinalWiring(UiBlockFinalWiringDeps{Driver: d.turns, Store: d.sqlStore, VaultProvider: func() *vault.Vault { return d.vault }, Logf: d.logf})` (K8 tardio). Comentário antigo "facets stay unannounced" atualizado.
- F2 `daemon.go` logo após `WithUiBlocksExt`: `d.logf("daemon: ui-block final attached: %v", d.uiBlockWiring.Attach(d.router, d.mcpBridge))`. Bloco `AttachMCPIdentityHook` (:~752) mantido.
- F3 `turns.go:570` (beginTurn), `thread_files.go:342` (beginThreadFilesReplyTurn), `welcome_naming.go:301` (beginWelcomeTurn): bloco `applyMCPIdentity` substituído por `ApplyUiBlockFinalIdentity(client, agentID, threadID, turnID)` com o mesmo wrap de `cancel`. `welcome_naming.go:665` (title-ask, `defer revoke()`) intocado — conferido por grep.
- F4 `turns.go` topo de `RespondToPrompt` (:1951): `if handled, err := d.RespondUiBlockFinalPrompt(id, answers); handled { return err }`.
- F5 `teamapi/pending_inputs.go` `respondPrompt` antes de `s.src.RespondToPrompt`: bloco `UiBlockFinalRespondPrompt(ctx, s.src, req, requestID, answers)` com mapa via helper (403/400/409), `s.resolved(...)` e retorno 204.
- F6 `mcp/mcp.go:99` `Listen`: `s.identityHandler()` → `s.UiBlockFinalHandler()` (token por-turno no ctx).
- F7 `daemon.go` `Close()`: `if d.uiBlockWiring != nil { d.uiBlockWiring.Close() }` antes do bloco `if d.mcpBridge != nil {`.
- Novo teste: `go/internal/daemon/uiblock_apply_test.go` — `TestUiBlockApplyAnnouncesFiveFacets`: `New()` em `t.TempDir()`, exige wiring não-nulo + `Ready()`, `Announced()` == 5 facets na ordem, `Router().Capabilities()` contém as 5 e `Validate()` passa. (Fecha o risco registrado na lane final: "não há um único teste com Router real + wiring final juntos".)

## Testes executados (PC, GOMAXPROCS=4, em go/)
- `gofmt -w` nos 6 arquivos + teste novo; `gofmt -l` limpo.
- `go build ./internal/daemon ./internal/turns ./internal/teamapi ./internal/mcp` OK; `go vet` mesmos pacotes OK.
- `go test ./internal/turns -run TestUiBlock -count=1` → ok (57 testes). `./internal/teamapi -run TestUiBlock` → ok (8). `./internal/mcp -run TestUiBlock` → ok (11).
- `go test ./internal/daemon -run 'TestUiBlockApplyAnnouncesFiveFacets|TestNewWiresProducers' -count=1 -v` → PASS; log do daemon: `ui-block final attached: [ui-block-vault-v1 ui-block-health-v1 ui-block-location-v1 ui-block-auto-answer-v1 ui-block-preview-edit-v1]`.
- Regressão de pacote inteiro: `daemon` ok, `turns` ok (1.183s), `teamapi` ok (4.655s), `mcp` ok.
- Intercorrência de worktree compartilhado (não desta lane): durante a sessão, WIPs de lanes paralelas (`teamapi/mcp_signin_oauth.go` untracked às 15:50, depois `daemon/agents_changed_fix.go`) quebraram builds transitoriamente; a lane aguardou a convergência e re-rodou tudo verde. Nenhum arquivo dessas lanes foi tocado aqui.

## Anunciadas?
**SIM — 5/5 pelo host real**: `ui-block-vault-v1`, `ui-block-health-v1`, `ui-block-location-v1`, `ui-block-auto-answer-v1`, `ui-block-preview-edit-v1`, via `Attach` no `New()` do daemon, provado por `TestUiBlockApplyAnnouncesFiveFacets` (Router real + wiring final) e pelo `Validate()` do guard.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- `uiblock_apply`: F0–F7 da lane `uiblock_final` aplicados nos 6 arquivos autorizados (campo+construtor `NewUiBlockFinalWiring` com vault provider tardio K8+`Attach` no daemon, `Close` F7, `ApplyUiBlockFinalIdentity` nos 3 `begin*`, ponte `RespondUiBlockFinalPrompt` em `RespondToPrompt`, `UiBlockFinalRespondPrompt` em `pending_inputs`, `UiBlockFinalHandler` no `Listen` do MCP) — as 5 facets ui-block **anunciadas pelo host real** (log `ui-block final attached: [...]`, teste daemon hermético novo `TestUiBlockApplyAnnouncesFiveFacets` verde; `TestUiBlock` focados e pacotes daemon/turns/teamapi/mcp inteiros verdes, build+vet ok).

## Riscos/divergências honestas
- `acknowledge_request` segue recusando por falta do seam `PlanCard` no producer (registrado nas lanes wire/final; fora do escopo: não editei `uiblock_*.go`). A tool existe mas nunca persiste card — recusa honesta, sem hang.
- Se o bridge já estiver em `Listen` antes do F2 (ex.: `Servers()` durante o startup), `RegisterTools` recusa e o `Attach` anuncia nada (log `attached: []`, nunca anúncio falso) — comportamento por design da lane wire; hoje a ordem do `New` registra antes de qualquer turno.
- Worktree compartilhado segue com edições não-commitadas de outras lanes nos mesmos arquivos (`daemon.go`/`turns.go`/`pending_inputs.go`); esta lane preservou-as (diff conferido por hunk: só F0–F7 + comentário). O orquestrador deve commitar com a régua completa.
