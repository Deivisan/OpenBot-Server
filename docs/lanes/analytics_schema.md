---
lane: analytics_schema
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3d36d67ffdkq7JXJOAZ2j5ul
host: pc
updated: 2026-12-09T19:04:38Z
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

### Recon concluído — desenho (2026-12-09)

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

### Marco: código criado (2026-12-09)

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

### Marco final: testes executados + fiação (2026-12-09T19:04:38Z)

Arquivos criados (6 Go + este relatório):

- `go/internal/store/analytics_schema_migrations.go` (~560 linhas) —
  aplicador 8..15: registry validado, leitura/validação de histórico
  (gap ⇒ `ErrAnalyticsSchemaHistoryGap`), 1 tx por migração com
  marker no mesmo `appliedAt`, FK check antes/depois (delta ⇒
  rollback), `foreign_keys` OFF/ON fora da tx, v9–11/14, v12, v15.
- `go/internal/store/analytics_schema_baseline.go` (~690 linhas) —
  v8 literal completo + backfills + compactação + rebuilds.
- `go/internal/store/analytics_schema_agentids.go` (~380 linhas) —
  v13 literal completo.
- `go/internal/teamapi/analytics_schema_attach.go` (~170 linhas) —
  `AnalyticsSchemaApply`, gate `AnalyticsSchemaContinuousV15`,
  `WithAnalyticsSchema`.
- `go/internal/store/analytics_schema_migrations_test.go` — 7 testes.
- `go/internal/teamapi/analytics_schema_attach_test.go` — 3 testes.

Testes executados no PC (estado final, após os ajustes de read-only):

```
gofmt -l <6 arquivos>                        # vazio
GOMAXPROCS=4 go build ./internal/store/ ./internal/teamapi/   # BUILD_OK
GOMAXPROCS=4 go vet   ./internal/store/ ./internal/teamapi/   # limpo
GOMAXPROCS=4 go test  ./internal/store/  -run TestAnalyticsSchema -count=1 -v
# 7/7 PASS (FreshEmptyDB, FromBaselineV8Staged, V13GeneratedAgentIDs,
#  BaselineV8Compaction, GapHistoryRefused, ReadOnlyAlreadyMigratedNoOp,
#  BeyondV15Untouched)
GOMAXPROCS=4 go test  ./internal/teamapi/ -run 'TestAnalyticsSchema|TestHostAnalytics|TestAnalyticsExt' -count=1 -v
# todos PASS (3 novos + legado host_analytics 4 + analytics_ext 6)
GOMAXPROCS=4 go test  ./internal/store/ ./internal/teamapi/ -count=1
ok  github.com/Deivisan/OpenBot-Server/go/internal/store   0.067s
ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi  5.029s
```

Sem `go test ./...`, sem commit/push, sem editar arquivos
compartilhados (a árvore tem mudanças de lanes paralelas alheias —
`git status` confere; nada disso é desta lane).

### Anunciadas × não anunciadas

| Capability | Estado | Motivo |
|---|---|---|
| `agent-analytics` | anunciada **pelo novo attach** quando aplicado 8..15 contínuo (`WithAnalyticsSchema`) — **só após a linha do coordenador** | reader real + writer real + schema real carimbado pelo Go + round-trip testado |
| `host-analytics` | idem | idem |
| `agent-activity`, `agent-runtime-snapshots`, `agent-duplication`, `agent-profile-generation` | **não** anunciadas (defs via delegação a `WithAnalyticsExt`) | sem produtor — inalterado, fora do escopo |

No estado atual da árvore o daemon ainda chama o attach antigo
(`WithHostAnalytics`), então o dump não muda até o coordenador
trocar a linha 1 abaixo. Depois da troca, o dump do gate `--full`
(userData temporário novo) deve passar a incluir as duas (+2 sobre
os 249 do inventário wave7) — o coordenador confirma no gate.

### Linhas do coordenador (exatas)

Âncora conferida em 2026-12-09T19:04Z (a árvore está sendo editada
por lanes paralelas; conferir o snippet, não só o número):

1. `go/internal/daemon/daemon.go:952` — trocar o attach parcial
   pelo aplicador real, **mantendo a posição** (depois de
   `agentEventsWiring.Attach` em :946 e de
   `agentEventsApplyWiring.Attach` em :949, para o gate estrito ser
   a última palavra sobre as duas capabilities):

   Antes:
   ```go
	if announced := d.router.WithHostAnalytics(d.sqlStore); len(announced) > 0 {
		d.logf("daemon: analytics capabilities announced: %v", announced)
	}
   ```

   Depois:
   ```go
	if announced := d.router.WithAnalyticsSchema(d.sqlStore); len(announced) > 0 {
		d.logf("daemon: analytics capabilities announced: %v", announced)
	}
   ```

   (Atualizar também o comentário em :943-945: “lane
   analytics_schema: aplica as migrações Bun 8..15 contínuas no DB;
   anuncia só com histórico contínuo + tabelas”.)
2. Nada mais é obrigatório. `WithHostAnalytics`/
   `HostAnalyticsEnsureSchema` (`host_analytics_schema.go`) viram
   legado/fallback — não remover nesta fiação (testes da lane
   `host_analytics` e o fallback do novo attach os usam); limpeza
   é mudança separada do coordenador, se quiser.

### Rascunho para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Analytics schema 8..15 no DB criado pelo Go (lane `analytics_schema`)
>
> `go/internal/store/analytics_schema_migrations.go` (+ baseline v8 e
> rewrite v13 literais do pin `5221b9a`): aplicador idempotente das
> migrações Bun 8..15 — DDL real, dados (compactação v8, refresh de
> sessões, rebuild de reactions v12, rewrite `bot-`→`agent-` v13) e
> `schema_migrations` contínuo carimbado em tx por migração, com a
> mesma validação de continuidade/FK do runner Bun. Fecha o buraco
> da lane `host_analytics`: em DB nascido no Go as tabelas
> `agent_usage_*` passam a existir **com** a linha v15 de proveniência
> real (não mais só tabelas + 500 honesto), e o Bun valida o arquivo
> e continua da v16. `WithAnalyticsSchema` (teamapi) aplica →
> delega rotas ao `WithAnalyticsExt` → gate estrito de continuidade
> 8..15 por último, anunciando `agent-analytics`/`host-analytics`.
> Testes herméticos: DB vazio (8..15 + tabelas + idempotência + stamps
> iguais), estágios v8/v12 semeados, rename v13 com `avatarSeed`
> preservado, compactação v8, gap recusado, read-only no-op, >15
> intocado, round-trip writer→reader sem marker de fixture.
> Suítes `store`+`teamapi` verdes no PC. Wiring: 1 linha no
> `daemon.go` (:952, manter após os attaches de agent-events).

### Riscos / divergências honestas

1. **Aceitação cruzada pelo Bun não executada**: o fork pinado não
   tem `node_modules` e esta lane não baixa dependência. A prova é
   estrutural — shapes de tabela/checks idênticos aos do pin até a
   v15, histórico 8..15 contínuo com versões inteiras (o exato
   predicado de `validateAppliedVersions`), FK limpa nas fixtures.
   O gate completo/smoke do coordenador deve abrir uma vez, com o
   Bun, um DB migrado pelo Go até a v15.
2. **VACUUM pós-commit (v8/v13) omitido** — sem efeito de schema; o
   Bun só reusa espaço pós-compactação e trata falha como warning.
3. **Compactação v8**: chaves do JSON reconstruído saem ordenadas
   do marshal Go (o pin preserva a ordem de inserção) — sem efeito
   semântico p/ leitores que parseiam JSON.
4. **>15 continua do Bun**: índices v16 ausentes em DB só-Go (perf);
   `agent_usage_skill_loads` (v58) só existe após o Bun migrar —
   writer de skill-loads é no-op até lá e o reader já tolera a
   ausência (guard `tableExists`). Nada fabricado além da v15.
5. **Histórico com gap é recusado** (paridade do Bun): attach
   desanuncia, rotas seguem no 500 honesto, nada é carimbado por
   cima — correção desse DB é manual/Bun, não desta lane.
6. **Custo de boot**: em DB já migrado o aplicador só lê/valida o
   histórico; em DB pré-v8 roda a compactação fiel do v8 (o mesmo
   trabalho que o Bun faria na primeira abertura).
