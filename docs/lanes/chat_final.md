---
lane: chat_final
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T18:58:00Z
---

# Lane chat_final — relatório final

Objetivo: fechar `channel-picture-v1`, `file-request-id-v1`,
`conversation-delta-item-type-v1`, `message-client-id-v1 (MISSING apesar das
lanes chat_wire/chat_history/direct)`. Só arquivos novos `chat_final_*` em
`go/internal/remote/` e `go/internal/teamapi/`. Nada de `bun/`, `rust/`,
`go.mod`, commit ou push.

## Arquivos criados

- `go/internal/teamapi/chat_final_clientid.go` — wrap tardio cirúrgico do
  dedupe `clientMessageId` nas 3 rotas de envio + anúncio de
  `message-client-id-v1`; idempotente por Router, sem tocar direct.
- `go/internal/teamapi/chat_final_delta.go` — projector de fan-out do delta
  por peer (`ChatFinalProjectDeltaForPeer`, assinatura EmitMapForPeers),
  seam `ChatFinalDeltaEmitter` e anúncio gated por `Ready()`.
- `go/internal/teamapi/chat_final_picture.go` — decorador
  `ChatFinalHiddenPicture` que injeta o snapshot de hidden-agents no
  Request do REF da picture (repara o fail-open registrado pela chat_wire).
- `go/internal/remote/chat_final_dispatch.go` — entrada única
  `ChatFinalDispatchChannelImage` (REF GET/PUT/DELETE delegando aos
  handlers chat_wire) + `ChatFinalStampFileRequestID`/`ChatFinalFileMetaWireMap`.
- `go/internal/remote/chat_final_delta.go` — emissor no Glue
  (`EmitConversationDelta`/`EmitAgentTaskConversationDelta` via builders
  chat_history + fan-out por peer; `Ready()`; check de interface).
- `go/internal/teamapi/chat_final_test.go`, `go/internal/remote/chat_final_test.go`
  — testes herméticos (fakes, TempDir, zero rede/chaves reais).

## Diagnóstico (por que seguiam MISSING)

1. **message-client-id-v1 — attach/ordem (causa raiz).** O daemon chama
   `WithChatHistoryCapabilities` em ~L505, mas `WithTurnDriver` (instala
   POST start/send/messages, `teamapi/turns.go:107-128`) só roda ~L641.
   O wrap (`chat_history_caps.go:745-755`) não encontra handlers e o gate
   (3 rotas enroladas, L779) nunca dispara. Dois reparos ingênuos são
   armadilhas, ambos evitados pelo helper novo: mover o attach p/ logo
   após o driver ainda perde o start (`WithWelcomeNaming` ~L666 SUBSTITUI
   o handler, `welcome_naming.go` agentNamingStartPattern), e re-chamar
   `WithChatHistoryCapabilities` inteiro re-upserta os honest-400 de
   direct por cima do direct_wire real (~L512), quebrando direct com o
   anúncio ligado.
2. **channel-picture-v1**: produtor+REF+attach existiam (chat_wire), mas
   `rpc.go dispatch` não despacha, `handleRequest` não enfia
   `contentType`, e o daemon nunca cria o producer nem chama
   attach/setter. Bônus: o REF montava Request sem HiddenAgents
   (fail-open) — reparado pelo decorador.
3. **file-request-id-v1**: `webrtc.FileMeta` (frames.go:63-68) sem campo
   `RequestID`; `rpc.go` não carimba. Gate/projetor já existiam.
4. **conversation-delta-item-type-v1**: builders/projectors existiam, mas
   nenhum emissor — o driver emite `agent_message_chunk`
   (`turns/turns.go:644`) sem messageId/createdAt/itemType/revision.
   Derivar delta daí inventaria identidade de mensagem (fabricado).

## Implementado vs. bloqueado

- **message-client-id-v1**: IMPLEMENTADO nesta lane (wrap tardio real,
  reutiliza o registry da chat_history). Anuncia com o Lote A abaixo.
- **channel-picture-v1**: entrada de dispatch + decorador hidden prontos e
  testados; anúncio só no Lote B (dispatch no rpc + setter + attach).
- **file-request-id-v1**: helper de carimbo exportado com matriz de gates
  testada; o campo em `frames.go` e o carimbo em `rpc.go` são do
  coordenador (Lote B) — `FileRequestID: true` só nesse lote.
- **conversation-delta-item-type-v1**: emissor real no Glue + projector,
  testados ponta a ponta no fakeBridge. **NÃO anunciado**: sem fonte de
  streaming em turns, anunciar seria falso. Ativação = Lote C (condicional,
  futuro): turns expor source {messageId,createdAt,itemType,revision} e
  chamar os Emit* do Glue; só então `WithChatFinalConversationDelta(glue)`.
- Nenhuma capability anunciada por esta lane até o lote do coordenador
  (nada fiado no daemon aqui).

## Linhas do coordenador

Âncoras por snippet (números ~atuais; outras lanes editam o daemon.go
concorrente — `filepath`/`time` já importados, `userData`/`channelStore`
em escopo em `New`).

### Lote A — message-client-id-v1 (independente, pode ir sozinho)

`go/internal/daemon/daemon.go` — logo após
`d.router.WithSideQuestions(d.turns, d.sqlStore)` (~L667; DEPOIS de
WithTurnDriver ~L641 e de WithWelcomeNaming ~L666, que substituem
handlers de envio — o wrap tem de ser o último attach dessas rotas):

```go
if announced := d.router.WithChatFinalMessageClientID(nil); len(announced) > 0 {
    d.logf("daemon: message client id attached: %v", announced)
}
```

Não mover nem re-chamar `WithChatHistoryCapabilities` por causa disto
(ver diagnóstico 1). Efeito: dedupe singleflight+replay 24h nas 3 rotas
de envio e `message-client-id-v1` anunciado.

### Lote B — channel-picture-v1 + file-request-id-v1 (lote único)

1. `go/internal/webrtc/frames.go:63-68` — em `FileMeta`, somar:
   ```go
   RequestID string `json:"requestId,omitempty"`
   ```
2. `go/internal/remote/rpc.go` — `handleRequest`: após
   `bodyTransferID := req.Payload.BodyTransferID` (~L81) somar
   `contentType := req.Payload.ContentType`; ~L90 trocar a chamada por:
   ```go
   	peerCtx := g.peerContext(peerID, req)
   	status, bodyOut, file, after := g.dispatch(peerID, peerCtx, req.Payload.Method, path, query, body, bodyTransferID, contentType)
   	if file != nil {
   		if id := ChatFinalStampFileRequestID(file, requestID, peerCtx); id != "" {
   			file.RequestID = id
   		}
   	}
   ```
   e a assinatura de `dispatch` (~L130) ganha `contentType string`.
3. `go/internal/remote/rpc.go` — `dispatch`: após o bloco REF de
   attachments GET (termina ~L149) e antes do comentário instance-transfer:
   ```go
   	if status, body, file, after, handled := g.ChatFinalDispatchChannelImage(peerID, peer, method, path, query, contentType, bodyTransferID); handled {
   		return status, body, file, after
   	}
   ```
4. `go/internal/daemon/daemon.go` — após o bloco `WithChannels`
   (~L468-473): criar o producer UMA vez e registrar as rotas stub:
   ```go
   	channelPicture := teamapi.NewChatHistoryChannelPicture(channelStore, teamapi.NewChanExtChannelImages(filepath.Join(userData, "avatars", "channels")), d.emitChannelsChanged)
   	d.router.WithChatWireChannelPicture(channelPicture)
   ```
   e no `ChatHistoryDeps` do bloco ~L505 somar `ChannelPicture: channelPicture,`
   e `FileRequestID: true,` (só neste lote, com os itens 1-3).
5. `go/internal/daemon/daemon.go` — no bloco `if d.remoteGlue != nil`
   (~L1020), ao lado de `SetInstanceBinary`:
   ```go
   			d.remoteGlue.SetChatWireChannelPicture(teamapi.ChatFinalHiddenPictureFor(channelPicture, d.router))
   ```
   (decorador, não a picture crua — injeta o snapshot de hidden-agents
   que o REF não enxerga.) Efeito: anuncia `channel-picture-v1` +
   `file-request-id-v1`; GET/PUT/DELETE passam a servir bytes de verdade.

### Lote C — conversation-delta-item-type-v1 (CONDICIONAL, não fazer ainda)

Só quando a lane turns expuser a source do streaming (messageId/
createdAt/itemType/revision por chunk, à la delta-buffer do Bun):
`daemon.go` após o bloco do remoteGlue (~L1022):

```go
			d.router.WithChatFinalConversationDelta(d.remoteGlue) // só com a source de turns ligada
```

e o Emit do turns chamar `remoteGlue.EmitConversationDelta(source, delta, revision)`
(o drain em `turns.go:644` é o ponto natural — arquivo de outra lane).

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/chat_final_*.go internal/remote/chat_final_*.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/remote ./internal/webrtc  # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/remote ./internal/webrtc    # VET_OK
GOMAXPROCS=4 go test ./internal/remote -run TestChatFinal -count=1 -v
# PASS DispatchChannelImage / StampFileRequestID / DeltaEmitter  ok 0.010s
GOMAXPROCS=4 go test ./internal/teamapi -run TestChatFinal -count=1 -v
# PASS ClientIDLateWrapOrder / DeltaProjectorAndGate / HiddenPictureDecorator  ok 0.010s
GOMAXPROCS=4 go test ./internal/remote -count=1                               # ok 0.328s (pacote cheio)
GOMAXPROCS=4 go test ./internal/webrtc -count=1                              # ok 2.616s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChatWire|TestChatHistory|TestChannelTail|TestDirectWire|TestChatFinal|TestConvExt' -count=1  # ok 0.130s
```

Cobertura: reprodução da ordem do daemon (early attach não anuncia →
late wrap anuncia + dedupe 1 execução + idempotência + retry pós-driver);
dispatch REF (fallthrough, GET/PUT staged/DELETE, gate 404 sem claim);
matriz do carimbo (streamed/inline/protocol/claim/id/nil + wire map);
emissor delta (claimed com itemType, unclaimed sem, source incompleta
erro sem enviar, glue nil sem panic); projector delta (twin, inválido
stripped, passthrough, nil) e gate de anúncio por Ready; decorador hidden
 cru fail-open vs decorado 404 em GET/PUT/DELETE.

Nota honesta: `go test ./internal/teamapi -count=1` (pacote cheio) tem
3 FAILs em `markers_final_sink_test.go` — lane irmã em voo no mesmo
worktree (arquivos `markers_final_*` untracked, mtime concorrente), sem
relação com esta lane; durante a lane também houve quebra transitória em
`acp/prompts_final_pending.go` (outra lane, já corrigida por ela; build/
vet finais acima estão limpos). `daemon.go` aparece modificado no
worktree por lane irmã (browser_secret) — não toquei nele.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane chat_final: diagnóstico da ordem de boot que mantinha
  `message-client-id-v1` MISSING (attach em L505 antes do turn driver
  em L641; mover perde o start p/ welcome_naming e re-chamar o attach
  quebraria direct) — reparo com wrap tardio cirúrgico pós-driver+
  welcome (`WithChatFinalMessageClientID`, idempotente). Entrada única
  de dispatch REF da channel-picture + decorador que injeta hidden-
  agents (fail-open do REF corrigido) e carimbo exportado de
  file-request-id (campo em FileMeta = coordenador). Emissor delta no
  Glue + projector entregues e testados, mas NÃO anunciados: sem source
  de streaming em turns (só `agent_message_chunk`) anunciar seria
  falso — ativação registrada como lote condicional. Testes:
  `TestChatFinal*` 6/6 PASS, build/vet limpos nos 3 pacotes.

## Riscos/divergências honestas

- O guard de idempotência do wrap tardio é por-Router em memória de
  pacote: se um attach futuro substituir os handlers de envio DEPOIS do
  helper, o dedupe sai do caminho mas a capability continua anunciada
  (mesma classe de risco já registrada na chat_history). Ordem segura
  hoje: helper por último, após WithSideQuestions.
- `ChatFinalStampFileRequestID` devolve o id p/ o call site atribuir;
  até o campo existir em frames.go ele é só especificação testável
  (wire map), não vai p/ a rede. Não usar junto com o stamper frouxo
  `ChatHistoryWithFileRequestID` no mesmo ponto (regra inline difere).
- `PeerContext.Protocol` no glue é sempre o máximo do host (10): o gate
  protocol≥10 do carimbo é claim-only na prática, como na chat_wire.
- Emissor delta: `Ready()` só prova o fan-out; a honestidade do anúncio
  depende do coordenador ligar a source antes (Lote C condicional).
  Evento malformado nunca vaza itemType p/ peer errado (strip no erro).
- Dedupe em memória (reinício perde chaves) — paridade aproximada já
  registrada na chat_history; o wrap tardio não muda essa semântica.
