---
lane: context_session
status: done
model: muse-ember-1.1-free
session: ses_da3f8f090ffeNq35TkV1cTz10I
host: pc
updated: 2026-12-09T18:21:52Z
---

# Lane context_session — relatório final

Registry concorrente de sessões ACP vivas por (agent, thread) +
`PromptsExtSessionPort` real sobre ele, em arquivos novos com prefixo
`context_session_`. Nenhum arquivo compartilhado editado; nada
anunciado por esta lane (ver "Capabilities" e condição de ativação).

## Auditoria (evidência, fork @ 5221b9a confirmado)

- Contratos: `context-compact-v1.ts` (POST `/v1/agent-context/compact`
  {agentId}, `/compact-task` {agentId, taskId} -> {}),
  `context-reset-v1.ts` (POST `/v1/agent-context/clear` {agentId} -> {}),
  `chat-history-v1.ts` (agent-history/delete + channels context
  clear/compact + history/delete -> {}).
- Bun: `agent-service.ts:5647+` — busy -> `waitBeforeCompactContext`;
  sem sessão ativa ou `reserve()` falso -> `compactContextUnavailable`
  (409). `agent/context-compaction.ts:624-627` — flavor opencode é
  `handoff`: `#rotate` -> `rotateProviderSession`
  (`agent/thread-lifecycle.ts:1632-1649`): salva work steps, aposenta a
  sessão de provider ativa e abre thread nova no cliente long-lived.
  Modo `request` (outros providers) usa `thread/compact/start`;
  `session/compact` é protocolo do muse-client, não ACP.
- Go hoje: seam completo já existia (`teamapi/prompts_ext.go`:
  `PromptsExtSessionPort` + `NewPromptsExtContextOps(port)` com reserve
  store e refusals 409; rotas em `conv_ext.go`; gate do chat-history em
  `chat_history_caps.go:202,687`). Faltava só a implementação do port.
- Bloqueio arquitetural: `turns.beginTurn` cria 1 `*acp.Client` novo por
  turno (`turns.go:548`) e `runTurn` dá `Shutdown()` no defer
  (`turns.go:621-630`); o `d.acp` long-lived do daemon (`daemon.go:217`)
  nunca roda turnos. Logo não existe sessão (agent, thread) viva entre
  turnos para compactar/rotacionar.
- O `*acp.Client` suporta reuso sem edição: `EnsureSession` devolve a
  sessão viva (serializado por `sessionMu`); `ResetSession()` zera o id
  e o próximo `EnsureSession` faz `initialize`+`session/new` no mesmo
  processo. É exatamente o retire+start do handoff do Bun, menos a
  contabilidade de tokens/work-steps (sem produtor de context-usage
  aqui). Camadas: `teamapi` já importa `acp`; `acp` não importa
  `teamapi` — registry em `acp`, adapter em `teamapi`, sem ciclo.

## Arquivos criados

- `go/internal/acp/context_session_registry.go` — `ContextSessionRegistry`:
  `Acquire`/`ContextSessionHandle.Release` (slot exclusivo cap-1 por
  (agent, thread), criação single-flight por chave, espera com ctx +
  `AcquireTimeout` 30s default), `Compact`/`Rotate` (handoff:
  `ResetSession`+`EnsureSession`; sem sessão viva ->
  `ErrContextSessionUnavailable` sem criar nada; falha na rotação
  aposenta a entrada), `Reset` (drop lazy; ausente = nil),
  `Close`/`CloseAll`/`EvictIdle`/`Lookup`/`Len`, sentinels
  `ErrContextSessionUnavailable|InvalidKey|Closed`, interface
  `LiveSession` (satisfeita por `*acp.Client`). Nil-receiver e
  typed-nil seguros; zero goroutines próprias.
- `go/internal/teamapi/context_session_port.go` — `ContextSessionPort`
  implementando `PromptsExtSessionPort` sobre o registry (interface
  consumidora `ContextSessionRegistry`, satisfeita por
  `*acp.ContextSessionRegistry`): traduz
  `acp.ErrContextSessionUnavailable` ->
  `ErrPromptsExtSessionUnavailable` (409 do adapter); genéricos
  embrulhados com `errors.Is` preservado. Construtores nil/typed-nil
  seguros: `NewContextSessionPort`, `NewContextSessionOps` (cadeia
  registry->port->`*PromptsExtContextOps` num só ponto).
- `go/internal/acp/context_session_registry_test.go` — 11 testes
  herméticos com fake `LiveSession` (sem processo/rede/userData).
- `go/internal/teamapi/context_session_port_test.go` — 4 testes:
  nil/typed-nil, tradução de sentinel, end-to-end sobre o registry
  REAL com fake session (compact agent/task/channel rotaciona;
  clear faz drop lazy) e gate de anúncio via `WithConvExt`.

## Implementado vs. bloqueado

- **Implementado:** registry completo + port real + cadeia até o
  `PromptsExtContextOps`. Com uma sessão viva (agent, thread), compact
  agent/task/channel rotacionam de verdade (sessão nova estabelecida,
  geração sobe) e clear derruba o contexto — semântica do handoff do
  Bun com o que o cliente Go expõe.
- **Bloqueado (condição de ativação, não produtor fabricado):** turnos
  ainda não adquirem sessões do registry. Sem as linhas do coordenador
  abaixo, toda sessão está ausente: compact -> 409 honesto, reset ->
  no-op. Por isso **nada foi anunciado**: passar `ContextOps` não-nil
  ao `WithConvExt` anuncia `context-compact-v1`/`context-reset-v1`
  (conv_ext.go:256-262) e, com canais, `chat-history-v1` — só deve
  acontecer na mesma mudança que adota o registry no driver.

## Linhas do coordenador (exatas)

Âncoras lidas nesta lane (daemon.go/turns.go atuais). Aplicar TUDO num
commit só — anúncio e produtor andam juntos.

1. `go/internal/daemon/daemon.go`, antes do bloco do `WithConvExt`
   (âncora: o comentário "Conversation extensions (lane conv2): file
   search..." nas linhas 471-473; o `WithConvExt` está em 474-479).
   A factory ESPELHA o closure do `NewClient` (linhas 588-601), senão
   approvals/MCP se desprendem dos turnos via registry:
   ```go
   // Context sessions (lane context_session): live ACP sessions per
   // (agent, thread). The ops below announce compact/reset (+
   // chat-history with channels) — only wired together with the
   // turns adoption in turns.go in this same change.
   contextSessions := acp.NewContextSessionRegistry(acp.ContextSessionRegistryOptions{
       Cwd: cfg.WorkDir,
       Factory: func() acp.LiveSession {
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
       },
   })
   d.contextSessions = contextSessions // campo novo no Daemon (ver 5)
   var contextOps teamapi.ConvExtContextOps
   if ops := teamapi.NewContextSessionOps(contextSessions); ops != nil {
       contextOps = ops // typed-nil: nunca atribuir direto à interface
   }
   ```
2. No mesmo `WithConvExt` (daemon.go:474-479), somar ao deps:
   `ContextOps: contextOps,` (ao lado de `Channels: channelStore,`).
   Efeito: anuncia `context-compact-v1` + `context-reset-v1` e, com
   `Channels` já presente, `chat-history-v1`.
3. No `WithChatHistoryCapabilities` (daemon.go:484-490), somar ao deps
   `ContextOps: contextOps,` (mesma instância; o gate de
   chat_history_caps.go só checa prontidão, linhas 202/687). Sem isto
   o attach do chat-history desanuncia o que o passo 2 anunciou.
4. Adoção nos turnos (arquivo compartilhado, 4 toques):
   - `turns.go` Options (linhas 276-278, junto de `NewClient`): campo
     `Sessions *acp.ContextSessionRegistry`; struct `Driver`
     (linhas 286-293): campo `sessions`; `New` (374-392): atribuir.
     `turnRecord` (346-362): campo `sessHandle *acp.ContextSessionHandle`.
   - `beginTurn` (linha 548, `client := d.newClient()`): substituir por
     acquire quando `d.sessions != nil` —
     `h, err := d.sessions.Acquire(turnCtx, agentID, threadID)`;
     em erro, logar e cair para `d.newClient()` (turno continua
     efêmero; compact segue unavailable até um turno via registry);
     em sucesso, `client, _ := h.Session().(*acp.Client)` (com
     ok-check + fallback) e gravar `sessHandle: h` no record. O resto
     de beginTurn (caps snapshot L550-552, MCP identity L553-556)
     aplica sobre o cliente reutilizado sem mudança — conferir a
     ordem do revoke do MCP identity (risco abaixo).
   - Defer do `runTurn` (linhas 622-630): trocar
     `rec.client.Shutdown()` por
     `if rec.sessHandle != nil { rec.sessHandle.Release() } else { rec.client.Shutdown() }`
     (manter `CancelAllPending`/`ClearTurnContext` antes — estado
     por-turno sobre cliente compartilhado, seguro pelo slot +
     lock por agente).
   - `NewClient` do daemon (588-601) pode ficar como está: vira só o
     fallback do passo acima. `ShutdownAgent` (turns.go:1836) continua
     matando o processo (kill semântico); o client respawn na próxima
     sessão — sem mudança obrigatória, só registro.
5. `daemon.go` shutdown (linhas 1034-1039): entre `d.turns.Close()` e
   `d.acp.Shutdown()`:
   ```go
   if d.contextSessions != nil {
       d.contextSessions.CloseAll()
   }
   ```
   (exige o campo no struct do Daemon, passo 1.)
6. NÃO passar `ContextPort` ao `WithPromptsExt` (daemon.go:618): o
   fluxo de contexto é só via `WithConvExt` (passo 2) — um segundo
   ops criaria um segundo reserve store. O attach atual
   (`UserAnswerTurnProjector: true`) fica como está.

Gate pós-fiação (coordenador): dump de capabilities mostra
`context-compact-v1`, `context-reset-v1`, `chat-history-v1`;
compact num agente com turno via registry responde `{}` e troca o
sessionId (Lookup/gen sobem); boot sem turno ainda responde 409.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/acp/context_session_registry*.go internal/teamapi/context_session_port*.go  # ok
GOMAXPROCS=4 go build ./internal/acp ./internal/turns ./internal/teamapi   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/acp ./internal/turns ./internal/teamapi     # VET_OK
GOMAXPROCS=4 go test ./internal/acp -run TestContextSession -count=1 -v
# PASS — 11 testes, ok 0.065s
GOMAXPROCS=4 go test ./internal/teamapi -run TestContextSession -count=1 -v
# PASS — 4 testes, ok 0.017s
GOMAXPROCS=4 go test ./internal/acp ./internal/teamapi -run TestContextSession -count=1 -race
# PASS — ok acp 1.073s, ok teamapi 1.056s (sem race reports)
GOMAXPROCS=4 go test ./internal/teamapi -run TestPromptsExt -count=1   # ok (vizinho intacto)
```

Cobertura: reuso de sessão viva, slot exclusivo + timeout/cancel,
criação single-flight concorrente, rotação (reset+ensure, gen sobe,
handle velho reconhece geração), falha de rotação aposenta entrada,
reset ausente/lazy, falha de criação sem lixo, Close/EvictIdle/
CloseAll, nil/typed-nil seguros, chaves inválidas; no port: tradução
de sentinel (raw+embrulhado), erro genérico/`context.Canceled`
preservados, e2e registry-real (3 formas de compact + clear),
anúncio via WithConvExt e não-anúncio no caminho nil.

## Capabilities anunciadas / não

- **Não anunciadas por esta lane:** `context-compact-v1`,
  `context-reset-v1`, `chat-history-v1` — rotas já servidas pelo
  conv2/chat_history, produtor (registry+port) criado e testado
  hermético, mas o anúncio só é verdade com a adoção do driver
  (linhas 1-5 do coordenador, mesmo commit). Nenhum attach novo chama
  `setAnnouncedLocked`.
- Anunciam juntas quando o coordenador fiar: compact+reset via
  `WithConvExt` (passo 2), chat-history via passo 3 (gate exige
  store+canais+ContextOps prontos).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane `context_session` (2026-12-09): registry concorrente de sessões
> ACP vivas por (agent, thread) em `acp/context_session_registry.go`
> (acquire/release com slot exclusivo, criação single-flight,
> handoff rotate = ResetSession+EnsureSession no mesmo cliente,
> reset lazy, close/evict-idle, timeouts via ctx) +
> `teamapi/context_session_port.go` implementando o
> `PromptsExtSessionPort` (`NewContextSessionOps`) — a cadeia que
> faltava para `context-compact-v1`/`context-reset-v1` e o gate do
> `chat-history-v1`. Nada anunciado ainda: o driver de turnos segue
> com cliente efêmero por turno; a fiação (registry no daemon +
> adoção Acquire/Release no beginTurn/runTurn + ops no
> WithConvExt/WithChatHistoryCapabilities, mesmo commit) está
> itemizada em `docs/lanes/context_session.md`. Testes herméticos
> verdes (11 acp + 4 teamapi, build/vet limpos, `-race` limpo).

## Riscos/divergências honestas

- **Rotate ≠ compactação com resumo:** a rotação zera o contexto do
  provider (sessão nova vazia). O handoff do Bun também abre thread
  nova, mas salva work steps e mantém orçamento de tokens do motor
  de compactação — contabilidade que este host não tem
  (`context-usage-v1` sem produtor). No fio, as rotas respondem `{}`
  igual; a divergência é semântica de continuidade, registrada aqui.
- **Processos vivos entre turnos:** cada (agent, thread) via
  registry mantém um `opencode acp` até Close/evict — RAM por agente
  como no Bun (cliente long-lived por agente), mas nenhum eviction
  periódico foi fiado (só o método `EvictIdle`); o coordenador pode
  ligar um ticker se a memória apertar.
- **Estado por-turno em cliente reusado:** sinks, turn context,
  modelo e MCP identity são aplicados por turno sobre o mesmo
  cliente. Slot exclusivo + lock por agente serializam, mas o
  `revoke` do MCP identity (turns.go:553-556) foi pensado para
  cliente descartável — o coordenador deve conferir a ordem
  revoke/release na adoção (passo 4).
- **Compact logo após boot:** sem turno via registry ainda, compact
  responde 409 `compactContextUnavailable` — paridade com o Bun (sem
  sessão ativa), mas o app pode ler como falha transitória.
- `Close` de sessão sob holder mata o cliente em uso (documentado no
  método); é para teardown/evict, não para caminho de turno.
- Nenhum arquivo compartilhado tocado; gate completo/commit/dump são
  do orquestrador. Worktree já tinha sujeira de lanes irmãs — intocada.
