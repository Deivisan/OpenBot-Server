---
lane: agent_tail
status: done
model: muse-ember-1.1-free
session: ses_da40f5502ffedlNkLPjVkkTvEr
host: pc
updated: 2026-12-09T18:20:00Z
---

# Lane agent_tail — relatório final

## Arquivos criados

- `go/internal/teamapi/agent_tail_caps.go` — attach consolidado
  `WithAgentTailCapabilities`: defs das 17, spool real de
  `agent-import-v2` (open/chunk/stage → `extras.StageArchive` +
  staged store), rota `agent-duplication` atrás de seam, decoder
  `agent-create-model` puro, upgrades condicionais
  (retry/update/usage-limit) e anúncio só com rota+produtor+teste.
- `go/internal/teamapi/agent_tail_test.go` — testes herméticos
  (fakes, `t.TempDir()`, zero rede/segredos) da matriz de gates,
  do fluxo v2 ponta-a-ponta e dos erros.

## Tabela por capability (fork @5221b9a)

| capability | rota Go | produtor | teste | decisão nesta lane |
|---|---|---|---|---|
| agent-import-v1 | extras (AddAdminRoutes) | stage real; apply = `extras.Creator` (nil) | extras + agent_ext ✓ | anuncia só com Creator + rotas |
| agent-import-v2 | **criada aqui** (open/chunk/stage) | spool real (disco/memória) + `StageArchive`; apply segue v1 | novo e2e ✓ | anuncia só com spool+Staged+Creator |
| agent-install-v1 | extras | `Gate` fechado + `Installer` nil | extras ✓ | anuncia só com `Gate.Open()` + Installer (1º gate teamapi) |
| agent-publish-v1 | extras | preview real (`AgentSource`); publish = `Publisher` nil | extras/agent_ext ✓ | anuncia só com Publisher+AgentSource |
| agent-update-v1 | agent_access_routes | `MarketplaceUpdater` nil | agent_access ✓ | deps updater troca handler e anuncia |
| agent-turn-retry-v1 | turn_retry.go | driver nil no daemon | turn_retry/agent_ext ✓ | deps driver troca handler e anuncia |
| hermes-import-v1 | extras | read real; apply = `HermesCreator` nil | extras ✓ | anuncia só com HermesCreator (1º anúncio) |
| agent-usage-limit-v1 | agent_settings_routes | `Switcher` nil | limits ✓ | deps switcher troca handlers e anuncia |
| agent-analytics | analytics_ext | SQLStore real, gate schema v15 | analytics_ext ✓ | re-decide o mesmo gate (rota+schema) |
| agent-duplication | **criada aqui** | seam `AgentTailDuplicator` (cópia workspace/layout = creation lane) | novo ✓ | rota 201/400/404/409; anuncia só com produtor |
| agent-create-model | sem rota create | decoder puro novo; sem creation route | novo decoder ✓ | anuncia só com `CreateProducer` + rota `POST /v1/agents` presente |
| agent-create-operation-v1 | codec no create | registry/decoder puros (agent_ext) | agent_ext ✓ | mesmo gate do create-model |
| agent-activity | event-only | builder puro (analytics_ext); sem emissor turn-progress | analytics_ext/agent_ext ✓ | anuncia só com `TurnProgressEmitter` |
| agent-background-work-v1 | event-only | projeção pura (agent_ext); sem emissor runtime-snapshot | agent_ext ✓ | anuncia só com `RuntimeSnapshotEmitter` |
| agent-plan-steps-v1 | event-only | projeção pura (agent_ext); idem | agent_ext ✓ | idem |
| agent-error-link-v1 | event-only | projeção pura (agent_ext); sem fonte de link (opencode-only) | agent_ext ✓ | anuncia só com `ErrorLinkSource` |
| agent-welcome-v1 | sem rotas próprias | `DeliverWelcome` existe (turns), sem caller de criação | welcome/queue ✓ | delega `WithAgentWelcome`; só com driver + caller (regra do queue_ext) |

## Implementado vs. bloqueado

Implementado: rotas+spool do v2 (semântica Bun: slots=4, chunk
8 MiB, offset exato=409, dono por membro, stage incompleto=400,
open size 0=400, claim gate), rota duplicate com seam, decoder
create-model (v5 `decodeAgentCreateModel` reusando
`agentTurnRetryProviders`/`IsValidUsageModel`), attach único
idempotente com os gates acima.

Bloqueado por produtor inexistente (seam honesto, nada fabricado):
marketplace (Publisher/Installer/updater), `extras.Creator`/
`HermesCreator`, driver de retry, switcher de usage-limit,
duplicador (cópia de workspace/avatar/layout), rota de criação
(creation lane: destrava create-model, create-operation e o
welcome), emissores turn-progress/runtime-snapshot/error-link
(turns lane).

Anúncio: com a fiação abaixo e produtores nil como hoje, o attach
**não anuncia nenhuma das 17** (exceto re-decidir `agent-analytics`,
já anunciado por `WithAnalyticsExt` em daemon.go:690 — manifest
dedup). Cada capability vira anunciada ao ligar seu campo em
`AgentTailDeps` (ou o campo equivalente do extras), sem tocar este
arquivo de novo.

## Linhas do coordenador

`go/internal/daemon/admin.go`, dentro de `AttachAdmin`, após a
linha 287 (`d.logf("daemon: agent access/defaults attached: %v",
attachedAccessDefaults)`) e antes da linha 288
(`if d.remoteGlue != nil {`):

```go
	// Agent tail capabilities (lane agent_tail): consolidated gate
	// for the agent_* tail (import-v2 spool, duplication seam,
	// create-model/create-operation, conditional publish/install/
	// hermes/update/retry/usage-limit/analytics/event-only/welcome
	// announcements). Producer fields stay nil until their lanes
	// land; routes answer honest 400s meanwhile.
	attachedAgentTail := d.router.WithAgentTailCapabilities(teamapi.AgentTailDeps{
		Store:          d.sqlStore,
		Extras:         svc,
		ImportSpoolDir: filepath.Join(d.userData, "agent-import-v2-spool"),
	})
	d.logf("daemon: agent tail attached: %v", attachedAgentTail)
```

Anúncio condicional (mesmo literal, quando os produtores landarem):
`Publisher:`, `Creator:`, `HermesCreator:`, `Installer:` (extras),
`Retry:`, `MarketplaceUpdater:`, `UsageSwitcher:` + `UsageSnapshot:`,
`DuplicateAgent:`, `CreateProducer:`, `WelcomeDriver:` (só com o
caller de criação), `TurnProgressEmitter:`,
`RuntimeSnapshotEmitter:`, `ErrorLinkSource:`. Creator/Publisher
injetados via `WithAgentExt` (admin.go:95) também destravam
import-v1/v2 e publish pelo meu gate (leio os campos do svc).

Docs (inventário): §8 linha `agent-import-v2` MISSING → PARTIAL
(spool real, anúncio com Creator); §9 linha Analytics está stale
(`agent-analytics`/`host-analytics` DONE via analytics_ext);
§10.10: import/install/publish/update/retry/hermes/usage-limit
seguem served-unannounced em produção, agora atrás de um único
gate (`WithAgentTailCapabilities`).

## Testes executados (PC)

```
GOMAXPROCS=4 go build ./internal/teamapi   # ok (após a lane mcp paralela corrigir uiblock_transport.go)
GOMAXPROCS=4 go vet ./internal/teamapi     # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentTail' -count=1 -v
# PASS — 13 testes (+9 subtests do decoder), 0.014s:
# AnnounceMatrixWithoutProducers, ImportV2EndToEnd (open→chunks
# 409/413→stage→apply v1), DuplicateGateAndErrors (201/400/404/409/500),
# CreateModelDecoder (9 casos), CreateGateNeedsRouteAndProducer,
# ExtrasProducerGates (publish/hermes/install+gate), RetryUpgrade,
# UpdateUpgrade, UsageLimitUpgrade, EventOnlySeams, WelcomeGate,
# AnalyticsGate{,WithoutSchema}
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentExt|TestTurnRetry|TestAgentUsageLimit|TestAnalyticsExt|TestAgentAccess|TestWelcome|TestQueueExt|TestBaseline|TestAgentSettings' -count=1  # ok, sem regressão
```

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `agent_tail` (2026-12-09): gate consolidado das 17
> capabilities de agente do tail em
> `go/internal/teamapi/agent_tail_caps.go`
> (`WithAgentTailCapabilities`). Novas rotas reais:
> `agent-import-v2` (spool open/chunk/stage → stage do extras,
> token aplicável pela rota v1) e `POST /v1/agents/{id}/duplicate`
> atrás do seam `AgentTailDuplicator`; decoder puro de
> `agent-create-model`. Anúncio só com rota+produtor+teste:
> install/hermes ganham o primeiro gate de anúncio teamapi
> (Gate+Installer / HermesCreator); publish/import/update/retry/
> usage-limit/analytics mantêm seus gates, agora também decididos
> neste attach; create-model/create-operation/welcome/event-only
> (activity, background-work, plan-steps, error-link) seguem
> unannounced por falta de produtor (creation lane / emissores da
> turns), com seams tipados prontos. Fiação: 1 bloco no fim de
> `AttachAdmin` (daemon/admin.go). Testes focados verdes no PC.

## Riscos / divergências honestas

- v2: sem TTL de upload (Bun: varredura 30 min) — uploads morrem
  no stage, na troca do dono ou no exit; sem precheck de disco
  do open (teto de 100 MiB do extras no lugar). Chunk >8 MiB →
  413 pelo limite do handler (Bun `readBinary` idem).
- create-model: `reasoningEffort` validado por bound string(32),
  não pela lista de efforts por versão do Bun (esta host não tem
  a lista; efforts vêm do snapshot de usage-limit).
- duplicate: agente inexistente responde 404 antes do produtor
  (precedente usage-limit); o Bun surface o erro do gate de
  duplicação pelo handler genérico — status pode divergir nesse
  caso patológico quando o produtor landar.
- usage-limit: se o coordinator injecionar só o switcher aqui
  tendo ligado `UsageSnapshot` antes via `WithAgentUsageLimit`,
  a list perde o snapshot (novo svc) — passar `UsageSnapshot`
  neste deps também (documentado no código).
- Event-only/welcome: o anúncio confia no func/driver que o
  coordinator passar ser um produtor real (mesmo nível de
  confiança dos seams existentes); nada aqui emite eventos.
