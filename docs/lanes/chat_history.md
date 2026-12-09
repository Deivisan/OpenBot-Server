---
lane: chat_history
status: done
model: muse-ember-1.1-free
session: ses_da40953e5ffdsLDdmTIyRO65DN
host: pc
updated: 2026-12-09T15:07:00-03:00
---

# Lane chat_history

Objetivo: fechar/decidir `chat-history-v1`, `conversation-delta-item-type-v1`,
`message-client-id-v1`, `direct-messages`, `channel-picture-v1`, `file-request-id-v1`.
Somente arquivos novos `go/internal/teamapi/chat_history_*`. Sem editar
`conv_ext.go`, `channels*.go`, `teamapi.go`, `daemon*.go`, `go.mod`.

## Marco inicial (15:00 -03:00)

- Ambiente: nproc=16, worktree PC `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
  O teste `/sys/class/thermal` existe neste PC, mas o brief da lane declara host PC.
- Skills carregadas: `golang-how-to`, `golang-database`, `golang-testing`, `golang-safety`.
- AGENTS.md lido.
- Auditoria em andamento: inventário, contratos do fork @5221b9a, produtores Bun em `src/`,
  Go existente (`conv_ext.go`, `channels.go`, `channels_store.go`, `sqlstore.go`, `daemon/events.go`).

## Auditoria por capability

Fork pin `5221b9a` confirmado (`git rev-parse --short HEAD`).

1. **chat-history-v1** — contrato `chat-history-v1.ts`: 4 POST (`agent-history/delete`,
   `channels/context/clear|compact`, `channels/history/delete`) -> `{}`.
   Bun: `route-chat-history.ts` -> `AgentService.deleteAgentHistory/clearChannelContext/
   compactChannelContext/deleteChannelHistory`. Go: `conv_ext.go` JÁ implementa as 4 rotas
   sobre `SQLStore` (`ConvExtDeleteThreadHistory`, `ChannelStore.ConvExtClearChannelContext/
   ConvExtDeleteChannelHistory`) + seam `ConvExtContextOps`; anúncio exige
   `Channels != nil && ContextOps != nil` (conv_ext.go:260). O daemon (daemon.go:457) não
   passa `ContextOps` (sem porta de sessão ACP viva; `prompts_ext.go` só produz adapter com
   porta real). Sem produtor novo: este attach re-checa o gate (rotas servidas + seam +
   canais + ContextOps) como ponto único de decisão.
2. **conversation-delta-item-type-v1** — sem rotas; contrato: `withConversationDeltaItemType`/
   `withAgentTaskDeltaItemType` copiam `itemType` (identifier 128 UTF-16) do source.
   Bun produtor: `agent/delta-buffer.ts#send` emite `conversation-delta` com
   `itemType = stored?.itemType ?? message.itemType`; `agent-tasks.ts:833` traduz p/
   `agent-task-conversation-delta`. Go: driver emite `agent_message_chunk`
   (turns.go:644), NUNCA `conversation-delta` — sem emissor. Source existe (linha gravada
   `itemType=final_answer|routine_quiet_answer`, turns_ext.go:70) e transformers puros
   existem (`ConvExtWithConversationDeltaItemType`). Decisão: builder+projetor puros
   nesta lane; declarado, NÃO anunciado sem `ConversationDeltaEmitter`.
3. **message-client-id-v1** — sem rotas; contrato `decodeMessageClientId` (identifier
   estrito). Bun: adapters v5–v8 copiam do request; `agent-service.ts` usa p/ dedupe
   (`userSendKey`, janela 24h, mailbox `taskIdForKey`); renderer só faz retry-safe se a
   capability for anunciada. Go hoje: sends aceitam c/ silent-drop
   (`decodeClientMessageID`); `StartTaskWithOptions` DESCARTA (`turns.go:930`
   "the client id rides no row"); mensagem gravada NÃO carrega `clientMessageId`
   (`sqlstore.go:451` JSON sem a chave; `projectMessageRow` não projeta). Só o caminho
   queued usa o id como `messageId` do receipt e o persiste na fila
   (`queue.Entry.ClientMessageID`). Decisão: wrapper de dedupe REAL nesta lane no attach
   (singleflight + replay 24h sobre start/send/messages já roteados), anunciado só com
   as 3 rotas presentes e wrap instalado.
4. **direct-messages** — rotas: GET `/v1/direct/threads`, POST `/v1/direct/messages`,
   GET `/v1/direct/conversations/{memberId}` (+`/page`, POST `/read`).
   Bun: `route-direct.ts` -> `TeamChatStore`; MAS o headless NÃO passa a opção `chat`
   (`packages/server-headless/src/main.ts` sem `chat:`) e `#requireChat` lança
   "Direct messages are unavailable." (team-api-server.ts:3106). Go: sem store de
   direct (nenhuma tabela `projection_direct_*` no Go), def já existe deferida em
   `baseline_caps_ext.go`. Decisão: seam + handlers honest-400 idênticos ao Bun headless;
   anunciado só com seam real (não fabricado aqui).
5. **channel-picture-v1** — rota binária GET/PUT/DELETE `/v1/channels/image`
   (`route-channels.ts:415-445`): GET `?channelId&v` bytes+cache immutable; PUT
   Content-Type avatar (415) + bytes válidos (400); DELETE limpa. Bun produtor:
   `ChannelImages` (arquivo) + `ChannelService.setImage` (escreve, troca URL, remove
   anterior/novo-em-falha). Go: `ChanExtChannelImages.WriteChanExt/ResolveChanExt` +
   `ChannelStore.SetChanExtChannelImage` JÁ existem (chan-ext lane), mas o Router é JSON
   (`Result.Body any`, sem bytes/Content-Type — channels.go:34, attachment_extras.go:56)
   e não há REF binário p/ esta rota no remote. Decisão: service `GetImage/PutImage/
   DeleteImage` completo sobre o file store nesta lane; anúncio só se as 3 rotas
   estiverem servidas no Router (hoje: não — declarado).
6. **file-request-id-v1** — framing marker (`webrtc-framing.ts:5`): Bun
   `team-webrtc-host-peer.ts:970` passa `requestId` do RPC p/ `files.sendStream` quando
   protocol>=10 e peer reivindica; `FileMeta` carrega `requestId`
   (team-webrtc-file-transfer.ts:842). Go: `webrtc.FileMeta` (frames.go:63) NÃO tem
   campo `requestId`; `bridge_binary_filemeta.go` diz que a extensão é do coordenador.
   Decisão: projetor puro `ChatHistoryWithFileRequestID`; declarado, NÃO anunciado sem
   a flag-produtor do coordenador (campo+fiação no remote/webrtc, arquivos compartilhados).

## Implementação

Arquivos novos (somente prefixo `chat_history_`):

- `go/internal/teamapi/chat_history_caps.go` — `WithChatHistoryCapabilities(deps)`:
  garante os 6 defs, registra as 5 rotas direct (honest-400 sem seam), envolve
  start/send/messages com o dedupe de `clientMessageId` (singleflight, replay 24h,
  falha nunca cacheia, teto 4096) e anuncia por gate produtor+rota:
  `chat-history-v1` (seam SQL + canais + ContextOps REAL — typed-nil
  `*PromptsExtContextOps` não basta e o attach desanuncia o que o `WithConvExt`
  tiver anunciado) e as 4 rotas servidas; `conversation-delta-item-type-v1` (só com
  `ConversationDeltaEmitter`); `message-client-id-v1` (só com as 3 rotas enroladas);
  `direct-messages` (só com seam); `channel-picture-v1` (só com picture service E as
  3 rotas servidas); `file-request-id-v1` (só com a flag-produtor). Builders de delta
  (`ChatHistoryBuildConversationDelta`/`...AgentTaskDelta`) + projetores por peer +
  `ChatHistoryDecodeMessageClientID` estrito + projeção em mensagem +
  `ChatHistoryWithFileRequestID`, todos puros e testados.
- `go/internal/teamapi/chat_history_picture.go` — `ChatHistoryChannelPicture`
  (`GetImage`/`PutImage`/`DeleteImage`) espelhando `routeChannelImage`+`setImage`
  sobre `ChanExtChannelImages`+`ChannelStore`: id 400, inexistente/invisível 404,
  versão 404, mime 415 (`Choose a PNG, JPEG, or WebP image.`), bytes 400
  (`...up to 512 KB.`), remove arquivo anterior/novo-em-falha, publica via OnChanged.
- `go/internal/teamapi/chat_history_test.go` e `chat_history_picture_test.go`.

Implementado vs. bloqueado (resumo; detalhe por capability acima):

- chat-history-v1: rotas/produtor já existiam (conv_ext); esta lane fecha o gate.
  Anuncia HOJE só com ContextOps real fiado (hoje não fiado no daemon).
- conversation-delta-item-type-v1: builders/projetores prontos; SEM emissor no Go
  (driver emite `agent_message_chunk`) -> declarado, não anunciado.
- message-client-id-v1: dedupe real novo no Router sobre as 3 rotas de envio;
  anuncia quando o attach roda DEPOIS de `WithTurnDriver` (wrap instalado).
  A mensagem gravada continua sem `clientMessageId` (echo fica p/ projeção via
  `ChatHistoryWithMessageClientID` quando uma fonte o carregar — fila/Bun rows).
- direct-messages: seam + handlers honestos; sem store -> não anunciado (paridade
  com o Bun headless, que também não tem produtor).
- channel-picture-v1: service completo testado hermético; rota binária segue
  bloqueada no seam REF do bridge -> não anunciado.
- file-request-id-v1: projetor pronto; `FileMeta` sem campo `requestId` no Go ->
  não anunciado até o coordenador estender frames/bridge.

## Linhas do coordenador (exatas)

1. `go/internal/daemon/daemon.go` (hoje ~L457-462, bloco `WithConvExt`): chamar
   DEPOIS de `WithConvExt` (e depois de `WithTurnDriver`/`WithChannels`):
   ```go
   attachedChatHistory := d.router.WithChatHistoryCapabilities(teamapi.ChatHistoryDeps{
       Store: d.sqlStore, Channels: channelStore,
       // ContextOps: NewPromptsExtContextOps(port) — só com porta de sessão real;
       // ChannelPicture: teamapi.NewChatHistoryChannelPicture(channelStore, teamapi.NewChanExtChannelImages(<userData>/avatars/channels), d.emitChannelsChanged),
       // ConversationDeltaEmitter / FileRequestID: omitir até os produtores existirem.
   })
   d.logf("daemon: chat history attached: %v", attachedChatHistory)
   ```
2. ContextOps real (destrava chat-history-v1): implementar
   `PromptsExtSessionPort` sobre sessões ACP longevas e passar
   `ContextOps: teamapi.NewPromptsExtContextOps(port)` no `WithConvExt` acima
   (NUNCA o typed-nil: `NewPromptsExtContextOps(nil)` é desanunciado por este attach).
3. Delta (destrava conversation-delta-item-type-v1): no fan-out de eventos
   (daemon/turns), emitir `conversation-delta`/`agent-task-conversation-delta` via
   `ChatHistoryBuildConversationDelta`/`...AgentTaskDelta` +
   `ChatHistoryProject*ForPeer`, e só então passar `ConversationDeltaEmitter`.
4. Channel picture (destrava channel-picture-v1): REF binário no remote p/
   GET/PUT/DELETE `/v1/channels/image` chamando `GetImage/PutImage/DeleteImage`
   (bytes via files channel, igual `bridge_binary.go`); registrar as 3 rotas no
   Router (ou remover as refs do def em `chan_ext.go`) para o gate de anúncio fechar.
5. File-request-id (destrava file-request-id-v1): campo `RequestID string
   \`json:"requestId,omitempty"\`` em `webrtc.FileMeta` (`frames.go:63`) + carimbo em
   `bridgeBinaryFileResult` (`remote/bridge_binary.go:137`) via
   `ChatHistoryWithFileRequestID` quando protocol>=10; só então `FileRequestID: true`.
6. Mensagem gravada (opcional, echo): persistir `clientMessageId` no JSON da
   mensagem do usuário (`sqlstore.go:451`) a partir da fila/driver e projetar com
   `ChatHistoryWithMessageClientID` nas páginas.

## Testes

Comandos rodados no PC (2026-12-09T15:07-03:00), todos focados na lane:

```sh
gofmt -w internal/teamapi/chat_history_*.go   # GOFMT_OK
GOMAXPROCS=4 go build ./internal/teamapi      # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi        # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run TestChatHistory -count=1 -v
# PASS (10 testes) ok github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.015s
```

Testes: gates de anúncio por capability; gate chat-history (completo anuncia,
sem ContextOps não, typed-nil desanuncia mesmo após `WithConvExt`); dedupe
client-id (start/send reusam a entrega — driver chamado 1x, mesmo
`messageId`/task; falha não cacheia; expira em 24h via relógio injetado;
sem id sempre executa); decode estrito + projeção; builders/projectores de
delta; direct honest-400 verbatim + delegates via seam fake (201, âncora/limite,
boundary 400); projetor file-request-id (protocol>=10 + claim); picture
service completo (put/get/delete, troca de arquivo, 400/404/415) e unwired.

Nota: a primeira rodada do gate do orquestrador pegou 2 fails reais já
corrigidos na origem (gate typed-nil desanunciando; contagem do teste de
dedupe) — rodada final acima está verde. Durante a lane, arquivos de lanes
irmãs quebraram o build do pacote transitoriamente (`misc_admin_*`,
`email_imap_test.go`, `workflow_producers_portable.go`); não toquei neles.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane chat_history: `WithChatHistoryCapabilities` fecha as 6 capabilities
  (chat-history-v1, conversation-delta-item-type-v1, message-client-id-v1,
  direct-messages, channel-picture-v1, file-request-id-v1) com gate
  produtor+rota+teste. Novo: dedupe de `clientMessageId` no Router
  (singleflight+replay 24h sobre start/send/messages -> message-client-id-v1
  anuncia com o wrap) e service completo de channel-picture sobre o file
  store. Declarados sem anunciar (sem produtor hoje): delta (driver não emite
  conversation-delta), direct (sem store; paridade Bun headless),
  channel-picture (sem REF binário), file-request-id (sem campo no FileMeta).
  chat-history-v1 segue aguardando porta de sessão ACP real p/ ContextOps.

## Riscos/divergências

- Dedupe em memória (reinício perde as chaves) — paridade aproximada com a
  mailbox do Bun; janela 24h espelhada, teto 4096 com eviction FIFO.
- Wrapper usa o decode silent-drop existente (`decodeClientMessageID`), não o
  estrito do adapter Bun: id malformado ignora o dedupe em vez de 400.
- O wrap precisa rodar DEPOIS de `WithTurnDriver` (e dos wraps de welcome);
  se outro attach substituir os handlers depois, o dedupe sai do caminho.
- Picture: textos 404/415/400 são os do Bun (inclusive "Agent avatar not
  found." reusado p/ canal); sem rota binária o service ainda não é alcançável
  pelo app — anúncio travado de propósito.
- `ChatHistoryBuildConversationDelta` exige todos os campos do source
  (agent/thread/turn/message/createdAt); emissor futuro deve montá-los do
  snapshot como o `#send` do Bun.
