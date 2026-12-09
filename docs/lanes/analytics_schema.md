---
lane: analytics_schema
status: in_progress
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3d36d67ffdkq7JXJOAZ2j5ul
host: pc
updated: 2026-12-09T18:59:25Z
---

# Lane analytics_schema — migrações Bun 8..15 contínuas em DB criado pelo Go

## Início (2026-12-09T18:59:25Z)

- Host: PC (16 cores, Ryzen 7 5700G, `deivihome`, worktree PC
  `~/Projetos/OpenBot-Server-worktrees/go`, branch `go`). Nota: o
  detector `test -d /sys/class/thermal` dá falso-positivo em PC x86
  (existem `cooling_device*`); o brief declara PC e o caminho é o do
  PC — build/test focados liberados (`GOMAXPROCS=4`).
- Objetivo: fechar `agent-analytics`/`host-analytics` em DB criado
  pelo Go garantindo o **schema real** (migrações Bun 8..15 com
  continuidade em `schema_migrations`) em vez de só tabelas + gate
  v15 da lane `host_analytics` (que criou as tabelas v15/16/58 com
  `IF NOT EXISTS` mas **nunca** insere linhas — ver
  `docs/lanes/host_analytics.md` e header de
  `go/internal/teamapi/host_analytics_schema.go`: inserir só a linha
  15 quebraria o Bun, que valida continuidade 8..N).
- Entregáveis: aplicador idempotente 8..15 (DDL real copiada do pin,
  `schema_migrations` contínuo) para DB baseline v8; testes
  herméticos provando linha v15 + tabelas + writer; attach/ensure
  que substitui a criação parcial atual. Só arquivos novos com
  prefixo `analytics_schema_` em `go/internal/store/` ou
  `go/internal/teamapi/`. Não editar `host_analytics_schema.go`,
  `store.go`, `daemon*.go`, `go.mod`, `bun/`, `rust/`.
- A ler: `AGENTS.md` (já no contexto), `docs/go-parity-inventory.md`
  (seção analytics), relatório `host_analytics.md` (lido — desenho
  acima), Bun `openbot-database-schema.ts:115-134` + migrations
  0008..0015 no fork pin `5221b9a22217` (HEAD conferido), Go
  `host_analytics_schema.go` (lido) + `internal/store/*.go` +
  reader/writer analytics existentes.

### Recon concluído — desenho (2026-12-09T19:10:00Z)

- Bun pin `5221b9a22217` lido na íntegra:
  `openbot-database-schema.ts` (BASELINE=8; `validateAppliedVersions`
  exige continuidade 8..newest; cada migração roda em transação com o
  marker `schema_migrations` + `foreign_key_check` antes/depois;
  `disableForeignKeys` em v8/v13; `vacuumAfterCommit` v8/v13),
  `0008-baseline.ts` (DDL v8 congelada IF NOT EXISTS + INSERTs de
  baselines/reads + `compactConversationHistory`/`compactMailboxHistory`/
  grok/reactions), `0009`=`0010`=`0011`=`0014` (UPDATE provider_sessions
  → inactive), `0012` (rebuild reactions p/ `actor_agent_id`,
  `'bot'→'agent'`), `0013` (rewrite de ids `bot-<uuid>`→`agent-<uuid>`
  com máscara de `avatarSeed`, roots de workspace e batch de 16 — sem
  DDL, só dados), `0015` (DDL analytics IF NOT EXISTS).
- Go: `host_analytics_schema.go` cria só tabelas v15/16/58 + gate
  estrito (linha v15 + tabelas) mas **nunca** carimba versões — DB novo
  do Go nunca anuncia e as rotas dão 500; writer
  (`agent_events_final_analytics_writer.go`) é no-op sem tabelas e o
  guard de mensagens exige `created_at >= applied_at(v15)`. Reader
  tolera `agent_usage_skill_loads` ausente (v58, fora do escopo 8..15).
  Daemon atual: `daemon.go:942` chama `WithHostAnalytics` (após
  `agentEventsWiring.Attach` em :939).

### Desenho entregue (arquivos novos, prefixo `analytics_schema_`)

1. `go/internal/store/analytics_schema_migrations.go` — aplicador:
   lê versões aplicadas (cria `schema_migrations` vazio do DDL v8 se
   ausente), valida continuidade 8..min(newest,15) como o Bun
   (gap ⇒ erro e nada aplicado), roda cada migração pendente em
   transação própria com marker no mesmo `appliedAt` do run, FK
   check antes/depois (delta ⇒ rollback), `PRAGMA foreign_keys`
   OFF/ON fora da tx nas v8/v13 (conexão pinada via `sql.Conn`).
   `(*DB).ApplyAnalyticsSchema(ctx) ([]int, error)` aplica até a v15.
2. `go/internal/store/analytics_schema_baseline.go` — v8 fiel:
   `BASELINE_V8_SCHEMA_SQL` literal (25 tabelas), os 3 INSERTs de
   baselines/reads, compactação de conversa/mailbox (porte de
   `compactConversationHistory`/`compactMailboxHistory`/
   `deleteOrphanReceipts`) e rebuilds condicionais grok/reactions.
3. `go/internal/store/analytics_schema_agentids.go` — v13 fiel:
   renames `bot-<uuid>`→`agent-<uuid>` com skip de colisão/contido,
   máscara/restauração de `avatarSeed`, roots `OpenBot/Bots`→`Agents`
   (POSIX+Windows+JSON-escaped), substituição em batch de 16 sobre
   todas as colunas TEXT exceto o texto livre de memórias.
4. `go/internal/teamapi/analytics_schema_attach.go` —
   `(*SQLStore).AnalyticsSchemaApply` + gate de continuidade 8..15 e
   `(*Router).WithAnalyticsSchema`: aplica 8..15 (substitui o ensure
   parcial), delega rotas/defs ao `WithAnalyticsExt` e reaplica o
   gate estrito (continuidade + tabelas) como última palavra.
   `WithHostAnalytics` fica intocado como fallback legado.
5. Testes herméticos em `store` e `teamapi` (TempDir): DB vazio →
   8..15 contínuo + tabelas + idempotência; a partir de v8/v12
   semeado (sessão active→inactive, reaction v12, rename v13 com
   seed preservado); gap (v15 solitária) recusado; >15 intocado;
   compact v8 (orphan receipts/mailbox); attach em fixture Go →
   anuncia as duas e round-trip writer→reader com
   `collectionStartedAt` = carimbo real da v15.

Divergências deliberadas (documentadas no header do código):
VACUUM pós-commit do Bun omitido (sem efeito de schema); ordem de
chaves do JSON compactado do v8 sai ordenada do marshal Go (JSON é
não-ordenado p/ os leitores); migrações >15 (índices v16, skill_loads
v58) continuam do Bun a partir da v15 contínua.

### Marco: código criado (2026-12-09T19:25:00Z)

- `go/internal/store/analytics_schema_migrations.go` — aplicador:
  registry 8..15 validado, histórico lido/validado (gap ⇒
  `ErrAnalyticsSchemaHistoryGap`), uma tx por migração com marker,
  FK antes/depois, FK OFF fora da tx (v8/v13), v9–11/14, v12 e v15
  literais.
- `go/internal/store/analytics_schema_baseline.go` — v8 literal
  (DDL completa) + backfills + compactação + rebuilds grok/reactions.
- `go/internal/store/analytics_schema_agentids.go` — v13 literal
  (renames, máscara de seed, roots, batch 16, texto de memória
  preservado).
- `go/internal/teamapi/analytics_schema_attach.go` —
  `AnalyticsSchemaApply` + gate `AnalyticsSchemaContinuousV15` +
  `WithAnalyticsSchema` (aplica → delega `WithAnalyticsExt` →
  gate estrito por último; fallback legado sem o seam).

Seguinte: testes herméticos + gofmt/build/vet/test focados.
