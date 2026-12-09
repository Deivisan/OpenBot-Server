---
lane: agent_events_wire_final
status: done
model: Muse Ember 1.1 Free
session: ses_da3d3dbf8ffeB6CbGD9U0h2gq4
host: pc
updated: 2026-12-09T19:02:51Z
---

# Lane agent_events_wire_final — 7 pontos de agent_events_apply aplicados

Exceção autorizada exercida: editados somente
`go/internal/turns/uiblocks_ext.go`, `go/internal/turns/turns.go`,
`go/internal/acp/client.go`, `go/internal/remote/sync_transport.go`,
`go/internal/daemon/daemon.go`. Nenhum `agent_events_*.go` tocado;
`bun/`, `rust/`, `go.mod` intactos; mudanças alheias pré-existentes
nos compartilhados (uiblock/context/skills) preservadas — diff das
minhas linhas é mínimo e sem churn de formatação.

## Os 7 pontos (aplicados)

1. **Sink único** (`uiblocks_ext.go:185`): `ObserveAgentEventsToolCall`
   → `ObserveAgentEventsApplyToolCall` (substituição, fold ×1;
   composer delega ao sink final fold+tracker+plan).
2. **Finish recorder** (`turns.go finishTurn`): após
   `rec.result = result`, `NoteAgentEventsFinalTurnFinished(rec, result.Status)`.
3. **Run recorders** (`turns.go runTurn`): após `promptTurn`,
   `RecordAgentEventsFinalTurnStarted(ctx, rec)` +
   `RecordAgentEventsFinalPromptUsage(ctx, rec, rec.client.LastPromptUsage(), "")`.
4. **Message recorders** (`turns.go`): user nos `else` de sucesso dos
   inserts de 636 (anexos) e 641 (simples) —
   `RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))`;
   assistant nos `else` de sucesso de 724/729 —
   `RecordAgentEventsFinalAssistantMessage(ctx, rec)`.
5. **LastPromptUsage** (`acp/client.go`): campo `lastPromptUsage`
   sob `c.mu`, setter `setLastPromptUsage` e getter
   `LastPromptUsage()` (nil-safe nos dois); `promptBlocksOnce`
   guarda o `resultMap` decodificado e limpa o registro no início
   de cada tentativa (retry/falha nunca reaproveita usage anterior).
6. **Sync dispatch** (`sync_transport.go`): primeira linha de
   `handleSyncEventsFrame`, antes do nil-check:
   `if g.handleAgentEventsApplySnapshotRequestFrame(peerID, data) { return true }`.
7. **Attach no daemon** (`daemon.go`): `var agentEventsApplyWiring`
   antes de `turns.New`; criação + `ResolveGlue`/`Logf` após
   `WithTurnDriver`; `EmitSnapshot(d.ctx)` em `turn-completed` no
   closure Emit antes do `if d.remoteGlue`; `Attach(d.router, nil,
   d.sqlStore)` logo após `agentEventsWiring.Attach` (antes de
   `WithHostAnalytics`, mantido); `AttachGlue(d.remoteGlue)` após
   `SetPeerCapabilitiesHook`, antes de `Start()`.

## Anúncio das 3 caps (provado)

- Log do boot (teste daemon): `daemon: agent events apply attached:
  [agent-runtime-snapshots agent-background-work-v1 agent-plan-steps-v1]`.
- Dump real: `go build -trimpath -o /tmp/opencode/agent-events-wire-final/go-hostd
  ./cmd/openbot-go-hostd` + `--dump-capabilities` com userData/workdir
  temporários → as 3 presentes (linhas 7/28/31 de 253 caps).
  `agent-error-link-v1`, `agent-analytics`, `host-analytics`
  ausentes do dump — honesto: sem produtor de error-link neste host
  e sem schema v15 no DB novo (writer segue no-op sem as tabelas).
- Régua: `scripts/go-capability-coverage.py` sobre o dump →
  253 anunciadas (+1 bridge-only), p9 121/135 (89,6%), p10 174/194 (89,7%).

## Arquivos

Editados (5 autorizados): `turns/uiblocks_ext.go` (1 linha),
`turns/turns.go` (+7), `acp/client.go` (+31), `remote/sync_transport.go`
(+3), `daemon/daemon.go` (+11).

Criados (testes, prefixo da lane):
- `go/internal/daemon/agent_events_wire_final_test.go` — `daemon.New`
  real (temp dirs, sem conta/rede): Router real anuncia as 3,
  `Validate()` ok, error-link fora, recorder registrado, feeds vivos.
- `go/internal/remote/agent_events_wire_final_test.go` — dispatch via
  `handleSyncEventsFrame` com syncTransport nil: anúncio no Router
  real + unicast runtime-snapshot pós-auth, drop pré-auth consumido,
  frame não-snapshot cai fora, glue nil não quebra.
- `go/internal/acp/agent_events_wire_final_test.go` — stub ACP:
  `LastPromptUsage` nil antes do prompt e com `stopReason` depois;
  setter/getter/clear e nil-safety.

## Testes executados (PC, focados, GOMAXPROCS=4)

```
gofmt -w <5 editados + 3 testes>                                   # limpo (-l vazio)
go build ./internal/turns ./internal/remote ./internal/acp ./internal/daemon ./internal/teamapi  # OK
go vet   ./internal/turns ./internal/remote ./internal/acp ./internal/daemon ./internal/teamapi  # limpo
go test ./internal/acp    -run TestAgentEventsWireFinal -count=1 -v        # PASS (2/2)
go test ./internal/remote -run 'TestAgentEventsWireFinal|TestAgentEventsApply|TestSyncTransport|TestNewSyncTransport' -count=1 -v  # PASS (12/12)
go test ./internal/remote -run TestAgentEventsWireFinal -count=1 -race     # ok
go test ./internal/acp    -run TestAgentEventsWireFinal -count=1 -race     # ok
go test ./internal/daemon -run 'TestAgentEventsWireFinal|TestNewWiresProducers' -count=1  # ok
go test ./internal/turns  -run TestAgentEvents -count=1                    # ok (sem regressão)
go test ./internal/teamapi -run 'TestAgentEventsFinal|TestAnalyticsFinal|TestAgentEvents' -count=1  # ok
go build -trimpath -o /tmp/opencode/agent-events-wire-final/go-hostd ./cmd/openbot-go-hostd  # OK
OPENBOT_HEADLESS_USER_DATA=$(mktemp -d) OPENBOT_HEADLESS_WORKDIR=$(mktemp -d) ... --dump-capabilities  # 3 caps presentes
python3 scripts/go-capability-coverage.py <caps.txt>               # 253 anunciadas
```

Nota de ambiente: durante a lane, arquivos WIP de lanes vizinhas
(`store/analytics_schema_migrations.go`, `turns/setting_link_marker.go`)
quebraram build por minutos e convergiram sozinhos; resultados acima
são da árvore convergida. Sem `go test ./...`, sem commit/push.

## Rascunho para docs/go-migration-prompt.md (Progresso)

> Lane `agent_events_wire_final` (2026-12-09): os 7 pontos de
> `agent_events_apply` aplicados nos 5 arquivos compartilhados
> autorizados — sink ACP único fold+tracker+plan (sem fold
> duplicado), recorders de finish/run/mensagens alimentando o
> analytics writer, `acp.Client.LastPromptUsage`, dispatch de
> `runtime-snapshot-request` no frame do events channel antes do
> nil-check do sync transport e `AgentEventsApplyWiring.Attach` no
> daemon (turn-completed emite snapshot; glue tardio via
> `AttachGlue`). `agent-runtime-snapshots`,
> `agent-background-work-v1` e `agent-plan-steps-v1` anunciadas —
> provado com Router real (`daemon.New`) e no dump
> `--dump-capabilities` (253 caps; p9 89,6%, p10 89,7%).
> `agent-error-link-v1` segue sem produtor e não anunciada;
> analytics segue gateado pelo schema v15 do DB compartilhado.
> Testes herméticos verdes com -race onde aplicável.

## Riscos/divergências honestas

- Ramo reply-core (`persistThreadReplyCoreUserMessage`): recorder
  user NÃO fiado — o ponto 4 do apply lista só os sucessos de
  636/641 e aquele helper engole erro sem sinalizar sucesso
  (registrar incondicional escreveria atividade de mensagem não
  persistida). Turnos reply não alimentam a atividade user do
  analytics até o helper devolver sucesso.
- `LastPromptUsage` devolve o mapa interno (forma exata do ponto
  5); quem chama não deve mutá-lo. Limpeza no início de cada
  tentativa evita usage stale em retry — desvio mínimo e seguro
  em relação ao snippet literal.
- Snapshot em `turn-completed` é síncrono no closure Emit do
  driver (build a partir das sources vivas, como no desenho do
  final/apply); turnos quietos também disparam o build, com o
  gate de claim/projecção dentro do emissor.
- Anúncio sem conta Signal (dump/boot local): o resolver de glue
  conta como fonte de transporte (precedente `agent-activity`);
  sem bridge, snapshots são descartados silenciosamente até o
  glue existir — comportamento do desenho apply, testado.
