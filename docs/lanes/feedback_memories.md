---
lane: feedback_memories
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:30:00-03:00
---

# Lane feedback_memories

Objetivo: fechar/decidir `feedback-withdraw-v1`, `phone-feedback-v1`,
`memory-changes-v1`, `vault-member-save-v1`, `installed-skills`,
`quiet-turn-v1`, `hermes-import-v1` (se ainda não anunciada).

## Início (2026-12-09)

- Ambiente: worktree `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
  `nproc=16`; diretório `/sys/class/thermal` existe (heurística phone da lane
  diria phone), mas o brief do orquestrador declara Host PC e manda rodar
  build/vet/test focado — prevalece o brief (PC). `GOMODCACHE` quente.
- Skills carregadas: golang-how-to, golang-testing, golang-security, golang-context.
- A auditar: fork Bun `/home/deivi/Projetos/openbot-0850` @ 5221b9a, Go existente
  (`internal/teamapi/feedback_*.go`, `agent_memories*.go`,
  `vault_import_member_save.go`, `skills/*.go`, `internal/turns/agent_quiet_turn.go`,
  `extras/*.go`) e inventário §misc/§memories/§vault/§skills.
- Só arquivos novos com prefixo `feedback_memories_` em `go/internal/teamapi/`
  (ou `internal/turns/`). Sem editar existentes, sem commit.

## Auditoria (2026-12-09) — fork @5221b9a + Go existente

| Capability | Bun headless (produtor) | Go hoje | Decisão |
|---|---|---|---|
| `feedback-withdraw-v1` | `route-feedback-withdraw.ts` + `FeedbackWithdrawal.withdrawCard`: card ausente/não-card → `notFound`; já retirado → `withdrawn`; sem feedback service → `signedOut` (rewrite só após GitHub `withdrawn`) | rota+seam em `feedback_routes.go` (`WithFeedbackRoutes`), nunca fiado no daemon | **Implementar source sobre a store** (paridade headless): resolve card via `RequireAgent`+`MessageRow`; sem GitHub → `signedOut`. Anuncia com Store. |
| `phone-feedback-v1` | `route-phone-feedback.ts` → `respondToApproval({phone})`; holds de feedback só existem com sender (Electron) | rota+seam em `feedback_routes.go`, `Phone` nil → 400 honesto | **Não anunciar** (brief): rota registrada pelo attach, sender nil → 400 `unsupported` pós-gates. |
| `memory-changes-v1` | projeção `withConversationMemoryChanges` (contracts) sobre stamp do turn lifecycle (`memory-changes-message.ts`) | projeção pura em `rout_ext.go` (`RoutExtWithConversationMemoryChanges`, testada); **nenhum writer hook** no driver/review job | **Bloqueado**: sem produtor que carimbe `memoryChanges`; não anunciar. Condição: stamp por turno no driver. |
| `vault-member-save-v1` | marker sem rota própria; anunciado sse vault presente (`team-api-server.ts:3660`); save via `respond-and-save` | `SaveVaultTypedLoginForMember`+gate+testes em `vault_import_member_save.go`; rota `respond-and-save` existe (`browser_empty.go`, 409 inativo — paridade headless, sem registry de segredos pendentes em nenhum host headless) | **Anunciar sse vault != nil** (paridade Bun; rota pousou desde a decisão anterior da lane vault). |
| `installed-skills` | marker `TEAM_SEMANTIC_TAGS_CAPABILITY` + `GET /v1/agents/{id}/skills` → `listInstalledForChatTags(agentId,{problems})` (`route-agents.ts:291`) | `skills.Marketplace.ListInstalledForChatTags` existe; rota não | **Implementar rota** + anunciar com factory do marketplace. |
| `quiet-turn-v1` | `turn-completed`+`quiet` projetado p/ peer capaz como `quiet-turn-completed` (`team-api-server.ts:2361`) | driver emite `turn-completed{quiet:true}`; `remote.EmitTurnEvent` descarta quiet p/ todos; decoder/construtor em `agent_quiet_turn.go` | **Implementar projetor por peer** (novo arquivo); **não anunciar** até o coordenador fiar `EmitTurnEvent` (linha exata no relatório). |
| `hermes-import-v1` | rotas read/apply/discard; apply cria agentes | já gated em `agent_tail_caps.go` (anuncia só com `HermesCreator`); daemon não fia creator e não há producer de criar agente (`POST /v1/agents` ausente) | **Nada a fazer**: gated honesto já; attach não anuncia. |

Arquivos planejados: `feedback_memories_withdraw.go`, `feedback_memories_quiet.go`,
`feedback_memories_caps.go` (attach `WithFeedbackMemoriesCapabilities` + rota installed-skills),
`feedback_memories_test.go`.

## Entrega (2026-12-09)

Arquivos criados (só novos, prefixo `feedback_memories_`, em `go/internal/teamapi/`):

- `feedback_memories_withdraw.go` — `FeedbackMemoriesWithdrawSource`: produtor do
  `feedback-withdraw-v1` sobre a store (resolve o card no thread principal do agente:
  ausente/não-card → `notFound`; já retirado → `withdrawn`; sem serviço GitHub →
  `signedOut`, paridade com o Bun headless `feedback-withdrawal.ts:66`). Hooks opcionais
  `RemoteWithdraw`/`RewriteWithdrawnCards` prontos p/ quando existir o serviço de feedback.
- `feedback_memories_quiet.go` — `FeedbackMemoriesProjectQuietTurnForPeer`: projeção por peer
  do emissor `quiet-turn-v1` (peer capaz → `quiet-turn-completed`; incapaz → drop; resto →
  passthrough), no formato de `EmitMapForPeers`.
- `feedback_memories_caps.go` — attach `WithFeedbackMemoriesCapabilities(deps)` + rota
  `GET /v1/agents/{id}/skills` (installed-skills; `problems` só p/ peer com
  `skill-problems-v1`) + helper `FeedbackMemoriesSkillsListerForAdmin`.
- `feedback_memories_test.go` — 7 testes herméticos (fakeStore/fakes locais, zero rede).

Implementado vs bloqueado:

- **Anunciadas pelo attach (com produtor+teste)**: `feedback-withdraw-v1` (Store),
  `vault-member-save-v1` (vault presente — paridade Bun `team-api-server.ts:3660`; a lane
  anterior adiou até a rota `respond-and-save` pousar, e ela pousou em `browser_empty.go`
  com 409 inativo honesto por não haver registry de segredos pendentes, igual ao headless),
  `installed-skills` (factory do marketplace). `quiet-turn-v1` só com `QuietTurnEmitted: true`.
- **Não anunciadas**: `phone-feedback-v1` (sem sender: rota responde 400 honesto pós-gates,
  seam `Phone` nil de propósito); `memory-changes-v1` (sem writer hook: driver nunca carimba
  `memoryChanges`; projeção pura já existe em `rout_ext.go`); `hermes-import-v1` (já gated em
  `agent_tail_caps.go` por `HermesCreator`; sem producer de criar agente não há o que fiar —
  attach não toca).
- Testes: `GOMAXPROCS=4 go test ./internal/teamapi ./internal/turns -run TestFeedbackMemories -count=1`
  → **ok (7/7 PASS)**; `go build ./internal/teamapi ./internal/turns` ok; `go vet` limpo;
  `gofmt -l` limpo. (Durante a lane, builds focados falharam por colisões de outras lanes em
  voo — `containsString`, `itoa` — já resolvidas pelos donos; resultado final acima é no modo canônico.)

## Linhas do coordenador

**L1 — `go/internal/daemon/admin.go`** (hoist + attach). Linha 65 atual:
`attached := d.router.AddAdminRoutes(teamapi.AdminDeps{ ... })` →
```go
adminDeps := teamapi.AdminDeps{ ... }          // mesmo literal de hoje, linhas 65-79
attached := d.router.AddAdminRoutes(adminDeps)
```
E após a linha 297 (`d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)`), inserir:
```go
attachedFeedbackMemories := d.router.WithFeedbackMemoriesCapabilities(teamapi.FeedbackMemoriesDeps{
	Store: d.sqlStore,
	Vault: d.vault,
	SkillsMarketplace: func(ctx context.Context) (teamapi.FeedbackMemoriesSkillsLister, error) {
		return teamapi.FeedbackMemoriesSkillsListerForAdmin(ctx, adminDeps)
	},
})
d.logf("daemon: feedback memories attached: %v", attachedFeedbackMemories)
```
(`context` já importado em admin.go.) Isto anuncia withdraw + vault-member-save +
installed-skills em produção; phone/memory-changes/quiet/hermes seguem off honestos.

**L2 — `go/internal/remote/events.go:23-27`** (`EmitTurnEvent`), antes:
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
	if ev.Quiet {
		g.EmitMapForPeers(ev.Map(), teamapi.FeedbackMemoriesProjectQuietTurnForPeer)
		return
	}
	g.EmitMapForPeers(ev.Map(), turns.PromptsExtProjectTurnEventForPeer)
}
```
**L3** — junto com L2, somar `QuietTurnEmitted: true` ao literal de L1 (anuncia `quiet-turn-v1`).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane feedback_memories: withdraw sobre store (signedOut headless-parity), rota
> installed-skills, anúncio vault-member-save com vault, projetor quiet-turn por peer.
> phone-feedback segue 400 não-anunciado (sem sender); memory-changes bloqueado sem writer
> hook; hermes já gated por HermesCreator. Fiação: daemon/admin.go (attach) +
> remote/events.go (EmitTurnEvent) — ver docs/lanes/feedback_memories.md.

## Riscos/divergências

- `signedOut` permanente no withdraw até existir serviço GitHub de feedback no host Go
  (hooks prontos; rewrite via `turns.FeedbackCardProducer.WithdrawFeedbackCards`).
- Anunciar `vault-member-save-v1` libera a affordance na UI do app para membro não-admin;
  o save efetivo segue 409 enquanto não houver registry de pedidos de segredo pendentes
  (paridade com o headless Bun, que também anuncia e nunca produz o pedido).
- Projetor quiet-turn exige campos não-vazios; payload incompleto → drop (nunca emite evento
  que o decoder do peer rejeitaria).
