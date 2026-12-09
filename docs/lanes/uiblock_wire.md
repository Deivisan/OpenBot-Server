---
lane: uiblock_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T16:30:00-03:00
---

# Lane uiblock_wire — relatório

## Início (2026-12-09)
- Worktree PC `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`, nproc 16 (brief declara host PC; prevalece o brief).
- Objetivo: fiação K1/K2/K6 da lane `uiblock_bridge` sem editar compartilhados: helper que constrói hold+registry+consumers A/B+producer+tools e retorna os objetos ao daemon, mais `UiBlockWiring.Attach` idempotente e `Close`, wrapper K3 (binding). Só arquivos novos `uiblock_wire_*` em `go/internal/turns/` e/ou `go/internal/mcp/`. Não editar `uiblock_bridge_*`, `mcp/uiblock_transport*`, `turns.go`, `daemon*.go`, `go.mod`.
- Skills: golang-how-to, golang-context, golang-concurrency, golang-testing.
- Próximo: escrever `turns/uiblock_wire_daemon.go` + `mcp/uiblock_wire_register.go` + testes.

## Leitura/design (marco 1)
- Lidos: `docs/lanes/uiblock_bridge.md` (K0–K8 com snippets), `uiblock_transport.md`, `turns/uiblock_bridge_{identity,transport,respond,sink}.go`, `mcp/uiblock_transport{,_tool}.go`, `teamapi/uiblock_bridge_announce.go`, producer/consumers em `uiblocks*.go`/`uiblock_[ab]_facets.go`, `daemon/daemon.go` (âncoras atuais re-conferidas abaixo).
- Ordem real do daemon (⚠️ diverge do snippet K1 da lane bridge): `d.mcpBridge = mcp.New(...)` em daemon.go:288 roda **antes** de `d.turns = turns.New(...)` em :564 — o snippet K1 antigo (producer antes de `mcp.New`) não é aplicável como está, porque `d.turns` é nil em :288. Saída sem tocar compartilhados: (a) `NewUiBlockDaemonWiring(deps)` após `d.turns` existir (substitui a antiga linha do producer persistente, :627); (b) registro dinâmico das 6 tools no bridge via método novo em arquivo novo `mcp/uiblock_wire_register.go` (`Server.RegisterTools`, recusa pós-`Listen` — `toolList`/`callTool` lêem `s.tools`/`byName` sem lock, então o contrato é "registrar antes do primeiro `Servers()`/turno", que é exatamente a ordem do `New` do daemon: o factory `WithMCPServers(d.mcpBridge.Servers())` (:580) só roda por turno, depois do startup).
- `Attach(router, mcpBridge)`: driver-side attach (consumer B + registry, idempotente) + `RegisterTools` (6 tools, sem `request_api_key`) + announce via `mcp.WithUiBlockCapabilities` **só** com hold vivo + consumers A/B + registry instalado no driver (binding path armado). Bridge nil ou `RegisterTools` recusado (pós-Listen) ⇒ nada anunciado. Tipos: `router mcp.UiBlockCapabilityAnnouncer` (o `*teamapi.Router` satisfaz; permite fake em teste), `mcpBridge *mcp.Server`.
- K3 wrapper: slot `*Driver -> *UiBlockWiring` (precedente `uiBlockBindingRegistryStates`) + `(*Driver).ApplyUiBlockDaemonBinding(agentID, threadID, turnID)` e `(*UiBlockWiring).BindTurn/BindToken` delegando ao registry. As 3 linhas do coordenador nos `begin*` chamam o wrapper; sem wiring aplicado, retorna nil (turno inalterado, Surface recusa honesto).

## Entrega (arquivos)
- `go/internal/turns/uiblock_wire_daemon.go` — `NewUiBlockDaemonWiring(deps UiBlockDaemonWiringDeps) *UiBlockWiring`: monta hold (`mcp.NewUiBlockTransportHold`), registry (`NewUiBlockBindingRegistry`), consumer B (fanout hold+ACP via `Driver.UiBlockFanoutTransport`), consumer A + producer facetado (`Driver.NewUiBlockAFacetProducer` com Next = persist + filtro non-facet→B, `OnResolved` = freeze via `UiBlockAPersistResolvedSink`), driver-attaches (producer/A dentro do factory; B + registry + slot wiring aqui) e as 6 tools (sem `request_api_key`) com `UiBlockBridgeSurfaceHookForTool(..., mcp.AgentIDFromContext)`. `(*UiBlockWiring).Attach(router mcp.UiBlockCapabilityAnnouncer, mcpBridge *mcp.Server) []string` idempotente (registra 6 tools, anuncia 1× via `mcp.WithUiBlockCapabilities`; bridge nil/recusado/parcial, hold fechado ou driver nil ⇒ nada anunciado; retry com bridge posterior funciona). `Close()` = K6 (B.Close → Registry.RevokeAll → Hold.Close + detach dos slots do driver), idempotente. Wrapper K3: `Driver.ApplyUiBlockDaemonBinding` + `(*UiBlockWiring).BindTurn/BindToken`. Driver nil ⇒ wiring inerte (tools recusam no Surface, zero announce). Exports: campos `Driver/Hold/Registry/ConsumerA/ConsumerB/Producer`, `MCPTools()`, `ToolNames()`, `Announced()`, tipo `UiBlockDaemonStore` (persist+freeze; `*teamapi.SQLStore` satisfaz).
- `go/internal/mcp/uiblock_wire_register.go` — `(*Server).RegisterTools(tools []Tool) []string`: append com dedup por nome (primeiro vence), retorna nomes adicionados; recusa (nil) servidor nil/fechado ou já em `Listen` (contrato pré-Listen documentado — `toolList`/`callTool` lêem sem lock). É o que viabiliza as 6 tools sem mover `turns.New` no daemon.
- `go/internal/turns/uiblock_wire_test.go` — 7 testes herméticos (fakes; sem rede/disco/userData): construção (objetos, 6 nomes exatos, attaches no driver), Attach+anúncio idempotente (fake announcer: 5 facets, 1 chamada), gates (bridge nil→retry, hold fechado, announcer nil→retry, driver nil inerte), wrapper K3 (BindTurn/token/inválido/sem-wiring), Close idempotente (hold/registry/slots), Surface sem binding recusa, fluxo B completo pelas tools reais (tool→Surface→persist→pending→bridge answer→tool retorna answers/preview editado + freeze no store).
- `go/internal/mcp/uiblock_wire_register_test.go` — registro: append+dedup (primeiro vence, nome vazio ignorado), recusa pós-Listen/pós-Close/nil.

## Testes executados (PC, GOMAXPROCS=4, em go/)
- `gofmt -w` nos 4 arquivos; `go build ./internal/turns ./internal/teamapi ./internal/mcp` OK; `go vet` mesmos pacotes OK.
- `go test ./internal/turns -run TestUiBlockDaemonWiring -count=1 -v` → 7/7 PASS. `-race` → **FAIL inicial por corrida no fake do teste** (polling de `inserts` sem lock; o detector apontou `uiblock_wire_test.go` × goroutine do tool) → corrigido com mutex no fake → `-race` ok (1.035s).
- `go test ./internal/mcp -run 'TestRegisterTools|TestUiBlockTransport' -count=1` → ok; pacote mcp inteiro ok (0.040s). Regressão: `go test ./internal/turns -count=1` → ok (1.213s). teamapi não rodado por inteiro (pacote intocado; falhas `TestEmailWire*` pré-existentes já provadas na lane bridge).

## Anunciadas?
**NÃO — 0 das 5 pelo host ainda.** `Attach` está implementado e testado, mas o daemon não o chama (edição de `daemon.go` é do coordenador). Com K1+K2+K3b aplicados (e K4/K5 para as respostas fluírem), as 5 anunciam. Sem K3, as tools MCP recusam no Surface (sem binding o card não persiste) — aplicar K3 **antes** de K2 no mesmo commit.

## Linhas do coordenador (âncoras re-conferidas 2026-12-09; outras lanes editaram o daemon.go durante o dia — conferir por snippet)
K0. Struct `Daemon` (daemon.go:112, logo após `mcpBridge *mcp.Server`):
```go
	// uiBlockWiring is the ui-block bridge (hold + binding
	// registry + answer consumers A/B + facet producer).
	uiBlockWiring *turns.UiBlockWiring
```
K1. daemon.go:639 — SUBSTITUIR `d.turns.NewPersistentUiBlockProducer(d.sqlStore, turns.UiBlockProducerOptions{}, turns.UiBlockPersistOptions{Logf: d.logf})` por:
```go
	d.uiBlockWiring = turns.NewUiBlockDaemonWiring(turns.UiBlockDaemonWiringDeps{
		Driver:     d.turns,
		Store:      d.sqlStore,
		VaultSaver: nil, // K8 pendente: adapter sobre d.vault; nil = vault falha honesto (pendente fica)
		VaultReady: func() bool { return d.vault != nil },
		Logf:       d.logf,
	})
```
(`d.sqlStore` satisfaz `turns.UiBlockDaemonStore`.) Manter o `WithUiBlocksExt` seguinte (:640-641). NÃO é preciso mover nada para antes de `mcp.New` (:288) — o registro é pré-Listen via `RegisterTools`.
K2. daemon.go, logo APÓS o bloco `WithUiBlocksExt` (:641) — inserir (manter :681 `AttachMCPIdentityHook` como está):
```go
	d.logf("daemon: ui-block bridge attached: %v",
		d.uiBlockWiring.Attach(d.router, d.mcpBridge))
```
Ordem obrigatória no mesmo commit: K3b → K1 → K2. Se `d.mcpBridge` for nil (connectors off), Attach anuncia nada (facets dark) — comportamento honesto documentado.
K3b. turns.go:553, thread_files.go:342, welcome_naming.go:301 — logo após o wrap existente de `applyMCPIdentity` (em todos `agentID/threadID/turnID` estão em escopo; `cancel` é a variável local do turno):
```go
	if revokeB := d.ApplyUiBlockDaemonBinding(agentID, threadID, turnID); revokeB != nil {
		turnCancel := cancel
		cancel = func() { turnCancel(); revokeB() }
	}
```
welcome_naming.go:665 (título) NÃO ligar: sem thread/turn.
K6. daemon.go `Close()` (:1003), antes do bloco `if d.mcpBridge != nil {` (:1011):
```go
		if d.uiBlockWiring != nil {
			d.uiBlockWiring.Close()
		}
```
(Close interno: consumerB.Close → Registry.RevokeAll → Hold.Close → detach dos slots do driver.)

## Pendente (não entregue nesta lane)
- K4. turns.go:1929 topo de `RespondToPrompt`: `if handled, err := d.RespondUiBlockBridgePrompt(id, answers); handled { return err }`. Sem ele (e sem K5), respostas do app caem só nos holds ACP — cards MCP nunca assentam.
- K5. teamapi/pending_inputs.go `respondPrompt` (:417; hoje chama `s.src.RespondToPrompt` em ~:439): inserir antes dessa chamada o bloco da lane bridge (assert `UiBlockPromptBridge` + `RespondUiBlockBridgePromptWithInfo` + mapa 403/400/409 via `UiBlockBridgeErrorStatus`). Snippet exato em `docs/lanes/uiblock_bridge.md` K5 (âncoras de helpers `errInvalid`/`errPendingInactive` seguem válidas no pacote).
- K7. Binding token-keyed: o hook `TurnMCPIdentityHook` (mcp_identity.go) emite o token; falta o daemon compor um hook que também chame `d.uiBlockWiring.BindToken(token, binding)` — `BindToken` já está pronto aqui. Sem K7, dois turnos simultâneos do mesmo agente ⇒ Surface ambíguo recusa (honesto).
- K8. `VaultSaver`: adapter daemon sobre `d.vault` (`*vault.Vault`, atribuído em daemon.go:940 — depois do K1, por isso o `VaultReady` é closure tardia) mapeando `UiBlockAVaultEntered`→`SaveInput`. Até lá, `VaultSaver: nil` (K1 acima).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- `uiblock_wire`: fiação K1/K2/K6 da `uiblock_bridge` entregue como helper puro — `NewUiBlockDaemonWiring` (hold+registry+consumers A/B+producer+6 tools) + `Attach(router, mcpBridge)` idempotente com gate binding/hold/consumers + `Close` + wrapper K3 (`ApplyUiBlockDaemonBinding`), e `mcp.Server.RegisterTools` pré-Listen (resolve a ordem bridge-antes-do-driver sem mover `turns.New`), 9 testes herméticos verdes (−race ok; build/vet/test focados ok). **Nenhuma facet anunciada ainda**: falta o coordenador aplicar K1–K3b/K6 (linhas exatas em docs/lanes/uiblock_wire.md) e K4/K5/K8 para o fluxo de respostas/vault.

## Riscos/divergências honestas
- Divergência do snippet K1 original: `OnResolved` (freeze dos blocos A resolvidos) incluído — sem ele o card persistido manteria a forma pending para sempre; o K1 da lane bridge o omitia. `acknowledge_request` recusa até existir seam `PlanCard` no producer (fora do escopo; recusa honesta, não hang).
- `RegisterTools` pós-`Listen` recusa por design (leitores sem lock em `toolList`/`callTool`): se alguma mudança futura chamar `Servers()` durante o startup antes do K2, o Attach anuncia nada — sintoma visível no log (`attached: []`), nunca anúncio falso.
- Consumer A não tem `Close` (timers de detach por pending seguem o lifetime pré-existente da lane A); no shutdown normal do daemon o processo morre com eles. Slots `sync.Map` por `*Driver` seguram drivers mortos até o fim do processo (precedente no pacote; sem efeito prático num daemon único).
- Sem K4/K5, anunciar (K2) deixa respostas do app sem caminho até o agente MCP: o coordenador deve aplicar K4/K5 no mesmo lote que K2, ou as facets anunciadas viram cards cuja resposta retorna 404/409 honesto.
