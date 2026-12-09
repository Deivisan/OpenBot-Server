---
lane: crm_email_wire
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T17:56:02Z
---

# crm_email_wire — início

Host detectado: `nproc=16`, `/sys/class/thermal` presente (script ingênuo diria phone),
mas worktree PC `~/Projetos/OpenBot-Server-worktrees/go` + brief explícito `Host: PC` →
tratar como PC, compilar/testar focado com `GOMAXPROCS=4`.

Objetivo: fechar `crm-v1`, `email-drafts-v1`, `email-v1` (9 strings: base + order/suggest/
files/sync/templates/signature-cards/domain-rules/multi-account) reusando código existente.
Só arquivos novos `go/internal/teamapi/crm_email_wire_*`. Não editar `crm_email*.go`,
`daemon*.go`, `go.mod`.

Inventário (§crm/email, `docs/go-parity-inventory.md:422-428`): 3 módulos MISSING em
`d79126b` (re-auditoria antiga), Bun headless `gated-off` para os 3. Atenção: já existem
`crm_email.go`, `crm_email_routes.go`, `crm_email_crm_routes.go`, `crm_email_store.go`,
`crm_email_crm_store.go`, `crm_email_detect.go`, `crm_email_test.go` no HEAD `221cf93` —
auditar o que está de fato ligado/anunciado vs. só declarado.

Skills carregadas: `golang-how-to`, `golang-database`, `golang-testing`, `golang-security`.

Próximo: auditar contratos no fork @`5221b9a`, Bun `src/` (crm/email), Go existente e
fiação atual (`With*`, `capabilityDefs`, daemon).

## Auditoria (marco)

`WithCrmEmail` já existe completo em `crm_email.go` (rotas+stores+detect), mas o daemon
NÃO o chama ainda (zero referências em `go/internal/daemon/`). Estado real:

- `crm-v1`: 7/10 rotas reais (overview/customers/payments/activity/apply/settings/
  set-settings); source-connect/disconnect/sync = nil (Stripe ausente). Def declarada,
  NÃO anunciada.
- `email-v1` base: handlers em settings/set-settings/overview/detect/accounts/list/
  thread/apply/send (apply: kinds de preferência reais; IMAP e send = deferrals
  honestos `auth`/`missing`/`network`); enhance/suggest/attachment = nil. NÃO anunciada.
- `email-drafts-v1`: handlers save/delete existem, mas sempre deferral `auth`
  (sem produtor IMAP APPEND/DELETE — nunca `ok` com ref real). NÃO anunciada.
- `email-templates-v1` + `email-signature-cards-v1`: superfícies locais completas,
  já ANUNCIADAS por `WithCrmEmail`.
- Side-strings do `email-v1` (order/suggest/files/sync/domain-rules/multi-account):
  NENHUMA tem entrada no manifesto hoje — é o gap desta lane.
  - `email-order-v1`: produtor REAL — `overview.order` + apply `tag-order`/
    `folder-order` persistem em `EmailStore` (teste existente verifica round-trip;
    divergência: folder-order aceita paths fora do cache, pois não há cache IMAP).
  - `email-domain-rules-v1`: overview real; apply só faz remoção (`folderPath:null`),
    set com pasta = deferral `auth` (precisa da lista de pastas IMAP). Parcial.
  - `email-multi-account-v1`: overview lista todas as contas; add-account com
    verificação IMAP/SMTP ausente (recusa `network`, nada salvo). Parcial.
  - `email-sync-v1`: overview.sync é zero-only (loaded/total 0); sem watcher, sem
    evento `email-sync-changed` no Go. Não é produtor.
  - `email-suggest-v1`: rota nil; precisa modelo one-shot + thread IMAP. Não.
  - `email-files-v1`: rota attachment nil (payload raw-bytes; Result é JSON).
    Precisa fetch de parte IMAP. Não.

Contratos conferidos: fork @`5221b9a` `email-v1.ts` (9 capabilities, `EMAIL_CODECS`),
`crm-v1.ts`, `email-drafts-v1.ts`; Bun `team-api-server.ts:3842-3855` anuncia as 9+
`crm-v1` só com `options.email`/`options.crm` (headless não passa → gated-off, §1.1 do
inventário); side-projections são campos de overview/apply/eventos
(`email-single-mailbox.ts`, `email-service.ts`, `email-apply.ts`).

Plano: novo `crm_email_wire_caps.go` com `WithCrmEmailCapabilities(producers)` —
declara as 6 defs side-projection com suas rotas carregadoras, anuncia só quando
produtor é atestado E as rotas têm handler (gate interno anti-anúncio). Recomendação
de fiação: `Order:true`, demais `false`.

## Entrega (marco final)

Arquivos criados (só novos, prefixo único):

- `go/internal/teamapi/crm_email_wire_caps.go` — as 6 consts side-projection
  (`EmailOrderCapability` … `EmailMultiAccountCapability`), route-refs carregadores,
  `CrmEmailCapabilityProducers` (1 bool/produtor, com condição de ativação de cada um
  no godoc) e `WithCrmEmailCapabilities(p)` idempotente: declara as defs via
  `ensureCapabilityDefLocked` e só anuncia com produtor atestado E handler presente
  em todas as rotas carregadoras (`crmEmailWireServedLocked`). Retorna os anunciados.
- `go/internal/teamapi/crm_email_wire_test.go` — 4 testes herméticos (TempDir, fakes
  existentes, zero rede/rede real: sem detect).
- Este relatório. Nenhum arquivo existente tocado; `go.mod` intocado.

Capabilities (11 strings dos 3 módulos):

| string | def | anunciada? | por quê |
|---|---|---|---|
| `crm-v1` | já em `WithCrmEmail` | não | 3 rotas Stripe nil (sem produtor) |
| `email-v1` | já em `WithCrmEmail` | não | enhance/suggest/attachment nil; list/thread/send IMAP deferrals |
| `email-drafts-v1` | já em `WithCrmEmail` | não | save/delete sempre deferral `auth` (sem IMAP APPEND/DELETE) |
| `email-templates-v1` | já em `WithCrmEmail` | **sim** (existente) | superfície local completa |
| `email-signature-cards-v1` | já em `WithCrmEmail` | **sim** (existente) | idem |
| `email-order-v1` | **novo (esta lane)** | **sim, com `Order:true`** | overview.order + apply tag-order/folder-order persistem e round-tripam (teste novo) |
| `email-domain-rules-v1` | novo | não | set com pasta deferido (sem lista IMAP); gate por flag |
| `email-multi-account-v1` | novo | não | add-account sem verificação IMAP/SMTP; gate por flag |
| `email-sync-v1` | novo | não | sync zero-only, sem watcher/evento; gate por flag |
| `email-suggest-v1` | novo | não | rota nil; gate de handler barra mesmo com flag |
| `email-files-v1` | novo | não | attachment nil (raw bytes); gate de handler barra |

Bloqueado/adiado (sem produtor, nada fabricado): Stripe (crm sources), IMAP/SMTP
(list/thread/send/drafts/apply IMAP/add-account verify), modelo one-shot
(enhance/suggest), watcher+evento `email-sync-changed`, raw-body no Result
(attachment). Cada um vira anúncio trocando a flag do produtor correspondente
quando o seam existir — os handlers nil também precisam ganhar handler (o gate
de handler em `WithCrmEmailCapabilities` protege suggest/files até lá).

## Linhas do coordenador (exatas)

HEAD conferido: `221cf93`, branch `go`. O daemon ainda NÃO chama `WithCrmEmail`.

1. `go/internal/daemon/daemon.go`, após a linha 189
   (`d.router.DeclareBrowserVaultSkipCapability()`) — `db` já está aberto na
   linha 173 e `userData` definido na 169; inserir:
   ```go
   	// CRM + email: stores locais sobre o mesmo userData/SQLite do
   	// host Bun (crm_email_wire). WithCrmEmail anuncia apenas
   	// templates/signature-cards; o caps attach adiciona a
   	// side-projection com produtor real (order) e declara as
   	// demais sem anunciar.
   	if crmStore, cerr := teamapi.NewCrmStore(db, userData); cerr != nil {
   		d.logf("daemon: crm unavailable: %v", cerr)
   	} else if emailStore, eerr := teamapi.LoadEmailStore(userData); eerr != nil {
   		d.logf("daemon: email unavailable: %v", eerr)
   	} else {
   		d.router.WithCrmEmail(teamapi.CrmEmailDeps{
   			Crm:                     crmStore,
   			Email:                   emailStore,
   			OnCrmChanged:            d.emitCrmChanged,
   			OnEmailChanged:          d.emitEmailChanged,
   			OnEmailTemplatesChanged: d.emitEmailTemplatesChanged,
   		})
   		if announced := d.router.WithCrmEmailCapabilities(teamapi.CrmEmailCapabilityProducers{Order: true}); len(announced) > 0 {
   			d.logf("daemon: crm/email side capabilities announced: %v", announced)
   		}
   	}
   ```
2. `go/internal/daemon/events.go`, após `emitHostTurnLimitsChanged`
   (linhas 193–202), adicionar os três emissores no mesmo padrão:
   ```go
   func (d *Daemon) emitCrmChanged() {
   	if d.remoteGlue != nil {
   		d.remoteGlue.EmitMap(map[string]any{"type": "crm-changed"})
   		return
   	}
   	d.logf("daemon: crm changed")
   }

   func (d *Daemon) emitEmailChanged() {
   	if d.remoteGlue != nil {
   		d.remoteGlue.EmitMap(map[string]any{"type": "email-changed"})
   		return
   	}
   	d.logf("daemon: email changed")
   }

   func (d *Daemon) emitEmailTemplatesChanged() {
   	if d.remoteGlue != nil {
   		d.remoteGlue.EmitMap(map[string]any{"type": "email-templates-changed"})
   		return
   	}
   	d.logf("daemon: email templates changed")
   }
   ```
   Nenhuma entrada em `capabilityDefs()` (teamapi.go) é necessária: as defs das
   side-strings nascem em `WithCrmEmailCapabilities` e as dos 3 módulos base já
   nascem em `WithCrmEmail`. Total anunciado ao ligar: templates +
   signature-cards (existente) + `email-order-v1` (novo).

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/crm_email_wire_caps.go internal/teamapi/crm_email_wire_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestCrmEmailWire' -count=1 -v
# PASS — TestCrmEmailWireCapabilitiesDefaultUnannounced
# PASS — TestCrmEmailWireOrderProducerRoundTrip
# PASS — TestCrmEmailWireCapabilitiesHandlerGate
# PASS — TestCrmEmailWireCapabilitiesBeforeAttach
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.006s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestCrmEmailAnnouncements|TestCrmRoundTrip|TestEmailLocalSurfaces|TestEmailAccountsLocalAndDeferred|TestEmailDetect|TestEmailAutoconfig' -count=1
# ok ... 0.035s (vizinhos existentes, sem regressão)
```

Cobertura dos testes novos: shape das 6 defs (refs exatas), anúncio só com
produtor (default zero = nada), round-trip real de order (tag-order +
folder-order → overview, store em TempDir), erros (`missing` result-shaped,
body malformado 400), gate de handler (suggest/files atestados mas não
anunciados; rotas respondem 400 honesto), ordem de attach invertida
(declara sem anunciar → anuncia após `WithCrmEmail`), idempotência sem
duplicar defs/refs.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane `crm_email_wire` (commit `221cf93` + arquivos novos): manifesto das
  side-strings do `email-v1` fechado em `crm_email_wire_caps.go`
  (`WithCrmEmailCapabilities` com gate de produtor+handler). `email-order-v1`
  anunciado (produtor local real, round-trip testado); domain-rules/multi-account/
  sync/suggest/files declaradas e não anunciadas (produtores IMAP/modelo/raw-body
  ausentes, condições de ativação no godoc). Pendente no coordenador: fiar
  `WithCrmEmail` + caps no daemon (linhas em `docs/lanes/crm_email_wire.md`).

## Riscos/divergências honestas

- `folder-order` aceita paths fora de qualquer cache (não há pastas IMAP):
  persiste a ordem enviada pelo cliente; diverge do filtro `cachedFolders` do Bun.
- As flags de produtor são atestação do chamador para domain-rules/multi/sync
  (handlers existem mas são deferrals/zero): ligar `true` nelas sem o produtor
  anuncia superfície incompleta — o relatório e o godoc dizem para não fazê-lo.
  Suggest/files estão protegidas pelo gate de handler mesmo com flag errada.
- `WithCrmEmailCapabilities` nunca revoga anúncio (padrão das lanes `*_caps`):
  chamar com zero producers depois de anunciado mantém o anúncio; é para ser
  chamado uma vez no startup, depois de `WithCrmEmail`.
- Sem fiação no daemon nesta lane: até o coordenador ligar, as rotas continuam
  404 em produção (comportamento atual, inalterado).
