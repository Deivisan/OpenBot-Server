---
lane: feedback_wire
status: done
model: Muse Ember 1.1 Free
session: ses_da401eb33ffeGGvDnBuvpxHigd
host: pc
updated: 2026-12-09T15:10:40-03:00
---

# Lane feedback_wire

Objetivo: fiação da lane `feedback_memories` sem editar compartilhados —
adapter/compositor para o fan-out `quiet-turn` no `EmitTurnEvent` (composição
com o projetor `user-answer-turn` existente), helper `FeedbackWiring` que
monta `AdminDeps` hoisted + `FeedbackMemoriesDeps`, testes herméticos.
Só arquivos novos `feedback_wire_*` em `go/internal/remote/` e/ou
`go/internal/teamapi/`. Não anunciar sem fiação.

## Início (2026-12-09)

- Ambiente: worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`,
  branch `go`; brief declara Host PC (nproc=16; `/sys/class/thermal` existe,
  mas prevalece o brief — mesmo critério da lane feedback_memories).
- Skills: golang-how-to, golang-context, golang-testing, golang-safety.
- Lidos: `docs/lanes/feedback_memories.md` (L1–L3),
  `feedback_memories_quiet.go`/`_caps.go`/`_test.go`,
  `turns/prompts_ext.go`, `remote/events.go`, `daemon/admin.go`,
  `teamapi/admin.go` (AdminDeps/marketplace), Bun
  `src/main/team-api-server.ts:2359,2394-2406` @ fork 0850.

## Decisão de ordem (evidência Bun)

- `team-api-server.ts:2359`: o ramo quiet é o PRIMEIRO do ternário
  (`turn-completed && quiet && caps.has(QUIET_TURN)` →
  `quiet-turn-completed`).
- `team-api-server.ts:2394-2398`: o ramo user-answer vem DEPOIS e exige
  `!event.quiet` → os dois são mutuamente exclusivos por construção.
- Logo: quiet PRIMEIRO, user-answer depois. Consequência prática em Go:
  `nil` do projetor quiet (peer incapaz ou payload incompleto) é drop
  TERMINAL — nunca pode cair no passthrough do projetor user-answer, que
  vazaria o `turn-completed{quiet:true}` original (hoje `EmitTurnEvent`
  descarta quiet para todos; o drop preserva isso para incapazes).
- O compositor mora em `remote/` (não em `teamapi/`): `turns` importa
  `teamapi` (`prompts_ext.go:27`), então `teamapi` importar `turns` seria
  ciclo. `remote` já importa ambos.

## Arquivos planejados

- `go/internal/remote/feedback_wire_quiet.go` — `FeedbackWireProjectTurnEventForPeer`.
- `go/internal/remote/feedback_wire_test.go` — matriz peer capaz/incapaz ×
  quiet/não-quiet/answersUser/nil/outro tipo.
- `go/internal/teamapi/feedback_wire_admin.go` — `FeedbackWiring` +
  `NewFeedbackWiring(admin, quietTurnWired)` + `Attach`.
- `go/internal/teamapi/feedback_wire_test.go` — derivação Store/Vault/
  marketplace/quiet flag, anúncios via attach, zero-value seguro.

## Entrega (2026-12-09)

Arquivos criados (só novos, prefixo `feedback_wire_`; nenhum compartilhado
editado por esta lane — os diffs de `events.go`/`admin.go` vs HEAD já estavam
no worktree quando li, são da fiação prompts2/agent-tail do coordenador):

- `go/internal/remote/feedback_wire_quiet.go` — `FeedbackWireProjectTurnEventForPeer`:
  compositor quiet→user-answer com a assinatura de `EmitMapForPeers`.
  Quiet primeiro (evidência Bun acima); `nil` do projetor quiet é drop
  terminal (nunca cai no passthrough do user-answer, que vazaria
  `turn-completed{quiet:true}`); não-quiet/answersUser/outro tipo →
  fallback passthrough idêntico ao comportamento atual de
  `PromptsExtProjectTurnEventForPeer` sozinho; payload nil → nil.
- `go/internal/remote/feedback_wire_test.go` — assinatura + matriz
  (capaz/incapaz × quiet/não-quiet/answersUser/incompleto/nil/outro tipo),
  incluindo o caso de precedência quiet+answersUser com ambos os caps.
- `go/internal/teamapi/feedback_wire_admin.go` — `FeedbackWiring{Admin, Deps}`,
  `NewFeedbackWiring(admin, quietTurnWired)`, `Attach(router)`:
  deriva `FeedbackMemoriesDeps` do `AdminDeps` hoisted (Store/Vault
  diretos; factory de marketplace só sob o gate completo de
  `AddAdminRoutes` — admin.go:115 — com guarda de ctx nil;
  `QuietTurnEmitted` é certificação explícita do chamador, nunca
  inferida). Zero-value seguro (anuncia nada); `Attach(nil)` → nil.
- `go/internal/teamapi/feedback_wire_test.go` — derivação (vazio/completo/
  sem-cert-quiet/com-cert-quiet/skills-incompleto), anúncios via `Attach`,
  factory com ctx nil, zero-value.

Implementado vs bloqueado:

- **Implementado e testado**: compositor (ordem decidida com evidência),
  helper de wiring hoisted, matriz de anúncios honesta (withdraw/vault/
  installed só com produtor; quiet só com `quietTurnWired=true`;
  phone/memory-changes nunca).
- **Não anunciado por esta lane**: nada. `quiet-turn-v1` só anuncia quando
  o coordenador aplicar L1+L2 abaixo com `true` — os arquivos novos não
  tocam manifest nenhum sozinhos.
- Bloqueado: nada técnico. Fiação de produção depende só das linhas do
  coordenador (arquivos compartilhados, fora do escopo da lane).

## Linhas do coordenador

**L1 — `go/internal/remote/events.go:23-28`** (hoje):

```go
func (g *Glue) EmitTurnEvent(ev turns.Event) {
	if ev.Quiet {
		return
	}
	g.EmitMapForPeers(ev.Map(), turns.PromptsExtProjectTurnEventForPeer)
}
```

depois:

```go
func (g *Glue) EmitTurnEvent(ev turns.Event) {
	g.EmitMapForPeers(ev.Map(), FeedbackWireProjectTurnEventForPeer)
}
```

(O early-return de quiet sai: o compositor já faz drop terminal por peer
incapaz/incompleto. `FeedbackWireProjectTurnEventForPeer` é do mesmo
package `remote` — nenhum import novo em events.go.)

**L2 — `go/internal/daemon/admin.go:65`** (hoist com o wiring helper).
Hoje a linha 65 abre `attached := d.router.AddAdminRoutes(teamapi.AdminDeps{`
e o literal vai até a linha 80 (`})`). Depois:

```go
	wiring := teamapi.NewFeedbackWiring(teamapi.AdminDeps{
		Store:   d.sqlStore,
		WorkDir: d.cfg.WorkDir,
		Skills: teamapi.SkillsDeps{
			LibraryRoot: filepath.Join(d.userData, "local-skills"),
			HomeDir:     home,
			GitHub:      &skills.GitHubSource{Client: http.DefaultClient},
			Learning:    &skills.LearningStore{Path: filepath.Join(d.userData, "openbot-skill-learning-v1.json")},
			Suggestions: &skills.SuggestionStore{Path: filepath.Join(d.userData, "openbot-skill-suggestions-v1.json")},
		},
		Vault:  d.vault,
		Extras: svc,
		OnSkillsChanged: func(agentID string) {
			d.emitSkillsChanged(agentID)
		},
	}, true)
	attached := d.router.AddAdminRoutes(wiring.Admin)
```

E após a linha 305 (`d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)`):

```go
	attachedFeedbackMemories := wiring.Attach(d.router)
	d.logf("daemon: feedback memories attached: %v", attachedFeedbackMemories)
```

Ordem atômica: L1+L2 no mesmo commit, ou L1 antes de L2 com `true`.
Se L2 entrar antes de L1, passe `false` e vire `true` junto com L1 —
`true` sem L1 anunciaria `quiet-turn-v1` sem o evento no fio.
(`context` já importado em admin.go; o helper não exige import novo no daemon.)

## Testes executados (PC, focados)

- `GOMAXPROCS=4 go build ./internal/teamapi ./internal/remote` → ok;
  `go vet` nas duas → limpo (uma rodada inicial falhou por
  `routines_rest_test.go:53` de outra lane em voo; resolvida pelo dono,
  rodada final limpa); `gofmt -l` nos 4 arquivos → limpo.
- `go test ./internal/remote -run TestFeedbackWire -count=1 -v` →
  **PASS** (assinatura + 11 subcasos da matriz).
- `go test ./internal/teamapi -run TestFeedbackWire -count=1 -v` →
  **PASS** (Derivation×4, FactoryNilContext, ZeroValue).
- Regressão focada: `go test ./internal/teamapi -run 'TestFeedbackMemories|TestFeedbackWire'`
  → ok; `go test ./internal/turns -run TestPromptsExt` → ok.
  Sem `go test ./...`, sem vet/build global, sem commit (regras da lane).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane feedback_wire: compositor quiet→user-answer em remote
> (FeedbackWireProjectTurnEventForPeer, ordem do Bun: quiet primeiro,
> drop terminal) + helper FeedbackWiring (AdminDeps hoisted →
> FeedbackMemoriesDeps, quiet só com certificação explícita). Fiação:
> remote/events.go EmitTurnEvent + daemon/admin.go hoist/attach —
> ver docs/lanes/feedback_wire.md. Nada anunciado até a fiação.

## Riscos/divergências honestas

- Anunciar `quiet-turn-v1` (L2 com `true`) antes de L1 repetiria o erro
  que a certificação explícita existe para evitar; o helper documenta,
  mas não impede o chamador — a ordem L1→L2 é do coordenador.
- O drop terminal para quiet incompleto preserva a decisão já testada
  da lane feedback_memories (nunca emitir evento que o decoder do peer
  rejeitaria); divergência vs Bun só no payload malformado, que o Bun
  nem produz (evento tipado).
- `Admin` é copiado por valor no wiring (structs de deps já são valores
  no padrão atual do daemon); mutar o literal depois de
  `NewFeedbackWiring` não afeta a factory capturada — documentado.
