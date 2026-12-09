---
lane: skills_wire
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da3fee90fffeYErY1ri0VgWwH7
host: pc
updated: 2026-12-09T18:13:08Z
---

# Lane skills_wire — relatório

Objetivo: fiação da lane `skills_tail` sem editar compartilhados —
`NewSkillsTailWiring(admin AdminDeps)` derivando o marketplace
lister do `AdminDeps` hoisted + `Attach(router)` idempotente.
Só arquivos novos em `go/internal/teamapi/skills_wire_*`.

## Arquivos criados

- `go/internal/teamapi/skills_wire_attach.go` — `SkillsTailWiring{Admin, Deps}`,
  `NewSkillsTailWiring` (factory só sob `adminSkillsComplete`, nil-ctx-safe
  via `FeedbackMemoriesSkillsListerForAdmin`) e `Attach` (nil-safe,
  delega a `WithSkillsTailCapabilities`). Espelha `feedback_wire_admin.go`
  sem ciclo: mesmo package, reutiliza `AdminDeps`/`adminSkillsComplete`.
- `go/internal/teamapi/skills_wire_test.go` — testes herméticos
  (fakeStore + TempDir, sem rede/chaves/userData real).
- `docs/lanes/skills_wire.md` — este relatório.

## Implementado vs bloqueado

- **Implementado:** derivação completa/incompleta/vazia (gate idêntico
  ao de `AddAdminRoutes`); `installed-skills` anunciada só com factory
  sob gate completo (rota+produtor `skills.Marketplace.ListInstalledForChatTags`
  via `FeedbackMemoriesSkillsListerForAdmin`+teste); `Attach` idempotente
  (2x na mesma router = 1 rota; wiring reutilizável em outra router);
  coexistência com o attach feedback_memories nas duas ordens sem
  duplicar a rota; zero-value seguro (nada anunciado, skills 404,
  só recusas gated de custom-agents).
- **Preservado (não tocado):** `skill-problems-v1`/`skills-events-v1`
  continuam anunciados só por `AddAdminRoutes` (teste dedicado confere
  que o wiring não os anuncia sozinho nem os desanuncia);
  `custom-agents-v1` segue não-anunciado, 400 honesto gated após
  misc_admin (teste dedicado).
- **Bloqueado:** nada. A fiação no daemon é só do coordenador (abaixo);
  nenhum produtor fabricado — sem gate completo, factory = nil.

## Testes executados (PC)

```
gofmt -w internal/teamapi/skills_wire_attach.go internal/teamapi/skills_wire_test.go
GOMAXPROCS=4 go build ./internal/teamapi   # ok
GOMAXPROCS=4 go vet ./internal/teamapi     # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestSkillsWire' -count=1 -v
  TestSkillsWireDerivation (7 subcasos)          PASS
  TestSkillsWireFactoryNilContext                PASS
  TestSkillsWireAttachIdempotent                 PASS (dispatch real 200, 1 skill do workspace)
  TestSkillsWireCoexistsWithFeedbackAttach (2)   PASS
  TestSkillsWirePreservesAdminAnnouncements      PASS
  TestSkillsWireAfterMiscAdmin                   PASS
  TestSkillsWireZeroValue                        PASS
ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi  0.007s
```

## Linhas do coordenador (go/internal/daemon/admin.go, NÃO aplicado)

Estado atual conferido no worktree (mudança do coordenador ainda não
commitada): `adminDeps` já hoisted na linha 65 e
`feedbackWiring` nas linhas 81-82; misc_admin loga na 307 e
`feedbackWiring.Attach` roda em 308-310, antes de `remoteGlue` (311).
Nenhum import novo é necessário (`teamapi` já importado; a closure com
`context` do relatório skills_tail fica encapsulada no helper).

1) Após a linha 81 (`feedbackWiring := teamapi.NewFeedbackWiring(adminDeps, true)`):

Antes:
```go
	feedbackWiring := teamapi.NewFeedbackWiring(adminDeps, true)
	attached := d.router.AddAdminRoutes(feedbackWiring.Admin)
```
Depois:
```go
	feedbackWiring := teamapi.NewFeedbackWiring(adminDeps, true)
	skillsWiring := teamapi.NewSkillsTailWiring(adminDeps)
	attached := d.router.AddAdminRoutes(feedbackWiring.Admin)
```

2) Após a linha 307 (`d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)`)
e antes da linha 308 (`if attached := feedbackWiring.Attach(d.router); ...`):

Antes:
```go
	d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)
	if attached := feedbackWiring.Attach(d.router); len(attached) > 0 {
		d.logf("daemon: feedback/memories attached: %v", attached)
	}
	if d.remoteGlue != nil {
```
Depois:
```go
	d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)
	// Skills tail (lanes skills_tail/skills_wire): installed-skills over
	// the same marketplace as the admin list. skill-problems-v1 /
	// skills-events-v1 stay announced by AddAdminRoutes above;
	// custom-agents-v1 stays gated-400 unannounced (no spawner).
	if attached := skillsWiring.Attach(d.router); len(attached) > 0 {
		d.logf("daemon: skills tail attached: %v", attached)
	}
	if attached := feedbackWiring.Attach(d.router); len(attached) > 0 {
		d.logf("daemon: feedback/memories attached: %v", attached)
	}
	if d.remoteGlue != nil {
```

Ordem skills antes do feedback é a recomendada (attach skills-owned
registra a rota); depois do feedback também funciona — ambos os
attaches checam `hasRouteLocked` (testado nas duas ordens). Se aplicar
sobre árvore sem o hoist do passo 1 do skills_tail (adminDeps inline
em AddAdminRoutes), seguir primeiro aquele passo 1 e depois os dois
acima. Equivalente one-shot sem a linha 81: trocar o bloco do passo 2
por `teamapi.NewSkillsTailWiring(adminDeps).Attach(d.router)`.

## Rascunho para docs/go-migration-prompt.md (Progresso)

- Lane skills_wire: `NewSkillsTailWiring`/`Attach` em teamapi derivam o
  marketplace lister do AdminDeps hoisted sob o gate de
  `AddAdminRoutes`, ligando `installed-skills` (skills_tail) sem
  duplicar a rota do feedback_memories; problems/events intactos,
  custom-agents segue 400 não-anunciado. Fiação no daemon pendente
  das linhas do coordenador em docs/lanes/skills_wire.md.

## Riscos / divergências honestas

- Anunciar `installed-skills` mantém a divergência já registrada na
  lane skills_tail (encoding semantic-tags do Bun sem equivalente Go);
  esta lane só deriva a factory sob o mesmo gate do precedente —
  decisão de anunciar ou não continua do attach skills_tail.
- Zero-value do wiring registra as recusas gated de custom-agents
  onde ausentes (comportamento desenhado de `WithSkillsTailCapabilities`),
  mas não anuncia nada sozinho; documentado no tipo.
- `Attach` é idempotente pela delegação (sem `sync.Once`): proposital,
  para o mesmo wiring poder montar routers distintos; duplicação de
  rota é impedida pelo `hasRouteLocked` do attach subjacente.
