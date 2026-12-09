---
lane: feedback_projection
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da4e83fb1ffbEByPDT0NZuJyDU
updated: 2026-12-09T10:59:07-03:00
---

# Lane feedback_projection — relatório durável

## Início (2026-12-09T10:57-03:00)
- Objetivo: fechar metade exibição/reescrita dos cards de feedback. Produtor já existe (`go/internal/turns/feedback_outbound.go` espera seam `RewriteFeedbackCard`); Bun headless não tem sender — não inventar produtor.
- Arquivos novos previstos (mesmo pacote `teamapi`, prefixo `feedback_projection`):
  - `go/internal/teamapi/feedback_projection.go` — projeção author `system` + itemType `feedback-sent:<n>`/`feedback-withdrawn:<n>` → `ConversationMessage` (texto do card, sem issue cru).
  - `go/internal/teamapi/feedback_projection_store.go` — `(*SQLStore).RewriteFeedbackCard(ctx, threadID, messageID, itemType, text) error` transacional/atômico, validação, no-op honesto row ausente, idempotente.
  - `go/internal/teamapi/feedback_projection_test.go` (+ possivelmente `_store_test.go`) — testes herméticos temp DB.
- Não editar compartilhados: `conversation.go`, `sqlstore.go`, `daemon.go` (e demais). Fiação via linhas exatas do coordenador neste relatório.
- Skills carregadas: golang-how-to (orquestrador), golang-database, golang-testing, golang-context, golang-safety.
- Announce capability: NÃO planejado (sem rota nova; projeção interna de conversa já existente). A confirmar após leitura.

## Leituras concluídas (marco 11:05)
- Go `teamapi/feedback_outbound.go`: `ParseFeedbackCardIssue(author,status,itemType)` exige system/completed, prefixo feedback-sent:/feedback-withdrawn:, tail `^[1-9][0-9]{0,15}$` safe-int; `FeedbackCardIssueFromRow` lê itemType/text do JSON; textos `Sent to the OpenBot team: ` / `Removed from GitHub: `. Desvio documentado lá: JSON Go não tem `source`; parser chaveia author+status+itemType.
- Go `turns/feedback_outbound.go:90,222`: seam esperado `RewriteFeedbackCard(ctx, threadID, messageID, itemType, text string) error`; produtor só reescreve cards sent do mesmo número para withdrawn (dedup por id). `daemon.go:490` já faz `turns.NewFeedbackCardProducer(d.sqlStore)` → implementar o método em `*SQLStore` fecha o seam sem fiação no daemon.
- Go `teamapi/conversation.go:52-103` `projectMessageRow`: hoje switch author user/assistant/agent, resto nil; default status completed, texto truncado 50k runes, createdAt epoch se vazio/truncado 160, turnId só se `validIdentifier`. `ConversationMessage` (store.go:261) NÃO tem campos itemType/source/url — projeção não expõe issue cru.
- Go `teamapi/sqlstore.go:432-483` `InsertMessageWithAttachments`: JSON `id,turnId,author,text,createdAt,status,itemType,reactions,reaction` (+attachments), coluna `item_type` (NULL se vazio). Transações existentes usam `s.db.SQL.BeginTx` + `json_set` (CreateTask/repoint) — precedente para o rewrite.
- Bun fork (read-only): `packages/contracts/src/feedback.ts:540-552` `feedbackSentIssue` (author+source system, completed, prefixos, tail); `src/renderer/src/app-message-projection.ts:467-475` card `feedback-sent` no renderer (título = texto sem prefixo sent/withdrawn); `src/backend/agent/feedback-withdrawal.ts:95-127` `#markWithdrawn` reescreve só não-retirados do mesmo número via `persistConversationChanges(eventType feedback.withdrawn)`. Headless Bun não liga sender/produtor (conforme feedback_outbound.go) — nenhum produtor inventado aqui.
- Decisões: helper `projectFeedbackCardRow(row)` espelha regras de visibilidade de `projectMessageRow`; `RewriteFeedbackCard` em transação (SELECT card → UPDATE item_type + `json_set $.itemType/$.text`), valida ids via `validIdentifier`, itemType via `ParseFeedbackCardIssue`, texto não-vazio, mesmo número do card, sem bump de revisão (fora do escopo da row; Bun bumpa via persist — registrado como risco/coordenador).
- Capability: NÃO anunciada (sem rota nova; projeção interna).

## Marcos
- [x] Início / relatório criado
- [x] Leituras concluídas
- [x] feedback_projection.go criado (`projectFeedbackCardRow`, espelha visibilidade de `projectMessageRow`, sem expor issue)
- [x] feedback_projection_store.go criado (`(*SQLStore).RewriteFeedbackCard`)
- [x] Testes criados + gofmt (4 arquivos, `gofmt -l` limpo; nada compilado/testado — regra da lane)
- [x] Relatório final (abaixo: linhas do coordenador, riscos, rascunho Progresso)

## Relatório final (2026-12-09T10:59-03:00)

### 1. Arquivos criados
- `go/internal/teamapi/feedback_projection.go` (83 linhas) — `projectFeedbackCardRow(row MessageRow) *ConversationMessage`: projeta somente rows system/completed com itemType `feedback-sent:<n>`/`feedback-withdrawn:<n>` (via `FeedbackCardIssueFromRow`), texto exato do card (truncado em 50k runes como `projectMessageRow`), author `system`/status `completed`, epoch se createdAt vazio, turnId só se `validIdentifier`; não expõe número/URL/itemType no wire (`ConversationMessage` não tem esses campos) e não projeta subagents.
- `go/internal/teamapi/feedback_projection_store.go` (131 linhas) — `(*SQLStore).RewriteFeedbackCard(ctx, threadID, messageID, itemType, text) error` com asserção compile-time `feedbackProjectionRewriterSeam` idêntica à interface que `turns` asserta: transação única (SELECT do card + UPDATE `item_type` + `json_set(message_json,'$.itemType',?,'$.text',?)`), preserva o resto do JSON; valida ids (`validIdentifier`, sem `:thought`), itemType parseável como card e texto não-vazio; exige card do mesmo número (paridade `#markWithdrawn`); row ausente/tabela ausente = no-op nil; idempotente.
- `go/internal/teamapi/feedback_projection_test.go` (136 linhas) — projeção pura.
- `go/internal/teamapi/feedback_projection_store_test.go` (193 linhas) — rewrite contra SQLite temp via `sqlStoreFixture` existente (reusada, sem redefinir schema).
- `docs/lanes/feedback_projection.md` — este relatório.

### 2. Implementado vs adiado/bloqueado
Implementado: metade exibição (helper pronto para o switch) e metade reescrita (seam fechado no `*SQLStore`; como `daemon.go:490` já constrói `turns.NewFeedbackCardProducer(d.sqlStore)`, o `WithdrawFeedbackCards` deixa de responder `ErrFeedbackCardRewriteUnavailable` quando há cards — sem tocar daemon/turns).
Adiado/bloqueado (honesto): (a) visibilidade ao phone depende da linha do coordenador abaixo — até lá helper só é exercido por teste; (b) nenhum produtor novo: Bun headless não liga sender (`feedback_outbound.go` documenta), Electron é quem posta — nada inventado; (c) bump de revisão/publicação no rewrite (Bun `persistConversationChanges`) fora do escopo do seam de row descrito em `turns/feedback_outbound.go` — hook do produtor já existe no daemon, decisão de revisão fica com o coordenador; (d) campos wire `source`/`itemType` no `ConversationMessage`: não existem no shape Go e adicioná-los é mudança em `store.go` (compartilhado) — não feito; o phone recebe author `system` + texto, sem a identidade do issue.

### 3. Linhas do coordenador (exatas)
Única fiação necessária — `go/internal/teamapi/conversation.go`, `projectMessageRow`, linhas atuais 56-61:
```go
	author := row.Author
	switch author {
	case "user", "assistant", "agent":
	default:
		return nil
	}
```
substituir por:
```go
	author := row.Author
	switch author {
	case "user", "assistant", "agent":
	case "system":
		return projectFeedbackCardRow(row)
	default:
		return nil
	}
```
(+2 linhas; o helper re-checa id/thought, sem efeito colateral.) Opcional, não funcional: atualizar o doc de `ConversationMessage` em `store.go:256-260` ("authors outside user/assistant/agent are never projected") e a nota de desvio em `feedback_outbound.go:40-48`.
Nenhuma linha em `daemon.go`/`sqlstore.go`/`turns` (seam já ligado em `daemon.go:490`; asserção compile-time no arquivo novo trava drift).

### 4. Testes escritos (NÃO executados — compilação é do orquestrador)
- `TestProjectFeedbackCardRow` (3 subcasos table-driven): sent `feedback-sent:42` → texto exato `Sent to the OpenBot team: Crash on open`, author system/completed, turnId preservado; withdrawn `feedback-withdrawn:7` → texto exato `Removed from GitHub: ...`; createdAt vazio→epoch e turnId inválido→ausente. Em todos: JSON marshaled sem `itemType`/`feedback-sent`/`feedback-withdrawn`/`github.com`/`"url"` (sem issue cru) e sem subagents.
- `TestProjectFeedbackCardRowIgnoresNonFeedback` (14 subcasos): system não-feedback, author user/assistant com itemType feedback, status streaming/failed, issue 0/`042`/cauda vazia, texto vazio, thought row, id vazio, JSON quebrado/ausente, welcome marker → todos nil.
- `TestSQLStoreRewriteFeedbackCard` (temp DB): seed card sent:42 com chaves extras (`custom.n=7`, reação) → rewrite withdrawn troca coluna `item_type` e `$.itemType`/`$.text` preservando resto do JSON; row reparseia como withdrawn:42 e projeta o texto withdrawn; 2ª chamada idêntica deixa a row byte-idêntica; row/th inexistentente = nil sem criar nada e sem mudar a contagem.
- `TestSQLStoreRewriteFeedbackCardValidation` (10 subcasos + nil store): thread/mensagem vazios ou com espaço, thought, itemType inválido, texto vazio, rewrite cross-issue (42→7) e alvo não-card (m1 user) → erro e rows intactas; `(*SQLStore)(nil)` recusa sem panic.
Cobertura pedida: projeção sent/withdrawn, texto exato, não-feedback ignorada, rewrite preservando JSON, ausente no-op, idempotência. Zero rede/userData real (só `t.TempDir()` via fixture).

### 5. Rascunho para `docs/go-migration-prompt.md` (Progresso)
> Feedback cards — display/rewrite half closed (`feedback_projection` lane): `projectFeedbackCardRow` projects stored system cards (`feedback-sent:<n>`/`feedback-withdrawn:<n>`, exact Bun card text, no raw issue on the wire) behind a 2-line coordinator switch in `projectMessageRow`; `(*SQLStore).RewriteFeedbackCard` implements the turns producer's rewrite seam transactionally (`item_type` column + `json_set` on `message_json`, same-issue guard, missing row = honest no-op, idempotent), so `WithdrawFeedbackCards` over the real store no longer answers `ErrFeedbackCardRewriteUnavailable`. No producer invented (Bun headless wires no sender) and no capability announced. Hermetic tests cover sent/withdrawn projection, exact texts, non-card rejection, JSON preservation, absent-row no-op and validation. Pending coordinator: the `projectMessageRow` switch line; card visibility on the phone follows from it.

### 6. Riscos/divergências honestas
- Divergência Bun conhecida e herdada (documentada em `feedback_outbound.go`): Bun exige `source=="system"` no wire; o Go não tem `source` nem `itemType` no `ConversationMessage`, então o app que espelhe `feedbackSentIssue` sobre o wire Go não reconhecerá o card como `feedback-sent` tipado — verá author `system` + texto. Se paridade tipada for exigida, o coordenador precisa adicionar `source`/`itemType` ao shape (mudança em `store.go`, fora desta lane) e popular na projeção.
- Efeito colateral do switch: TODOS os chamadores de `projectMessageRow` (conversation, pages, search, pins, sync, attention, unread-helper) passam a ver cards. É a paridade com o snapshot Bun, mas `readVisibleFilter` SQL (assistant/agent) continua excluindo cards das contagens de não-lidos — comportamento misto a validar no device.
- Rewrite mais estrito que um UPDATE genérico de propósito (mesmo número, card atual, texto não-vazio, ids válidos): chamador futuro que queira outro uso do seam deve esperar erro, não no-op — exceto row ausente, que é no-op nil (o produtor conta rewrites pela lista que coletou; row deletada entre lista e rewrite continua contada pelo produtor — semântica pré-existente de `turns`, não alterada aqui).
- Sem bump de `last_event_sequence`: snapshots/revisão da thread não avançam no rewrite; se o phone deduplicar por revisão, o card withdrawn pode atrasar até o próximo evento — decisão registrada para o coordenador (hook de publicação já existe no daemon).
- Não compilado nem testado por regra da lane: riscos residuais de compilação são de aridade/constante (ex.: `AgentWelcomeItemType`, `sqlStoreFixture`, `rowString` reusados sem alteração) — a asserção `feedbackProjectionRewriterSeam` foi desenhada para pegar drift de assinatura no build do orquestrador.
- Capability NÃO anunciada: sem rota nova e sem produtor headless novo; a projeção é interna a rotas já anunciadas. Nada de `feedback-*` adicionado a manifest/registry.
