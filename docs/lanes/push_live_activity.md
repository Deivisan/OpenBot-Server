---
lane: push_live_activity
status: done
model: muse-ember-1.1-free
session: ses_da40f54ebffeAZ0n0q2l6xfC9k
host: pc
updated: 2026-12-09T14:58:48-03:00
---

# Lane push_live_activity — live-activity-push-v1 / -android-v1 / push-notification-workflows-v1

## Início (2026-12-09)

- Host: PC por brief (worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`; `nproc=16`. O probe `test -d /sys/class/thermal` dá `phone` nesta máquina, mas o brief/coordenador fixa PC — compilo/testo focado).
- Skills: `golang-how-to` + `golang-testing` + `golang-safety`.
- Lidos: `AGENTS.md`; inventário §push (`docs/go-parity-inventory.md:444-455,636,654` — os 3 MISSING/gated-off); contratos no fork @ pin (`live-activity-push-v1.ts`, `live-activity-push-android-v1.ts`, `push-notification-workflows-v1.ts` = só a constante da capability, sem rotas); Bun desktop `src/main/push-notifications.ts` + `live-activity-push.ts` + `team-api/route-live-activity-push.ts` + `route-push-notifications.ts`; Bun headless `packages/server-headless/src/main.ts:1046-1095`; Go `internal/teamapi/push_registration.go`, `push_threads.go`, `notif_rules_push.go`, `internal/push/{push,store,seal,relay,notif_rules_push}.go`, `internal/daemon/{daemon,notices}.go`, `teamapi.go` (defs/router), `tasks.go` (tabela de rotas).

## Evidência do fork (decisões)

- **Bun headless NÃO anuncia nem serve live-activity**: `main.ts` não passa `liveActivityPush` ao TeamApiServer (desktop anuncia `live-activity-push-v1` só com `liveActivityPush !== undefined` e `-android-v1` só com `supportsAndroid`, `team-api-server.ts:3833-3835`), passa `liveActivityShows: () => false` e o comentário `main.ts:1046-1050` diz: live activities/workflows "have no producer here and stay unwired". Workflows: desktop anuncia `push-notification-workflows-v1` só com `pushNotifications && workflows` (`team-api-server.ts:3881`) e entrega gated por `capabilities.has(...)` + `workflowDetail` + `workflowAllows` (`push-notifications.ts:465-530`), `sendWhileOpen`.
- **Desktop LiveActivityPushService é in-memory** (`Map`, sem store em disco) e depende de `DynamicIslandCoordinator` + runtime snapshot do agente — produtor que o host Go não tem. Este brief manda **store persistente** para as registrations: divergência deliberada e registrada (arquivo próprio `openbot-live-activity-push-v1.json`, 0600).
- **Política de anúncio (esta lane)**: rotas+store reais, mas capability só anunciada quando o coordenador declarar o produtor ligado (`LiveActivityDeps.Announce*`), espelhando as condições do desktop/Bun headless. Sem fabricar APNs/FCM: nenhum envio de live-activity novo; o produtor de workflows reusa o seam real existente `push.Service` (seal+relay centrais).

## Plano de arquivos (só novos, prefixo `live_activity_`)

1. `go/internal/push/live_activity_store.go` — tipos/validação do contrato (token iOS hex, token Android, secret 43→32B, locale ≤35 UTF-16, environment, photos ≤500 `avatar-*.{png,jpg,webp}`), `LiveActivityStore` persistente (Load/List/Register/Remove, dedupe por token, limite 500).
2. `go/internal/push/live_activity_workflow.go` — produtor workflows: `NotifyWorkflowFinished` no `*push.Service` (método novo em arquivo novo) com gates Bun (capability da registration, detail+allows presentes, muted/token/membro ativo, nível/rules) e envio via `sendWithRetry` existente (send-while-open, sem held).
3. `go/internal/teamapi/live_activity_routes.go` — `WithLiveActivityCapabilities(LiveActivityDeps)` + handlers register/remove iOS/Android (peer autenticado, gate de capability, body exato do codec, `200 {}`).
4. Testes: `go/internal/push/live_activity_store_test.go`, `go/internal/push/live_activity_workflow_test.go`, `go/internal/teamapi/live_activity_routes_test.go` (herméticos, `t.TempDir()`, fakes).

## Marco: implementação escrita + push verde (2026-12-09 14:57)

- Criados: `go/internal/push/live_activity_store.go`, `go/internal/push/live_activity_workflow.go`, `go/internal/teamapi/live_activity_routes.go` + 3 testes (`live_activity_store_test.go`, `live_activity_workflow_test.go`, `live_activity_routes_test.go`).
- `gofmt -w` ok. `go build ./internal/push` ok; `go vet ./internal/push` ok; `go test ./internal/push -run 'LiveActivity|NotifyWorkflowFinished' -count=1` → **ok** (store: shape/persistência/dedupe/load-drop/erros; workflows: selado kind=workflow, gates capability/detail/allows/nível, preview on/off, iOS sem token).
- **Bloqueio externo no momento**: `go build ./internal/teamapi` falha em `internal/mcp/uiblock_transport.go:172` (field/method `logf` duplicado) — arquivo untracked da lane `uiblock_transport`, fora do meu escopo; `teamapi` importa `mcp`. Não editei arquivo alheio. Retentando o build/test focado de `teamapi` quando a lane vizinha corrigir.

## Arquivos criados

- `go/internal/push/live_activity_store.go` — tipos/validação dos dois contratos + `LiveActivityStore` persistente (`openbot-live-activity-push-v1.json`, 0600, atômico): Load (missing/sintaxe = vazio, entradas inválidas fora), List (cópia defensiva), RegisterIOS/RegisterAndroid (dedupe por token entre sessões, teto 500, re-register idêntico = no-op sem escrita), Remove idempotente. Erro de persistência embrulha `ErrLiveActivityStorePersist`.
- `go/internal/push/live_activity_workflow.go` — produtor `push-notification-workflows-v1`: `(*Service).NotifyWorkflowFinished` + `WorkflowPushProducer{Detail, Allows}` + `WorkflowFinishedNotice`, com os gates do desktop (capability na registration, detail+allows presentes, token/muted/membro-ativo, rules ou nível, send-while-open via `sendWithRetry` existente).
- `go/internal/teamapi/live_activity_routes.go` — `WithLiveActivityCapabilities(LiveActivityDeps{Store, AnnounceLiveActivityIOS, AnnounceLiveActivityAndroid, AnnounceWorkflows})` + handlers register/remove iOS/Android (peer autenticado, gate por capability, body exato do codec, `200 {}`; erro de store = 400, erro de persistência = 500 `host_error`).
- Testes: `go/internal/push/live_activity_store_test.go`, `go/internal/push/live_activity_workflow_test.go`, `go/internal/teamapi/live_activity_routes_test.go`.

## Implementado vs. adiado/bloqueado

**Implementado e testado**
- Rotas `POST /v1/live-activity/registration[/remove]` e `/v1/live-activity/android-registration[/remove]` com o shape exato dos codecs (campos obrigatórios, sem chave extra): token iOS `^(?:[0-9a-f]{2}){8,256}$`, token Android `[A-Za-z0-9_:-]{32,4096}`, secret 43 chars→32 bytes, `environment` só iOS, locale ≤35 UTF-16, `away` bool (null rejeitado), photos ≤500 `{agentId,file}` com `avatar-<nome>.{png,jpg,webp}`.
- Store persistente próprio com reload, dedupe por token, arquivo 0600 e descarte de entradas inválidas no load.
- Produtor de workflows puro/seam: monta o `Notice` selável (kind `workflow` sempre, agentId = workflowId, título/body por preview, approval inclusive) e entrega pelo relay já existente do `push.Service` — gates testados com sender fake e payload des-selado no teste.
- Attach com política de anúncio por flag (espelho das condições do desktop).

**Adiado/bloqueado (honesto, com evidência)**
- **Nenhuma capability anunciada por esta lane no daemon**: o coordenador deve chamar o attach com os flags `false` até existirem produtores. Motivo: o host Go não tem o `DynamicIslandCoordinator`/snapshot de runtime nem sender de live-activity (o serviço desktop `live-activity-push.ts` inteiro depende disso), e o Bun headless também não anuncia (`main.ts` sem `liveActivityPush`, `liveActivityShows: () => false`). Para workflows, falta o call site "workflow terminou" no engine Go (existe `OnChanged` genérico, sem kind/texto do aviso) — o produtor está pronto e testado, a fiação do evento é do coordenador (linha 4 abaixo). Sem APNs/FCM fabricados: nenhum envio novo além do relay central já existente.
- Expiração de 12h das registrations do desktop: não aplicada (store persistente não expira; `registeredAtMs` fica registrado para o produtor futuro impor o prazo).

## Anúncio (resumo)

Não anunciadas (`live-activity-push-v1`, `live-activity-push-android-v1`, `push-notification-workflows-v1`): rota+store+produtor-de-workflows existem e estão testados, mas falta produtor real de live-activity e o call site de término de workflow. O attach só anuncia com o flag correspondente ligado pelo coordenador após ligar o produtor (condições idênticas às do desktop: `team-api-server.ts:3833-3835,3881`).

## Linhas do coordenador (âncoras por snippet — linhas de 2026-12-09 14:58, worktree compartilhada)

**1. `go/internal/teamapi/tasks.go`** — logo após a entrada `/v1/push-notifications/voice-call` (linha 216) no fim da tabela de rotas:
```go
{Method: "POST", Pattern: "/v1/live-activity/registration", Capability: "live-activity-push-v1"},
{Method: "POST", Pattern: "/v1/live-activity/registration/remove", Capability: "live-activity-push-v1"},
{Method: "POST", Pattern: "/v1/live-activity/android-registration", Capability: "live-activity-push-android-v1"},
{Method: "POST", Pattern: "/v1/live-activity/android-registration/remove", Capability: "live-activity-push-android-v1"},
```

**2. `go/internal/teamapi/teamapi.go`** — em `capabilityDefs()`, após a def `push-notification-voice-call-v1` (âncora `Name: "push-notification-voice-call-v1"`, linha 685):
```go
{
    // Live Activity registrations (live-activity-push-v1.ts).
    // Declared but unserved until WithLiveActivityCapabilities
    // attaches the handlers.
    Name: "live-activity-push-v1",
    Routes: []RouteRef{
        {Method: "POST", Path: "/v1/live-activity/registration"},
        {Method: "POST", Path: "/v1/live-activity/registration/remove"},
    },
    Announced: false,
},
{
    // Android Live Updates registration (live-activity-push-android-v1.ts).
    Name: "live-activity-push-android-v1",
    Routes: []RouteRef{
        {Method: "POST", Path: "/v1/live-activity/android-registration"},
        {Method: "POST", Path: "/v1/live-activity/android-registration/remove"},
    },
    Announced: false,
},
{
    // Marker only (push-notification-workflows-v1.ts has no routes):
    // announced when the daemon wires the workflow-finish producer.
    Name:      "push-notification-workflows-v1",
    Routes:    []RouteRef{},
    Announced: false,
},
```

**3. `go/internal/daemon/daemon.go`** — dentro do bloco push, logo após `d.router.WithPushThreads(svc)` (linha 380; `push` e `filepath` já importados no arquivo):
```go
liveActivityStore := push.NewLiveActivityStore(filepath.Join(userData, push.LiveActivityFileName))
if err := liveActivityStore.Load(); err != nil {
    d.logf("daemon: live activity registrations unavailable: %v", err)
} else {
    // No Dynamic Island producer in this host yet: the routes
    // serve and persist, the capabilities stay unannounced
    // (Bun headless parity). Flip the Announce* flags only
    // together with their producers (see the lane report).
    d.router.WithLiveActivityCapabilities(teamapi.LiveActivityDeps{Store: liveActivityStore})
}
```

**4. Ativação de `push-notification-workflows-v1`** (condição para `AnnounceWorkflows: true` no passo 3) — desenho mínimo para o coordenador:
- `go/internal/teamapi/workflows_runs.go`: campo novo em `WorkflowRunsDeps` ao lado de `OnChanged func(workflowID string)` (linha 210), ex. `OnWorkflowFinished func(step StoredWorkflowStep, end WorkflowStepEnd)`; invocar em `settleLocked` (linha 1215) quando `settled && end.Status == "done" && (step.Kind == "output" || step.Kind == "approval")`.
- `go/internal/daemon/daemon.go` (deps de `WithWorkflowRuns`, linha 576): passar o hook chamando `d.push.NotifyWorkflowFinished(ctx, producer, push.WorkflowFinishedNotice{Kind: ..., WorkflowID: step.WorkflowID, WorkflowTitle: detail.Summary.Title, Text: plain(end.Output), FallbackBody: <i18n do daemon>})`, com `producer.Detail` resolvendo via `workflowStore.Detail` (já usado no `TitleOf` logo abaixo, linhas 585-592) e `producer.Allows` = checagem de visibilidade do membro (mesma regra das rotas de workflows). Atenção à ordem: o bloco push (~380) roda antes do wiring de workflows (~576), então o attach/anúncio deve acontecer depois desse hook existir (mover a chamada do passo 3 para depois do bloco de workflows, ou anexar de novo).

## Testes executados (PC, focados)

```sh
gofmt -w <6 arquivos da lane>                                  # ok (gofmt -l limpo)
GOMAXPROCS=4 go build ./internal/teamapi ./internal/push      # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/push        # ok
GOMAXPROCS=4 go test ./internal/teamapi ./internal/push -run 'LiveActivity|NotifyWorkflowFinished' -count=1
# ok teamapi 0.011s · ok push 0.006s
GOMAXPROCS=4 go test -race ./internal/push -run 'NotifyWorkflowFinished' -count=1   # ok 1.014s
```

Cobertura: shape iOS/Android 200 `{}` + persistência (reload do arquivo, modo 0600), remove idempotente ×2, dedupe por token, 13 corpos inválidos → 400 (token/secret/environment/locale/nulls/foto/chave extra), sem peer → 401, sem capability declarada → 400, matriz de anúncio (flags off = nada anunciado mas rotas servem; flag on = anunciada + `Validate()` verde), store nil = attach no-op honesto, load descarta entradas inválidas, erro de persistência embrulha `ErrLiveActivityStorePersist` sem tocar a memória. Workflows: entrega selada (kind/agent/título/body conferidos des-selando), send-while-open, gates (sem capability, producer nil, detail ausente, allows recusa, kind inválido, output em `needs-me`), approval em `needs-me` entrega, preview off usa título do detail + fallback, iOS sem token ignorado.

Nota de ambiente: no meio da lane, `go build ./internal/teamapi` quebrou por ~1 min num arquivo untracked da lane vizinha `uiblock_transport` (`internal/mcp`); corrigido pela lane dona, build/teste verdes depois. Nenhum arquivo fora do prefixo `live_activity_` foi criado/editado por esta lane (além deste relatório).

## Rascunho de entrada para `docs/go-migration-prompt.md` (Progresso)

> Push tail fechado em código (lane `push_live_activity`): rotas de registration/remove de live-activity iOS/Android com store persistente próprio (`openbot-live-activity-push-v1.json`), validação integral dos codecs e produtor `push-notification-workflows-v1` (`NotifyWorkflowFinished`: gates de capability/detail/allows/rules/nível do desktop, entrega selada pelo relay existente). Nada anunciado ainda — sem produtor Dynamic Island no host Go (paridade com o Bun headless, que também não anuncia) e sem o call site de fim de workflow no engine; attach pronto (`WithLiveActivityCapabilities`) com flags por capability para o coordenador ligar junto dos produtores. Testes focados verdes em `teamapi`+`push` (incl. `-race` no produtor).

## Riscos/divergências honestas

- **Store persistente ≠ desktop**: o Bun desktop guarda live-activity só em memória (expira em 12h); aqui persiste sem expiração (brief mandou persistente). Se o produtor futuro impuser o lifetime do desktop, `registeredAtMs` já está no arquivo.
- **Approval em nível `needs-me` entrega** (o "nothing" do Bun é nível de servidor do membro, sem seam no `push` do Go); com rules salvas, o verdict decide nos dois casos.
- **`Text` do workflow chega pré-limpo**: markdown/redaction são do chamador (daemon), como nos notices de turno; o produtor só faz trim. `FallbackBody` vazio ⇒ corpo cai para `Text`.
- **Remove é por sessão, não por plataforma** (uma registration por sessão, paridade com o Map do desktop): chamar o remove Android apaga também uma registration iOS da mesma sessão.
- Validação de `locale` permite string vazia (o codec `string(35)` permite; só o limite é imposto) — mesmo comportamento do decoder TS.

