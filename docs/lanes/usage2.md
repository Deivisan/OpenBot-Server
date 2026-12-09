---
lane: usage2
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da4938354ffdWJgxx2Hs22rQhN
updated: 2026-12-09T15:33:55Z
---

# Lane usage2 — usage/credits projections + routes (prefixo `usage_ext_`)

## Início (2026-12-09T15:31:40Z)

Recon concluído antes de codar:

- Docs lidos: `docs/go-migration-prompt.md`, `docs/go-parity-inventory.md`
  §1/§1.1/§6 (área usage/credits, linhas 430-442: DONE 1 · PARTIAL 2 ·
  MISSING 6), `docs/bun-proposed-capabilities.md` (área usage/credits
  linhas 165-174: 8 caps Bun propõe, Go não anuncia nenhuma).
- Skills: `golang-how-to` → `golang-testing`, `golang-error-handling`,
  `golang-context`.
- Pin Bun `5221b9a222` (fork `~/Projetos/openbot-0850`): codecs
  `agent-usage-limit-v1.ts`, `context-usage-v1.ts`,
  `openbot-credits-events-v1.ts`, `usage-credits-v1.ts`,
  `usage-groups-v1.ts`, `usage-read-failed-v1.ts`,
  `usage-read-failed-reason-v1.ts`, `usage-tertiary-v1.ts` lidos na íntegra.
- Repo Go: `usage_credits.go` + `usage_credits_routes.go` (padrão With*),
  `agent_settings_routes.go` (agent-usage-limit com seam), `store.go`.

### Fatos do pin (evidência)

- Os 4 caps de projeção (`usage-groups-v1`, `usage-tertiary-v1`,
  `usage-read-failed-v1`, `usage-read-failed-reason-v1`) são
  *side-projections* `withX(projected, source, sending)` sobre payloads
  `AccountUsage {limits[]}` das rotas `GET /v1/agents/usage` e
  `GET /v1/agents/{id}/usage` e dos eventos `usage-changed`
  (`v8-adapter.ts:262-265`, `v8-base-adapter.ts:211-216`). O Go hoje não
  serve nenhuma das duas rotas nem emite `usage-changed`.
- `context-usage-v1` projeta `contextStates`/`threadContextStates` em
  eventos `runtime-snapshot` (`context-usage-v1.ts`, `v8-base-adapter.ts:74`).
  O Go não emite `runtime-snapshot` (só responde `false` ao control
  `runtime-snapshot-request`, `remote/sync_transport.go:206`).
- `openbot-credits-events-v1` é evento-only `{type:"openbot-credits-changed"}`
  (`team-api-server.ts:4241` mapeia o evento para a capability).
- Produtor Bun do snapshot: `ProviderRuntime.usage()` →
  `normalizeAccountUsage` (`src/backend/agent/account-usage.ts`); para o
  provider `opencode` (único no Go) lê `readOpenCodeGoUsage`
  (`src/backend/opencode-usage.ts`): `GET https://opencode.ai/zen/go/v1/usage`
  com credencial do `auth.json`/DB do opencode ou `apiKey("opencode")`,
  mapeando `usage.{rolling,weekly,monthly}` → primary/secondary/tertiary
  (`opencode-usage.ts` `openCodeGoRateLimits`).

### Estado Go no início

- `WithUsageCredits` já ligado em `daemon/daemon.go:517` só com `Dir`:
  `usage-credits-v1` honesto-vazio e NÃO anunciado.
- `WithAgentUsageLimit` já ligado em `daemon/admin.go:142` só com `Store`:
  lista honesta-vazia, switch 400 honesto, NÃO anunciado.
- Sem rotas `agents/usage`, sem produtor de snapshot, sem eventos
  `usage-changed`, sem contabilidade de contexto (ACP/turns não reportam
  tokens/uso — grep em `internal/acp` e `internal/turns` vazio para usage).

### Plano (arquivos novos, prefixo `usage_ext_`)

1. `go/internal/teamapi/usage_ext.go` — tipos `AccountUsage*` (shape de
   `ipc-agent-status.ts`), validators/sanitizer, projeções puras `With*`
   (map-based, espelhando os codecs), `WithRuntimeSnapshotContextUsage`,
   eventos credits, normalização do snapshot (`NormalizeAccountUsage`,
   `OpenCodeGoUsage`) e adaptador `creditsOf`.
2. `WithUsageExt(store, deps)` — rotas baseline `GET /v1/agents/usage` e
   `GET /v1/agents/{id}/usage` atrás de seam de snapshot; anuncia
   groups/tertiary/readFailed/reason SÓ com seam; context-usage e
   openbot-credits-events com entrada de manifesto NÃO anunciados.
3. `go/internal/teamapi/usage_ext_test.go` — testes herméticos.

NÃO edita `usage_credits.go`/`usage_credits_routes.go`, `teamapi.go`,
`daemon.go` etc. Sem build/test/commit (write-only); só `gofmt -w`.

## Marco: `usage_ext.go` criado (gofmt ok, sem compilar)

- Tipos `AccountUsage{Window,Group,Limit}` = `ipc-agent-status.ts`;
  sanitizer espelha `isAccountUsage` (id ≤128 UTF-16, accountId
  `default|a[0-9a-f]{16}` via `IsValidUsageCreditAccountID`,
  reason⇒readFailed, ≤16 grupos/modelos — `MAX_USAGE_GROUPS` vale
  para os dois em `isAccountUsageGroup`).
- Projeções puras map-based: `WithUsageGroups/EventGroups`,
  `WithUsageTertiary/EventTertiary`, `WithUsageReadFailed/EventReadFailed`,
  `WithUsageReadFailedReason/EventReadFailedReason` (mensagens de erro
  dos codecs preservadas); `WithRuntimeSnapshotContextUsage` +
  tipos/validator de context state (`context-usage-v1.ts`).
- Normalização do produtor: `NormalizeAccountUsage`
  (`account-usage.ts`: fallback `limitId ?? "codex"`, clamp 0..100,
  credits presente⇒`creditsAvailable` default false, grupos/tertiary/
  sharedQuota só em snapshot de 1 limit), `OpenCodeGoUsage`
  (`opencode-usage.ts`: rolling 300m primário, binding weekly/monthly
  secundário, outro terciário), `ReadFailedUsageLimit`.
- `CreditsOfLimits`/`UsageCreditsFuncFromSnapshot` = `creditsOf` de
  `route-usage-credits.ts` sobre o mesmo seam.
- Eventos bare: `OpenBotCreditsChangedEvent`, `UsageCreditsChangedEvent`
  + parsers (espelham `openBotCreditsEvent`/`usageCreditsEvent`).
- `WithUsageExt(Store, UsageExtDeps) []string`: rotas baseline
  `GET /v1/agents/usage` (filtro sign-in `accountId==nil`,
  `route-agents.ts:221-225`) e `GET /v1/agents/{id}/usage` (404
  `agent_not_found` via `Store.Agent` antes do produtor; id inválido
  400 como `validIdentifier`/`pathIdentifier`). Anuncia os 4 caps de
  projeção só com seam; os outros 2 com def vazia não anunciada.
- Decisão registrada: `agent-usage-limit-v1` NÃO é fechado aqui —
  falta produtor `updateAgent(leaveUsageLimit)` + `UsageLimitGate`;
  o Go não tem rota de update de agente e um writer paralelo de
  `agent_json` nesta lane arriscaria o estado escrito pelo Bun.
  Fica para a lane de agentes (seam `Switcher` já existe).

## Conclusão (2026-12-09T15:33:55Z) — write-only, NÃO compilado

Arquivos:

- `go/internal/teamapi/usage_ext.go` (1496 linhas) — tipos/projeções/
  normalização + `WithUsageExt`.
- `go/internal/teamapi/usage_ext_test.go` (745 linhas) — 9 testes
  herméticos (fakes em memória, zero disco/rede).
- `docs/lanes/usage2.md` — este relatório.

`gofmt -w` aplicado nos dois arquivos Go; nenhum `go build/vet/test`
rodado (regra da lane). Auditoria manual de símbolos vs. pacote feita
(helpers reutilizados conferidos por grep: `utf16Len`,
  `truncateUTF16`, `validIdentifier`, `IsValidUsageCreditAccountID`,
  `IsValidUsageProviderID`, `ensureCapabilityDefLocked`,
  `setAnnouncedLocked`, `routeRefsOf`).

### Anunciadas × adiadas

| Capability | Estado | Motivo (produtor) |
|---|---|---|
| `usage-tertiary-v1` | anunciada SÓ com seam de snapshot | rota `GET /v1/agents/usage` + `/{id}/usage` servem `limits[].tertiary`; produtor = seam `UsageExtSnapshotFunc` (análogo `ProviderRuntime.usage`) |
| `usage-read-failed-v1` | anunciada SÓ com seam | idem; linhas `readFailed` do snapshot atravessam; sem seam, snapshot vazio honesto |
| `usage-read-failed-reason-v1` | anunciada SÓ com seam | idem (`readFailedReason` só beside `readFailed`) |
| `usage-groups-v1` | anunciada SÓ com seam | projeção portada/testada; a fonte atual opencode-go nunca emite grupos (Bun anuncia igual no headless p10) |
| `context-usage-v1` | **não anunciada** | projeção pura pronta/testada, mas host não emite `runtime-snapshot` e turns/ACP não reportam tokens — produtor: contabilidade de contexto do turn driver + emissor de snapshot |
| `openbot-credits-events-v1` | **não anunciada** | tipo/parser prontos; nenhum produtor dispara o evento (sem ProviderRuntime nem live-socket de conta no Go) |
| `usage-credits-v1` | gate existente (não tocado) | `WithUsageCredits` anuncia com seam `Credits`; esta lane entrega `UsageCreditsFuncFromSnapshot`/`CreditsOfLimits` (creditsOf) para o mesmo seam alimentar as duas superfícies |
| `agent-usage-limit-v1` | **não anunciada** (gate existente) | falta produtor: `updateAgent(leaveUsageLimit)` + holds do `UsageLimitGate`; Go sem rota de update de agente — lane de agentes |

Sem seam (wiring atual do daemon), as rotas respondem o snapshot
vazio honesto `{limits: []}` — paridade com o `NO_USAGE` do Bun para
opencode sem credencial (`opencode-usage.ts`).

### Evidência do pin (arquivo:linha)

- Codecs: `packages/contracts/src/team-protocol/usage-groups-v1.ts`
  (`withUsageGroups`), `usage-tertiary-v1.ts` (`withUsageTertiary`,
  `isUsageRoute`), `usage-read-failed-v1.ts`
  (`usageWithoutReadFailed`), `usage-read-failed-reason-v1.ts`,
  `context-usage-v1.ts` (`withRuntimeSnapshotContextUsage`,
  `isV1ContextState`), `openbot-credits-events-v1.ts`,
  `usage-credits-v1.ts` (`creditsOf` via rota), `agent-usage-limit-v1.ts`.
- Tipos: `packages/contracts/src/ipc-agent-status.ts`
  (`AccountUsage`, `AccountUsageLimit`, `AccountUsageWindow`,
  `AccountUsageGroup`, `MAX_USAGE_GROUPS=16`,
  `isAccountUsage`), `input-limits.ts:2` (`identifier: 128`),
  `ipc-agent-runtime.ts:158` (`AgentContextState` — wire v1 usa `botId`).
- Produtor Bun: `src/backend/agent/account-usage.ts`
  (`normalizeAccountUsage`, `readFailedUsageLimit`),
  `src/backend/opencode-usage.ts` (`readOpenCodeGoUsage`,
  `openCodeGoRateLimits`: rolling 300/weekly 10080/monthly 43200),
  `src/backend/protocol.ts:121` (`bindingWindow`),
  `src/main/team-api/route-agents.ts:221-225,287` (rotas usage),
  `src/main/team-api/route-usage-credits.ts:20-37` (creditsOf),
  `src/main/team-api-server.ts:4038` (filtro por peer),
  `:4240-4241` (evento→capability),
  `src/backend/agent-service.ts:2654` (`getUsage`),
  `src/main/application-services.ts:4451` (tópico credits).

## Coordinator wiring (linhas exatas)

Âncoras atuais conferidas em 2026-12-09:

1. `go/internal/daemon/daemon.go:517` (hoje):

   ```go
   d.router.WithUsageCredits(teamapi.UsageCreditsDeps{Dir: d.userData})
   ```

   Acrescentar logo após (rotas honestas já ligam; seams nil até o
   reader opencode-go existir):

   ```go
   d.router.WithUsageExt(d.sqlStore, teamapi.UsageExtDeps{Dir: d.userData})
   ```

2. Quando a lane de providers entregar o reader do snapshot
   (`GET https://opencode.ai/zen/go/v1/usage` + credenciais), trocar
   as duas linhas por:

   ```go
   d.router.WithUsageCredits(teamapi.UsageCreditsDeps{Dir: d.userData, Credits: teamapi.UsageCreditsFuncFromSnapshot(snapshot, false)})
   d.router.WithUsageExt(d.sqlStore, teamapi.UsageExtDeps{Dir: d.userData, Snapshot: snapshot})
   ```

   (`includeAccounts=false`: linhas de conta são admin-only no Bun e
   o seam não recebe role do peer — ver riscos.)

Nenhuma mudança em `teamapi.go`/`capabilityDefs()` é necessária: as
defs dos 6 caps são garantidas por `WithUsageCredits` (existente) e
por `WithUsageExt` (idempotente, refs nulas — projeções/evento sem
rotas próprias, precedente `memory-changes-v1`).

## Testes escritos (não executados)

`usage_ext_test.go`, 9 funções: nil-seam honesto/desanunciado +
404/400/405; seam rico (anúncio dos 4, filtro sign-in global,
tertiary/groups/readFailed+reason atravessando, scoped sem filtro);
sanitização de linhas inválidas; precedência `SnapshotForAgent`,
gate de existência antes do produtor, erros do produtor (400 de
`*Error`, 500 `host_error`); strip capability-off + supressão de
evento `usage-changed` todo-readFailed; projeções `With*` puras
(sending/receiving, id mismatch, não-mutação, wrappers de evento);
projeção context-usage (picking, filtro de categorias, reason de
compactação, sending filtra `windowTokens=0`, typed `Valid`);
`NormalizeAccountUsage` (clamp, credits default false, truncamento
UTF-16 de grupo, fallback codex, seleção por modelo); `OpenCodeGoUsage`
(binding weekly/monthly, ambos-100, clamp, NO_USAGE); adaptador
credits + integração com `WithUsageCredits`; parsers de evento.

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Usage/credits extensions: rotas de usage + projeções dos 6 módulos adiados (lane `usage2`, write-only, sem build)
>
> `go/internal/teamapi/usage_ext.go` + testes herméticos: tipos
> `AccountUsage*` do pin, projeções puras `withUsageGroups/Tertiary/
> ReadFailed/ReadFailedReason` (+ variantes de evento) e
> `withRuntimeSnapshotContextUsage`, normalização do produtor
> (`NormalizeAccountUsage`, `OpenCodeGoUsage` com binding
> weekly/monthly) e `creditsOf` sobre seam. `WithUsageExt(store, deps)`
> anexa `GET /v1/agents/usage` e `GET /v1/agents/{id}/usage` (404
> `agent_not_found` via store) e anuncia `usage-groups-v1`,
> `usage-tertiary-v1`, `usage-read-failed-v1`,
> `usage-read-failed-reason-v1` **só com seam de snapshot**;
> `context-usage-v1` e `openbot-credits-events-v1` ficam com def
> vazia não anunciada (sem emissor de `runtime-snapshot`/eventos no
> host). `usage-credits-v1` ganha o adaptador
> `UsageCreditsFuncFromSnapshot` para o mesmo seam;
> `agent-usage-limit-v1` segue adiado (produtor = updateAgent da
> lane de agentes). Wiring: 1 linha em `daemon.go` após
> `WithUsageCredits` (seams nil até o reader opencode-go existir).
> Não verificado por build nesta lane; orquestrador roda
> `gofmt`+`go vet`+`go test`.

## Riscos / divergências honestas

1. **Anúncio dos 4 caps é condicionado ao seam no wiring**: com o
   daemon atual (seams nil), nada anuncia — cobertura real continua
   0 até o reader opencode-go (HTTP + credencial do opencode) ser
   escrito (lane de providers). A lane entrega rotas/projeções/
   normalização testadas, não o fetch.
2. **Sem filtro por capability do peer**: Bun filtra readFailed e
   projeta campos por cliente (`v8-adapter`, `team-api-server.ts:4038`);
   o Go serve a forma anunciada do host para todos (divergência já
   existente em outras lanes; bridge não tem o filtro).
3. **Eventos `usage-changed` não são emitidos** (sem produtor de
   snapshot periódico): as variantes `WithUsageEvent*` são puras e
   testadas, mas nenhum evento sai pelo bridge hoje.
4. **`creditsOf` com contas**: o adaptador com `includeAccounts=true`
   expõe linhas de conta a qualquer membro; o wiring recomendado usa
   `false` até o glue plugar role no seam (o `ctx` do seam não carrega
   o peer — limitação já documentada em `UsageCreditsFunc`).
5. **`OpenCodeGoUsage`**: `Date.parse` do Bun aceita formatos além de
   RFC3339; o port aceita RFC3339/RFC3339Nano (o payload real do
   endpoint é ISO-8601). Ordem de `rateLimitsByLimitId` vira
   ordenada por chave (maps Go perdem a ordem do JSON).
6. **Id mismatch nas projeções**: ids não-string nunca casam no port
   (TS compararia `undefined===undefined`); só afeta payloads
   malformados, que o sanitizer de tipos já rejeitaria.
7. **`Dir` em `UsageExtDeps` é reservado** (paridade com
   `UsageCreditsDeps`); hoje nenhuma leitura de disco acontece na lane.
