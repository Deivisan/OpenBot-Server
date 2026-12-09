---
lane: baseline_extras
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:24:00-03:00
---

# Lane baseline_extras — auditoria dos extras do dump vs Bun-proposed p10

## Estado inicial (2026-12-09 15:16 -03:00)

- Host detectado: PC (brief do orquestrador; Ryzen 7 5700G, 16 cores — o
  teste `test -d /sys/class/thermal` do brief também é verdade em PC x86,
  prevalece o brief + `uname`/CPU). Worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Dump consumido: `/tmp/opencode/caps.txt` (195 caps, 15:15:37 -03:00).
  `scripts/go-capability-coverage.py` sobre ele: **195 anunciados**,
  p9 88/135, p10 130/194, **extras vs p10 = 68** (não 66).
  Hipótese a confirmar: o inventário §4 mediu 193 caps/66 extras às 15:13;
  os 2 extras a mais no dump das 15:15 seriam `routine-flows-v1` e
  `routine-recovery-v1` ( §6 ainda os marca "attach não chamado" —
  divergência a auditar). Tabela desta lane cobre os **68** do dump atual
  (conjunto de 66 + esses 2), congelada nesta data/hora.
- Árvore já suja por outras lanes (`direct_wire`, `push_wire`,
  `browser_secret_*`, inventário) — não tocar; só arquivos novos
  `baseline_extras_` em `go/internal/teamapi/` se houver flip seguro.
- Fontes a cruzar por extra: tabela Bun-proposed p9/p10
  (`docs/bun-proposed-capabilities.md`, pin 5221b9a), registry
  `current.ts` no fork (string existe? `since`?), switch
  `#servedCapabilities` (gate/option do headless), e no Go o sítio de
  anúncio + rotas/produtor (`capabilityDefs`, attaches `With*Ext`,
  `daemon/*.go`) e teste hermético existente.
- Vereditos planejados: `Bun-proposed-outro-protocolo` |
  `baseline-literal` | `extra-Go-indevido` | `marker-intencional` |
  (sub-leitura: extra legítimo "à frente do Bun headless" quando há
  produtor real — o inventário §1.1 registra extras como ahead, não erro).

## Marcos

- [x] Início + recomputação dos extras (68 no dump atual vs 66 do inventário)
- [x] Cruzamento fork (registry/switch/headless options) dos 68
- [x] Cruzamento Go (anúncio/produtor/teste) dos 68
- [x] Tabela de vereditos no relatório
- [x] Flip seguro: nenhum (0 indevidos); artefato novo `baseline_extras_*` (tabela-pinada + guard) no lugar
- [x] gofmt/build/vet/test focados; relatório final PT-BR

## Achados (Bun, fork @ 5221b9a — cruzamento independente da tabela)

- Dump atual: 195 caps (15:15:37). HEAD avançou para `7cb226d` (wave 4,
  195 capabilities) às 15:15:47 durante esta auditoria; a árvore segue
  suja com lanes paralelas. Extras vs Bun-proposed p10 (tabela
  `bun-proposed-capabilities.md`, 194): **68** = 66 do inventário §4
  (dump 193, 15:13) + `routine-flows-v1` + `routine-recovery-v1`.
- p9-proposed ⊂ p10-proposed (135 ⊂ 194, verificado por script): **nenhum**
  extra é proposto pelo headless em p9 ou p10.
- **68/68** estão no `TEAM_CAPABILITY_REGISTRY` (374 strings parseadas de
  `current.ts`): nenhum fabricado pelo Go. **0/68** são literais baseline
  (todos são consts de módulos `-vN`); since: 1→4, 7→20, 9→22, 10→22.
- **68/68** têm case explícito em `#servedCapabilities`
  (`src/main/team-api-server.ts:3595`) gateado numa option que o headless
  (`packages/server-headless/src/main.ts:1088` e bloco `admin:`) **não**
  passa — e que o desktop passa (`src/main/application-services.ts`,
  objeto do `HostService`/`TeamApiServer`: todas as 32 leaves de gate
  presentes, incl. compostos `storage+channels`,
  `workflows+workflowFolders`, `attachmentPreviews.thumbhash`
  — método real em `attachment-previews.ts:158`). Logo: **Bun desktop
  anuncia os 68; Bun headless anuncia 0**. Veredito-base de todos:
  legítimo "à frente" (§1.1 do inventário), restando só auditar o
  produtor Go por string.
- Go: inventário §6 (dump 193) marca 63 DONE+gated-off; exceções:
  `email-{order,templates,signature-cards}-v1` PARTIAL no módulo
  `email-v1` (as três strings têm produtor próprio — ver abaixo) e
  `routine-flows-v1`/`routine-recovery-v1` MISSING no §6 por
  "attach não chamado" — **stale**: hoje `daemon.go` (~888) chama
  `routinesWiring.Attach` e os dois estão no dump com produtor real
  (store + webhook store; ressalva: sweep de execução dos steps do
  flows deferido, `routines_rest_caps.go:13-16`).
- Markers zero-route intencionais (6), todos com produtor verificado:
  `agent-task-ui-blocks-v1` (projeção sobre agent-tasks/read,
  `uiblocks_ext.go`; daemon chama `WithUiBlocksExt`),
  `host-turn-limits-events-v1` (evento; emitter fiado em
  `daemon/admin.go:227`→`events.go:193`),
  `attachment-thumbhash-v1` (port fiel do encoder,
  `attachment_thumbhash.go`), `workflows-{channels,answers,agent-files}-v1`
  (markers sobre superfícies já servidas, `wf_misc_caps.go:44-50`).
  `attachment-preview-v1` não é zero-route: REF em
  `remote/bridge_binary.go` (fora da Router).
- Sem flip: nenhum extra anunciado sem produtor; remover anúncio não
  tem evidência. Artefato: tabela-pinada em código
  (`baseline_extras_caps.go`) + teste de integridade hermético.
- Observação fora de escopo (registrar ao coordenador):
  `Router.Compatibility()` não filtra por `since` do peer — caps
  since=10 vão a peers p9 (vale p/ propostos também; design host-wide).

## Tabela dos 68 extras (dump 195 caps, 15:15:37 -03:00; HEAD 7cb226d)

Classes: `ahead` = Bun desktop anuncia (gate `BunGate` passado em `application-services.ts`), Bun headless não propõe (option ausente), Go serve com produtor. `marker` = marcador zero-route intencional com produtor sobre superfície já servida. `indevido` = 0. `baseline-literal` = 0. "Proposto em outro protocolo (headless p9/p10)" = 0 (p9 ⊂ p10). Status = inventário §6 (dump 193) com notas de stale verificadas no código atual. Sítio Go = primeiro arquivo não-teste que cita a string.

| # | capability | since | gate Bun (headless off) | classe | Go: inv §6 + sítio |
|---|---|---|---|---|---|
| 1 | `agent-access-v1` | 7 | `agentAccess` | ahead | DONE — `teamapi/agent_access_defaults.go` |
| 2 | `agent-admin-v1` | 1 | `admin.agents` | ahead | DONE — `teamapi/agent_access_defaults.go` |
| 3 | `agent-archived-threads-v1` | 10 | `agentTasks` | ahead | DONE — `teamapi/thread_extensions.go` |
| 4 | `agent-backup-model-effort-v1` | 10 | `admin.agentHost` | ahead | DONE — `teamapi/agent_settings2_routes.go` |
| 5 | `agent-backup-models-v1` | 7 | `admin.agentHost` | ahead | DONE — `teamapi/agent_settings2_routes.go` |
| 6 | `agent-builtin-memory-v1` | 10 | `admin.agentHost` | ahead | DONE — `teamapi/agent_memories_routes.go` |
| 7 | `agent-defaults-v1` | 9 | `admin.agentDefaults` | ahead | DONE — `teamapi/agent_access_defaults.go` |
| 8 | `agent-fast-mode-v1` | 9 | `admin.agentHost` | ahead | DONE — `teamapi/agent_settings2_routes.go` |
| 9 | `agent-hidden-v1` | 7 | `hiddenAgents` | ahead | DONE — `teamapi/hidden.go` |
| 10 | `agent-host-settings-v1` | 1 | `admin.agentHost` | ahead | DONE — `teamapi/agent_access_defaults.go` |
| 11 | `agent-instructions-v1` | 9 | `admin.instructions` | ahead | DONE — `teamapi/agent_settings_routes.go` |
| 12 | `agent-memory-limit-v1` | 7 | `admin.memoryLimit` | ahead | DONE — `teamapi/agent_memories_routes.go` |
| 13 | `agent-new-chat-v1` | 9 | `admin.agentHost` | ahead | DONE — `teamapi/agent_access_defaults.go` |
| 14 | `agent-notification-levels-v1` | 9 | `agentNotificationLevels` | ahead | DONE — `teamapi/agent_settings2_routes.go` |
| 15 | `agent-plan-card-v1` | 9 | `admin.agentHost` | ahead | DONE — `teamapi/agent_access_defaults.go` |
| 16 | `agent-queue-task-v1` | 9 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 17 | `agent-session-settings-v1` | 7 | `admin.sessionSettings` | ahead | DONE — `teamapi/settings.go` |
| 18 | `agent-speed-v1` | 9 | `admin.agentHost` | ahead | DONE — `teamapi/agent_settings2_routes.go` |
| 19 | `agent-task-limit-v1` | 7 | `admin.agentHost` | ahead | DONE — `teamapi/agent_settings_routes.go` |
| 20 | `agent-task-ui-blocks-v1` | 7 | `agentTasks` | marker | DONE — `teamapi/uiblocks.go` |
| 21 | `agent-tasks-v1` | 7 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 22 | `agent-thread-branches-v1` | 9 | `agentTasks` | ahead | DONE — `teamapi/thread_extensions.go` |
| 23 | `agent-thread-files-v1` | 7 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 24 | `agent-thread-pages-v1` | 9 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 25 | `agent-thread-queue-v1` | 9 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 26 | `agent-thread-reads-v1` | 7 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 27 | `agent-thread-replies-v1` | 9 | `agentTasks` | ahead | DONE — `teamapi/thread_extensions.go` |
| 28 | `agent-threads-v1` | 7 | `agentTasks` | ahead | DONE — `teamapi/tasks.go` |
| 29 | `attachment-preview-v1` | 10 | `attachmentPreviews` | ahead | DONE — `teamapi/attachment_extras.go` |
| 30 | `attachment-thumbhash-v1` | 10 | `attachmentPreviews.thumbhash` | marker | DONE — `teamapi/attachment_thumbhash.go` |
| 31 | `background-processes-v1` | 9 | `backgroundProcesses` | ahead | DONE — `teamapi/host_resources_processes.go` |
| 32 | `browsing-memory-v1` | 9 | `admin.browsingMemory` | ahead | DONE — `teamapi/agent_memories_routes.go` |
| 33 | `cache-expiry-compaction-v1` | 10 | `admin.cacheExpiryCompaction` | ahead | DONE — `teamapi/misc_admin_routes.go` |
| 34 | `context-compaction-sizes-v1` | 10 | `admin.contextCompactionSizes` | ahead | DONE — `teamapi/misc_admin_routes.go` |
| 35 | `email-order-v1` | 10 | `email` | ahead | PARTIAL (módulo PARTIAL; string com produtor real) — `teamapi/crm_email_wire_caps.go` |
| 36 | `email-signature-cards-v1` | 10 | `email` | ahead | PARTIAL (módulo PARTIAL; string com produtor real) — `teamapi/crm_email.go` |
| 37 | `email-templates-v1` | 10 | `email` | ahead | PARTIAL (módulo PARTIAL; string com produtor real) — `teamapi/crm_email.go` |
| 38 | `events-v1` | 1 | `events` | ahead | DONE — `teamapi/events_routines.go` |
| 39 | `host-agent-limit-v1` | 10 | `admin.agentLimit` | ahead | DONE — `teamapi/host_admin.go` |
| 40 | `host-personality-v1` | 9 | `admin.personality` | ahead | DONE — `teamapi/host_personality.go` |
| 41 | `host-timezone-v1` | 7 | `admin.timezone` | ahead | DONE — `teamapi/host_admin.go` |
| 42 | `host-turn-limits-events-v1` | 10 | `admin.turnLimits` | marker | DONE — `teamapi/host_admin.go` |
| 43 | `host-turn-limits-v1` | 9 | `admin.turnLimits` | ahead | DONE — `teamapi/host_admin.go` |
| 44 | `local-servers-v1` | 9 | `admin.localServers` | ahead | DONE — `teamapi/host_resources_local_servers.go` |
| 45 | `machine-resources-v1` | 7 | `machine` | ahead | DONE — `teamapi/host_resources.go` |
| 46 | `media-approval-credits-v1` | 10 | `admin.mediaApprovalCredits` | ahead | DONE — `teamapi/usage_credits.go` |
| 47 | `memory-review-v1` | 7 | `admin.memoryReview` | ahead | DONE — `teamapi/agent_memories_routes.go` |
| 48 | `notification-rules-v1` | 10 | `notificationRules` | ahead | DONE — `push/notif_rules_push.go` |
| 49 | `prompt-cache-ttl-pi-v1` | 10 | `admin.promptCacheTtl` | ahead | DONE — `teamapi/misc_admin_routes.go` |
| 50 | `prompt-cache-ttl-v1` | 7 | `admin.promptCacheTtl` | ahead | DONE — `teamapi/misc_admin_routes.go` |
| 51 | `remote-chat-content-v1` | 10 | `admin.remoteChatContent` | ahead | DONE — `teamapi/browser_tail_store.go` |
| 52 | `routine-flows-v1` | 7 | `routineFlows` | ahead | MISSING (inv MISSING stale; attach fiado no daemon, sweep deferido) — `teamapi/routines_rest_caps.go` |
| 53 | `routine-recovery-v1` | 7 | `events` | ahead | MISSING (inv MISSING stale; attach fiado) — `teamapi/routines_rest_caps.go` |
| 54 | `shared-tables-v1` | 1 | `admin.sharedTables` | ahead | DONE — `teamapi/sync_tables_shared.go` |
| 55 | `storage-channel-v1` | 9 | `storage+channels` | ahead | DONE — `teamapi/storage_extras.go` |
| 56 | `storage-disk-v1` | 7 | `storage` | ahead | DONE — `teamapi/storage_extras.go` |
| 57 | `storage-user-files-v1` | 9 | `storage` | ahead | DONE — `teamapi/storage_extras.go` |
| 58 | `webhook-domain-v1` | 10 | `events` | ahead | DONE — `teamapi/webhooks.go` |
| 59 | `webhook-sender-secret-v1` | 9 | `events` | ahead | DONE — `teamapi/webhooks.go` |
| 60 | `webhook-tests-v1` | 7 | `events` | ahead | DONE — `teamapi/webhooks.go` |
| 61 | `workflow-folders-v1` | 10 | `workflows+workflowFolders` | ahead | DONE — `teamapi/workflow_folders.go` |
| 62 | `workflows-agent-files-v1` | 10 | `workflows` | marker | DONE — `teamapi/wf_misc_caps.go` |
| 63 | `workflows-answers-v1` | 10 | `workflows` | marker | DONE — `teamapi/wf_misc_caps.go` |
| 64 | `workflows-channels-v1` | 9 | `workflows` | marker | DONE — `teamapi/wf_misc_caps.go` |
| 65 | `workflows-media-v1` | 9 | `workflows` | ahead | DONE — `teamapi/wf_media_caps.go` |
| 66 | `workflows-pause-v1` | 10 | `workflows` | ahead | DONE — `teamapi/workflows.go` |
| 67 | `workflows-step-settings-v1` | 10 | `workflows` | ahead | DONE — `teamapi/wf_misc_caps.go` |
| 68 | `workflows-v1` | 7 | `workflows` | ahead | DONE — `teamapi/workflows.go` |
## Testes executados (PC, focados)

- `gofmt -w internal/teamapi/baseline_extras_caps.go internal/teamapi/baseline_extras_test.go` — ok
- `GOMAXPROCS=4 go build ./internal/teamapi` — primeiro falhou em
  `browser_view_caps.go` (lane paralela em escrita, redeclaração);
  após a lane corrigir: **ok**
- `GOMAXPROCS=4 go vet ./internal/teamapi` — **ok**
- `GOMAXPROCS=4 go test ./internal/teamapi -run TestBaselineExtras -count=1 -v`
  — **PASS** (2 testes, 0.011s)
- `GOMAXPROCS=4 go test ./internal/teamapi -count=1` — **ok** (5.614s)

## Linhas do coordenador (nenhum flip de código)

Nenhum anúncio muda. Só docs desatualizados (confirmar a linha antes
de aplicar — a árvore está se movendo):

1. `docs/bun-proposed-capabilities.md:3-14,27-33,190-240` — contagens e
   lista de extras stale (166 caps / 49 extras; atual: 195 / 68).
   Regenerar via `scripts/go-capability-coverage.py` sobre dump novo.
2. `docs/go-parity-inventory.md` §6 linhas de `routine-flows-v1` e
   `routine-recovery-v1` (~L258/L261) e §10 item 1 (~L626):
   "attach não chamado" está stale — `daemon.go` chama
   `routinesWiring.Attach(...)` (~L888) e ambos estão no dump.
   Corrigir status para DONE (flows com a ressalva do sweep).
3. (Opcional, fora desta lane) `Router.Compatibility()` anuncia
   caps since=10 a peers p9 — sem filtro por protocolo do peer;
   decisão de design host-wide, não por-capability.
