---
lane: wf_misc
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T12:00:00-03:00
---

# Lane wf_misc — satellites de workflow restantes

Objetivo: fechar MISSING `workflows-github-v1`, `workflows-chats-v1`,
`workflows-channels-v1`, `workflows-answers-v1`, `workflows-agent-files-v1`,
`workflows-portable-v1`, `workflows-step-settings-v1`, `workflow-presence-v1`.
Somente arquivos novos `go/internal/teamapi/wf_misc_*`. Sem editar
`wf_satellites*.go`, `workflows*.go`, `daemon*.go`, `go.mod`.

Host: brief diz PC; `nproc=16`, worktree PC
`/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
`/sys/class/thermal` existe só com cooling_devices (sem thermal_zone temp)
neste PC — tratado como PC conforme brief; testes focados liberados.

## Marco 0 — início (2026-12-09)
- [x] env detectado, skills golang-how-to/testing/safety/context carregadas
- [x] relatório criado antes de codar
- [ ] auditoria contratos (fork @5221b9a) + Bun produtor-por-capability
- [ ] leitura Go existente wf_satellites/workflows + seams (answers store, outputs, agent files)
- [ ] implementação wf_misc_* + testes herméticos
- [ ] gofmt/build/vet/test focado

## Auditoria produtor-por-capability (fork @5221b9a)

Gate Bun (`team-api-server.ts` #servedCapabilities): presence/agent-files/
answers/channels anunciam iff `workflows !== undefined`; chats iff
`workflows && admin.routineResults`; github iff `workflows.github`;
portable iff `workflows.files`; step-settings iff `workflows`.

1. **workflows-step-settings-v1** — rota `POST /v1/workflows/step-settings`
   {stepId} → {settings, sources} (route-workflows.ts:410). Produtor Bun:
   `Workflows.stepSettings` lê a linha do step (run-store `settings_json`/
   `sources_json`, migração 0066). Go: colunas existem no schema
   (`workflows_runs_store.go:228`) mas `workflowStepSelect` não as lê e o
   engine nunca escreve (NULL). **Decisão: rota real lendo as colunas via
   query própria + visibilidade (detail hidden-agent) + validação do codec;
   ANUNCIA** (produtor = linha persistida; writer é gap do engine, doc.).
2. **workflows-portable-v1** — rota `POST /v1/workflows/export` {workflowId}
   → {text, assets, problem}. Produtor Bun: `WorkflowFileExporter.source`
   (`workflow-file-export.ts` + `encodeWorkflowFile` 640 linhas em
   contracts/ipc-workflow-file.ts) sobre agentes/canais/attachments.
   Go: **não existe exporter**. Decisão: seam `WorkflowPortableExporter` +
   handler gated; sem seam a rota é declarada sem handler (400 honesto) e
   **NÃO anuncia**.
3. **workflows-github-v1** — 4 rotas (catalog/options admin; history;
   run-last-event). Produtores Bun: `WorkflowGitHubDirectory` (github-rest
   sobre token do connector), `github.history` (store 0049: deliveries+
   runs), `githubLastEvent` (GitHub API recentEvents + begin run).
   Go: `connectors.GitHubService` tem Status/Repositories mas sem
   labels/people, sem ledger de deliveries, sem recentEvents por trigger.
   Decisão: seam `WorkflowGitHubDirectory` (4 métodos) + handlers gated;
   **NÃO anuncia** até o coordenador adaptar serviço+store reais.
4. **workflow-presence-v1** — sem rotas HTTP; controle/evento WebRTC
   (`workflow-spot`/`workflow-spot-changed`). Produtor Bun:
   `WorkflowPresenceRelay` (snapshot no join, broadcast, stale 30s,
   recheck de visibilidade). Go: nenhum tratamento de spot no bridge.
   Decisão: hub puro portado (validate/decode + relay síncrono com clock
   injetável) em `wf_misc_presence.go`; def registrada **não anunciada**
   até o bridge ligar controles — anunciar agora seria falso.
5. **workflows-chats-v1** — marker sem rotas. Cliente usa para listar
   chats telegram/slack via routine-results options (places).
   Go: routine-results **não existe** → def não anunciada; condição de
   ativação = rotas routine-results + workflows.
6. **workflows-channels-v1** — marker; cliente lista canais do time via
   channels API. Go: `WithChannels` anunciado (channel-chats-v1 etc.).
   **ANUNCIA** (route-less def, precedente browser_empty) quando workflows
   attachado — paridade com gate Bun.
7. **workflows-answers-v1** — marker; features de answer-fields sobre
   payloads workflows-v1. Go: derivação de respostas existe
   (`wf_answers_store.go` + checks em wf_satellites). **ANUNCIA** com
   workflows attachado; dado roda nas rotas de run/step existentes.
8. **workflows-agent-files-v1** — marker; feature de arquivos de agente
   nos steps. Go: engine+satellites assentam steps com outputs/files
   (turns answer_files + outputs ledger). **ANUNCIA** com workflows —
   mesmo fundamento de #7; se o coordenador preferir gate mais estrito,
   1 linha (ver relatório final).

## Marco 2 — implementação concluída (2026-12-09)

Arquivos criados (só novos, prefixo `wf_misc_`):
- `go/internal/teamapi/wf_misc_caps.go` — consts das 8 capabilities +
  6 rotas; `WithWorkflowMisc` (attach idempotente, padrão WithWorkflows);
  handler step-settings (lê `settings_json`/`sources_json`, valida codec:
  ≤32 entradas, nomes ≤64, valores bool/número-finito/string ≤20k, fontes
  ≤400); seam+handler portable (`WorkflowPortableExporter`, revalida
  bounds); seam+handlers github (`WorkflowGitHubDirectory`, catalog/options
  admin via Route.Admin, run-last-event com clip 2000 steps/32k); markers.
- `go/internal/teamapi/wf_misc_presence.go` — tipos do contrato
  workflow-presence-v1, `DecodeWorkflowSpotInput` (normaliza closed→nulls,
  coords ≤1e7) e `WorkflowPresenceHub` (relay síncrono portado: snapshot
  no join, broadcast, dedupe+keepAlive, denied/recheck, leave, sweep stale
  30s, clear; clock injetável p/ teste).
- `go/internal/teamapi/wf_misc_test.go` — 6 testes herméticos (TempDir via
  store real, fakes de seam, zero rede).

### Capabilities anunciadas (4) vs não (4)
- **Anunciadas**: `workflows-step-settings-v1` (rota+produtor=linhas do
  step store+teste), `workflows-channels-v1`, `workflows-answers-v1`,
  `workflows-agent-files-v1` (markers route-less, gate Bun = workflows;
  dados rodam em channels API e nas rotas de run/step já servidas).
- **Não anunciadas** (def registrada, Announced=false):
  `workflows-portable-v1` (sem exporter portado), `workflows-github-v1`
  (sem directory/ledger/recentEvents reais), `workflows-chats-v1` (sem
  produtor routine-results), `workflow-presence-v1` (hub pronto, transporte
  WebRTC não ligado). Condições de ativação no cabeçalho de wf_misc_caps.go.

### Testes executados (PC)
```
GOMAXPROCS=4 go build ./internal/teamapi/                                   # ok
GOMAXPROCS=4 go vet ./internal/teamapi/                                     # ok
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWfMisc' -count=1         # ok (0.027s)
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflow|TestWfSatellite|TestWfStore|TestWfMisc' -count=1  # ok (0.617s, sem regressão)
```
Cobertura: step-settings happy/null/404/corrompido-500; portable
400-sem-seam/200-com-seam/404; github 400-sem-seam/200s/403-member/clip-32k;
markers anunciadas×não + idempotência; decode presence (7 casos); hub
(snapshot/broadcast/dedupe/denied+recheck/leave/stale-sweep).

## Marco 1 — auditoria concluída (2026-12-09)
- [x] contratos lidos (8 arquivos, fork @5221b9a)
- [x] produtores Bun mapeados (route-workflows.ts, dependencies.ts,
      workflows.ts backend, workflow-answers.ts, workflow-file-export.ts,
      workflow-presence-relay.ts, #servedCapabilities)
- [x] seams Go mapeados (run-store colunas, answers store, outputs ledger,
      connectors.GitHubService, daemon wiring)

## Linhas do coordenador

### 1. Attach (única fiação imediata)
Arquivo `go/internal/daemon/daemon.go`, após o bloco
`d.router.WithWorkflowFolders(...)` (termina na linha 508 `})`
no estado atual — conferir pela âncora de texto), antes do
comentário `// Workflow media:`:

```go
	// Workflow satellites (lane wf_misc): step-settings reads
	// the persisted step row; channels/answers/agent-files
	// markers announce with workflows; portable/github seams
	// stay nil until their producers land (honest 400 routes).
	d.logf("daemon: wf_misc attached: %v", d.router.WithWorkflowMisc(teamapi.WorkflowMiscDeps{
		Store: workflowStore,
	}))
```

### 2. Portable (quando o exporter for portado)
Na mesma chamada, preencher `Portable:` com o adaptador sobre
`encodeWorkflowFile` (contrato 640 linhas) + agents/channels/
attachments do daemon. A capability anuncia sozinha (handler +
Announced derivam de `Portable != nil`).

### 3. GitHub (quando directory+ledger existirem)
Preencher `GitHub:` com adaptador: Catalog/Options sobre
`connectors.GitHubService` (+ labels/people via API), History
sobre o ledger 0049 (ainda não portado), RunLastEvent sobre
recentEvents + begin do engine de runs. Anuncia sozinha com o seam.

### 4. Presence (quando o bridge ligar spot controls)
Criar `teamapi.NewWorkflowPresenceHub(canView)` no daemon, ligar
`DecodeWorkflowSpotInput`→`Update`/`Leave`/`Recheck`/`Sweep` no
bridge, e virar a def `WorkflowPresenceCapability` para
Announced=true (1 linha em wf_misc_caps.go ou setter do coordenador).

### 5. Chats (quando routine-results existir)
Virar `WorkflowsChatsCapability` Announced=true (gate Bun:
workflows && routineResults) na mesma alteração que entregar as
rotas routine-results.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- Lane wf_misc (2026-12-09): satellites de workflow fechados com
  honestidade — step-settings servido sobre as colunas do run-store
  (writer do engine ainda pendente) e markers channels/answers/
  agent-files anunciados; portable/github/chats/presence com seams
  tipados e announcement gateados nos produtores reais (exporter,
  ledger GitHub, routine-results, transporte spot). Presence hub
  portado e testado, aguardando fiação do bridge.

## Riscos/divergências honestas
- Step-settings lê colunas que o engine ainda não escreve: respostas
  são nulls fiéis ao store, mas a UI que espera settings preenchidos
  (answer-fields persistidos pelo motor) só os verá quando o writer
  do engine (keepAgentAnswer) for portado.
- Visibilidade do step-settings/portable/history simplificada ao
  modelo Go (detail visível + agent do step oculto = 404); Bun checa
  agentIds do grafo do run e nível manage/chat — divergência inert
  enquanto o host não modela níveis por membro.
- Hub de presence publica na hora (sem throttle de 40ms do Bun) e
  expira stale só no Sweep; relógio/broadcast fiéis ao relay.
- GitHub handler valida bounds do codec sobre o seam; seam que
  responder fora do contrato vira 500 host_error, nunca dado fabricado.
