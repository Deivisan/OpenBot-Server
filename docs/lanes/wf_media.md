---
lane: wf_media
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T14:57:58-03:00
---

# Lane wf_media — workflows de mídia

Objetivo: fechar a família MISSING `workflows-media-account-v1`,
`workflows-media-clips-v1`, `workflows-media-size-v1`,
`workflows-media-transparent-v1`, `workflows-media-catalog-v1`,
`workflows-credit-media-v1`, `workflows-credit-media-unavailable-v1`,
`workflows-sunra-v1`, `workflows-higgsfield-v1`,
`workflows-media-service-account-v1`, `workflows-media-v1`,
`video-generation-v1` (se o produtor existir). Arquivos novos em
`go/internal/teamapi/` com prefixo `wf_media_`. Host PC (nproc=16;
brief declara PC), testes focados permitidos.

## Auditoria (fork `openbot-0850` @ `5221b9a`, contratos + Bun)

Bun roteia tudo em `src/main/team-api/route-workflows.ts:386-427` sobre o
`TeamApiWorkflows` (`mediaCatalog/mediaCredits/mediaProviders/mediaPrice/
keepPicture`), produzido por `AgentService`
(`src/backend/agent-service.ts:3676-3760`) + `WorkflowMediaCatalogCache`
(`src/backend/workflows/media-catalog.ts`) + `CreditMediaWorkflows`
(`src/backend/workflows/credit-media.ts`) + `mailbox.keepDraft`
(`src/backend/mailbox-store.ts:503`). O headless Bun **não** passa a opção
`workflows` (`packages/server-headless/src/main.ts`): as caps roteadas são
gated-off no switch (`team-api-server.ts:3857-3864`); os 4 markers
(account/clips/size/transparent) e `video-generation-v1` não têm case e
anunciam por default-true no Bun — a regra desta lane (rota+produtor+teste)
não permite copiar isso.

| Capability | Rotas | Produtor Bun | Produtor Go hoje | Decisão |
|---|---|---|---|---|
| `workflows-media-account-v1` | — (marker) | seleção de conta de serviço nos steps | nenhum (sem sign-ins de serviço) | def sem anúncio |
| `workflows-media-clips-v1` | — (marker) | inputs file/clip (asset types) resolvidos no grafo/runner | runner não carrega inputs de mídia (header de `wf_satellites.go`) | def sem anúncio |
| `workflows-media-size-v1` | — (marker) | `sizePicture` (crop) na geração | specs têm `Size`, crop é do generator (seam nil) | def sem anúncio |
| `workflows-media-transparent-v1` | — (marker) | specs transparent na geração | specs/modelos têm a flag, execução não existe | def sem anúncio |
| `workflows-media-catalog-v1` | `/v1/workflows/media/catalog`, `/price` | catálogo vivo sunra/higgsfield via MCP sign-in; fallback `workflowFixedCatalogModel` quando a leitura falha | tabela fixa portada `WorkflowBuiltinMediaModels()` (`wf_satellites_prompts.go`), usada na resolução do runner; sem cliente vivo/sign-in | seam + produtor builtin; anuncia só com seam ligado (divergência documentada) |
| `workflows-credit-media-v1` | `/credit/catalog`, `/credit/credits` | gateway openbot de créditos (`CreditMediaGateway`) | nenhum cliente de gateway no Go | seam honesto vazio/null, sem anúncio |
| `workflows-credit-media-unavailable-v1` | `/credit/unavailable` | idem (`catalog().unavailable`) | nenhum | seam honesto vazio, sem anúncio |
| `workflows-sunra-v1` | `/media/providers`, `/media/credits` | sign-ins MCP + `readSunraCredits` | nenhum | seam honesto false/null, sem anúncio |
| `workflows-higgsfield-v1` | `/media/higgsfield/{providers,credits}` | sign-ins MCP + `readHiggsfieldCredits` | nenhum | seam honesto false/null, sem anúncio |
| `workflows-media-service-account-v1` | `/service-accounts`, `/service-credits` | `#mediaServiceAccounts()` (MCP `serviceSignIns`) | nenhum store de sign-in de serviço | seam honesto `[]`, sem anúncio |
| `workflows-media-v1` | `/media/keep-picture` | `mailbox.keepDraft(draftId, WORKFLOW_ASSET_TYPES)` → novo fileId, descarta o draft | `files.Store.Resolve` (draft = attachment no store Go, um registro só) | produtor real sobre `files.Store`; anuncia com Keeper ligado (mesmo id — divergência documentada) |
| `video-generation-v1` | — (side-projection) | `withConversationVideoGeneration` sobre campos por mensagem | projeção pura já existe em `rout_ext.go` (`RoutExtWithConversationVideoGeneration`), nenhum produtor grava o campo; def já garantida por `WithRoutExt` | sem anúncio (produtor inexistente) |

Runner Go conferido: daemon liga `NewWorkflowSatelliteRunner` sem `Media`
(`daemon.go:548`) — geração de imagem/vídeo settle failed honesto; logo
size/transparent/clips/account não têm produtor executável hoje.

## Plano

- `wf_media_caps.go`: constantes, defs, seams (`WfMediaCatalogSource`,
  `WfMediaCreditSource`, `WfMediaAccountsSource`, `WfMediaKeeper`), deps e
  `WithWfMediaCapabilities` (anuncia só com seam não-nil; idempotente).
- `wf_media_routes.go`: handlers das 12 rotas, decoders, produtor builtin
  (`WfMediaBuiltinCatalogSource`) e keeper de arquivos
  (`WfMediaFilesKeeper` sobre `files.Store.Resolve`).
- `wf_media_test.go`: testes herméticos (shape, gate por seam, erros).

## Marcos

- [x] Auditoria acima.
- [x] Código + testes.
- [x] gofmt/build/vet/test focado.

## Arquivos criados

- `go/internal/teamapi/wf_media_caps.go` — constantes das 12 caps e
  das 12 rotas, shapes de fio, seams (`WfMediaCatalogSource`,
  `WfMediaCreditSource`, `WfMediaAccountsSource`, `WfMediaKeeper`),
  `WfMediaDeps` e `WithWfMediaCapabilities` (defs de todas as caps;
  anuncia só com seam não-nil; idempotente).
- `go/internal/teamapi/wf_media_routes.go` — os 12 handlers POST
  (catálogo v1 com stripping/filter do Bun, preço validado,
  credit/catalog/unavailable/credits, providers/credits
  sunra/higgsfield, service-accounts/credits com tetos 1000/32,
  keep-picture), produtor builtin `WfMediaBuiltinCatalogSource`
  (tabela fixa, preço sempre null) e `WfMediaFilesKeeper` sobre
  `files.Store.Resolve` (gate `WORKFLOW_ASSET_TYPES`).
- `go/internal/teamapi/wf_media_test.go` — herméticos: unwired
  honesto, builtin anuncia+filtra, preço (válido + 10 inválidos +
  erro do seam), credit/accounts com fakes, keep-picture real
  sobre `files.Store` temp, markers nunca anunciam.
- Este relatório.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/teamapi/wf_media_caps.go internal/teamapi/wf_media_routes.go internal/teamapi/wf_media_test.go
GOMAXPROCS=4 go build ./internal/teamapi          # ok
GOMAXPROCS=4 go vet ./internal/teamapi            # ok (exit 0)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestWfMedia' -count=1 -v
# TestWfMediaUnwiredHonestEmpty PASS
# TestWfMediaBuiltinCatalogAnnounces PASS
# TestWfMediaCatalogFilteringAndPrice PASS (10 subcasos inválidos)
# TestWfMediaCreditAndAccountsSeams PASS
# TestWfMediaKeepPictureFilesKeeper PASS (4 subcasos)
# TestWfMediaMarkersStayUnannounced PASS
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.009s
```

## Capabilities: anunciadas x não (com a fiação recomendada abaixo)

- Anuncia **hoje, com o keeper real**: `workflows-media-v1`.
- Anuncia **só se o coordenador passar o builtin**:
  `workflows-media-catalog-v1` (divergência abaixo — decisão dele).
- Com seams futuros (gateway/sign-ins): `workflows-credit-media-v1`,
  `workflows-credit-media-unavailable-v1`, `workflows-sunra-v1`,
  `workflows-higgsfield-v1`, `workflows-media-service-account-v1`.
- Nunca nesta lane (sem produtor executável): markers
  `workflows-media-account-v1`, `-clips-v1`, `-size-v1`,
  `-transparent-v1` e `video-generation-v1` (projeção já em
  `rout_ext.go`, def garantida lá e aqui, sem anúncio).

## Linhas do coordenador (daemon)

Âncora atual `go/internal/daemon/daemon.go:488-490` (após o
`WithWorkflowFolders`, `d.files` já existe desde a linha 459):

antes:
```go
	d.router.WithWorkflowFolders(teamapi.WorkflowFoldersDeps{
		Store:     workflowFolders,
		Workflows: workflowStore,
		OnChanged: d.emitWorkflowFoldersChanged,
	})

	// Turn driver: one ACP turn per agent, serving the task, queue and
```

depois (acrescentar entre o `})` e o comentário do Turn driver):
```go
	// Workflow media (lane wf_media): keep-picture rides the real
	// files store; catalog/credit/accounts seams stay unwired
	// until their gateway/sign-in producers land (honest empty
	// shapes, unannounced). Catalog builtin is opt-in — see
	// docs/lanes/wf_media.md divergence note.
	d.logf("daemon: wf_media attached: %v", d.router.WithWfMediaCapabilities(teamapi.WfMediaDeps{
		Keeper: teamapi.WfMediaFilesKeeper{Files: d.files},
	}))
```

Opcional (só com o aceite da divergência do catálogo builtin):
`Catalog: teamapi.WfMediaBuiltinCatalogSource{},` no mesmo literal.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane wf_media: as 12 rotas POST da família workflows-media
> (catalog/price, credit catalog/credits/unavailable, sunra +
> higgsfield providers/credits, service-accounts/credits,
> keep-picture) e as defs das 12 caps em
> `go/internal/teamapi/wf_media_caps.go` via
> `WithWfMediaCapabilities`. Anuncia `workflows-media-v1` com o
> keeper real sobre `files.Store` (gate WORKFLOW_ASSET_TYPES);
> `workflows-media-catalog-v1` anuncia só se o coordenador passar
> `WfMediaBuiltinCatalogSource` (tabela fixa, preço null — Bun só
> serve os fixos com sign-in). Credit/sunra/higgsfield/service-
> account ficam em seams honestos vazios sem anúncio (sem gateway
> openbot nem sign-ins MCP no Go); os 4 markers e
> video-generation-v1 seguem sem anúncio (sem produtor
> executável). Fiação: 1 bloco no daemon após WithWorkflowFolders.

## Riscos/divergências honestas

- Catálogo builtin: Bun serve os modelos fixos só quando há
  sign-in de serviço e a listagem viva falha (sem sign-in: `[]`);
  o Go não tem sign-ins nem cliente vivo, e o daemon não liga
  `WorkflowMediaGenerator` — anunciar o builtin mostra modelos
  cuja geração settle failed. Recomendação: não passar o builtin
  até existir o catálogo vivo; o seam está pronto e testado.
- Keep-picture: Bun copia para id novo e descarta o draft; o
  store Go serve draft==attachment num registro só
  (`internal/files/drafts.go`), então o keeper devolve o próprio
  draft id e não descarta. Porta futura: se o store separar
  draft/kept, o keeper vira copy+discard sem mudar a rota.
- O gate de capability reivindicada pelo peer (Bun:
  `capabilities.has(...)` → 400 serverTooOld) não é replicado
  por-handler, como nas demais lanes Go servidas; quem chama é
  o cliente gated pelo anúncio em `/v1/compatibility`.
- `workflows-media-catalog-v2` (irmão, fora da lista da lane)
  segue sem rotas; o preço v1 aceita os 8 aspects do parser Bun
  (`isWorkflowMediaPriceRequest`) como o Bun aceita nas duas
  rotas de preço.
