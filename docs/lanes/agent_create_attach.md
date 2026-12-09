---
lane: agent_create_attach
status: in_progress
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
host: pc
updated: 2026-12-09T15:17:13-03:00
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
- [x] gofmt + build focados OK; teste focado: 1ª corrida só com as 2 asserções de layout erradas (assign sem seção = `unassigned`, não persiste em `agentAssignments` — semântica do extras confirmada em `folders.go:600-621`); asserções corrigidas p/ provar a semântica real. Re-corrida final bloqueada momentaneamente por arquivo de outra lane em edição (`browser_view_caps.go:207` redeclara `BrowserViewViewportQuery`, untracked, fora do escopo) — aguardando a lane dona corrigir p/ o verde final; nenhum arquivo alheio foi tocado.

## Desenho (decidido na leitura)
- `teamapi` NÃO importa `internal/turns` (turns importa teamapi — ciclo). O sender vira seam local `AgentCreateAttachSender` com a assinatura exata de `(*turns.Driver).SendMessageToThread`; o coordenador passa `d.turns`.
- `ThreadResolver` explícito (`RequireAgent`); fallback: `Store` que implemente `RequireAgent` (o `*SQLStore` do daemon implementa). Thread vazia cai para `agentID` (paridade com o snippet aprovado da lane `agent_create`).
- Precedência sempre explícito > derivado > fallback extras; nil tipado (interface) tratado como nil via reflect (padrão `direct_wire_attach.go`).
- Zero value seguro: `Attach` sem Store/Welcome registra a rota e anuncia nada (via `WithAgentCreateCapabilities`), sem panic; router nil → nil.

## Entregue
- (preencher ao concluir)

## Testes executados
- (preencher ao concluir; comandos focados em `go/`, `GOMAXPROCS=4`)

## Anunciadas?
- (preencher ao concluir)

## Linhas do coordenador (daemon)
- (âncora atual: `go/internal/daemon/admin.go` linhas 291-296, `attachedAgentTail` + log; bloco exato no relatório final)

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- (preencher ao concluir)

## Riscos/divergências honestas
- (preencher ao concluir)
