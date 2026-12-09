---
lane: usage3
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da4805cd8ffdKQ7kfHSrFZ1wMB
updated: 2026-12-09T15:53:37Z
---

# Lane usage3 — produtor real OpenCode Go (reader) + anúncio `model-scoped-usage`

## Início (2026-12-09T15:51:42Z)

Recon concluído antes de codar:

- Docs lidos: `AGENTS.md`, `docs/go-parity-inventory.md` §6 área
  usage/credits (linhas 430-442), `docs/lanes/usage2.md`,
  `go/internal/teamapi/usage_ext.go` (seams `UsageExtSnapshotFunc`/
  `UsageExtScopedSnapshotFunc`, adaptador `UsageCreditsFuncFromSnapshot`,
  parsers `NormalizeAccountUsage`/`OpenCodeGoUsage`/
  `ReadFailedUsageLimit`).
- Skills: `golang-how-to` → `golang-testing`, `golang-error-handling`,
  `golang-context`, `golang-security` (segredo/token).
- Pin Bun `5221b9a222` (fork `~/Projetos/openbot-0850`):
  `src/backend/opencode-usage.ts` (`readOpenCodeGoUsage`
  :73-80, `readOwnCredentials` :95-121, `openCodeDatabasePath` :33-36,
  `newestStoredCredential` :307-318, `usageCredential` :324-331,
  `readConsoleServedCredential` :348-360, `readGoUsage` :367-393,
  `openCodeGoRateLimits` :397-410),
  `src/backend/agent/account-usage.ts` (`normalizeAccountUsage` :26,
  `readFailedUsageLimit` :22-24),
  `src/backend/process-confinement.ts` (`openCodeDataDirectory` :81-83),
  `src/backend/opencode-config.ts:156` (`OPENCODE_GO_PROVIDER`),
  call sites `agent/provider-runtime.ts:1191` e
  `backend/provider-drivers.ts:1100`
  (`readOpenCodeGoUsage(apiKey("opencode"))`), colapso de falha em
  `provider-runtime.ts:1238-1242` (vazio ⇒ sem linha) e
  `:1568-1578` (erro ⇒ `readFailedUsageLimit(provider, null)`).
- Go: `go/internal/account` não lê credencial do opencode;
  `go/internal/store` resolve userData (`paths.go`) e já usa o driver
  `modernc.org/sqlite` (`go.mod:10`, `store/db.go:14,56-59`) — o reader
  do `opencode.db` sai pelo mesmo driver, sem dependência nova.
  Wiring atual: `daemon/daemon.go:543` (`WithUsageCredits` só `Dir`),
  `:548` (`WithUsageExt` só `Dir`), `:590` (`WithBaselineCapsExt` —
  def de `model-scoped-usage` não anunciada,
  `teamapi/baseline_caps_ext.go:309-312`).

### Semântica do pin (evidência)

- Credenciais próprias, em ordem, distintas por token
  (`opencode-usage.ts:115-120`): ① DB `credential` mais nova de
  `opencode` console-served; ② DB `opencode-go` console-served;
  ③ chave `opencode-go` do auth (type `api`) ou `OPENCODE_API_KEY`,
  com trim; ④ chave `opencode` do auth só se `servedByConsole`
  (`:301-305`: sem `metadata.server` ⇒ true; senão origin+path ==
  `https://opencode.ai/console`).
- `OPENCODE_AUTH_CONTENT` inline substitui o `auth.json` e desliga o
  DB (`:98-111`); `OPENCODE_DB=":memory:"` desliga o DB (`:33-36`);
  DB usa `PRAGMA busy_timeout = 100` (`:31`,`:41`) e leitura da linha
  mais nova `ORDER BY active DESC, time_created DESC, id DESC`
  (`:310-315`), com credencial `key` (trim) ou `oauth`
  (access+orgID→workspace, não expirada, `:324-331`).
- Se o chamador passa `apiKey` (call sites acima), ela é a ÚNICA
  credencial (`:74`).
- HTTP: `GET https://opencode.ai/zen/go/v1/usage`, Bearer (+
  `x-opencode-org-id` quando workspace), timeout 10 s por tentativa
  (`:17-19`,`:362-377`); 401/403 ⇒ próxima credencial, outro status
  não-ok/erro de rede/JSON inválido ⇒ falha imediata (`:380-388`);
  200 sem janelas ⇒ `NO_USAGE` (sucesso vazio, para o loop,
  `:403`).

### Decisões desta lane

1. Novo pacote `go/internal/usage`: `Reader.Snapshot(ctx)` com a
   assinatura do seam da usage2; mapeamento 200 via
   `teamapi.OpenCodeGoUsage` (sem reimplementar o parser).
2. Falhas de leitura (timeout, rede, HTTP ≠401/403, JSON inválido,
   401/403 esgotados) colapsam na linha `readFailed` do pin:
   `teamapi.ReadFailedUsageLimit("opencode", nil)` com `error == nil`
   (o pin só carrega reason em falhas tipadas de outros providers —
   antigravity; para opencode o reason é sempre null,
   `provider-runtime.ts:1571`). Divergência documentada: no pin,
   401-esgotado vira sucesso vazio e a linha some no
   provider-runtime (`:1238-1242`); aqui o seam é o produtor final
   (sem `ProviderRuntime` no Go), então o brief da lane manda a
   linha readFailed — cliente sem a capability filtra a linha
   (`UsageWithoutReadFailed`), voltando ao `{limits: []}`.
   Sem credencial alguma ⇒ `{limits: []}` honesto (paridade
   `NO_USAGE`), sem HTTP.
3. `opencode.db` implementado (driver já no `go.mod`): query da
   credencial mais nova, busy_timeout 100, modo read-only; qualquer
   erro de DB ⇒ credencial ausente (espelha `orElseSucceed` do pin).
4. `usage3_ext.go`: helper `WithModelScopedUsage` anuncia
   `model-scoped-usage` só com seam de snapshot E as duas rotas de
   usage servidas. Nada é anunciado nesta lane: o wiring é do
   coordenador em `daemon.go`.

Plano: `go/internal/usage/opencode.go` + `opencode_test.go`
(httptest 401→200/rollout, auth.json temp, env inline, precedência,
DB temporário, redaction); `go/internal/teamapi/usage3_ext.go` +
`usage3_ext_test.go`. Sem build/test/vet/commit; só `gofmt -w`.

## Marco: reader criado (gofmt ok, sem compilar)

- `go/internal/usage/opencode.go` — `Reader.Snapshot(ctx)`
  (assinatura exata de `teamapi.UsageExtSnapshotFunc`),
  `Credentials(ctx)` (ordem do pin, dedup por token, `APIKey`
  explícito como credencial única), `OpenCodeDataDirectory` /
  `OpenCodeDatabasePath` exportados, leitura read-only do
  `opencode.db` (`credential` mais nova, busy_timeout 100) via
  `modernc.org/sqlite` já pinado no `go.mod`, HTTP com timeout
  10 s/tentativa e URL configurável. Token nunca entra em erro/log;
  `Credential.String/GoString` redigidos.
- `go/internal/usage/opencode_test.go` — hermético (`t.TempDir`,
  env injetado por mapa, `httptest`): 401→200 com rollout
  weekly/monthly, 403-esgotado ⇒ readFailed sem vazar token,
  timeout, tabela de falhas terminais (500/429/JSON inválido/
  trailing ⇒ readFailed; `{}`/`{"usage":{}}` ⇒ vazio honesto),
  sem credencial ⇒ zero HTTP, `APIKey` explícito único,
  precedência DB>auth>env com workspace oauth, regras do DB
  (expirado/sem-org/não-console/mais-nova-em-blank/malformado/
  inativa), regras de auth/env (trim, servedByConsole, tipo≠api,
  chave blank sombreando o env, dedup, JSON inválido, inline
  substituindo arquivo+DB, `:memory:`), caminhos XDG/DB e
  redaction (render + erro de cancelamento).

## Marco: helper `model-scoped-usage` criado (gofmt ok, sem compilar)

- `go/internal/teamapi/usage3_ext.go` — `WithModelScopedUsage(snapshot, scoped)`:
  garante a def (refs idênticas às da baseline) e anuncia só com
  seam de snapshot E as duas rotas de usage com handler
  (`baselineRouteServedLocked`). Idempotente; ordem livre frente a
  `WithBaselineCapsExt` (`daemon.go:590`, que roda depois).
- `go/internal/teamapi/usage3_ext_test.go` — fake store em memória:
  anuncia com seam+rotas (+idempotência, `Validate` ok), anuncia
  com seam scoped-only, não anuncia sem seam, não anuncia sem
  rotas servidas.

## Conclusão (2026-12-09T15:53:37Z) — write-only, NÃO compilado

Arquivos:

- `go/internal/usage/opencode.go` (576 linhas) — reader OpenCode
  Go: credenciais (inline/auth.json/env/DB), HTTP 10 s, `Snapshot`.
- `go/internal/usage/opencode_test.go` (580 linhas) — 8 testes
  herméticos (vários table-driven).
- `go/internal/teamapi/usage3_ext.go` (48 linhas) — anúncio de
  `model-scoped-usage` condicionado a seam+rotas.
- `go/internal/teamapi/usage3_ext_test.go` (98 linhas) — 4 testes.
- `docs/lanes/usage3.md` — este relatório.

`gofmt -w` aplicado nos 4 arquivos Go; nenhum `go build/vet/test`
rodado (regra da lane). Auditoria manual de símbolos vs. referências
(`teamapi.OpenCodeGoUsage`, `ReadFailedUsageLimit`,
`AccountUsage*`, `baselineRouteServedLocked`,
`usageCreditsAnnounced`, driver `modernc.org/sqlite` já usado por
`internal/store`).

### Anunciadas × adiadas

| Capability | Estado | Motivo |
|---|---|---|
| `usage-groups-v1`, `usage-tertiary-v1`, `usage-read-failed-v1`, `usage-read-failed-reason-v1` | anunciam quando o coordenador ligar `Snapshot:` (gate da usage2, não tocado aqui) | produtor real entregue nesta lane (`Reader.Snapshot`); rotas da usage2 |
| `usage-credits-v1` | anuncia quando o coordenador ligar `Credits:` (gate existente) | adaptador `UsageCreditsFuncFromSnapshot` da usage2 sobre o mesmo reader |
| `model-scoped-usage` | helper entregue; anuncia só no wiring do coordenador | def da baseline (`baseline_caps_ext.go:309-312`) + rotas da usage2 + produtor desta lane |
| `context-usage-v1`, `openbot-credits-events-v1` | **não anunciadas** (fora do escopo: sem emissor de `runtime-snapshot`/eventos) | produtores inexistentes no host Go (usage2) |
| `agent-usage-limit-v1` | **não anunciada** (fora do escopo) | produtor = `updateAgent(leaveUsageLimit)` da lane de agentes (usage2) |

Nada foi anunciado nesta lane: nenhum arquivo compartilhado foi
editado e o wiring é do coordenador (abaixo).

### Evidência do pin (arquivo:linha)

- Producer: `src/backend/opencode-usage.ts:17-24` (URL, timeout
  10 s, janelas), `:73-80` (`readOpenCodeGoUsage`: `apiKey` único
  ou credenciais próprias, primeira resposta vence),
  `:95-121` (`readOwnCredentials`: ordem DB-opencode →
  DB-opencode-go → auth/env go → auth console; inline desliga DB),
  `:33-36` (`openCodeDatabasePath`, `:memory:` ⇒ null), `:31,38-46`
  (busy_timeout 100, read-only), `:307-318` (query da credencial
  mais nova), `:320-331` (`usageCredential`: key trim; oauth
  access+orgID+expiry), `:348-360` (console-served), `:288-305`
  (`authFileApiKey`/`servedByOpenCodeConsole`), `:367-393`
  (`readGoUsage`: headers Bearer/workspace, 401/403 ⇒ null,
  outro erro ⇒ `OpenCodeUsageFailed`), `:397-410`
  (`openCodeGoRateLimits`).
- Apoio: `src/backend/process-confinement.ts:81-83`
  (`openCodeDataDirectory`), `src/backend/opencode-config.ts:156`
  (`OPENCODE_GO_PROVIDER`), `src/backend/agent/account-usage.ts:13-24`
  (`UsageReadFailed`, `readFailedUsageLimit`), call sites
  `src/backend/agent/provider-runtime.ts:1191`,
  `src/backend/provider-drivers.ts:1100`, colapso
  `provider-runtime.ts:1238-1242` (vazio ⇒ sem linha) e
  `:1568-1578` (erro ⇒ readFailed com reason null para opencode).

## Coordinator wiring (linhas exatas)

Âncoras conferidas em 2026-12-09 em `go/internal/daemon/daemon.go`.

1. Import — após a linha 42 (`turns`), antes da 43 (`vault`):

   ```go
   "github.com/Deivisan/OpenBot-Server/go/internal/turns"
   "github.com/Deivisan/OpenBot-Server/go/internal/usage"
   "github.com/Deivisan/OpenBot-Server/go/internal/vault"
   ```

2. Antes (linhas 540-548):

   ```go
   	// Usage/credits (L5 lane): media-approval-credits preference file
   	// announces; usage-credits list stays unannounced until the
   	// providers lane wires a usage snapshot producer.
   	d.router.WithUsageCredits(teamapi.UsageCreditsDeps{Dir: d.userData})
   	// Usage/credits projections (lane usage2): the two baseline usage
   	// routes plus the limits[] side-projections. Announced only when a
   	// snapshot producer is wired; unwired they answer an honest empty
   	// [limits: []] and announce nothing.
   	d.router.WithUsageExt(d.sqlStore, teamapi.UsageExtDeps{Dir: d.userData})
   ```

   Depois:

   ```go
   	// Usage/credits (L5 lane): media-approval-credits preference file
   	// announces; usage-credits list rides the OpenCode Go snapshot
   	// producer (lane usage3).
   	opencodeUsageSnapshot := usage.NewReader(usage.Options{}).Snapshot
   	d.router.WithUsageCredits(teamapi.UsageCreditsDeps{Dir: d.userData, Credits: teamapi.UsageCreditsFuncFromSnapshot(opencodeUsageSnapshot, false)})
   	// Usage/credits projections (lane usage2): the two baseline usage
   	// routes plus the limits[] side-projections, fed by the OpenCode
   	// Go reader (lane usage3); model-scoped-usage announces with the
   	// same seam (helper idempotente, após as rotas).
   	d.router.WithUsageExt(d.sqlStore, teamapi.UsageExtDeps{Dir: d.userData, Snapshot: opencodeUsageSnapshot})
   	d.router.WithModelScopedUsage(opencodeUsageSnapshot, nil)
   ```

   (`includeAccounts=false`: linhas de conta são admin-only e o
   seam não recebe role do peer — mesma nota da usage2.)
   Com isso anunciam: os 4 caps de projeção da usage2,
   `usage-credits-v1` e `model-scoped-usage` (5 caps novos no
   manifesto). Sem a troca, tudo segue honesto-vazio/não anunciado
   como hoje. Nenhuma mudança em `teamapi.go`/`capabilityDefs()` é
   necessária.

## Testes escritos (não executados)

`opencode_test.go`: rollout 401→200 (ordem das tentativas,
primary/secondary/tertiary do binding), 403-esgotado ⇒
`readFailed` sem reason e sem vazar token no JSON, timeout 25 ms
⇒ readFailed, tabela de falhas terminais, sem credencial ⇒ zero
HTTP, `APIKey` explícito como credencial única, precedência
completa DB>auth>env (+workspace oauth), 7 regras do DB,
9 regras de auth/env (incl. inline e `:memory:`), caminhos
XDG/DB, redaction de render e de erro.
`usage3_ext_test.go`: anúncio/idempotência/scoped-only/sem-seam/
sem-rotas do helper, com `Validate` ok onde anunciado.

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Reader OpenCode Go real + `model-scoped-usage` (lane `usage3`, write-only, sem build)
>
> Novo pacote `go/internal/usage`: `Reader.Snapshot` implementa o
> seam da lane `usage2` com o produtor do pin — credenciais em
> ordem (DB `opencode.db` console-served de `opencode` e
> `opencode-go`, `auth.json` type api / `OPENCODE_API_KEY`, chave
> console do `opencode`; `OPENCODE_AUTH_CONTENT` inline substitui
> arquivo+DB), `GET https://opencode.ai/zen/go/v1/usage` com
> Bearer (+`x-opencode-org-id`), timeout 10 s/tentativa,
> 401/403 cai para a próxima credencial, demais falhas colapsam
> na linha `readFailed` (reason null, como no pin para opencode);
> 200 mapeia via `teamapi.OpenCodeGoUsage`. Token nunca em
> erro/log (`Credential` redigido em `String`/`GoString`); testes
> herméticos com `httptest` + homes temporários (auth.json e
> `opencode.db` SQLite temp via driver já pinado). Helper
> `teamapi.WithModelScopedUsage` anuncia `model-scoped-usage`
> só com seam + rotas servidas. Wiring: 3 linhas em `daemon.go`
> (import + `WithUsageCredits`/`WithUsageExt` com `Snapshot:` +
> `WithModelScopedUsage`) — anunciam os 4 caps de projeção,
> `usage-credits-v1` e `model-scoped-usage`. Não verificado por
> build nesta lane; orquestrador roda `gofmt`+`go vet`+`go test`.

## Riscos / divergências honestas

1. **401/403 esgotado ⇒ linha readFailed (divergência deliberada
   do brief)**: no pin, `readGoUsage` devolve null por credencial
   e `readOpenCodeGoUsage` cai em `NO_USAGE`; o ProviderRuntime
   marca o provider como não-reportado e a linha some da rota
   (`provider-runtime.ts:1238-1242`). Sem ProviderRuntime no Go, o
   seam é o produtor final e o brief manda a linha readFailed —
   cliente sem `usage-read-failed-v1` a filtra
   (`UsageWithoutReadFailed`), voltando ao vazio. Se o
   coordenador preferir paridade estrita de rota, trocar o
   retorno do loop esgotado em `Snapshot` por `emptyUsage()`.
2. **Sem cache/gate do ProviderRuntime**: o pin mantém a última
   leitura boa (`#lastUsage`), coalesce com deadline do gate e
   suprime re-leitura de provider não-reportado. O reader Go lê a
   cada `Snapshot` (uma chamada HTTP por credencial até o 200);
   quem chama (rotas/credits) decide frequência — sem produtor
   periódico, `usage-changed` segue não emitido (usage2).
3. **`apiKey("opencode")` do Bun ≠ fontes implementadas**: o pin
   passa a chave do credential store do host como credencial
   única; aqui ela entra só via `Options.APIKey` (default vazio —
   o wiring usa resolução própria auth/env/DB, idêntica ao ramo
   `apiKey == null` do pin). Se o Go um dia resolver a chave do
   store selado, basta `Options{APIKey: ...}`.
4. **Body cap 1 MiB e JSON estrito**: `fetch` limita o corpo a
   1 MiB e rejeita valor JSON trailing (o pin usa
   `response.json()` sem limite; o endpoint é fixo e pequeno).
5. **DB**: leitura via DSN `mode=ro` no mesmo padrão de
   `store/db.go`; DB em WAL sem `-shm` acessível ou com a tabela
   `credential` ausente ⇒ sem credencial do DB (auth/env seguem),
   espelhando os `orElseSucceed` do pin. `metadata` malformado
   derruba a credencial (schema do pin), mas campos extras são
   ignorados nos dois parsers.
6. **`Date.parse` do Bun é mais liberal** que o RFC3339 do port
   `OpenCodeGoUsage` da usage2 (já registrado lá); `resetsAt`
   inválido só anula o reset, não a janela.
7. **Escopo por agente**: `SnapshotForAgent` não foi criado — o
   host serve um único provider e a usage2 já cai para `Snapshot`
   quando o seam scoped é nil; o wiring passa só `Snapshot:`.
