---
lane: conversation_delta
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T20:05:00Z
---

# Lane conversation_delta — relatório final

Objetivo: destravar `conversation-delta-item-type-v1` criando a fonte de
streaming que o driver não expõe (messageId/createdAt/itemType/revision por
chunk) e o emissor/fan-out por peer, sem editar compartilhados. Só arquivos
novos `conversation_delta_*` em `go/internal/turns/`, `remote/`, `teamapi/`.
Não toquei `chat_final_*.go`, `turns.go`, `remote/events.go`, `daemon*.go`,
`bun/`, `rust/`, `go.mod` (o `turns.go`/`daemon.go` aparecem modificados no
worktree por lanes irmãs em voo — nenhuma referência a esta lane neles).

## Arquivos criados

- `go/internal/turns/conversation_delta_tracker.go` — source tracker:
  valida a source completa, deriva messageId/itemType das bases reais do
  driver, carimba createdAt no 1º chunk, reserva revision no DB injetado,
  emite conversation-delta (+ twin agent-task) via sink; quiet nunca emite;
  nada é inventado (sem revision source = drop + erro).
- `go/internal/teamapi/conversation_delta_revision.go` —
  `SQLStore.ReserveConversationDeltaRevision` (UPDATE…RETURNING em
  `projection_threads.last_event_sequence`).
- `go/internal/teamapi/conversation_delta_attach.go` — projector por peer
  (`ConversationDeltaProjectForPeer`, reusa o chat_final) + attach gated
  duplo `WithConversationDeltaSource(emitter, source)`.
- `go/internal/remote/conversation_delta_fanout.go` — adapter
  `ConversationDeltaSink(glue)` (Ready = glue + bridge; nil-safe).
- Testes: `turns/conversation_delta_tracker_test.go`,
  `teamapi/conversation_delta_attach_test.go`,
  `remote/conversation_delta_fanout_test.go` (herméticos: fakes, TempDir,
  zero rede/chaves reais).

## Diagnóstico (fork @5221b9a + Go atual)

- Contrato `conversation-delta-item-type-v1.ts`: copia itemType bounded
  (≤128 UTF-16) da source p/ `conversation-delta`/`agent-task-conversation-delta`.
- Produtor Bun = `delta-buffer.ts` #send: source {agentId, publicThreadId,
  turnId, messageId=itemId ACP, createdAt da mensagem criada no 1º delta,
  itemType}; revision do DB (`reserveConversationRevision`→`reserveSequence`
  ou retorno do `persistStreamingMessage`). Cliente mobile
  (`streamDeltas`): descarta delta com `revision <= revision` da página —
  revision precisa ser real, crescente, no mesmo espaço do snapshot.
- Go: chunk sink (`turns.go:674-684`) emite só `agent_message_chunk`
  {agentId,threadId,turnId,text}; o cliente ACP descarta `messageId` do
  update. Bases reais: messageId persistido `turnID+":assistant"`
  (`turns.go:728,734`); itemType `turnsExtAssistantItemType` =
  `final_answer`/`routine_quiet_answer`; revision do snapshot =
  `last_event_sequence` (bump +1/`InsertMessage`) — sem reserve por chunk.
  `createdAt` persistido nasce no `InsertMessage` (fim), ≠ Bun (1º delta).

## Implementado vs. bloqueado

- **Tracker (turns)**: IMPLEMENTADO e testado. messageId só via
  `ConversationDeltaAssistantMessageID` (= fórmula do persist);
  itemType via `turnsExtAssistantItemType`; createdAt carimbado na 1ª
  observação da chave (clock injetável; divergência vs. row persistida
  documentada no header); revision NUNCA mintada localmente — vem de
  `ConversationDeltaRevisionSource`, com guarda monotônica por thread.
- **Revision real (teamapi)**: IMPLEMENTADO e testado contra SQLite real
  (fixture `sqlStoreFixture`): 3→4→5→6, `InsertMessage` continua 6→7,
  thread desconhecida/vazia/nil → erro sem bump.
- **Projector + attach (teamapi)**: IMPLEMENTADO. Projector reusa
  `ChatFinalProjectDeltaForPeer` (1 implementação); attach novo exige
  emitter Ready **e** tracker Ready (o helper antigo da chat_final, que
  anuncia só com o Glue, NÃO deve ser usado no caminho vivo).
- **Fan-out (remote)**: adapter sobre o emissor chat_final já existente
  (builders + `EmitMapForPeers`); nenhum edit em `remote/` compartilhado.
- **NÃO anunciado por esta lane**: nada foi fiado no daemon aqui. A
  capability só pode anunciar no lote único do coordenador abaixo
  (drain + tracker + attach juntos). Sem esse lote, anunciar seria falso —
  exatamente o bloqueio Lote C registrado em `chat_final.md`, agora
  destravado do lado da fonte.

## Linhas do coordenador (lote único, aplicar junto)

Âncoras re-checadas após lanes irmãs (~09/12 16h; números podem derivar).

### 1. `go/internal/turns/turns.go` — campo + attach + drain

No struct `Driver`, junto aos hooks existentes (após o bloco
`mcpIdentityHook` ~L341-344):

```go
	// conversationDelta, when attached, streams conversation-delta
	// events from turn chunks (conversation_delta_tracker.go); nil = off.
	conversationDelta *ConversationDeltaTracker
```

E o setter (perto do campo):

```go
// AttachConversationDeltaTracker attaches the streaming source the
// chunk sink feeds; nil detaches (chunks then ride agent_message_chunk only).
func (d *Driver) AttachConversationDeltaTracker(t *ConversationDeltaTracker) {
	d.conversationDelta = t
}
```

No chunk sink em `runTurn` (~L674-684), trocar o bloco
`if !rec.quiet { d.emitEvent(...) }` por:

```go
		if !rec.quiet {
			ev := Event{Type: "agent_message_chunk", AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.id, Text: chunk}
			d.emitEvent(ev)
			if d.conversationDelta != nil {
				if err := d.conversationDelta.ObserveEvent(ctx, ev); err != nil {
					d.log("turns: conversation delta chunk dropped: %v", err)
				}
			}
		}
```

Em `finishTurn`, logo após `d.emitEvent(ev)` (~L757):

```go
	if d.conversationDelta != nil {
		_ = d.conversationDelta.ObserveEvent(context.Background(), ev)
	}
```

(lê-se como forget da chave — o branch turn-completed do tracker).

E nos dois persist sites (~L728 e ~L734), trocar `rec.id+":assistant"` por
`ConversationDeltaAssistantMessageID(rec.id)` (fonte única da derivação).

### 2. `go/internal/daemon/daemon.go` — criar tracker + attach gated

No bloco `if d.remoteGlue != nil {` (~L1131), após
`d.remoteGlue.SetPeerCapabilitiesHook(d.turns.NoteClientCapabilities)`:

```go
			conversationDelta := turns.NewConversationDeltaTracker(remote.ConversationDeltaSink(d.remoteGlue), d.sqlStore)
			conversationDelta.SetTaskResolver(func(ctx context.Context, threadID string) (string, bool, error) {
				return d.sqlStore.TurnsExtTaskIDForThread(ctx, threadID)
			})
			d.turns.AttachConversationDeltaTracker(conversationDelta)
			if announced := d.router.WithConversationDeltaSource(d.remoteGlue, conversationDelta); len(announced) > 0 {
				d.logf("daemon: conversation delta attached: %v", announced)
			}
```

(`d.sqlStore` satisfaz `ReserveConversationDeltaRevision` estruturalmente;
`remote.ConversationDeltaSink(nil)` seria nil — aqui o glue é não-nil.)

### 3. `go/internal/remote/` — nenhuma linha

Adapter novo + emissor `chat_final_delta.go` já existentes bastam;
`events.go`/`EmitTurnEvent` intocados. NÃO chamar
`WithChatFinalConversationDelta` (gate fraco) neste caminho.

Ordem do lote: aplicar 1+2 no mesmo commit; anunciar só com o drain ligado
(o attach já exige tracker Ready, mas tracker Ready sem drain seria anúncio
sem produtor — a disciplina é do lote, como no Lote C da chat_final).
`agent_message_chunk` continua emitido no mesmo batch (consumidores
web/e2e); removê-lo é decisão separada.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/turns/conversation_delta_*.go internal/teamapi/conversation_delta_*.go internal/remote/conversation_delta_*.go
GOMAXPROCS=4 go build ./internal/turns ./internal/remote ./internal/teamapi   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/turns ./internal/remote ./internal/teamapi     # VET_OK
GOMAXPROCS=4 go test ./internal/turns -run TestConversationDelta -count=1 -v
# PASS 5/5 (ObserveEvent / SkipsQuietAndNonChunks / Refusals / TaskTwin / ExplicitSourceRules) ok 0.009s
GOMAXPROCS=4 go test ./internal/teamapi -run TestConversationDelta -count=1 -v
# PASS 3/3 (ProjectForPeer / AttachGate 6 subcasos / ReserveRevision em SQLite real) ok 0.014s
GOMAXPROCS=4 go test ./internal/remote -run 'TestConversationDelta|TestChatFinal' -count=1 -v
# PASS 5/5 (SinkReadiness / TrackerToFanOut claimed+unclaimed+quiet / 3 chat_final) ok 0.011s
GOMAXPROCS=4 go test ./internal/turns -run 'TestConversationDelta|TestTurnsExt' -count=1        # ok 0.031s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChatFinal|TestConversationDelta|TestChatHistory|TestConvExt' -count=1  # ok 0.165s
GOMAXPROCS=4 go test -race ./internal/turns -run TestConversationDelta -count=1                  # ok 1.050s
```

Cobertura: source derivada do evento (messageId/itemType/createdAt estável/
revisions crescentes do DB fake começando em 100); quiet/vazio/não-chunk
ignorados sem reserve; recusas (nil sink/revision, sink not-ready, source
incompleta, itemType >128 UTF-16, erro de revision, revision stale, erro de
sink); twin agent-task (resolver estrito só no 1º chunk, erro de resolver
dropa); regras de source explícita (1ª vence, itemType atualiza — paridade
Bun); projector (claimed/unclaimed/sem-lista/inválido/twin/passthrough/nil);
matriz do gate duplo (6 casos + nil Router + re-attach); reserve real
(sequência, ThreadMeta, persist continua, falhas não bumpam); ponta a ponta
tracker→adapter→Glue→bridge fake (itemType só p/ claimed, revision 402/403,
quiet não emite). Nota: `go build ./internal/turns` falhou transientemente
durante a lane por lane irmã (`setting_link_marker.go` redeclare, mtime
concorrente) — estabilizou sozinha; build/vet finais limpos. Pacotes
inteiros (`go test ./internal/<pkg>` sem -run) não rodados por instrução da
lane (foco + lanes irmãs no mesmo worktree).

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane conversation_delta: criada a fonte de streaming que faltava p/
  `conversation-delta-item-type-v1` (Lote C da chat_final) sem fabricar
  identidade: tracker em turns deriva messageId do id persistido
  (`turnID+":assistant"`), itemType do stamp real do turno, createdAt do
  relógio no 1º chunk (paridade Bun; divergência vs. row final registrada)
  e revision reservada no DB (`UPDATE…RETURNING` em
  `last_event_sequence`, análogo a `reserveConversationRevision`) — sem
  revision source o tracker dropa em vez de mintar números. Attach gated
  duplo (emissor + tracker Ready) substitui o gate fraco anterior; fan-out
  por peer via adapter no Glue. Capability NÃO anunciada nesta lane:
  ativação = lote único do coordenador (drain em turns + tracker no daemon).
  Testes: 10 funções novas PASS (turns 5 + teamapi 3 + remote 2, + race),
  build/vet limpos nos 3 pacotes.

## Riscos/divergências honestas

- **Custo por chunk**: cada delta faz 1 UPDATE síncrono no SQLite (conexão
  única) dentro do sink do ACP. O Bun coalesce (100 ms / 8 KiB em
  `delta-buffer.ts`); se a taxa de chunks for alta no aparelho, coalescer
  no tracker (buffer+flush) antes de ligar em produção. O reserve também
  avança a revision do snapshot por chunk — paridade com o flush do Bun,
  mas muda a cadência de `ThreadMeta` observada por outros leitores.
- **createdAt divergente**: delta usa o instante do 1º chunk; a row
  persistida usa o fim do turno. O placeholder do app é substituído na
  página seguinte (createdAt muda), sem perda de texto.
- **Turno falho/interrompido**: chunks já streamaram (como hoje via
  `agent_message_chunk`), mas a row assistente só persiste em
  completed+reply — o placeholder local some na próxima página. Paridade
  aproximada com o comportamento atual; o Bun persiste streaming parcial.
- **Thread sem row**: reserve erro → chunk dropado (e o snippet do
  coordenador loga por chunk — considerar guarda de log único no lote).
- **messageId ACP real continua inexistente**: se o ACP um dia expuser
  itemId por chunk, o tracker deve passar a recebê-lo na source (1 linha no
  drain) e a derivação `turnID+":assistant"` aposentada — hoje ela é a
  identidade real da row, não invenção.
- **Chat ativa duplicada**: `agent_message_chunk` e `conversation-delta`
  coexistem no lote proposto; clientes que consomem ambos precisam deduplicar
  pelo desenho atual do app (o mobile só consome o delta). Não remover o
  chunk sem auditar web/e2e.
- Anúncio continua dependendo do lote do coordenador: esta lane não anunciou
  `conversation-delta-item-type-v1` (sem rota nova — capability de eventos;
  produtor = tracker+emissor agora reais, ativação no lote).
