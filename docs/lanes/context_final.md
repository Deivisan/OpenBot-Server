---
lane: context_final
status: done
model: muse-ember-1.1-free
session: (não informado no brief)
host: pc
updated: 2026-12-09T18:41:05Z
---

# Lane context_final — relatório final

Helper `ContextSessionWiring` em arquivos novos com prefixo
`context_final_`: monta registry+ops sobre o `context_session` da
lane anterior, devolve os campos para `WithConvExt` /
`WithChatHistoryCapabilities` / `turns.Options`, e oferece
acquire/release por turno + `CloseAll` testados hermeticamente.
Nenhum arquivo compartilhado editado; **nada anunciado por esta
lane** (ver "Capabilities").

## Arquivos criados

- `go/internal/turns/context_final_wiring.go` —
  `ContextSessionWiring` (+`ContextSessionWiringOptions`,
  `ContextSessionDeps`, `ContextSessionTurn`): factory de sessão
  (registry pré-montado > `Factory` LiveSession > `ClientFactory`
  `*acp.Client` adaptado > default `NewFromEnv`), `Ops()` concreto e
  `ContextOps()` typed-nil-safe (conversão interface só após
  nil/Ready), `Deps()`/`ApplyToConvExtDeps`/
  `ApplyToChatHistoryDeps` (mesma instância de ops nos dois
  attaches), `AcquireTurn` com fallback efêmero logável (turno
  nunca falha por sessão indisponível), `Release` idempotente
  (registry: devolve slot e mantém sessão viva; efêmero: Shutdown
  como hoje), `CloseAll`, `Ready`/`Registry`/`Lookup` via registry.
  Tudo nil-receiver safe; zero goroutines próprias.
- `go/internal/turns/context_final_wiring_test.go` — 5 testes
  herméticos com fake `LiveSession` (zero processo/rede/userData
  real; store em `t.TempDir()` só no teste de anúncio).
- `docs/lanes/context_final.md` — este relatório.

## Implementado vs. bloqueado

- **Implementado e provado:** a cadeia completa
  factory → registry → port → `PromptsExtContextOps` → deps dos
  dois attaches, com fluxo acquire→compact→reset→release sobre o
  registry REAL (compact agent/task/channel rotaciona: resets/
  ensures sobem, generation sobe; clear é drop lazy; sessão
  re-estabelece no compact seguinte) e gates de anúncio dos dois
  lados (com ops+canais anuncia compact/reset/chat-history; sem
  wiring não anuncia nada — sem vazamento typed-nil).
- **Bloqueado só na fiação compartilhada (coordenador):** o driver
  ainda cria cliente efêmero por turno (`turns.go:548` e cópias).
  Sem as linhas abaixo, nenhuma sessão vive entre turnos então
  compact segue 409 honesto e reset no-op — paridade Bun sem
  sessão ativa, nenhum produtor fabricado. Por isso **nada foi
  anunciado**: o anúncio só é verdade no mesmo commit que adota o
  registry no driver (passos 1–6 juntos).

## Capabilities anunciadas / não

- **Não anunciadas por esta lane:** `context-compact-v1`,
  `context-reset-v1`, `chat-history-v1`. Rotas já servidas
  (conv_ext/chat_history_caps), produtor completo e testado,
  anúncio condicionado à fiação atômica do coordenador.

## Linhas do coordenador (exatas, âncoras atuais)

Aplicar TUDO num commit só. Ordem de leitura: itens 1–2 (daemon),
3 (turns campos), 4 (begin*), 5 (runTurn defer), 6 (shutdown).

### 1. `go/internal/daemon/daemon.go` — construir o wiring e fiá-lo nos attaches

a) Novo campo no struct `Daemon`, junto de `turns` (L98
`turns *turns.Driver`):

```go
	// contextWiring owns the live ACP sessions per (agent, thread)
	// behind context-compact-v1/context-reset-v1/chat-history-v1;
	// closed in Close after the turns driver releases its turns.
	contextWiring *turns.ContextSessionWiring
```

b) Antes do bloco do `WithConvExt` (âncora atual L492–495, o
comentário "Conversation extensions (lane conv2)..."), extrair o
closure do `NewClient` (hoje L612–625) para **uma** variável
compartilhada e montar o wiring sobre ela — factory espelha o
closure senão approvals/MCP se desprendem das sessões do registry:

```go
	// Context sessions (lane context_final): live ACP sessions per
	// (agent, thread). The ops below announce compact/reset (and
	// chat-history with channels) — wire together with the turns
	// adoption (ContextWiring in turns.Options) in this same change.
	newTurnClient := func() *acp.Client {
		c := acp.NewFromEnv(cfg.Version)
		c.Env = append(c.Env, teamapi.AgentProcessVariable+"=1")
		if d.mcpBridge != nil {
			c.WithMCPServers(d.mcpBridge.Servers())
		}
		c.OnPending = func(req *acp.PendingRequest) {
			if d.connectors != nil {
				d.connectors.Messaging.HandlePendingApproval(req)
			}
			d.emitPendingInput(req)
		}
		return c
	}
	contextWiring := turns.NewContextSessionWiring(turns.ContextSessionWiringOptions{
		ClientFactory: newTurnClient,
		Version:       cfg.Version,
		Cwd:           cfg.WorkDir,
	})
	d.contextWiring = contextWiring
```

c) No `WithConvExt` (L495–500), envolver o literal existente:

```go
	attachedConvExt := d.router.WithConvExt(d.sqlStore, contextWiring.ApplyToConvExtDeps(teamapi.ConvExtDeps{
		Channels: channelStore,
		OnChannelChanged: func(id string, rev int64) {
			d.emitChannelsChanged(id, rev)
		},
	}))
```

d) No `WithChatHistoryCapabilities` (L505–509), idem com a MESMA
instância (um reserve store só):

```go
	if announced := d.router.WithChatHistoryCapabilities(contextWiring.ApplyToChatHistoryDeps(teamapi.ChatHistoryDeps{
		Store:         d.sqlStore,
		Channels:      channelStore,
		ClientIDClock: time.Now,
	})); len(announced) > 0 {
```

e) No `turns.New(...)` (L600), somar `NewClient: newTurnClient,`
(substitui o closure L612–625) e `ContextWiring: contextWiring,`
ao `turns.Options{...}`.

f) NÃO passar `ContextPort` ao `WithPromptsExt` (L642 hoje,
`PromptsExtDeps{UserAnswerTurnProjector: true}`): o fluxo de
contexto é só via `WithConvExt` — um segundo ops criaria um
segundo reserve store (passo 6 da lane anterior, mantido).

### 2. `go/internal/turns/turns.go` — campos (3 toques de 1 linha)

- `Options` (após `NewClient func() *acp.Client`, L278):
  `ContextWiring *ContextSessionWiring` (doc: nil = cliente
  efêmero por turno como hoje; quando setado, turnos adquirem
  sessão viva do registry com fallback efêmero).
- `Driver` (após `newClient`, L293): campo `contextWiring
  *ContextSessionWiring`; em `New` (struct literal L374–386):
  `contextWiring: opts.ContextWiring,`.
- `turnRecord` (L346–362): campo `contextTurn *ContextSessionTurn`.

### 3. `beginTurn` + cópias — acquire por turno (3 sítios)

Sítios: `turns.go:548–549` (beginTurn), `thread_files.go:337–338`
(beginThreadFilesReplyTurn), `welcome_naming.go:296–297`
(beginWelcomeTurn). **Fora:** title-ask (`welcome_naming.go:659`)
e toolless (`toolless_driver.go:216`) seguem efêmeros (one-shot
avulsos por definição dos headers deles; compact nunca os mira).

Em cada sítio, ANTES da linha `client.Stderr = io.Discard`
(manter essa linha depois — escrita idempotente no cliente, com o
slot exclusivo já tomado), substituir `client := d.newClient()`:

```go
	var cturn *ContextSessionTurn
	var client *acp.Client
	if d.contextWiring.Ready() {
		var aerr error
		cturn, aerr = d.contextWiring.AcquireTurn(turnCtx, agentID, threadID, d.newClient)
		if aerr != nil {
			d.log("turns: context session agent=%s thread=%s: %v (ephemeral fallback)", agentID, threadID, aerr)
		}
		if cturn == nil {
			cancel()
			return "", aerr
		}
		client = cturn.Client
	} else {
		client = d.newClient()
	}
```

e no literal do `turnRecord` somar `contextTurn: cturn,`.
As linhas seguintes (caps snapshot, `applyMCPIdentity` L553–556
hoje) ficam como estão — ver risco MCP abaixo antes de fechar.

### 4. `runTurn` defer (`turns.go:622–630`) — release no lugar do Shutdown

Trocar só a linha `rec.client.Shutdown()` (L626) por:

```go
		if rec.contextTurn != nil {
			rec.contextTurn.Release()
		} else {
			rec.client.Shutdown()
		}
```

Manter `CancelAllPending()`/`ClearTurnContext()` ANTES (estado
por-turno sobre cliente compartilhado; seguros pelo slot exclusivo
+ lock por agente) e `rec.cancel()` como primeira linha (o revoke
do MCP identity cavalga ele, na ordem atual).

### 5. Shutdown do daemon (`daemon.go`, hoje L1103–1108)

Entre `d.turns.Close()` e `d.acp.Shutdown()`:

```go
		if d.contextWiring != nil {
			d.contextWiring.CloseAll()
		}
```

(`turns.Close` aguarda os turnos; os defers já soltaram os handles;
o `CloseAll` aposenta as sessões vivas.)

### 6. `ShutdownAgent` (`turns.go:1836`) — sem mudança

Continua matando o processo (kill semântico); o defer do `runTurn`
depois faz `Release` sobre entrada aposentada (seguro: só devolve
slot). Na próxima sessão o registry respawn limpo. Só registro.

Gate pós-fiação (coordenador): dump de capabilities mostra os
três nomes; compact num agente com turno via registry responde
`{}` e o `Lookup`/generation sobe; boot sem turno ainda responde
409; segundo turno na mesma thread reusa a sessão (factory
contada 1× por thread) e o contexto persiste entre turnos.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/turns/context_final_wiring.go internal/turns/context_final_wiring_test.go  # ok
GOMAXPROCS=4 go build ./internal/acp ./internal/turns ./internal/teamapi   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/acp ./internal/turns ./internal/teamapi     # VET_OK (18:39Z)
GOMAXPROCS=4 go test ./internal/turns -run TestContextFinal -count=1 -v
# PASS — 5 testes: Flow, NilAndTypedNil, DepsHelpers,
# ExclusivityAndFallback, AnnounceGateWithLiveSession; ok 0.013s
GOMAXPROCS=4 go test ./internal/turns -run TestContextFinal -count=1 -race
# PASS — ok 1.033s
GOMAXPROCS=4 go test ./internal/acp -run TestContextSession -count=1       # ok (vizinho)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestContextSession|TestPromptsExt' -count=1  # ok (vizinho)
```

Cobertura: fluxo completo acquire→compact(3 formas)→reset
lazy→re-acquire→compact→CloseAll; nil/typed-nil em TODOS os
seams (interface nil de verdade, registry typed-nil cai para
factory, `*acp.Client` typed-nil da factory rejeitado sem panic,
fallback nil nunca vira turno); deps (mesma instância nos dois
attaches, replace semântico, campos alheios preservados);
exclusividade (ctx cancelado sob slot ocupado, fallback efêmero
carrega o erro, outra thread adquire em paralelo, chave inválida);
anúncio (três capabilities com ops+canais, nenhuma sem wiring,
compact 409 antes do turno e rotação depois dele).

Nota de ambiente: durante a lane, arquivos WIP de lanes irmãs
(`turns/uiblock_final_wiring.go:572`, depois
`turns/agent_events_final_producer.go`, depois
`teamapi/agent_admin_final_test.go:237`) quebraram
build/vet da package intermitentemente; foram corrigidos pelas
próprias lanes. A rodada limpa acima (18:39–18:41Z) é plain, sem
overlay, nos três packages; nada de lane irmã foi editado aqui.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `context_final` (2026-12-09): `ContextSessionWiring` em
> `turns/context_final_wiring.go` fecha a cadeia do
> `context_session` — monta registry+ops numa construção só
> (factory espelhando o `NewClient` do daemon via
> `ClientFactory`), `ContextOps` typed-nil-safe devolvido por
> `Deps()`/`ApplyToConvExtDeps`/`ApplyToChatHistoryDeps` (mesma
> instância nos dois attaches), `AcquireTurn`/`Release` por turno
> com fallback efêmero logável e `CloseAll` nil-safe. 5 testes
> herméticos verdes no PC (fluxo acquire→compact→reset→release
> sobre o registry real com fake `LiveSession`, nil/typed-nil em
> todos os seams, exclusividade/fallback, gates de anúncio dos
> três capabilities com sessão viva provada). Nada anunciado
> ainda: falta o coordenador adotar o registry no driver
> (campos em `turns.go`/`daemon.go`, acquire nos 3 `begin*`,
> release no defer do `runTurn`, ops nos attaches — mesmo commit;
> linhas exatas em `docs/lanes/context_final.md`).

## Riscos/divergências honestas

- **Rotate ≠ compactação com resumo** (herdado da lane anterior):
  rotação zera o contexto do provider (sessão nova vazia); o
  handoff do Bun salva work steps e mantém orçamento — sem
  produtor de `context-usage-v1` aqui. No fio `{}`, a divergência
  é de continuidade semântica.
- **MCP identity em sessão reusada (atenção do coordenador):**
  `mcpServers` é snapshot no `session/new` (`acp/client.go:105-108,
  600-604`) e o `EnsureSession` da criação no registry roda no
  `Acquire`, ANTES do `applyMCPIdentity` do `beginTurn`. Com
  cliente efêmero o token por-turno entrava no snapshot; com
  registry, a sessão viva carrega os servers da factory (shared
  `Servers()`) e o token por-turno só vale na próxima rotação —
  tools identity-gated (agent-tables exec/delete) podem recusar
  em turno via registry até o coordenador decidir (mint por
  sessão na factory/registry é mudança maior, fora desta lane).
  Gate: exercitar uma tool MCP identity-gated num turno via
  registry pós-fiação antes de declarar paridade total.
- **RAM por (agent, thread) vivo:** cada sessão do registry mantém
  um processo `opencode acp` até `CloseAll`/evict (sem ticker de
  `EvictIdle` fiado — só o método existe). Mesmo custo do cliente
  long-lived do Bun; ligar eviction periódico é decisão do
  coordenador se a memória apertar.
- Turno em thread nova via registry bloqueia até a sessão subir
  (initialize+session/new dentro do `Acquire`, bounded pelo ctx
  do turno + timeouts do cliente) — latência de primeiro turno
  maior que a efêmera atual, que também pagava spawn+warmup.
- Nenhum arquivo compartilhado tocado; gate completo, commit e
  dump de capabilities são do orquestrador. Worktree com WIP de
  lanes irmãs — intocado.
