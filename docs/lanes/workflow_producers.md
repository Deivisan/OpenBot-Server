---
lane: workflow_producers
status: done
model: Muse Ember 1.1 Free
session: ses_da40953dfffexlSIDSAOtyyFBY
host: pc
updated: 2026-12-09T15:06:46-03:00
---

# Lane workflow_producers

Objetivo: destravar 4 satellites com seam da onda 4 — `workflows-portable-v1`
(exporter), `workflows-github-v1` (directory/ledger/recentEvents),
`workflows-chats-v1` (produtor routine-results), `workflow-presence-v1`
(transporte do hub). Arquivos novos prefixo `workflow_producers_` em
`go/internal/teamapi/`. Sem produtor fabricado; attach
`WithWorkflowProducerCapabilities` anuncia só com produtor ligado.

## Marco 0 — início (2026-12-09T15:00-03:00)

- Host: PC (16 cores, worktree `~/Projetos/OpenBot-Server-worktrees/go`, branch `go`).
  `/sys/class/thermal` existe neste PC — brief manda PC; compila/testa focado.
- Fork confirmado: `/home/deivi/Projetos/openbot-0850` @ `5221b9a`.
- Inventário: `docs/go-parity-inventory.md` §workflows (linhas 395-430 aprox):
  os 4 módulos MISSING/gated-off antes desta lane.
- A ler: contratos TS dos 4, `wf_misc*.go`, `workflows*.go`, `wf_satellites*.go`,
  `internal/routines/*.go`, `daemon/daemon.go`.

## Marco 1 — auditoria concluída (2026-12-09T15:20-03:00)

Contratos + produtores Bun (@5221b9a) lidos; seams Go mapeados:

- **Portable** (`workflow-file-export.ts` + `encodeWorkflowFile` em
  `ipc-workflow-file.ts:294-348`; id-fields em `ipc-workflow-nodes.ts:185-193`;
  `WORKFLOW_FORMAT=4`, `WORKFLOW_STEP_NAME_FIELD="stepName"`): encoder puro
  sobre `WorkflowDetail` + seams agents/channelName/attachment-stat/
  timezone/appVersion/hasSecret. `hasSecret` Bun = `redactSecrets` (logging):
  portar as regras de formato (assignment/Bearer/prefixos/JWT/PEM/cookie/
  query/URL-password/webhook-URL); valores registrados não têm registry Go —
  seam `HasSecret` injetável sobrescreve. Problemas: 1º problema vence
  (asset-missing/too-large na ordem dos nós), depois too-large (bytes
  declarados >250MB ou grafo >1MB), depois secret.
- **GitHub** (`github-rest.ts` options/recentEvents; catalog em
  `github-connector-service.ts workflowCatalog`: `events` = subscrição da
  instalação App — host Go só tem user token device-flow, sem App/bot:
  `events` via seam opcional (nil→false), `canWrite` = permissions
  push/admin do `/user/repos`); ledger Bun `workflow_github_store.ts`
  (`history`: deliveries received_at DESC; runs join open/delivered) →
  tabelas espelho no DB Go via `WorkflowStore.db`. Matching portado de
  `github-matching.ts` (facts/matches/filter/payload; framing
  EXTERNAL_EVENT de `webhook-trigger` — Go já tem a linha em
  `routines/webhook_receive.go:206`). Run-last começa run de verdade via
  `WorkflowRunProducer` (mesmo package: mu + StartRun{Payload} +
  AddRunVersion + advanceLocked + runDetailBodyLocked), idempotência
  `manual:<requestId>` como o Bun.
- **Chats/routine-results** (`route-routine-results.ts` + codec
  `routine-results-v1.ts`): Go não tinha rota nenhuma. Produtor meu:
  3 rotas admin + store `routine_result_destinations` (espelho Bun) +
  owner check em `projection_agent_routines` (mesmo DB); options via seam
  provider (coordenador adapta connectors). Gate Bun: chats iff
  workflows && routineResults. Whatsapp: codec separado
  (`routine-results-whatsapp-v1`) — fora; plataformas slack/discord/telegram.
- **Presence**: hub já portado (`wf_misc_presence.go`); transporte Bun =
  frames de texto do socket de eventos (`team-api-server.ts:2822`
  `workflowSpotControl` → relay.update; leave no disconnect; recheck em
  workflows-changed). Go: canal events despacha em
  `remote.handleSyncEventsFrame` (`remote.go` ~506) — adaptador meu
  `WorkflowPresenceTransport` (decode→hub→JSON via Send injetado); anuncia
  só com transporte não-nil (coordenador liga o bridge).

Attach existente: daemon chama `WithWorkflowMisc{Store}` (~linha 533);
`WithWorkflowRuns` (~600, `d.workflowProducer`) depois dos turns.
`WithWorkflowProducerCapabilities` roda DEPOIS dos dois: troca handlers
das rotas já declaradas (precedente `WithWorkflowRuns`/`agent_tail_caps`)
e vira Announced só com produtor ligado. Rotas routine-results são novas
(meus handlers), defs `routine-results-v1` nova; chats/presence defs já
existem (wf_misc), portable/github idem.

## Marco 2 — implementação concluída (2026-12-09)

Arquivos criados (só novos, prefixo `workflow_producers_` em
`go/internal/teamapi/`):

- `workflow_producers_portable.go` — `WorkflowPortableProducer`
  (implementa `WorkflowPortableExporter`): porte de
  `encodeWorkflowFile` (needs/keyed refs agent-|channel-|file-/links/
  timezone/secret/too-large na ordem do Bun) sobre
  `WorkflowDetail` + seams Agents/ChannelName/Attachment/Timezone/
  AppVersion/HasSecret + detector de segredo por regras de formato
  (porte dos regexes de `redactSecrets` sem o registry de valores).
- `workflow_producers_github.go` — `WorkflowGitHubProducer`
  (implementa `WorkflowGitHubDirectory`): Catalog (`/user/repos`
  paginado, canWrite=permissions push/admin, events via seam),
  Options (labels/assignees paginados, cap 500), recentEvents
  (porte do switch do `github-rest.ts`, 12 eventos), facts/matching/
  filter/payload (porte de `github-matching.ts`), RunLastEvent
  (recentEvents→match→run real via `WorkflowRunProducer` com payload
  framed + ledger), ledger SQL `workflow_github_deliveries`/
  `workflow_github_runs` com `RecordWorkflowGitHubDelivery/Run` +
  `WorkflowGitHubHistoryData` (ordenação do Bun).
- `workflow_producers_routines.go` — `RoutineResultsProducer`: rotas
  admin options/destination/destination/update (codec
  routine-results-v1), store `routine_result_destinations` (espelho
  Bun incl. regra de updated_at), owner check em
  `projection_agent_routines`, filtro de plataformas
  slack/discord/telegram (whatsapp fora — codec próprio não anunciado).
- `workflow_producers_caps.go` — `WorkflowProducersDeps` +
  `WithWorkflowProducerCapabilities` (troca handlers das rotas
  wf_misc já declaradas, vira Announced só com produtor ligado;
  rotas+def routine-results novas; chats gate workflows&&
  routineResults) + `WorkflowPresenceTransport` (decode→hub→Send;
  HandleControl/Leave/Recheck/Sweep/Clear).
- `workflow_producers_test.go` — 9 testes herméticos (TempDir +
  store real, httptest loopback fake GitHub, fakes de seam).

## Marco 3 — testes executados (PC, 2026-12-09)

```
gofmt -l internal/teamapi/workflow_producers*.go          # limpo
GOMAXPROCS=4 go build ./internal/teamapi ./internal/routines  # ok
GOMAXPROCS=4 go vet ./internal/teamapi/ ./internal/routines/  # ok
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowProducers' -count=1
# ok (0.049s) — 9 testes: portable export/problems(+3), secret detector
# (11 subcasos), github catalog/options, github routes+ledger,
# run-last-event(+payload/idempotência/404), facts/filtros,
# routine-results(+admin/owner/unknown/clear), presence transport,
# attach gating(+idempotência/pré-requisito)
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestWorkflowProducers|TestWfMisc|TestWorkflow|TestWfSatellite' -count=1
# ok (0.696s, sem regressão nas lanes wf vizinhas)
```

Nota de ambiente: no meio da lane o package não compilava por
`channel_tail_direct_store.go:603 undefined: isNoRows` (lane
concorrente no mesmo worktree); resolvido pela lane dona — build
final verde no worktree real, sem tocar arquivo alheio. Meu `itoa`
colidia com helper de teste da lane crm_email — renomeado para
`workflowPortableItoa`.

## Linhas do coordenador

Ordem obrigatória: DEPOIS de `WithWorkflowRuns` (precisa de
`d.workflowProducer`) e DEPOIS de `WithWorkflowMisc` (as rotas
declaradas são trocadas). Âncoras conferidas no estado atual do
worktree (daemon.go foi editado por lanes concorrentes — conferir
pelo texto-âncora).

### 1. `go/internal/connectors/github_service.go` — token accessor
Após `Status()` (termina ~linha 327, antes do comentário de
`Connect`), adicionar:

```go
// AccessToken returns the current user access token, or "" when not
// connected/expired (the workflow GitHub producer's token seam).
func (s *GitHubService) AccessToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == nil || s.token.Expired(s.now()) {
		return ""
	}
	return s.token.AccessToken
}
```

### 2. `go/internal/connectors/list_places.go` — options provider
Adicionar método exportado no `Registry` (mesmo arquivo, junto de
`messagingListPlacesForConnection` ~linha 177) enumerando as
conexões habilitadas e reusando `messagingPlacesFor(ctx, platform,
workspaceID)` por conexão, com `PlacesFailed=true` quando a
plataforma não responde (espelho do `placesFailed` do codec). O
retorno casa com `teamapi.RoutineResultConnection` (connectors já
importa teamapi). Sem isso, passar `Provider: nil` NÃO anuncia
routine-results/chats (a delegação fica para quando o adaptador
existir — linhas abaixo tratam nil).

### 3. `go/internal/daemon/daemon.go` — attach dos produtores
Âncora: logo após o bloco `if workflowCipher...else{...WithWorkflowRuns...}`
(termina na linha 635 `}` no estado atual) e antes de
`d.router.AnnounceSubagents()` (linha 637). Inserir:

```go
	// Workflow producers (lane workflow_producers): portable export,
	// GitHub directory/ledger/run-last, routine-results (+chats) and
	// the presence transport announce only with their producer wired.
	// Presence only with a remote account (no bridge, no transport).
	var workflowPresenceTransport *teamapi.WorkflowPresenceTransport
	if cfg.Account != nil {
		workflowPresenceTransport = teamapi.NewWorkflowPresenceTransport(
			teamapi.NewWorkflowPresenceHub(func(key, workflowID string) bool {
				detail, found, err := workflowStore.Detail(context.Background(), workflowID)
				if err != nil || !found {
					return false
				}
				// Coordinator: hidden-agent check over the host hidden
				// set (graph agent ids) — detail found = visible here.
				for _, node := range detail.Graph.Nodes {
					if agentID, ok := node.Fields["agentId"].(string); ok && agentID != "" && d.router.HiddenAgent(agentID) {
						return false
					}
				}
				return true
			}), nil)
	}
	d.logf("daemon: workflow producers attached: %v", d.router.WithWorkflowProducerCapabilities(teamapi.WorkflowProducersDeps{
		Store: workflowStore,
		Portable: &teamapi.WorkflowPortableProducer{
			Agents: func(ctx context.Context) ([]teamapi.WorkflowPortableAgentRef, error) {
				rows, err := d.sqlStore.ListAgents(ctx)
				if err != nil {
					return nil, err
				}
				out := []teamapi.WorkflowPortableAgentRef{}
				for _, raw := range rows {
					var agent struct {
						ID    string `json:"id"`
						Name  string `json:"name"`
						Title string `json:"title"`
					}
					if json.Unmarshal(raw, &agent) == nil && agent.ID != "" {
						out = append(out, teamapi.WorkflowPortableAgentRef{ID: agent.ID, Name: agent.Name, Title: agent.Title})
					}
				}
				return out, nil
			},
			ChannelName: func(ctx context.Context, id string) (string, bool, error) {
				channel, found, err := channelStore.Get(ctx, id)
				if err != nil || !found {
					return "", found, err
				}
				return channel.Name, true, nil
			},
			Attachment: func(_ context.Context, id string) (teamapi.WorkflowPortableAttachment, bool, error) {
				staged, ok := d.files.Attachment(id)
				if !ok {
					return teamapi.WorkflowPortableAttachment{}, false, nil
				}
				info, err := os.Stat(staged.Path)
				if err != nil {
					return teamapi.WorkflowPortableAttachment{}, false, nil
				}
				return teamapi.WorkflowPortableAttachment{Name: staged.Name, Type: staged.Mime, Size: info.Size()}, true, nil
			},
			Timezone: func() string {
				if tz := os.Getenv("TZ"); tz != "" {
					return tz
				}
				return time.Now().Format("-07:00")
			},
			AppVersion: d.cfg.Version,
		},
		GitHub: &teamapi.WorkflowGitHubProducer{
			Store: workflowStore,
			Token: func(_ context.Context, _ string) (string, error) {
				return d.connectors.GitHub.AccessToken(), nil
			},
			Runs: d.workflowProducer,
		},
		RoutineResults: &teamapi.RoutineResultsProducer{
			Store:    workflowStore,
			Provider: d.connectors.Messaging, // needs line 2's exported method; nil until then (no announce)
		},
		Presence: workflowPresenceTransport,
	}))
```

Atenção: `d.router.HiddenAgent` não existe — o coordenador usa o
accessor do hidden set que preferir (o router já guarda o set; um
getter de 3 linhas em teamapi resolve). `Provider:` só vale com a
linha 2; sem ela, trocar por um adapter local nil-safe ou omitir o
campo (routine-results/chats não anunciam).

### 4. `go/internal/remote/remote.go` — campo + hook de presença
Após o campo `syncTransport` (~linhas 127-129), adicionar o campo
`workflowPresence *teamapi.WorkflowPresenceTransport`; e em
`onDisconnected` (linha 553, após `g.syncPeerDisconnected(ev.PeerID)`):

```go
	if g.workflowPresence != nil {
		g.workflowPresence.Leave(ev.PeerID)
	}
```

### 5. `go/internal/remote/sync_transport.go` — setter + consumo
Junto de `SetSyncTransport` (~linha 329), adicionar:

```go
// SetWorkflowPresenceTransport wires the workflow-presence transport
// (the daemon calls it once at startup when a remote account exists).
// The Send seam is bound here to the events channel.
func (g *Glue) SetWorkflowPresenceTransport(t *teamapi.WorkflowPresenceTransport) {
	if g == nil || t == nil {
		return
	}
	t.Send = func(key string, event teamapi.WorkflowSpotEvent) {
		g.sendJSON(key, webrtc.ChannelEvents, event)
	}
	g.mu.Lock()
	g.workflowPresence = t
	g.mu.Unlock()
}
```

E no início de `handleSyncEventsFrame` (linha 417), antes do early
return de `syncTransport` nil:

```go
	if g.workflowPresence != nil {
		if text, ok := data.(string); ok {
			memberID, _, authenticated, _ := g.syncPeerSnapshot(peerID)
			if authenticated {
				if handled, err := g.workflowPresence.HandleControl(peerID, memberID, json.RawMessage(text)); handled {
					if err != nil {
						g.log("remote: invalid workflow-spot control from peer")
					}
					return true
				}
			}
		}
	}
```
(precisa importar `encoding/json` se ainda não estiver no arquivo —
está, usado pelo transport.)

### 6. `go/internal/daemon/daemon.go` — setter + sweep
No bloco do glue (`d.remoteGlue.SetInstanceBinary(...)`, ~linha 895),
após ele:

```go
			d.remoteGlue.SetWorkflowPresenceTransport(workflowPresenceTransport)
			if workflowPresenceTransport != nil {
				go func() {
					ticker := time.NewTicker(10 * time.Second)
					defer ticker.Stop()
					for {
						select {
						case <-d.ctx.Done():
							return
						case <-ticker.C:
							workflowPresenceTransport.Sweep()
						}
					}
				}()
			}
```

### 7. Inventário (coordenador, docs)
`docs/go-parity-inventory.md` §workflows: `workflows-portable-v1`,
`workflows-github-v1`, `workflows-chats-v1`, `workflow-presence-v1`
de MISSING → DONE após as linhas 1–6 (evidence: testes
`TestWorkflowProducers*`).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)
- Lane workflow_producers (2026-12-09): os 4 satellites com seam da
  onda 4 ganharam produtores reais — exporter portable (porte de
  encodeWorkflowFile + detector de segredo por formato), diretório
  GitHub (catalog/options/recentEvents/facts/run-last sobre REST com
  token injetado + ledger SQL de deliveries/runs), rotas
  routine-results com store persistido (destrava workflows-chats-v1
  no gate workflows&&routineResults) e transporte de presence
  (hub wf_misc + adaptador decode→relay→JSON). Attach único
  WithWorkflowProducerCapabilities anuncia cada capability só com o
  produtor ligado; fiação no daemon/remote/connectors listada no
  relatório da lane.

## Riscos/divergências honestas
- GitHub catalog: `canWrite`/`events` divergem do Bun (App
  installation/bot tokens): canWrite = permissions push/admin do
  user token; events = seam opcional (nil → false). Sem App relay,
  deliveries de webhook ao vivo não têm writer (ledger só recebe
  linhas dos testes + run-last): History fica vazia até o relay.
- GitHub run-last: erros do seam viram 500 host_error pelo handler
  wf_misc (Bun: 400 refused/missing) — comportamento herdado da
  onda 4, mensagens nomeiam a recusa.
- Portable: detector de segredo só por formato (sem registry de
  valores registrados do Bun) — seam HasSecret disponível;
  `graphJson` serializado pelo marshal Go difere em bytes do
  JSON.stringify do Bun (cliente faz parse+valida, não compara bytes).
- Routine-results: sem o pump de deliveries (sem rotas no codec
  team); limpar destino não reprova deliveries pending como o Bun.
  Provider de options depende do export na linha 2 do coordenador.
- Presence: hub publica síncrono (sem throttle 40 ms do Bun, já
  documentado na onda 4); anuncia só com transporte + bridge —
  sem account remoto o daemon deve passar Presence nil.

## Bloqueios

- (nenhum)
