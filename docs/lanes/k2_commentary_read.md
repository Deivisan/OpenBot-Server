---
lane: k2_commentary_read
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: unknown
host: phone
updated: 2026-12-09T22:48:50-03:00
---

# K2 — servir linhas `commentary` (`:thought:`) na página de conversa

## Bug

O app renderiza o "pensamento" a partir de mensagens com `item_type='commentary'`
(`isTurnThought`: author `assistant` + `itemType==='commentary'` + texto —
fork `apps/mobile/src/features/workspace/model/turn-step-lines.ts:32`).
O Bun persiste o raciocínio como `item_type='commentary'`,
`message_id='<turnId>:thought:<n>'`, `author='assistant'`, `status='completed'`
(9.879 linhas na DB compartilhada). O host Go filtra esses rows em três pontos:

- `sqlstore.go:685` `threadRowsFilter` (usado por `ListMessages`/`ListMessagesFrom`);
- `conversation.go:53` `projectMessageRow` retorna nil para qualquer id com `:thought`;
- `conversation.go:23` `readVisibleFilter` (contagem de não-lidas) — **manter** (pensamento não é não-lido).

## Evidência do fork (Bun, read-only `~/Projetos/openbot-0850`)

- `src/backend/database/conversation-writer.ts:110-140`: o upsert grava
  `item_type = message.itemType ?? null` **e** `message_json = JSON.stringify(message)`
  — coluna e JSON carregam o mesmo `itemType`. Logo, ler `$.itemType` do JSON
  (como `projectMessageRow` já faz) é equivalente à coluna para rows do Bun.
- `src/backend/acp-client.ts:4400-4411` (`#completeThought`): item
  `{id: '<turnId>:thought:<n>', type:'agentMessage', phase:'commentary', text}`.
- `packages/contracts/src/ipc-conversation-messages.ts:379-389` (`isAgentAnswer`
  exclui `commentary`) e o app (`turn-thinking.ts`) exige `itemType==='commentary'`
  no wire para renderizar o bloco de pensamento → `projectMessageRow` precisa
  **propagar** `ItemType:"commentary"`, não só deixar passar.

## Plano

1. `sqlstore.go` — `threadRowsFilter`: excluir `:thought` **somente quando não-commentary**
   (coluna `item_type` OU `json_extract(message_json,'$.itemType')` = `'commentary'`).
2. `conversation.go` — `projectMessageRow`: parsear o JSON antes do corte de thought;
   cortar `:thought` só se `itemType != 'commentary'`; texto vazio continua nil;
   propagar `ItemType` para `commentary` (e manter `routine_quiet_answer`).
   `readVisibleFilter` **sem mudança** (já exclui commentary por ids `:thought` e por `item_type`).
3. `commentary_serve_test.go` (novo, hermético, fixture `sqlStoreFixture`):
   thread fresca com `<turnId>:thought:1` (commentary, texto) + `final_answer`;
   asserta `ListMessages` = 2 rows, `projectMessageRow` commentary com
   `ItemType=="commentary"` e texto, controle negativo (thought não-commentary
   continua excluído/nil) e `ReadState` sem contar commentary como não-lido.

## Consumidores internos conferidos (não devem quebrar)

- `turns/toolless_driver.go:564` `sideQuestionTranscript` já corta `:thought` por conta própria.
- `agent_events_final_snapshot.go:221` já exclui `commentary` da lista de latest.
- `feedback_projection.go`, `markers_final_sink.go`, `setting_link_marker.go`,
  `feedback_projection_store.go` têm guardas `:thought` próprios (rows `system`
  de feedback/markers/setting-link continuam invisíveis — testes existentes intactos).
- `uiblocks_ext.go` só lê rows com uiBlock no JSON; `feedback_outbound.go` usa
  `FeedbackCardIssueFromRow` (guarda própria).
- Herdam o novo comportamento (revisar no gate): páginas de conversa/sync
  (desejado), `SearchMessages`, `memory_review_job.go:523`, `attention_queue.go:425`,
  `daemon/notices.go:200` (`replyPreview` = row mais nova).

## Estado

- [x] Leitura: AGENTS.md, inventory, `conversation.go`, `sqlstore.go`, `sqlstore_test.go`,
      `store.go` (MessageRow/ConversationMessage), consumidores, fork Bun.
- [x] Edits + teste + `gofmt -w` (phone/write-only: **sem** `go build`/`go test` — coordenador compila;
      `gofmt -l` limpo nos 3 arquivos Go).

## Linhas exatas alteradas

### `go/internal/teamapi/sqlstore.go` (comentário 679–689, const na linha 690 pós-edit)

Antes:
```go
// threadRowsFilter is the raw row filter of the store listers:
// thought rows are internal and never listed. ...
const threadRowsFilter = "message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought'"
```
Depois:
```go
// threadRowsFilter is the raw row filter of the store listers:
// non-commentary thought rows are internal and never listed, but
// commentary thought rows (`<turnId>:thought:<n>` with item_type
// 'commentary', the Bun reasoning rows the app renders as the
// thinking block) ARE listed. Commentary is read from the item_type
// column or, when that is NULL, from the message JSON's itemType
// (the Bun writer stamps both with the same value). ...
const threadRowsFilter = "(message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' OR COALESCE(item_type, '') = 'commentary' OR COALESCE(json_extract(message_json, '$.itemType'), '') = 'commentary')"
```

### `go/internal/teamapi/conversation.go`

1. Comentário de visibilidade (linhas 17–19): "no thought rows" → "no non-commentary thought rows".
2. `projectMessageRow` (doc + corpo, linhas 48–71 pós-edit): o parse do `message_json`
   (`text`/`itemType`) subiu para antes do corte; o corte virou
   `if strings.Contains(row.MessageID, ":thought") && parsed.ItemType != "commentary" { return nil }`;
   o parse duplicado pós-switch foi removido. Texto vazio continua nil (regra "ou texto vazio").
3. Propagação de `ItemType` (linhas 125–131 pós-edit):
   `if parsed.ItemType == RoutExtRoutineQuietAnswerItemType || parsed.ItemType == "commentary"`.
4. **`readVisibleFilter` (linha 23) SEM mudança** — confirmado: já exclui commentary
   (`item_type != 'commentary'` + padrões `:thought`) e o teste novo asserta unread=1.

### `go/internal/teamapi/commentary_serve_test.go` (novo)

`TestCommentaryThoughtRowsServed`, hermético sobre `sqlStoreFixture` (t.TempDir, zero rede),
thread fresca `th-commentary` via `InsertMessage` do store:

- insere `turn-1:thought:1` (assistant/completed/`commentary`/texto) + `turn-1:assistant`
  (`final_answer`) + controle `turn-1:thought:2` (itemType vazio, texto);
- `ListMessages` retorna **exatamente 2** (commentary + final; controle fora) e
  `ListMessagesFrom` idem;
- `projectMessageRow(thought)` ≠ nil com `ItemType=="commentary"`, texto e autor certos;
  final projeta sem itemType;
- controles de projeção: thought não-commentary → nil; commentary com texto vazio → nil;
- `ReadState` unread = 1 (só a final; commentary não conta).

Comando para o coordenador (PC): `cd go && GOMAXPROCS=4 go test ./internal/teamapi/ -run TestCommentaryThoughtRowsServed -count=1 -v`
(esta lane é phone/write-only e **não** executou build/teste — `gofmt -w` apenas).

## Linhas do coordenador (revisar no gate — fora do meu escopo, nada editado)

1. `go/internal/daemon/notices.go:200` (`replyPreview`): lê a row mais nova via
   `ListMessages(...,1)` e aceita qualquer row assistant com texto. Antes, uma thread
   terminando só com commentary não tinha row visível; agora o preview pode ser o
   texto do pensamento. O Bun usa `latestTurnAnswer` (exclui commentary). Se o
   coordenador quiser paridade estrita, filtrar `itemType != 'commentary'` ali.
2. `go/internal/teamapi/memory_review_job.go:523` e `attention_queue.go:425`: o
   excerpt/contexto passa a incluir o texto do commentary (herda `projectMessageRow`).
   Provavelmente inofensivo, mas é mudança de comportamento além da página de conversa.
3. `SearchMessages` (`sqlstore.go:1249`): hits de busca agora incluem commentary
   (antes o projetor devolvia nil). Confirmar se o Bun exclui commentary da busca.
4. `readVisibleFilter` (mantido): um commentary hipotético com `item_type` NULL,
   id **sem** `:thought` e `itemType` só no JSON contaria como não-lido. Não ocorre
   nos dados do Bun (id `:thought:<n>` + coluna espelhada). Blindagem de 1 linha se quiser:
   `AND COALESCE(json_extract(message_json, '$.itemType'), '') != 'commentary'`.
5. Produtor Go: `turns.go:722-735` (thought sink → `ConversationDeltaSource` sem
   ItemType) e `conversation_delta_tracker.go:222` não carimbam `commentary` —
   rows de thought produzidas pelo host Go continuam excluídas (itemType vazio).
   Servir o pensamento do próprio Go é outra lane (turns), fora deste escopo.

## Riscos / divergências honestas

- O filtro SQL usa `json_extract(message_json, ...)` — mesma premissa já existente em
  `readVisibleFilter`/`SearchMessages` (JSON malformado quebraria essas queries também).
- `projectMessageRow` agora propaga `ItemType:"commentary"` para **toda** row commentary
  projetável (mesmo sem `:thought` no id) — é a semântica do app (`isTurnThought`),
  mas muda o wire de rows commentary com id normal (antes: itemType oculto, virava bolha).
- Nenhum teste existente do repo assumia "thought nunca listado" para commentary:
  os casos `:thought` existentes são rows `system` (feedback/markers/setting-link)
  com guardas próprias nos projetores — continuam nil. `fakeStore.visibleMessages`
  deriva de `projectMessageRow`, então o fake herda o comportamento novo sem edição.
- Capability: **nenhuma anunciada/alterada** nesta lane (sem rota nova; é leitura de
  rows existentes já servidas pelas páginas de conversa).

