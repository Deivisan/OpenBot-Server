---
lane: push_wire
status: done
model: muse-ember-1.1-free
session: ses_da3fd3947ffek3SfSwUrsL4qYE
host: pc
updated: 2026-12-09T18:45:00-03:00
---

# Lane push_wire — fiação push-notification-workflows-v1 + live-activity

## Início (2026-12-09)

- Host: PC por brief (worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`; `nproc=16`). Skills: `golang-how-to` + `golang-testing` + `golang-safety` + `golang-context`.
- Lidos: `AGENTS.md`; inventário §push (`docs/go-parity-inventory.md:444-455,636,654`); relatório `docs/lanes/push_live_activity.md` (rotas/store/produtor prontos, suas linhas do coordenador 1–4); contratos no fork `/home/deivi/Projetos/openbot-0850` @ `5221b9a` (`live-activity-push-v1.ts`, `live-activity-push-android-v1.ts`, `push-notification-workflows-v1.ts` = só a constante, sem rotas); Bun desktop `src/main/push-notifications.ts:466-530`, `src/backend/workflows/workflows.ts:1246-1285`, `src/main/host-service.ts:1657-1682`; Go `internal/push/live_activity_{store,workflow}.go`, `internal/teamapi/live_activity_routes.go`, `workflows_runs.go`, `daemon/daemon.go`.

## Evidência do fork (decisões)

- **Bun notifica na origem**: `approval` dispara em `awaitApproval` (workflows.ts:1246-1251, texto = pergunta do nó); `output` dispara antes do settle e só sem `target` (workflows.ts:1279-1285). Desenho: hook no settle para `output+done` (ordem observável preservada, 1 notice/step) e accept só do end estacionado (`approval`) para approval — nunca no settle do decide, sem duplicar.
- **Gates já prontos** em `NotifyWorkflowFinished`; esta lane só liga evento→seam. `workflowAllows` do Bun (host-service.ts:1666) tem metades sem counterpart Go (membro/níveis); só a metade hidden é enforced (workflows.go:41-48), aplicada no hook via `HiddenSet` (o `Allows` do producer nunca aprende o workflowId).

## Arquivos criados (só novos, prefixo `push_wire_`)

- `go/internal/teamapi/push_wire_workflow.go` — `WorkflowFinishedHook` + `Ready()`, interface `PushWireNotifier` (satisfeita por `*push.Service`), `NewPushWireWorkflowHook(PushWireWorkflowDeps)` (producer explícito ou via `*WorkflowStore`; nil quando incompleto), `PushWireNoticeFromStep` (output+done→output; approval+`approval`→approval; resto silêncio), emissor `WorkflowFinishedEmitter`/`Func` (espelho do `notify`/`WorkflowNoticeSource` do Bun; sem evento wire novo — `workflows-changed` já existe via OnChanged).
- `go/internal/teamapi/push_wire_attach.go` — `WithPushWire` + `PushWireAttachDeps/Result` (store nil = no-op; **nunca anuncia live-activity**; anuncia workflows só com hook não-nil e def presente), `Router.HiddenSetSnapshot()`, `NewPushWireLiveActivityStore` (construct+Load).
- `go/internal/teamapi/push_wire_test.go` — fakes herméticos (notifier/emitter/sender), `*push.Service` real com `t.TempDir()`.
- Este relatório.

Nota de colheita: o coordenador commitou um rascunho inicial destes arquivos em `7cb226d` (wave 4) no meio da sessão; desde então entraram o fallback de título via `producer.Detail`, ajustes `gofmt` e o arquivo de teste (untracked). Nenhuma fiação em daemon/workflows_runs/tasks/teamapi foi aplicada por essa colheita (verificado por grep no HEAD).

## Implementado vs. bloqueado

**Implementado e testado**: mapeamento step/end→notice nos dois timings do Bun; hook completo (notifier+producer/store, hidden-half, plain seam, fallbacks, emitter pós-notify); attach com flags honestas e resultado legível por log; store helper. Gates de entrega (capability/token/muted/membro/rules/nível) reutilizam `NotifyWorkflowFinished` existente, sem sender novo.

**Bloqueado (honesto)**: `live-activity-push-v1`/`-android-v1` nativos — sem produtor Dynamic Island/Live Updates nem relay sender no host Go (paridade Bun headless); rotas servem e persistem, capabilities **não anunciadas**. `push-notification-workflows-v1` só anuncia quando o coordenador ligar o hook (linhas abaixo); até lá fica off. Divergências registradas no código: output com target não-vazio também notifica ao settlar via runner (Bun entregaria por outro caminho); approval sem template da pergunta (texto = campo `question` cru via coordinator line, sem fill/redaction).

## Linhas do coordenador (âncoras atuais, HEAD `7cb226d`)

**1. `go/internal/teamapi/workflows_runs.go`** — campo novo em `WorkflowRunsDeps` após `OnChanged` (linha 210):
```go
OnWorkflowFinished WorkflowFinishedHook
```
campo no producer após `onChanged` (linha 223): `onWorkflowFinished WorkflowFinishedHook`; em `newWorkflowRunProducer` após `onChanged: deps.OnChanged,` (linha 294): `onWorkflowFinished: deps.OnWorkflowFinished,`.

**2. `go/internal/teamapi/workflows_runs.go` — call no settle** — em `settleLocked`, após o bloco `if settled { p.changed(step.WorkflowID) }` (linhas 1228-1230), antes do `return settled, nil`:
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

**4. `go/internal/teamapi/tasks.go`** — após a linha 216 (`/v1/push-notifications/voice-call`), as 4 rotas de `push_live_activity`:
```go
{Method: "POST", Pattern: "/v1/live-activity/registration", Capability: "live-activity-push-v1"},
{Method: "POST", Pattern: "/v1/live-activity/registration/remove", Capability: "live-activity-push-v1"},
{Method: "POST", Pattern: "/v1/live-activity/android-registration", Capability: "live-activity-push-android-v1"},
{Method: "POST", Pattern: "/v1/live-activity/android-registration/remove", Capability: "live-activity-push-android-v1"},
```

**5. `go/internal/teamapi/teamapi.go`** — em `capabilityDefs()`, após a def `push-notification-voice-call-v1` (fecha na linha 690): as 3 defs de `push_live_activity` (`live-activity-push-v1`, `live-activity-push-android-v1` com suas RouteRefs e `Announced: false`; `push-notification-workflows-v1` marker `Routes: []RouteRef{}`, `Announced: false`) — texto integral no relatório daquela lane, linhas 71-99.

**6. `go/internal/daemon/daemon.go` — hook antes do runner** — logo antes do bloco `if workflowCipher, cerr := ...` (linha 636; `d.push` já existe desde a linha 414, `workflowStore` desde a 520):
```go
workflowFinishedHook := teamapi.NewPushWireWorkflowHook(teamapi.PushWireWorkflowDeps{
	Notifier:         d.push,
	Store:            workflowStore,
	HiddenSet:        d.router.HiddenSetSnapshot,
	FallbackOutput:   "O workflow terminou.",
	FallbackApproval: "O workflow precisa da sua aprovação.",
	Logf:             d.logf,
})
```
e no `WithWorkflowRuns` (linha 655, após `OnChanged:`): `OnWorkflowFinished: workflowFinishedHook,`.

**7. `go/internal/daemon/daemon.go` — attach depois do runner** — logo após o bloco `WithWorkflowRuns` (que fecha na linha 658):
```go
if liveStore, lerr := teamapi.NewPushWireLiveActivityStore(filepath.Join(userData, push.LiveActivityFileName)); lerr != nil {
	d.logf("daemon: live activity registrations unavailable: %v", lerr)
} else {
	res := d.router.WithPushWire(teamapi.PushWireAttachDeps{Store: liveStore, WorkflowHook: workflowFinishedHook})
	d.logf("daemon: push_wire attached: %+v", res)
}
```
(`push`/`filepath` já importados no arquivo.) Com o hook ligado, isto anuncia `push-notification-workflows-v1`; live-activity segue off até existir produtor nativo.

## Testes executados (PC, focados)

```sh
gofmt -w push_wire_workflow.go push_wire_attach.go push_wire_test.go   # limpo
GOMAXPROCS=4 go build ./internal/push ./internal/teamapi               # ok
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/push                 # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'PushWire|LiveActivity' -count=1
# ok teamapi 0.013s — 8 subtestes de mapeamento, hook+fake, hook nil×4, entrega real
# (terminal selado kind=workflow/agent/body conferidos, iOS sem token=0,
#  muted=0, sem capability=0, approval pede chat), matriz de attach, store load
GOMAXPROCS=4 go test -race ./internal/teamapi -run 'PushWire' -count=1  # ok 1.036s
GOMAXPROCS=4 go test ./internal/push -run 'LiveActivity|NotifyWorkflowFinished' -count=1  # ok
```

Nota: no meio da sessão, `direct_wire_test.go` (lane vizinha, untracked) quebrou a compilação de testes do `teamapi` por alguns minutos; a lane dona corrigiu e vet/test voltaram verdes. Nenhum arquivo fora do prefixo `push_wire_` foi editado por esta lane (exceto este relatório).

## Rascunho para `docs/go-migration-prompt.md` (Progresso)

> Fiação `push_wire` pronta (código+testes, sem anunciar): `WorkflowFinishedHook` liga o settle do run engine a `NotifyWorkflowFinished` (output no settle; approval no park, como no Bun), com metade hidden do `workflowAllows` no hook e emissor interno de notices; `WithPushWire` anexa as rotas de live-activity e só anuncia `push-notification-workflows-v1` com o hook ligado — live-activity nativo segue bloqueado sem produtor (paridade Bun headless). Falta o coordenador aplicar as 7 linhas do relatório da lane (deps/call sites no `workflows_runs.go`, rotas/defs, hook+attach no daemon). Testes focados verdes em `teamapi`+`push` (incl. `-race`).

## Riscos/divergências honestas

- Rascunho colhido em `7cb226d` no meio da sessão: HEAD já contém versões anteriores de `push_wire_workflow.go`/`push_wire_attach.go`; o delta pendente é título-fallback + gofmt + teste novo. Conferir duplicidade antes de commitar de novo.
- Output via runner (target não-vazio) notifica ao settlar — divergência do Bun, documentada; filtrar no call site se o coordenador preferir paridade estrita.
- Sem fill de template/redaction/markdown no texto (seam `Plain`); pergunta do approval chega crua do nó.
- `Allows` do producer via Store é `true` por desenho (metades por-membro inexistentes no Go); a proteção real são hidden-half no hook + gates do `push.Service`.
