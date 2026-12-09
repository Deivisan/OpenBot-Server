---
lane: host_analytics
status: done
model: Muse Ember 1.1 Free (muse-ember-1.1-free)
session: ses_da3e37bdeffeP38HEkevA0v3tC
host: pc
updated: 2026-12-09T19:05:00Z
---

# Lane host_analytics — schema gate v15 + attach estrito p/ host/agent analytics

## Início (2026-12-09T18:43:00Z)

Recon concluído antes de codar:

- Docs lidos: `AGENTS.md`; `docs/lanes/analytics2.md` (reader entregue,
  write-only na época); `docs/go-parity-inventory.md` §1.1/§4/§6/§9
  (linha 79: `agent-analytics`/`host-analytics` condicionais ao schema
  v15 — fora do dump sob condições do dump; linha 615: Analytics
  MISSING no §9 pré-wave-4; linha 642: gated on v15).
- Skills: `golang-how-to` → `golang-database`, `golang-testing`
  (nota: a skill genérica manda não criar schema via código; aqui o
  DDL é porte literal do DDL do Bun pinado — mesma convenção das
  outras lanes `CREATE TABLE IF NOT EXISTS`, ex. `agent_memories.go`).
- Go existente conferido: `analytics_ext.go` (reader + rotas +
  `WithAnalyticsExt`, anuncia só com `AnalyticsExtSchemaPresent` =
  linha v15 em `schema_migrations`); daemon já fia
  `WithAnalyticsExt(d.sqlStore)` (HEAD `daemon.go:850`, no worktree
  atual :860); writer da lane `agent_events_final`
  (`agent_events_final_analytics_writer.go`, não commitada na árvore)
  grava `agent_usage_*` mas é no-op honesto sem as tabelas — e
  **nenhum código Go cria essas tabelas** (grep: só testes).
  `AttachAgentEventsFinalUsageRecorder` (turns) também não é chamado
  no daemon ainda (linha do coordenador daquela lane).
- Fork pin `5221b9a222` conferido:
  - `src/backend/migrations/0015-agent-usage.ts` — `ANALYTICS_SCHEMA_SQL`
    (records/checkpoints/activity + índices, `IF NOT EXISTS` de
    propósito: DB montado do schema latest e replayado “meets its own
    tables”); `0016` — índices por data; `0058` — skill_loads.
    Nenhum `ALTER TABLE agent_usage_*` posterior (grep vazio).
  - `src/backend/database/usage-report.ts:21-25` —
    `usageCollectionStartedAt` lança "Analytics schema is
    unavailable." sem a linha v15 (paridade do 500 do Go já existe).
  - `src/backend/openbot-database-schema.ts:115-134` +
    `0008-baseline.ts` — Bun valida continuidade 8..N em
    `schema_migrations` (`BASELINE_SCHEMA_VERSION=8`): **inserir só a
    linha 15 num DB Go-novo quebraria a abertura pelo Bun**
    ("missing version 8"); inserir 8..15 sem criar as tabelas 8..14
    também quebraria. Logo: o Go **nunca** escreve linhas em
    `schema_migrations` nesta lane.
  - Contratos `host-analytics-v1.ts`/`analytics-v1.ts`: shape wire já
    coberto pelo reader (`analytics_ext.go`); nenhum campo de
    métrica de máquina — produtor Bun é só `agent_usage_*`.

### Desenho (arquivos novos, prefixo `host_analytics_`)

1. `go/internal/teamapi/host_analytics_schema.go`
   - DDL literal porte de 0015+0016+0058 (ordem de colunas idêntica —
     o writer usa INSERT posicional) + `schema_migrations` vazio do
     baseline v8 (tabela vazia é inócua p/ o Bun:
     `readAppliedVersions=[]` → roda 8..latest; e torna definida a
     guarda SQL do writer `recordUsageMessage`).
   - `(*SQLStore).HostAnalyticsEnsureSchema(ctx)`: `IF NOT EXISTS`
     idempotente; **não** insere linha v15 (proveniência de
     `collectionStartedAt` continua sendo do Bun).
   - `(*SQLStore).HostAnalyticsSchemaReady(ctx)`: gate estrito =
     linha v15 com `applied_at` não-vazio **e** tabelas
     records+activity presentes (o gate atual do reader só olha a
     linha — pode anunciar sem tabelas e responder 500).
   - `(*Router).WithHostAnalytics(store) []string`: ensure → delega
     `WithAnalyticsExt` (rotas/defs/anúncio atual) → reaplica gate
     estrito por último (se ensure falhou ou gate estrito falso,
     desanuncia as duas sob `r.mu`). Deve ser chamado **por último**
     entre os attaches de analytics (ver relatório final).
2. `go/internal/teamapi/host_analytics_schema_test.go` — herméticos
   `t.TempDir()` via `sqlStoreFixture`: ensure em DB Go-novo (tabelas
   + ordem de colunas via `PRAGMA table_info`, `schema_migrations`
   sem linhas), attach sem v15 não anuncia, round-trip
   writer→reader após linha v15 de fixture (simulando Bun), gate
   estrito desanuncia com v15-mas-sem-tabelas.

NÃO edita `analytics_ext.go`, `teamapi.go`, `daemon*.go`, `go.mod`.
Sem produtor fabricado: nenhuma linha de uso inventada; o ensure só
cria o recipiente vazio com o DDL do pin.

## Marco: arquivos criados + validação

- `go/internal/teamapi/host_analytics_schema.go` (~230 linhas) —
  DDL literal 0015+0016+0058 + `schema_migrations` vazio (v8),
  `HostAnalyticsEnsureSchema`, `HostAnalyticsSchemaReady` (gate
  estrito), `WithHostAnalytics` (ensure → delega `WithAnalyticsExt`
  → gate estrito por último, desanuncia se falhar).
- `go/internal/teamapi/host_analytics_schema_test.go` (~220 linhas)
  — 4 testes: ensure em DB Go-novo (tabelas, ordem de colunas via
  `PRAGMA table_info`, zero linhas em `schema_migrations`,
  idempotência), tabela do gate estrito (4 subtestes), attach sem
  v15 não anuncia + rota 500 honesta, round-trip
  writer→reader (StartTurn+RecordUsage pré-v15 invisíveis →
  linha v15 de fixture → RecordMessage → anuncia as duas e o host
  report lê processedTokens 170/turns 1/user 1/sessions 1/custo 0.5
  escritos pelo Go).
- `docs/lanes/host_analytics.md` — este relatório.

### Testes executados (com ressalva de árvore)

A árvore de trabalho **não compilava** durante a lane por arquivos
não commitados de outras lanes (`mcp_producers_impl.go:45`
`undefined: MCPProducersLauncher`, `mcp_producers_store.go:80`
import não usado; e, no teste, `agent_events_final_snapshot_test.go`
vs `pending_inputs.go` modificado). Provei que é pré-existente
(build idêntico com meus arquivos fora da árvore). Validei numa
cópia em `/tmp/opencode/gocheck` (15 MB) removendo **só na cópia**
esses arquivos alheios quebrados:

```
GOMAXPROCS=4 go build ./internal/teamapi/   # ok (na cópia)
GOMAXPROCS=4 go vet ./internal/teamapi/     # limpo (na cópia)
GOMAXPROCS=4 go test ./internal/teamapi/ -run 'TestHostAnalytics|TestAnalyticsExt' -count=1
ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi 0.049s
```

Todos os `TestHostAnalytics*` (4) e `TestAnalyticsExt*` (6) PASS.
`gofmt -l` limpo nos dois arquivos na árvore real. O orquestrador
deve re-rodar na árvore real quando as lanes alheias fecharem.

### Anunciadas × não anunciadas

| Capability | Estado | Motivo |
|---|---|---|
| `agent-analytics` | anunciada **só com gate estrito** (v15 + tabelas) via `WithHostAnalytics` | reader real (`analytics_ext`) + tabelas reais garantidas pelo ensure + teste round-trip |
| `host-analytics` | idem | idem |
| `agent-activity`, `agent-runtime-snapshots`, `agent-duplication`, `agent-profile-generation` | **não** anunciadas (defs via delegação a `WithAnalyticsExt`) | sem produtor — inalterado, fora do escopo desta lane |

Em DB Go-novo (sem linha v15): nada anunciado, rotas anexadas com
500 honesto (“Analytics schema is unavailable.” — paridade do throw
do Bun), e o writer passa a ter tabelas reais para gravar (linhas
visíveis quando o Bun migrar o arquivo ou quando existir a linha
v15). Nenhuma linha v15 fabricada pelo Go — de propósito (continuidade
8..N do Bun, ver header do código).

### Linhas do coordenador (exatas)

Âncoras conferidas em 2026-12-09T19:00Z no worktree (a árvore está
sendo editada por outras lanes; linhas podem ter deslizado):

1. `go/internal/daemon/daemon.go:872` (hoje) — trocar a chamada
   direta por `WithHostAnalytics`, **mantendo a posição** (depois de
   `agentEventsWiring.Attach` em :869, para o gate estrito ser a
   última palavra sobre as duas capabilities):

   Antes:
   ```go
   if announced := d.router.WithAnalyticsExt(d.sqlStore); len(announced) > 0 {
       d.logf("daemon: analytics capabilities announced: %v", announced)
   }
   ```

   Depois:
   ```go
   if announced := d.router.WithHostAnalytics(d.sqlStore); len(announced) > 0 {
       d.logf("daemon: analytics capabilities announced: %v", announced)
   }
   ```

   (Atualizar também o comentário em :866-868: “lane analytics2 +
   host_analytics: tabelas garantidas pelo ensure; anuncia só com
   gate estrito v15+tabelas”.)
2. Dependência da lane `agent_events_final` (não desta lane, mas sem
   ela as linhas Go-era continuam invisíveis): no mesmo ponto do
   `New` em que o driver de turnos existe, registrar o writer —
   `d.turns.AttachAgentEventsFinalUsageRecorder(d.sqlStore)`
   (método em `go/internal/turns/agent_events_final_producer.go:491`;
   `*SQLStore` satisfaz `teamapi.AgentEventsFinalUsageRecorder`).
   Sem isso o ensure só cria as tabelas vazias e o anúncio continua
   correto, apenas sobre dados do Bun.

### Rascunho para `docs/go-migration-prompt.md` (Progresso)

> ### 2026-12-09 — Host analytics schema gate (lane `host_analytics`)
>
> `go/internal/teamapi/host_analytics_schema.go` + testes: garante
> as tabelas reais `agent_usage_*` (DDL literal das migrações Bun
> 0015/0016/0058, `IF NOT EXISTS`, ordem de colunas idêntica para os
> INSERTs posicionais do writer) em DB criado pelo Go — antes o
> writer era no-op silencioso e turnos da era Go ficavam invisíveis.
> `WithHostAnalytics` delega as rotas existentes ao
> `WithAnalyticsExt` e reaplica gate estrito (linha
> `schema_migrations` v15 **e** tabelas presentes) como última
> palavra do anúncio de `agent-analytics`/`host-analytics`; sem o
> schema, nada anuncia e as rotas seguem no 500 honesto do Bun.
> Nenhuma linha v15 é fabricada pelo Go: o Bun valida continuidade
> 8..N do histórico e rejeitaria um v15 solitário no DB
> compartilhado; `collectionStartedAt` continua sendo fato da
> migração do Bun (que, ao rodar sobre as tabelas do Go, as encontra
> via `IF NOT EXISTS` e passa a enxergar as linhas da era Go).
> Testes herméticos (TempDir): ensure idempotente + ordem de
> colunas + zero linhas de migração fabricadas, tabela do gate,
> attach sem v15, round-trip writer→reader. Validados em build
> limpo; a árvore compartilhada tinha arquivos quebrados de lanes
> paralelas (`mcp_producers_*`) durante a lane. Wiring: trocar 1
> chamada no `daemon.go` (manter após `AttachAgentEventsFinal`).

### Riscos / divergências honestas

1. **Árvore não compila por lanes alheias**: meus testes rodaram
   numa cópia sem os arquivos quebrados de terceiros (evidência
   acima). Na árvore real o resultado é idêntico em expectativa,
   mas não foi executado lá — o orquestrador re-roda no gate.
2. **Ativação completa depende de 2 linhas do coordenador**: sem
   (1) o gate estrito não é a última palavra (o attach genérico da
   lane `agent_events_final` re-anuncia pelo gate frouxo só-linha,
   mas ensure+gate dele continuam consistentes porque as tabelas
   passam a existir); sem (2) nenhuma linha Go-era é escrita e o
   relatório cobre só dados do Bun, como antes.
3. **Divergência deliberada documentada no header**: DB corrompido
   (v15 presente, tabela faltante) ganha a tabela vazia via ensure
   e responde zeros em vez do throw do Bun. Limitado a DB já
   inconsistente.
4. **Ordem dos attaches**: `AttachAgentEventsFinal` também anuncia
   as duas capabilities pelo gate só-linha. Se um dia for chamado
   depois de `WithHostAnalytics`, o gate frouxo volta a ser a última
   palavra — o comentário no `daemon.go` deve registrar a ordem.
5. O writer (`agent_events_final`, não commitada nesta árvore
   durante a lane) grava com INSERT posicional — se aquela lane
   mudar a ordem de colunas esperada, meu DDL (porte do pin) é a
   referência correta e o writer é quem deve se alinhar a ele.
