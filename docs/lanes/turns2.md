---
lane: turns2
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: unknown
updated: 2026-12-09T00:00:00-03:00
---

# Lane turns2 — turns_ext

Prefixo: `turns_ext_`. Write-only: nenhum arquivo existente editado, nada
compilado/testado, `gofmt -w` aplicado nos 8 arquivos novos (limpo).

## 1. Arquivos criados

| Arquivo | O que faz |
|---|---|
| `go/internal/teamapi/turns_ext.go` | Wire builders dos eventos do pin (via constructors do `rout_ext.go`), gate por peer, `TurnsExtTaskIDForThread` strict no `*SQLStore`, batch announce `WithTurnsExtEvents`, e o reader `ServerRecap` sobre as tabelas reais (mensagens, usage, routine runs). |
| `go/internal/teamapi/turns_ext_test.go` | Wire/gate/announce, resolver strict sobre SQLite temp, recap completo (com usage, hidden, sem tabelas de usage, tz inválida, pré-edição). |
| `go/internal/turns/turns_ext.go` | Stamp `routine_quiet_answer` (helper), hook de model-switch-error e observer de routine-thread-turn no Driver. **Não compila até o coordinator adicionar os 3 campos** (precedente `reads_events.go`). |
| `go/internal/turns/turns_ext_test.go` | Helper de itemType, hook de model-switch, decisão do observer contra SQLStore real, persistência do stamp. |
| `go/internal/extras/turns_ext.go` | Hook `SetTurnsExtOnChanged` do `LibraryFoldersStore`. **Não compila até o coordinator adicionar o campo** em `store.go`. |
| `go/internal/extras/turns_ext_test.go` | Hook dispara em Mutate/RemoveAgent reais, não dispara em recusado/no-op, nil-safe. |
| `go/internal/daemon/turns_ext.go` | 3 emissores ao bridge (`EmitMapForPeers` com gate de capability, fallback log): routine-thread-turn, model-switch-error, library-folders-changed. Compila sozinho. |
| `go/internal/daemon/turns_ext_test.go` | Emissores sem bridge: linhas de log, drops de payload inválido, reason fora do log. |
| `docs/lanes/turns2.md` | Este relatório. |

## 2. Implementado vs adiado (com evidência do pin `5221b9a222`)

### Fechado com produtor real (anuncia no batch de fiação)

- **`routine-thread-turn-v1`** — Bun: tasks layer emite `thread-turn-completed` só com `announced=!quiet` e thread de task; o server projeta `routineThreadTurnForPeer` e entrega só a peers com a capability (`team-api-server.ts:2307-2308,2393`; `agent-tasks.ts:872`). Go: `Execute` roda com `Routine:true` (scheduled=quiet, manual=não-quiet); observer no driver (`turns_ext.go`) exige routine + não-quiet + thread com registry row (strict, sem fallback do `CanonicalTaskID`); emissor no daemon com gate por peer. Teste hermético cobre a decisão e o wire.
- **`routine-quiet-answers-v1`** — Bun carimba `routine_quiet_answer` (routine-quiet-runs.ts) e exclui a mensagem para peers sem a capability. Go: helper `turnsExtAssistantItemType(quiet, routine)` carimba as respostas de runs quietas agendadas (as manuais seguem `final_answer`); exposição no wire via campo `itemType` do `ConversationMessage` (linhas do coordinator abaixo). **Divergência honesta:** a exclusão por peer não foi portada — `loadConversation`/`projectMessageRow` não têm peer ctx; a resposta carimbada chega a todo peer como mensagem normal com o marker. Anuncia mesmo assim porque o stamp+wire são reais (o brief pedia carimbar e anunciar); exclusão é follow-up nomeado.
- **`model-switch-error-v1`** — Bun emite do switch de modelo (`agent-service.ts:5518`, slice 512/4000). Go: a falha de `SetModel` por turno hoje só loga (`turns.go` runTurn). Hook novo no site do log → emissor no daemon com gate por peer; truncamento no wire builder (testado, incl. runes astrais). Nota: no Bun o evento nasce do `setModel` explícito; no Go o único site é o apply por turno — é o produtor que existe (o brief mandou projetar esse site).
- **`library-folders-events-v1`** — conferido: **não existia hook** no extras (store.go sem campo/notify). Bun headless liga `libraryFolders.onChanged → notifyLibraryFoldersChanged` (server-headless main.ts:719; store dispara em commit). Hook novo no `LibraryFoldersStore` (dispara só quando a revision muda e persiste — paridade com o early-return de no-op já existente) + emissor gated no daemon.
- **`server-recap-v1`** — reader completo em `(*SQLStore).ServerRecap` (implementa o seam `RoutExtServerRecapSource` do `rout_ext.go`): buckets diários/horários/dayparts das mensagens do usuário, agents/models/tokens de `agent_usage_activity`/`agent_usage_records` (Bun-strict, guardados por existência), routine runs de `projection_routine_runs`, edição/limites/sorts do codec. **Divergência documentada:** (a) ownership single-person — sender-less só para a pessoa unsigned (Go não grava `senderMember.id`); (b) runs também donos via agentes com mensagens owned (Go não tem writer de usage activity — num DB só-Go os runs seriam sempre zero com ownership Bun-strict); (c) atividade de canais omitida (writers Go de channel messages têm shape JSON diferente dos joins do Bun — contar errado seria pior que omitir). Campos de usage ficam zero honestos sem as tabelas. Anuncia via `WithRoutExt` quando o coordinator passar `Recap: d.sqlStore`.

### Adiados com evidência (não anuncia, nada fabricado)

- **`setting-link-markers-v1`** — produtor único é a tool `show_setting` do Bun (`openbot-tool-router.ts` posta system message `setting-link:<id>`). No Go não existe writer: grep só acha filtros SQL de exclusão; o driver persiste só `final_answer`/quiet-answer e dobra tool calls em subagents. Tipos/helpers já estão em `rout_ext.go`.
- **`memory-changes-v1`** — produtor Bun é o turn pipeline carimbando outcomes de memória numa system message (`memory-changes-message.ts`, turn-lifecycle/memory-review). O `memory_review_job.go` do Go não insere mensagem alguma e o driver não carimba `memoryChanges`; `ConversationMessage` não tem o campo. Projeção pura já está em `rout_ext.go`.
- **`video-generation-v1`** — produtor Bun é credit-media (`image-gen-runtime.ts` carimba `videoGeneration`). Sem media generation no Go. Projeção pura em `rout_ext.go`.
- **`media-approval-choice-v1`** — sem fonte de mídia pendente (holds ACP são approvals genéricos); o seam do `rout_ext.go` fica unwired honest-400.
- **`feedback-withdraw-v1` / `phone-feedback-v1`** — confirmado nos dois hosts: o Bun headless tem **zero** ocorrências de "feedback" em `server-headless/src/main.ts`; `AgentService` sem sender (default null) ⇒ `#sendFeedback` toma o branch form-link (sem hold, sem card) e `FeedbackWithdrawal` responde `signedOut` sem reescrever. No Go: sem tool `send_feedback`, sem sender GitHub, sem hold com slot de phone (`feedback_routes.go` header). As rotas seguem atrás dos seams, não anunciadas.

## 3. Coordinator wiring (linhas exatas)

Ordem: aplicar **1–6 juntos** (são o batch que o `WithTurnsExtEvents` pressupõe; `turns_ext.go` dos pacotes `turns`/`extras` só compila depois de 1 e 5).

### 1. `go/internal/turns/turns.go` — campos do Driver (após a linha 335, antes do `}` da struct na 336)

Antes:
```go
	mcpIdentityMu   sync.Mutex
	mcpIdentityHook MCPIdentityHook
}
```
Depois:
```go
	mcpIdentityMu   sync.Mutex
	mcpIdentityHook MCPIdentityHook

	// turnsExtMu guards the turns_ext hooks (turns_ext.go).
	turnsExtMu            sync.Mutex
	modelSwitchErrorHook  func(agentID, model, reason string)
	routineThreadTurnHook func(ev Event, taskID string)
}
```

### 2. `go/internal/turns/turns.go` — site do SetModel (runTurn, linhas 650-652)

Antes:
```go
			if _, err := client.SetModel(ctx, model, d.workDir); err != nil {
				d.log("turns: model %q for agent %s not applied: %v", model, rec.agentID, err)
			}
```
Depois: adicionar 1 linha após o `d.log(...)`:
```go
			if _, err := client.SetModel(ctx, model, d.workDir); err != nil {
				d.log("turns: model %q for agent %s not applied: %v", model, rec.agentID, err)
				d.emitTurnsExtModelSwitchError(rec.agentID, model, err)
			}
```

### 3. `go/internal/turns/turns.go` — stamp nos dois persists do assistant (linhas 682 e 687)

Linha 682, antes: `"assistant", "completed", "final_answer", reply, summaries`
Depois: `"assistant", "completed", turnsExtAssistantItemType(rec.quiet, rec.routine), reply, summaries`

Linha 687, antes: `"assistant", "completed", "final_answer", reply`
Depois: `"assistant", "completed", turnsExtAssistantItemType(rec.quiet, rec.routine), reply`

### 4. `go/internal/turns/turns.go` — observer no finishTurn (após `d.emitEvent(ev)` da linha 714)

Antes:
```go
	d.emitEvent(ev)
	if result.Status == StatusFailed && !rec.quiet {
```
Depois:
```go
	d.emitEvent(ev)
	d.observeTurnsExtRoutineThreadTurn(ev)
	if result.Status == StatusFailed && !rec.quiet {
```

### 5. `go/internal/extras/store.go` — campo + 2 notifies

Struct (linhas 294-298), depois:
```go
type LibraryFoldersStore struct {
	path     string
	snapshot LibraryFoldersSnapshot
	// turnsExtOnChanged, when set, fires after a persisted mutation
	// (turns_ext.go, library-folders-events-v1).
	turnsExtOnChanged func()
}
```

Mutate (linhas 332-336), depois:
```go
	if err := writeVersioned(s.path, 1, next); err != nil {
		return LibraryFoldersSnapshot{}, err
	}
	s.snapshot = next
	s.turnsExtNotifyChanged()
	return s.Snapshot(), nil
```

RemoveAgent (linhas 345-350), depois:
```go
	if err := writeVersioned(s.path, 1, next); err != nil {
		return err
	}
	s.snapshot = next
	s.turnsExtNotifyChanged()
	return nil
```

### 6. `go/internal/teamapi/store.go` + `conversation.go` — itemType no wire (quiet answers)

`store.go` linhas 261-269 (`ConversationMessage`), adicionar campo:
```go
	TurnID    *string                `json:"turnId,omitempty"`
	ItemType  string                 `json:"itemType,omitempty"`
	Subagents []ConversationSubagent `json:"subagents,omitempty"`
```

`conversation.go` `projectMessageRow`, após o bloco do TurnID (linhas 102-105):
```go
	if validIdentifier(row.TurnID) {
		turnID := row.TurnID
		message.TurnID = &turnID
	}
	if parsed.ItemType == RoutExtRoutineQuietAnswerItemType {
		message.ItemType = parsed.ItemType
	}
```
(só o marker projeta — `final_answer` e demais itemTypes seguem não projetados, como hoje.)

### 7. `go/internal/daemon/daemon.go` — attach dos hooks + recap no WithRoutExt

Após a linha 480 (`d.router.WithTurnDriver(d.turns)`):
```go
	d.turns.AttachModelSwitchErrorHook(d.emitTurnsExtModelSwitchError)
	d.turns.AttachRoutineThreadTurnHook(d.emitTurnsExtRoutineThreadTurn)
	d.router.WithTurnsExtEvents()
```
No bloco do `WithRoutExt` (linhas 335-340), adicionar `Recap: d.sqlStore,` ao `RoutExtDeps`:
```go
	attachedRoutExt := d.router.WithRoutExt(d.sqlStore, teamapi.RoutExtDeps{
		Routines:          d.routines,
		CheckScripts:      d.sqlStore,
		PauseReasons:      d.sqlStore,
		WorkspaceResolver: teamapi.NewAgentWorkspaceResolver(d.sqlStore, d.cfg.WorkDir),
		Recap:             d.sqlStore,
	})
```
`RecapTimeZone` fica vazio (UTC) — não há campo de timezone do host fiado no daemon hoje; se o coordinator tiver a fonte, é preencher o campo.

### 8. `go/internal/daemon/admin.go` — hook da library (após a linha 97)

```go
	svc.HiddenAgents = store.IsHidden
	svc.Library.SetTurnsExtOnChanged(d.emitTurnsExtLibraryFoldersChanged)
```
(`SetTurnsExtOnChanged` é nil-safe; `svc.Library` é o store que o `LoadService` instalou.)

Opcional: estender `daemon_test.go TestNewWiresProducers` com as 5 capabilities novas (`server-recap-v1`, `routine-thread-turn-v1`, `model-switch-error-v1`, `routine-quiet-answers-v1`, `library-folders-events-v1`) — hoje nenhuma asserção as cita.

## 4. Testes escritos (não executados)

- `teamapi/turns_ext_test.go`: decisão `ShouldEmit` (tabela), wire do routine-thread-turn (round-trip pelo decoder do rout_ext, origin inválida omitida, task inválida dropa), wire do model-switch (truncamento 512/4000 incl. astral, inválidos dropam), gate por peer (capaz/sem cap/null), announce batch (antes/depois/Validate/idempotente + adiados seguem fora), resolver strict (legacy NULL, ghost, tabela ausente), recap ponta-a-ponta sobre SQLite temp (daily/userDaily/hourly/dayparts com ownership por sender, agents/models/tokens, runs scheduled+other, failed excluído), recap hidden, recap sem tabelas de usage, tz inválida→UTC, janela pré-edição.
- `turns/turns_ext_test.go`: tabela do helper de itemType; hook de model-switch (sem hook, nil err, detach); observer (routine não-quiet em th1 dispara com task strict; quiet/não-routine/ghost-thread/turn-started não disparam; detach); stamp persistido via `InsertMessage` real (message_json `$.itemType`).
- `extras/turns_ext_test.go`: hook dispara 1× no create persistido, 0× em ação recusada, 2× no RemoveAgent real, 0× no no-op, detach e nil-store seguros.
- `daemon/turns_ext_test.go`: os 3 emissores sem bridge logam a linha-sinal; payloads inválidos log `dropped`; reason do erro não vaza no log.

Cobertura honesta: o fan-out por peer (`EmitMapForPeers`) e o `projectMessageRow` com o campo novo **não** têm teste novo aqui — o primeiro já é provado pelos testes do remote/queue_hold e o gate puro é testado; o segundo só compila depois da linha 6 do coordinator (o teste do stamp cobre o DB, que é a fonte).

## 5. Rascunho para `docs/go-migration-prompt.md` (Progresso)

```md
### 2026-12-09 — turns2: produtores de routine-thread-turn/routine-quiet/model-switch/library-events + reader do server-recap — lane `turns2`

Provas (pin `5221b9a222`): `thread-turn-completed` do Bun nasce no tasks layer com `announced=!quiet` e thread de task; `routineThreadTurnForPeer` projeta e o server entrega só a peers com a capability. Quiet answers são carimbadas em `routine-quiet-runs.ts` (`settleQuietRoutineTurn`) e excluídas por peer sem a capability. `model-switch-error` nasce no switch do AgentService (512/4000). Headless liga `libraryFolders.onChanged` (main.ts:719) mas o store Go não tinha hook. Recap do Bun (`readServerRecaps`) lê mensagens + `agent_usage_activity/records` + runs; o Go não tem writer de usage activity. Feedback: headless Bun tem zero "feedback" no main.ts (sender null → form-link/`signedOut`); setting-link só via tool `show_setting`; memory-changes só via turn pipeline do Bun; vídeo só via credit-media — todos sem produtor no Go, adiados com os tipos já existentes em `rout_ext.go`.

Implementado: driver carimba `routine_quiet_answer` nas respostas de runs quietas e expõe `itemType` no wire (só o marker); observer dispara `routine-thread-turn-completed` para routine não-quieta em thread de task (strict, sem fallback); falha de `SetModel` (hoje só log) vira `model-switch-error`; hook no `LibraryFoldersStore` emite `library-folders-changed`; `(*SQLStore).ServerRecap` lê as tabelas reais com ownership single-person (sender-less só para o unsigned) e runs donos via chat (adaptações documentadas; usage Bun-strict, canais omitidos). Emissores no daemon com gate por peer via `EmitMapForPeers`; announce em batch (`WithTurnsExtEvents`) + recap via `WithRoutExt{Recap: d.sqlStore}`. Linhas exatas do coordinator em `docs/lanes/turns2.md` (campos em `turns.Driver`/`LibraryFoldersStore`, 2 sites de persist, 1 site de log, finishTurn, wire itemType, attaches no daemon/admin). Divergência nomeada: quiet answers não são excluídas para peers sem a capability (loadConversation sem peer ctx). Não verificado por build nesta lane (write-only); coordinator roda `gofmt`+`go vet`+`go test` após a fiação.
```

## 6. Riscos / divergências honestas

1. **Dois pacotes não compilam antes da fiação** (`turns`, `extras`): campos novos referenciados só existem com as linhas 1 e 5 do coordinator. Precedente direto: `turns/reads_events.go`. O batch tem de pousar atômico.
2. **Quiet answers anunciadas sem exclusão por peer**: peers protocol-9/sem capability recebem a resposta carimbada como mensagem comum com `itemType: routine_quiet_answer`. Não quebra o decoder do app (campo aditivo), mas diverge do Bun (que suprime). Follow-up: threadar peer caps em `loadConversation`.
3. **Recap em DB só-Go fica parcial**: sem writer de `agent_usage_activity`, agents/models/tokens zeram (honesto); runs/daily são reais via adaptação de ownership. Atividade de canais omitida (subcontagem vs Bun num DB compartilhado — num DB escrito pelo Bun, as linhas de canal também seriam ignoradas pelo recap Go; registrado no código).
4. **Model-switch por turno ≠ model-switch explícito do Bun**: o evento dispara na falha do apply best-effort de cada turno (pode repetir a cada turno enquanto o modelo estiver inválido — o Bun emite por troca solicitada). É o único produtor real que existe hoje; se virar ruído, o gate por peer limita a quem pede a capability.
5. **`routine-thread-turn` raramente dispara hoje**: runs agendadas são quietas (silenciosas por design); dispara em test manual de rotina sobre thread de task. Correto vs Bun, mas o volume é baixo — não é bug.
6. **Timezone do recap**: sem fonte fiada no daemon, vai UTC (o daemon pode preencher `RecapTimeZone` se o coordinator tiver). Buckets horários divergem do fuso do aparelho até lá.
7. Testes não executados nesta lane (write-only): símbolos conferidos por leitura contra o código (helpers de teste reusados: `testStore`, `testLibraryCtx`, `newFakeStore`, `routExtSQLFixture` como padrão de fixture). Pontos de maior risco de compile pós-fiação: campos novos (intencionais) e a aridade de `EmitMapForPeers` (conferida em remote/events.go).
