---
lane: push_wire
status: in_progress
model: muse-ember-1.1-free
session: ses_da3fd3947ffek3SfSwUrsL4qYE
host: pc
updated: 2026-12-09T18:20:00-03:00
---

# Lane push_wire — fiação push-notification-workflows-v1 + live-activity

## Início (2026-12-09)

- Host: PC por brief (worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`; `nproc=16`). Skills: `golang-how-to` + `golang-testing` + `golang-safety` + `golang-context`.
- Lidos: `AGENTS.md`; inventário §push (`docs/go-parity-inventory.md:444-455,636,654` — os 3 gated-off); relatório `docs/lanes/push_live_activity.md` (rotas/store/produtor prontos, linhas do coordenador 1–4); contratos no fork `/home/deivi/Projetos/openbot-0850` @ `5221b9a` (`live-activity-push-v1.ts`, `live-activity-push-android-v1.ts`, `push-notification-workflows-v1.ts` = só a constante, sem rotas); Bun desktop `src/main/push-notifications.ts:466-530` (`#deliverWorkflowNotice`) + `src/backend/workflows/workflows.ts:1246-1285` (produtor) + `src/main/host-service.ts:1657-1682` (`workflowDetail`/`workflowAllows`); Go `internal/push/live_activity_{store,workflow}.go`, `internal/teamapi/live_activity_routes.go`, `internal/teamapi/workflows_runs.go` (`WorkflowRunsDeps:205`, `settleLocked:1215`, `executeLocked:1166`), `internal/daemon/daemon.go` (push `:411-422`, workflows `:520-525`, `WithWorkflowRuns :639-657`).

## Evidência do fork (decisões de desenho)

- **Bun notifica na origem, não no settle**: `approval` dispara em `awaitApproval` (workflows.ts:1246-1251, texto = pergunta do nó); `output` dispara antes do settle e só quando `target` é vazio/default (workflows.ts:1279-1285; `channel/chat-channel/github/discord/telegram/slack` entregam por outro caminho). O brief manda hook no settle: desenho abaixo segue o brief para `output` e preserva o timing do Bun para `approval` via segundo call site do coordenador.
- **Gates do produtor já prontos** em `push.Service.NotifyWorkflowFinished` (capability na registration, detail+allows presentes, token/muted/membro-ativo, rules/nível, send-while-open) — esta lane só liga o evento de workflow a esse seam; nada de APNs/FCM novo.
- **`Allows` do Bun** (host-service.ts:1666) = membro ativo + graph visível (hidden) + nível `chat` para approval. O host Go não tem níveis por membro (workflows.go:41-48: só a metade hidden é enforced); o adapter aplica a metade hidden no hook (conhece o workflowId) e deixa o resto para os gates do `push.Service`. Divergência documentada no código.

## Plano de arquivos (só novos, prefixo `push_wire_`)

1. `go/internal/teamapi/push_wire_workflow.go` — `WorkflowFinishedHook` (assinatura que o coordenador adiciona a `WorkflowRunsDeps`), interface `PushWireNotifier` (satisfeita por `*push.Service`), `NewPushWireWorkflowHook` (producer explícito ou via `*WorkflowStore`), mapeamento step/end→`push.WorkflowFinishedNotice` (output+done→output; approval+parked→approval; demais→ignora), seam de emissor `WorkflowFinishedEmitter` (espelho do `notify`/`WorkflowNoticeSource` do Bun, sem inventar evento wire novo).
2. `go/internal/teamapi/push_wire_attach.go` — `WithPushWire` (attach das rotas de live-activity via `WithLiveActivityCapabilities` existente; **nunca** anuncia live-activity; anuncia `push-notification-workflows-v1` só com hook não-nil), helper de store (`NewPushWireLiveActivityStore` = construct+Load) e `Router.HiddenSetSnapshot` (seam read-only para o `Allows`).
3. `go/internal/teamapi/push_wire_test.go` — fakes herméticos: notifier fake (mapeamento terminal/approval/não-terminal), `*push.Service` real com sender fake (sem token iOS, muted, sem capability, entrega selada kind=workflow), emitter fake, matriz de anúncio do attach.

## Marco: desenho fechado, implementação a seguir
