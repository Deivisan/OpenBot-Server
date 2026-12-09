---
lane: queue_lifecycle_final
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T15:42:53-03:00
---

# Lane queue_lifecycle_final

Objetivo: fechar `queue-hold-v1`, `queue-hold-sign-in-v1`, `queue-welcome-v1`,
`agent-welcome-v1`, `member-leave-v1` ligando o lifecycle da lane
`queue_lifecycle` ao daemon/queue real (provider restart/sign-in, welcome
driver, member store) sem editar compartilhados. Só arquivos novos com
prefixo `queue_lifecycle_final_` em `go/internal/queue/` e
`go/internal/teamapi/`.

## Marco: início + leitura

- Host: PC por brief (nproc=16, worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`).
  `test -d /sys/class/thermal` existe neste Linux; nproc+caminho+brief
  confirmam PC (mesma nota da lane anterior). Ciclo focado liberado.
- Skills: golang-how-to, golang-context, golang-concurrency, golang-testing.
- Lido: `docs/lanes/queue_lifecycle.md` (seam puro + linhas do coordenador),
  `internal/queue/{lifecycle,queue_ext,hold}.go`, `runtime.go` (via grep),
  `internal/teamapi/{queue_hold,queue_ext,welcome_naming}.go`,
  `internal/turns/welcome_naming.go`, `internal/daemon/{daemon,admin,events}.go`,
  `internal/teamapi/{agent_create,agent_create_attach_wiring,baseline_caps_ext,key_rotation}.go`,
  núcleo do Router (`teamapi.go`, `admin.go:setAnnouncedLocked`).
- Estado real hoje (difere da lane anterior):
  - **Welcome tem produtor real**: `POST /v1/agents` existe
    (`agent_create.go`, handler chama `Welcome.DeliverWelcome:523` quando o
    peer reivindica `agent-welcome-v1`) e o daemon já anexa em
    `daemon/admin.go:297-308` (`Welcome: d.turns`, `Sender: d.turns`);
    `WithAgentCreateCapabilities` anuncia welcome pair só com Store+Welcome.
    Projeções por peer já ligadas (`daemon.go:664 WithWelcomeNaming`,
    `events.go:422-425 WireQueueEventWelcomeForPeer`).
  - **Hold sem fonte real**: nenhum sinal `isReplacingCli`/
    `awaitsEndpointReload`/`stoppedTurnBlocks`/`ownChatHold=="sign-in"`
    existe no host Go (cliente ACP novo por turno, provider único opencode).
    Nada a fabricar: hold pair fica **gated** (só anuncia com
    `ProviderLifecycleSource` injetado pelo coordenador).
  - **Member-leave**: roster real é `openbot-team-server-v2.json`
    (lido por `account.loadIdentity`; escrito atomicamente por
    `account.IdentityWriter`; teamapi já lê o arquivo em `key_rotation.go`).
    Bun: `route-team.ts:71-74` remove o membro requerente -> 204;
    `TeamStore.removeMember` recusa owner e filtra sessões do membro.
    `account.Client` Go não tem remove-member central; o equivalente local
    é a remoção no team file com preservação de campos desconhecidos.
- Desenho:
  - `queue/queue_lifecycle_final.go`: `LifecycleFinal` monta o
    `Lifecycle` puro com fontes injetadas + emitter daemon-shaped
    (`func(agentID, Snapshot)`, constrói evento via `ChangedEventFor`),
    métodos `Refresh`/`RefreshAll`/`Restart`/`SignInRequired`/`Recover`/
    `CancelSignIn`, delegação welcome/member-leave, guardas de anúncio
    finais (welcome exige delivery **e** `CreationWired`), runner de
    polling `Run`/`Start`/`Stop` com ctx (exit garantido), adapters-func.
  - `teamapi/queue_lifecycle_final.go`: `WithQueueLifecycleFinal` gated
    (route `POST /v1/team/leave` + flip de manifest só com produtor;
    defs ensured unannounced sem fonte), handler 204/400/404 honesto, e
    `QueueLifecycleFinalMemberStore` (fonte `queue.MemberLeaveSource`
    sobre o team file: owner recusado, sessões filtradas, escrita atômica
    0600 preservando desconhecidos).
- Próximo: implementar os 4 arquivos Go + testes herméticos, rodar focado.

## Marco: implementação concluída

- `go/internal/queue/queue_lifecycle_final.go` — `LifecycleFinal`:
  monta o `Lifecycle` puro com fontes reais injetadas + emitter
  daemon-shaped via `ChangedEventFor`; `Refresh`/`RefreshAll`
  (dedupe, continua em erro, `OnError`), `Restart`/`SignInRequired`/
  `Recover`/`CancelSignIn`, delegação welcome/member-leave, guardas
  finais (`WelcomeAnnounceable` = delivery **e** `CreationWired`),
  runner `Run`/`Start`/`Stop` com ctx (polling do
  `ProviderLifecycleSource`; sem fonte responde
  `ErrLifecycleUnavailable` na hora), adapters-func
  (`ProviderLifecycleSourceFunc` etc.). Zero/nil seguros.
- `go/internal/teamapi/queue_lifecycle_final.go` —
  `WithQueueLifecycleFinal` gated (defs ensured; flips só com
  produtor completo e string conferida contra as constantes
  `queue.Lifecycle*`; rota `POST /v1/team/leave` registrada no
  mesmo attach que anuncia `member-leave-v1`; handler 204/400/404/409).
  `QueueLifecycleFinalMemberStore`: fonte `queue.MemberLeaveSource`
  sobre `<userData>/openbot-team-server-v2.json` (mesmo arquivo do
  `key_rotation.go`): seleção de host por `activeAccountId`
  (paridade `account.loadIdentity`), owner recusado, sessões do
  membro filtradas, campos desconhecidos preservados, escrita
  atômica 0600 (temp+rename), erros de IO colapsados sem vazar path.
- Testes: ver §4. Nenhum arquivo existente editado; `go.mod` intocado.

## Relatório final

### 1. Arquivos criados

- `go/internal/queue/queue_lifecycle_final.go` — montagem final do
  lifecycle (emitter + apply/recover/cancel + runner + guardas).
- `go/internal/queue/queue_lifecycle_final_test.go` — fluxo hermético
  de hold/welcome/member/runner na queue.
- `go/internal/teamapi/queue_lifecycle_final.go` — attach gated +
  handler leave + member store sobre o team file.
- `go/internal/teamapi/queue_lifecycle_final_test.go` — matriz de
  anúncio, erros do handler e store em `t.TempDir()`.
- `docs/lanes/queue_lifecycle_final.md` — este relatório.

### 2. Implementado vs. bloqueado

Implementado e testado:

- **Hold (mecanismo completo, fonte gated)**: `Refresh` aplica a
  precedência Bun restart>sign-in sobre qualquer
  `ProviderLifecycleSource`; `Restart`/`SignInRequired`/`Recover`/
  `CancelSignIn` para callbacks diretos; emitter só em mudança real
  com delivery `queued` (snapshot `SnapshotWithExtHold` validado via
  `ChangedEventFor`); runner de polling com exit garantido por ctx.
- **Welcome (produtor real, fecha)**: `d.turns` satisfaz
  `WelcomePendingSource`+`WelcomeDeliverySource`; o caller de
  criação existe e está ligado no daemon (`admin.go:297-308` →
  `DeliverWelcome`), `SkipWelcome` já é chamado em
  `turns.go:1121,1177`, e as projeções por peer já estão ligadas
  (`WithWelcomeNaming`, `events.go:422-425`). O attach final só
  re-aserta o par welcome com `CreationWired` (idempotente com o
  anúncio do agent-create attach).
- **Member-leave (produtor real novo, fecha com fiação)**:
  `QueueLifecycleFinalMemberStore` remove o membro requerente do
  roster real (team file), recusa owner, filtra sessões, preserva
  desconhecidos; rota `POST /v1/team/leave` -> 204. Sem o store,
  rota não registra e 404 honesto (testado).

Bloqueado (honesto, nada fabricado):

- **`queue-hold-v1`/`queue-hold-sign-in-v1` NÃO anunciadas no daemon
  atual**: não existe sinal real de replace/reload de CLI de provider
  nem drain de sign-in neste host (nenhum equivalente a
  `isReplacingCLI`/`awaitsEndpointReload`/`stoppedTurnBlocks`/
  `ownChatHold=="sign-in"` em `go/internal/` — grep sem hits fora da
  lane queue). Ativa quando o coordenador injetar um
  `ProviderLifecycleSource` real no mount abaixo: o attach anuncia o
  par sozinho.
- Divergência documentada do member-leave vs Bun `HostService.removeMember`:
  sem DELETE no diretório central (`account.Client` não tem
  removeRemoteMember), sem revoke de sessão WebRTC e sem os forgets
  de pins/notification-levels/roles. O núcleo (roster + sessões do
  team file) é real; os forgets são linhas opcionais do coordenador (§3.4).

Anúncio nesta lane: **welcome pair** (já anunciada pelo create attach
em produção; re-asertada só com produtor+criação), **member-leave-v1**
(só após a linha §3.1 — rota+produtor+teste existem), **hold pair: não**
(sem fonte).

### 3. Linhas do coordenador (exatas)

1. **Mount + attach final** — `go/internal/daemon/admin.go`, logo
   após o bloco do create attach (linha 308 `}`), antes de
   `attachedAudit := ...` (linha 309):
   ```go
   queueFinal := queue.NewLifecycleFinal(queue.LifecycleFinalDeps{
       Runtime:         d.queue,
       WelcomePending:  d.turns,
       WelcomeDelivery: d.turns,
       MemberLeave:     teamapi.NewQueueLifecycleFinalMemberStore(d.userData),
       Emit:            d.emitQueueChanged,
       CreationWired:   len(attachedCreate) > 0,
   })
   if attachedFinal := d.router.WithQueueLifecycleFinal(queueFinal); len(attachedFinal) > 0 {
       d.logf("daemon: queue lifecycle final attached: %v", attachedFinal)
   }
   ```
   Junto: adicionar o import `queue` em `admin.go:29` (após a linha
   `"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"`):
   `"github.com/Deivisan/OpenBot-Server/go/internal/queue"`.
   `Providers` fica nil de propósito (sem fonte real — ver §2);
   quando existir, preencher `Providers:` e o par hold anuncia sem
   mais nenhuma mudança. Opcional nesse futuro: logo após o mount,
   `if queueFinal.HoldAnnounceable() { queueFinal.Start(d.ctx, d.knownAgentIDs) }`.
2. **Projeção sign-in nos snapshots comuns** —
   `go/internal/queue/runtime.go:1172`:
   `projectHold(source, false, false)` → `projectHold(source, false, true)`
   (senão `SnapshotWithHold` — eventos do worker (`worker.go`) e
   respostas de edit — nunca projeta hold `sign-in`; a projeção do
   emitter desta lane já usa `SnapshotWithExtHold`).
3. **(Futuro, com fonte de provider)** nenhum flip manual em
   `teamapi/queue_hold.go` é necessário: `WithQueueLifecycleFinal`
   já faz os dois `setAnnouncedLocked` gated por
   `HoldAnnounceable()`. Idem welcome (não passar `WelcomeDriver`
   ao `WithQueueExt` em `admin.go:89-93` — o announcer único segue
   sendo o create attach + este re-assert).
4. **(Opcional, forgets Bun do leave)** embrulhar o store no mount:
   `MemberLeave: queue.MemberLeaveSourceFunc(func(ctx context.Context, id string) error { if err := store.LeaveTeam(ctx, id); err != nil { return err }; /* pins/levels forgets reachable here: svc */ })` — só onde os stores estiverem em escopo; não bloqueia o anúncio.

### 4. Testes escritos e executados

Comandos (workdir `go/`, `GOMAXPROCS=4`):

- `go build ./internal/queue ./internal/teamapi ./internal/turns` → ok
  (nota: em rodada anterior o build falhou por
  `feedback_final_phone.go:36 undefined: feedbackFinalPresent`,
  WIP não-commitado de lane paralela no mesmo worktree; ao final a
  lane `feedback_final` completou o helper e o build plain passou —
  nenhum arquivo alheio foi tocado).
- `go vet ./internal/queue ./internal/teamapi ./internal/turns` → limpo.
- `go test ./internal/queue -count=1` → `ok 2.173s` (suíte completa
  da package, inclui os 8 testes novos `TestQueueLifecycleFinal*`:
  refresh/emitter, sem-queued silencioso, transições diretas,
  `RefreshAll` dedupe+continua, guardas (8 subtests), delegação,
  zero/nil, runner start/stop).
- `go test -race ./internal/queue -run TestQueueLifecycleFinal -count=1`
  → `ok 1.016s`.
- `go test ./internal/teamapi -run 'TestQueueLifecycleFinal|TestQueueExt|TestQueueHold' -count=1`
  → `ok 0.021s` (novos: constantes conferidas, gated sem produtor
  (404 honesto na rota), matriz de anúncio (5 subtests), handler
  400/404/409, member store em `t.TempDir()` (remove+sessões,
  recusas owner/ghost/vazio/cancelado/sem-store, rota end-to-end 204→404/400)).
- `gofmt -l` nos 4 arquivos novos: limpo. Nada de `go test ./...`.

### 5. Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane queue_lifecycle_final (2026-12-09): montagem final do
> lifecycle sobre o seam da lane queue_lifecycle —
> `queue.LifecycleFinal` (emitter daemon-shaped, Refresh/Recover/
> Cancel, runner com ctx) + `teamapi.WithQueueLifecycleFinal`
> gated. Welcome fecha com produtor real (create attach já ligado;
> skip já chamado em turns.go). Member-leave fecha com produtor
> novo: `QueueLifecycleFinalMemberStore` sobre o team file
> (owner recusado, sessões filtradas, 204) + rota no mesmo attach
> que anuncia. Hold pair segue NÃO anunciada: sem sinal real de
> provider restart/sign-in neste host; anuncia sozinha quando o
> coordenador injetar `ProviderLifecycleSource`. Testes focados
> verdes (build/vet/test + race na queue).

### 6. Riscos/divergências honestas

- Member store em `teamapi` escreve o arquivo do `account`: mutex
  próprio vs mutex do `IdentityWriter` → update de identidade
  concorrendo com um leave é last-writer-wins no arquivo inteiro
  (rename atômico: nunca arquivo rasgado). Ideal: o `account` ganhar
  o `RemoveMember` sob o mesmo lock e esta fonte virar delegação.
- Sem forgets pós-leave (pins/levels/roles/revoke remoto) e sem
  DELETE central — ver §2/§3.4. Entradas órfãs por membro removido
  ficam inertes (só são lidas para aquele membro).
- `CreationWired` é asserção do coordenador (bool no mount), não
  prova estrutural: se o daemon montar `true` sem o create attach,
  o par welcome anuncia sem produtor alcançável. A linha §3.1 deriva
  o bool de `len(attachedCreate) > 0` para não mentir.
- Runner é polling (5s default) sobre fonte pull; com fonte real
  event-driven o coordenador deve chamar `Refresh`/callbacks direto
  e não subir o runner.
- Congelado no tempo: `feedback_final_phone.go` de lane paralela
  quebrou o build do worktree durante a lane (resolvido pela lane
  dona); resultados acima são do build plain final.
