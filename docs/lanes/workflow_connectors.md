---
lane: workflow_connectors
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3fab0b7ffdotitrCEQclGWP6
host: pc
updated: 2026-12-09T18:18:43Z
---

# workflow_connectors — relatório da lane

## Início (2026-12-09T18:17:08Z)

- Host: PC (brief da lane; `nproc=16`, worktree `~/Projetos/OpenBot-Server-worktrees/go`, branch `go`). `/sys/class/thermal` existe neste Linux — prevalece o brief explícito `Host: PC` + ciclo focado `gofmt`/`build`/`vet`/`test` (mesma nota das lanes `workflow_wire`/`workflow_producers`).
- Objetivo: entregar no `internal/connectors` os dois adapters que a lane `workflow_wire` pediu (linhas 1–2 do relatório dela), **sem editar nenhum arquivo existente**: `AccessToken()` nil-safe no `GitHubService` e `RoutineResultOptions` no `Registry`, no shape das interfaces locais do teamapi (`WorkflowWireGitHubTokenSource`, `WorkflowWireRoutineResultSource`).
- Skills carregadas: `golang-how-to`, `golang-testing`, `golang-security`.
- Lidos: `AGENTS.md`; `docs/lanes/workflow_wire.md` (inteiro, foco nas linhas do coordenador 1–2) e `workflow_producers.md`; `connectors/github_service.go`, `list_places.go`, `messaging.go` (Registry), `connection_ids.go`, `github.go` (TokenSet); `teamapi/workflow_producers_github.go` (seam `Token`), `workflow_producers_routines.go` (`RoutineResultConnection`, `Options`) e `workflow_wire_adapters.go` (interfaces locais + gating).
- Fatos mapeados:
  - Nenhum `AccessToken()`/`RoutineResultOptions` existe hoje em `internal/connectors` (só os fakes de teste do teamapi) — os métodos são novos, podem morar num arquivo novo do mesmo pacote sem tocar `github_service.go`/`list_places.go`.
  - `connectors` já importa `teamapi` (messaging.go, routes.go, connection_ids.go); o ciclo é só no sentido inverso (teamapi não importa connectors) — daí as interfaces locais em `workflow_wire_adapters.go:217,249`.
  - `GitHubService`: token em `s.token` sob `s.mu`, `s.now()` honra `Now`, `TokenSet.Expired(now)` trata expiry nil como vivo.
  - `Registry`: conexões em `r.connections[platform][workspaceID]` sob `r.mu`; `messagingPlacesFor(ctx, platform, workspaceID)` já despacha slack/discord/telegram com timeout `messagingListPlacesTimeout`; `ensureMessagingConnectionID` minta/adota o id opaco.
  - Armadilha typed-nil (workflow_wire linha 263): `d.connectors.GitHub`/`Messaging` nil tipado atribuído a interface vira interface não-nil — o gating `deps.GitHubToken != nil` anunciaria sem produtor. Os adapters desta lane incluem helpers que convertem typed-nil em interface nil de verdade.
- Próximo: criar `workflow_connectors_exports.go` + `workflow_connectors_test.go` em `go/internal/connectors/`, testar focado, listar as linhas do coordenador no daemon.

## Marco 1 — implementação concluída (2026-12-09T18:20Z)

Arquivos criados (só novos, prefixo `workflow_connectors_` em `go/internal/connectors/`; nenhum arquivo existente tocado):

- `workflow_connectors_exports.go`:
  - `(*GitHubService).AccessToken() string` — método novo em arquivo novo (mesmo pacote): nil-receiver → `""`; sob `s.mu`, token nil/expirado (`s.now()`) → `""`; senão o access token. É o seam `teamapi.WorkflowWireGitHubTokenSource` (assert de compilação no arquivo).
  - `(*Registry).RoutineResultOptions(ctx) ([]teamapi.RoutineResultConnection, error)` — nil-receiver → lista vazia não-nil; ctx nil → Background; snapshot das conexões habilitadas sob `r.mu` (valores copiados, sem ler campo mutável fora do lock), ordena por (platform, workspace) como `messagingListConnections`, id via `ensureMessagingConnectionID`, places via `messagingPlacesFor` com timeout `messagingListPlacesTimeout` por conexão; erro de plataforma → `PlacesFailed=true` naquela linha (nunca erro top-level). É o seam `teamapi.WorkflowWireRoutineResultSource`.
  - `WorkflowGitHubTokenSource(s)` / `WorkflowRoutineResultSource(r)` — convertem typed-nil em interface nil de verdade, para o gating do workflow_wire (`source != nil`) não anunciar capability sem serviço/registry.
- `workflow_connectors_test.go` — testes herméticos (relógio fixo, token fake, `listPlacesRegistry` existente, `fakeDiscordCall` existente; zero rede; asserções de token só por comprimento).

Esta lane **não anuncia capability**: só entrega os métodos; quem anuncia é `NewWorkflowProducerWiring`/`Attach` do teamapi quando o coordenador ligar as fontes no daemon.

## Marco 2 — testes executados (PC, 2026-12-09)

```
gofmt -w internal/connectors/workflow_connectors_{exports,test}.go  # limpo (gofmt -l vazio)
GOMAXPROCS=4 go build ./internal/connectors ./internal/teamapi      # ok
GOMAXPROCS=4 go vet ./internal/connectors ./internal/teamapi        # ok
GOMAXPROCS=4 go test ./internal/connectors/ -run 'TestWorkflowConnectors' -count=1 -v
# PASS 6/6 (0.009s): GitHubAccessToken (nil/sem-token/vivo-sem-expiry/
# vivo-antes/vencido/vence-agora, direto e pela interface),
# GitHubTokenSourceTypedNil, RoutineResultOptions (ordenação
# discord/slack/telegram, PlacesFailed por plataforma, places do
# telegram, ids resolvem e não repetem), RoutineResultOptions-
# DiscordPlaces (fakeDiscordCall; kind não vaza p/ o shape),
# RoutineResultOptionsNilAndEmpty (nil/typed-nil/vazio/ctx nil),
# RoutineResultOptionsDisabledAndNilConn (disabled fora, entrada
# nil pulada, ctx cancelado degrada por linha sem erro top-level)
GOMAXPROCS=4 go test ./internal/connectors/ -run 'TestMessagingListPlaces|TestDecodeDiscordChannels' -count=1  # ok
GOMAXPROCS=4 go test -race ./internal/connectors/ -run 'TestWorkflowConnectors' -count=1                       # ok
GOMAXPROCS=4 go test ./internal/connectors/ -run 'GitHub' -count=1                                             # ok
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowWire' -count=1                                       # ok (sem regressão)
```

## Linhas do coordenador

**Importante:** as linhas 1–2 do relatório da `workflow_wire` (colar `AccessToken()` em `github_service.go` e `RoutineResultOptions` em `list_places.go`) estão **cumpridas por esta lane no arquivo novo** — não colar os snippets nos originais (duplicaria os métodos e quebraria o build). Nenhuma linha em `github_service.go`/`list_places.go` é necessária.

Falta só o attach no daemon (o bloco 3 da `workflow_wire`, com as duas atribuições trocadas pelos helpers typed-nil-safe desta lane). Âncora conferida em 2026-12-09 (lanes concorrentes deslocam números — conferir pelo texto): logo após o bloco `if workflowCipher, cerr := ...` do `WithWorkflowRuns` (termina com `}` na linha 670) e antes de `d.router.AnnounceSubagents()` (linha 671), em `go/internal/daemon/daemon.go`:

```go
	// Workflow producer wiring (lanes workflow_wire +
	// workflow_connectors): concrete adapters over the stores
	// above. Connector sources go through the typed-nil-safe
	// helpers: an absent GitHub/Messaging field must leave
	// workflows-github-v1 / routine-results-v1 unannounced,
	// never announce over a typed nil.
	var githubToken teamapi.WorkflowWireGitHubTokenSource
	var routineResultSource teamapi.WorkflowWireRoutineResultSource
	if d.connectors != nil {
		githubToken = connectors.WorkflowGitHubTokenSource(d.connectors.GitHub)
		routineResultSource = connectors.WorkflowRoutineResultSource(d.connectors.Messaging)
	}
	workflowWiring := teamapi.NewWorkflowProducerWiring(teamapi.WorkflowProducerWiringDeps{
		Store:          workflowStore,
		Router:         d.router,
		Agents:         d.sqlStore,
		Channels:       channelStore,
		Files:          d.files,
		GitHubToken:    githubToken,
		RoutineResults: routineResultSource,
		Runs:           d.workflowProducer,
		AppVersion:     cfg.Version,
		Presence:       cfg.Account != nil,
	})
	d.logf("daemon: workflow producers attached: %v", workflowWiring.Attach(d.router))
```

(`connectors` e `teamapi` já são importados no daemon; `workflowStore`, `channelStore`, `d.sqlStore`, `d.files` são as variáveis locais/campos atuais. Sem este bloco, os métodos desta lane ficam só provados por teste — nada anuncia.)

Restam do relatório da `workflow_wire`, fora do escopo desta lane e inalterados: os blocos 4–6 (bridge de presença no remote/glue) e o inventário (bloco 7). Se o coordenador já tiver colado o bloco 3 verbatim da `workflow_wire`, basta trocar as duas atribuições `githubToken = d.connectors.GitHub` / `routineResultSource = d.connectors.Messaging` pelos helpers acima.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane workflow_connectors (2026-12-09): os dois métodos que faltavam em `connectors` para a lane `workflow_wire` ligar GitHub e routine-results — `(*GitHubService).AccessToken()` nil-safe (token vivo ou `""` quando desconectado/vencido) e `(*Registry).RoutineResultOptions` nil-safe (conexões habilitadas em ordem (platform, workspace) com places ao vivo via `messagingPlacesFor`, `PlacesFailed` por plataforma), mais os helpers `WorkflowGitHubTokenSource`/`WorkflowRoutineResultSource` que convertem typed-nil em interface nil para o gating não anunciar sem produtor. Métodos em arquivo novo `workflow_connectors_exports.go` (nenhum arquivo existente tocado); testes herméticos verdes (`TestWorkflowConnectors*`, race limpo). Falta só o bloco de attach no daemon listado no relatório da lane.

## Riscos/divergências honestas

- Sem o bloco do daemon, nada muda em runtime: os métodos existem e são testados, mas `workflows-github-v1`/`routine-results-v1`/`workflows-chats-v1` seguem não anunciadas (degradação honesta, como a `workflow_wire` previu).
- `AccessToken()` devolve o segredo cru ao chamador (necessário para o header `Authorization` do produtor): o contrato documentado é nunca logar; os testes asseram só por comprimento.
- `RoutineResultOptions` faz um lookup de places síncrono por conexão habilitada (timeout de 15s cada, o mesmo do `messaging_list_places`): com muitas conexões lentas a rota `options` demora a soma dos timeouts — mesmo custo/padrão do Bun, sem paralelismo inventado.
- Entrada nil no mapa de conexões e conexão disabled são puladas (o `messagingListConnections` existente panica com entrada nil — divergência deliberada e mais segura só neste seam novo).
- Duplicação consciente: a enumeração (enabled + sort) espelha `messagingListConnections`; extrair helper comum mexeria em `list_places.go` (fora do escopo desta lane).

## Bloqueios

- (nenhum)
