---
lane: conv2
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da4938330ffc7v0JKKpxDUrvk4
updated: 2026-12-09T12:37:08-03:00
---

# Lane conv2 — conversation extensions (10 codecs)

Objetivo: fechar `chat-history-v1`, `conversation-delta-item-type-v1`,
`conversation-file-search-v1`, `message-client-id-v1`, `history-extent-v1`,
`prompt-detail-v1`, `prompt-multi-select-v1`, `user-answer-turn-v1`,
`context-compact-v1`, `context-reset-v1` com contrato exato do pin
`5221b9a222`, produtor real do store onde houver, seam ACP para
compact/reset, anúncio só com rota+produtor+teste.

## Marco: início
- Docs lidos: `docs/go-migration-prompt.md`, `docs/go-parity-inventory.md`
  §1/§1.1/§6 (conversations & messages linhas 191-202; misc linhas 494-546),
  `docs/bun-proposed-capabilities.md` (conversations linhas 104-109;
  misc linhas 119-145). Skills: golang-how-to, golang-testing,
  golang-error-handling, golang-context, golang-database.
- A seguir: codecs Bun + implementação server-headless + Go existente.

## Marco: mapa de contratos/produtores (pin 5221b9a222)
- Rotas Bun: `src/main/team-api/route-chat-history.ts`, `route-context-compact.ts`,
  `route-context-reset.ts`, `route-conversation-files.ts`; serviços em
  `src/backend/agent-service.ts` (clear/delete/compact ~5541-5885), busca em
  `database/conversation-queries.ts:635`, delete em `database/conversation-writer.ts:625`,
  canais em `channel-service.ts:395-496` + `channel-store.ts:691,810`.
- Side-projections sem rota: delta-item-type, history-extent, message-client-id,
  prompt-detail, prompt-multi-select, user-answer-turn (aplicadas no pipeline de
  encode do Bun por capability do peer).
- Go hoje: sem eventos `conversation-delta`; `turns.Event` carrega `answersUser`;
  `acp.PendingRequest` sem detail/multiSelect; `projectMessageRow` nao projeta
  `questionPrompt`; `pages.go` pageInfo sem extent; ACP sem metodo compact
  (so `ResetSession`) -> seam obrigatorio para compact/reset/reinstall de canal.
- Plano de anuncio: file-search (store), context-compact/reset (seam),
  chat-history (store+canais+seam), history-extent (store; wiring em
  pages/channels = linhas do coordenador). Demais 5 side-projections:
  produtores puros implementados, NAO anunciados (precedente attachment/
  memory-changes: aplicacao vive em arquivo compartilhado).

## Marco: arquivos escritos (gofmt ok; sem build/teste, por regra da lane)
- `go/internal/teamapi/conv_ext.go` (2253 linhas): `WithConvExt(store, deps)`,
  8 rotas POST, seam `ConvExtContextOps`, métodos `ConvExt*` em
  `*SQLStore`/`*ChannelStore`, produtores puros das 6 side-projections.
- `go/internal/teamapi/conv_ext_test.go` (1081 linhas): herméticos
  (SQLite em `t.TempDir()` via fixture existente, fakes, zero rede).

## Implementado vs adiado (evidência do pin)
Anunciadas (condicional ao wiring do coordenador abaixo):
- `conversation-file-search-v1` — rota + `SQLStore.ConvExtSearchConversationFiles`
  (conv_ext.go:1064) espelhando `conversation-queries.ts:635` (normalize,
  LIKE pre-filter + checagem in-Go, exclusões delivery/side-thread/hidden,
  cursor `{version:1,offset}` base64url, drop pós-paginação de metadata
  inválida). Codec: `conversation-file-search-v1.ts:17-55`.
- `history-extent-v1` — produtores `SQLStore.ConvExtHistoryExtent`
  (conv_ext.go:1158) e `ChannelStore.ConvExtOlderExtent`, espelhando
  `conversation-queries.ts:811` e `channel-store.ts:691`; validação/merge
  puros `ConvExtValidateHistoryExtent`/`ConvExtWithPageHistoryExtent`/
  `ConvExtWithChannelHistoryExtent` (conv_ext.go:1560+). Codec
  `history-extent-v1.ts:22-47`. A MERGE nos pageInfo é linha do coordenador.
- `context-compact-v1` / `context-reset-v1` — rotas
  `/v1/agent-context/compact`, `/compact-task`, `/clear`; sem seam =
  400 `unsupported` honesto (precedente turn_retry); com seam anunciam.
  Reset anexa o marker `context-reset` do store
  (`ConvExtAppendContextResetMarker`, Bun `agent-service.ts:5541`) e
  termina o contexto ACP via seam. Compact: busy-store 409 + seam
  (`agent-service.ts:5647,5672`; rotas `route-context-compact.ts:13`,
  `route-context-reset.ts:13`).
- `chat-history-v1` — 4 rotas (`route-chat-history.ts:18`): delete de
  agente (store, manage→admin/403, busy 409), clear/compact/delete de
  canal (`channel-service.ts:395-496`, `channel-store.ts:810`); anuncia
  só com store+canais+seam (precedente message-delete).

NÃO anunciadas (produtor puro pronto; aplicação em arquivo compartilhado):
- `conversation-delta-item-type-v1`: helpers exatos
  (`conversation-delta-item-type-v1.ts:13-35`); o driver Go não emite
  `conversation-delta` hoje (`turns.go` emite turn-started/chunk/completed).
- `message-client-id-v1`: `ConvExtDecodeMessageClientID` estrito do
  contrato (`message-client-id-v1.ts:6`); os sends já aceitam o campo
  via `decodeClientMessageID` silencioso — divergência documentada no código.
- `prompt-detail-v1`: `ConvExtAddPromptQuestionDetails`/
  `ConvExtWithPromptQuestionDetails` fiéis (`prompt-detail-v1.ts:70-81`,
  depth 12, limite 2000 UTF-16); `acp.PendingRequest` não carrega
  detail (pending_inputs.go:270) e `ConversationMessage` não projeta
  questionPrompt.
- `prompt-multi-select-v1`: família completa de helpers
  (`prompt-multi-select-v1.ts:28-138`); mesmo buraco de produtor acima.
- `user-answer-turn-v1`: decode/toCurrent/predicado fiéis
  (`user-answer-turn-v1.ts:13-36`, regra de broadcast
  team-api-server.ts:2395); falta o sink de eventos do daemon emitir.

## Coordinator wiring (linhas exatas)

1. **daemon** — âncora `go/internal/daemon/daemon.go`, depois de
   `d.router.WithConversationUnreadFrom(d.sqlStore)` (linha 369 na
   leitura; o arquivo está sendo editado por lanes irmãs, confira o
   snippet). Antes:
   ```go
   d.router.WithConversationUnreadFrom(d.sqlStore)
   d.router.WithThreadExtensions(d.sqlStore)
   ```
   Depois (seam ACP real quando o driver ganhar compact; sem ele,
   passe nil e compact/reset/chat-history ficam honestos):
   ```go
   d.router.WithConversationUnreadFrom(d.sqlStore)
   d.router.WithConvExt(d.sqlStore, teamapi.ConvExtDeps{
       Channels: channelStore,
       ContextOps: <adapter ACP: compact/reset de sessão por agente/thread>,
       OnChannelChanged: func(id string, rev int64) { d.emitChannelsChanged(id, rev) },
       OnAgentChanged: func(id string) { d.emitAgentsChanged() },
   })
   d.router.WithThreadExtensions(d.sqlStore)
   ```
   Nota: `emitAgentsChanged` é o nome a conferir no daemon (outras
   lanes usam hooks equivalentes); sem o hook, omita o campo.
2. **pages.go pageInfo** — âncora linha 242:
   `"pageInfo": map[string]any{"hasOlder": hasOlder, "olderCursor": olderCursor},`
   Em `pageResult`, antes do return, computar a extent da primeira
   linha projetada e somar ao mapa (olderCount só quando >0, oldestAt
   quando presente — espelho de `conversation-queries.ts:519-520`):
   ```go
   pageInfo := map[string]any{"hasOlder": hasOlder, "olderCursor": olderCursor}
   if len(items) > 0 {
       if seam, ok := store.(convExtStore); ok { // mesmo pacote, já existe
           extent, err := seam.ConvExtHistoryExtent(ctx, threadID, &items[0].key)
           if err != nil { return Result{}, err }
           if extent.OlderCount > 0 { pageInfo["olderCount"] = extent.OlderCount }
           if extent.OldestAt != nil { pageInfo["oldestAt"] = *extent.OldestAt }
       }
   }
   ```
   e usar `"pageInfo": pageInfo` no return final.
3. **channels.go read** — âncora linha 329 (`"olderCursor": olderCursor,`
   no handler `readChannel`): quando `page.OlderCursor != nil` e o peer
   anuncia `history-extent-v1`, somar ao body
   `cs.ConvExtOlderExtent(ctx, channelID, *page.OlderCursor)` como
   `olderCount` (>0) e `oldestAt` — espelho de `route-channels.ts:211`.
   channel read fora do gate: Bun só anexa com a capability; sem ela,
   nada muda.
4. **hidden.go** (opcional, paridade): somar `"/v1/agent-context/"`,
   `"/v1/agent-history/"` aos prefixos de `bodyAgentIDChecked`
   (os handlers já checam `req.HiddenAgents`, então é só defesa extra).
5. **helper de extent para o item 2** (pode ir em conv_ext.go numa
   revisão do orquestrador, ou inline em pages.go): chamar a seam
   `ConvExtHistoryExtent(ctx, threadID, &key)` quando o store a
   implementa (*SQLStore sim) e montar
   `{"olderCount": n}` se n>0 e `{"oldestAt": s}` se presente.
6. **Side-projections adiadas** — condições de ativação (anunciar só
   depois): delta-item-type quando `turns` emitir conversation-delta
   com itemType de origem; prompt-detail/multi-select quando
   `ConversationMessage` projetar questionPrompt e o ACP carregar
   detail/multiSelect; user-answer-turn quando o sink do daemon
   traduzir turn-completed answersUser para peers capazes; então um
   `setAnnouncedLocked` por capability no merge correspondente.

## Testes escritos (não executados)
- `TestConvExtFileSearch`: paginação com cursor, drop pós-slice de
  metadata inválida, exclusões (queued/registry), normalização,
  limites UTF-16 (query 255 com emoji), cursor inválido → 500.
- `TestConvExtFileSearchHiddenExclusion`: store e rota com hidden.
- `TestConvExtContextSeamGating`: sem seam 400+não anuncia; com seam
  marker único no 2º clear, compact agent/task, busy 409, recusa 409.
- `TestConvExtChatHistoryAgentDelete`: 403 membro, delete admin
  (mensagens/pins/anexos somem, revision +1, log de deletados),
  busy 409, 404/400.
- `TestConvExtChatHistoryChannels` (+Unwired): clear marker+summary,
  compact via seam, arquivado 409, delete admin tombstoneia e apaga
  thread do membro, 403 membro; sem canal/sem seam = 400 honesto.
- `TestConvExtHistoryExtentStore`: contagens/oldestAt agente e canal.
- `TestConvExtPureProjections`: delta, extent, client-id, prompt
  detail (message+prompt, botId), multi-select (4 superfícies),
  user-answer-turn.
- `TestConvExtAnnouncementMatrix`: 4 combinações de wiring +
  idempotência do segundo attach + `Validate()`.

## Rascunho para docs/go-migration-prompt.md (Progresso)
### 2026-12-09 — Lane conv2: conversation extensions (10 codecs)
- `conv_ext.go`: `WithConvExt` com as 8 rotas
  (chat-history ×4, context-compact ×2, context-reset, file-search) —
  anúncio condicional: file-search + history-extent com o store;
  compact/reset só com o seam `ConvExtContextOps` (ACP sem método
  compact hoje; sem seam = 400 honesto); chat-history só com
  store+canais+seam. Métodos `ConvExt*` em SQLStore/ChannelStore
  (delete de histórico, marker de reset, busca de anexos, extent,
  clear/delete de canal) espelham o Bun do pin 5221b9a222.
- Side-projections puras implementadas e testadas, não anunciadas:
  delta-item-type, message-client-id, prompt-detail,
  prompt-multi-select, user-answer-turn (produtores/encode point em
  arquivos compartilhados; condições no relatório da lane).
- Testes herméticos em `conv_ext_test.go` (não executados nesta lane;
  orquestrador roda vet/test). Wiring: daemon + extent em
  pages/channels (linhas exatas em docs/lanes/conv2.md).

## Riscos/divergências honestas
- File-search: a query espelha o Bun sobre `projection_attachments`;
  o caminho Go de turno (`InsertMessageWithAttachments`) ainda não
  escreve essa tabela — anexos de mensagens escritas só pelo Go não
  aparecem (linhas Bun-written aparecem). Follow-up do orquestrador:
  espelhar o writer de anexos no insert de turno.
- Extent de página: sem as exclusões de marker do Bun (routine/
  hosted-site/setting-link), mesma divergência já registrada em
  conversation_unread.go.
- Busy de contexto/canal: cobre active turn + fila espelhada +
  tasks running; holds de compaction/mailbox fora do espelho ficam
  com a recusa do seam (409), não com pré-checagem local.
- Compact-task não checa task fechada (Bun `requireOpen` lançaria
  500); o seam recebe agent/task/thread e pode recusar.
- Clear de canal grava o marker antes dos ends via seam (ordem Bun);
  falha do seam no meio deixa o marker persistido.
- Marker de reset de agente gravado via `InsertMessage` não carrega
  `source:"system"` no JSON (Bun carrega); a checagem aceita ausência.
- Nenhum arquivo compartilhado foi editado; nenhum build/teste/commit
  foi rodado (regra da lane). `gofmt -w` aplicado nos dois arquivos.
