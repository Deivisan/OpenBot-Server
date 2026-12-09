---
lane: media_gateway
status: in_progress
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T18:00:00-03:00
---

# Lane media_gateway — WorkflowMediaGenerator HTTP configurável

Objetivo: implementar um `WorkflowMediaGenerator` real configurável
por HTTP (endpoint/modelo via env), atrás das interfaces existentes
(`WorkflowMediaFinalProducer` de `workflow_media_final_caps.go`),
para destravar `video-generation-v1` +
`workflows-media-{account,clips,size,transparent}-v1` quando houver
gateway; sem gateway configurado/saudável, seam honesto e sem
anúncio. Arquivos novos apenas em `go/internal/teamapi/` com
prefixo `media_gateway_`. Host PC (nproc=16, x86_64; o teste
`/sys/class/thermal` dá falso-positivo neste desktop — brief e
caminho do worktree confirmam PC).

## Auditoria (fork `openbot-0850` @5221b9a + Go hoje)

- Bun: o produtor de geração é a interface interna
  `CreditMediaGateway` (`src/backend/workflows/credit-media.ts`:
  `available/catalog/balance/submit/job/output`, jobs assíncronos
  com poll) + sign-ins MCP sunra/higgsfield
  (`mcp-media.ts`). Não há endpoint HTTP público de gateway no
  fork: é dep interna opcional do `AgentService`, desligada no
  headless (`packages/server-headless/src/main.ts` não passa a
  opção `workflows`). `CreditMediaJobRequest` carrega
  jobId/kind/model/prompt/specs/images{role,attachmentId} e
  uploads{role,bytes,mime}.
- Go hoje: o seam completo existe (`workflow_media_final`:
  bundle injetável com máscara honesta por fiação;
  `media_tail`: gate de anúncio + portas puras de clips +
  glue de facts→projeção), mas **nenhum** `Generate` real, nenhum
  cliente HTTP de mídia e nenhum writer de fatos
  `videoGeneration`. Daemon atual (daemon.go:634) ainda usa o
  attach store-only do `media_tail`; as linhas do coordenador da
  lane `workflow_media_final` ainda não foram aplicadas.
- Decisão desta lane: cliente HTTP **síncrono** e configurável
  (contrato do lado do host, documentado no header; divergência
  deliberada vs jobs assíncronos do Bun) contra um gateway que o
  **operador** fornece via env. Nenhum endpoint/modelo concreto é
  presumido ou embutido: sem `OPENBOT_MEDIA_GATEWAY_URL`, nada
  configura, nada anuncia.

## Plano

- `media_gateway_adapter.go`: config (`MediaGatewayConfig` +
  `MediaGatewayFromEnv(getenv)`), cliente HTTP injetável
  (`GenerateWorkflowMedia`, `Health`), contrato JSON
  POST `/v1/generate` + GET `/health`, validação estrita de
  resposta, persistência do resultado via seam
  `MediaGatewayFileStore` (sobre `files.Store`) e inlining das
  imagens de entrada a partir do mesmo store.
- `media_gateway_attach.go`: derivação honesta de
  `MediaTailFeatures` (declaração do operador via
  `OPENBOT_MEDIA_GATEWAY_SUPPORT`), `SizePicture` identidade
  (sizing feito pelo gateway durante o Generate, contrato
  previsto em `workflow_media_final`), store de fatos de vídeo
  (`MediaGatewayFacts`: `RecordVideoGenerationFact` p/ a lane
  futura de turnos + lookup `MediaTailVideoFactsSource`),
  `Producer(clipInputs)` montando o bundle e attach
  `WithMediaGatewayCapabilities` (probe de health no boot;
  gateado: sem gateway/saúde ⇒ defs asseguradas, zero anúncio).
- `media_gateway_test.go`: herméticos com `httptest` (gateway
  fake local): health ok/recusado, generate com bytes
  (persistido no `files.Store` temp) e com `attachment_id`,
  erros de status/JSON/vazio, timeout+cancelamento, header de
  auth, forwarding de account/size/transparent/images,
  derivação de features, attach anuncia só configurado+healthy.
- Este relatório.

## Marcos

- [x] Auditoria acima.
- [x] Código (`media_gateway_adapter.go` + `media_gateway_attach.go`); build/vet focados verdes.
- [ ] Testes herméticos (`media_gateway_test.go`).
- [ ] gofmt/build/vet/test focado.
- [ ] Relatório final + linhas do coordenador.

## Arquivos criados

_(a preencher durante a implementação)_

## Implementado vs bloqueado

_(a preencher)_

## Linhas do coordenador (exatas)

_(a preencher — daemon.go atual: attach store-only em :634,
runner sem `Media:` em :746-760)_

## Testes executados (PC, focado)

_(a preencher)_

## Rascunho para docs/go-migration-prompt.md (Progresso)

_(a preencher)_

## Riscos/divergências honestas

_(a preencher)_
