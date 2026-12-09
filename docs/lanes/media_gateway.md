---
lane: media_gateway
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T16:04:20-03:00
---

# Lane media_gateway — WorkflowMediaGenerator HTTP configurável

Objetivo: implementar um `WorkflowMediaGenerator` real configurável
por HTTP (endpoint/modelo via env), atrás das interfaces existentes
(`WorkflowMediaFinalProducer` de `workflow_media_final_caps.go`),
para destravar `video-generation-v1` +
`workflows-media-{account,clips,size,transparent}-v1` quando houver
gateway; sem gateway configurado/saudável, seam honesto e sem
anúncio. Arquivos novos apenas em `go/internal/teamapi/` com
prefixo `media_gateway_`. Host PC (nproc=16; o teste
`/sys/class/thermal` dá falso-positivo neste desktop — brief e
caminho do worktree confirmam PC).

## Auditoria (fork `openbot-0850` @5221b9a + Go hoje)

- Bun: o produtor de geração é a interface interna
  `CreditMediaGateway` (`src/backend/workflows/credit-media.ts`:
  `available/catalog/balance/submit/job/output`, jobs assíncronos
  com poll) alimentada por sign-ins MCP sunra/higgsfield
  (`mcp-media.ts`). Não há endpoint HTTP público de gateway no
  fork — é dep interna opcional desligada no headless
  (`packages/server-headless/src/main.ts` não passa a opção
  `workflows`). `CreditMediaJobRequest` carrega
  jobId/kind/model/prompt/specs/images{role,attachmentId} e
  uploads{role,bytes,mime}.
- Go hoje: seam completo (`workflow_media_final`: bundle com
  máscara por fiação; `media_tail`: gate + portas puras de clips +
  glue de facts), mas **nenhum** `Generate` real, nenhum cliente
  HTTP de mídia, nenhum writer de fatos. Daemon atual
  (daemon.go:634) usa o attach store-only do `media_tail`; as
  linhas da lane `workflow_media_final` ainda não foram aplicadas.
- Decisão: cliente HTTP **síncrono** configurável (contrato do
  lado do host, documentado no header do adapter) contra gateway
  que o **operador** fornece via env. Nenhum endpoint/modelo
  concreto presumido: sem `OPENBOT_MEDIA_GATEWAY_URL`, nada
  configura, nada anuncia. **Sem gateway inventado.**

## Arquivos criados

- `go/internal/teamapi/media_gateway_adapter.go` — config
  (`MediaGatewayConfig`, `NewMediaGateway`,
  `MediaGatewayFromEnv(getenv, fileStore)` com envs
  `OPENBOT_MEDIA_GATEWAY_{URL,TOKEN,MODEL_IMAGE,MODEL_VIDEO,TIMEOUT,SUPPORT,HEALTH_PATH,GENERATE_PATH}`),
  cliente HTTP injetável (`GenerateWorkflowMedia` POST
  `/v1/generate`, `Health` GET `/health`), validação estrita de
  resposta (status/body-limit/shape exatamente-um-de
  `content_base64`|`attachment_id`), persistência dos bytes via
  seam `MediaGatewayFileStore` (`*files.Store`) e inlining das
  imagens de entrada a partir do mesmo store. Token nunca em
  log/erro; corpo de erro do gateway nunca ecoado.
- `go/internal/teamapi/media_gateway_attach.go` — derivação de
  `MediaTailFeatures` da declaração do operador
  (`SUPPORT=account,clips,size,transparent,video`),
  `SizePicture` identidade (sizing no Generate — contrato do
  `workflow_media_final`), store de fatos `MediaGatewayFacts`
  (`RecordVideoGenerationFact` p/ a lane futura de turnos +
  lookup `MediaTailVideoFactsSource`; Generate de vídeo grava
  por JobID), `Producer(clipInputs)` montando o bundle e attach
  `WithMediaGatewayCapabilities` (probe de health no boot;
  delega ao gate final→tail; devolve o produtor p/ o runner).
- `go/internal/teamapi/media_gateway_test.go` — herméticos com
  `httptest` (gateway fake loopback + `files.Store` em
  `t.TempDir()`): env parsing (6 casos), health (5+cancel),
  persistência de bytes, validação de resposta (8 subcasos),
  inputs/validação local, timeout+cancel, facts, máscara do
  produtor, attach (5 subcasos: healthy→5, unhealthy→0,
  nil→0, support gate, clips exige fonte).
- Este relatório.

## Implementado vs bloqueado

- **Implementado e testado**: o `Generate` real (HTTP
  configurável, timeout/cancel, auth, forwarding integral de
  account/specs{size,transparent}/imagens inline, persistência
  do resultado no store do host), o probe `Health`, a derivação
  honesta de features, o `SizePicture` identidade sob declaração
  de suporte, o store de facts com gravação automática por
  JobID em vídeos, e o attach gateado por configuração+saúde.
  Com gateway fake saudável e suporte total, **as 5 anunciam**
  (testado); sem gateway/saúde/suporte, **zero anunciam**
  (testado).
- **Bloqueado (honesto, sem anúncio)**:
  - Nenhum gateway real existe para apontar: o contrato HTTP é
    do lado do host. Ativação = operador subir um serviço que
    implemente `GET /health` + `POST /v1/generate` e setar as
    envs. Até lá o daemon segue com defs asseguradas e zero
    anúncio das 5.
  - `video-generation-v1`: o store de facts existe e o Generate
    grava por JobID, mas a projeção busca por **message id** e
    nenhuma lane cunha mensagens de assistente p/ vídeos de
    gateway; `MediaTailWithConversationVideoGeneration` segue
    sem call-site (media_tail item 4). Condição de ativação
    completa: a lane de turnos/credit-media chamar
    `RecordVideoGenerationFact(messageID, …)` ao montar a
    mensagem. Até lá, anúnciada com gateway vídeo healthy, a
    projeção encontra zero fatos e passa reto (nunca corrompe).
  - `media-approval-choice-v1` (a 6ª do media_tail): fora do
    escopo — depende do registry de attention, não de gateway;
    o attach não a toca e ela segue no 400 honesto.
- **Anunciadas hoje com a fiação abaixo: nenhuma** (sem env =
  sem gateway). Com gateway configurado+healthy+suporte
  declarado: as 5 da lane (account/clips/size/transparent/
  video), cada uma só com sua metade fiada.

## Linhas do coordenador (exatas)

Âncoras conferidas no daemon.go atual (linhas podem ter
deslizado com lanes irmãs; os snippets são o contrato).
`daemon.go` já importa `context`, `os`, `teamapi` e tem
`workflowStore` (:606) e `d.files` (:591) no mesmo escopo.
Nota: estas linhas **substituem** o bloco 1 das linhas da lane
`workflow_media_final` (o attach delega ao mesmo gate final);
o bloco 2 (runner) é idêntico ao de lá, com o nome do produtor
daqui.

### 1. daemon.go:632-636 — trocar o attach store-only pelo gateway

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
	// Media gateway (lane media_gateway): an operator-configured
	// HTTP media gateway turns workflows-media-{account,clips,
	// size,transparent}-v1 + video-generation-v1 on. Without
	// OPENBOT_MEDIA_GATEWAY_URL (or an unhealthy probe) the defs
	// are ensured and nothing announces. mediaGatewayProducer
	// may be nil; its methods are nil-safe for the runner below.
	mediaGateway, mediaGatewayErr := teamapi.MediaGatewayFromEnv(os.Getenv, d.files)
	if mediaGatewayErr != nil {
		d.logf("daemon: media gateway config: %v (serving unannounced)", mediaGatewayErr)
	}
	announcedMedia, mediaGatewayProducer := d.router.WithMediaGatewayCapabilities(context.Background(), d.sqlStore, mediaGateway, teamapi.NewWorkflowMediaFinalStoreClipSource(workflowStore))
	d.logf("daemon: media tail attached: %v", announcedMedia)
```

(Comportamento sem env: idêntico ao atual — defs das 6
asseguradas pelo gate, zero anúncio, `media-approval-choice-v1`
segue no 400 honesto do rout_ext. O probe de health usa
`context.Background()` porque `d.ctx` ainda não existe neste
ponto do boot; o bound é o `HealthTimeout` interno, 5s default.)

### 2. daemon.go:746-759 — mesmo produtor no runner

antes:
```go
		d.workflowProducer = d.router.WithWorkflowRuns(teamapi.WorkflowRunsDeps{
			Store: workflowStore,
			Runner: teamapi.NewWorkflowSatelliteRunner(teamapi.WorkflowSatelliteDeps{
				Agent:   workflowTurnAdapter{driver: d.turns},
				Text:    d.turns,
				Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),
```

depois (embrulhar com WrapRunner + `Media:` após `Text:`):
```go
		d.workflowProducer = d.router.WithWorkflowRuns(teamapi.WorkflowRunsDeps{
			Store: workflowStore,
			Runner: mediaGatewayProducer.WrapRunner(teamapi.NewWorkflowSatelliteRunner(teamapi.WorkflowSatelliteDeps{
				Agent:   workflowTurnAdapter{driver: d.turns},
				Text:    d.turns,
				Media:   mediaGatewayProducer.Generator(),
				Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),
```

e fechar o WrapRunner: a linha `}),` que encerra o
`NewWorkflowSatelliteRunner(...)` (após o `TitleOf`, :758)
vira `})),`. Com produtor nil: `WrapRunner` é passthrough e
`Generator()` é nil — zero mudança de comportamento.
(`Media:` é o campo existente de `WorkflowSatelliteDeps`.)

### 3. Opcional — hook empty-check só-imagem (herdado)

Idêntico ao item 3 das linhas da lane `workflow_media_final`
(docs/lanes/workflow_media_final.md): somar as imagens de clips
ao empty-check de `runImage` em `wf_satellites.go`. Sem ele,
steps só-imagem seguem failed-empty (divergência documentada
no header do `workflow_media_final_caps.go`). Não bloqueia.

## Testes executados (PC, focado)

```sh
cd go
gofmt -w internal/teamapi/media_gateway_adapter.go internal/teamapi/media_gateway_attach.go internal/teamapi/media_gateway_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # ok
GOMAXPROCS=4 go vet ./internal/teamapi     # ok (exit 0)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestMediaGateway' -count=1 -v
# TestMediaGatewayFromEnvParsing PASS
# TestMediaGatewayHealthGate PASS (5 subcasos + cancel)
# TestMediaGatewayGeneratePersistsContent PASS
# TestMediaGatewayGenerateAttachmentIDAndValidation PASS (8 subcasos)
# TestMediaGatewayGenerateInputsAndValidation PASS
# TestMediaGatewayTimeoutAndCancel PASS
# TestMediaGatewayFactsStore PASS
# TestMediaGatewayRecordsVideoFactOnGenerate PASS
# TestMediaGatewayProducerMasking PASS
# TestMediaGatewayAttachAnnouncesOnlyWhenHealthy PASS (5 subcasos)
# ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.086s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestWfMedia|TestMediaTail|TestWorkflowMediaFinal|TestMediaGateway' -count=1  # ok 0.187s
```

Nota de ambiente: numa execução intermediária o build de teste
falhou por import não usado em
`analytics_schema_attach_test.go` (lane irmã em edição
concorrente no mesmo worktree, corrigido por ela segundos
depois). Não toquei no arquivo alheio; a rodada final acima é
verde com ele presente.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane media_gateway: `WorkflowMediaGenerator` HTTP real e
> configurável por env (`OPENBOT_MEDIA_GATEWAY_URL/TOKEN/
> MODEL_IMAGE/MODEL_VIDEO/TIMEOUT/SUPPORT`) atrás do bundle
> `WorkflowMediaFinalProducer`: POST síncrono ao gateway do
> operador com timeout/cancel, resultado persistido no
> `files.Store` do host (ou `attachment_id` validado), imagens
> de clips inline a partir do store, `SizePicture` identidade
> sob suporte declarado e store de fatos `videoGeneration`
> (gravado por JobID no Generate; a lane de turnos cunha por
> message id via `RecordVideoGenerationFact`). Attach
> `WithMediaGatewayCapabilities` sonda `/health` no boot e só
> então o gate anuncia — sem gateway configurado/saudável,
> zero das 5 anuncia (seam honesto, nenhum gateway presumido).
> Fiação: trocar o attach store-only em daemon.go:632-636 pelo
> bloco env+attach (guarda `mediaGatewayProducer`) e embrulhar
> o runner (:746) com `WrapRunner`/`Media:` do mesmo produtor.

## Riscos/divergências honestas

- **Contrato novo, gateway inexistente**: o protocolo
  `/health` + `/v1/generate` é deste host; nenhum serviço
  conhecido o implementa hoje. Declarar suporte que o gateway
  do operador não honra anuncia mentira (mesmo contrato de
  auto-relato do `media_tail`) — `SUPPORT` é a promessa do
  operador, não uma prova do host.
- **Síncrono vs jobs do Bun**: geração > timeout (120s default)
  settle failed; o Bun faz poll de até 10min com resubmit. Um
  gateway lento exige timeout maior via env — nunca retry
  silencioso aqui.
- **Saúde é do boot**: probe único na inicialização; gateway
  que morre depois mantém os markers anunciados até o próximo
  boot (os Generates falham honestamente). Re-probe periódico
  é trabalho futuro, não comportamento oculto.
- **Facts por message id**: até a lane de turnos gravar com o
  id da mensagem, `video-generation-v1` anunciada não enriquece
  nada (passthrough). O store é efêmero (memória, teto 1024,
  evicção mais-antigo) — restart perde fatos, sem corrupção.
- **Segurança do cliente**: token só no header `Authorization`
  (nunca logado/ecoado); corpo de erro do gateway nunca volta
  na mensagem de erro (só o status); limites duros de corpo
  (32MiB wire/24MiB resultado/16MiB por input/8 imagens);
  `attachment_id` aceito só sem separadores/espaço; URL com
  credenciais embutidas é recusada. O TLS é o do `http.Client`
  injetável (default: verificação padrão).
- **`attachment_id` de volta**: se o gateway já armazenou o
  resultado, o host confia no id devolvido (contrato: o gateway
  grava onde o host resolve). O caminho `content_base64` não
  tem essa confiança implícita — persiste localmente.
