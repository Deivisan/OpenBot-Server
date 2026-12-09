---
lane: skills_tail
status: done
model: Muse Ember 1.1 Free (opencode-go/muse-ember-1.1-free)
session: ses_da4032ddeffeu4BV9P1M6QlrCh
host: pc
updated: 2026-12-09T00:00:00Z
---

# Lane skills_tail — relatório

Objetivo: fechar `installed-skills` (dump, não inventário §skills),
revalidar `skill-problems-v1`/`skills-events-v1`, decidir
`custom-agents-v1` (400 honesto, não anunciar).

## Evidência (fork @5221b9a222, read-only)

- `installed-skills` = `TEAM_SEMANTIC_TAGS_CAPABILITY` (contracts
  `team-protocol/current.ts:357`), não é módulo `*-v1.ts` (por isso fora
  dos 294/§skills). `#servedCapabilities` não tem caso (default-true,
  team-api-server.ts:3892-3894); Bun headless passa
  `skills: requireSkills()` top-level (server-headless main.ts:1160).
  Face HTTP: `GET /v1/agents/{id}/skills` →
  `listInstalledForChatTags(agentId, {problems: has(SKILL_PROBLEMS)})`
  (route-agents.ts:289-292).
- `skill-problems-v1`: sem rota; campo `problem` de `InstalledSkill`
  (skills-admin-v1.ts). `skills-events-v1`: evento
  `skills-changed {agentId}`; Bun gate = `options.skills`
  (team-api-server.ts:3743).
- `custom-agents-v1`: Bun gate = `admin.customAgents`
  (team-api-server.ts:3693), headless nunca passa; rota responde 400
  `customAgentsUnavailable` antes do requireAdmin
  (route-custom-agents.ts:20-24) e exige claim do peer.

## Estado Go encontrado (antes desta lane)

- Produtor real: `skills.Marketplace.ListInstalledForChatTags`
  (internal/skills/marketplace.go:304). Rota+anúncio já existiam em
  `feedback_memories_caps.go` (handler reutilizado, sem duplicar), mas
  `daemon/admin.go AttachAdmin` nunca chamava `WithFeedbackMemoriesCapabilities`
  → `installed-skills` off no binário real (def deferred em
  `baseline_caps_ext.go`, sem rota).
- `skill-problems-v1`/`skills-events-v1` já anunciados por
  `AddAdminRoutes` (teamapi/admin.go:123-130) com deps completas;
  produtores reais: campo `problem` da lista admin; evento via
  `OnSkillsChanged → daemon.emitSkillsChanged` → `remoteGlue.EmitMap`
  (daemon/admin.go:77-79, events.go:54-65). Nada quebrado.
- `custom-agents-v1` já 400-gated não-anunciado via
  `WithMiscAdminCapabilities` (misc_admin_caps.go:82-86), wired no
  daemon (daemon/admin.go:302-305). Confirmado, mantido.

## Arquivos criados

- `go/internal/teamapi/skills_tail_caps.go` — `WithSkillsTailCapabilities`:
  garante defs das 4 capabilities; anuncia `installed-skills` só com
  factory/rota+produtor; registra recusas gated de custom-agents só
  se ausentes; nunca toca nos anúncios de problems/events/custom-agents.
- `go/internal/teamapi/skills_tail_test.go` — 5 testes herméticos
  (fake lister, TempDir via fixtures existentes, sem rede/chaves).
- `docs/lanes/skills_tail.md` — este relatório.

## Decisões (anunciadas ou não)

- **`installed-skills`: ANUNCIADA só com factory** (rota+produtor+teste).
  Sem factory: sem rota (404), sem anúncio — def garantida p/ o guard.
  Rota pré-existente (attach feedback_memories com factory) conta como
  produtor certificado; attach skills_tail nunca duplica a rota.
- **`skill-problems-v1`: anúncio EXISTENTE mantido** (dono:
  `AddAdminRoutes`). Este attach só garante a def; não anuncia sozinho
  (sem a lista admin, anunciar seria fabricado) e nunca desanuncia.
- **`skills-events-v1`: idem** — anúncio existente mantido; produtor
  (emitSkillsChanged) real e wired.
- **`custom-agents-v1`: NÃO anunciada, 400 honesto confirmado.**
  Sem spawner no host; paridade Bun/Rust. Ativação futura documentada
  no header de skills_tail_caps.go (spawner → handlers Admin + anúncio).

## Testes executados (PC)

```
gofmt -w internal/teamapi/skills_tail_caps.go internal/teamapi/skills_tail_test.go
GOMAXPROCS=4 go build ./internal/teamapi        # ok
GOMAXPROCS=4 go vet ./internal/teamapi          # ok
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestSkillsTail' -count=1 -v
  TestSkillsTailInstalledSkillsWithFactory        PASS
  TestSkillsTailInstalledSkillsWithoutFactory     PASS
  TestSkillsTailPreExistingRouteAnnounces         PASS
  TestSkillsTailAfterMiscAdmin                    PASS
  TestSkillsTailPreservesAdminAnnouncements       PASS
ok  github.com/Deivisan/OpenBot-Server/go/internal/teamapi  0.010s
```

## Linhas do coordenador (daemon/admin.go, NÃO aplicado por esta lane)

Importante: `WithMiscAdminCapabilities` anexa suas rotas gated
incondicionalmente; chamar o skills_tail DEPOIS dele (ordem abaixo)
evita duplicar custom-agents. Imports já existem no arquivo
(`context`, `filepath`, `skills`, `teamapi`) — nenhum import novo.

1) (Opcional, recomendado) Elevar o `AdminDeps` inline atual
(`daemon/admin.go:65-80`) para variável reutilizável:

Antes (linhas 65-80):
```go
	attached := d.router.AddAdminRoutes(teamapi.AdminDeps{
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
	})
```
Depois:
```go
	adminDeps := teamapi.AdminDeps{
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
	}
	attached := d.router.AddAdminRoutes(adminDeps)
```

2) Inserir DEPOIS da linha 305 atual
(`d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)`)
e ANTES da linha 306 (`if d.remoteGlue != nil {`):

```go
	// Skills tail (lane skills_tail): installed-skills over the same
	// marketplace the admin list uses. skill-problems-v1 /
	// skills-events-v1 announcements stay with AddAdminRoutes above;
	// custom-agents-v1 stays gated-400 unannounced (no spawner).
	attachedSkillsTail := d.router.WithSkillsTailCapabilities(teamapi.SkillsTailDeps{
		SkillsMarketplace: func(ctx context.Context) (teamapi.FeedbackMemoriesSkillsLister, error) {
			return teamapi.FeedbackMemoriesSkillsListerForAdmin(ctx, adminDeps)
		},
	})
	d.logf("daemon: skills tail attached: %v", attachedSkillsTail)
```

(Se não elevar a variável do passo 1: repetir o literal `AdminDeps`
sem `Vault`/`Extras` dentro da closure — `marketplace()` só lê
Store/WorkDir/Skills/OnSkillsChanged.)

## Riscos / divergências honestas

- **Semantic-tags no encoding**: anunciar `installed-skills` também
  destrava no Bun o `preserveSemanticTags` na codificação de payloads
  de conversa (team-api-server.ts:2305,3183,3269). O Go não tem
  equivalente (baseline_caps_ext.go:132-133). Esta lane segue o
  precedente da lane feedback_memories (rota+produtor = anúncio); se
  o coordenador quiser o gate estrito dos dois lados, basta não ligar
  a factory até o producer de encoding existir — o attach já suporta
  os dois estados com teste.
- **Ordem de attach**: skills_tail antes de misc_admin duplicaria as
  rotas gated de custom-agents (misc anexa sem checar). A ordem do
  passo 2 evita; dispatch usaria a primeira (ambas 400 idênticos),
  então o dano seria só tabela duplicada.
- Sem produtor fabricado em nenhum ponto: problems/events não são
  anunciados por este attach; custom-agents nunca é anunciado.
