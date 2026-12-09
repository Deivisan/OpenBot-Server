---
lane: workflow_attach
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3f81264ffebWAZ0TgDm0x0Ya
host: pc
updated: 2026-12-09T18:21:54Z
---

# workflow_attach — relatório da lane

## Início (2026-12-09T18:20:08Z)

- Host: PC (brief explícito; `nproc=16`, worktree `~/Projetos/OpenBot-Server-worktrees/go`, branch `go` @ `f9d7b40`). `/sys/class/thermal` existe neste Linux — prevalece o brief `Host: PC` + ciclo focado `gofmt`/`build`/`vet`/`test` (mesma nota das lanes `workflow_wire`/`workflow_connectors`/`workflow_producers`).
- Objetivo: helper `NewWorkflowDaemonWiring` em arquivos novos `go/internal/teamapi/workflow_attach_*.go` que recebe os stores concretos do daemon (`*SQLStore`, `*files.Store`, `*ChannelStore`, workflow store), token GitHub e routine-result source locais, app version/timezone, e monta `NewWorkflowProducerWiring(...).Attach` — sem editar `workflow_wire_*.go`, `workflow_producers_*.go`, `daemon*.go` nem nenhum arquivo existente.
- Skills carregadas: `golang-how-to`, `golang-testing`, `golang-context`.
- Lidos: `AGENTS.md`; relatórios `workflow_wire.md` (inteiro), `workflow_connectors.md`, `workflow_producers.md`; `teamapi/workflow_wire_adapters.go` (`WorkflowProducerWiringDeps`, gating, adapters nomeados), `workflow_producers_caps.go` (`WithWorkflowProducerCapabilities`), `workflow_producers_routines.go`/`_portable.go` (tipos dos produtores); `connectors/workflow_connectors_exports.go` (`AccessToken`, `RoutineResultOptions`, helpers typed-nil); `daemon/daemon.go` (âncora após `WithWorkflowRuns`, `d.connectors.GitHub/Messaging`, `d.workflowProducer`).
- Fatos mapeados:
  - `NewWorkflowProducerWiring` já faz o gating honesto (store nil ⇒ vazio; sem token ⇒ GitHub nil; sem source ⇒ routine-results nil; `Presence:false` ⇒ transport/bridge nil) e `Attach(router)` delega ao attach dos produtores. Falta só a derivação dos tipos concretos do daemon para as interfaces dos adapters — é o que esta lane entrega.
  - **Divergência do brief registrada:** o brief lista `*routines.Store` entre as entradas, mas `WorkflowProducerWiringDeps.Store` é `*WorkflowStore` (teamapi) e `routines.Store` não expõe accessor do DB nem tem seam no wiring — aceitá-lo seria parâmetro morto/fabricado. O helper recebe `*WorkflowStore` (a variável `workflowStore` do daemon, já existente na âncora) e documenta a divergência no código e neste relatório.
  - Armadilha typed-nil (linhas 263 da `workflow_wire`): `*SQLStore`/`*ChannelStore`/`*files.Store` nil tipado atribuído a interface vira interface não-nil — os adapters testariam `src == nil` falso e chamariam método em receiver nil. O helper normaliza typed-nil → interface nil de verdade antes de montar.
  - `remote.SetWorkflowPresenceBridge` ainda não existe (blocos 4–6 da `workflow_wire` pendentes no coordenador); esta lane não anuncia nada sozinha — o attach do daemon é a linha do coordenador deste relatório.
- Próximo: criar `workflow_attach_daemon.go` + `workflow_attach_test.go`, testar focado, listar a linha exata do coordenador.

## Marco 1 — implementação concluída (2026-12-09T18:21Z)

Arquivos criados (só novos, prefixo `workflow_attach_` em `go/internal/teamapi/`; nenhum arquivo existente tocado):

- `workflow_attach_daemon.go` — `WorkflowDaemonWiringDeps` (stores concretos do daemon: `*WorkflowStore`, `*Router`, `*SQLStore`, `*ChannelStore`, `*files.Store`; seams locais de token/routine-results; `Runs`, `AppVersion`, `Timezone`, `HasSecret`, `Presence`/`PresenceSend`, passthroughs `Events`/`BotLogin`/`GitHubHTTP`/`GitHubBaseURL`) + `NewWorkflowDaemonWiring(deps) *WorkflowProducerWiring`, que normaliza typed-nil dos três stores concretos (`workflowAttachAgents/Channels/Files`) e delega tudo a `NewWorkflowProducerWiring` — o `Attach(router)` do retorno é o attach dos produtores, sem lógica nova de gating. Divergência documentada no cabeçalho do arquivo: sem campo `*routines.Store` (ver Início).
- `workflow_attach_test.go` — testes herméticos (DB temporário via `openWorkflowRouter`, stores reais `SQLStore`/`ChannelStore`/`files.Store` semeados, fakes existentes `wfWireFakeToken`/`wfWireFakeRoutineSource` da lane `workflow_wire`; zero rede, zero userData real).

Esta lane **não anuncia capability por si só**: `NewWorkflowDaemonWiring` só deriva o wiring; quem anuncia é `wiring.Attach(router)` (`WithWorkflowProducerCapabilities`) quando o coordenador colar o bloco no daemon — com produtor real atrás de cada flag.

## Marco 2 — testes executados (PC, 2026-12-09)

```
gofmt -w internal/teamapi/workflow_attach_{daemon,test}.go        # limpo (gofmt -l vazio)
GOMAXPROCS=4 go build ./internal/teamapi ./internal/connectors    # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/connectors      # ok (após corrigir um `router` não usado no teste)
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowAttach' -count=1 -v
# PASS: TestWorkflowAttachDerivesConcreteStores (derivação dos stores
# concretos semeados: agents/channel/attachment do portable, token,
# options com whatsapp filtrado, timezone/appVersion/hasSecret,
# Attach anuncia as 5, export e2e pelas adapters derivadas, relay
# da presence bridge) + TestWorkflowAttachGating (4 subtests:
# nil store ⇒ vazio; store-only ⇒ só portable; typed-nil dos stores
# ⇒ tabelas vazias sem panic; defaults TZ/hasSecret)
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowAttach|TestWorkflowWire|TestWorkflowProducers' -count=1  # ok (0.154s, sem regressão)
GOMAXPROCS=4 go test -race ./internal/teamapi/ -run 'TestWorkflowAttach' -count=1                                    # ok (1.130s)
GOMAXPROCS=4 go test ./internal/connectors/ -run 'TestWorkflowConnectors' -count=1                                   # ok
```

## Linhas do coordenador

Âncora conferida em 2026-12-09: `go/internal/daemon/daemon.go`, logo após o bloco `if workflowCipher, cerr := ...` do `WithWorkflowRuns` (termina com `}` na linha 670) e antes de `d.router.AnnounceSubagents()` (linha 671). `connectors` e `teamapi` já são importados (linhas 33/42); `workflowStore`/`channelStore` são as variáveis locais atuais, `d.sqlStore`/`d.files`/`d.workflowProducer`/`cfg.Version`/`cfg.Account` os campos atuais:

```go
	// Workflow producer wiring (lane workflow_attach): concrete
	// daemon stores derived by NewWorkflowDaemonWiring; each
	// capability announces only with its producer. Connector
	// sources go through the typed-nil-safe helpers so an absent
	// GitHub/Messaging field never announces over a typed nil.
	var githubToken teamapi.WorkflowWireGitHubTokenSource
	var routineResultSource teamapi.WorkflowWireRoutineResultSource
	if d.connectors != nil {
		githubToken = connectors.WorkflowGitHubTokenSource(d.connectors.GitHub)
		routineResultSource = connectors.WorkflowRoutineResultSource(d.connectors.Messaging)
	}
	workflowWiring := teamapi.NewWorkflowDaemonWiring(teamapi.WorkflowDaemonWiringDeps{
		WorkflowStore:  workflowStore,
		Router:         d.router,
		SQLStore:       d.sqlStore,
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

Restam fora desta lane (inalterados, blocos 4–6 do relatório `workflow_wire`): a fiação da `PresenceBridge` no glue remoto (`SetWorkflowPresenceBridge` + consumo/`Leave` no remote + sweep no bloco do glue) — `workflowWiring` fica em escopo local de `New` para essas linhas. Sem o bloco acima, o helper fica só provado por teste e nada anuncia.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane workflow_attach (2026-12-09): `NewWorkflowDaemonWiring` deriva o wiring dos produtores de workflow (`workflow_wire`/`workflow_producers`) a partir dos stores concretos do daemon — `*WorkflowStore`/`*SQLStore`/`*ChannelStore`/`*files.Store` com normalização de typed-nil, token GitHub e options de routine-results pelos helpers typed-nil-safe da lane `workflow_connectors`, app version/timezone/has-secret com defaults honestos — e devolve o `*WorkflowProducerWiring` pronto para `Attach`. Testes herméticos verdes (`TestWorkflowAttach*`, race limpo, sem regressão nas lanes vizinhas). Falta só o bloco de attach no daemon listado no relatório da lane (após `WithWorkflowRuns`); a bridge de presença no remote segue nos blocos 4–6 da `workflow_wire`.

## Riscos/divergências honestas

- **Brief vs. código:** o brief pedia `*routines.Store` como entrada; o seam real é `*WorkflowStore` e `routines.Store` não tem accessor/seam neste wiring — não incluí o campo (seria parâmetro morto). Se o orquestrador insistir no tipo, a mudança é só no nome do campo da linha do coordenador, com evidência acima.
- Sem o bloco do daemon, nada muda em runtime: portable/github/routine-results/chats/presence seguem não anunciadas (degradação honesta herdada das lanes `workflow_wire`/`workflow_connectors`).
- `GitHubToken`/`RoutineResults` chegam como interfaces locais: um typed-nil passado cru (sem os helpers de `connectors`) ainda anunciaria o produtor — o snippet do coordenador usa os helpers, e o comentário do campo repete o aviso.
- Presença anunciada com `Presence:true` depende ainda da bridge no remote para ter tráfego real; sem ela, seats atualizam mas o relay fica silencioso (comportamento documentado da lane `workflow_wire`).
- `Runs`/`Events`/`BotLogin`/`GitHubHTTP`/`GitHubBaseURL` são passthroughs fiéis ao `WorkflowProducerWiringDeps`: nil ⇒ run-last recusa honesto, `events=false`, sem fabricar bot/permissões.

## Bloqueios

- (nenhum)
