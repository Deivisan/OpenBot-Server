---
lane: agent_admin_final
status: done
model: muse-ember-1.1-free
host: pc
session: ses_da3e8ebc9ffeNsR06ElAmdHelC
updated: 2026-12-09T18:45:00-03:00
---

# Lane agent_admin_final — relatório final

Objetivo: fechar `agent-turn-retry-v1`, `agent-usage-limit-v1`,
`agent-profile-generation`, `agent-duplication` e `agent-publish-v1`
(se houver fonte). Arquivos novos com prefixo `agent_admin_final_`
em `go/internal/teamapi/`. Sem tocar `agent_tail*.go`,
`announce_audit*.go`, `agent_marketplace*.go`, `daemon*.go`, `go.mod`.

## Arquivos criados

- `go/internal/teamapi/agent_admin_final_producers.go` (1587 linhas):
  store seam `AgentAdminFinalStore` + 4 verbos novos no `*SQLStore`
  (SetModel, FailedTurn, SetProfile, Names); producers reais
  `AgentAdminFinalModelSwitcher` (usage-limit switcher + retry/model),
  `AgentAdminFinalRetryDriver`, `AgentAdminFinalDuplicator`
  (workspace copy), parsers puros do profile (`ipc-agent-profile.ts`),
  `AgentAdminFinalProfileGenerator` (single-flight sobre model seam)
  e `AgentAdminFinalProfileSaver` (create/update + dedupe + layout);
  attach `WithAgentAdminFinalCapabilities`.
- `go/internal/teamapi/agent_admin_final_test.go` (505 linhas):
  8 testes herméticos (SQLite real via `sqlStoreFixture` em
  `t.TempDir()`, starter/model fakes, zero rede/segredos).

## Implementado vs bloqueado (evidência do fork @5221b9a + Go atual)

| capability | produtor entregue | anúncio |
|---|---|---|
| agent-turn-retry-v1 | `AgentAdminFinalRetryDriver`: lookup do turno falho na projeção (user msg sem assistant completed e turno não ativo na thread) + apply do modelo no form /model (effort preservado) + starter seam (daemon fecha sobre `turns.Driver.StartTurn`, não-bloqueante). Sem turno falho → `ErrRetryUnavailable` (409), nunca mensagem fabricada | com store+starter |
| agent-usage-limit-v1 | `AgentAdminFinalModelSwitcher`: escreve provider/model/effort/account no `agent_json` + coluna `model` (lida por `AgentModel`→`SetModel` a cada turno). Snapshot segue vazio honesto: não há produtor de gate de uso no host | com store (switcher) |
| agent-profile-generation | rotas novas generate+save: parsers fiéis a `ipc-agent-profile.ts` (bounds 80/120/2000, seed, hues, uuidv4); generate via model seam (single-flight `ErrAgentAdminFinalProfileBusy` 409, decode estrito do draft); save via `AgentCreateStore` (create) ou update de campos (agentId), dedupe por operationId (`AgentExtCreateOperationRegistry`), layout assign best-effort, initialMessage via starter | só com model+saver |
| agent-duplication | `AgentAdminFinalDuplicator`: cópia do workspace sob `AgentsRoot` (sem symlinks, tetos 10k arquivos/256MiB), nome único no roster, insert com provider/model/effort/avatar da fonte, layout assign, dedupe; falha de cópia → rollback + 409 `agent_duplication_failed` | com store+layout+root |
| agent-publish-v1 | **sem fonte remota** (account client sem request autorizado a agent-templates; adapter gated da lane `agent_marketplace` já existia). Attach só injeta `RemotePublish/RemoteUnpublish` que o coordenador passar e re-decide o gate existente (Publisher+AgentSource+3 rotas). Nada fabricado (sem shareUrl local) | só com funcs remotas reais |

## Linhas do coordenador (fiação em shared, NÃO aplicada)

Âncora: `go/internal/daemon/admin.go`, logo após o bloco do
marketplace (linhas 325–327 hoje) e antes de `attachedMiscAdmin`
(linha 328). Adicionar import `"github.com/Deivisan/OpenBot-Server/go/internal/turns"`
ao bloco de imports do arquivo (context/filepath já importados):

antes:
```go
	if attachedMarket := marketplaceWiring.Attach(d.router, svc); len(attachedMarket) > 0 {
		d.logf("daemon: agent marketplace attached: %v", attachedMarket)
	}
	attachedMiscAdmin := d.router.WithMiscAdminCapabilities(teamapi.MiscAdminDeps{
```

depois (acrescentar entre os dois):
```go
	attachedAdminFinal := d.router.WithAgentAdminFinalCapabilities(teamapi.AgentAdminFinalDeps{
		Store:      d.sqlStore,
		Extras:     svc,
		AgentsRoot: filepath.Join(d.userData, "agents"),
		OnCreated: func(ctx context.Context, agentID string) {
			d.emitAgentsChanged()
		},
		RetryStartTurn: func(ctx context.Context, agentID, threadID, text string) error {
			_, err := d.turns.StartTurn(ctx, agentID, threadID, text)
			return err
		},
		ProfileModel: func(ctx context.Context, system, prompt string) (string, error) {
			return d.turns.PromptToolless(ctx, turns.ToollessRequest{System: system, Prompt: prompt})
		},
	})
	d.logf("daemon: agent admin final attached: %v", attachedAdminFinal)
```

Efeito esperado: log `agent admin final attached:
[agent-turn-retry-v1 agent-usage-limit-v1 agent-duplication
agent-profile-generation]` (publish segue fora até existirem
funcs remotas). Ordem segura: `AttachAdmin` roda em
`daemon.go:1066`, após `turns.New` (`daemon.go:600`), então
`d.turns` está vivo nas closures. Se um dia o coordenador ligar
um `Snapshot` real no `WithAgentUsageLimit` (admin.go:189), passar
o mesmo func em `UsageSnapshot` neste deps — este attach roda por
último e substituiria o snapshot pelo vazio honesto.

## Testes executados (PC)

Blocker de compilação reportado pelo orquestrador (campo/método
`registry` em `:851`/`:1020`): corrigido renomeando os métodos
para `opRegistry()` nas duas structs; confirmado por build limpo.

```
gofmt -w internal/teamapi/agent_admin_final_producers.go internal/teamapi/agent_admin_final_test.go  # ok
GOMAXPROCS=4 go build ./internal/teamapi ./internal/extras ./internal/turns   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/extras                      # VET_EXIT=0
GOMAXPROCS=4 go test ./internal/teamapi -run TestAgentAdminFinal -count=1 -v
# PASS 8/8 (0.025s): NoProducersAnnounceNothing, UsageLimitSwitchReal,
# RetryFailedTurn (204 falho / 409 completo+desconhecido / model form
# com effort preservado), DuplicateWorkspaceCopy (201 cópia+nome
# uniquificado+dedupe / 409 sem workspace), ProfileGenerate,
# ProfileGenerateBusyAndInvalid, ProfileSave (201 create+dedupe /
# update / 400s), PublishGate (gated sem funcs; anuncia+serve com)
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestAgentAdminFinal|TestAgentTail|TestAnnounceAudit|TestAgentMarketplace|TestTurnRetry|TestAgentUsageLimit|TestAgentSettings|TestAgentCreate|TestBaseline' -count=1
# ok 0.285s, sem regressão
GOMAXPROCS=4 go test ./internal/extras -count=1                               # ok
```

Nota de ambiente: lanes paralelas editaram o worktree durante a
sessão (`queue_lifecycle_final.go` 15:41, `feedback_final_phone.go`,
`agent_events_final_producer.go` em turns) quebrando o build do
pacote por minutos; após assentarem, build+vet+test acima ficaram
verdes. Nada de arquivo alheio foi tocado por esta lane.

## Anunciadas / não

Com a fiação do coordenador: **anuncia** agent-turn-retry-v1,
agent-usage-limit-v1, agent-duplication, agent-profile-generation.
**Não anuncia** agent-publish-v1 (sem fonte remota; seam pronto).
Sem fiação ou sem produtor individual, cada uma segue gated no
seu attach (rotas respondem 400 honesto).

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `agent_admin_final` (2026-12-09): producers reais em
> `go/internal/teamapi/agent_admin_final_producers.go` —
> switcher de usage-limit (write de provider/model/effort no
> `agent_json` + coluna model), driver de retry (lookup do turno
> falho na projeção + `StartTurn`), duplicator com cópia de
> workspace sob AgentsRoot, e profile-generation completo
> (generate via `PromptToolless` single-flight + save via
> AgentCreateStore com dedupe/layout), atrás de
> `WithAgentAdminFinalCapabilities`. Publish segue gated: sem
> cliente remoto de marketplace no host, o attach só injeta
> funcs reais do coordenador. Testes focados 8/8 + regressão
> verde no PC. Fiação: 1 bloco após o marketplace wiring em
> `daemon/admin.go` (+import turns).

## Riscos / divergências honestas

- Retry: "turno falho" = user msg sem assistant completed e turno
  não ativo — um turno interrompido/meio-persistido também lê como
  falho (o Bun relê a delivery da mailbox, inexistente aqui).
  Attachments do turno original não são reenviados (o prompt
  recuperado é só o texto).
- Retry/model: sem catálogo de modelos no host, a choice validada
  pelo codec é aplicada direto (seam `ModelAvailable` opcional);
  modelo recusado pelo engine aparece como falha do novo turno.
- Profile generate: o prompt de sistema é do host Go (o do Bun
  vive no app desktop, fora do fork pinado); extração de JSON de
  reply com prose/fences é tolerada, decode estrito em seguida.
- Profile save: título do draft é validado mas não persistido
  (`InsertCreatedAgent` grava `title:""`, divergência já
  documentada da lane create); sem starter ligado, agente criado
  fica sem a initial message (mesmo regime do SendInitial da
  creation lane). Save com `agentId` ignora `initialMessage`.
- Duplication: sufixo de nome único (" copy", " copy 2") é regra
  do host Go (sufixo do Bun fora do fork); dedupe sem escopo de
  membro (seam não carrega peer); avatar como arquivo só é
  copiado se estiver dentro do workspace; layout usa o assign
  "unassigned" da creation lane (snapshot não lista o id novo —
  presença vem da normalização do roster).
- Usage-limit: a lista é o snapshot vazio honesto (sem gate de
  uso não há holds); `providerAccountId` ausente no switch
  preserva o valor gravado no agent_json.
