---
lane: hosted_sites
status: done
model: muse-ember-1.1-free
session: ses_da4022c4bffeo5Nk5JLtlHNzay
host: pc
updated: 2026-12-09T15:20:00-03:00
---

# hosted_sites — hosted-sites-v1 / hosted-site-event-markers / near-payment-v1 / near-wallet-v1

## Início (2026-12-09)

- Host PC (Ryzen 7 5700G, 16 cores; brief declara PC — compile/test focados liberados).
- Inventário: `hosted-sites-v1` MISSING/gated-off L3 (`/v1/hosted-sites/list|delete`);
  `near-payment-v1` MISSING/announced-no-routes L5; `near-wallet-v1` MISSING/gated-off L5 (+12 rotas).
- A ler: contratos no fork @5221b9a, Bun headless src, Go `host_admin.go`/`rout_ext.go`/`misc_admin_*`/`routines_markers.go`/`daemon/admin.go`.
- Critério: só anunciar capability com rota + produtor real + teste. Sem produtor → store/seam puro ou 400 honesto, sem fabricar wallet/site.
- Arquivos novos apenas em `go/internal/teamapi/hosted_sites_*`.

## Decisão (evidência fork @5221b9a + Go existente)

- **Bun headless não injeta produtor**: `packages/server-headless/src/main.ts` não
  passa `hostedSites` nem `nearWallet` ao TeamApiServer (grep vazio) → headless
  responde 400 honesto (`route-hosted-sites.ts:17-18`, `route-near-wallet.ts:72-73`).
  Inventário confere: ambos gated-off no headless.
- **hosted-sites-v1**: produtor desktop real é `HostedSiteDesktopService`
  (`src/main/hosted-site-service.ts`: central-auth `GET /v1/sites/` com headers
  `OpenBot-Host-Id`/`OpenBot-Host-Token`, `DELETE /v1/sites/{id}` + Idempotency-Key).
  Go: `internal/account` tem `HostID()`+`MachineToken(ctx)` mas nenhum método de
  sites/`requestAuthorized` genérico → sem produtor hoje. Entrega: seam
  `HostedSitesDeps{Sites,Delete}` + rotas exatas do contrato; seam nil → 400
  `hostedSitesUnsupported` ("Sites are not supported by this connection.") e NÃO
  anuncia; seam presente → anuncia e serve (mesmo padrão misc_admin/Models).
- **hosted-site-event-markers**: builders/parser/gate puros já em
  `routines_markers.go` (lane anterior); produtor (coordinator apendando
  `hosted-site-event:...` em publish/replace/delete) não existe em Go → declarar,
  NÃO anunciar. Ativação: produtor de publicação + projeção peer-gated.
- **near-payment-v1**: projeção pura já em `routines_markers.go`
  (`RoutinesMarkersWithNearPayments`); produtor = wallet carimbando pagamentos
  (inexistente) → declarar, NÃO anunciar.
- **near-wallet-v1**: 16 rotas já registradas gated-400 em `misc_admin_caps.go`
  (nunca anunciada; status fabricado "signed-out" rejeitado lá e aqui — sem
  serviço de wallet/passkey não há nada servível com honestidade). Esta lane só
  assegura o def no manifesto (merge idempotente) e documenta a ativação.
- Delete: Bun `requireAdmin` só no remove e DEPOIS do gate 400 → handler faz
  gate manual (`errAdminRequired` 403) após o check de seam, rota sem flag Admin.
  Erros de produtor → 409 (Bun route-hosted-sites:26); not-found mantém texto
  Bun "Site not found.", demais erros redigidos (precedente acp_registry).

## Entrega

- `go/internal/teamapi/hosted_sites_caps.go` — `WithHostedSitesCapabilities`
  (rotas list/delete exatas do contrato, seam `HostedSitesDeps{Sites,Delete}`,
  sanitize pela codec, gate Bun-order no delete, defs das 4 superfícies).
- `go/internal/teamapi/hosted_sites_test.go` — 6 testes herméticos.

Anúncio: `hosted-sites-v1` só com os dois seams (fake nos testes anuncia e
serve; nil/parcial → 400 gated e nada anunciado). `hosted-site-event-markers`,
`near-payment-v1`, `near-wallet-v1`: declaradas, nunca anunciadas (sem produtor).

## Linhas do coordenador

`go/internal/daemon/admin.go`, após a linha 305
(`d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)`), inserir:

```go
	attachedHostedSites := d.router.WithHostedSitesCapabilities(teamapi.HostedSitesDeps{})
	d.logf("daemon: hosted sites attached: %v", attachedHostedSites)
```

Hoje com deps vazio (400 gated honesto, nada anunciado). Quando o produtor
real existir (lane/coordenador sobre `internal/account.HostID()+MachineToken(ctx)`:
`GET /v1/sites/` e `DELETE /v1/sites/{id}` com headers
`OpenBot-Host-Id`/`OpenBot-Host-Token` + `Idempotency-Key`, espelhando
`HostedSiteDesktopService.listServerSites/deleteServerSite`), preencher
`Sites:`/`Delete:` — o anúncio de `hosted-sites-v1` passa a acontecer sozinho.
Nenhuma outra fiação é necessária: near-wallet continua no attach misc_admin
(def mescla idempotente), markers/near-payment nos attaches existentes.

## Testes executados (PC)

```sh
gofmt -w internal/teamapi/hosted_sites_caps.go internal/teamapi/hosted_sites_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # OK
GOMAXPROCS=4 go vet ./internal/teamapi     # OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestHostedSites' -count=1 -v
# PASS 6/6 — NilSeamGatedUnannounced, ServesWithSeam, DeleteFlow,
# ListProducerErrorIs409, HalfWiredNeverAnnounces, NearWalletDefMergesWithMiscAdmin
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.008s
```

## Rascunho para docs/go-migration-prompt.md (Progresso)

- hosted_sites: rotas hosted-sites-v1 (list/delete) + seam de produtor
  central-auth com 400 gated honesto sem produtor e anúncio só com seam
  completo; hosted-site-event-markers/near-payment-v1 já tinham builders/
  projeção puros (routines_markers) e seguem não anunciados sem produtor;
  near-wallet-v1 segue gated-400 no misc_admin (def mesclada idempotente).
  Ativação hosted-sites = método sites no account client + fiação no daemon.
