---
lane: queue_hold_provider
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T16:00:00-03:00
---

# Lane queue_hold_provider

Objetivo: destravar `queue-hold-v1`/`queue-hold-sign-in-v1` com fonte real de
lifecycle do provider a partir de sinais do turn driver/ACP (processo morreu,
sign-in required, recovered), sem editar compartilhados. Só arquivos novos com
prefixo `queue_hold_provider_` em `go/internal/turns/` e `go/internal/teamapi/`.

## Marco: início + leitura

- Host: PC por brief (nproc=16, worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`).
  `test -d /sys/class/thermal` existe neste Linux; nproc+caminho+brief
  confirmam PC (mesma nota das lanes anteriores). Ciclo focado liberado.
- Skills: golang-how-to, golang-context, golang-concurrency, golang-testing.
- Lido: `docs/lanes/queue_lifecycle_final.md`, `queue_lifecycle.md`,
  `go/internal/queue/{lifecycle,queue_lifecycle_final,hold,runtime,worker}.go`,
  `go/internal/turns/turns.go` (runTurn/finishTurn/promptTurn),
  `go/internal/acp/client.go`, `go/internal/teamapi/{queue_hold,queue_lifecycle_final}.go`,
  `go/internal/daemon/{daemon,admin}.go` (fiação atual), blueprint Rust
  `queue_hold.rs`, contrato `queue-hold-v1.ts` no fork.

### Sinais reais disponíveis hoje (evidência)

- **Processo morreu (restart)**: `acp.Client.PromptBlocks`
  (`client.go:812-827`) já faz restart+retry interno em erro de transporte;
  falha observada no turns é **morte dupla** (ou spawn impossível):
  wrapper `prompt failed after restart:` (`client.go:824`) + needles de
  `isTransportError` (`client.go:860-874`: broken pipe, closed the
  connection, agent not running, initialize failed, session/new failed;
  mais `acp: spawn` de `EnsureStarted:378`, que NÃO entra no retry).
  Chega ao daemon como `turns.Event{Type:"turn-completed",
  Status:"failed", Error:<texto>}` via `finishTurn` (`turns.go:731-751`)
  → `Options.Emit` (sink já ligado em `daemon.go:650`).
- **Recovered**: `turn-completed` com `Status:"completed"` = provider
  serve um turno inteiro; limpa contagem e holds da fonte.
- **Não são sinal**: `interrupted` (cancel/timeout do usuário),
  `stopReason:"refusal"`/resposta vazia (erro sintético sem needles),
  erro RPC genérico (`acp error -32xxx`, `wireError` **não exportado** —
  sem `errors.As` possível fora de `acp`), frame `error`/`turn_failed`
  (código único, sem causa).
- **Sign-in required: o ACP NÃO expõe.** Sem método auth, sem código de
  erro, sem stopReason no cliente (`client.go` inteiro; grep auth/401/
  login só acha comentários). Blueprint Rust diz o mesmo: exige captura
  de auth-failure real em device (Class A). Logo: **nada de classificar
  sign-in por texto genérico**. O seam existe e fica gated: needles de
  sign-in só valem se o coordenador configurar (após captura real),
  ou probe injetável `SignInProbe`.

### Desenho

- `turns/queue_hold_provider.go`: classificador puro
  (eventos/erro → restart/sign-in/recovered/none), `QueueHoldProviderSource`
  (implementa `queue.ProviderLifecycleSource` pull + observer push com
  debounce por falhas consecutivas; default threshold 1 turno observado =
  já é morte dupla pelo retry interno do ACP), sink = interface que
  `*queue.LifecycleFinal` já satisfaz (`Restart/SignInRequired/Recover`),
  seams `ProviderForAgent` (default `opencode`, const existente),
  `SignInNeedles`, `SignInProbe`, `Wired`. Zero-value/nil seguros.
- `teamapi/queue_hold_provider.go`: attach gated `WithQueueHoldProvider`
  sobre interface-seam (teamapi não pode importar turns — ciclo), flipa
  só o que a fonte declara wired: restart com fonte wired, sign-in só
  com probe/needles. Dois caminhos de fiação documentados (push Path A
  recomendado; pull Path B via `Providers:` só com sign-in wired).
- Próximo: implementar + testes herméticos + ciclo focado no PC.

## Marco: implementação concluída

- `go/internal/turns/queue_hold_provider.go` — classificador puro
  (falha→restart/sign-in, evento→+recovered) + `QueueHoldProviderSource`:
  implementa `queue.ProviderLifecycleSource` (pull) e observer push
  (`ObserveEvent`/`ObserveTurnResult`) com a mesma máquina de estados,
  debounce por falhas consecutivas (default 1 turno observado = morte
  dupla pelo retry interno do ACP), transições once-only para o sink
  (`*queue.LifecycleFinal` satisfaz a interface), seams injetáveis
  (`ProviderForAgent`, `SignInNeedles`, `SignInProbe`, `Threshold`,
  `Wired`, `OnTransition`), nil/zero seguros.
- `go/internal/teamapi/queue_hold_provider.go` — announcer dividido
  `WithQueueHoldProvider` sobre interface-seam: flipa `queue-hold-v1`
  só com fonte wired; `queue-hold-sign-in-v1` só com fonte wired **e**
  seam de sign-in (probe/needles). Strings conferidas contra
  `queue.Lifecycle*` antes do flip.

## Relatório final

### 1. Arquivos criados

- `go/internal/turns/queue_hold_provider.go` — fonte real de lifecycle:
  classifica morte do processo ACP (transport-death pós-retry/spawn) em
  restart, conclusão de turno em recovered, sign-in só via seam gated;
  pull (`ProviderLifecycle`) + push (`ObserveEvent`) + attach de sink.
- `go/internal/turns/queue_hold_provider_test.go` — classificadores
  (22 subtests), debounce/recovery, gates de sign-in, probe, guards,
  integração com `queue.LifecycleFinal` real, concorrência.
- `go/internal/teamapi/queue_hold_provider.go` — attach gated dividido
  por braço (restart/sign-in anunciam independentemente).
- `go/internal/teamapi/queue_hold_provider_test.go` — matriz de anúncio
  (5 subtests) + constantes + nil router.
- `docs/lanes/queue_hold_provider.md` — este relatório.
- Nenhum arquivo existente editado por esta lane; `go.mod` intocado
  (as modificações em `git status` são de lanes paralelas/orquestrador
  no mesmo worktree).

### 2. Implementado vs. bloqueado

Implementado e testado:

- **Restart (fonte real, fecha com fiação §3)**: falha de turno com
  texto de transporte do próprio host (`prompt failed after restart`,
  broken pipe, closed the connection, agent not running, initialize/
  session-new failed, `acp: spawn`) = processo morreu e o retry interno
  do ACP falhou (ou spawn impossível). Debounce configurável; recovery
  em turno completado; hold projetado/emitted pelo `LifecycleFinal`
  existente (gate queued incluso).
- **Recovered**: turno completado limpa contagem + holds observados,
  uma única transição.
- **Sign-in (seam pronto, gated)**: needles exatas configuráveis ou
  `SignInProbe` autoritativo no pull. recovery NÃO limpa sign-in de
  probe (probe decide).
- **Pull**: `ProviderLifecycle` satisfaz `queue.ProviderLifecycleSource`;
  `LifecycleFinalDeps()` liga `Providers` numa linha (Path B abaixo).

Bloqueado (honesto, nada fabricado):

- **`queue-hold-sign-in-v1` NÃO anunciada/sem sinal por default**: o ACP
  não expõe auth (sem método, código ou stopReason; `wireError` é
  não-exportado). Texto de auth genérico classifica `none` (testado).
  Ativa só quando o coordenador configurar wording capturado em device
  real ou um probe com estado de auth real — aí anuncia sozinha.
- **`queue-hold-v1` anunciada só após as linhas §3** (rota+produtor+
  teste existem nesta lane; sem o forward de eventos no Emit ela não
  pode afirmar wired).
- Divergência vs Bun `isReplacingCli`: lá o host troca o CLI por
  baixo; aqui o sinal é morte repetida do processo por turno (cliente
  efêmero). O efeito no snapshot é o mesmo (fila esperando o provider),
  a causa é observada, não presumida.

Anúncio: **`queue-hold-v1`: sim, após §3** (produtor real de transporte).
**`queue-hold-sign-in-v1`: não** (sem seam; anuncia sozinha quando houver).

### 3. Linhas do coordenador (exatas)

Path A — push (recomendado):

1. `go/internal/daemon/daemon.go:100` — após `turns *turns.Driver` (linha
   100 atual), campo novo no struct `Daemon`:
   `holdProvider *turns.QueueHoldProviderSource`
2. `go/internal/daemon/daemon.go:652` — dentro do `Emit` de
   `turns.New(...)`, como PRIMEIRA instrução (antes do branch do glue,
   para valer com ou sem bridge):
   ```go
   Emit: func(ev turns.Event) {
       if d.holdProvider != nil {
           d.holdProvider.ObserveEvent(d.ctx, ev)
       }
       if d.notices != nil { ... (existente)
   ```
3. `go/internal/daemon/admin.go:299-309` — logo após o bloco
   `queueFinal := ...` + `WithQueueLifecycleFinal` (linha 309 `}`),
   antes de `attachedAudit :=` (linha 310):
   ```go
   d.holdProvider = turns.NewQueueHoldProviderSource(turns.QueueHoldProviderDeps{
       Sink:  queueFinal,
       Wired: true, // Emit acima já encaminha todo evento
   })
   if announced := d.router.WithQueueHoldProvider(d.holdProvider); len(announced) > 0 {
       d.logf("daemon: queue hold provider attached: %v", announced)
   }
   ```
   `Providers` segue nil no `LifecycleFinalDeps` (pull desligado;
   `WithQueueLifecycleFinal` não flipa holds). Imports: `admin.go` já
   importa `queue` (linha do mount atual) e `turns` se já referenciado
   no arquivo — conferir na fiação; `daemon.go` já importa `turns`.

Path B — pull (só com seam de sign-in configurado): trocar o mount por
`Providers: holdSource` (ou `source.LifecycleFinalDeps(deps)`) e
NÃO depender do announcer dividido — o `WithQueueLifecycleFinal`
existente flipa os dois. Sem seam de sign-in, NÃO usar o Path B
(anunciaria sign-in sem produtor).

Opcional (qualquer path): `go/internal/queue/runtime.go:1172`
`projectHold(source, false, false)` → `(source, false, true)` — já
registrado nas lanes queue_lifecycle*; sem isso o sign-in nunca projeta
nos snapshots comuns (`SnapshotWithHold`/worker), só no emitter do final.

### 4. Testes escritos e executados

Comandos (workdir `go/`, `GOMAXPROCS=4`):

- `gofmt -w` nos 4 arquivos novos; `gofmt -l` limpo.
- `go build ./internal/turns ./internal/queue ./internal/teamapi` → ok.
- `go vet ./internal/turns ./internal/queue ./internal/teamapi` → limpo.
- `go test ./internal/turns -run 'TestClassifyQueueHoldProvider|TestQueueHoldProvider' -count=1`
  → `ok 0.012s` (classifier 14 subtests, eventos 8, debounce/recovery,
  threshold default, sign-in gated, probe, ObserveTurnResult, guards,
  integração LifecycleFinal, concorrência).
- `go test ./internal/teamapi -run 'TestQueueHoldProvider|TestWithQueueHoldProvider' -count=1`
  → `ok 0.014s` (constantes, matriz gated 5 subtests, nil router).
- `go test -race ./internal/turns -run 'TestQueueHoldProvider|TestClassifyQueueHoldProvider' -count=1`
  → `ok 1.045s`.
- `go test ./internal/turns ./internal/queue ./internal/teamapi -count=1`
  → `ok 1.138s / 2.170s / 5.512s` (suítes completas das 3 packages).
  Nada de `go test ./...`, sem commit/push.

### 5. Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane queue_hold_provider (2026-12-09): fonte real de lifecycle do
> provider em `turns.QueueHoldProviderSource` — classifica a morte do
> processo ACP (transport-death após o retry interno, ou spawn falho)
> em hold `provider-restart` com debounce, turno completado em
> recovered, erros genéricos/cancel/refusal em none. Sign-in segue
> gated: o ACP não expõe auth; seam pronto (needles capturadas em
> device ou probe) e capability só anuncia com seam configurado.
> `teamapi.WithQueueHoldProvider` flipa cada hold só com seu braço
> wired. Testes focados + race verdes; aguarda fiação do coordenador
> (Emit → ObserveEvent, bind no LifecycleFinal, attach).

### 6. Riscos/divergências honestas

- Classificação de restart é por **texto de erro do próprio host**
  (needles espelhando `acp.isTransportError`, não-exportado): se o
  `internal/acp` mudar as strings, `queueHoldProviderTransportNeedles`
  precisa acompanhar (comentário no código aponta os dois lados).
  Erro RPC com código não é acessível (`wireError` unexported) — um
  helper exportado no `acp` seria o fix estrutural (coordenador).
- Cliente ACP é efêmero por turno: morte do processo não persiste
  entre turnos; o hold significa "provider não serviu os últimos
  turnos", não "swap em andamento" (Bun). Com binário quebrado, todo
  turno novo renova a falha; o hold só limpa com um turno completado.
- Sem TTL: hold levantado sem turnos seguintes fica armazenado mas
  nunca projeta (projeção exige delivery queued); na próxima mensagem
  o turno roda e decide (sucesso limpa, falha renova).
- `SignInProbe` é asserção do coordenador como `CreationWired` foi:
  probe fabricado anunciaria sign-in sem produtor — o default nil +
  needles vazias é o estado honesto.
- Worktree compartilhado com lanes paralelas editando
  `daemon.go`/`admin.go` durante a lane: linhas §3 conferidas na
  leitura final (daemon.go:100/652, admin.go:299-310); reconferir na
  aplicação se houver drift.

