---
lane: media_tail
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T16:00:00-03:00
---

# media_tail — auditoria e seam

Objetivo: decidir/anunciar com produtor as capabilities
`video-generation-v1`, `workflows-media-account-v1`, `workflows-media-clips-v1`,
`workflows-media-size-v1`, `workflows-media-transparent-v1`,
`media-approval-choice-v1`.

Host PC (nproc=16, worktree PC). Arquivos novos apenas em
`go/internal/teamapi/` com prefixo `media_tail_`. Nada editado em
`wf_media*.go`, `rout_ext.go`, `pending_inputs.go`, `daemon*.go`, `go.mod`.

## Auditoria de produtor (fork @5221b9a + Go hoje)

| Capability | Contrato Bun | Produtor Bun | Estado Go hoje | Decisão media_tail |
|---|---|---|---|---|
| `workflows-media-account-v1` | marker 1 linha, sem rotas | `mediaAccount(fields)` (workflow-walk.ts:363) → `generateMedia({account})` (workflows.ts:789) | campo real (`WorkflowMediaAccount`→`Request.Account`, wf_satellites.go:569); **daemon não liga `Media`** (daemon.go:619-631) | anuncia só com generator auto-reportando `Account` em `MediaTailFeatures` |
| `workflows-media-clips-v1` | marker, sem rotas | `mediaImages`+`mediaInputs`/`edgeFile` (workflow-walk.ts:268-355): file→só vídeo, first/last/reference | runner **nunca preenche `Images`**; sem resolução de grafo | porta pura `MediaTailMediaInputs`+`MediaTailMediaImages` + seam `ClipInputSource`; anuncia só com generator(`Clips`) **e** ClipInputSource (hook no runner = linha do coordenador) |
| `workflows-media-size-v1` | marker, sem rotas | `workflowMediaSize` (custom 64..4096) + `sizePicture` crop c/ fallback (workflows.ts:735) | `Specs.Size` real (`WorkflowMediaSpecsOf`); sizing é do generator por contrato (wf_satellites.go:220-222); daemon sem Media | anuncia só com generator reportando `Size` |
| `workflows-media-transparent-v1` | marker, sem rotas | specs.transparent → generator | `Specs.Transparent` real; daemon sem Media | anuncia só com generator reportando `Transparent` |
| `video-generation-v1` | projeção pura `withConversationVideoGeneration`, budget 1M, sem rotas | fatos `videoGeneration`/mensagem da geração credit-media | projeção pura testada em rout_ext.go:1909; **nenhum produtor grava fatos** (turns sem campo) | anuncia só com generator(`Video`) **e** `VideoFactsSource`; helper `MediaTailWithConversationVideoGeneration` liga facts→projeção |
| `media-approval-choice-v1` | 5 rotas `/v1/agent-approvals/media/{read,respond,hold,muted,muted/read}` | attention-registry (`pendingMediaApproval`/`respondToMediaApproval`), ofertas de credit-media-tools | rotas+seam em rout_ext.go (400 honesto sem deps); daemon passa nil (daemon.go:434-440); `pending_inputs.go` é ACP genérico **sem oferta de mídia** | anuncia só com registry não-nil/não-typed-nil + Store; attach troca os 5 handlers reusando `routExtService` |

## Arquivos criados

- `go/internal/teamapi/media_tail_caps.go` — aliases das 6 caps
  (strings canônicas seguem em wf_media/rout_ext), seams
  (`MediaTailFeatureGenerator`/`MediaTailFeatures`,
  `MediaTailClipInputSource`, `MediaTailVideoFactsSource`),
  portas puras dos clips (`MediaTailMediaInputs`,
  `MediaTailMediaImages`), glue de vídeo
  (`MediaTailWithConversationVideoGeneration`, sem mutar o
  source, ctx honrado), `MediaTailDeps` e
  `WithMediaTailCapabilities` (assegura defs das 6, anuncia só
  com produtor completo, typed-nil guard via reflect, idempotente,
  upgrade in-place das 5 rotas de media-approval).
- `go/internal/teamapi/media_tail_test.go` — herméticos: gate por
  feature (9 subcasos), typed-nil, registry de media-approval
  (read/respond/hold/muted + 404 + idempotência + sem-Store não
  anuncia), portas de clips (6+2 subcasos), projeção de vídeo
  (fato/path, nil seam, inválido, erro do seam, ctx cancelado).
- Este relatório.

## Implementado vs bloqueado

- **Implementado (testado)**: gate consolidado das 6; as duas
  metades puras que faltavam (resolução de inputs de clips no
  grafo; facts→projeção de vídeo); upgrade de handlers de
  media-approval quando o registry existir. Com os fakes dos
  testes, cada uma das 6 anuncia isoladamente/completa.
- **Bloqueado no host real (sem produtor, não anunciado)**:
  - account/size/transparent: não há `WorkflowMediaGenerator`
    ligado no daemon (geração settle failed honesto) — anunciar
    agora seria mentira; o gate exige o auto-relato do generator.
  - clips: além do generator, o runner não resolve inputs do
    grafo (hook abaixo); a porta pura está pronta e testada.
  - video-generation: não há quem escreva fatos
    `videoGeneration` (lane credit-media/turns inexistente);
    a projeção pura de rout_ext + nosso glue estão prontos.
  - media-approval-choice: não há registry de ofertas (o
    pending ACP genérico não serve); rotas seguem no 400
    honesto do rout_ext até a lane de attention/credit-media.
- **Anunciadas hoje com a fiação abaixo: nenhuma.** É o
  resultado honesto: nenhum dos 6 produtores existe no daemon
  atual. O attach entra com `Store` apenas e vira o único switch.

## Linhas do coordenador (exatas)

### 1. daemon.go — attach (após o bloco wf_media, linhas atuais 528–530)

antes:
```go
	d.logf("daemon: wf_media attached: %v", d.router.WithWfMediaCapabilities(teamapi.WfMediaDeps{
		Keeper: teamapi.WfMediaFilesKeeper{Files: d.files},
	}))
	// Workflow satellites: step-settings reads the real run store;
```
depois (acrescentar entre o `}))` e o comentário):
```go
	// Media tail (lane media_tail): consolidated producer gate for
	// workflows-media-{account,clips,size,transparent}-v1,
	// video-generation-v1 and media-approval-choice-v1. All
	// producers nil today (no media generator / clip-input runner
	// hook / video-facts writer / media-approval registry wired),
	// so all six stay unannounced behind honest surfaces.
	d.logf("daemon: media_tail attached: %v", d.router.WithMediaTailCapabilities(teamapi.MediaTailDeps{
		Store: d.sqlStore,
	}))
```
Ativação futura: adicionar ao mesmo literal
`Generator: <impl MediaTailFeatureGenerator>,`,
`ClipInputs: <impl>,`, `VideoFacts: <impl>,` e/ou
`MediaApproval: <impl RoutExtMediaApprovalSource>,` conforme os
produtores aterrissarem (media-approval NÃO precisa mexer no
`WithRoutExt` das linhas 434–440 — este attach troca os handlers).

### 2. daemon.go — mesmo generator no runner (linhas atuais 619–631)

No literal `WorkflowSatelliteDeps{...}` (âncora `Text: d.turns,`):
acrescentar `Media: <mesmo impl do passo 1>,`. Sem isto o
generator só existe no gate e o runner continua settle-failed.

### 3. wf_satellites.go — hook de clips no runner (só p/ `-clips-v1`)

- `WorkflowSatelliteDeps` (l. 286–293): `ClipInputs MediaTailClipInputSource`
- `WorkflowSatelliteRunner` (l. 312–318): campo `clipInputs MediaTailClipInputSource`
- `NewWorkflowSatelliteRunner` (l. 330–336): `clipInputs: deps.ClipInputs,`
- `runImage` (l. 542): resolver ANTES do empty-check (l. 547–550,
  que hoje ignora imagens) e popular o request:
```go
	var clipInputs []MediaTailMediaInput
	if r.clipInputs != nil {
		inputs, ierr := r.clipInputs.MediaTailClipInputs(ctx, req.WorkflowID, req.NodeID)
		if ierr != nil {
			return wfSatelliteSeamError(ctx, ierr)
		}
		clipInputs = inputs
	}
	clipImages := MediaTailMediaImages(fields, kind, clipInputs)
```
  somando `&& len(clipImages) == 0` ao empty-check e
  `Images: clipImages,` ao literal `mediaReq` (l. 563–573).
  A impl de `ClipInputs` no daemon usa `MediaTailMediaInputs`
  sobre o grafo do workflow + latest steps do run store.

### 4. Vídeo — ponto de projeção (lane futura, sem call-site hoje)

`RoutExtWithConversationVideoGeneration` ainda não tem caller no
host. Quando a lane de fatos aterrissar, chamar
`MediaTailWithConversationVideoGeneration(ctx, projected, source, facts)`
no caminho de projeção de conversa (mesmo ponto dos irmãos
memory-changes) e passar o mesmo `facts` no attach do passo 1.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/teamapi/media_tail_caps.go internal/teamapi/media_tail_test.go  # ok
GOMAXPROCS=4 go build ./internal/teamapi ./internal/turns   # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/turns     # ok (exit 0)
GOMAXPROCS=4 go test ./internal/teamapi ./internal/turns -run 'TestMediaTail' -count=1 -v
# TestMediaTailNoProducersNothingAnnounced PASS
# TestMediaTailGeneratorFeatureGate PASS (9 subcasos)
# TestMediaTailTypedNilProducers PASS
# TestMediaTailMediaApprovalRegistryUpgradesRoutes PASS
# TestMediaTailMediaImagesPort PASS (6 subcasos)
# TestMediaTailMediaInputsPort PASS
# TestMediaTailVideoGenerationProjection PASS
# ok internal/teamapi 0.012s ; ok internal/turns [no tests to run]
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestWfMedia|TestRoutExtMediaApprovalChoice|TestRoutExtVideoGenerationProjection|TestRoutExtNilDepsUnannounced' -count=1  # ok
```

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane media_tail: gate consolidado `WithMediaTailCapabilities`
> para `workflows-media-{account,clips,size,transparent}-v1`,
> `video-generation-v1` e `media-approval-choice-v1`. Portas:
> resolução pura de inputs de clips (`MediaTailMediaInputs`/
> `MediaTailMediaImages`, Bun workflow-walk) e glue
> facts→projeção de vídeo sobre `RoutExtWithConversationVideoGeneration`;
> media-approval troca os 5 handlers do rout_ext quando um
> registry real for ligado. Nenhuma das 6 anuncia hoje: não há
> `WorkflowMediaGenerator` ligado no daemon, o runner não
> resolve inputs de grafo, ninguém escreve fatos
> `videoGeneration` e não há registry de ofertas de mídia (o
> pending ACP genérico não substitui). Fiação: 1 bloco no daemon
> após wf_media (+ generator no runner e hook de clips quando
> os produtores aterrissarem).

## Riscos/divergências honestas

- O auto-relato `MediaTailFeatures` é uma promessa do
  implementador do generator; o gate não consegue provar por
  introspecção que ele honra Account/Size/Transparent. É o
  mesmo contrato das demais lanes de seam — a honestidade está
  em exigir o relato em vez de presumir de um generator pelado.
- Clips exige as DUAS metades (generator consome `Images` +
  fonte resolve o grafo); só uma anuncia nada. Divergência
  deliberada vs Bun, onde o mesmo processo faz os dois.
- Size no Bun é `sizePicture` pós-geração com fallback p/
  imagem sem crop; no Go o contrato atual joga o sizing no
  generator (wf_satellites.go). Quem implementar o generator
  deve replicar o fallback ou documentar a divergência.
- Media-approval: nosso attach substitui handlers do rout_ext
  reusando `routExtService` (mesma package) — se o rout_ext
  mudar o struct, esta lane quebra no compile, o que é o
  comportamento desejado (falha visível, não drift silencioso).
- `pending_inputs.go` (AC
...[truncated 737 chars]