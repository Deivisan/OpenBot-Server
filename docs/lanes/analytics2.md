---
lane: analytics2
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da4805c9fffd1597GfK9C7h0Dh
updated: 2026-12-09T15:55:25Z
---

# Lane analytics2 — analytics/activity/runtime-snapshots (prefixo `analytics_ext_`)

## Início (2026-12-09T15:53:00Z)

Recon concluído antes de codar:

- Docs lidos: `AGENTS.md`, `docs/go-migration-prompt.md` (Progresso até
  2026-12-09, incl. onda 6-lanes e adiamentos usage/context-usage),
  `docs/go-parity-inventory.md` §1/§1.1/§6 (admin/host, agents, misc,
  baseline §9 linha 609: Analytics MISSING), `docs/bun-proposed-capabilities.md`
  (missing p9/p10: `agent-activity`, `agent-analytics`, `host-analytics`,
  `agent-runtime-snapshots`, `agent-duplication`, `agent-profile-generation`).
- Skills: `golang-how-to` → `golang-testing`, `golang-error-handling`,
  `golang-database`, `golang-context`.
- Pin Bun `5221b9a222` (fork `~/Projetos/openbot-0850`): literais em
  `packages/contracts/src/team-protocol/current.ts:358,659-695`,
  `provider-aware-codec.ts:44`, `v8-adapter.ts:1-42`; shapes em
  `ipc-agent-analytics.ts`/`ipc-host-analytics.ts`/`analytics-v1.ts`/
  `host-analytics-v1.ts`; rotas em `src/main/team-api/route-agents.ts:139-160`
  (host) e `:273-285` (agent); produtor em
  `src/backend/database/usage-report.ts` (agregação) +
  `agent-usage.ts` (record/read) + `usage-pricing.ts` (fallback de custo).

### Fatos do pin (evidência)

- Boxing Bun: `GET /v1/analytics` exige capability `host-analytics` no
  peer, senão 400 "Host analytics is not supported by this client."
  (`route-agents.ts:140-141`, i18n team.ts:193). Parseia query
  (startDate/endDate/timeZone [+agentId]) via `parseHostAnalyticsInput`,
  404 se agentId filtrado inexistente (exceto `openbot:workflows` com a
  capability workflows), remove `skills` da resposta e filtra a linha
  `openbot:workflows` de `agents` para peers sem workflows-v1
  (`route-agents.ts:148-159`). Sem requireAdmin.
- `GET /v1/agents/{id}/analytics`: gate `agent-analytics` (400 texto
  team.ts:196), 404 `agentNotFound` antes do parse, sem agent-level
  para GET (`route-agents.ts:271-284`). Produtor `agents.getAnalytics`
  = `AgentUsage.read` (strip de agents/providerDaily/skills).
- Agregação (`usage-report.ts:27-185`): lê `agent_usage_records`,
  `agent_usage_activity`, `agent_usage_skill_loads` na janela
  UTC `[start-1d, end+2d)`; baldes por dia (semeados para todo o
  range, zeros fora de dado), modelo (provider+model), agente e
  provider/dia; `missingUsageTurns` = turnos de activity sem record
  com tokens reportados; `collectionStartedAt` = `schema_migrations`
  v15 `applied_at` (lança "Analytics schema is unavailable." sem a
  linha); custo = `estimated_cost_usd` armazenado, fallback
  `estimateUsageCost` (tabela de preços `usage-pricing.ts`, sem
  preços `opencode:` — provider único do Go).
- `agent-activity`: marker de evento `turn-progress`
  (`team-api-server.ts:4242`); emissor Bun
  `turn-lifecycle.ts:4902-4923` (`#emitTurnProgress`, detail/running
  de openTools/activity/error/retry). Driver Go emite
  turn-started/chunks/turn-completed — sem emissor de turn-progress.
- `agent-runtime-snapshots`: marker de evento `runtime-snapshot` +
  frame `runtime-snapshot-request` (`team-api-server.ts:4243,2836`);
  Go responde `false` ao control request
  (`remote/sync_transport.go:200-207`) e não emite snapshots
  (mesma lacuna de `context-usage-v1`, lane usage2).
- `agent-duplication`: `POST /v1/agents/{id}/duplicate`
  (`route-agents.ts:298-300`) → `duplicateAgent` copia workspace,
  avatar, receipt por operationId e layout
  (`agent-store.ts:402-574`, `duplication-gate.ts`). Go sem rota de
  criação de agente (só seam `extras.AgentCreator` sem implementação
  no daemon; `agent_ext.go:73-77`).
- `agent-profile-generation`: `POST /v1/agents/profile/generate|save`
  (`route-agents.ts:161-181`); generate = chamada LLM do provider
  (`profile-generation.ts:46`), save = criação de agente + layout
  (`agent-service.ts:3978`, shapes em `ipc-agent-profile.ts`). Mesmo
  produtor de criação ausente no Go.

### Estado Go no início

- `baseline_caps_ext.go` já assegura defs NÃO anunciadas de
  `agent-analytics`, `host-analytics`, `agent-activity`,
  `agent-runtime-snapshots`, `agent-duplication`,
  `agent-profile-generation` com seus refs do pin (precedente
  `deferredBaselineCapabilities`).
- Nenhum produtor de analytics: sem tabelas `agent_usage_*` lidas no
  Go (grep vazio fora menção em `rout_ext.go:47`); turns/ACP não
  reportam tokens/uso (grep em `internal/turns` vazio; lane usage2).
- `SQLStore` (`sqlstore.go`) sobre `*store.DB` com Query/Exec por ctx,
  tolerância a tabela ausente por `isNoSuchTable`/`tableExists`.

### Plano (arquivos novos, prefixo `analytics_ext_`)

1. `go/internal/teamapi/analytics_ext.go` — tipos do shape exato
   (`AnalyticsExtTotals` com tokens anuláveis, day/model/agent/
   providerDay, reports agent/host), parsers de range fiéis
   (`parseAnalyticsRange`/`parseAgentAnalyticsInput`/
   `parseHostAnalyticsInput` do pin), agregação portada de
   `usage-report.ts` sobre as tabelas Bun `agent_usage_*` +
   `schema_migrations` v15 (métodos `AnalyticsExt*` no `*SQLStore`
   deste arquivo), handlers das duas rotas GET com gates/ordens do
   Bun, `WithAnalyticsExt(store)` no padrão With* (anuncia
   analytics só com seam + schema v15 presente no attach; activity/
   runtime-snapshots/duplication/profile só asseguram def, nunca
   anunciam), builder puro do evento `turn-progress` (seam, sem
   emissor).
2. `go/internal/teamapi/analytics_ext_test.go` — testes herméticos
   sobre SQLite em `t.TempDir()` (fixture própria das tabelas
   `agent_usage_*`, sem rede/userData real).

Divergência deliberada documentada no header: custo usa só o
`estimated_cost_usd` armazenado (sem o fallback `estimateUsageCost`);
para o provider `opencode` (único do Go) o fallback do Bun também é
`null`, então a divergência só afeta linhas legadas de
claude/codex/grok/antigravity com custo armazenado nulo (contam como
`unpricedRecords`). Linhas da era Go (turnos do driver Go) ainda não
geram registros `agent_usage_*` — produtor de escrita é lane de
turns/usage separada; até lá a agregação lê exatamente o que o Bun
escreveu no mesmo DB.

NÃO edita arquivos existentes (`teamapi.go`, `daemon.go`, `admin.go`,
`sqlstore.go`, `baseline_caps_ext.go`, `go.mod`...). Sem
build/test/vet/commit (write-only); só `gofmt -w`.

## Marco: `analytics_ext.go` criado (gofmt ok, sem compilar)

- Tipos do shape exato do pin: `AnalyticsExtUsageTokens` (4 campos
  anuláveis), `AnalyticsExtTotals`, `AnalyticsExtDay`,
  `AnalyticsExtModel`, `AnalyticsExtAgentRow`,
  `AnalyticsExtProviderDay` (sem cachedInput — forma wire v1),
  `AnalyticsExtSkill`, corpos `AnalyticsExtAgentReport` /
  `AnalyticsExtHostReport` (agentId omitido sem filtro no host).
- Parsers fiéis: `parseAnalyticsRange` (textos exatos
  "Invalid analytics request." / "Invalid analytics date." /
  "Choose an analytics range of at most 367 days." /
  "Invalid analytics time zone.", ordem tz-tipo → datas → span →
  tz-validade), filtro de agente do host com
  "Invalid analytics agent filter." (≤256 UTF-16).
- Produtor `SQLStore.AnalyticsExtReport` (neste arquivo, via seam
  `AnalyticsExtStore`): porte balde-a-balde de `readUsageReport` —
  janela UTC `[start-1d, end+2d)`, dias semeados, buckets
  total/dia/modelo/agente/provider-day criados por toda linha
  in-range (inclusive activity user/assistant e turnos sem usage),
  `updatedAt` só de linhas in-day, tokens estritos
  (null ou inteiro seguro ≥0), custo só do `estimated_cost_usd`
  armazenado (NULL = unpriced), skills de
  `agent_usage_skill_loads` (tolerada ausente), ordenações do Bun
  (modelos estáveis por processedTokens desc; agentes desc+id;
  providerDaily data/provider; skills tokens/loads/nome).
  `collectionStartedAt` de `schema_migrations` v15; sem a linha ou
  sem as tabelas records/activity → `ErrAnalyticsSchemaUnavailable`
  (500 no dispatch, paridade do throw do Bun).
- Handlers: agent (gate de capability → existência 404 → parse →
  report sem agents/providerDaily/skills) e host (gate → parse →
  filtro → existência com exceção `openbot:workflows` →
  skills removidas, linha workflows filtrada para peer sem
  workflows-v1). Sem Admin flag — o Bun não exige admin nestas
  rotas (`route-agents.ts:139-160,273-284`).
- `WithAnalyticsExt(store)`: anexa/substitui as 2 rotas GET,
  assegura defs das 6 capabilities (idempotente com o baseline),
  anuncia `agent-analytics`+`host-analytics` SÓ com seam +
  schema v15 presente no attach; `agent-activity`,
  `agent-runtime-snapshots`, `agent-duplication`,
  `agent-profile-generation` ficam def não anunciada.
- Seam puro `AnalyticsExtTurnProgressEvent` +
  `AnalyticsExtNewTurnProgress` (regras de emissão do Bun:
  running só quando true, error só não-vazio, activity/retry só
  não-nil) — sem emissor, sem anúncio.

## Marco: `analytics_ext_test.go` criado (gofmt ok, sem compilar)

- Fixture hermética: reusa `sqlStoreFixture` (SQLite em
  `t.TempDir()`) + DDL próprio das tabelas Bun
  `schema_migrations` v15 / `agent_usage_records` /
  `agent_usage_activity` / `agent_usage_skill_loads`, linhas
  semeadas à mão. Zero rede, zero userData real, zero chaves.

## Conclusão (2026-12-09T15:55:25Z) — write-only, NÃO compilado

Arquivos:

- `go/internal/teamapi/analytics_ext.go` (1148 linhas) — tipos,
  parsers, handlers, `WithAnalyticsExt`, produtor SQLStore e seam
  turn-progress.
- `go/internal/teamapi/analytics_ext_test.go` (549 linhas) — 5
  testes herméticos (agregação, fuso, rotas+gates, filtro
  workflows, sem-schema, builder de evento — 6 contando o builder).
- `docs/lanes/analytics2.md` — este relatório.

`gofmt -w` aplicado (limpo; um `}` a mais no literal de refs foi
achado pelo gofmt e corrigido). Nenhum `go build/vet/test` rodado
(regra da lane). Auditoria manual de símbolos vs. pacote feita
(consts `AgentAnalyticsCapability` etc. reutilizadas de
`baseline_caps_ext.go`; helpers `browserEmptyCapGate`,
`ensureCapabilityDefLocked`, `setAnnouncedLocked`, `utf16Len`,
`rowString`, `isNoSuchTable` conferidos por grep).

### Anunciadas × adiadas

| Capability | Estado | Motivo (produtor) |
|---|---|---|
| `agent-analytics` | **anunciada SÓ com seam + schema v15 no attach** | rota GET + agregação real sobre `agent_usage_*` (mesmo DB do Bun) + teste |
| `host-analytics` | **anunciada SÓ com seam + schema v15 no attach** | idem (incl. exceção/filtro `openbot:workflows`) |
| `agent-activity` | **não anunciada** (def assegurada) | sem emissor de `turn-progress` no driver Go; builder puro entregue como seam. Gatilho: turns emitir turn-progress de tool calls ACP |
| `agent-runtime-snapshots` | **não anunciada** (def assegurada) | sem produtor de snapshot; transport responde `false` ao `runtime-snapshot-request` (`remote/sync_transport.go`). Gatilho: produtor de snapshot + resposta no transport |
| `agent-duplication` | **não anunciada** (def assegurada) | sem produtor de criação de agente no Go (workspace/avatar/layout/receipt do Bun). Gatilho: lane de criação de agente |
| `agent-profile-generation` | **não anunciada** (def assegurada) | generate = LLM; save = criação de agente (ausente). Gatilho: criação + seam de geração via turn driver |

Sem schema v15 no attach (DB Go-novo), as rotas anexam mas nada
anuncia e o handler responde 500 (paridade do throw do Bun) —
nunca um timestamp fabricado.

### Números provados nos testes (assertados, não executados)

Cenário semeado (range 2026-12-07..09 UTC, agente a1): records
170 tokens @0.5 (completo), 15 tokens (incompleto+unpriced),
20 tokens @0.25 (outro provider/modelo), 1 fora da janela, 1 na
janela de leitura mas fora dos dias semeados; activity 2 turnos
(1 sem usage), 1 user, 1 assistant; skills pdf 2 loads/30 tokens
@0.03 (1 com tokens NULL).

- Totais: processedTokens **205**, uncached 120, cached 20,
  cacheCreation 0 (não-nulo), output 65, custo **0.75**,
  unpriced 1, incomplete 1, sessions **3**, turns **2**,
  missingUsageTurns **1**, user 1, assistant 1.
- Daily: 3 dias semeados; 12-07 vazio (tokens nulos), 12-08
  processed 185/turns 2/missing 1/sessions 2, 12-09 processed 20.
- Modelos: opencode/model-x 185 (share 185/205) > claude/claude-x
  20 > opencode/model-y 0 (só activity).
- providerDaily: (12-08, opencode, 185, 0.5) e (12-09, claude, 20,
  0.25); skills: pdf loads 2, tokens 30, agents 1, share 1.
- `updatedAt` = recorded_at do record de 12-09; fuso
  `Etc/GMT+3` joga o record de 02:00Z para o dia local 12-07.
- Gates: 404 agente desconhecido (agent e host), 400 textos
  exatos do pin para tz/data/span/filtro, 400 unsupported para
  peer sem a capability, `Validate()` verde com as duas
  anunciadas, nenhuma das 4 adiadas anunciada.

### Coordinator wiring (linhas exatas)

Âncoras conferidas em 2026-12-09 em `go/internal/daemon/daemon.go`:

1. Após o bloco do baseline (`daemon.go:590-592` hoje):

   ```go
   if announced := d.router.WithBaselineCapsExt(d.sqlStore); len(announced) > 0 {
       d.logf("daemon: baseline capabilities announced: %v", announced)
   }
   ```

   Acrescentar logo após:

   ```go
   if announced := d.router.WithAnalyticsExt(d.sqlStore); len(announced) > 0 {
       d.logf("daemon: analytics capabilities announced: %v", announced)
   }
   ```

   (Ordem vs. baseline é indiferente: os ensures são idempotentes
   e não mexem em `Announced`; depois do baseline as defs já
   existem. Nenhuma mudança em `teamapi.go`/`capabilityDefs()`.)

2. NÃO anunciar `agent-activity`/`agent-runtime-snapshots`/
   `agent-duplication`/`agent-profile-generation` no wiring: as
   defs já ficam asseguradas por `WithAnalyticsExt` (e pelo
   baseline); o flip é na mesma leva do produtor correspondente
   (item seguinte).

3. Ativação de `agent-activity` (lane de turns, fora desta lane):
   o driver emite `turn-progress` nos updates de tool call do ACP
   via `AnalyticsExtNewTurnProgress` + sink de eventos do bridge;
   então trocar a guarda no fim de `WithAnalyticsExt` para
   anunciar `AgentActivityCapability` junto.
4. Ativação dos dados da era Go (lane de turns/usage): o driver
   grava `agent_usage_*` (paridade `AgentUsage.record/startTurn/
   recordUsageMessage` do Bun) — sem isso, analytics lê só o que o
   Bun escreveu no mesmo DB.

### Rascunho para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Analytics (lane `analytics2`, write-only, sem build)
>
> `go/internal/teamapi/analytics_ext.go` + testes herméticos:
> rotas `GET /v1/agents/{id}/analytics` e `GET /v1/analytics` no
> shape exato do pin (gates de capability, 404 de agente, parse do
> range com textos do Bun, exceção/filtro `openbot:workflows`) e
> agregação real portada de `usage-report.ts` sobre
> `agent_usage_records/activity/skill_loads` do DB compartilhado
> (dias semeados, buckets por modelo/agente/provider-dia,
> missingUsageTurns, skills). `WithAnalyticsExt` anuncia
> `agent-analytics`+`host-analytics` só com o seam `*SQLStore` e o
> schema v15 presente no attach (sem ele, 500 honesto — paridade do
> throw do Bun, `collectionStartedAt` nunca fabricado).
> `agent-activity` (builder puro de `turn-progress`, sem emissor no
> driver), `agent-runtime-snapshots` (transport segue `false`),
> `agent-duplication` e `agent-profile-generation` (sem produtor de
> criação de agente) ficam com def não anunciada e gatilho
> documentado. Custo: só `estimated_cost_usd` armazenado (fallback
> de pricing do Bun não portado; para opencode ele é null de todo
> jeito). Wiring: 1 chamada em `daemon.go` após
> `WithBaselineCapsExt`. Não verificado por build nesta lane;
> orquestrador roda `gofmt`+`go vet`+`go test`.

### Riscos / divergências honestas

1. **Dados da era Go invisíveis até o produtor de escrita**:
   turns executados pelo host Go não geram linhas
   `agent_usage_*` (driver sem recording de uso — mesma lacuna do
   lane usage2). A rota anuncia e agrega o histórico escrito pelo
   Bun no mesmo arquivo; números de atividade nova só aparecem
   depois da lane de turns/usage gravar as amostras. Se o
   orquestrador preferir não anunciar antes disso, o corte é não
   chamar `setAnnouncedLocked` no fim de `WithAnalyticsExt`
   (1 sítio).
2. **Custo sem fallback de pricing**: linhas legadas
   claude/codex/grok/antigravity com `estimated_cost_usd` NULL que
   o Bun precificaria na leitura (`estimateUsageCost`) contam como
   `unpricedRecords` aqui. Para `opencode` (único provider do Go)
   o fallback do Bun também retorna null — divergência zero nesse
   subconjunto.
3. **Fuso**: `time.LoadLocation` aceita nomes que o `Intl` do Bun
   rejeita (ex.: aceita variações) e vice-versa; rejeitamos `""` e
   `"Local"` explicitamente para casar com o `Intl`. `Etc/GMT+3`
   usado no teste de fuso depende de tzdata no ambiente de CI.
4. **Ordenação de modelos com empate** é estável pela ordem de
   leitura (`occurred_at, rowid`); o Bun não tem ORDER BY (ordem de
   rowid na prática) — empates podem divergir na ordem exibida,
   nunca nos valores.
5. **`providerDaily.cachedInput`** é somado no acumulador interno
   (paridade com o cell do Bun) mas omitido no wire v1, como faz o
   decoder `host-analytics-v1.ts`; clientes ipc o veriam se o Go
   um dia servir o shape ipc — hoje não serve.
6. **Skill loads sem tabela** (DB anterior à migração 0058 mas com
   v15) lê como zero skills em vez de erro — tolerância
   deliberada documentada no produtor; o Bun lançaria erro.
7. **Anúncio no attach**: `WithAnalyticsExt` lê o schema em
   `context.Background()` antes do lock (startup, sem dispatch em
   voo); DB migrado depois do attach só anunciaria no próximo boot.
