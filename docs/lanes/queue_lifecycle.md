---
lane: queue_lifecycle
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T14:42:30-03:00
---

# Lane queue_lifecycle

Objetivo: `queue-hold-v1`, `queue-hold-sign-in-v1`, `queue-welcome-v1`,
`agent-welcome-v1`, `member-leave-v1` — lifecycle/eventos sem rotas próprias.
Entregar seam/driver puro em `go/internal/queue/lifecycle_*.go`, sem inventar
produtor, sem anunciar capability sem fonte.

## Marco: início

- Host detectado: PC (nproc=16, worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go` @ df846ed).
  Nota: `test -d /sys/class/thermal` retornou presente neste PC Linux, mas
  nproc+caminho+brief (Host: PC) confirmam PC; ciclo focado liberado.
- Skills carregadas: golang-how-to, golang-context, golang-safety,
  golang-testing.
- Próximo: ler inventário §L2/§L5, contratos TS no fork @5221b9a, Go existente
  (`internal/queue/{queue_ext,hold,runtime}.go`,
  `internal/teamapi/{queue_hold,queue_ext}.go`) e produtores Bun em `src/`.

## Marco: leitura concluída

- Inventário: `queue-hold-v1.ts` (2 caps) e `queue-welcome-v1.ts` = L2
  MISSING/no-own-routes; `agent-welcome-v1.ts` = L1 MISSING/no-own-routes;
  `member-leave-v1` fora das linhas L2/L5 nomeadas (literal em
  `current.ts:371`, rota `POST /v1/team/leave` em `team-api-routes.ts:41`;
  no Go já é manifest unannounced em `baseline_caps_ext.go`).
- Contratos: `queue-hold-v1.ts` (reasons `provider-restart`,
  `sign-in` só com flag signIn; provider ref obrigatório);
  `queue-welcome-v1.ts` (`welcome:true` só se `=== true`, gate
  protocol>=10+claim); `agent-welcome-v1.ts` só a constante;
  `member-leave-v1` só literal+registry em `current.ts`.
- Bun (`src/`, fork @5221b9a): hold = `agent-service.ts:1577-1580`
  precedência channel ?? `#providerRestartHold` (7379-7389:
  isReplacingCli || awaitsEndpointReload || stoppedTurnBlocks) ??
  `#signInHold` (7408-7412: `ownChatHold==="sign-in"`,
  `drain-scheduler.ts:532`); `mailbox-sync.ts:247-251` anexa hold só
  com delivery `queued`. Welcome: `route-agents.ts:260-263`
  (claim → `createAgent(...,welcome)`), `mailbox-store.ts:71`
  pending={queued,starting,running}, `:984-999` flag na snapshot.
  Member-leave: `route-team.ts:71-74` remove requesting member → 204.
- Go atual: setters/projeção/gates prontos (`queue_ext.go`,
  `teamapi/queue_hold.go`, `teamapi/welcome_naming.go`), **nenhum
  caller de lifecycle/criação chama os setters**; turns já tem
  `DeliverWelcome`/`IsWelcomePending` (sem caller de criação);
  member-leave sem store gravável. Capabilities seguem **não
  anunciadas** — esta lane entrega só o seam puro + guardas.
- Desenho: `lifecycle.go` com fontes injetáveis (provider state,
  welcome pending/delivery, member-leave), `Lifecycle` zero-value
  seguro, precedência restart>sign-in, transições + evento via hook,
  `Announceable*` só com produtor presente.

## Marco: lifecycle.go criado

- `go/internal/queue/lifecycle.go`: caps (5 strings, espelho dos
  teamapi), erros sentinela, `ProviderLifecycleState` +
  `LifecycleHoldFor` (precedência Bun, provider inválido → nada),
  `ApplyProviderLifecycle` + transições diretas
  (`ProviderRestarting`/`ProviderSignInRequired`/
  `ProviderRecovered`/`SignInCompleted`), hook gated em delivery
  `queued`, `LifecycleSnapshot`/`ChangedEventFor`, scan welcome
  puro (`EntryIsWelcome`/`WelcomePendingInEntries`/
  `Runtime.LifecycleWelcomePending`), delegação
  welcome/member-leave e guardas `Announceable*`.
- `gofmt -w` + `GOMAXPROCS=4 go build ./internal/queue` (workdir
  `go/`): exit 0.

## Marco: testes

- `go/internal/queue/lifecycle_test.go` (fakes herméticos,
  `NewRuntime(nil)`): precedência `LifecycleHoldFor`, transições
  apply/diretas, gates sem-fonte/queued, welcome
  (scan+source+delivery), member-leave, guardas de anúncio,
  evento/snapshot, zero/nil safety, concorrência.
- 1ª rodada: `FAIL` em `TestLifecycleDirectTransitions` —
  `ProviderSignInRequired` direto deslocava restart (o teste
  pegou divergência real do design); corrigido no driver
  (evento sign-in isolado não desloca restart; só o recompute via
  `ApplyProviderLifecycle` troca restart→sign-in).
- Final: `gofmt -w`, `go build ./internal/queue`, `go vet
  ./internal/queue`, `go test ./internal/queue -run TestLifecycle
  -count=1` → `ok ... 0.003s` exit 0. Extra focado:
  `-race` → `ok ... 1.012s`.

## Relatório final

### 1. Arquivos criados

- `go/internal/queue/lifecycle.go` — driver puro de lifecycle:
  sinais de provider → hold (precedência Bun), scan/delegação de
  welcome, delegação de member-leave, hook de evento gated em
  `queued`, guardas de ativação por produtor.
- `go/internal/queue/lifecycle_test.go` — testes herméticos dos
  caminhos acima (fakes, sem mirror/rede/store).
- `docs/lanes/queue_lifecycle.md` — este relatório.
- Nenhum arquivo existente editado; `go.mod` intocado.

### 2. Implementado vs. bloqueado (condição de ativação)

Implementado (seam puro, testado):

- `ProviderLifecycleState` + `LifecycleHoldFor`: restart
  (`ReplacingCLI||AwaitsEndpointReload||StoppedTurnBlocks`, Bun
  `agent-service.ts:7379-7389`) vence sign-in
  (`ownChatHold==="sign-in"`, `:7408-7412` +
  `drain-scheduler.ts:532`); provider inválido → nada (nunca
  projeta, não planta precedência).
- `ApplyProviderLifecycle` (recompute completo: set/clear +
  restart→sign-in) e transições diretas
  `ProviderRestarting`/`ProviderSignInRequired`/
  `ProviderRecovered`/`SignInCompleted`; hook
  `OnQueueChanged` só em mudança real **e** com delivery `queued`
  (paridade `mailbox-sync.ts:247-251` + `#emitProviderQueues`).
- Welcome: `EntryIsWelcome`/`WelcomePendingInEntries`/
  `Runtime.LifecycleWelcomePending` (scan do marcador
  `{"welcome":true}` em queued/starting/running,
  `mailbox-store.ts:71`), resolução source-autoritativa,
  `DeliverWelcome`/`SkipWelcome` delegando à fonte injetada.
- Member-leave: `LeaveTeam` delegando à fonte injetada
  (validação → `ErrLifecycleInvalid`, sem fonte →
  `ErrLifecycleUnavailable`, erro da fonte preservado via `%w`).
- Guardas: `HoldCapabilities` (só com `Providers`),
  `WelcomeCapabilities` (só com `WelcomeDelivery` — pending
  sozinho **não** ativa), `MemberLeaveAnnounceable`,
  `AnnounceableCapabilities` (união ordenada, fatia nova).
  Zero-value e `*Lifecycle` nil: tudo no-op honesto, sem panic.

Bloqueado (sem produtor real neste host — **nada anunciado**):

- `queue-hold-v1`/`queue-hold-sign-in-v1`: não há lifecycle de
  troca/reload de CLI nem drain de sign-in no host Go (provider
  único opencode, cliente ACP novo por turno). Ativa quando o
  coordenador implementar `ProviderLifecycleSource` sobre sinais
  reais equivalentes a `isReplacingCli`/`awaitsEndpointReload`/
  `stoppedTurnBlocks`/`ownChatHold=="sign-in"`.
- `agent-welcome-v1`/`queue-welcome-v1`: o turns driver já tem
  `DeliverWelcome`/`IsWelcomePending`/`SkipWelcome`, mas **não
  existe caller de criação** (`POST /v1/agents` não servido;
  Bun `route-agents.ts:260-263`). Ativa com a rota de criação
  chamando a entrega quando o peer reivindica `agent-welcome-v1`.
- `member-leave-v1`: sem store de membros gravável (identidade vem
  do account client). Ativa com adaptador sobre remove/revoke
  real (`route-team.ts:62-74`) + rota no teamapi.
- Hold de canal (primeiro na precedência Bun,
  `agent-service.ts:1578`): fora — o contrato v1 não tem reason
  para ele e não há produtor Go; não modelado de propósito.

### 3. Linhas do coordenador (exatas)

Hold (quando existir a fonte de provider):

1. `go/internal/daemon/daemon.go:537` — logo após
   `d.router.WithQueueHoldGate()`, construir e guardar o driver:
   `lifecycle := queue.NewLifecycle(queue.LifecycleDeps{Runtime: d.queue, Providers: <source>, OnQueueChanged: func(ctx context.Context, agentID string) { if ev, ok := lifecycle.ChangedEventFor(ctx, agentID); ok { d.emitQueueChanged(agentID, ev.Snapshot) } }})`
   (cuidado: referenciar a própria variável no closure é válido
   após a atribuição; `emitQueueChanged` atual está em
   `internal/daemon/events.go:349`, assinatura
   `(agentID string, snap queue.Snapshot)`). Callbacks reais de
   provider chamam `ApplyProviderLifecycle`/
   `ProviderRestarting`/`ProviderRecovered`.
2. `go/internal/queue/runtime.go:1172` — flip já registrado na
   lane queue2:
   `projectHold(source, false, false)` → `projectHold(source, false, true)`
   (senão eventos do worker, `worker.go:245`, nunca projetam
   sign-in).
3. `go/internal/teamapi/queue_hold.go:258-269` — após garantir os
   defs unannounced, flip apenas se
   `len(lifecycle.HoldCapabilities()) > 0` (novo método pequeno no
   teamapi chamando `setAnnouncedLocked` para os dois caps;
   strings iguais às constantes `Lifecycle*` desta lane —
   conferir igualdade uma vez na fiação).

Welcome (quando a criação existir):

4. `go/internal/daemon/admin.go:84-89` — `QueueExtDeps` ganha
   `WelcomeDriver: d.turns` (o Driver já satisfaz
   `teamapi.AgentWelcomeDriver`, `turns/welcome_naming.go:197,394`)
   **somente junto** do caller de criação. `Welcome: d.turns`
   (linha 86) já está ligado.
5. Caller de criação (`POST /v1/agents`, lane dona do writer):
   peer com claim `agent-welcome-v1` → entregar via
   `DeliverWelcome` (turns ou este driver com
   `WelcomeDelivery: d.turns`); `SkipWelcome` no caminho de
   mensagem real do usuário antes do turno (nota já registrada em
   `turns/welcome_naming.go:392-393`).

Member-leave (quando houver store gravável):

6. `go/internal/teamapi/queue_ext.go:207` (rota já no manifest,
   unannounced) — handler `POST /v1/team/leave` delegando a
   `LeaveTeam(ctx, req.Peer.MemberID)`: `ErrLifecycleInvalid`→400,
   `ErrLifecycleUnavailable`/`ErrLifecycleNotFound`→404, sucesso→204;
   flip do manifest só com `MemberLeaveAnnounceable()`.

### 4. Testes executados

- `GOMAXPROCS=4 go test ./internal/queue -run TestLifecycle -count=1`
  (workdir `go/`): **ok** `0.003s`, 11 testes
  (`TestLifecycleHoldForPrecedence` com 11 subtests,
  `...ApplyProviderLifecycleTransitions`,
  `...ApplyWithoutQueuedDeliveryStoresSilently`,
  `...UnavailableWithoutSources`, `...DirectTransitions`,
  `...EntryIsWelcome` com 9 subtests,
  `...WelcomePendingResolution`, `...DeliverAndSkipWelcome`,
  `...MemberLeave`, `...AnnounceableGuards`,
  `...ChangedEventAndSnapshot`, `...ZeroAndNilSafety`,
  `...ConcurrentUse`). Extra: `-race` ok `1.012s`.
  `go vet ./internal/queue` limpo. Nada de `go test ./...`.

### 5. Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane queue_lifecycle (2026-12-09): seam puro de lifecycle em
> `go/internal/queue/lifecycle.go` para queue-hold-v1(+sign-in),
> queue-welcome-v1, agent-welcome-v1 e member-leave-v1 —
> precedência restart>sign-in do Bun, transições de hold com
> evento gated em queued, scan/delegação de welcome e guardas de
> ativação por produtor. Sem produtor real no host (sem
> lifecycle de provider, sem caller de criação, sem store de
> membros): capacidades seguem NÃO anunciadas; testes focados
> verdes (`ok`), aguardando fiação do coordenador às fontes.

### 6. Riscos/divergências honestas

- `SignInRequired bool` simplifica o compare de string do Bun;
  o adaptador futuro deve casar exatamente `"sign-in"`
  (outros holds do drain, ex. `endpoint-reload`, não viram
  reason de queue).
- Scan welcome derivado da fila perde o marcador após restart
  (rebuild do mirror não persiste `welcome`) e não vê turno
  welcome rodando — só a fonte `WelcomePending` (turns) cobre;
  driver prefere a fonte quando ligada.
- Snapshots tipados não têm campo `Welcome` (a flag sai no
  transform de mapa do teamapi, já ligado em `events.go:359`);
  `ChangedEventFor` carrega hold, não welcome.
- Constantes de capability duplicadas em `queue` (teamapi importa
  queue, ciclo proibido): strings conferidas manualmente contra
  `queue_hold.go`/`welcome_naming.go`/`baseline_caps_ext.go`;
  coordenador deve asseverar igualdade na fiação.
- Transição concorrente restart×sign-in via métodos diretos é
  last-writer-wins; o caminho autoritativo é o recompute
  (`ApplyProviderLifecycle`) sob a fonte única do coordenador.
