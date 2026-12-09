---
lane: conversation_delta_apply
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T19:10:00Z
---

# Lane conversation_delta_apply — relatório final

Objetivo: aplicar as linhas do coordenador da lane `conversation_delta`
(lotes 1–2 do relatório dela) para anunciar `conversation-delta-item-type-v1`,
com edição autorizada somente em `go/internal/turns/turns.go` e
`go/internal/daemon/daemon.go`. Nenhum `conversation_delta_*.go`,
`chat_final_*.go`, `go.mod`, `bun/` ou `rust/` foi tocado.

## Arquivos alterados (2 Go + este relatório)

- `go/internal/turns/turns.go`:
  - campo `conversationDelta *ConversationDeltaTracker` no `Driver`
    (após `mcpIdentityHook`, snippet verbatim da lane anterior);
  - setter `AttachConversationDeltaTracker` logo após o struct;
  - chunk sink em `runTurn`: emite `agent_message_chunk` (inalterado) e
    em seguida `conversationDelta.ObserveEvent(ctx, ev)` com log em erro
    (ctx do turno propagado — skill golang-context);
  - `finishTurn`: `conversationDelta.ForgetTurn(rec.threadID, rec.id)`
    logo após `emitEvent(ev)`. Desvio mínimo e equivalente ao snippet
    original (`ObserveEvent(Background, ev)`): o branch
    turn-completed do tracker só chama o mesmo `ForgetTurn`, e
    `finishTurn` não tem ctx — chamada direta evita `Background()`
    fabricado no meio da cadeia;
  - os dois persist sites trocam `rec.id+":assistant"` por
    `ConversationDeltaAssistantMessageID(rec.id)` (fonte única).
- `go/internal/daemon/daemon.go`: dentro de `if d.remoteGlue != nil {`,
  logo após `SetPeerCapabilitiesHook`: cria o tracker com
  `remote.ConversationDeltaSink(d.remoteGlue)` + `d.sqlStore` (revision
  source real), `SetTaskResolver` via
  `sqlStore.TurnsExtTaskIDForThread`, `d.turns.AttachConversationDeltaTracker`,
  e `router.WithConversationDeltaSource(d.remoteGlue, tracker)` com log
  dos anunciados. NÃO usa o gate fraco `WithChatFinalConversationDelta`.

Nota de worktree compartilhado: o diff atual de `turns.go`/`daemon.go`
contém hunks de lanes irmãs em voo (context-usage/analytics_schema:
import `usage`, `ObserveContextUsagePrompt`, `contextUsageProducer`,
rename `WithHostAnalytics`→`WithAnalyticsSchema`). Não são desta lane,
foram preservados e compilam/testam junto (ver abaixo); o orquestrador
deve esperar esses hunks no mesmo diff ao commitar.

## Anúncio

- **ANUNCIADA no caminho vivo** (daemon com account/glue): o gate duplo
  exige emissor Ready (Glue não-nil) E tracker Ready (sink
  ConversationDeltaFanOut = glue+bridge E revision source = SQLStore).
  O bridge nasce não-nil em `remote.NewGlue` (`remote.go:187-193`,
  `cfg.Bridge` ou `webrtc.New`), portanto no boot com account assinado
  o tracker fica Ready e `WithConversationDeltaSource` anuncia
  `conversation-delta-item-type-v1` (log `daemon: conversation delta
  attached: [...]`). Sem glue, o bloco nem roda: chunk sink não observa
  nada e a capability segue declarada e não anunciada (honesto).
- Prova com Router real: já existente e reexecutada —
  `TestConversationDeltaAttachGate/both_ready` (teamapi) usa
  `NewRouter` real, exige retorno `[conversation-delta-item-type-v1]`,
  presença em `Router.Capabilities()` e `Router.Validate()` ok; os
  outros 5 subcasos provam que qualquer metade ausente não anuncia.
  Ponta a ponta: `TestConversationDeltaTrackerToFanOut` (remote) monta
  o tracker exatamente como o daemon (`NewConversationDeltaTracker(
  ConversationDeltaSink(glue), revisions)`) sobre Glue+bridge fake e
  observa `conversation-delta` com `itemType=final_answer`,
  messageId `tu-1:assistant`, revisions crescentes no peer claimed;
  sem itemType no unclaimed; quiet não emite.
- **Dump NÃO mostra a capability (esperado, não é falha do lote)**:
  `go-hostd --dump-capabilities` → 255 caps, sem
  `conversation-delta-item-type-v1`. Motivo: `dumpCapabilities`
  (cmd/openbot-go-hostd/main.go:116) monta `daemon.New` SEM Account →
  `remoteGlue == nil` → wiring pulado e gate recusa. A régua de paridade
  via dump continuará contando-a ausente até o dump injetar um glue
  (fora do escopo desta lane; main.go não era editável). No host vivo
  (`run`, account assinado) ela anuncia.

## Testes executados (PC, focados; sem `go test ./...`, sem commit)

```sh
cd go
gofmt -w internal/turns/turns.go internal/daemon/daemon.go   # gofmt -l limpo
GOMAXPROCS=4 go build ./internal/turns ./internal/daemon ./internal/remote ./internal/teamapi  # BUILD_OK
GOMAXPROCS=4 go vet ./internal/turns ./internal/daemon ./internal/remote ./internal/teamapi    # VET_OK
GOMAXPROCS=4 go test ./internal/turns -run TestConversationDelta -count=1 -v   # PASS 5/5
GOMAXPROCS=4 go test ./internal/teamapi -run TestConversationDelta -count=1 -v # PASS 3/3 (gate 6 subcasos + reserve SQLite real)
GOMAXPROCS=4 go test ./internal/remote -run 'TestConversationDelta|TestChatFinal' -count=1 -v  # PASS 5/5
GOMAXPROCS=4 go test ./internal/turns -count=1    # ok 1.119s (pacote inteiro: regressão context/agent-events/uiblock)
GOMAXPROCS=4 go test ./internal/daemon -count=1   # ok 0.051s (pacote inteiro; Router.Validate ok sem account)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChatFinal|TestConversationDelta|TestChatHistory|TestConvExt' -count=1  # ok
GOMAXPROCS=4 go test -race ./internal/turns -run TestConversationDelta -count=1  # ok (1ª tentativa falhou por corrida de cache com build paralelo; rerun solo ok)
GOMAXPROCS=4 go build -trimpath -o /tmp/opencode/go-hostd-convdelta ./cmd/openbot-go-hostd  # HOSTD_BUILD_OK
OPENBOT_HEADLESS_USER_DATA=$D OPENBOT_HEADLESS_WORKDIR=$W /tmp/opencode/go-hostd-convdelta --dump-capabilities  # 255 caps, sem conversation-delta (ver Anúncio)
```

Nenhum teste novo foi criado (exceção limitava a edição a
`turns.go`/`daemon.go`); a prova usa os testes existentes das lanes
`conversation_delta`/`chat_final`, todos verdes. O link "daemon com
glue presente anuncia" é compile-checked e decorre de `NewGlue`
sempre setar o bridge; não há teste existente que monte
`daemon.New` com Account fake (o `Start` abriria o loop Signal), e
criar um arquivo de teste novo violaria a exceção desta lane.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane conversation_delta_apply: lote único da lane conversation_delta
  aplicado sob exceção (`turns.go` + `daemon.go`): Driver ganha
  `conversationDelta`+`AttachConversationDeltaTracker`, o chunk sink
  alimenta `ObserveEvent` (ctx do turno) após o `agent_message_chunk`
  de sempre, `finishTurn` esquece a fonte (`ForgetTurn`), persist usa
  `ConversationDeltaAssistantMessageID`, e o daemon — após o glue —
  cria tracker (sink `ConversationDeltaSink` + revision source
  SQLStore + task resolver estrito), anexa ao driver e anuncia
  `conversation-delta-item-type-v1` pelo gate duplo
  `WithConversationDeltaSource`. Builds/vet limpos; turns/teamapi/
  remote focados PASS (+ race; suítes inteiras de turns e daemon PASS).
  O `--dump-capabilities` segue SEM a cap (255 caps) porque o dump não
  injeta Account/glue — anúncio só no host vivo com bridge; gate
  completo do orquestrador deve confirmar no dump pós-fiação de dump.

## Riscos/divergências honestas

- **Dump/régua**: `scripts/go-gate.sh --full` continuará mostrando a
  cap ausente no dump (sem Account no caminho de dump). Quem medir
  paridade por dump subconta 1 cap anunciada no vivo; corrigir exige
  tocar `cmd/openbot-go-hostd/main.go` (fora desta exceção).
- **Custo por chunk** (herdado do desenho da lane anterior): 1 UPDATE
  síncrono de revision por chunk dentro do sink do ACP; sem coalescing
  (o Bun coalesce 100 ms/8 KiB). Se a taxa de chunks do aparelho
  apertar, coalescer no tracker antes de produção. Erro de observe
  (ex.: thread sem row) loga 1x por chunk — guarda de log único não
  estava no snippet aplicado.
- **createdAt divergente** entre delta (1º chunk) e row persistida
  (fim do turno): paridade Bun; placeholder do app é substituído na
  página seguinte. Turno falho/interrompido: chunks já streamados não
  ganham row (paridade aproximada com o comportamento atual).
- **Dupla emissão**: `agent_message_chunk` e `conversation-delta`
  coexistem neste lote por desenho; remover o chunk é decisão separada
  (consumidores web/e2e).
- Attach sem mutex no Driver (snippet verbatim): seguro no boot (attach
  antes de servir qualquer turno, happens-before via start do servidor),
  mas um attach futuro concorrente a turnos em voo teria race — não é
  o caminho do daemon.
- Interrupção: com o ctx do turno cancelado, reserves restantes do
  turno em voo falham e são dropados/logados; chunks pré-cancel já
  emitidos seguem o comportamento atual do `agent_message_chunk`.
