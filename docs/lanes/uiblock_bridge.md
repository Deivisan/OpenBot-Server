---
lane: uiblock_bridge
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da4022c74ffensVWpbqXhmS1G7
host: pc
updated: 2026-12-09T15:40:00-03:00
---

# Lane uiblock_bridge — relatório

## Início (2026-12-09T15:08-03:00)
- Worktree PC `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`, nproc 16 (brief declara host PC; `/sys/class/thermal` existe neste desktop — prevalece o brief).
- Objetivo: fechar a fiação das 5 facets ui-block deixada bloqueada em C1–C7 (`docs/lanes/uiblock_transport.md`): `AnnounceUiBlockCapabilities` em teamapi, wrapper `UiBlockPersistSink` em turns, adapters de identidade thread/turn, desenho/teste da ponte A/B (`RespondToPrompt`) — só arquivos novos `uiblock_bridge_*` em `go/internal/teamapi/` e/ou `go/internal/turns/`. Não editar `uiblocks*.go`, `uiblock_a/b_*`, `mcp/uiblock_transport*`, `turns.go`, `daemon*.go`, `go.mod`.
- Skills: golang-how-to, golang-context, golang-concurrency, golang-testing.
- Próximo: contratos fork `ui-block-*-v1.ts`/`ui-blocks-v1.ts` @5221b9a, Go existente mcp/turns/acp/teamapi, âncoras daemon p/ linhas do coordenador.

## Leitura/design (marco 1)
- Contratos fork @5221b9a conferidos: 5 facets = projeções sobre o bloco (vault/health/location/autoAnswer) + preview-edit (só a capability string); `ui-blocks-v1` base já DONE/anunciada. Sem rotas próprias: anunciar = liberar a projeção facetada p/ peer que declarou a capability (uiblocks_ext.go já projeta por claim).
- C1 (announce): *teamapi.Router mora no mesmo pacote → novo arquivo resolve sem editar compartilhado. Gate continua no mcp.WithUiBlockCapabilities (hold+consumers); teamapi só filtra allowlist e assenta defs.
- C2 (sink): wrapper exportado em turns chama uiBlockPersistSink não-exportado — mesmo pacote, arquivo novo basta.
- C3/C3b (identidade): bridge ctx carrega só agentID (mcp_identity.go), token não chega ao Tool.Call. Desenho turns-side: UiBlockTurnBinding + ctx próprio + UiBlockBindingRegistry (token sha256 p/ coordenador + BindAgent único-por-agente fail-closed) + Surface hook factory (toolName, producer, registry, resolveAgent injetado=mcp.AgentIDFromContext). Call sites begin* (turns.go:553, thread_files.go:342, welcome_naming.go:301) têm agentID+threadID+turnID em escopo; askThreadTitleACP não (sem binding, honesto). Ciclo: mcp só importa acp ⇒ turns pode importar mcp (adapter A + fanout compilam aqui).
- C6 (ponte A): respondUiBlockAFacetPrompt existe sem responder-info. C6b (ponte B): RespondToPrompt(id,answers) não carrega peer/privilege — wrapper alternativo: RespondUiBlockBridgePrompt (legado: A c/ info vazia=local privilegiado pré-existente; B fail-closed Privileged=false) + RespondUiBlockBridgePromptWithInfo (ctx+teamapi.UiBlockBridgeResponderInfo; Bun route-agents.ts:361 privileged = role != "member"; local Role="" privilegiado). Erros embrulhados em *UiBlockBridgeError{Status} (409/400/403) p/ pending_inputs mapear sem importar turns.
- Fanout ACP: adapter turns-side sobre liveClients (Answer re-adiciona `_preview`; tenta id quoted e numérico — acp pendingKey). Sem Expire ACP (fanout MCP cai p/ answer vazio).

## Entrega (arquivos)
- `go/internal/teamapi/uiblock_bridge_announce.go` — C1: `(*Router).AnnounceUiBlockCapabilities` (allowlist das 5 facets, defs via ensure+setAnnouncedLocked com refs de agent-tasks/read, idempotente, nil-safe) + `UiBlockBridgeResponderInfo`, `UiBlockBridgeResponderForRequest` (privileged = Role != "member", Bun route-agents.ts:361), interface `UiBlockPromptBridge` e `UiBlockBridgeErrorStatus` (lê HTTPStatus() sem importar turns).
- `go/internal/turns/uiblock_bridge_sink.go` — C2: `(*Driver).UiBlockPersistSink` exportado (delega a uiBlockPersistSink; nil-safe como o builder).
- `go/internal/turns/uiblock_bridge_identity.go` — C3b: `UiBlockTurnBinding` + ctx (With/From), `UiBlockBindingRegistry` (token sha256 + agent-keyed único fail-closed, BindToken/ResolveToken/BindAgent/ResolveForAgent/ResolveForContext/RevokeAll), `AttachUiBlockBindingRegistry` + `applyUiBlockBinding` (slot sync.Map, p/ os call sites begin*), `UiBlockBridgeSurfaceHookForTool(toolName, producer, registry, resolveAgent)` no shape exato de mcp.UiBlockTransportToolDef.Surface (refusal do producer vira erro, nunca hold pendurado).
- `go/internal/turns/uiblock_bridge_transport.go` — C4 (transporte): `NewUiBlockAResponder(hold)` (adapter A→hold, conversão exata de payload), `(*Driver).UiBlockACPAnswerTransport()` (perna ACP do B: liveClients, re-adiciona `_preview`, id quoted+numérico espelhando acp.pendingKey/uiBlockARequestKey, tudo-UnknownHeld → ErrUiBlockBNotPending), `(*Driver).UiBlockFanoutTransport(hold)` (mcp.UiBlockTransportFanout hold+ACP).
- `go/internal/turns/uiblock_bridge_respond.go` — C6/C6b: `AttachUiBlockAnswerConsumer`, `UiBlockBridgeError{Status,Err}`+`UiBlockBridgeHTTPStatus` (204/409/400/403 sobre sentinelas A+B+acp+mcp), `RespondUiBlockBridgePrompt` (legado) e `RespondUiBlockBridgePromptWithInfo` (A→B, handled=false = caminho ACP). Assinatura de RespondToPrompt NÃO carrega responder → ponte B entregue como wrapper alternativo (ver desenho); legado é fail-closed no B (Privileged=false) mantendo a leitura pré-existente do A (HasInfo=false = local privilegiado) — assimetria documentada no arquivo.
- `go/internal/teamapi/uiblock_bridge_announce_test.go` — 4 testes: allowlist+idempotência+Validate, subconjunto, derivação de responder (7 casos), carrier de status.
- `go/internal/turns/uiblock_bridge_test.go` — 11 testes: sink wrapper, registry token/agent, ctx, attach/apply, Surface hook (fake producer: precedência ctx, mismatch, refusal), ponte (desconhecido, legado B, gate privilegiado 403→204 c/ info, inválido 400 handled), tabela de status (16 casos), adapters (hold⇄A, fanout, ACP sem clientes, ctx cancelado) e 2 fluxos completos produtor→consumer→hold→agente (B ask_ui+preview-edit; A request_location com coordenadas) pelas interfaces reais.

## Testes executados (PC, GOMAXPROCS=4, em go/)
- `gofmt -w` nos 7 arquivos; `go build ./internal/teamapi ./internal/turns ./internal/mcp` rc 0; `go vet` mesmos pacotes rc 0.
- `go test ./internal/turns -run TestUiBlockBridge -count=1 -v` → 11/11 PASS (incl. subtestes da tabela de status); `-race` → ok 1.040s.
- `go test ./internal/teamapi -run 'TestAnnounceUiBlockCapabilities|TestUiBlockBridge' -count=1 -v` → PASS (4 testes, 7 subcasos de responder).
- Regressão de pacote: turns ok, mcp ok; **teamapi FAIL pré-existente provado** — `TestEmailWireIMAPOverPipe`/`TestEmailWireMailboxUTF7` falham igual COM os meus arquivos movidos para fora (verificado nesta sessão); alheios à lane (email_wire de outra lane, worktree compartilhado com WIP de outras lanes).

## Anunciadas?
**NÃO — 0 das 5 pelo host.** O seam C1 existe e está testado, mas anunciar exige o gate do coordenador (mcp.WithUiBlockCapabilities com hold vivo+consumers) E a identidade C3 ligada (K3 abaixo): sem binding, Surface recusa e cards MCP nunca persistem. Ligar K1+K3+K4/K5+harness do saver (K1) e só então anunciar. `ui-blocks-v1`/`agent-task-ui-blocks-v1` intocados (DONE anterior).

## Linhas do coordenador (âncoras atuais, re-conferidas 2026-12-09)
K0. Struct `Daemon` (daemon.go ~:108, junto de `mcpBridge *mcp.Server`): campos `uiBlockHold *mcp.UiBlockTransportHold`, `uiBlockRegistry *turns.UiBlockBindingRegistry`, `uiBlockConsumerB *turns.UiBlockAnswerConsumer` (Close roda em outro método).
K1. daemon.go ANTES de (:288) `d.mcpBridge = mcp.New("openbot", cfg.Version, mcpTools, d.logf)` (o producer precisa existir antes de a lista de tools congelar):
```go
d.uiBlockHold = mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{Logf: d.logf})
d.uiBlockRegistry = turns.NewUiBlockBindingRegistry()
d.uiBlockConsumerB = turns.NewUiBlockAnswerConsumer(turns.UiBlockAnswerConsumerOptions{
	Transport: d.turns.UiBlockFanoutTransport(d.uiBlockHold),
	Store:     d.sqlStore, Logf: d.logf,
})
uiBlockConsumerA, uiBlockProducer := d.turns.NewUiBlockAFacetProducer(
	d.sqlStore,
	turns.UiBlockAFacetConsumerOptions{
		Responder:  turns.NewUiBlockAResponder(d.uiBlockHold),
		VaultSaver: nil, // K8: adapter sobre d.vault; nil = vault falha honesto (pendente fica)
		Next: turns.ChainUiBlockSinks(
			d.turns.UiBlockPersistSink(d.sqlStore, turns.UiBlockPersistOptions{Logf: d.logf}),
			func(s turns.UiBlockSurfaced) { // B só registra não-facets (evita entrada stale)
				if s.Block.Vault == nil && s.Block.Health == nil && !s.Block.Location {
					d.uiBlockConsumerB.Observe(s)
				}
			}),
		Logf: d.logf,
	},
	turns.UiBlockProducerOptions{VaultReady: func() bool { return d.vault != nil }},
	turns.UiBlockPersistOptions{Logf: d.logf},
)
d.turns.AttachUiBlockAnswerConsumer(d.uiBlockConsumerB)
d.turns.AttachUiBlockBindingRegistry(d.uiBlockRegistry)
for _, name := range []string{"ask_ui", "acknowledge_request", "request_location", "read_health", "write_health", "request_vault_item"} {
	mcpTools = append(mcpTools, d.uiBlockHold.Tool(mcp.UiBlockTransportToolDef{
		Name: name, Surface: turns.UiBlockBridgeSurfaceHookForTool(name, uiBlockProducer, d.uiBlockRegistry, mcp.AgentIDFromContext)}))
}
```
(NÃO request_api_key: facets apiKey recusadas por A e B.)
K2. daemon.go (:627) `d.turns.NewPersistentUiBlockProducer(...)` → APAGAR (o producer facetado de K1 já se anexou via NewUiBlockAFacetProducer/AttachUiBlockProducer). Manter :628-629 (WithUiBlocksExt) e após ele:
```go
d.logf("daemon: ui-block bridge facets attached: %v", mcp.WithUiBlockCapabilities(d.router, d.uiBlockHold, mcp.UiBlockTransportWiring{ConsumerA: uiBlockConsumerA != nil, ConsumerB: d.uiBlockConsumerB != nil}))
```
(Ordem: chamar só com K3 ligado.) E manter (:669) o AttachMCPIdentityHook como está.
K3. turns.go:553, thread_files.go:342, welcome_naming.go:301 — junto ao wrap existente de applyMCPIdentity (ambos em escopo agentID/threadID/turnID), adicionar o mesmo wrap:
```go
if revokeB := d.applyUiBlockBinding(agentID, threadID, turnID); revokeB != nil {
	turnCancel := cancel
	cancel = func() { turnCancel(); revokeB() }
}
```
Título (welcome_naming.go:665) NÃO liga: sem thread/turn.
K4. turns.go topo de RespondToPrompt (:1929): inserir `if handled, err := d.RespondUiBlockBridgePrompt(id, answers); handled { return err }`.
K5. pending_inputs.go respondPrompt (:439): trocar `s.src.RespondToPrompt(requestID, answers)` por ponte com info (antes do fallback atual):
```go
if bridge, ok := s.src.(UiBlockPromptBridge); ok {
	if handled, berr := bridge.RespondUiBlockBridgePromptWithInfo(ctx, requestID, answers, UiBlockBridgeResponderForRequest(req)); handled {
		if berr != nil {
			switch UiBlockBridgeErrorStatus(berr) {
			case http.StatusForbidden: return Result{}, &Error{Code: "forbidden", Message: berr.Error(), Status: http.StatusForbidden}
			case http.StatusBadRequest: return Result{}, errInvalid(berr.Error())
			case http.StatusConflict:   return Result{}, errPendingInactive(berr.Error())
			default:                    return Result{}, berr
			}
		}
		s.resolved("prompt", requestID, agentID)
		return Result{Status: http.StatusNoContent, Body: nil}, nil
	}
}
```
K6. daemon.go Close (:987), antes de RevokeAllTurnTokens:
```go
if d.uiBlockConsumerB != nil { d.uiBlockConsumerB.Close() }
if d.uiBlockRegistry != nil { d.uiBlockRegistry.RevokeAll() }
if d.uiBlockHold != nil { d.uiBlockHold.Close() }
```
K7 (opcional, completo): handler MCP injetar binding por token (mcp_identity.go, coordenador): registry token-keyed já existe aqui (BindToken/ResolveToken); falta o hook de emissão receber thread/turn — applyMCPIdentityBinding paralelo ao K3. Com K7, ResolveForContext deixa de depender da unicidade por agente.
K8. VaultSaver: adapter daemon sobre `d.vault` (*vault.Vault, Save(SaveInput) vault.go:400) mapeando UiBlockAVaultEntered→SaveInput (Kind por entered.Kind, Agents=[agentID]) e devolvendo teamapi.UiVaultSavedItem{ID,Name}; sem ele, vault responde erro honesto e o pendente fica (comportamento atual do consumer A). Segredos nunca logar.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- `uiblock_bridge`: fiação das 5 facets ui-block entregue em arquivos novos (announce em teamapi C1, UiBlockPersistSink C2, registry/Surface de identidade thread/turn C3b, adapters A/ACP/fanout C4, ponte RespondToPrompt A+B com wrapper responder-info C6/C6b) com 15 testes herméticos verdes (−race ok; build/vet focados ok). **Nenhuma facet anunciada ainda**: falta o coordenador aplicar K1–K6 (daemon/turns/pending_inputs) — linhas exatas em docs/lanes/uiblock_bridge.md.

## Riscos/divergências honestas
- Ponte B via RespondToPrompt legado é fail-closed (privileged 403): correto p/ segurança, mas cards privilegiados B só respondem após K5; sem K5, anunciar preview-edit/auto-answer com ações privilegiadas expõe 403 honesto (não quebra).
- Agent-keyed binding é único-por-agente fail-closed: dois turns simultâneos do mesmo agente ⇒ Surface recusa (honesto); token-keyed (K7) elimina a ambiguidade.
- Adapter ACP: caminho de sucesso não exercitado aqui (exige Client ACP com hold real; coberto pelos testes do pacote acp + fanout do lane mcp). Sem Expire ACP (fanout cai no skip do consumer B, documentado).
- VaultSaver não entregue (K8 é do coordenador; mapping SaveInput é daemon-side). Facet vault anunciada sem saver = resposta de formulário falha e pendente fica — gate honesto já existe no consumer.
- Entradas B para blocos facet dependem do filtro do K1 (Next); sem o filtro, entrada stale no B responde 409 UnsupportedFacet — inofensivo mas sujo; o snippet do K1 já filtra.
- Worktree compartilhado: outras lanes editaram daemon.go/uiblocks_ext.go durante esta lane; âncoras re-conferidas ao fim, mas o coordenador deve re-conferir snippets antes de aplicar. Falhas TestEmailWire* no pacote teamapi são pré-existentes (provado sem meus arquivos).
