---
lane: context_usage
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T14:41:26-03:00
---

# Lane context_usage — `context-usage-v1` + `openbot-credits-events-v1`

## Início (2026-12-09)

- Host PC (Ryzen 7 5700G, nproc 16), worktree `OpenBot-Server-worktrees/go`, branch `go`.
- Leitura: `AGENTS.md`, inventário §usage/credits (linhas 435-437: ambos
  MISSING, Bun headless **announced**, sem rotas próprias), contratos
  `context-usage-v1.ts` e `openbot-credits-events-v1.ts` no fork
  `~/Projetos/openbot-0850` @ `5221b9a`, Go existente
  `internal/usage/opencode.go` (lane usage3, reader real),
  `internal/teamapi/usage_ext.go` (lane usage2: projeção pura +
  tipos `ContextState`/`AccountUsage` + evento bare prontos, mas
  **sem produtor/emissor**), `internal/remote/events.go`
  (`Glue.EmitMap`).
- Skills carregadas: `golang-how-to`, `golang-context`,
  `golang-testing`, `golang-safety`.

## Semântica Bun confirmada no fork

- `context-usage-v1`: projeção `withRuntimeSnapshotContextUsage`
  sobre `runtime-snapshot` (`contextStates`/`threadContextStates`,
  chaves `botId`/`threadId`/`usage`/`compaction`; categorias
  systemPrompt/memoryFiles/tools/skills/toolResults/messages/other;
  filtro `sending` via `isV1ContextState`). Produtor Bun:
  `agent-service.ts:2726` (`this.#compaction.snapshot()` —
  contabilidade de contexto do turn driver). Fixture:
  `fixtures/context-usage-v1/host-runtime-snapshot-event.json`.
- `usage-changed`: `{type:"usage-changed", usage: AccountUsage}`
  (`ipc-agent-events.ts:84`); base emitida pelo ProviderRuntime a
  cada refresh; projeções groups/tertiary/readFailed/reason são do
  codec por peer (já portadas no teamapi).
- Créditos (#noteCredits, `provider-runtime.ts:3231-3236`): flip de
  `creditsAvailable` definido → emite **`usage-credits-changed`**
  (primeiro valor definido também emite). `undefined` nunca emite.
- `openbot-credits-changed` (`openbot-credits-events-v1.ts`, evento
  bare `{type}`): produtores Bun são `CreditMediaWorkflows`
  (`agent-service.ts:830`, gasto de crédito de mídia) e o socket de
  conta Electron (`application-services.ts:4451`, `main/index.ts:1660`)
  — **nenhum dos dois derivável do reader OpenCode Go**. O reader
  atual (`OpenCodeGoUsage`) nem produz `creditsAvailable` (sempre
  undefined → #noteCredits nunca dispara com o produtor real hoje).

## Plano

Arquivos novos em `go/internal/usage/` com prefixo `context_usage_`:

1. `context_usage.go` — emissor com seams injetáveis:
   `SnapshotFunc` (= `teamapi.UsageExtSnapshotFunc`; `*Reader.Snapshot`
   satisfaz), `ContextStatesFunc` (contabilidade futura do turn
   driver; nil = sem produtor, nada fabricado),
   `SnapshotBaseFunc` (_snapshot real do daemon; nil = sem
   runtime-snapshot_), `EventSink` (`EmitMap(map[string]any)`;
   `remote.Glue` satisfaz). Poll com diff+baseline, erros
   redatados (nunca vazam payload/segredo), builders puros
   (`UsageChangedEvent`, `RuntimeSnapshotContextEvent` reusando
   `teamapi.WithRuntimeSnapshotContextUsage`, eventos bare de
   crédito) e gatilho explícito `EmitOpenBotCreditsChanged` para o
   futuro produtor media/conta.
2. `context_usage_test.go` — hermético: fake reader, fake sink,
   shape Bun (fixture), redaction (erro/sentinela não vaza),
   falha do reader, flips de crédito, diff de contextStates,
   nil seams.

Anúncio: **não** anunciar `context-usage-v1`/`openbot-credits-events-v1`
nesta lane — emissor não ligado ao daemon (fiação é do coordenador) e
`openbot-credits-changed` não tem produtor derivável do reader.
Condição de ativação registrada no relatório final.

## Conclusão (2026-12-09 14:41 -03:00)

### Arquivos criados

- `go/internal/usage/context_usage.go` — emissor `Emitter` com seams
  injetáveis (`SnapshotFunc` = `teamapi.UsageExtSnapshotFunc`,
  `*Reader.Snapshot` satisfaz; `ContextStatesFunc`;
  `SnapshotBaseFunc`; `EventSink.EmitMap`, `remote.Glue` satisfaz),
  `Poll` all-or-nothing com diff/baseline, builders puros
  (`UsageChangedEvent`, `RuntimeSnapshotContextEvent` reusando
  `teamapi.WithRuntimeSnapshotContextUsage` em modo sending,
  `UsageCreditsChangedEvent`, `OpenBotCreditsChangedEvent`),
  `EmitOpenBotCreditsChanged` explícito, erros sentinela redatados.
- `go/internal/usage/context_usage_test.go` — 11 testes herméticos
  (fake snapshot/sink, zero rede): shape Bun dos 3 eventos, filtro
  sending (estado inválido cai, categoria desconhecida cai, reason
  não-cacheExpiry cai, `botId` não `agentId`), baseline/diff de
  usage, flip de créditos na ordem Bun + nunca fabrica
  `openbot-credits-changed`, redaction de erro do reader e do
  contexto (sentinela `sk-test-…` não vaza; estado intacto após
  falha), all-or-nothing, runtime-snapshot sob mudança de contexto,
  skip honesto sem produtor, seams nil, contexto cancelado.

### Implementado vs. adiado/bloqueado

- Implementado: emissor completo de `usage-changed` a partir do
  reader existente; flip → `usage-credits-changed` (#noteCredits);
  projeção+emissão de `runtime-snapshot` quando (e só quando)
  houver `ContextStatesFunc` + base real; builder+gatilho de
  `openbot-credits-changed`.
- Bloqueado por produtor inexistente (evidência acima): contabilidade
  de contexto do turn driver (ACP do Go não reporta tokens) →
  `contextStates` hoje sempre vazio; produtor de runtime-snapshot
  no daemon; produtor media/conta para `openbot-credits-changed`;
  `creditsAvailable` definido (reader OpenCode Go nunca o produz —
  flip detector fica silencioso, igual ao early-return do Bun).
- Anúncio: **nenhuma** capability anunciada por esta lane (sem
  emissor ligado ao daemon; `WithUsageExt` segue registrando as
  duas não anunciadas).

### Linhas do coordenador (fiação — não aplicadas)

1. `go/internal/daemon/daemon.go` — após `d.remoteGlue.Start()`
   (linhas atuais 745-749, bloco `if d.remoteGlue != nil {`), sem
   tocar a linha 561 (`opencodeUsageSnapshot` já existe):

   ```go
   d.usageEmitter = usage.NewEmitter(usage.EmitterOptions{
       Snapshot: opencodeUsageSnapshot,
       Sink:     d.remoteGlue,
       // ContextStates/SnapshotBase: nil até haver produtor real
       // (turn driver / runtime snapshot) — ver usage/context_usage.go.
   })
   go func() {
       ticker := time.NewTicker(5 * time.Minute) // intervalo: decisão do coordenador
       defer ticker.Stop()
       for {
           select {
           case <-d.ctx.Done():
               return
           case <-ticker.C:
               _, _ = d.usageEmitter.Poll(d.ctx)
           }
       }
   }()
   ```

   + campo `usageEmitter *usage.Emitter` no struct `Daemon` ao lado
   de `remoteGlue` (linha atual 90). Não construir antes da linha
   738 (`remoteGlue` ainda é nil; interface com typed-nil vazaria
   panic no `EmitMap`).
2. Anúncio (SÓ junto com produtor real ligado): em
   `go/internal/teamapi/usage_ext.go`, `WithUsageExt`, loop atual
   das linhas 1408-1416 (`UsageGroupsCapability`…
   `UsageReadFailedReasonCapability` + `setAnnouncedLocked`) —
   adicionar `ContextUsageCapability` ao loop **somente** na mesma
   mudança que ligar `ContextStatesFunc` + `SnapshotBaseFunc`
   reais no passo 1, e `OpenBotCreditsEventsCapability` somente
   quando um produtor media/conta chamar
   `usageEmitter.EmitOpenBotCreditsChanged()` (ex.: lane de
   workflows de mídia). Sem os produtores, deixar como está.

### Testes executados

- `gofmt -w` nos dois arquivos: limpo.
- `GOMAXPROCS=4 go build ./internal/usage` + `go vet ./internal/usage`:
  **OK** (14:40, antes do arquivo alheio abaixo).
- `GOMAXPROCS=4 go test ./internal/usage -run TestContextUsage -count=1 -v`:
  **11/11 PASS** (`ok … 0.004s`).
- Re-run posterior da package falhou na compilação **externa**:
  `internal/vault/pm_store.go:233,242: invalid map key type
  func(PasswordManagerStatus)` — arquivo untracked da lane
  simultânea `pm_store`, criado às 14:41:08 (16 s depois dos meus
  arquivos, 14:40:52). Não toquei nele (arquivos disjuntos);
  re-rodar o teste focado assim que essa lane corrigir.

### Rascunho para `docs/go-migration-prompt.md` (Progresso)

> Lane `context_usage` (2026-12-09): emissor de eventos em
> `go/internal/usage/context_usage.go` — `usage-changed` do reader
> OpenCode Go com diff/baseline, `usage-credits-changed` em flip de
> `creditsAvailable` (#noteCredits), `runtime-snapshot` com
> `contextStates` projetado (sending) quando houver produtor, e
> builder/`EmitOpenBotCreditsChanged` como seam explícito.
> `context-usage-v1` e `openbot-credits-events-v1` seguem **não
> anunciadas**: faltam produtor de contabilidade de contexto,
> produtor de runtime-snapshot e produtor media/conta — fiação e
> anúncio ficam nas linhas do coordenador em
> `docs/lanes/context_usage.md`. 11 testes herméticos verdes.

### Riscos/divergências honestas

- Polling vs. push do Bun: Bun emite `usage-changed` a cada refresh
  do ProviderRuntime; o emissor Go emite só em mudança (baseline
  silencioso). Clientes que esperam o evento inicial recebem o
  estado pelas rotas.
- Ordem créditos→usage espelha o Bun; `context-usage` anúncio
  também depende do transporte responder a
  `runtime-snapshot-request` (`remote/sync_transport.go:206`,
  fora desta lane).
- Erros de Poll descartam o texto do erro-fonte de propósito
  (redaction): perde-se causa diagnóstica além do sentinela/ctx.
- O emissor não revalida linhas do `AccountUsage` (sanitizer do
  teamapi é interno); o contrato do `SnapshotFunc` é devolver
  snapshot wire-válido, como o `Reader` faz.
