---
lane: workflow_media_final
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T17:30:00-03:00
---

# Lane workflow_media_final — produtores/seams finais de mídia

Objetivo: fechar `video-generation-v1`, `workflows-media-account-v1`,
`workflows-media-clips-v1`, `workflows-media-size-v1`,
`workflows-media-transparent-v1` implementando os produtores/seams
que faltam (generator, clip inputs, video facts) ou documentando o
bloqueio. Arquivos novos apenas em `go/internal/teamapi/` com
prefixo `workflow_media_final_`. Host PC (brief; nproc=16).

## Auditoria (fork `openbot-0850` @ `5221b9a` + Go hoje)

- Bun: `workflows.ts` startMedia resolve
  `graph = run?.graph ?? store.detail(wf).graph`,
  `inputs = mediaInputs(graph, node, run?latestSteps(run):latestDone(wf))`,
  `images = mediaImages(fields, kind, inputs)` (workflow-walk.ts
  :268-363, já portadas puras no media_tail), gera via dep
  opcional `generateMedia` com `account=mediaAccount(fields)`, e
  `sized()` aplica `sizePicture` com fallback p/ imagem sem crop.
  As 5 caps são marker-only/projeção pura, sem rotas próprias.
- Go hoje: **nenhuma implementação real** de
  `WorkflowMediaGenerator` fora de fakes de teste; sem cliente de
  gateway credit-media/sunra/higgsfield, sem sign-ins, sem
  cropper; daemon liga o satélite sem `Media` (daemon.go:682) e o
  `WithMediaTailCapabilities` só com `Store` (daemon.go:579-581);
  **ninguém escreve fatos `videoGeneration`** (turns_ext.go:59
  documenta o produtor Bun ausente aqui). Logo, sem fonte real de
  gateway/modelo, esta lane entrega o seam completo e **não
  anuncia nenhuma das 5** com o daemon atual — anunciar seria
  mentir sobre geração que settle failed.

## Arquivos criados

- `go/internal/teamapi/workflow_media_final_caps.go` — bundle
  injetável `WorkflowMediaFinalProducer` (`Generate` func +
  `Features` declaradas + `ClipInputs` + `SizePicture` +
  `VideoFacts`); generator decorado
  (`workflowMediaFinalGenerator`) com features **mascaradas pela
  fiação** (Clips exige ClipInputs, Size exige SizePicture, Video
  exige VideoFacts, tudo exige Generate); `WrapRunner` (clips no
  runner via ctx, sem editar `wf_satellites.go`, reusando
  `runImage`/semáforos single-source); fonte concreta de clips
  `WorkflowMediaFinalStoreClipSource` sobre o store real
  (`Detail`+`LatestDoneSteps` = ramo no-run do Bun) +
  construtor typed-nil-safe; helper
  `WithConversationVideoGeneration` sobre o glue do media_tail;
  attach `WithWorkflowMediaFinalCapabilities` delegando ao gate
  do media_tail (sem duplicar a decisão).
- `go/internal/teamapi/workflow_media_final_test.go` — herméticos
  (fakes/recorder, zero rede/mídia/userData real).
- Este relatório.

## Implementado vs bloqueado

- **Implementado e testado**: o seam inteiro e injetável —
  generator decorado (passthrough de Account/Specs, stamp de
  Images via ctx, crop `SizePicture` com fallback Bun ao
  uncropped e propagação de cancelamento), máscara honesta de
  features, metade clips no runner (`WrapRunner` end-to-end com
  papéis first/last/file), fonte concreta de clips sobre
  `*WorkflowStore` (asset `fileId` + latest done), attach final
  idempotente. Com fakes completos, as 5 anunciam em conjunto ou
  isoladas conforme a fiação (testado).
- **Bloqueado sem produtor real (não anunciado)**:
  - `Generate` (chamada real sunra/higgsfield/openbot-credit):
    inexiste no Go — sem gateway/modelo/sign-in. É o bloqueio de
    account/size/transparent/clips-execução/video-geração.
  - `SizePicture` (crop real): inexiste cropper no host.
  - `VideoFacts`: nenhum writer de `videoGeneration` (lane
    credit-media de turnos inexistente); projeção+glue prontos.
- **Anunciadas hoje com a fiação abaixo: nenhuma das 5.** O
  produtor entra com clips concreto e `Generate` nil — tudo
  mascarado. Ativação futura = preencher `Generate` (+features),
  `SizePicture`, `VideoFacts` no mesmo literal.

## Linhas do coordenador (exatas)

### 1. daemon.go:577-581 — trocar o attach store-only pelo produtor

antes:
```go
	// Media tail: declares the video/media/approval caps; none
	// announces until a generator/registry is wired.
	d.logf("daemon: media tail attached: %v", d.router.WithMediaTailCapabilities(teamapi.MediaTailDeps{
		Store: d.sqlStore,
	}))
```

depois:
```go
	// Media tail (lane workflow_media_final): one injectable
	// producer bundle for workflows-media-{account,clips,size,
	// transparent}-v1 + video-generation-v1. ClipInputs is real
	// (workflow store); Generate/SizePicture/VideoFacts stay nil
	// until a gateway/model producer lands, so all five stay
	// unannounced behind honest surfaces.
	workflowMediaProducer := &teamapi.WorkflowMediaFinalProducer{
		ClipInputs: teamapi.NewWorkflowMediaFinalStoreClipSource(workflowStore),
	}
	d.logf("daemon: media tail attached: %v", d.router.WithWorkflowMediaFinalCapabilities(d.sqlStore, workflowMediaProducer))
```

(`workflowStore` existe desde daemon.go:551, no mesmo escopo.
O attach final delega ao gate do media_tail, que também assegura
o def de `media-approval-choice-v1` — comportamento atual
preservado, sem registry ela segue no 400 honesto do rout_ext.)

### 2. daemon.go:682-694 — mesmo produtor no runner

antes:
```go
			Runner: teamapi.NewWorkflowSatelliteRunner(teamapi.WorkflowSatelliteDeps{
				Agent:   workflowTurnAdapter{driver: d.turns},
				Text:    d.turns,
				Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),
				Outputs: teamapi.NewWorkflowStoreOutputPoster(teamapi.WorkflowStoreOutputPosterDeps{Store: workflowStore}),
				TitleOf: func(workflowID string) string {
					detail, found, err := workflowStore.Detail(context.Background(), workflowID)
					if err != nil || !found {
						return ""
					}
					return detail.Summary.Title
				},
			}),
```

depois (acrescentar `Media:` após `Text:`, embrulhar com WrapRunner):
```go
			Runner: workflowMediaProducer.WrapRunner(teamapi.NewWorkflowSatelliteRunner(teamapi.WorkflowSatelliteDeps{
				Agent:   workflowTurnAdapter{driver: d.turns},
				Text:    d.turns,
				Media:   workflowMediaProducer.Generator(),
				Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),
				Outputs: teamapi.NewWorkflowStoreOutputPoster(teamapi.WorkflowStoreOutputPosterDeps{Store: workflowStore}),
				TitleOf: func(workflowID string) string {
					detail, found, err := workflowStore.Detail(context.Background(), workflowID)
					if err != nil || !found {
						return ""
					}
					return detail.Summary.Title
				},
			})),
```

Hoje `Generator()` é nil (sem Generate) e o `WrapRunner` é
passthrough — zero mudança de comportamento; quando o gateway
aterrissar, preencher o literal da linha 1 e as duas metades
ligam juntas.

### 3. Opcional — wf_satellites.go:542-573 (empty-check conta clips)

Divergência restante vs Bun: `runImage` falha `mediaEmpty`
quando prompt+input estão vazios mesmo com imagens de grafo
(Bun conta as imagens). Hook exato, se o coordenador quiser
paridade total: logo após `fields := req.Node.Fields` (l.543),
extrair `clipImages` do ctx
(`workflowMediaFinalImagesKey{}` — mesma package) ou chamar o
`ClipInputs` do produtor ali, somar `&& len(clipImages) == 0` ao
empty-check (l.547-550) e `Images: clipImages,` ao literal
`mediaReq` (l.563-573). Não bloqueia o anúncio honesto de clips
(que já entregam as imagens em steps não-vazios); sem ele, steps
só-imagem seguem failed-empty — divergência documentada no
header do arquivo novo.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/teamapi/workflow_media_final_caps.go internal/teamapi/workflow_media_final_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # ok
GOMAXPROCS=4 go vet ./internal/teamapi     # ok (exit 0)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestWorkflowMediaFinal' -count=1 -v
# TestWorkflowMediaFinalNoProducerAnnouncesNothing PASS
# TestWorkflowMediaFinalFeatureMaskingGate PASS (4 subcasos + idempotência)
# TestWorkflowMediaFinalTypedNilPrereqsMaskOff PASS
# TestWorkflowMediaFinalGeneratorPassthrough PASS
# TestWorkflowMediaFinalGeneratorSizePicture PASS (4 subcasos + cancelamento)
# TestWorkflowMediaFinalRunnerClipsEndToEnd PASS
# TestWorkflowMediaFinalRunnerPassthroughAndErrors PASS
# TestWorkflowMediaFinalStoreClipSource PASS
# TestWorkflowMediaFinalVideoFactsHelper PASS
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.007s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestWfMedia|TestMediaTail|TestWorkflowMediaFinal' -count=1  # ok 0.019s
```

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane workflow_media_final: bundle injetável
> `WorkflowMediaFinalProducer` + attach
> `WithWorkflowMediaFinalCapabilities` fechando o seam das 5
> (`video-generation-v1`, `workflows-media-{account,clips,size,
> transparent}-v1`): generator decorado com features mascaradas
> pela fiação real, `SizePicture` com fallback Bun, `WrapRunner`
> de clips via ctx (sem editar o satélite) e fonte concreta de
> clips sobre `WorkflowStore.Detail+LatestDoneSteps`. Nenhuma
> anuncia hoje: não há gateway/modelo de mídia, cropper nem
> writer de fatos `videoGeneration` no Go — o produtor entra
> com `Generate` nil e tudo mascarado. Fiação: trocar o attach
> do media_tail em daemon.go:577-581 pelo produtor (+ClipInputs
> real) e embrulhar o runner (682-694) com WrapRunner/Media;
> ativar = preencher Generate/Features/SizePicture/VideoFacts
> no mesmo literal quando o gateway aterrissar.

## Riscos/divergências honestas

- Máscara ≠ introspecção: Account/Transparent/Video dependem de
  o `Generate` honrar `req.Account`/`Specs.Transparent`/kind
  video; o bundle só prova fiação presente. Declarar feature
  que a func ignora anuncia mentira (mesmo contrato do
  media_tail).
- Clips no-run: a fonte concreta é o ramo `latestDone` do Bun;
  steps dentro de run leem o latest-done do workflow, não o
  snapshot do run — só difere após edição de grafo mid-run
  (edgeFile só consome outputs done).
- Empty-check só-imagem (item 3 das linhas do coordenador):
  sem o hook opcional, step sem prompt/input mas com clips
  settle failed-empty, divergente do Bun.
- Size: gateway que faz sizing interno deve passar identidade
  como `SizePicture` p/ declarar Size com honestidade;
  cancelamento durante o crop propaga (divergência deliberada
  do catch-all do Bun, exigida pelo contrato de interrupted).
- Media-approval-choice-v1 (sexta do media_tail) fica fora
  desta lane: o attach final delega ao gate existente, que
  segue sem registry — nada muda nela.
