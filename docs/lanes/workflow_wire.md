---
lane: workflow_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da4022c4effe9B9aY0OaIWIZZP
host: pc
updated: 2026-12-09T18:14:01Z
---

# workflow_wire — relatório da lane

## Início (2026-12-09T18:08:18Z)

- Host: PC (brief da lane; `nproc=16`, worktree `~/Projetos/OpenBot-Server-worktrees/go`, branch `go` @ `221cf93`). Detecção por `/sys/class/thermal` existe neste Linux, então prevalece o brief explícito `Host: PC` + ciclo focado `gofmt`/`build`/`vet`/`test`.
- Objetivo: adapters concretos de fiação para `WorkflowPortableProducer`/`WorkflowGitHubProducer`/`RoutineResultsProducer`/`WorkflowPresenceTransport` (lane `workflow_producers`), só arquivos novos `go/internal/teamapi/workflow_wire_*.go`, sem anunciar capability, sem editar arquivos existentes.
- Skills carregadas: `golang-how-to`, `golang-testing`, `golang-context`, `golang-safety`.
- Próximo: ler inventário §workflows, relatório `workflow_producers`, contratos TS no fork, producers/workflows Go, `internal/remote/*` e `internal/daemon/daemon.go`; mapear interfaces existentes; depois criar `workflow_wire_adapters.go` + `workflow_wire_test.go` e testar focado.

## Marco 1 — mapeamento concluído (2026-12-09T18:15Z)

- Inventário §workflows (linhas 395–420): `workflows-portable-v1`, `workflows-github-v1`, `workflows-chats-v1`, `workflow-presence-v1` MISSING/gated-off antes da lane `workflow_producers` (produtores prontos, fiação inline no daemon adiada para esta lane).
- Relatório `workflow_producers` lido inteiro: produtores em `workflow_producers_{portable,github,routines,caps}.go` + `WithWorkflowProducerCapabilities`; as 7 linhas do coordenador dele eram closures inline no daemon — esta lane as extrai em adapters nomeados/testáveis.
- Contratos TS @ fork `5221b9a`: `workflows-portable-v1.ts` (export problem variants), `workflows-github-v1.ts` (catalog/options/history/run-last), `workflows-chats-v1.ts` (só a string), `workflow-presence-v1.ts` (spot control/event, limites stale 30s).
- Interfaces existentes reusadas: `WorkflowPortableExporter`/`WorkflowGitHubDirectory` (wf_misc), `RoutineResultOptionsProvider` (routines), `AttachmentSource` (attachment_extras, `*files.Store` satisfaz), `HiddenAgentStore`/`Router.hiddenSet()` (mesmo package), `WorkflowPresenceTransport.HandleControl/Leave` (caps).
- Interfaces que NÃO existem (adapters locais nesta lane): token GitHub (`connectors.GitHubService` sem `AccessToken()` — teamapi não pode importar connectors, ciclo), provider routine-results (`Registry` sem método exportado de places), bridge de presença (`remote.Glue` sem campo/hook).
- Decisões: gating honesto no construtor (sem token source ⇒ GitHub nil; sem provider ⇒ RoutineResults nil; `Presence:false` ⇒ transport/bridge nil — nada anuncia sem produtor); canView de presença lê o hidden set vivo do Router por chamada; bridge instala Send estável (dispatch sob RWMutex) para `SetTransport` tardio sem corrida com `HandleControl`.

## Marco 2 — implementação concluída (2026-12-09)

Arquivos criados (só novos, prefixo `workflow_wire_` em `go/internal/teamapi/`):

- `workflow_wire_adapters.go` — adapters concretos + fiação:
  - portable: `NewWorkflowWireAgentsFunc` (`WorkflowWireAgentLister`, `*SQLStore` satisfaz — decode `{id,name,title}`, inválidos pulam), `NewWorkflowWireChannelNameFunc` (`WorkflowWireChannelGetter`, `*ChannelStore`), `NewWorkflowWireAttachmentFunc` (sobre a interface existente `AttachmentSource`, `*files.Store` satisfaz — size re-stat do path, stat falho = asset-missing), `WorkflowWireHostTimezone`/`NewWorkflowWireTimezoneFunc` (TZ env ou offset `±HH:MM`), `WorkflowWireDefaultHasSecret`/`NewWorkflowWireHasSecretFunc` (default = detector por formato dos produtores; override via seam).
  - GitHub: `WorkflowWireGitHubTokenSource` (interface local — teamapi não importa connectors, ciclo) + `NewWorkflowWireGitHubTokenFunc` (`""`+nil = desconectado, ctx cancelado = erro).
  - routine-results: `WorkflowWireRoutineResultSource` (local) + `WorkflowWireRoutineResultProvider`/`NewWorkflowWireRoutineResultProvider` (nil ⇒ interface nil de verdade; provider sem source = erro "not wired", nunca lista fabricada).
  - presença: `NewWorkflowWirePresenceCanView(store, router)` (existe + nenhum agente do grafo no hidden set vivo do Router), `WorkflowPresenceBridge` com `SetTransport`/`Leave` (+ `Transport`/`HandleControl`/`HandleFrame(string|[]byte|RawMessage)`/`Recheck`/`Sweep`/`Clear`, tudo nil-safe; dispatch estável sob RWMutex — o glue liga o writer depois sem corrida).
  - `NewWorkflowProducerWiring(WorkflowProducerWiringDeps)` → `WorkflowProducerWiring{Deps, Portable, GitHub, RoutineResults, Presence, PresenceBridge}` + `Attach(router)` (delega a `WithWorkflowProducerCapabilities`, devolve anunciadas). Gating: store nil ⇒ wiring vazio; sem token ⇒ GitHub nil; sem provider ⇒ RoutineResults nil; `Presence:false` ⇒ transport/bridge nil. `AppVersion` = passthrough (daemon: `cfg.Version`); `Events`/`BotLogin`/`GitHubHTTP`/`GitHubBaseURL` passthrough ao produtor GitHub.
- `workflow_wire_test.go` — 4 testes herméticos (fakes locais; TempDir p/ arquivo real do stat; router/store reais dos helpers `openWorkflowRouter`/`workflowProducersGraph` das lanes workflows/producers; zero rede).

## Marco 3 — testes executados (PC, 2026-12-09)

```
gofmt -l internal/teamapi/workflow_wire_{adapters,test}.go     # limpo
GOMAXPROCS=4 go build ./internal/teamapi ./internal/remote     # ok
GOMAXPROCS=4 go vet ./internal/teamapi/ ./internal/remote/     # ok
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowWire' -count=1 -v
# PASS 4/4: PortableSourceAdapters (agents/channels/files/timezone/
# hasSecret + ctx cancelado), TokenAndRoutineProviderAdapters,
# PresenceBridge (exchange string/[]byte, rebind, leave, nil-safety),
# WiringGatingAndAttach (store-only anuncia só portable + export
# end-to-end pelos adapters; full anuncia as 5; canView+hidden)
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowWire|TestWorkflowProducers|TestWfMisc|TestWorkflow' -count=1
# ok (0.982s, sem regressão nas lanes vizinhas)
GOMAXPROCS=4 go test -race ./internal/teamapi/ -run 'TestWorkflowWire' -count=1
# ok (1.130s)
```

Nota de ambiente: no meio da lane o build quebrou duas vezes por arquivos de lanes concorrentes no mesmo worktree (`email_wire_imap.go` da lane email_wire; `uiblock_bridge_respond.go`/`turns` de outra lane) — ambas corrigidas pelas lanes donas; build/vet finais verdes sem tocar arquivo alheio. Um teste meu falhou por expectativa errada (hub deduplica spot inalterado no rebind) — corrigido o frame do teste (spot novo), código intacto.

## Linhas do coordenador

Ordem: attach DEPOIS de `WithWorkflowRuns` (precisa de `d.workflowProducer`) e DEPOIS de `WithWorkflowMisc`. Âncoras por texto (linhas conferidas em 2026-12-09; lanes concorrentes deslocam números).

### 1. `go/internal/connectors/github_service.go` — token accessor
Após `Status()` (~linha 349, antes do comentário de `Connect`), adicionar (o guard nil-receiver é obrigatório — o daemon passa o service pela interface local):

```go
// AccessToken returns the current user access token, or "" when not
// connected/expired (the workflow GitHub producer's token seam).
// Nil-receiver safe: the daemon hands the service through the
// workflow wiring's token-source interface.
func (s *GitHubService) AccessToken() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == nil || s.token.Expired(s.now()) {
		return ""
	}
	return s.token.AccessToken
}
```

### 2. `go/internal/connectors/list_places.go` — options provider
Adicionar o import `"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"` e, após `messagingPlacesFor` (~linha 219, antes do comentário de `slackPlacesPageLimit`), adicionar:

```go
// RoutineResultOptions lists the enabled messaging connections with
// their live places (the workflow wire's routine-results source).
// A platform that does not answer yields PlacesFailed for that
// connection instead of failing the whole list; whatsapp rows ride
// along and the routine-results producer filters them out.
func (r *Registry) RoutineResultOptions(ctx context.Context) ([]teamapi.RoutineResultConnection, error) {
	if r == nil {
		return []teamapi.RoutineResultConnection{}, nil
	}
	r.mu.Lock()
	enabled := make([]*MessagingConnection, 0)
	for _, byWorkspace := range r.connections {
		for _, conn := range byWorkspace {
			if conn.Enabled {
				enabled = append(enabled, conn)
			}
		}
	}
	r.mu.Unlock()
	sort.Slice(enabled, func(i, j int) bool {
		if enabled[i].Platform != enabled[j].Platform {
			return enabled[i].Platform < enabled[j].Platform
		}
		return enabled[i].WorkspaceID < enabled[j].WorkspaceID
	})
	out := make([]teamapi.RoutineResultConnection, 0, len(enabled))
	for _, conn := range enabled {
		row := teamapi.RoutineResultConnection{
			ConnectionID:   r.ensureMessagingConnectionID(ctx, conn.Platform, conn.WorkspaceID, conn.WorkspaceName),
			Platform:       string(conn.Platform),
			ConnectionName: conn.WorkspaceName,
		}
		timeoutCtx, cancel := context.WithTimeout(ctx, messagingListPlacesTimeout)
		places, _, err := r.messagingPlacesFor(timeoutCtx, conn.Platform, conn.WorkspaceID)
		cancel()
		if err != nil {
			row.PlacesFailed = true
		} else {
			row.Places = make([]teamapi.RoutineResultPlace, 0, len(places))
			for _, place := range places {
				row.Places = append(row.Places, teamapi.RoutineResultPlace{ID: place.ID, Name: place.Name})
			}
		}
		out = append(out, row)
	}
	return out, nil
}
```

### 3. `go/internal/daemon/daemon.go` — attach (uma declaração)
Âncora: logo após o bloco `if workflowCipher ... else { ... WithWorkflowRuns ... }` e antes de `d.router.AnnounceSubagents()`:

```go
	// Workflow producer wiring (lane workflow_wire): concrete
	// adapters over the stores above. Each capability announces
	// only with its producer (see WithWorkflowProducerCapabilities).
	var githubToken teamapi.WorkflowWireGitHubTokenSource
	var routineResultSource teamapi.WorkflowWireRoutineResultSource
	if d.connectors != nil {
		githubToken = d.connectors.GitHub // needs line 1 (AccessToken)
		routineResultSource = d.connectors.Messaging // needs line 2 (RoutineResultOptions)
	}
	workflowWiring := teamapi.NewWorkflowProducerWiring(teamapi.WorkflowProducerWiringDeps{
		Store:      workflowStore,
		Router:     d.router,
		Agents:     d.sqlStore,
		Channels:   channelStore,
		Files:      d.files,
		GitHubToken:   githubToken,
		RoutineResults: routineResultSource,
		Runs:          d.workflowProducer,
		AppVersion:    cfg.Version,
		Presence:      cfg.Account != nil,
	})
	d.logf("daemon: workflow producers attached: %v", workflowWiring.Attach(d.router))
```

Sem as linhas 1–2 do connectors, `githubToken`/`routineResultSource` ficam nil e GitHub/routine-results/chats NÃO anunciam (portable+presence funcionam) — degradação honesta, sem edição de lógica.

### 4. `go/internal/remote/remote.go` — campo + Leave
(a) Após o campo `syncTransport` (~linha 129), adicionar o campo:

```go
	// workflowPresence, when set, consumes workflow-spot frames on
	// the events channel (teamapi.WorkflowPresenceBridge).
	workflowPresence *teamapi.WorkflowPresenceBridge
```

(b) Em `onDisconnected`, após `g.syncPeerDisconnected(ev.PeerID)` (~linha 553):

```go
	if g.workflowPresence != nil {
		g.workflowPresence.Leave(ev.PeerID)
	}
```

### 5. `go/internal/remote/sync_transport.go` — setter + consumo
(a) Após `SetSyncTransport` (~linha 337), adicionar:

```go
// SetWorkflowPresenceBridge wires the workflow-presence bridge into
// the glue (the daemon calls it once at startup, before Start).
// The frame writer is bound here to the sequenced events send
// (post-auth only, like sync replies); a nil bridge unwires it.
func (g *Glue) SetWorkflowPresenceBridge(b *teamapi.WorkflowPresenceBridge) {
	if g == nil {
		return
	}
	if b != nil {
		b.SetTransport(func(key string, event teamapi.WorkflowSpotEvent) {
			raw, err := json.Marshal(event)
			if err != nil {
				return
			}
			var payload map[string]any
			if json.Unmarshal(raw, &payload) != nil {
				return
			}
			g.sendEvent(key, payload)
		})
	}
	g.mu.Lock()
	g.workflowPresence = b
	g.mu.Unlock()
}
```

(b) No início de `handleSyncEventsFrame` (~linha 417), antes do early return de `syncTransport` nil, inserir (note: presença consome mesmo com syncTransport nil — por isso antes da guarda):

```go
	if g != nil && g.workflowPresence != nil {
		memberID, _, authenticated, _ := g.syncPeerSnapshot(peerID)
		if authenticated {
			if handled, err := g.workflowPresence.HandleFrame(peerID, memberID, data); handled {
				if err != nil {
					g.log("remote: invalid workflow-spot control from peer")
				}
				return true
			}
		}
	}
```

(`encoding/json` e `teamapi` já importados no arquivo. `SetWorkflowPresenceBridge` deve rodar antes de `Start`, como `SetSyncTransport` — leitura do campo segue o mesmo padrão startup-only do syncTransport.)

### 6. `go/internal/daemon/daemon.go` — bridge no glue + sweep
No bloco do glue (`d.remoteGlue.SetInstanceBinary(...)`, ~linha 933), após ele (`workflowWiring` é variável local de `New`, em escopo):

```go
			d.remoteGlue.SetWorkflowPresenceBridge(workflowWiring.PresenceBridge)
			if workflowWiring.PresenceBridge != nil {
				go func() {
					ticker := time.NewTicker(10 * time.Second)
					defer ticker.Stop()
					for {
						select {
						case <-d.ctx.Done():
							return
						case <-ticker.C:
							workflowWiring.PresenceBridge.Sweep()
						}
					}
				}()
			}
```

### 7. Inventário (coordenador, docs)
`docs/go-parity-inventory.md` §workflows: `workflows-portable-v1`, `workflows-github-v1`, `workflows-chats-v1`, `workflow-presence-v1` de MISSING → DONE após as linhas 1–6 (evidence: `TestWorkflowProducers*` + `TestWorkflowWire*`).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- Lane workflow_wire (2026-12-09): adapters concretos de fiação dos 4 produtores da lane workflow_producers — agents/channels/files/timezone/app-version/has-secret do portable sobre `SQLStore`/`ChannelStore`/`files.Store`, token GitHub e options de routine-results sobre interfaces locais (connectors não é importável de teamapi), `NewWorkflowProducerWiring` com gating honesto por produtor e `WorkflowPresenceBridge` (Leave/SetTransport nil-safe, writer plugável sem corrida) para o remote. Testes herméticos verdes (`TestWorkflowWire*`, race limpo); fiação final = 6 blocos declarativos no daemon/remote/connectors listados no relatório da lane. Nada anunciado por esta lane — o attach dos produtores decide.

## Riscos/divergências honestas
- Sem as linhas 1–2 (connectors), GitHub e routine-results/chats ficam desligados por construção (token/provider nil) — portable e presence ligam; o log do daemon mostra só as anunciadas.
- `AccessToken()`/`RoutineResultOptions` precisam dos guards nil-receiver dos snippets: o daemon os passa por interface local e um `*GitHubService`/`*Registry` nil tipado não é `== nil` como interface.
- Presença: `Recheck` (workflows-changed) não fiado — sem campo no daemon para a bridge; o `Sweep` de 10s expira seats stale (limite do contrato: 30s) e cada `Update` revalida via canView. Se o coordenador quiser o recheck imediato, precisa de campo `workflowPresenceBridge` no Daemon + uma linha em `emitWorkflowsChanged` (events.go).
- Timezone default sem `TZ` é offset `±HH:MM` (não IANA) — mesma semântica da linha especificada pela lane producers; com `TZ` setado no aparelho, vale o nome IANA.
- Attachment re-stat: se o arquivo salvo for substituído/movido entre `Attachment()` e o `os.Stat`, o export responde asset-missing (janela de corrida minúscula, comportamento espelhado da lane producers).
- O campo `workflowPresence` no Glue é lido sem lock nos caminhos de evento — mesmo padrão startup-only do `syncTransport` existente; `SetWorkflowPresenceBridge` antes de `Start` mantém isso race-free (fixture de testes do remote deve seguir a mesma ordem).

## Bloqueios

- (nenhum)
