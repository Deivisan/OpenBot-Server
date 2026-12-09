---
lane: agent_create
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T15:15:12-03:00
---

# Lane agent_create — relatório

## Início
- Host PC (nproc=16, worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`), apesar de `/sys/class/thermal` existir no PC — briefing manda PC, testes focados liberados.
- Skills carregadas: golang-how-to, golang-database, golang-testing, golang-safety.
- Escopo: apenas arquivos novos `go/internal/teamapi/agent_create_*`; não editar `agent_*.go`, `sqlstore.go`, `teamapi.go`, `daemon*.go`, `go.mod`.
- Objetivo: caller de criação de agente p/ destravar `agent-create-operation-v1`, `agent-welcome-v1`, `agent-create-model`, `queue-welcome-v1` (se contrato existir no pin 5221b9a).

## Marcos
- [x] Início + relatório criado
- [x] Leitura inventário §agents/§10, contratos fork, Bun route-agents/agent-service, Go existente
- [x] agent_create.go
- [x] agent_create_test.go
- [x] gofmt/build/vet/test focados executados (resultados abaixo)

## Entregue
- `go/internal/teamapi/agent_create.go` — decoder da rota (validadores do Bun `agentCreate` + codecs create-model/operation), `AgentCreateStore` seam + verbos `InsertCreatedAgent`/`DeleteCreatedAgent` no `SQLStore` (INSERT em `projection_agents` newest-first + linha inicial em `projection_threads`, cap 500 na tx, tudo parametrizado), `AgentCreateService` (dedupe operationId via registry existente, mkdir workspace 0700, resolução de modelo, welcome via `AgentWelcomeDriver` quando o peer reclama `agent-welcome-v1`, `SendInitial` opcional p/ não-welcome, rollback+hook `agents-changed` em falha de entrega), adapter `AgentTailCreateProducer`, helper de layout `AgentCreateLayoutAssigner`, e `WithAgentCreateCapabilities` (registra POST /v1/agents; anuncia os 4 só com Store+Welcome).
- `go/internal/teamapi/agent_create_test.go` — 11 testes herméticos (SQLite TempDir via fixture existente, welcome/sender fakes, zero rede).

## Testes executados (PC, GOMAXPROCS=4, em `go/`)
- `go test ./internal/teamapi/ -run 'TestAgentCreate' -count=1 -v` → **PASS** (11 testes: welcome flow 201/shape/persistência/ordem, 12 subtestes de decode-400, dedupe replay+sender-scoped, duplicado concorrente espera o owner, sem-claim usa SendInitial, sem-welcome não anuncia, sem-store 400 honesto, rollback em falha de welcome, 4 defaults de modelo, hook layout+adapter producer, cap 409).
- `go build ./internal/teamapi ./internal/queue` + `go vet` nos dois → **OK**.
- `go test ./internal/queue/ -count=1` → **ok**.
- `go test ./internal/teamapi/ -count=1` (suíte da package) → 1 FAIL flaky alheio: `TestChannelMemoriesCRUDRoundTrip` (empate de timestamp em ordenação, outra lane) — passa 3/3 isolado; nenhum teste agent_create/welcome falha. (Numa corrida anterior a suíte nem compilou por arquivo em edição de outra lane, `browser_secret_registry.go:565`; corrigido pela lane dona.)

## Anunciadas?
Só com Store+Welcome ligados via `WithAgentCreateCapabilities`: `agent-create-model`, `agent-create-operation-v1`, `agent-welcome-v1`, `queue-welcome-v1`. Sem welcome: nenhuma (teste cobre). Sem store: nenhuma + rota 400 honesto.

## Linhas do coordenador (daemon)
Em `go/internal/daemon/admin.go`, logo após o bloco `attachedAgentTail` (linhas 291-296; âncora: `d.logf("daemon: agent tail attached: %v", attachedAgentTail)`), inserir:

```go
	// Agent creation (lane agent_create): POST /v1/agents producer.
	// Announces create-model/operation + welcome pair only with
	// the store and the turns welcome driver wired.
	attachedCreate := d.router.WithAgentCreateCapabilities(teamapi.AgentCreateDeps{
		Store:   d.sqlStore,
		Welcome: d.turns,
		SendInitial: func(ctx context.Context, agentID, text string) error {
			threadID, err := d.sqlStore.RequireAgent(ctx, agentID)
			if err != nil {
				return err
			}
			if threadID == "" {
				threadID = agentID
			}
			_, _, _, err = d.turns.SendMessageToThread(ctx, agentID, threadID, text, 0)
			return err
		},
		OnLayoutAssign: teamapi.AgentCreateLayoutAssigner(svc.Layout, svc.AgentExists, func() []string { return d.knownAgentIDs() }),
		OnCreated:      func(ctx context.Context, agentID string) { d.emitAgentsChanged() },
		AgentsRoot:     filepath.Join(d.userData, "agents"),
	})
	d.logf("daemon: agent create attached: %v", attachedCreate)
```

Notas: `AttachAdmin` já roda depois de `WithWelcomeNaming` (daemon.go:630 vs 978). Não passar `CreateProducer`/`WelcomeDriver` ao `WithAgentTailCapabilities` por este fluxo (duplicaria o anúncio; este attach já anuncia os 4). `SendMessage` (sem thread) NÃO serve p/ agente recém-criado: exige task viva no registry, que esta lane não insere (ver riscos).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- Lane `agent_create`: caller POST /v1/agents no host Go (decoder do codec create-model/operation, INSERT newest-first em projection_agents + thread inicial, dedupe operationId sender-scoped, welcome via DeliverWelcome quando o peer reclama agent-welcome-v1, rollback em falha de entrega) + `WithAgentCreateCapabilities` anunciando `agent-create-model`/`agent-create-operation-v1`/`agent-welcome-v1`/`queue-welcome-v1` só com store+welcome. Testes focados verdes (11 herméticos); fiação é 1 bloco no `AttachAdmin` (linhas no relatório da lane).

## Riscos/divergências honestas
- **Sem linha no registry de tasks** p/ a thread inicial (espelha `rotateThread`, escopo do brief = projection_agents+layout): a 1ª thread não aparece em tasks até existir task; `SendMessage` sem thread não serve p/ agente novo (snippet acima usa `SendMessageToThread`). Follow-up sugerido: inserir registry row (origin user/title_source auto, cf. `CreateTaskAutoTitled`) se o app exigir a task inicial.
- **Defaults de modelo injetáveis**, não o endpoint-picker do Bun (#assignNewAgentModel lê endpoints disponíveis): descriptor defaults do pin p/ 6 providers + `AgentCreateDefaults` do coordenador + fallback `opencode/big-pickle`.
- **Dedupe só em memória** (registry existente): restart esquece chaves commitadas — replay pós-restart cria agente novo (janela do Bun também expira; recibo durável exigiria tabela própria).
- **Sem sender ligado, initialMessage não é entregue** (criação create-only documentada) — produção deve ligar Welcome (turns) e/ou SendInitial conforme o snippet.
- Cap do roster responde 409 (Bun: falha de lifecycle 500).
- `AgentsRoot` vazio gera workspacePath relativo `agents/<id>` sem mkdir; produção passa `userData/agents`.

## Achados
- Pin `5221b9a` confere. Contratos: `agent-create-operation-v1.ts` = só decoder `operationId` UUIDv4 (request-side, rota `POST /v1/agents`); `agent-welcome-v1.ts` = marker sem rotas; `queue-welcome-v1.ts` = flag `welcome:true` em snapshot (throws se != true); `agent-create-model` = codec em `isAgentCreateRoute` (POST /v1/agents) preservando provider/model/reasoningEffort (v4–v8 adapters).
- Bun `route-agents.ts:256-265`: POST /v1/agents -> `agentCreate(body)` (request-helpers:504: avatarSeed/avatarHue obrigatórios, description string<=2000, name/initialMessage required trimmed, provider/model/effort validados se presentes, operationId string) -> `createAgent(input, undefined, undefined, memberSender, welcome=capabilities.has(agent-welcome-v1))` -> 201 AgentSummary.
- Bun `agent-service.ts:4009-4095`: dedupe por operationId (mailbox receipt + pending), `#createAgent`: trim/valida initialMessage, `#store.createAgent` (agent-store:366: id `agent-<uuid>`, unshift na lista, mkdir workspace 0700, defaults codex/gpt-6-luna/low/access full/preview "No messages yet"/threadId null), prepare workspace, `#assignNewAgentModel`, `ensureThreadId` (stable `openbot-thread-<agentId>`), `#sendUserMessage(welcome)`; falha após criar -> rollback deleteData + `agents-changed`.
- Go já tem: decoder+dedupe `DecodeAgentExtCreateOperation`/`AgentExtCreateOperationRegistry` (agent_ext.go:1614+), `AgentTailDecodeCreateModel` + seam `AgentTailCreateProducer` (agent_tail_caps.go:275,329), gates em agent_tail/agent_events (anunciam create-model/operation só com producer+handler), `AgentWelcomeDriver`+projeções (welcome_naming.go), `turns.Driver.DeliverWelcome`/`IsWelcomePending`, `queue.Lifecycle.WelcomeCapabilities`. Falta só o caller POST /v1/agents + INSERT.
- Evento: não existe evento `agent-create-operation` no Bun; o pós-create é `agents-changed` (daemon `emitAgentsChanged`). Welcome pendente aparece via projeções queue-welcome existentes.
- Layout: Bun create NÃO toca sidebar layout (assign é do saveProfile); agente novo entra no layout por normalização do roster (KnownAgentIDs live). Lane entrega hook opcional `OnLayoutAssign` best-effort.
- Defaults modelo: Bun descriptor table (codex gpt-6-luna, claude claude-haiku-5-5, grok grok-4.7, inception mercury-3, deepseek deepseek-v4-pro, openrouter anthropic/claude-sonnet-5.5, resto ""); fallback da lane: deps.DefaultModel ou `opencode/big-pickle` (FREE_TIER_MODEL_IDS no pin) p/ provider opencode sem default — documentado, injetável pelo coordenador.
