---
lane: uiblock_transport
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da40f54efffef2m9CeaHBXy6DL
host: pc
updated: 2026-12-09T14:58:55-03:00
---

# Lane uiblock_transport — relatório

## Início (2026-12-09T14:53-03:00)
- Worktree PC `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go` @221cf93, nproc 16.
- Objetivo: transporte do hold UI-block no MCP bridge (tool call ACP/MCP segura até resposta do app), timeout/cancelamento, mapeamento 409/400/403, interface injetável, attach `WithUiBlockCapabilities` anunciando as 5 facets só com transporte+consumers ligados. Apenas arquivos novos `go/internal/mcp/uiblock_transport_*.go`.
- Skills carregadas: golang-how-to, golang-context, golang-concurrency, golang-testing.
- Próximo: ler inventário §ui-blocks, contratos fork 0850, Bun MCP hold, Go turns/uiblocks* + mcp/* + acp/acp.go.

## Leitura/design (marco 1)
- Inventário §532-537: 5 facets MISSING (announced=no Go route; producer = ACP tool-call), `ui-blocks-v1` DONE.
- Consumidores prontos: turns.UiBlockAFacetConsumer (vault/health/location A; Responder `RespondTool(id, UiBlockAToolResult)` sem ctx/erro) e turns.UiBlockAnswerConsumer (auto-answer/preview-edit B; transport `Answer(ctx,id,answers,preview) error` + `Expire` opcional). Nenhum dos dois ligado no daemon hoje (grep vazio); `respondUiBlockAFacetPrompt` existe mas não inserido em RespondToPrompt.
- Ciclo de import: teamapi importa mcp (agent_tables_writer_mcp.go) ⇒ mcp NÃO pode importar turns/teamapi. Transporte em mcp usa só tipos stdlib: implementa estruturalmente o transport do B (Answer/Expire); para o A expõe `DeliverToolResult(id, UiBlockToolResult{Success,Text})` campo-a-campo idêntico a turns.UiBlockAToolResult (conversível; adapter de 1 linha é linha do coordenador).
- Bun (5221b9a): MCP bridge -> tool-router segura tool call (ask_ui etc via surfaceUiBlock, sem responder); respondToPrompt entrega depois; USER_ANSWER_LIMIT_MS=10min detach; sem progressToken LOCAL_MCP_UNEXTENDED_DETACH_MS=45s; route-agents: Inactive->409, Forbidden->403, invalid->400 (genérico).
- Bloqueio estrutural p/ anunciar já: bridge Go só carrega agentID no ctx (mcp_identity.go), sem thread/turn; tools do bridge congeladas em mcp.New (daemon.go:250) antes do producer (534). Sem binding thread/turn a derivação persiste sem thread (sink descarta). Logo: seam entregue, gate implementado+testado, ZERO facets anunciadas pelo host até fiação do coordenador.
- Desenho: UiBlockTransportHold (Register/Wait/Call, Answer, Expire, DeliverToolResult, Cancel/CancelAll/Close, Timeout opt, single-waiter), Fanout (ACP vs MCP origins), UiBlockStatusMapping (409/400/403, sentinelas do consumidor registradas pelo coordenador), Tool factory p/ bridge tools (Surface hook antes de bloquear), WithUiBlockCapabilities(announcer, hold, wiring{A,B}) anunciando por grupo só com hold+consumer.

## Entrega (arquivos)
- `go/internal/mcp/uiblock_transport.go` — hold: registro por requestID, Wait/Call single-waiter com entrega bufferizada (responde antes do Wait não se perde; Wait coleta 1x via conjunto settled), Answer/Expire (interface do consumer B, só tipos stdlib), DeliverToolResult (payload A campo-idêntico a turns.UiBlockAToolResult), Cancel/CancelAll/Close, Timeout opcional distinto de cancelamento do chamador, sentinelas, UiBlockTransportFanout (origens ACP/MCP), UiBlockStatusMapping 409/400/403 (+Wrap/*UiBlockTransportError), consts das 5 facets + WithUiBlockCapabilities(announcer, hold, wiring) anunciando vault/health/location só com consumer A e auto-answer/preview-edit só com consumer B (nunca com hold nil/fechado ou announcer nil).
- `go/internal/mcp/uiblock_transport_tool.go` — Tool do bridge: Register → Surface (hook do coordenador: derivar+persistir+registrar consumers) → Wait → valor ao agente (A: Text verbatim como RawMessage quando JSON; B: {requestId,success,answers,preview?}; skip: status closed; expiry: status expired). Assertions compile-time das interfaces.
- `go/internal/mcp/uiblock_transport_test.go` — package mcp_test (externo p/ poder importar turns sem ciclo): 8 testes herméticos (sem rede/disco; ServeHTTP via httptest recorder in-process).

## Testes executados (PC, GOMAXPROCS=4, em go/)
- `go build ./internal/mcp ./internal/turns` → rc 0. `go vet ./internal/mcp ./internal/turns` → rc 0.
- `go test ./internal/mcp ./internal/turns -run TestUiBlockTransport -count=1` → ok mcp 0.033s; turns [no tests to run].
- `go test ./internal/mcp -count=1` (pacote inteiro, regressão) → ok 0.037s. `-race` nos TestUiBlockTransport → ok 1.058s.
- Cobertura: guards do hold (id vazio/duplicado/desconhecido, cópia de answers/preview, 2ª entrega), B real ponta-a-ponta (ask_ui+preview edit via Tool→producer→consumerB→hold; Expire do B libera waiter), A real ponta-a-ponta (request_location via adapter de 1 linha do coordenador, payload shared com coordenadas), timeout do hold vs cancelamento de ctx vs CancelAll, mapeamento com erros REAIS do consumer B (NotPending→409, InvalidAnswer→400, Forbidden→403 perigo não-privilegiado, Claimed→409) + sentinelas do transporte, fanout (1ª origem recusa/2ª entrega; Expire fallback skip), gate de capabilities (nil/closed/sem-consumers → nada; A-only/B-only/ambos; ordem; pin de drift mcp==teamapi), ServeHTTP tools/call JSON-RPC completo.

## Anunciadas?
**NÃO — 0 das 5 anunciadas pelo host.** O gate `WithUiBlockCapabilities` está implementado e testado, mas nenhum chamador existe no daemon (fiação é do coordenador, abaixo) e *teamapi.Router não implementa UiBlockCapabilityAnnouncer hoje. Bloqueios estruturais p/ ligar já: (1) ctx do bridge carrega só agentID (mcp_identity.go) — sem threadID/turnID a derivação MCP perde o persist ("persist without thread"); (2) tools do bridge congelam em mcp.New antes de o producer existir; (3) a ponte B em RespondToPrompt precisa de responder-info (peer/privilege) que a assinatura atual não carrega. Anunciar agora = app renderiza forms cujas respostas não chegam ao agente (mesma regra do header de uiblocks_ext.go). `ui-blocks-v1`/`agent-task-ui-blocks-v1` seguem como estavam (DONE anterior, intocado).

## Linhas do coordenador (âncoras por snippet; daemon.go mudou durante a lane — linhas são de hoje)
C1. NOVO `go/internal/teamapi/uiblocks_transport_attach.go`:
```go
func (r *Router) AnnounceUiBlockCapabilities(names []string) {
	r.mu.Lock(); defer r.mu.Unlock()
	refs := []RouteRef{{Method: "POST", Path: AgentTasksReadRoute}}
	allowed := map[string]bool{UiBlockVaultCapability: true, UiBlockHealthCapability: true, UiBlockLocationCapability: true, UiBlockAutoAnswerCapability: true, UiBlockPreviewEditCapability: true}
	for _, name := range names { if allowed[name] { r.ensureCapabilityDefLocked(name, refs); r.setAnnouncedLocked(name) } }
}
```
C2. `go/internal/turns/uiblocks_ext.go`, após uiBlockPersistSink (~:233): exportar wrapper `func (d *Driver) UiBlockPersistSink(store UiBlockStore, opts UiBlockPersistOptions) UiBlockSink { return d.uiBlockPersistSink(store, opts) }` (p/ o Next encadear persist+B).
C3. `go/internal/daemon/daemon.go`, antes de `d.mcpBridge = mcp.New("openbot", cfg.Version, mcpTools, d.logf)` (:271): criar `uiBlockHold := mcp.NewUiBlockTransportHold(...)`; declarar `var uiBlockProducer *turns.UiBlockProducer`; anexar tools via `uiBlockHold.Tool(mcp.UiBlockTransportToolDef{Name: "ask_ui", Surface: ...})` para ask_ui/acknowledge_request/request_location/read_health/write_health/request_vault_item (NÃO request_api_key: facets apiKey recusadas por A e B). Surface: `producer.ObserveToolCall(ctx, mcp.AgentIDFromContext(ctx), threadID, turnID, turns.ToolCallObservation{ToolCallID: requestID, Name: toolName, RawInput: args})` — **threadID/turnID não existem no ctx hoje (bloqueio C3b)**: estender IdentityRegistry (token→agent+thread+turn, via TurnMCPIdentityHook/turns) antes de registrar/anunciar.
C4. `daemon.go` substituindo `d.turns.NewPersistentUiBlockProducer(d.sqlStore, turns.UiBlockProducerOptions{}, turns.UiBlockPersistOptions{Logf: d.logf})` (:558): montar responder A (`turns.UiBlockAResponderFunc` → `uiBlockHold.DeliverToolResult(id, mcp.UiBlockToolResult(r))`), consumerB (`turns.NewUiBlockAnswerConsumer{Transport: uiBlockHold /* ou Fanout hold+adapter ACP — ver riscos */, Store: d.sqlStore, Logf: d.logf}`), facetOpts A com `Next: turns.ChainUiBlockSinks(d.turns.UiBlockPersistSink(...), consumerB.Sink())`, VaultSaver via closure sobre d.vault (instantiate `turns.NewVaultUiBlockASaver(d.vault)` na chamada; nil-safe), e `consumerA, producer := d.turns.NewUiBlockAFacetProducer(d.sqlStore, facetOpts, turns.UiBlockProducerOptions{}, turns.UiBlockPersistOptions{Logf: d.logf})`; atribuir producer à var do C3.
C5. `daemon.go` após `d.router.WithUiBlocksExt(...)` (:560): `d.logf("daemon: ui-block facets attached: %v", mcp.WithUiBlockCapabilities(d.router, uiBlockHold, mcp.UiBlockTransportWiring{ConsumerA: consumerA != nil, ConsumerB: consumerB != nil}))`.
C6. `go/internal/turns/turns.go:1929` topo de RespondToPrompt: inserir `if handled, err := d.respondUiBlockAFacetPrompt(id, answers); handled { return err }` (ponte A já existe em uiblock_a_facets.go:2354). Ponte B (C6b, desenho do coordenador): estado+attach do consumerB espelhando AttachUiBlockAFacetConsumer + derivar Privileged/Peer do Request no teamapi (pending_inputs.go respondPrompt hoje só mapa ErrUnknownHeld→409; aplicar UiBlockStatusMapping{...sentinelas turns...}.Status/Wrap ali).
C7. `daemon.go` junto a `d.mcpBridge.Close()` (:879): `uiBlockHold.Close()` antes.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- `uiblock_transport`: transporte do hold UI-block no MCP bridge entregue (hold single-waiter com timeout/cancel, entrega bufferizada, fanout ACP/MCP, mapeamento 409/400/403, Tool factory com Surface hook, gate WithUiBlockCapabilities) + 8 testes herméticos com consumers A/B reais (build/vet/test/-race focados verdes). **Nenhuma das 5 facets anunciada**: falta o binding thread/turn no bridge (C3b) e a ponte B com responder-info (C6b) — linhas exatas em docs/lanes/uiblock_transport.md.

## Riscos/divergências honestas
- Transporte=B-interface satisfeita estruturalmente; A exige adapter de 1 linha do coordenador (ciclo teamapi→mcp impede mcp importar turns) — provado compilando/rodando no teste.
- Ligar consumerB.Transport=hold direto faz cards de origem ACP (observados via tool_call, sem waiter MCP) falharem a entrega (claim liberado, card segue pending p/ retry) — coordenador deve usar Fanout com adapter ACP ou separar origens por producer. Não anunciar antes disso.
- Sem progressToken o bridge Go não reproduz o detach de 45s do Bun; Timeout do hold é opt-in (default = ctx do HTTP). Detach de 10min é dos consumers (A já arma), não do transporte.
- Entradas settled nunca coletadas acumulam até CancelAll/Close (misuso: Register sem Wait) — documentado; ids são únicos por call na prática.
- Linhas do daemon.go fora de sincronia (outras lanes editaram o arquivo); âncoras são por snippet.
