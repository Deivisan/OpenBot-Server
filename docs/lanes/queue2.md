---
lane: queue2
status: done
model: opencode-go/muse-ember-1.1-free
session: ses_da4805ca3ffd2tXh3G1dlANclz
updated: 2026-12-09T13:05:00-03:00
---

# Lane queue2 — fila: hold/welcome/window + sidebar-layout pin + create/member-leave (adiados)

Write-only: nenhum build/test/vet/commit nesta lane; `gofmt -w` nos arquivos
novos. Prefixo de entrega: `queue_ext_`.

## Início (2026-12-09)

Lidos: `AGENTS.md`, `docs/go-migration-prompt.md` (2026-12-09, incl. Progresso
final), `docs/go-parity-inventory.md` §6 (tasks & queue: `queue-hold-v1.ts`
MISSING, `queue-welcome-v1.ts` MISSING; agents: `agent-welcome-v1` +
`agent-create-operation-v1` MISSING; sidebar DONE via extras),
`docs/bun-proposed-capabilities.md` (tasks & queue: os três holds/welcome
MISSING no p10; baseline: `queue-window-v1`, `sidebar-layout`, `member-leave-v1`
not-in-inventory). Skills: golang-how-to → golang-testing,
golang-error-handling, golang-concurrency, golang-context.

Fork Bun read-only `~/Projetos/openbot-0850` @ `5221b9a222` (conferido com
`git rev-parse --short HEAD`). Evidência do pin:

- `queue-hold-v1.ts`: caps `queue-hold-v1` + `queue-hold-sign-in-v1`;
  `withQueueHold`/`withQueueEventHold` (sending mode: sign-in só com as duas
  caps; provider inválido → null em sending).
- Produtor Bun (`src/backend/agent-service.ts:1577-1580,7379-7412`):
  `queueHold = channelHold ?? #providerRestartHold ?? #signInHold`;
  `#providerRestartHold` = `isReplacingCli(provider) ||
  drain.awaitsEndpointReload(agentId) || #stoppedTurnBlocks(agentId)`;
  `#signInHold` = `drain.ownChatHold(agentId) === "sign-in"`.
  Gate de entrega (`backend/agent/mailbox-sync.ts:247-251`): hold só entra no
  snapshot quando há delivery `queued`.
- `queue-welcome-v1.ts`: cap `queue-welcome-v1`; `supportsQueueWelcome` =
  protocol ≥ V10 + claim; `withQueueWelcome` só seta `welcome: true`.
  Produtor (`backend/mailbox-store.ts:984-999,1002-1030`): delivery com
  status queued/starting/running cuja mensagem tem `welcome === true`.
  Criação (`agent-service.ts:4015,4070-4077` + `route-agents.ts:256-264`):
  `POST /v1/agents` com `welcome = capabilities.has(agent-welcome-v1)`;
  o drain apaga/pula o welcome se o usuário escrever antes
  (`#skipWelcome`, `agent-service.ts:8137-8164`).
- `agent-welcome-v1.ts`: só a constante (sem rotas).
- `agent-create-operation-v1.ts`: `decodeAgentCreateOperation` (operationId
  UUIDv4); dedupe no `createAgent` (`agent-service.ts:4019-4035`) +
  `agentCreate` (`route-agent-helpers.ts:504-531`): name/description/
  avatarSeed/avatarHue/initialMessage/provider/model/reasoningEffort/
  operationId. O record nasce em `agent-store.ts:1642-1663` (`#createRecord`:
  provider/model/effort/access defaults, workspacePath, preview) e persiste
  via `database.replaceAgents` (`agent-store.ts:1638-1640`); depois
  `prepareAgentWorkspace` + `assignNewAgentModel` + thread + send inicial.
- `queue-window-v1` (literal, `current.ts:372`): `route-agent-queue.ts:49-55`
  `queueResponse` (protocol ≥ 7 + claim) e `:160-193` `queueWindow`:
  janela de 100 `completed` + orçamento
  `min(floor(2MiB*0.75), floor(1MiB*0.75)) = 786432` bytes; ativos
  (queued/starting/running) sempre ficam; não-completed antes de completed.
  Rota: `GET /v1/agents/{id}/queue` (`route-agent-queue.ts:79-81` →
  `agents.listQueue` → `mailboxSync.queueSnapshot` com hold+welcome).
- `sidebar-layout` (literal): `GET /v1/sidebar-layout` +
  `POST /v1/sidebar-layout/actions` (`route-agents.ts:210-219`, store
  `SidebarLayoutStore`, arquivo `openbot-sidebar-layout-v1.json`).
- `member-leave-v1` (literal `current.ts:371`): `POST /v1/team/leave`
  (`route-team.ts:71-74`) remove o membro requerente (store.removeMember /
  host removeMember p/ não-owner) + revoke + presence → 204.

Go existente conferido: `teamapi/queue_hold.go` (gate de claim fiado via
`WithQueueHoldGate`, daemon.go:521; caps NÃO anunciadas por falta de
produtor), `queue/runtime.go` (`SetRestart`/`ClearHold`/`CurrentHold` sem
chamador em produção — só `queue_test.go`; `applyHoldLocked` projeta com
`signIn=false` fixo, runtime.go:1172), `queue/hold.go` (`projectHold`),
`teamapi/welcome_naming.go` (`WithWelcomeNaming` fiado, daemon.go:480;
`WithAgentWelcome` existe e NÃO é chamado — sem caller de criação) +
`turns/welcome_naming.go` (`DeliverWelcome`/`IsWelcomePending`/
`SkipWelcome`; replay no drain já fiado em `turns.go:1740-1773`
`RunTurn`+`welcomeEntryWelcome`), `teamapi/attention_queue.go` (padrão
With*), `extras/service.go` (layout servido em `/v1/sidebar-folders*` via
`VisibleLayout`/`Layout.Mutate`; attach em `daemon/admin.go:63-79`),
`teamapi/baseline_caps_ext.go` (defs de `sidebar-layout`, `queue-window-v1`
e `member-leave-v1` já garantidas e NÃO anunciadas),
`teamapi/agent_ext.go:1614+` (`DecodeAgentExtCreateOperation` + registry de
dedupe já existem).

## Plano

1. `go/internal/queue/queue_ext.go`: `SetSignInHold` (precedência do Bun:
   restart já estocado vence), `ClearSignInHold` (só apaga sign-in),
   constantes de reason, `SnapshotWithExtHold` (projeção com sign-in +
   gate "só com delivery queued" do `MailboxSync.withHold`).
2. `go/internal/teamapi/queue_ext.go`: `WithQueueExt` —
   - `GET /v1/agents/{id}/queue` do seam `QueueExtSource`
     (`SnapshotWithExtHold`): welcome (gate existente), hold (gate
     existente), janela `queue-window-v1` (porte de `queueWindow`);
     anuncia `queue-window-v1` com a rota.
   - Wrap de janela no `queue/edit` (paridade `queueResponse` do Bun).
   - Rotas pin `GET /v1/sidebar-layout` +
     `POST /v1/sidebar-layout/actions` delegando ao extras
     (`DispatchMember` nos paths sidebar-folders); anuncia `sidebar-layout`.
   - `WelcomeDriver` opcional → delega a `WithAgentWelcome` (anuncia
     `agent-welcome-v1`+`queue-welcome-v1`); nil = não anuncia.
   - Decoder de create (`agentCreate` do pin, reusando
     `DecodeAgentExtCreateOperation`) + seam `QueueExtAgentCreator`
     documentados como contrato da lane de criação; NENHUMA rota
     `POST /v1/agents` registrada (adiado — ver abaixo).
   - `member-leave-v1`: sem store de membros no Go → def segue não anunciada.
3. hold caps (`queue-hold-v1`/`queue-hold-sign-in-v1`): setters+estado+gate
   entregues; NÃO anunciadas (nenhum lifecycle chama os setters em produção;
   anunciar seria afirmar hold que nunca aparece — mesma decisão de
   `queue_hold.go`). Condição de ativação no relatório final.

## Adiados (decisão desta lane, com evidência)

- `POST /v1/agents` (portanto `agent-welcome-v1`, `queue-welcome-v1` e
  `agent-create-operation-v1` anunciados): NÃO viável com segurança em lane
  write-only sem compilar. Exige escritor `replaceAgents` (comando
  `agents:agent.created:<uuid>` + evento), `#createRecord` completo,
  workspace, `assignNewAgentModel` contra provider vivo e o command log de
  idempotência — nada disso existe no host Go (nenhum
  `INSERT INTO projection_agents` em código não-teste). Um create parcial
  produziria `agent_json` fora do shape `AgentSummary` e agentes invisíveis
  ao Bun no próximo boot. Fica o decoder + o seam; a rota entra com a lane
  do escritor de agentes.
- `member-leave-v1`: o Go não tem store de membros escritível (identidade é
  leitura do account client; `route-team.ts` exige `TeamStore.removeMember`
  + revoke de sessão/presence). Sem produtor → não anunciar.

## Coordinator wiring (resumo; linhas exatas no relatório final)

- `daemon/admin.go` `AttachAdmin`: chamar `WithQueueExt` com
  `Queue: d.queue`, `Extras: svc`, `Welcome: d.turns`,
  `WelcomeDriver: nil` (até a lane de criação) — após `AddAdminRoutes`.
- Opcional (projeta sign-in também no `queue/edit` e nos eventos
  queue-changed): `queue/runtime.go:1172` trocar o 3º arg de
  `projectHold(source, false, false)` para `true`.

## Marcos (arquivos criados)

1. `go/internal/queue/queue_ext.go` — `SetSignInHold` (precedência do
   Bun: restart estocado vence; `SetRestart` sobrescreve sign-in),
   `ClearSignInHold` (só apaga sign-in), constantes
   `HoldProviderRestart`/`HoldSignIn`, `SnapshotWithExtHold`
   (projeção com os dois reasons + gate "só com delivery queued" do
   `MailboxSync.withHold`, mailbox-sync.ts:247-251).
2. `go/internal/queue/queue_ext_test.go` — projeção sign-in com/sem
   queued, precedência restart>sign-in nos dois sentidos,
   `ClearSignInHold` guardado, provider inválido nunca projeta,
   linha só-running sem hold, martelo concorrente dos setters.
3. `go/internal/teamapi/queue_ext.go` — `WithQueueExt`:
   `GET /v1/agents/{id}/queue` (welcome+hold gated, janela porecida),
   wrap de janela no `queue/edit`, rotas pin do sidebar delegando ao
   extras, anúncio de `queue-window-v1`/`sidebar-layout` com
   produtor, defs garantidas sem anunciar p/ hold/member-leave/
   welcome, decoder `DecodeQueueExtCreate` (porte do `agentCreate`)
   + seam `QueueExtAgentCreator` (sem rota registrada).
4. `go/internal/teamapi/queue_ext_test.go` — matriz de anúncios,
   gates hold/welcome por peer/protocolo na rota GET, janela
   (100 completed mais novos, orçamento de bytes, gates de
   protocolo/claim, no-trim), wrap no edit, rotas pin do sidebar
   (create→GET reflete), `POST /v1/agents` segue 405 (adiado),
   decoder válido/inválido (15 casos).

`gofmt -w` limpo nos 4 arquivos (conferido com `gofmt -l`: vazio).
Nenhum arquivo existente editado; nenhum build/test/vet/commit.

## Coordinator wiring (linhas exatas)

### 1. `go/internal/daemon/admin.go` — `AttachAdmin`, após o bloco do `AddAdminRoutes`

Âncora atual (admin.go:63-82):

```go
	attached := d.router.AddAdminRoutes(teamapi.AdminDeps{
		...
		Extras: svc,
		...
	})
	d.logf("daemon: admin attached: %v", attached)
	// Agent extras (lane agents2): waits, voices, host voice model and
```

Inserir entre o `d.logf("daemon: admin attached...")` e o comentário
`// Agent extras (lane agents2)`:

```go
	// Queue extensions (lane queue2): GET /v1/agents/{id}/queue com a
	// janela queue-window-v1 + rotas pin do sidebar-layout sobre o
	// extras acima. WelcomeDriver fica nil até a lane de criação de
	// agente entregar o caller do DeliverWelcome (aí ele anuncia
	// agent-welcome-v1/queue-welcome-v1 via WithAgentWelcome).
	attachedQueueExt := d.router.WithQueueExt(teamapi.QueueExtDeps{
		Queue:   d.queue,
		Welcome: d.turns,
		Extras:  svc,
	})
	d.logf("daemon: queue ext attached: %v", attachedQueueExt)
```

Ordem: `AttachAdmin` roda no fim do `New` (daemon.go:727), depois de
`WithTurnDriver`/`WithWelcomeNaming`/`WithQueueHoldGate`
(daemon.go:479-521) — o wrap de janela do edit precisa do handler
instalado e fica fora dos gates de hold/welcome. `d.queue` existe
desde daemon.go:326.

Efeito: anuncia `queue-window-v1` e `sidebar-layout`. NÃO anuncia
`queue-hold-v1`, `queue-hold-sign-in-v1`, `agent-welcome-v1`,
`queue-welcome-v1`, `agent-create-operation-v1` nem `member-leave-v1`
(sem produtor/chamador — ver "Anunciadas/adiadas").

### 2. (Opcional, recomendado) `go/internal/queue/runtime.go:1172` — sign-in também no edit/eventos

Hoje `SnapshotWithHold` (usado pelo worker, pelo `turns.QueueEdit` e
nos eventos) projeta com `signIn=false` fixo; o sign-in só aparece no
GET novo via `SnapshotWithExtHold`. Para projetar nas três superfícies
do Bun de uma vez:

antes (runtime.go:1172):

```go
	if projected, ok := projectHold(source, false, false); ok {
```

depois:

```go
	if projected, ok := projectHold(source, false, true); ok {
```

Sem isso o teste `TestSignInHoldProjectsWithQueuedGate` (que asserta o
drop atual) precisa do expect atualizado junto. O gate por peer já
está fiado (`WithQueueHoldGate` no edit, `WireQueueChangedForPeer`
nos eventos em daemon/events.go:358), então o flip não vaza hold p/
peer sem claim.

### 3. Ativação futura (NÃO fazer agora)

- Caps hold: quando um lifecycle real chamar
  `d.queue.SetRestart/SetSignInHold` (provider CLI sendo substituído /
  espera de sign-in no drain — hoje não existe no host ACP-per-turn),
  anunciar exige só religar as defs já garantidas, ex.:
  `r.setAnnouncedLocked(QueueHoldCapability)` num attach dedicado,
  junto do chamador e do teste do lifecycle. Não anunciar antes.
- Welcome/create: a lane do escritor de agentes registra
  `POST /v1/agents` reusando `DecodeQueueExtCreate` +
  `QueueExtAgentCreator`, chama `DeliverWelcome` (welcome) ou o send
  normal, e passa `WelcomeDriver: d.turns` no `WithQueueExt` acima
  (ou `d.router.WithAgentWelcome(d.turns)` após daemon.go:480) —
  isso anuncia `agent-welcome-v1` + `queue-welcome-v1` e destrava o
  `agent-create-operation-v1` com o registry de dedupe que já existe
  em `teamapi/agent_ext.go` (`AgentExtCreateOperationRegistry`).

## Anunciadas × adiadas

Anunciadas por esta lane (com o wiring §1): `queue-window-v1`
(rota+produtor runtime+teste), `sidebar-layout` (rotas pin+store
extras+teste).

Entregues mas NÃO anunciadas (produtor/chamador não existe em
produção — invariante do repo):
`queue-hold-v1`/`queue-hold-sign-in-v1` (setters+estado+gate prontos;
nenhum lifecycle chama `SetRestart`/`SetSignInHold`),
`agent-welcome-v1`/`queue-welcome-v1` (entrega no drain já fiada em
`turns.go:1740`; falta o caller de criação — `WithQueueExt` flipa via
`WithAgentWelcome` quando o coordenador passar `WelcomeDriver`).

Adiadas documentadas: `POST /v1/agents` +
`agent-create-operation-v1` (sem escritor `replaceAgents` no Go —
ver "Adiados" acima; decoder+seam entregues) e `member-leave-v1`
(sem store de membros escritível no Go).

## Testes escritos (não executados)

`go/internal/queue/queue_ext_test.go` (5 testes) e
`go/internal/teamapi/queue_ext_test.go` (7 testes + tabela de 15
casos do decoder): herméticos (fakes em memória, `extras.LoadService`
em `t.TempDir()`, zero rede/ACP/conta). Cobrem a matriz de anúncios,
os gates por peer (claim × protocolo) de hold/welcome, a janela
(100 completed, orçamento 786432 bytes com folga de contagem
verificada, gates), o wrap no edit, as rotas pin do sidebar contra o
store real do extras e o decoder campo a campo do pin.

## Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

2026-12-09 — Lane queue2 (fila: hold/window/welcome + sidebar pin):
`queue.SetSignInHold`/`ClearSignInHold` + `SnapshotWithExtHold`
(precedência restart>sign-in e gate queued-only do `withHold` do Bun)
e `teamapi.WithQueueExt` com `GET /v1/agents/{id}/queue` (hold/welcome
gated pelos helpers existentes + trim `queue-window-v1` portado de
`queueWindow`, orçamento 786432 B, teto de 100 completed), wrap de
janela no `queue/edit` e rotas pin `GET/POST /v1/sidebar-layout*`
delegando ao store do extras. Anunciadas com o wiring do coordenador:
`queue-window-v1`, `sidebar-layout`. Não anunciadas por decisão
honesta: `queue-hold-v1`/`queue-hold-sign-in-v1` (setters prontos, sem
lifecycle que os chame — host ACP-per-turn não tem restart/sign-in de
provider) e `agent-welcome-v1`/`queue-welcome-v1` (drain já entrega;
falta o caller de criação). Adiadas: `POST /v1/agents` +
`agent-create-operation-v1` (sem escritor `replaceAgents` no Go;
decoder `DecodeQueueExtCreate` + seam `QueueExtAgentCreator`
entregues) e `member-leave-v1` (sem store de membros escritível).
Testes herméticos escritos, não executados (write-only).

## Riscos / divergências honestas

- A janela conta bytes do JSON via `map[string]any` re-marshalado:
  tamanhos conferem com o `JSON.stringify` do Bun p/ estes shapes
  (sem escape de HTML; ordem de chaves não muda o total), mas um
  delivery com texto contendo `<>&` ou unicode fora do BMP pode
  divergir ±poucos bytes do orçamento exato — só afeta quantos
  completed antigos caem na borda, nunca os ativos.
- `SnapshotWithExtHold` gateia o hold em "algum delivery queued"
  (Bun `withHold`); o `SnapshotWithHold` pré-existente não gateia —
  a rota GET usa o novo; edit/eventos seguem sem o gate até o flip
  do wiring §2 (divergência pré-existente, não criada aqui).
- O decoder de criação replica o `agentCreate` campo a campo, mas
  `operationId` usa a semântica da camada de codec (UUIDv4 estrito,
  via `DecodeAgentExtCreateOperation`) e não a coerção frouxa do
  helper de rota do Bun; e `provider`/`model`/`reasoningEffort` null
  são rejeitados como no Bun (`!== undefined` + validador). Sem rota
  registrada, o risco hoje é zero em produção.
- As rotas pin do sidebar delegam ao extras via `DispatchMember`
  (mesma guarda de hidden/404 do handler de folders); `requireVisible`
  /`requireAgentLevel` do Bun não têm equivalente neste host (a
  sidebar é estado por membro, sem checagem de agente no GET — o POST
  actions mantém o 404 de agente hidden do extras).
- Nenhum teste foi executado (regra write-only): aridades conferidas
  contra as assinaturas atuais dos helpers reusados
  (`wrapWelcomeNamingHandler`, `decodeJSONObject`,
  `DecodeAgentExtCreateOperation`, `DispatchMember`), mas o
  compilador do orquestrador é quem prova.
