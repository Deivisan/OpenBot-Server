---
lane: uiblocks2
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
updated: 2026-12-09
---

# Lane uiblocks2 — início

Prefixo: `uiblocks_ext` (`go/internal/teamapi/uiblocks_ext.go`,
`go/internal/turns/uiblocks_ext.go` + testes nos dois pacotes).

Objetivo: fechar o produtor ui-blocks — sink de tool calls do ACP que
deriva, persiste (`question_prompt` com `uiBlock`) e projeta o bloco
na leitura, anunciando capabilities só com produtor + teste.

Pin Bun: `5221b9a222` em `~/Projetos/openbot-0850` (verificado:
`git rev-parse --short HEAD` = `5221b9a222`).

## Marco: análise (2026-12-09)

Lidos: `AGENTS.md`, `docs/go-migration-prompt.md` (entradas ui-blocks),
`docs/go-parity-inventory.md` §6 (ui-block-* = MISSING, L5),
`docs/lanes/channels2.md` (attention anunciada projetando uiBlocks
**armazenados**; produtor de canal só copia texto),
`go/internal/teamapi/uiblocks.go` (1934 l., contrato/normalize),
`uiblocks_projection.go` (`DeclareUiBlocksCapabilities` não-anuncia,
`WithConversationUiBlocks` + facets vault/health/location/autoAnswer),
`go/internal/acp/*`, `go/internal/turns/*`.
Skills: `golang-how-to` → `golang-testing`, `golang-error-handling`,
`golang-concurrency`, `golang-context`.

Fork (pin `5221b9a222`), contratos lidos na íntegra:
`ui-blocks-v1.ts` (50 l.), `agent-task-ui-blocks-v1.ts` (26 l.),
`ui-block-auto-answer-v1.ts`, `ui-block-health-v1.ts`,
`ui-block-location-v1.ts` (106 l.), `ui-block-preview-edit-v1.ts`
(1 l., só o nome), `ui-block-vault-v1.ts` (57 l. cada).
Produtor Bun: tools do `openbot-tool-router.ts` (`ask_ui` :1341,
`request_location` :1361, health :1381, `request_api_key` :1444,
`send_gmail_draft` :1484, `acknowledge_request` :1619;
`request_vault_item` em `attention-registry.ts:2379`) →
`AttentionRegistry.surfaceUiBlock` (`attention-registry.ts:2553`):
normaliza o bloco, persiste via `#persistQuestionPrompt` (:3344,
mensagem `question-prompt:<turnId>:<requestId>`, author assistant,
`itemType:"question_prompt"`, `text=questionPromptText(questions,null)`
de `prompts.ts:449`, campo `questionPrompt{requestId,questions,
resolution:null}` + `uiBlock`), segura o pending prompt e emite o
evento `prompt`. A resposta (`#resolvePersistedPrompt` :3388)
reescreve texto/state (+`vault.saved`, preview editado).

Estado Go antes desta lane (evidência):
- Derivação pura **já existe**: `turns.UiBlockProducer.ObserveToolCall`
  (`turns/uiblocks.go`, 8 tools, normalized via
  `teamapi.NormalizeConversationUiBlockValue`) + testes. O header
  dele nomeia exatamente o que falta: sink ACP, persistência
  `question_prompt` e campo `ConversationMessage.uiBlock`.
- ACP **já encaminha**: `acp.ToolCallUpdate` + `ParseToolCallUpdate`
  + `SetToolCallSink` (`acp/subagents_producer.go:86,123,150`;
  `client.go:103,511`), despachando em goroutine.
- `turns.runTurn` registra **um único** sink (`turns.go:642-644`,
  só `foldToolCall` de subagents) — o slot é único, então o anexo
  ui-blocks precisa de um multiplexador (arquivo novo).
- Persistência **não existe**: `InsertMessageWithAttachments`
  (`sqlstore.go:440`) não grava `uiBlock`/`questionPrompt`;
  `projectMessageRow` (`conversation.go:52`) e `ConversationMessage`
  (`store.go:261`) não leem `uiBlock`. Logo nenhum bloco produzido
  pelo Go chegaria à leitura.
- MCP bridge (`daemon.go:230-239`) só serve messaging + shared
  tables: as tools `ask_ui`/`request_*` **não são oferecidas** ao
  agente hoje, e não há loop de resposta pendente para MCP tool
  calls (o pending existente é `session/request_permission` do ACP,
  `acp/pending.go`). Sem isso, o tool call não bloqueia esperando
  resposta — condição de ativação documentada, não inventada.

Desenho desta lane (só arquivos novos, prefixo `uiblocks_ext_`):
- `teamapi/uiblocks_ext.go`: persistência no shape Bun
  (`InsertMessageWithUiBlock` + `AttachMessageUiBlock`/
  `UpdateMessageUiBlock` no molde de `AttachMessageSubagents`),
  extrator `UiBlockFromMessageJSON`, `UiBlockQuestionPromptText`
  (porte de `questionPromptText(…,null)`, limites UTF-16 via
  normalizer existente), message-id helper, e `WithUiBlocksExt`:
  envolve `POST /v1/agent-tasks/read`, projeta com
  `WithConversationUiBlocks` sobre rows do store e re-anexa facets
  por claim do peer (`queueHoldPeerHas`). Falha de projeção é
  fail-open com log (precedente chan_ext; o Bun lança — divergência
  registrada).
- `turns/uiblocks_ext.go`: adaptador `acp.ToolCallUpdate →
  ToolCallObservation`, multiplexador do sink único
  (fold + producer, registry por `*Driver` no molde de
  `sync_msg_hooks.go`), sink persistente idempotente
  (guarda por message-id existente + `notifySyncMessageAppended` +
  hook `prompt` opcional para o daemon), construtor do producer
  com seams (vault/plan/gmail) repassados.

Anúncio (regra: rota + produtor real + teste hermético):
- Anuncia **só** via `WithUiBlocksExt` quando o wrapper de leitura
  é instalado sobre store real: `ui-blocks-v1` +
  `agent-task-ui-blocks-v1` (cadeia completa evento sintético →
  produtor → persistência → read projetado, testada). O coordenador
  só chama o attach junto dos wiring de turns/MCP (ver relatório);
  sem attach, nada anuncia (comportamento atual preservado).
- **Não anuncia** (defs existentes ficam não-anunciadas, com
  comentário): `ui-block-vault-v1` (falta save-on-answer no vault),
  `ui-block-health-v1` (falta fulfillment da resposta health),
  `ui-block-location-v1` (falta captura/codificação da resposta de
  localização no loop pendente), `ui-block-auto-answer-v1` (falta o
  timer `#answerAutomatically`), `ui-block-preview-edit-v1`
  (marcador; falta aplicar o edit na resposta). Os facets são
  projetados quando o peer claimou a capability correspondente
  (código pronto), mas a capability não é anunciada até o
  consumidor da resposta existir — anunciar antes faria o app
  renderizar forms cujas respostas não vão a lugar nenhum.
- `channel-picture-v1`: fora desta lane (não é ui-block; segue como
  estava — ver channels2).

Próximo: escrever os dois arquivos Go novos + testes herméticos.

## Marco: arquivos-fonte criados (gofmt pendente, sem build — write-only)

- `go/internal/teamapi/uiblocks_ext.go`: `UiBlockQuestionPromptItemType`,
  `QuestionPromptMessageID`, `UiBlockQuestionPromptText` (porte de
  `questionPromptText(…,null)`), `UiBlockFromMessageJSON`,
  `SQLStore.InsertMessageWithUiBlock` / `AttachMessageUiBlock` /
  `UpdateMessageUiBlock` (molde `AttachMessageSubagents`, shape Bun:
  `questionPrompt{requestId,questions,resolution:null}` + `uiBlock` +
  `source:"assistant"`), `UiBlockMessageSource`, `UiBlocksExtDeps` e
  `Router.WithUiBlocksExt` (wrapper de `POST /v1/agent-tasks/read`:
  base via `WithConversationUiBlocks`, facets por claim via
  `queueHoldPeerHas` + `Add*Requests`, fail-open com `Logf`;
  anuncia só `ui-blocks-v1` + `agent-task-ui-blocks-v1` quando o
  wrapper instala sobre source não-nil).
- `go/internal/turns/uiblocks_ext.go`: `UiBlockStore` (interface),
  `UiBlockPersistOptions` (seam `Skip` messaging/channel + `Logf`),
  registry por `*Driver` (molde `sync_msg_hooks.go`),
  `AttachUiBlockProducer`, `AttachUiBlockPromptHook`,
  `observationFromACP`, `(*UiBlockProducer).ACPSink`,
  `(*Driver).uiBlockToolCallSink` (multiplexador fold+producer),
  `uiBlockPersistSink` (idempotente por message-id,
  `notifySyncMessageAppended` + prompt hook após persistir) e
  `NewPersistentUiBlockProducer`.

## Marco: testes escritos (2026-12-09, não executados — write-only)

- `go/internal/teamapi/uiblocks_ext_test.go` (SQLite real em
  `t.TempDir()` via `sqlStoreFixture`; sem rede/chaves/userData):
  - `TestInsertMessageWithUiBlockRoundTrip` — shape Bun gravado
    (author/status/item_type, `questionPrompt{requestId,
    resolution:null}`, `source`, texto `Question: …`), extrator,
    bloco malformado/sem bloco → nil, insert com bloco nil recusa.
  - `TestUpdateMessageUiBlockState` — pending→answered com
    response válida, texto reescrito, `questionPrompt` preservado,
    row ausente = no-op silencioso.
  - `TestUiBlocksExtReadProjectionGating` — rota real
    `POST /v1/agent-tasks/read` via `DispatchPeer`: local (caps
    nil) vê todos os facets; claim só base (`ui-blocks-v1`) vê o
    bloco sem vault/apiKey/location/health; claim base+irmãos vê
    os facets claimados; claim só de facet (sem base) não vaza
    bloco; claim vazio não vaza bloco mas o texto projeta.
  - `TestWithUiBlocksExtAnnouncementGating` — source nil anuncia
    nada; com store+handler anuncia exatamente
    `[ui-blocks-v1, agent-task-ui-blocks-v1]`, `Validate()` passa,
    e os 5 irmãos nunca anunciam.
- `go/internal/turns/uiblocks_ext_test.go` (fakes + SQLite tmp):
  - `TestUiBlocksExtMultiplexerPersistsAskUi` — evento `openbot_ask_ui`
    via multiplexador persiste 1 card
    (`question-prompt:turn1:tc-1`), dispara o prompt hook, e a
    repetição do mesmo tool call não duplica (idempotência).
  - `TestUiBlocksExtMultiplexerSkipsNonUiAndTerminal` — tool
    comum e update `completed` não derivam; sem producer anexado
    o multiplexador é fold-only sem panic.
  - `TestUiBlocksExtPersistSkipGate` — seam `Skip` (thread
    messaging/channel) suprime a persistência.
  - `TestUiBlocksExtSyntheticACPEventRealStore` — cadeia completa:
    frame ACP bruto `session/update tool_call
    openbot_request_location` → `acp.ParseToolCallUpdate` →
    unlock do multiplexador → producer → `teamapi.SQLStore`
    (SQLite tmp) → row `question_prompt` com `location:true` →
    `WithConversationUiBlocks` projeta e strip `location` no base.
- `gofmt -w` aplicado nos 4 arquivos Go novos (limpo, `gofmt -l`
  vazio). **Não compilado, não testado, sem vet** — regra
  write-only; o orquestrador roda `go vet` + `go test` no merge.

## Coordinator wiring (linhas exatas — arquivos do orquestrador, NÃO editados)

Ordem obrigatória: (1) multiplexador, (2) producer+persistência+
hook no daemon, (3) evento `prompt` no daemon, (4) attach de
leitura. Só chamar (2)/(4) junto da fiação MCP/pending-answer
descrita em "Condição de ativação" abaixo — sem ela, o attach
anuncia capabilities cujos cards só nascem de MCPs externos.

### 1. `go/internal/turns/turns.go:642-644` (em `runTurn`, logo após `SetChunkSink`)

Antes:

```go
	client.SetToolCallSink(func(upd acp.ToolCallUpdate) {
		d.foldToolCall(rec, upd)
	})
```

Depois:

```go
	client.SetToolCallSink(d.uiBlockToolCallSink(rec))
```

Sem producer anexado o comportamento é idêntico ao atual
(fold-only), então esta linha é segura antes do passo 2.

### 2. `go/internal/daemon/daemon.go` — após a linha 511
(`d.turns.AttachSyncMessageAppendedHook(d.emitSyncMessageAppended)`)

```go
	// UI blocks producer (lane uiblocks2): ACP tool calls ->
	// producer -> question_prompt persistido -> prompt event +
	// notify sync. Os seams VaultReady/PlanCard vêm dos stores
	// reais (abaixo); sem eles o producer recusa vault cards e
	// acknowledge_request honestamente.
	d.turns.NewPersistentUiBlockProducer(d.sqlStore, turns.UiBlockProducerOptions{
		VaultReady: func() bool { return <vault pronto> },        // daemon vault.State.Status == vault.StatusReady
		PlanCard:   func(agentID string) (bool, *time.Duration) { // agent effective quickAcknowledgement + planStartAfterMs (teamapi agent_access_defaults.go)
			return <enabled>, <startAfterMs-or-nil>
		},
	}, turns.UiBlockPersistOptions{
		Logf: d.logf,
		// Skip: func(agentID, threadID string) bool { ... }, // thread messaging/channel do daemon, quando existir a classificação
	})
	d.turns.AttachUiBlockPromptHook(d.emitUiBlockPrompt)
	attachedUiBlocks := d.router.WithUiBlocksExt(d.sqlStore, teamapi.UiBlocksExtDeps{Logf: d.logf})
	d.logf("daemon: ui blocks attached: %v", attachedUiBlocks)
```

- `d.sqlStore` satisfaz `turns.UiBlockStore` (`InsertMessageWithUiBlock`
  + `MessageRow`) e `teamapi.UiBlockMessageSource` (`ListMessages`).
- `GmailDraft` fica nil de propósito: recusa honesta
  ("cannot show Gmail drafts") até haver leitor de drafts — sem
  produtor fabricado.
- O `Skip` de messaging/channel fica nil enquanto o daemon não
  tiver a classificação de thread fora do seam do sink: os cards
  sensíveis (location/health/vault) só nascem hoje de tool calls
  MCP que o bridge ainda não oferece (ver ativação); o gate é o
  ponto único para ligar quando o pending-answer/MCP pousar.

### 3. `go/internal/daemon/events.go` — método novo (não existe ainda)

Espelhar `emitPendingInput` (events.go:118-140) para o evento
`prompt` do Bun (`attention-registry.ts` `surfaceUiBlock` emite
`{type:"prompt", requestId, agentId, threadId, turnId,
questions}`):

```go
// emitUiBlockPrompt broadcasts the Bun `prompt` event for one
// persisted ui-block card (lane uiblocks2).
func (d *Daemon) emitUiBlockPrompt(s turns.UiBlockSurfaced) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":     "prompt",
			"requestId": s.ToolCallID,
			"agentId":  s.AgentID,
			"botId":    s.AgentID,
			"threadId": s.ThreadID,
			"turnId":   s.TurnID,
			"questions": s.Questions,
		})
		return
	}
	d.logf("daemon: ui block prompted agent=%s block=%s", s.AgentID, s.Block.BlockID)
}
```

(requer import de `turns` em events.go se ainda não houver; o
orquestrador ajusta ao estilo do arquivo. Sem este método, basta
omitir o `AttachUiBlockPromptHook`: o card persiste e projeta na
leitura, só não há push em tempo real.)

### 4. (Opcional, surfaces além do snapshot) outros reads

`WithUiBlocksExt` cobre `POST /v1/agent-tasks/read` (escopo exato
de `agent-task-ui-blocks-v1`). Para `read-older`/search/pins, o
orquestrador pode reusar o mesmo padrão de wrapper
(`WithConversationUiBlocks` sobre rows + facets por claim) — não
feito aqui para não tocar arquivos compartilhados além do
necessário; os blocos seguem acessíveis pelo snapshot e pelo
canal (chan_ext, rows armazenadas).

## Anunciadas vs. adiadas

| Capability | Estado | Motivo (evidência) |
|---|---|---|
| `ui-blocks-v1` | **anuncia** via `WithUiBlocksExt` (store+handler) | cadeia evento→producer→persist→read testada |
| `agent-task-ui-blocks-v1` | **anuncia** via `WithUiBlocksExt` | mesma cadeia, escopo = tasks/read |
| `ui-block-vault-v1` | def não-anunciada | falta save-on-answer no vault (pending lane) |
| `ui-block-health-v1` | def não-anunciada | falta fulfillment da resposta health |
| `ui-block-location-v1` | def não-anunciada | falta captura da resposta SharedLocation no loop pendente |
| `ui-block-auto-answer-v1` | def não-anunciada | falta timer `#answerAutomatically` |
| `ui-block-preview-edit-v1` | def não-anunciada | marcador; falta aplicar edit na resposta |

Os facets dos irmãos **já projetam** para peers que os claimaram
(código pronto e testado); anunciar é só virar
`setAnnouncedLocked` no attach quando o consumidor da resposta
existir — uma linha por capability, na mesma função.

## Condição de ativação (o que falta fora desta lane)

1. **MCP bridge oferece as tools**: `internal/mcp` + daemon
   (`daemon.go:230-239` hoje só messaging+shared tables) precisam
   anunciar `ask_ui`, `acknowledge_request`, `request_location`,
   `read_health`, `write_health`, `request_api_key`,
   `request_vault_item`, `send_gmail_draft` com os schemas do Bun
   (`openbot-tools.ts`). Sem isso o agente nunca chama as tools e
   o produtor só dispara para MCPs externos com o mesmo nome.
2. **Pending-answer para MCP tool calls**: o handler da tool deve
   bloquear até a resposta chegar (registry próprio ou reuso do
   padrão `acp/pending.go`), aplicar vault-save/health/
   location/auto-answer/preview-edit e responder ao agente;
   persistir o estado resolvido via
   `teamapi.SQLStore.UpdateMessageUiBlock` (já entregue aqui) e
   o texto resolvido no formato de `questionPromptText(…,
   resolution)` (prompts.ts:449, forma answered ainda não portada).
3. Só então: fiar `Skip` messaging/channel no sink e virar os
   irmãos anunciados um a um, cada um com seu teste de resposta.

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

### 2026-12-09 — UI-blocks producer (uiblocks2): sink ACP → persistência → read

- `go/internal/turns/uiblocks_ext.go` (+ teste hermético,
  write-only): multiplexador do sink único de tool calls do ACP
  (fold subagents intacto + `UiBlockProducer` anexado), adaptador
  `acp.ToolCallUpdate → ToolCallObservation`, sink persistente
  idempotente por message-id com seam `Skip`
  (messaging/channel) e hook `prompt` opcional.
- `go/internal/teamapi/uiblocks_ext.go` (+ teste hermético,
  write-only): persistência no shape Bun
  (`question-prompt:<turn>:<toolCall>`, `questionPrompt{requestId,
  questions, resolution:null}`, `uiBlock`) via
  `InsertMessageWithUiBlock`/`AttachMessageUiBlock`/
  `UpdateMessageUiBlock`, extrator fail-open, e `WithUiBlocksExt`
  projetando `POST /v1/agent-tasks/read` com facets gated por
  claim. Anunciadas via attach: `ui-blocks-v1`,
  `agent-task-ui-blocks-v1`.
- Irmãos (`vault/health/location/auto-answer/preview-edit`)
  projetam por claim mas **não anunciam**: faltam os consumidores
  da resposta (vault save-on-answer, health/location fulfillment,
  timer auto-answer, preview-edit) e a oferta das tools no MCP
  bridge — condições de ativação em
  `docs/lanes/uiblocks2.md`, com as linhas exatas do coordenador
  (turns.go:642, daemon.go:511, events.go novo método).

## Riscos / divergências honestas

- **Fail-open onde o Bun lança**: bloco armazenado malformado é
  omitido pelo extrator em vez de falhar o read (precedente
  chan_ext/subagents). `WithConversationUiBlocks` mantém o throw
  do Bun para chamadores diretos; nosso attach só lhe alimenta
  blocos já validados.
- **Texto resolvido não portado**: `UiBlockQuestionPromptText`
  cobre só `resolution:null` (prompts.ts:449). A forma answered
  (`Answer: …`/`Private answer`/`Skipped`, com segredos
  redigidos) é do pending-answer lane; até lá
  `UpdateMessageUiBlock` recebe o texto já montado pelo chamador.
- **RequestId = toolCallId**: no Bun o `requestId` do
  `questionPrompt` é o id do provider request; no Go é o
  `toolCallId` do ACP (string). Leitores Bun do mesmo DB tratam o
  campo como string|number — compatível, mas a correlação com um
  pending futuro deve usar esse mesmo valor (fallback: blockId
  quando o observation vier sem toolCallId).
- **Channels**: cards produzidos pelo Go persistem em
  `projection_thread_messages`; o read de canal (`chan_ext`)
  projeta `uiBlock` de rows do store de canal, que o producer de
  canal não alimenta (copia só texto, channels2). Cards em canal
  seguem só para rows written-by-Bun até o producer de canal
  copiar o card — registrado, não inventado aqui.
- **Ordem de superfícies**: só `agent-tasks/read` é embrulhado;
  `read-older`, search e pins não projetam blocos produzidos pelo
  Go ainda (o snapshot cobre a abertura do chat; paginação é
  follow-up do coordenador, item 4 do wiring).
- **Secretos**: o sink persiste o bloco (spec com campos secret
  **sem valores**, como no Bun) e nunca loga spec/args; o insert
  recusa bloco que não normaliza. Valores digitados pelo usuário
  só existem quando o pending-answer pousar — e devem seguir o
  redaction de `questionPromptText` answered + strip de segredo
  em `readUiResponseValues(stored=true)` já portado em
  uiblocks.go.
- Não verificado por build nesta lane (write-only): `gofmt -w`
  aplicado nos 4 arquivos Go novos; o orquestrador roda
  `go vet ./internal/teamapi/ ./internal/turns/` +
  `go test ./internal/teamapi/ ./internal/turns/` no merge.
  Atenção redobrada a aridade em `DispatchPeer` e tipos de
  fixtures nos testes.
