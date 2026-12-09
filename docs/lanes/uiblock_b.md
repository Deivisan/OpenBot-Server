---
lane: uiblock_b
status: done
model: Muse Ember 1.1 Free
session: ses_da41ce65fffdIr14aAUAM3dsBy
host: pc
updated: 2026-12-09T14:52:00-03:00
---

# Lane uiblock_b — consumidores `ui-block-auto-answer-v1` + `ui-block-preview-edit-v1`

## Início (2026-12-09)

Host detectado: `nproc=16` (brief declara PC; `/sys/class/thermal` existe nesta
estação, mas o brief manda tratar como PC — vou compilar/testar focado).

Lido: `AGENTS.md`; inventário §L5 (linhas 532/535: ambas facets MISSING no Go,
anunciadas no Bun); contratos do fork pinado `5221b9a`:
`ui-block-auto-answer-v1.ts` (projection-only: `addUiBlockAutoAnswers`),
`ui-block-preview-edit-v1.ts` (marker de 1 linha) e `ui-blocks-v1.ts`;
Go existente `turns/uiblocks.go` (produtor: `acknowledge_request` já carimba
`State.AutoAnswer{actionId:"start", at}` via seam `PlanCard`), `uiblocks_ext.go`
(sink persistente + multiplexer), `teamapi/uiblocks{,_ext,_projection}.go`
(`UiConfirmPreviewEditable`, `UiConfirmPreviewEdit`, `ValidateUiBlockResponse`,
`UpdateMessageUiBlock`, projeção da facet auto-answer; facets seguem
UNANNOUNCED até o answer side existir — daemon.go:488-495).

Bun (fork `src/backend/agent/attention-registry.ts`):
- `#answerAutomatically` (:2639): timer `setTimeout(afterMs)` armado em
  `surfaceUiBlock` (:2602-2607), `timer.unref()`;
  `AUTOMATIC_RESPONDER = {privileged:true, automatic:true}` (:237);
  responde via `respondToPrompt(answersFromResponse(spec,{actionId}))`.
  (nota: `autoAnswer.done=true` só no estado automático.)
- `respondToPrompt` (:1089+): `uiConfirmPreviewEdit` (:1102) → null = erro
  `uiBlockAnswerInvalid` (pendente intacto); `preview` só vai ao resultado
  quando há `uiBlockResponse` (skip descarta o edit); `clearTimeout` do
  auto-answer; state via `answeredUiBlockState` (:3471: manual omite
  `autoAnswer`, automático grava a cópia com `done:true`, `respondedBy/At`, outcome).
- `#resolvePersistedPrompt` (:3373): edit aplicado reescreve
  `spec.preview` no bloco persistido e recomputa fallback questions
  (só quando `validPromptQuestions`).
- Contrato do edit (`packages/contracts/src/ui-blocks.ts:907-935`):
  editável = confirm + `preview` presente + ação `edit_preview`;
  `_preview` com >1 valor, spec não-editável, blank ou >8000 UTF-16 = inválido;
  texto igual ao preview atual = sem mudança (descartado).

Skills carregadas: `golang-how-to`, `golang-context`, `golang-testing`,
`golang-safety`.

## Plano

Novos arquivos apenas, prefixo `uiblock_b_` em `go/internal/turns/`:

1. `uiblock_b_facets.go` — `UiBlockAnswerConsumer`:
   - registro em memória de pendentes (chave = requestID/toolCallID),
     alimentado pelo seam do produtor (`UiBlockSurfaced` via `Observe`/`Sink()`);
   - auto-answer: timer injetável (`AfterFunc`) armado em
     `State.AutoAnswer.At`; disparo = claim único + resposta automática
     privilegiada (Bun `AUTOMATIC_RESPONDER`) + `autoAnswer.done=true`;
   - preview-edit manual: split `_preview` via
     `teamapi.UiConfirmPreviewEdit`; aplicado → reescreve `spec.preview`
     persistido; igual ao atual → descartado; inválido → erro honesto sem
     consumir o pendente; skip (resposta vazia) descarta o edit (Bun);
   - claim único por peer: primeiro respondente vence; segundo (outro peer
     ou repetido) = erro honesto, sem tocar transporte/store;
   - expiração: `Expire`/`ExpireAll` (Bun `#closePrompt` expired) + `Close`
     para timers;
   - seams injetáveis: transporte ACP/MCP (`Answer`) e store
     (`UpdateMessageUiBlock` — `*teamapi.SQLStore` satisfaz);
   - guards honestos: ação privilegiada sem `Privileged` = recusado (Bun
     `uiBlockAnswer`); blocos vault/health/location/apiKey = facet de outra
     lane, recusa sem consumir.
2. `uiblock_b_facets_test.go` — hermético (fakes + SQLite real em TempDir):
   resposta manual, timeout/auto-answer por timer fake e real, edit aplicado,
   edit descartado (igual ao atual), edit inválido, skip descarta edit,
   claim de outro peer (sequencial + concorrente com transporte bloqueado),
   expirado, ação privilegiada, facet não suportada, cadeia real
   producer→consumer→store TempDir.

Anúncio de capability: **não** nesta lane (fiação daemon/route é do
coordenador; facets anunciam só com rota+produtor+teste wired — linhas exatas
no relatório final).

## Marcos

- [x] início + leitura
- [x] `uiblock_b_facets.go` criado
- [x] `uiblock_b_facets_test.go` criado
- [x] gofmt/build/vet/test focados verdes (ver ressalva de worktree abaixo)

## Entrega

Arquivos criados (só arquivos novos, prefixo `uiblock_b_`; nenhum arquivo
existente editado):

- `go/internal/turns/uiblock_b_facets.go` — `UiBlockAnswerConsumer`:
  registro em memória de pendentes alimentado pelo seam do produtor
  (`Observe`/`Sink()`, compatível com `UiBlockSink`, + `ChainUiBlockSinks`);
  timer de auto-answer injetável (`AfterFunc`, armado em
  `State.AutoAnswer.At`, claim único, respondente automático privilegiado,
  `autoAnswer.done=true`); preview-edit manual (split `_preview` via
  `teamapi.UiConfirmPreviewEdit`; aplicado reescreve `spec.preview` e o
  texto via fallback questions recomputadas; igual ao atual = descartado;
  skip descarta o edit; inválido = `ErrUiBlockBInvalidAnswer` sem consumir);
  resposta validada por `teamapi.ValidateUiBlockResponse` com gate de ação
  privilegiada (`ErrUiBlockBForbidden`); claim único por peer
  (`ErrUiBlockBClaimed` para segundo respondente, concorrente ou tardio);
  `Expire`/`ExpireAll` (estado `{status:"expired"}` + seam opcional
  `UiBlockExpireTransport`); seams injetáveis `UiBlockAnswerTransport`
  (entrega ao hold ACP/MCP) e `UiBlockAnswerStore`
  (`UpdateMessageUiBlock`; `*teamapi.SQLStore` satisfaz); facets
  vault/health/location/apiKey recusadas com `ErrUiBlockBUnsupportedFacet`
  sem consumir (lanes próprias; nenhuma das duas facets desta lane produz
  esses blocos). Erros sentinela para o mapeamento do coordenador:
  `ErrUiBlockBNotPending/Claimed/InvalidAnswer/Forbidden/NoAutoAnswer/
  UnsupportedFacet/Closed`.
- `go/internal/turns/uiblock_b_facets_test.go` — 14 testes herméticos
  (fakes de transporte/store/timer + produtor real; zero rede):
  resposta manual com edit aplicado (transporte, store, outcome,
  respondedBy); edit descartado quando igual; skip descarta edit;
  tabela de edits/respostas inválidos (blank, 2 valores, oversize,
  não-editável, label desconhecido, questão desconhecida,
  `edit_preview` como resposta final) mantendo o pendente;
  auto-answer por timer fake (delay 5m do `planStartAfterMs`) e direto;
  resposta manual vence o timer (callback obsoleto não duplica);
  claim de outro peer concorrente (transporte bloqueado) e tardio;
  falha de transporte libera o claim; expiração (seam + estado);
  gate privilegiado (danger); facet location recusada; smoke com timer
  real (30 ms); cadeia producer→consumer→SQLite real em `t.TempDir()`
  (bloco congela answered com preview editado).

Implementado vs. adiado/bloqueado:

- Implementado: consumo completo das duas facets sobre o produtor
  existente (auto-answer do `acknowledge_request` com timer/claim/done;
  preview-edit de confirm com prévia editável), com shape e erros
  honestos nos moldes do Bun (`respondToPrompt`, `#answerAutomatically`,
  `answeredUiBlockState`, `#resolvePersistedPrompt` — só o subconjunto
  destas duas facets).
- NÃO anunciado: `ui-block-auto-answer-v1`/`ui-block-preview-edit-v1`
  seguem fora do manifesto (decisão desta lane: facet só anuncia com
  rota/profile + produtor real wired + teste — falta o transporte real,
  que é fiação do coordenador; ver linhas abaixo). A projeção de leitura
  da facet auto-answer já existia (`teamapi.AddUiBlockAutoAnswers`).
- Bloqueio herdado (transparente): o hold bloqueado real não existe
  ainda — o MCP bridge não oferece as ui tools nem segura a tool call
  (uiblocks.go §4 / uiblocks_ext.go:42-48). Por isso o transporte entrou
  como seam injetável; sem ele, o consumer resolve o registro e congela
  o estado mas não entrega nada ao agente (logado).

## Linhas do coordenador (fiação exata)

1. `go/internal/daemon/daemon.go:498` — trocar a construção do produtor
   para encadear o consumer ao sink persistente e guardar o consumer:
   antes:
   `d.turns.NewPersistentUiBlockProducer(d.sqlStore, turns.UiBlockProducerOptions{}, turns.UiBlockPersistOptions{Logf: d.logf})`
   depois (conceito; o adapter de transporte é o item 2):
   construir `consumer := turns.NewUiBlockAnswerConsumer(turns.UiBlockAnswerConsumerOptions{Transport: <adapter>, Store: d.sqlStore, Logf: d.logf})`,
   guardar em campo do daemon, e passar
   `UiBlockProducerOptions{Sink: turns.ChainUiBlockSinks(d.turns.UiBlockPersistSinkFor(d.sqlStore, turns.UiBlockPersistOptions{Logf: d.logf}), consumer.Sink())}`
   — atenção: `uiBlockPersistSink` hoje é método privado de `*Driver`
   (uiblocks_ext.go:197); o coordenador expõe o export ou monta o sink
   persistente no daemon. Se preferir manter `NewPersistentUiBlockProducer`
   como está, basta o daemon embrulhar: `opts.Sink` preset desliga o sink
   default (uiblocks_ext.go:242), então o chain tem de incluir o persist.
2. Transporte (seam ACP/MCP) — novo adapter no daemon (arquivo do
   coordenador) satisfazendo `turns.UiBlockAnswerTransport`:
   `Answer(ctx, requestID, answers, preview)` →
   `d.turns.RespondToPrompt(json.RawMessage(strconv.Quote(requestID)), answers)`
   (turns.go:1929) enquanto o hold for o ACP question hold; quando o MCP
   bridge segurar a tool call, o mesmo método aponta para o hold do
   bridge e carrega `preview` no resultado (Bun `uiBlockPromptResult`).
   Opcional: implementar `Expire` no mesmo adapter (senão o consumer
   entrega o mapa vazio, semântica skip, e congela `expired`).
3. Rota de resposta — `go/internal/teamapi/pending_inputs.go:439`
   (`respondPrompt`): antes de `s.src.RespondToPrompt(...)`, tentar
   `consumer.Answer` quando o requestId está registrado no consumer
   (o consumer guarda o mapa requestID→card; respostas de cards ui-block
   passam por ele para ganhar preview-edit/claim; as demais seguem o
   caminho ACP atual). Mapear sentinelas: `ErrUiBlockBClaimed`/
   `ErrUiBlockBNotPending` → 409 `errPendingInactive`;
   `ErrUiBlockBInvalidAnswer` → 400; `ErrUiBlockBForbidden` → 403
   (forma atual do `*teamapi.Error` do pacote). `Privileged` do request:
   true só para o peer dono (sessão autenticada do host); o default
   seguro é false.
4. Anúncio — `go/internal/teamapi/uiblocks_ext.go:305-308`
   (`WithUiBlocksExt`): incluir `UiBlockAutoAnswerCapability` e
   `UiBlockPreviewEditCapability` na lista de `setAnnouncedLocked` somente
   depois dos itens 1–3 wired e com o transporte real entregando ao hold
   (regra: rota + produtor real + teste). Até lá, entries seguem
   declaradas-e-não-anunciadas (uiblocks_projection.go:55).
5. Shutdown — junto do `Close`/turn-end do driver no daemon: chamar
   `consumer.ExpireAll(ctx)` antes de fechar os holds, e `consumer.Close()`
   ao desligar (para os timers de auto-answer).
6. (Opcional, sem tocar `turns.go`) — o sink multiplexer atual
   (`uiBlockToolCallSink`, turns.go:649) não precisa mudar: o consumer
   entra pelo sink do produtor (item 1), não pelo sink ACP.

## Testes executados

Comando (focado, como manda a lane):
`GOMAXPROCS=4 go test ./internal/turns -run 'TestUiBlockB' -count=1`
→ `ok ... 0.038s` (14/14, incluindo 7 subtestes da tabela).
Também: `go vet ./internal/turns` limpo; `go test -race` focado ok (1.079s).

Ressalva honesta de ambiente: a worktree compartilhada está com arquivos
untracked de lanes irmãs em escrita e quebrados no momento
(`internal/vault/pm_store*.go` às 14:41–42 e depois
`internal/turns/uiblock_a_facets.go:652: undefined: err`), o que quebra
`go build ./internal/turns` na árvore real por causa alheia. Para validar
esta lane sem tocar nos arquivos alheios, copiei a árvore `go/` para
`/tmp/opencode/ubcheck` removendo apenas os dois arquivos quebrados da
lane vault, rodei build/vet/test focados lá (verdes, inclusive `-race`),
e deletei a cópia. Re-rodar na árvore real assim que as lanes irmãs
fecharem os arquivos deles — nenhum ajuste esperado nesta lane.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- uiblock_b: consumidores de `ui-block-auto-answer-v1` (timer injetável +
  claim único + `autoAnswer.done`) e `ui-block-preview-edit-v1`
  (split/aplica/descarta `_preview`) em `turns/uiblock_b_facets.go`, com
  transporte/store injetáveis e 14 testes herméticos verdes (focado +
  `-race`); facets seguem não anunciadas até o coordenador ligar o
  transporte ao hold ACP/MCP (linhas em docs/lanes/uiblock_b.md).

## Riscos / divergências honestas

- O texto persistido pós-resposta usa a forma não-resolvida de
  `UiBlockQuestionPromptText` (teamapi ainda não porta
  `questionPromptText(questions, resolution)` do Bun); sem edit, o texto
  gravado é mantido intacto (nil). O preview editado aparece no texto
  porque as fallback questions o incluem.
- `edit_preview` como resposta final é inválido aqui; no Bun, o cliente
  nunca o envia como resposta (ele só abre o editor), então a divergência
  é inalcançável pelo cliente real.
- O auto-answer só é produzido hoje pelo `acknowledge_request`
  (confirm/`start`); o consumer valida a ação contra a spec e recusa
  honesto se o produtor um dia carimbar uma ação inválida.
- Tombstones de cards resolvidos ficam em memória até `Forget`/`Close`
  (limitados pelo coordenador chamar `Forget` no fim do turno); sem isso,
  o crescimento é 1 entrada/cards resolvidos — mesmo perfil dos demais
  registros em memória desta lane se não forem esquecidos.
- `Outcome` de confirm com valores ordena as chaves (determinismo)
  onde o Bun usa a ordem de inserção do objeto; texto pode diferir só
  na ordem dos detalhes quando há mais de um valor.
- Facets vault/health/location não são respondidas por aqui (recusa
  honesta sem consumir) — anunciar essas facets continua dependendo das
  lanes próprias delas, não desta.
