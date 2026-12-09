---
lane: finished_attach
status: done
model: muse-ember-1.1-free
session: ses_da3f85643ffeHNiH5vLp8FbJ1e
host: pc
updated: 2026-12-09T15:31:36-03:00
---

# Lane finished_attach — fiação do hook OnWorkflowFinished (push_wire)

## Início (2026-12-09 15:19 -03:00)

- Host: PC por brief (worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`; `nproc=16`. O probe `test -d /sys/class/thermal` dá `phone` nesta máquina, como em lanes anteriores, mas o brief fixa PC — compilo/testo focado).
- Skills: `golang-how-to` + `golang-testing` + `golang-safety`.
- Lidos: `AGENTS.md`; `docs/lanes/push_wire.md` (hook `WorkflowFinishedHook`, `PushWireNotifier`, `NewPushWireWorkflowHook`, `WithPushWire`, linhas do coordenador 1–7) e `docs/lanes/push_live_activity.md` (store/produtor `NotifyWorkflowFinished`, política de anúncio); Go `internal/teamapi/push_wire_{workflow,attach}.go` + `push_wire_test.go`, `workflows_runs.go` (`WorkflowRunsDeps` ainda SEM o campo `OnWorkflowFinished` — linhas 1–3 do coordenador de `push_wire` não aplicadas), `live_activity_routes.go`, `hidden.go` (`Router.HiddenSetSnapshot` em `push_wire_attach.go:98`), `internal/push/live_activity_workflow.go`, `internal/daemon/daemon.go` (`d.push` linha 85/414, `workflowStore` linha 532, `WithWorkflowRuns` linha 651 — nenhum hook ligado ainda).

## Plano (só arquivos novos, prefixo `finished_attach_`)

1. `go/internal/teamapi/finished_attach_wiring.go` — `WorkflowFinishedWiring` + `FinishedAttachDeps` + `NewWorkflowFinishedWiring`: resolve notifier (explícito > `PushService`), store, hidden (explícito > `Router.HiddenSetSnapshot`), fallbacks PT-BR default, plain/emitter/logf e live-activity store (explícito > path); expõe `OnWorkflowFinished() WorkflowFinishedHook` (shape de `WorkflowRunsDeps`), `PushWireWorkflowDeps()`, `Ready()`, `Attach(router)` (anuncia `push-notification-workflows-v1` só com hook não-nil, via `WithPushWire` existente) e `ApplyTo`/`WithWorkflowRunsDeps` para montar `WorkflowRunsDeps` após o campo existir. Typed nils (notifier/store viva via interface, `*push.Service` nil) tratados como ausentes.
2. `go/internal/teamapi/finished_attach_test.go` — herméticos (`t.TempDir()`, fakes próprios com prefixo, `*push.Service` real quando preciso): derivação de notifier/store/hidden/fallbacks, gates nil/incompletos, hook output+approval, hidden suprime, attach só anuncia com hook ligado, typed-nil não anuncia.
3. Linhas exatas do coordenador no relatório final (campo em `WorkflowRunsDeps`, producer + call sites em `workflows_runs.go`, hook+attach no `daemon.go`).

## Marco: implementação escrita + build/vet verdes (2026-12-09)

- Criados: `go/internal/teamapi/finished_attach_wiring.go` (`FinishedAttachDeps`, `WorkflowFinishedWiring`, `NewWorkflowFinishedWiring`, `OnWorkflowFinished() WorkflowFinishedHook`, `Ready()`, `PushWireWorkflowDeps()`, `Attach(*Router) PushWireAttachResult`, defaults `FinishedAttachFallbackOutput/Approval`) e `go/internal/teamapi/finished_attach_test.go` (fakes próprios `finishedAttach*`; não depende do `push_wire_test.go` untracked).
- `gofmt -w` limpo; `GOMAXPROCS=4 go build ./internal/teamapi ./internal/push` ok; `go vet` ok após corrigir um `%v` sobre func value no teste. Testes focados verdes (seção final); a 1ª corrida travou 10 min num deadlock do próprio teste (mutex do emitter travado ao chamar o hook) — corrigido só no teste.
- Nenhum compartilhado editado (`workflows_runs.go`/`daemon.go` seguem sem o campo/hook: as linhas do coordenador abaixo são o passo que falta).

## Linhas do coordenador (âncoras atuais, 2026-12-09 — `daemon.go` sujo por lanes vizinhas, âncoras por snippet)

**1. `go/internal/teamapi/workflows_runs.go`** — campo novo em `WorkflowRunsDeps` após `OnChanged` (linha 210):
```go
OnWorkflowFinished WorkflowFinishedHook
```
campo no producer após `onChanged` (linha 223): `onWorkflowFinished WorkflowFinishedHook`; em `newWorkflowRunProducer` após `onChanged: deps.OnChanged,` (linha 294): `onWorkflowFinished: deps.OnWorkflowFinished,`.

**2. `go/internal/teamapi/workflows_runs.go` — call no settle** — em `settleLocked`, após `if settled { p.changed(step.WorkflowID) }` (linhas 1228-1230), antes do `return settled, nil`:
```go
if settled && p.onWorkflowFinished != nil {
	p.onWorkflowFinished(ctx, step, end)
}
```

**3. `go/internal/teamapi/workflows_runs.go` — call no park do approval** — em `executeLocked`, caso `"approval"` (linhas 1184-1192), dentro de `if moved { ... }` após `p.changed(step.WorkflowID)`:
```go
if p.onWorkflowFinished != nil {
	question := workflowNodeFieldText(node, "question")
	p.onWorkflowFinished(ctx, step, WorkflowStepEnd{Status: "approval", Output: &question})
}
```

**4. `go/internal/daemon/daemon.go` — wiring antes do runner** — logo antes do bloco `if workflowCipher, cerr := ...` (linha 656; `d.push` existe desde a linha 414, `workflowStore` desde a 532, `push`/`filepath` já importados):
```go
finishedWiring := teamapi.NewWorkflowFinishedWiring(teamapi.FinishedAttachDeps{
	PushService:      d.push,
	Store:            workflowStore,
	Router:           d.router,
	LiveActivityPath: filepath.Join(userData, push.LiveActivityFileName),
	Logf:             d.logf,
})
```

**5. `go/internal/daemon/daemon.go` — hook no deps + attach no mesmo branch de sucesso** — dentro do `else` do cipher, em `WithWorkflowRuns` (linha 659) após `OnChanged:` (linha 675): `OnWorkflowFinished: finishedWiring.OnWorkflowFinished(),`; e logo após a chamada fechar (linha 677 `})`, antes do `}` da linha 678):
```go
d.logf("daemon: finished_attach attached: %+v", finishedWiring.Attach(d.router))
```
Isto **substitui** as linhas 6–7 do relatório `push_wire` (hook literal + `WithPushWire` manual) num one-liner derivado e testado. Com o hook ligado, `Attach` anuncia `push-notification-workflows-v1` via `WithPushWire`; fora do branch de sucesso (sem runner) nada anuncia. Rotas live-activity + defs seguem as linhas 4–5 de `push_wire` (não repetidas aqui).

- Início da lane: nenhum arquivo Go existia e nenhum compartilhado foi editado.

## Arquivos criados

- `go/internal/teamapi/finished_attach_wiring.go` — `WorkflowFinishedWiring`/`FinishedAttachDeps`: deriva notifier (explícito > `PushService`, typed-nil fora), store (explícito > `NewWorkflowStore(DB)`), hidden (explícito > `Router.HiddenSetSnapshot` vivo), fallbacks PT-BR default, producer/plain/emitter/logf pass-through e live-store (explícito > path); `OnWorkflowFinished() WorkflowFinishedHook` no shape do futuro campo, `Ready()`, `PushWireWorkflowDeps()`, `Attach()` anunciando só com hook via `WithPushWire`.
- `go/internal/teamapi/finished_attach_test.go` — herméticos com fakes `finishedAttach*` próprios (não depende do `push_wire_test.go` untracked): derivação (10 subtestes), gates nil/incompletos/typed-nil (10), entrega output+approval+ctx nil, hidden suprime/unhide libera, matriz de anúncio do `Attach`, ponta-a-ponta no `*push.Service` real selando kind=workflow.
- Este relatório.

## Implementado vs. adiado/bloqueado

**Implementado e testado**: toda a derivação daemon→`PushWireWorkflowDeps` e o callback `OnWorkflowFinished()` pronto para o campo do coordenador; anúncio de `push-notification-workflows-v1` provado só com hook não-nil (+ live store, seam existente) e nunca com typed-nil/sem store/sem hook. Nenhuma capability anunciada por esta lane no daemon (fiação é do coordenador, abaixo) — `Attach` só anuncia quando o coordenador o chamar no branch de sucesso.

**Adiado (honesto)**: `ApplyTo`/`WithWorkflowRunsDeps` montando o struct — impossível compilar hoje sem o campo `OnWorkflowFinished` em `WorkflowRunsDeps` (arquivo compartilhado proibido); substituído pelo método no shape exato + linha do coordenador 5. Live-activity nativo segue bloqueado sem produtor (paridade `push_wire`).

## Testes executados (PC, focados)

```sh
gofmt -w finished_attach_wiring.go finished_attach_test.go        # limpo
GOMAXPROCS=4 go build ./internal/teamapi ./internal/push          # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/push            # ok (após fix %v no teste)
GOMAXPROCS=4 go test ./internal/teamapi -run 'FinishedAttach|PushWire' -count=1 -timeout 180s -v
# ok 0.020s — FinishedAttach: Derivation(10) Gates(10) HookDelivers HiddenSuppresses
# AttachAnnounceGate(6) DeliversThroughPushService; PushWire* sem regressão
GOMAXPROCS=4 go test -race ./internal/teamapi -run 'FinishedAttach' -count=1 -timeout 180s
# ok 1.118s
```

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> Fiação `finished_attach` pronta (código+testes, sem anunciar até o coordenador): `WorkflowFinishedWiring` deriva notifier (`PushService`), store (explícito ou via DB), hidden vivo do router e fallbacks PT-BR, e devolve `OnWorkflowFinished()` no shape de `WorkflowRunsDeps`; `Attach` anuncia `push-notification-workflows-v1` só com hook não-nil. Falta o coordenador aplicar as 5 linhas da lane (campo+producer+2 call sites em `workflows_runs.go`, wiring+hook+attach no `daemon.go`, substituindo as linhas 6–7 de `push_wire`). Testes focados verdes em `teamapi` (incl. `-race`).

## Riscos/divergências honestas

- `Attach` anunciar depende de três condições encadeadas pelo coordenador: campo/calls em `workflows_runs.go`, hook no deps E `Attach` dentro do branch de sucesso do cipher no daemon. Chamar `Attach` fora desse branch anunciaria um produtor que o engine nunca invoca — o header do wiring marca isso como load-bearing.
- Derivação de store via `DB` cria um `WorkflowStore` novo por chamada de `PushWireWorkflowDeps()` (wrapper stateless sobre o mesmo DB; funcional, mas o daemon deve passar o explícito compartilhado, como nas linhas do coordenador).
- `OnWorkflowFinished()` deriva a cada chamada (closures novas, mesma semântica): identidade de func não é estável entre chamadas — quem precisar comparar auditivamente deve guardar o valor uma vez, como `Ready()`/`Attach()` já fazem internamente por chamada.
- Semântica de entrega herdada de `push_wire` (output com target notifica ao settlar; approval sem fill/redaction) — não alterada por esta lane.
