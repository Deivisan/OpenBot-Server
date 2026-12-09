---
lane: manifest_audit
status: done
model: muse-ember-1.1-free
session: ses_da400ed79ffe11zSRMLfDWtBDf
host: pc
updated: 2026-12-09T15:14:00-03:00
---

# manifest_audit — auditoria read-only de paridade (Go server-mode)

> Lane **read-only**: nenhum código editado, nenhum commit. Único arquivo gravado:
> este relatório. Artefatos de medição em `/tmp/opencode/` (`manifest_audit_gate.log`,
> `manifest_audit_vet.log`, `caps.txt`, `caps_1511.txt`, `manifest_audit_analysis.txt`,
> `manifest_audit_evidence.json`). A árvore estava **em movimento** (10 lanes
> gravando em paralelo): todo número abaixo é um snapshot com carimbo de hora —
> re-rode o dump antes de citar.

## TL;DR (snapshot final: dump 2026-12-09T15:13:42-03:00)

| Medição | Valor |
|---|---|
| Capabilities anunciadas no dump (sem conta/bridge) | **193 strings** (`/tmp/opencode/caps.txt`, 193 linhas, 0 duplicadas, ordenado) |
| Efetivo com bridge (`sync-v1`) | **194** (+2 marcadores `absent`: `mac-apps-limit-v1`, `workspace-only-process-limit-v1`) |
| Régua Bun-proposed p9 (teto do app) | **88/135 = 65,2%** · missing 47 |
| Régua Bun-proposed p10 | **130/194 = 67,0%** · missing 64 · extras Go 66 |
| Inventário §6 (287 = 294 − 7 ELECTRON-ONLY) | DONE 134 · PARTIAL 49 · MISSING 104 (foto em `d79126b`) |
| Recount fresco sobre o dump (§6, proxy announced-complete) | **ALL_ANNOUNCED 157 · SOME 1 · NONE 129** (+7 ELECTRON-ONLY = 294) |
| Gate `./scripts/go-gate.sh --full` | **VERMELHO** — 3 tentativas, exit 1 no passo `gofmt` (WIP alheio, §Gate) |
| `go vet ./...` isolado (15:13:26) | **exit 0** |
| `go build` hostd + `--dump-capabilities` + coverage (manual, 15:13:42) | **exit 0** |

Evolução dos dumps nesta sessão: 170 (14:49, pré-lane) → 190 (15:11:46) → **193 (15:13:42)**.
Entre o 1º e o 2º: +20 strings (lista em `/tmp/opencode/manifest_audit_dump_stderr.log` vs anterior).
Entre o 2º e o 3º: +`installed-skills`, +`quiet-turn-v1`, +`vault-member-save-v1` (attach no stderr:
`feedback/memories attached: [quiet-turn-v1 vault-member-save-v1 installed-skills]`).

## Gate — tentativas exatas (brief item 6)

Comando do brief (`./scripts/go-gate.sh --full > /tmp/opencode/manifest_audit_gate.log 2>&1`),
3 execuções, todas `exit 1` **antes** de vet/test/build (passo `gofmt -l ./cmd ./internal`):

| Tentativa | Hora | Arquivos não formatados (log exato) |
|---|---|---|
| 1 | ~15:09 | `internal/teamapi/feedback_wire_test.go`, `internal/teamapi/hosted_sites_caps.go` |
| 2 | ~15:11 | `internal/remote/chat_wire_image_routes.go`, `internal/teamapi/chat_wire_contextops.go`, `internal/teamapi/chat_wire_test.go` |
| 3 | 15:13:31 | `internal/teamapi/agent_create.go` (nascido segundos antes; ainda sujo no snapshot 15:13:51) |

Padrão: arquivo é formatado pelo dono em minutos, mas outra lane cria arquivo novo
sem formatar em seguida (janela limpa observada em 15:10:11 e 15:13:16 durou segundos).
Nenhum arquivo de lane foi tocado por esta lane. Como o gate nunca passou do passo 0,
**`go test ./...` via gate não foi executado**; evidência equivalente recolhida à mão,
sem editar fonte: `GOMAXPROCS=4 go vet ./...` → exit 0 (15:13:26);
`go build -trimpath -o /tmp/opencode/go-hostd ./cmd/openbot-go-hostd` → exit 0 (15:13:42);
dump com userData/workdir temporários (mesma lógica de `go-gate.sh:63-77`) → exit 0;
`python3 scripts/go-capability-coverage.py /tmp/opencode/caps.txt` → exit 0 (números acima).

## Rota + handler + produtor (brief itens 2–3)

**Correção à premissa do brief:** `Router.Validate()` **não roda no startup** hoje.
`grep '\.Validate\b' go/internal go/cmd --include='*.go' | grep -v _test` → nenhum caller
produtivo (só comentários em `teamapi.go:11,153,360-365`, `extras.go:200`, `whatsapp_caps.go:88`
afirmando o contrário). Quem garante *announced ⇒ handler* em runtime é o filtro de
`Capabilities()` (`teamapi.go:389-406`): def anunciada com qualquer rota sem handler é
**silenciosamente omitida** do dump/compatibility. `Validate()` roda nos testes
(dezenas de `*_test.go` chamam `router.Validate()`). Consequência prática para o dump:
toda cap **presente** no dump tem handler para **todas** as suas rotas declaradas
no instante do dump — prova por construção + exit 0 do dump. O risco inverso
(um flip `Announced=true` sem handler sumir do dump sem alarme) só é pego em teste.

Verificações executadas:

- **Base `capabilityDefs()`** (`teamapi.go:440+`, parse estático): 52 defs, 7 com
  `Announced: true` literal — **todas no dump**, 0 nomes duplicados. Zero-route entre elas:
  `capability-baseline-v1`, `long-capability-lists-v1` (marcadores baseline, §9 do inventário).
- **`extras.Capabilities()`** (`extras/extras.go:138`): 4 `true` (`dashboard-v1`,
  `sidebar-pins-v1`, `sidebar-folders-v1`, `library-folders-v1`) — todos no dump;
  4 `false` (`agent-publish-v1`, `agent-install-v1`, `agent-import-v1`, `hermes-import-v1`) — todos fora.
- **Produtor (literal)**: para as 193 caps do dump, ≥1 arquivo Go não-teste contém o
  literal da capability (`manifest_audit_evidence.json`) — **0 caps sem evidência**.
  Apêndice A traz cap → arquivo(s) produtor(es).
- **Sem regressão**: único DONE do inventário fora do dump é `sync-v1` — esperado:
  só anuncia com bridge/conta (`daemon/admin.go`, dump sem conta; coverage conta
  `BRIDGE_ONLY` à parte). Nenhum outro DONE sumiu.
- **Caps zero-rota/marker/evento anunciadas** (passam vacuously em Validate/Capabilities;
  produtor = projeção/evento, conferido por amostragem): 35 módulos da §6 marcados
  “no own HTTP routes” estão ALL_ANNOUNCED (lista em `manifest_audit_analysis.txt` §J;
  +2 são os absent markers, que não estão no dump). Amostras verificadas a fundo:
  - `agent-activity` — cadeia real: tracker `turns/agent_events.go:247` emite
    turn-progress; hook `turns/agent_events_wire_hook.go:146` (`Attach` só anuncia
    com hook); daemon `daemon.go:609-615` passa `ResolveEmitter` sobre `remoteGlue`.
    Ressalva documentada no código: com resolver, anuncia já e eventos caem até a
    bridge existir — comportamento intencional, não cap fabricada.
  - `workflows-{channels,answers,agent-files}-v1` — markers route-less anunciados
    com o attach de workflows (`wf_misc_caps.go:62-68`): dado monta sobre superfícies
    já servidas (canais, run routes). Precedente `browser_empty.go` citado no arquivo.
  - `workflows-step-settings-v1` — **produtor parcial**: rota responde os valores
    persistidos, mas o writer do engine ainda não grava (`wf_misc_caps.go:28-35`);
    até lá responde nulls. Anuncia mesmo assim — classificar como PARTIAL-espiritual.
  - `email-{order,templates,signature-cards}-v1` — reais: order via overview
    (`crm_email_wire_caps.go:24`), templates/signature via handlers sobre template
    store (`crm_email.go:115-118`). Restante do módulo `email-v1` (6/9 strings) segue
    não anunciado — único módulo SOME_ANNOUNCED.
  - `remote-chat-content-v1` — rota read/update + store de preferência reais
    (`browser_tail_caps.go:204,286,305`; `browser_tail_store.go:10`).
  - `quiet-turn-v1` (flip novo 15:11→15:13) — flag `quiet` existe no produtor de
    eventos de turno (`turns/doc.go:29`, `turns/agent_events.go:756`); attach logado.
    Cobertura e2e do peer-gating não re-verificada nesta lane (read-only).
- **Rotas duplicadas (estático, 12 chaves Método+Pattern normalizado)**: nenhuma
  duplicada viva confirmada; classificadas:
  - *Upsert intencional* (mesma rota, handler trocado in-place, sem 2ª linha na tabela):
    `/v1/admin/agents/update-marketplace`, `/v1/agents/{id}/retry-turn[/model]`,
    `/v1/agent-usage-limit/{list,switch}`, `/v1/agent-model-inputs/list`,
    `/v1/usage-credits/list`, `/v1/admin/host/identity` — sítios em
    `agent_access_routes.go`/`agent_settings_routes.go`/`host_admin.go` (base) ×
    `agent_tail_caps.go:841,852-867` × `announce_audit_caps.go:338-366` (re-bind via seam).
  - *Dead code*: `whatsappWiringExtraRoutes` (`connectors/whatsapp_wiring.go:747`)
    sem caller — quem roda é `whatsappCapsExtraRoutes` (`connectors/routes.go:63`,
    com `Admin: true`). As 4 rotas whatsapp read-only/every-message aparecem 2× no
    estático, 1× em runtime.
  - *Latente*: `turn_retry.go:96-97` faz `append` incondicional de rota+def;
    `agent_ext.go:305-321` faz append-se-ausente; tail/audit fazem upsert. Hoje a cap
    está **não anunciada** (driver nil) e inerte; se dois attaches rodarem com driver,
    a tabela pode ganhar duplicatas com first-match-wins (`teamapi.go:237+`).
- **Dois pontos de decisão vivos e inertes**: daemon chama
  `WithAgentTailCapabilities` (`daemon/admin.go:290`) **e**
  `WithAnnounceAuditCapabilities` (`daemon/admin.go:296`) para as mesmas caps;
  stderr dos dois dumps: `agent tail attached: []`, `announce audit attached: []`.
  Sem producers passados, nenhum flip — mas quem passar producer aos dois cria
  corrida de precedência (último upsert vence).
- **Caps fora da §6 no dump: 23** — baseline literals (`conversation-pagination`,
  `conversation-unread`, `*-attachments` ×6, `installed-skills`), markers
  (`capability-baseline-v1`, `long-capability-lists-v1`, `agent-activity`,
  `browser-secret-handoff`, `queue-window-v1`, `sidebar-layout`, `model-scoped-usage`,
  `channel-{chats,delete,task-cancel}-v1`), versionadas §8 (`vault-v2/v3/v4`,
  `channel-task-waits-v2`). Nenhuma é duplicata de string (dump 193 = 193 únicos).

## Tabela por área (brief item 1)

Colunas: inventário §5/§6 (foto `d79126b`) × recount fresco (dump 15:13:42;
ALL = todas as strings do módulo no dump/absent; NONE = nenhuma).

| Área | Inv DONE/PART/MISS | Fresh ALL/SOME/NONE | Ainda NONE (módulos) |
|---|---|---|---|
| agents | 15/6/5 | 15/0/11 | background-work, create-operation, error-link, plan-steps, welcome (MISS) + import, install, model-inputs, publish, turn-retry, update (PART) |
| memories | 5/1/1 | 5/0/2 | memory-source (PART), memory-changes |
| instructions | 1/0/0 | 1/0/0 | — |
| folders & library | 3/0/2 | 3/0/2 | agent-folders, channel-folders |
| sidebar & dashboard | 2/0/0 | 2/0/0 | — |
| pins & sidebar | 1/0/0 | 1/0/0 | — |
| conversations & messages | 5/0/3 | 5/0/3 | chat-history, conversation-delta-item-type, message-client-id |
| channels | 8/0/1 | 8/0/1 | channel-picture |
| threads | 9/0/1 | 9/0/1 | agent-thread-requests |
| tasks & queue | 8/0/2 | 8/0/2 | queue-hold (+sign-in), queue-welcome |
| routines | 6/0/6 | 6/0/6 | flow-stop, flows, recovery, results, results-whatsapp, run-command |
| admin/host | 10/5/9 | 10/0/14 | focus-use, host-admin, host-appearance, host-key-rotation, signal-home (PART) + member-update, release, restart, update(+early-access), hosted-sites, owner-transfer, server-audit, safe-mode |
| storage | 3/0/1 | 3/0/1 | storage-workflow-files |
| files & attachments | 5/3/0 | 5/0/3 | instance-transfer ×3 (PART) |
| vault | 2/0/1 | **3**/0/0 | — (`vault-member-save-v1` promovido) |
| providers | 2/22/6 | 2/0/28 | 22 PART servidas-não-anunciadas + 6 MISS (antigravity, claude-api-key, codex-api-key, mistral, pool-models, accounts-events) |
| mcp | 1/3/0 | 1/0/3 | access, sign-in, sign-in-app (PART) |
| skills | 6/0/0 | 6/0/0 | — |
| connectors | 2/2/7 | **10**/0/1 | whatsapp-working-message |
| workflows | 3/0/19 | **8**/0/14 | presence, chats, credit-media(+unavail.), github, higgsfield, media-account, media-catalog, media-clips, media-service-account, media-size, media-transparent, portable, sunra |
| crm/email | 0/0/3 | 0/**1**/2 | crm, email-drafts; `email-v1` SOME (3/9: order, templates, signature-cards) |
| usage/credits | 6/1/2 | 6/0/3 | agent-usage-limit (PART), context-usage, openbot-credits-events |
| push | 5/0/3 | 5/0/3 | live-activity ×2, push-notification-workflows |
| voice | 3/2/0 | 3/0/2 | live-voice ×2 (PART honest-400, owner-declined) |
| browser | 9/2/1 (+4 ELE) | **10**/0/2 (+4) | secret-vault (PART), vault-skip |
| remote-screen | 0/0/1 | **1**/0/0 | — (`remote-chat-content-v1` promovido) |
| misc | 14/2/30 (+3 ELE) | **21**/0/25 (+3) | acp-registry, context-compact/reset, custom-agents, feedback-withdraw, media-approval-choice, model-steering, model-visibility ×2, near ×2, phone-feedback, prompt-detail/multi-select, reasoning-efforts, setting-link-markers, ui-block ×5, video-generation, webhook-agent-secret, hermes-import (PART), quiet-turn saiu do NONE (anunciado) |

**Promovidos desde a foto do inventário: 24 módulos** (MISSING/PARTIAL → ALL_ANNOUNCED):
connectors ×8 (bitwarden, discord-access, onepassword, password-managers,
whatsapp-agent, whatsapp-status-reactions + connectors/whatsapp de PARTIAL),
workflows ×5 (agent-files, answers, channels, media, step-settings), browser-view,
remote-chat-content, vault-member-save, misc ×7 (cache-expiry-compaction,
context-compaction-sizes, prompt-cache-ttl×2 strings, user-answer-turn,
webhook-domain/sender-secret/tests) + quiet-turn (PARTIAL→anunciado).
**Regressões: 0** (só `sync-v1` fora do dump sem conta, explicado acima).

### DONE/PARTIAL/MISSING medidos (brief item 4)

- **Inventário (referência, `d79126b`):** DONE 134 · PARTIAL 49 · MISSING 104 = 287.
  A §4 do inventário já estava mais nova (166 anunciadas pós-wave-c); a §1/§5/§6 não
  acompanhou — inventário internamente dessincronizado, precisa recount do orquestrador.
- **Medido agora (dump 193, sem bridge):** DONE-proxy **157** módulos com todas as
  strings anunciadas (**158** efetivos com bridge/`sync-v1`), SOME **1** (`email-v1`,
  3/9 strings), PARTIAL **45** (linhas PARTIAL do inventário ainda não anunciadas:
  49 − 4 promovidos [connectors-v1, whatsapp-connector-v1, browser-view-v1,
  quiet-turn-v1]; dump não enxerga “servida mas não anunciada”, então 45 é piso),
  MISSING ainda sem anúncio **83** (+1 DONE-inventário = `sync-v1`, só-bridge).
  Fecha: 157 + 1 + 45 + 83 + 1 (`sync-v1`) = **287** (ELECTRON-ONLY 7 à parte).
- **Régua do dono (Bun-proposed):** p9 **88/135 (65,2%)**, p10 **130/194 (67,0%)**.
  Missing p10 por área: agents 8, misc 16, workflows 4, usage 3, tasks 3,
  conversations 3, browser 2, memories 1, channels 1, connectors 1, vault 1 +
  21 baseline/registry fora dos 294 (`agent-analytics`, `agent-create-model`,
  `agent-duplication`, `agent-import-v2`, `agent-profile-generation`,
  `agent-runtime-snapshots`, `browser-control`, `direct-messages`,
  `file-request-id-v1`, `host-analytics`, `hosted-site-event-markers`,
  `local-providers{,-v2,-v3}`, `member-leave-v1`, `open-providers-v1`, `opencode`,
  `provider-many-accounts-v2`, `remote-desktop`, `routine{,-run}-event-markers`).
  Caveat de ambiente: `agent-analytics` tem produtor (`analytics_ext.go`) mas o gate
  de schema v15 não abre sobre userData descartável — no store real pode anunciar.

## Git / formato / vet (brief item 5)

Snapshot 2026-12-09T15:13:51-03:00: `git status --short` = **169 entradas**
(8 modified rastreados — `connectors/{connectors_test,routes}.go`,
`daemon/{admin,daemon,events}.go`, `remote/events.go`, `turns/uiblocks_ext.go`,
`tests/checks/connectors/routes_test.go` — + ~161 untracked de lanes em voo,
incl. este relatório). `gofmt -l ./cmd ./internal` (em `go/`): **1 arquivo**
(`internal/teamapi/agent_create.go`) nesse instante; limpo em 15:13:16.
`go vet ./...`: **exit 0** (15:13:26). **Gate: NÃO verde** (§Gate acima).

## Furos e riscos (numerados)

1. **`Validate()` não roda no startup** — comentários afirmam o contrário
   (`teamapi.go:11`, `whatsapp_caps.go:88`). Flip anunciado-sem-handler some do
   dump em silêncio; só teste pega. Sugestão ao coordenador abaixo (não aplicada).
2. **Gate continuamente vermelho por churn de gofmt** — lanes novas nascem sem
   `gofmt -w`; 3 tentativas em ~4 min, 3 arquivos diferentes. Processo, não código.
3. **`workflows-step-settings-v1` anunciada com produtor parcial** (writer ausente → nulls).
4. **Markers de workflows anunciados por side-projection** (channels/answers/agent-files):
   verdadeiras só enquanto as superfícies-base servirem os campos prometidos.
5. **Rotas: dead code + latente** — `whatsappWiringExtraRoutes` morto;
   `turn_retry.go` append incondicional ×3 caminhos de attach (hoje inerte).
6. **Dois decision points wired** (`agent_tail` + `announce_audit`, ambos `[]` hoje):
   precedência indefinida quando producers forem passados aos dois.
7. **`agent-activity` anuncia antes de haver peer** (resolver; eventos descartados
   sem bridge) — por desenho, mas é o único marker cujo gating é “hook presente” e não “feed live”.
8. **Inventário dessincronizado** (§1/§5 em 127-announced era, §4 em 166, dump em 193;
   refs de linha de `Validate` stale: citado `:352`, real `teamapi.go:365`).
9. **`email-v1` parcial 3/9** — módulo grande; core/suggest/files/sync/domain-rules/multi-account fora.
10. **Árvore móvel durante a auditoria** — dumps variaram 170→193 em 25 min; qualquer
    número citado sem carimbo de hora está errado por construção.

## Linhas do coordenador (sugestões — NADA aplicado por esta lane)

1. Startup gate (arquivo compartilhado `go/internal/daemon/daemon.go`, fim de `New()`
   após os attaches): adicionar log/falha com `d.router.Validate()` — âncora: logo após
   o último attach logado (`agentMs`/`misc admin attached`, fim do stderr de attach),
   antes de return. Efeito: flip sem handler vira erro de boot, não omissão silenciosa.
2. Remover (ou marcar) `whatsappWiringExtraRoutes` mortos —
   `go/internal/connectors/whatsapp_wiring.go:743-755` (sem caller; `routes.go:63` já usa a versão caps).
3. Escolher **um** decision point entre `WithAgentTailCapabilities` (`daemon/admin.go:290`)
   e `WithAnnounceAuditCapabilities` (`daemon/admin.go:296`) antes de passar producers reais.
4. Recount do inventário §1/§5/§6 a partir de dump fresco (este relatório §Tabela é o insumo).

## Próximos alvos sugeridos (ordem)

1. **Providers/MCP PARTIAL (22+3)** — maior bloco: rotas servidas, caps não anunciadas;
   precisa da ruling do dono (lock opencode-only) para anunciar com gate honesto ou manter.
2. **Baseline fora dos 294 no p10 (21)** — literals baratos primeiro
   (`installed-skills` já caiu; `routine-event-markers`, `hosted-site-event-markers` são markers).
3. **Workflows satellites restantes (11)** — media catalog/credits/clips/size/transparent,
   github, sunra, higgsfield, portable (seams já declarados em `wf_media_caps.go`/`wf_misc_caps.go`).
4. **Routines REST tail (6)** — flows/recovery/results/run-command/flow-stop.
5. **ui-block facets + prompt/context (misc)** — dependem do produtor ACP tool-call; não anunciar sem ele.
6. **Host lifecycle destrutivo** — decisão do dono (restart/update/release/transfer), como hoje.

## Verificação desta lane

Somente leitura + medições em `/tmp/opencode/`. Comandos-chave:
`./scripts/go-gate.sh --full` (×3, exit 1 gofmt — §Gate),
`GOMAXPROCS=4 go vet ./...` (exit 0), `go build` + `--dump-capabilities` (exit 0),
`python3 scripts/go-capability-coverage.py /tmp/opencode/caps.txt` (exit 0):
`announced (dump): 193 (+1 bridge-only, +2 absent markers)`, `p9 : 88/135 = 65.2% missing 47`,
`p10: 130/194 = 67.0% missing 64`. Análise completa: `/tmp/opencode/manifest_audit_analysis.txt`.

## Apêndice A — produtor por capability anunciada (dump 15:13:42)

Método: primeiro(s) arquivo(s) Go não-teste contendo o literal da capability
(`grep '"<cap>"'`). Handler para todas as rotas declaradas: garantido por
`Capabilities()` (`teamapi.go:389-406`) para toda cap presente no dump (§2 acima).

- `agent-access-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-active-queues-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-activity` — go/internal/teamapi/baseline_caps_ext.go
- `agent-admin-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-archived-threads-v1` — go/internal/teamapi/thread_extensions.go
- `agent-backup-model-effort-v1` — go/internal/teamapi/agent_settings2_routes.go
- `agent-backup-models-v1` — go/internal/teamapi/agent_settings2_routes.go
- `agent-builtin-memory-v1` — go/internal/teamapi/agent_memories_routes.go, go/internal/teamapi/teamapi.go
- `agent-colors-v1` — go/internal/teamapi/agent_appearance.go
- `agent-defaults-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-fast-mode-v1` — go/internal/teamapi/agent_settings2_routes.go
- `agent-hidden-v1` — go/internal/teamapi/hidden.go, go/internal/teamapi/teamapi.go
- `agent-host-settings-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-instructions-v1` — go/internal/teamapi/agent_settings_routes.go
- `agent-memories-v1` — go/internal/teamapi/agent_memories_routes.go, go/internal/teamapi/teamapi.go
- `agent-memory-limit-v1` — go/internal/teamapi/agent_memories_routes.go, go/internal/teamapi/teamapi.go
- `agent-new-chat-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-notification-levels-v1` — go/internal/teamapi/agent_settings2_routes.go
- `agent-pending-runtime-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-plan-card-v1` — go/internal/teamapi/agent_access_defaults.go
- `agent-queue-task-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-session-settings-v1` — go/internal/teamapi/settings.go, go/internal/teamapi/tasks.go
- `agent-speed-v1` — go/internal/teamapi/agent_settings2_routes.go
- `agent-task-limit-v1` — go/internal/teamapi/agent_settings_routes.go
- `agent-task-ui-blocks-v1` — go/internal/teamapi/uiblocks.go
- `agent-tasks-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-thread-branches-v1` — go/internal/teamapi/thread_extensions.go
- `agent-thread-files-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-thread-naming-v1` — go/internal/teamapi/welcome_naming.go
- `agent-thread-pages-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-thread-queue-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-thread-reads-events-v1` — go/internal/teamapi/reads_events.go
- `agent-thread-reads-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-thread-replies-v1` — go/internal/teamapi/thread_extensions.go
- `agent-threads-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `agent-voices-v1` — go/internal/teamapi/agent_ext.go
- `agent-waits-v1` — go/internal/teamapi/agent_ext.go
- `any-file-attachments` — go/internal/teamapi/baseline_caps_ext.go
- `attachment-dimensions-v1` — go/internal/teamapi/attachment_extras.go
- `attachment-preview-v1` — go/internal/teamapi/attachment_extras.go
- `attachment-ranges-v1` — go/internal/teamapi/attachment_extras.go
- `attachment-thumbhash-v1` — go/internal/teamapi/attachment_thumbhash.go
- `attention-queue-v1` — go/internal/teamapi/attention_queue.go
- `background-processes-v1` — go/internal/teamapi/host_resources_processes.go
- `bitwarden-connector-v1` — go/internal/connectors/bitwarden_connector.go, go/internal/teamapi/vault_connectors_caps.go
- `browser-element-notes` — go/internal/teamapi/browser_empty.go
- `browser-http-sign-in` — go/internal/teamapi/browser_empty.go
- `browser-navigation` — go/internal/teamapi/browser_empty.go
- `browser-page-state` — go/internal/teamapi/browser_empty.go
- `browser-permissions` — go/internal/teamapi/browser_empty.go
- `browser-secret-handoff` — go/internal/teamapi/browser_empty.go
- `browser-sign-in` — go/internal/teamapi/browser_empty.go
- `browser-sign-in-storage-v1` — go/internal/teamapi/browser_empty.go
- `browser-teach-v1` — go/internal/teamapi/browser_empty.go
- `browser-user-control` — go/internal/teamapi/browser_empty.go
- `browser-view` — go/internal/teamapi/browser_empty.go
- `browser-view-clipboard` — go/internal/teamapi/browser_empty.go
- `browser-view-context-menu` — go/internal/teamapi/browser_empty.go
- `browser-view-cursor` — go/internal/teamapi/browser_empty.go
- `browser-view-dialog-v1` — go/internal/teamapi/browser_empty.go
- `browser-view-frame-point` — go/internal/teamapi/browser_empty.go
- `browser-view-frame-size` — go/internal/teamapi/browser_empty.go
- `browser-view-page-copy-v1` — go/internal/teamapi/browser_empty.go
- `browser-view-viewport` — go/internal/teamapi/browser_empty.go
- `browsing-memory-v1` — go/internal/teamapi/agent_memories_routes.go, go/internal/teamapi/teamapi.go
- `cache-expiry-compaction-v1` — go/internal/teamapi/misc_admin_routes.go
- `capability-baseline-v1` — go/internal/teamapi/teamapi.go, go/internal/webrtc/frames.go
- `channel-attention-v1` — go/internal/teamapi/chan_ext.go
- `channel-browser-v1` — go/internal/teamapi/channels.go
- `channel-chats-v1` — go/internal/remote/chat_wire_image_routes.go, go/internal/teamapi/channels.go
- `channel-compact-availability-v1` — go/internal/teamapi/channels.go
- `channel-delete-v1` — go/internal/teamapi/channels.go
- `channel-isolation-v1` — go/internal/teamapi/channels.go
- `channel-page-tasks-v1` — go/internal/teamapi/channels.go
- `channel-seen-subtasks-v1` — go/internal/teamapi/chan_ext.go
- `channel-task-cancel-v1` — go/internal/teamapi/channels_send.go
- `channel-task-starts-v1` — go/internal/teamapi/chan_ext.go
- `channel-task-waits-v1` — go/internal/teamapi/chan_ext.go
- `channel-task-waits-v2` — go/internal/teamapi/chan_ext.go
- `chat-colors-v1` — go/internal/teamapi/agent_appearance.go
- `computer-activity-v1` — go/internal/teamapi/computer_activity.go
- `connectors-v1` — go/internal/connectors/routes.go, go/internal/teamapi/connectors.go
- `context-compaction-sizes-v1` — go/internal/teamapi/misc_admin_routes.go
- `conversation-file-search-v1` — go/internal/teamapi/conv_ext.go
- `conversation-pagination` — go/internal/teamapi/baseline_caps_ext.go
- `conversation-unread` — go/internal/teamapi/baseline_caps_ext.go
- `conversation-unread-from-v1` — go/internal/teamapi/conversation_unread.go
- `dashboard-v1` — go/internal/extras/extras.go, go/internal/extras/service.go
- `discord-access-v1` — go/internal/connectors/discord_access.go, go/internal/teamapi/discord_access_caps.go
- `email-order-v1` — go/internal/teamapi/crm_email_wire_caps.go
- `email-signature-cards-v1` — go/internal/teamapi/crm_email.go
- `email-templates-v1` — go/internal/teamapi/crm_email.go
- `eml-attachments` — go/internal/teamapi/baseline_caps_ext.go
- `events-v1` — go/internal/teamapi/events_routines.go
- `github-skills-v1` — go/internal/skills/skills.go, go/internal/teamapi/teamapi.go
- `history-extent-v1` — go/internal/teamapi/conv_ext.go, go/internal/teamapi/sync_tables_producers.go
- `host-agent-limit-v1` — go/internal/teamapi/host_admin.go
- `host-personality-v1` — go/internal/teamapi/host_personality.go
- `host-timezone-v1` — go/internal/teamapi/host_admin.go
- `host-turn-limits-events-v1` — go/internal/teamapi/host_admin.go
- `host-turn-limits-v1` — go/internal/teamapi/host_admin.go
- `host-voice-model-v1` — go/internal/teamapi/agent_ext.go
- `inline-file-bodies-v1` — go/internal/teamapi/attachment_extras.go
- `installed-skills` — go/internal/teamapi/baseline_caps_ext.go
- `large-agent-lists-v1` — go/internal/teamapi/rout_ext.go
- `library-folders-events-v1` — go/internal/teamapi/rout_ext.go
- `library-folders-v1` — go/internal/extras/extras.go, go/internal/extras/service.go
- `local-servers-v1` — go/internal/teamapi/host_resources_local_servers.go
- `long-capability-lists-v1` — go/internal/teamapi/teamapi.go, go/internal/webrtc/frames.go
- `machine-resources-v1` — go/internal/teamapi/host_resources.go
- `mcp-many-servers-v1` — go/internal/teamapi/mcp_admin.go
- `media-approval-credits-v1` — go/internal/teamapi/usage_credits.go
- `media-attachments` — go/internal/teamapi/baseline_caps_ext.go
- `memory-review-v1` — go/internal/teamapi/agent_memories_routes.go, go/internal/teamapi/teamapi.go
- `message-delete-v1` — go/internal/teamapi/message_delete.go
- `message-pins-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `model-scoped-usage` — go/internal/teamapi/baseline_caps_ext.go, go/internal/teamapi/usage3_ext.go
- `model-switch-error-v1` — go/internal/teamapi/rout_ext.go
- `mp4-attachments` — go/internal/teamapi/baseline_caps_ext.go
- `notification-rules-v1` — go/internal/push/notif_rules_push.go, go/internal/teamapi/notification_rules.go
- `onepassword-connector-v1` — go/internal/connectors/onepassword_connector.go, go/internal/teamapi/vault_connectors_caps.go
- `password-managers-v1` — go/internal/teamapi/password_managers.go, go/internal/vault/pm_store.go
- `pending-approval-v1` — go/internal/acp/client.go, go/internal/teamapi/pending_inputs.go
- `pending-prompts-v1` — go/internal/acp/client.go, go/internal/teamapi/pending_inputs.go
- `prompt-cache-ttl-pi-v1` — go/internal/teamapi/misc_admin_routes.go
- `prompt-cache-ttl-v1` — go/internal/teamapi/misc_admin_routes.go
- `provider-many-accounts-v1` — go/internal/teamapi/providers_gated.go
- `provider-model-source-v1` — go/internal/teamapi/providers_gated.go
- `push-notification-threads-v1` — go/internal/push/push.go, go/internal/teamapi/push_threads.go
- `push-notification-voice-call-v1` — go/internal/teamapi/push_threads.go, go/internal/teamapi/tasks.go
- `push-notifications-android-v1` — go/internal/teamapi/push_registration.go, go/internal/teamapi/tasks.go
- `push-notifications-v1` — go/internal/teamapi/push_registration.go, go/internal/teamapi/tasks.go
- `queue-edit-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `queue-window-v1` — go/internal/teamapi/baseline_caps_ext.go
- `quiet-turn-v1` — go/internal/teamapi/agent_quiet_turn.go
- `remote-chat-content-v1` — go/internal/teamapi/browser_tail_store.go
- `routine-check-scripts-v1` — go/internal/teamapi/rout_ext.go
- `routine-pause-reasons-v1` — go/internal/teamapi/rout_ext.go
- `routine-quiet-answers-v1` — go/internal/teamapi/rout_ext.go
- `routine-run-place-v1` — go/internal/teamapi/rout_ext.go
- `routine-thread-turn-v1` — go/internal/teamapi/rout_ext.go
- `routines-once-v1` — go/internal/teamapi/routines_once.go, go/internal/teamapi/tasks.go
- `server-recap-v1` — go/internal/teamapi/rout_ext.go
- `shared-tables-v1` — go/internal/teamapi/sync_tables_shared.go
- `side-question-threads-v1` — go/internal/teamapi/side_question.go
- `side-question-v1` — go/internal/teamapi/side_question.go
- `sidebar-folder-pins-v1` — go/internal/teamapi/agent_ext.go
- `sidebar-folders-v1` — go/internal/extras/extras.go, go/internal/extras/service.go
- `sidebar-layout` — go/internal/teamapi/baseline_caps_ext.go
- `sidebar-pins-v1` — go/internal/extras/extras.go, go/internal/extras/service.go
- `skill-learning-v1` — go/internal/skills/skills.go, go/internal/teamapi/teamapi.go
- `skill-library-v1` — go/internal/skills/skills.go, go/internal/teamapi/teamapi.go
- `skill-problems-v1` — go/internal/skills/skills.go, go/internal/teamapi/teamapi.go
- `skills-admin-v1` — go/internal/skills/skills.go, go/internal/teamapi/teamapi.go
- `skills-events-v1` — go/internal/skills/skills.go, go/internal/teamapi/teamapi.go
- `storage-channel-v1` — go/internal/teamapi/storage_extras.go
- `storage-disk-v1` — go/internal/teamapi/storage_extras.go
- `storage-user-files-v1` — go/internal/teamapi/storage_extras.go
- `subagents-v1` — go/internal/teamapi/subagents.go
- `svg-attachments` — go/internal/teamapi/baseline_caps_ext.go
- `thread-message-search-v1` — go/internal/teamapi/tasks.go, go/internal/teamapi/teamapi.go
- `ui-blocks-v1` — go/internal/teamapi/uiblocks.go
- `usage-credits-v1` — go/internal/teamapi/usage_credits.go
- `usage-groups-v1` — go/internal/teamapi/usage_credits.go
- `usage-read-failed-reason-v1` — go/internal/teamapi/usage_credits.go
- `usage-read-failed-v1` — go/internal/teamapi/usage_credits.go
- `usage-tertiary-v1` — go/internal/teamapi/usage_credits.go
- `user-answer-turn-v1` — go/internal/teamapi/conv_ext.go
- `vault-import-v1` — go/internal/teamapi/teamapi.go, go/internal/teamapi/vault_import.go
- `vault-member-save-v1` — go/internal/teamapi/vault_import_member_save.go
- `vault-v1` — go/internal/teamapi/admin.go, go/internal/teamapi/teamapi.go
- `vault-v2` — go/internal/teamapi/admin.go, go/internal/teamapi/teamapi.go
- `vault-v3` — go/internal/teamapi/admin.go, go/internal/teamapi/teamapi.go
- `vault-v4` — go/internal/teamapi/admin.go, go/internal/teamapi/teamapi.go
- `voice-transcription-v1` — go/internal/teamapi/voice_transcription.go
- `webhook-domain-v1` — go/internal/teamapi/webhooks.go
- `webhook-sender-secret-v1` — go/internal/teamapi/webhooks.go
- `webhook-tests-v1` — go/internal/teamapi/webhooks.go
- `whatsapp-agent-connector-v1` — go/internal/connectors/whatsapp_agent_connector.go, go/internal/teamapi/whatsapp_agent_caps.go
- `whatsapp-connector-v1` — go/internal/connectors/routes.go, go/internal/teamapi/connectors.go
- `whatsapp-every-message-v1` — go/internal/connectors/whatsapp_wiring.go, go/internal/teamapi/whatsapp_caps.go
- `whatsapp-read-only-v1` — go/internal/connectors/whatsapp_wiring.go, go/internal/teamapi/whatsapp_caps.go
- `whatsapp-status-reactions-v1` — go/internal/connectors/whatsapp_status_prefs.go, go/internal/teamapi/whatsapp_status_caps.go
- `workflow-folders-v1` — go/internal/teamapi/workflow_folders.go
- `workflows-agent-files-v1` — go/internal/teamapi/wf_misc_caps.go
- `workflows-answers-v1` — go/internal/teamapi/wf_misc_caps.go
- `workflows-channels-v1` — go/internal/teamapi/wf_misc_caps.go
- `workflows-media-v1` — go/internal/teamapi/wf_media_caps.go
- `workflows-pause-v1` — go/internal/teamapi/workflows.go
- `workflows-step-settings-v1` — go/internal/teamapi/wf_misc_caps.go
- `workflows-v1` — go/internal/teamapi/workflows.go
- `workspace-directory-v1` — go/internal/teamapi/rout_ext.go
- `zip-attachments` — go/internal/teamapi/baseline_caps_ext.go
