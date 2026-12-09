---
lane: agent_create_attach
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T15:21:25-03:00
---

# Lane agent_create_attach — relatório

## Início
- Host PC (briefing PC; `deivihome` x86_64, nproc=16, worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`) — `/sys/class/thermal` existe neste PC, mas é host desktop, não o celular: testes focados liberados conforme briefing.
- Skills carregadas: golang-how-to, golang-testing, golang-context (golang-database citada no brief; o wiring não toca SQL direto — delega ao `SQLStore`/`AgentCreateStore` existentes).
- Escopo: apenas arquivos novos `go/internal/teamapi/agent_create_attach_*`; não editar `agent_create.go`, `admin.go`, `daemon*.go`, `go.mod` nem existentes.
- Objetivo: helper `AgentCreateWiring` (deps injetáveis) que monta `AgentCreateDeps` — Store/Welcome explícitos, `SendInitial` derivado via `RequireAgent`+`SendMessageToThread`, `OnLayoutAssign` derivado de extras, `OnCreated` de `emitAgentsChanged` (via func injetável/`Extras.OnAgentsChanged`), `AgentsRoot=userData/agents` — e `Attach(router)` delegando a `WithAgentCreateCapabilities`, para chamar **depois** de `attachedAgentTail` em `daemon/admin.go`. Anuncia só com Store+Welcome (regra já vive em `WithAgentCreateCapabilities`); sem welcome, nada anuncia.

## Marcos
- [x] Início + relatório criado
- [x] Leitura: relatório `agent_create.md`, `agent_create.go` (deps/announce), `agent_tail_caps.go`, `daemon/admin.go` (âncora linhas 291-296), `turns.Driver.SendMessageToThread`, `SQLStore.RequireAgent`, `extras.Service`
- [x] agent_create_attach_wiring.go
- [x] agent_create_attach_test.go
- [x] gofmt/build/vet/test focados executados e verdes (abaixo). Nota: a árvore compartilhada teve churn de outras lanes durante a sessão (`browser_view_caps.go`, `internal/acp` quebrados intermitentemente); o verde final foi obtido com a árvore no estado atual, sem tocar arquivo alheio.

## Desenho (decidido na leitura)
- `teamapi` NÃO importa `internal/turns` (turns importa teamapi — ciclo). O sender vira seam local `AgentCreateAttachSender` com a assinatura exata de `(*turns.Driver).SendMessageToThread`; o coordenador passa `d.turns`.
- `ThreadResolver` explícito (`RequireAgent`); fallback: `Store` que implemente `RequireAgent` (o `*SQLStore` do daemon implementa). Thread vazia cai para `agentID` (paridade com o snippet aprovado da lane `agent_create`).
- Precedência sempre explícito > derivado > fallback extras; nil tipado (interface) tratado como nil via reflect (padrão `direct_wire_attach.go`).
- Zero value seguro: `Attach` sem Store/Welcome registra a rota e anuncia nada (via `WithAgentCreateCapabilities`), sem panic; router nil → nil.

## Entregue
- `go/internal/teamapi/agent_create_attach_wiring.go` (376 linhas) — `AgentCreateWiring` + `NewAgentCreateWiring(AgentCreateAttachDeps)` + `Attach(*Router) []string` (delega a `WithAgentCreateCapabilities`; router nil → nil). Derivação explícito > derivado > fallback extras: `SendInitial` via `RequireAgent`+`SendMessageToThread` (timeout 0, thread vazia → agentID), `OnLayoutAssign` via `AgentCreateLayoutAssigner` sobre `Extras.Layout/AgentExists/KnownAgentIDs`, `OnCreated` de `OnAgentsChanged` (explícito, senão `Extras.OnAgentsChanged`), `AgentsRoot` = `<UserData>/agents`. Seams locais `AgentCreateAttachSender`/`AgentCreateAttachThreadResolver` (ciclo de import impede importar `internal/turns`); nil tipado tratado como nil (reflect, padrão `direct_wire_attach.go`); `Defaults`/`Registry` passam direto.
- `go/internal/teamapi/agent_create_attach_test.go` (585 linhas) — 8 testes herméticos (19 subtestes): derivação de SendInitial (thread, fallback vazio, erros, precedências, store-resolver, ausência → nil), AgentsRoot, OnCreated, OnLayoutAssign sobre extras (semântica real: assign sem seção = placement `unassigned`, prova via limpeza de assignment semeado), nil tipados, zero-value, attach após `agent_tail` ponta a ponta (anúncio final, workspace sob `<userData>/agents`, layout consultado, welcome vs SendInitial), sem-welcome não anuncia.

## Testes executados (PC, `GOMAXPROCS=4`, em `go/`)
- `gofmt -w` nos 2 arquivos → ok (sem diff pendente).
- `go build ./internal/teamapi` → **OK**.
- `go vet ./internal/teamapi` → **OK** (limpo na corrida final).
- `go test ./internal/teamapi/ -run 'TestAgentCreateAttach' -count=1 -v` → **PASS** (8/8 topo, incl. ordem pós-`agent_tail` e sem-welcome).
- `go test ./internal/teamapi/ -run 'TestAgentCreate' -count=1` → **ok** (cobre também a suíte da lane `agent_create`, sem regressão).

## Anunciadas?
Só com Store+Welcome via `Attach`: `agent-create-model`, `agent-create-operation-v1`, `agent-welcome-v1`, `queue-welcome-v1` (regra herdada de `WithAgentCreateCapabilities`, provada nos testes da lane anterior e nos desta: após `agent_tail` sem produtor, só este attach anuncia as 4). Sem welcome: **nenhuma** (teste `TestAgentCreateAttachWithoutWelcomeAnnouncesNothing`); zero wiring: nenhuma + rota 400 honesto.

## Linhas do coordenador (daemon)
Em `go/internal/daemon/admin.go`, **logo após** o bloco `attachedAgentTail` (linhas 291-296; âncora: `d.logf("daemon: agent tail attached: %v", attachedAgentTail)`), inserir antes do bloco `attachedAudit`:

```go
	// Agent creation (lane agent_create_attach): POST /v1/agents
	// producer mounted over the daemon's store/turns/extras.
	// Runs after agent_tail so its create-model/create-operation
	// ruling is superseded by this route-owning attach; announces
	// the create + welcome capabilities only with store+welcome.
	createWiring := teamapi.NewAgentCreateWiring(teamapi.AgentCreateAttachDeps{
		Store:           d.sqlStore,
		Welcome:         d.turns,
		Sender:          d.turns,
		Extras:          svc,
		KnownAgentIDs:   d.knownAgentIDs,
		OnAgentsChanged: d.emitAgentsChanged,
		UserData:        d.userData,
	})
	if attachedCreate := createWiring.Attach(d.router); len(attachedCreate) > 0 {
		d.logf("daemon: agent create attached: %v", attachedCreate)
	}
```

Compatibilidade conferida: `d.turns` é `*turns.Driver` (daemon.go:94) e satisfaz `AgentWelcomeDriver` (`DeliverWelcome`+`SkipWelcome`, turns/welcome_naming.go:197,394) e o seam `AgentCreateAttachSender` (`SendMessageToThread`, turns/turns.go:1085); `d.sqlStore` satisfaz `AgentCreateStore` + fallback `RequireAgent`; `svc` já está em escopo; `d.knownAgentIDs`/`d.emitAgentsChanged` têm as assinaturas exatas. Não passar `CreateProducer`/`WelcomeDriver` ao attach do `agent_tail` por este fluxo (anúncio duplicado — este `Attach` é o único anunciante das 4, como já anotava a lane `agent_create`).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- Lane `agent_create_attach`: helper `AgentCreateWiring` em `teamapi` que monta o `AgentCreateDeps` de `WithAgentCreateCapabilities` sobre os produtores do daemon (SendInitial derivado via `RequireAgent`+`SendMessageToThread`, `OnLayoutAssign` sobre extras, `OnCreated` de `emitAgentsChanged`, `AgentsRoot=<userData>/agents`), com precedências explícito>derivado, guard de nil tipado e ordem de attach após `agent_tail` em `AttachAdmin`. Testes focados verdes (8 herméticos: derivação, nil tipado, zero-value, attach ponta a ponta, sem-welcome não anuncia); fiação é 1 bloco no `AttachAdmin` (linhas no relatório da lane).

## Riscos/divergências honestas
- **Ordem é contrato**: se o coordenador chamar antes do `agent_tail`, o tail não anuncia create-model/operation (sem rota na sua vez) — comportamento ainda correto (este attach anuncia as 4), mas a ordem documentada é após `agent_tail`; inversamente, passar `CreateProducer` ao tail anunciaria duplicado (inócuo no set, confuso no log).
- `KnownAgentIDs` do extras é snapshot de attach (`admin.go:49`); o snippet do coordenador passa o explícito `d.knownAgentIDs` (fresco) justamente por isso. O fallback extras lê o campo ao vivo, mas o valor continua o do boot.
- Hook de layout é o placement `unassigned` (semântica do `AgentCreateLayoutAssigner` existente) e best-effort (erro ignorado pelo service) — paridade com a decisão da lane `agent_create`; agente novo aparece por normalização do roster nos reads.
- Sem sender/resolver, `SendInitial` fica nil e a mensagem inicial de peers sem claim de welcome não é entregue (gap create-only herdado e documentado, nunca fabricado). Sem welcome driver, nada é anunciado mas a rota cria via `SendInitial` quando wired.
- Fallback thread-vazia → `agentID` preserva o snippet aprovado da lane anterior; p/ agente recém-criado o `RequireAgent` já devolve a thread estável `openbot-thread-<id>`.
- Chamadas repetidas a `Attach` re-registram o handler e (com `Registry` nil) resetam o dedupe em memória — chamar uma vez no boot, como o attach subjacente documenta.
- Seam local do sender existe por causa do ciclo `turns → teamapi`: se a assinatura de `SendMessageToThread` mudar, a fiação quebra em compile no daemon (falha cedo, desejável).
