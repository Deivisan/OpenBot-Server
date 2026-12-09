---
lane: chat_wire
status: done
model: Muse Ember 1.1 Free
session: ses_da4022c4effddQqeHAQS66I2eZ
host: pc
updated: 2026-12-09T18:13:15Z
---

# lane chat_wire — início

Objetivo: destravar `channel-picture-v1` (REF binário GET/PUT/DELETE `/v1/channels/image`),
`file-request-id-v1` (RequestID no FileMeta + carimbo no bridge) e avaliar
`chat-history-v1` (port de sessão ACP real para `ContextOps`).

Restrição: apenas arquivos novos `chat_wire_*` em `go/internal/remote/` e/ou
`go/internal/teamapi/`. Não editar existentes, `go.mod`, `bun/`, `rust/`.

## Marco: início (18:08Z)
- Skills carregadas: golang-how-to, golang-context, golang-testing, golang-safety.
- Host declarado PC no brief (nproc=16; `/sys/class/thermal` existe neste PC,
  mas brief manda compilar focado).
- Próximo: ler inventário §channels/§files, contratos no fork
  `/home/deivi/Projetos/openbot-0850` @5221b9a, `docs/lanes/chat_history.md`,
  Go existente (teamapi/chat_history_*, remote/bridge_binary.go, rpc.go,
  remote.go, webrtc/*, acp/acp.go→client.go).

## Marco: auditoria (18:20Z)

Fork @5221b9a relido: `channel-picture-v1.ts`, `chat-history-v1.ts`,
`webrtc-framing.ts`, `route-channels.ts:82-102,415-445`,
`team-webrtc-host-peer.ts:834-980`, `team-webrtc-client-transport.ts:592-644`,
e2e `team-api-routes-e2e.ts:14180-14314`. Go relido: `chat_history_picture.go`,
`chat_history_caps.go`, `conv_ext.go`, `prompts_ext.go`, `remote/rpc.go`,
`remote/bridge_binary.go`, `remote/instance_binary.go`, `webrtc/frames.go`,
`webrtc/bridge_binary_filemeta.go`, `acp/client.go`, `daemon/daemon.go:214-224,444-480,559-579`.

Decisões:

1. **channel-picture-v1**: service já existe (`ChatHistoryChannelPicture`
   Get/Put/Delete sobre `ChanExtChannelImages`+`ChannelStore`). Falta o REF
   binário no remote (precedente `instance_binary.go`/`bridge_binary.go`):
   GET→`result.file` (inline/streamed), PUT corpo via files channel
   (`bodyTransferId`, mime do staged ou `contentType` do payload),
   DELETE→JSON. Gates Bun: sem claim `channel-picture-v1` → rota não casa
   (404 `route not found`); sem claim `channel-chats-v1` ou sem produtor →
   400 `Channel chats are not supported by this connection.`; PUT >512 KiB
   (`AVATAR_IMAGE_LIMITS.storedBytes`, input-limits.ts:116) → 413 antes do
   producer; mime/bytes 415/400 ficam no service. Anúncio: attach Router
   novo nesta lane (rotas stub honestas p/ socket local + def) anuncia só
   com producer — lote único com dispatch REF (precedente
   `WithAttachmentBinaryREF`/`instance_binary.go`).
2. **file-request-id-v1**: Bun carimba `requestId` SÓ no streamed
   (protocol>=10 + claim; inline nunca — host-peer:951-974) e o id válido é
   o `identifier` do framing (`^[A-Za-z0-9:_-]{1,128}$`), mais estrito que
   `validIdentifier`/`ChatHistoryWithFileRequestID` da lane anterior
   (divergência registrada). Go: `webrtc.FileMeta` sem campo — campo é
   linha do coordenador (frames.go); esta lane entrega gate+projetor
   testados (teamapi map + remote helper p/ `RequestID`).
3. **chat-history-v1/ContextOps**: NÃO há sessão provider viva por
   (agent,thread) hoje — turns usam cliente ACP efêmero com `Shutdown`
   ao fim do turno (`turns.go:621-626`, `NewClient` `daemon.go:566-579`) e
   `d.acp` compartilhado (`daemon.go:217`) nunca roda turns (settings).
   `acp.Client.ResetSession()` existe, mas sem registro vivo o port seria
   produtor fabricado. Entrega: `ChatWireACPSessionPort` real sobre seam
   estreita (`SessionReady`+`ResetSession`, superfície exata de
   `acp.Client`) + lookup, com handoff Bun = aposentar sessão; ativação
   exige registro vivo na lane turns — NÃO fiar até lá.

## Implementação (arquivos novos, prefixo `chat_wire_`)

- `go/internal/remote/chat_wire_image_routes.go` — REF binário de
  `GET/PUT/DELETE /v1/channels/image` sobre o producer existente
  (`ChatWireChannelPictureService` ≡ `*teamapi.ChatHistoryChannelPicture`):
  GET→`bridgeBinaryFileResult` (inline/streamed, nome
  `channel-image.{png,jpg,webp}`), PUT com corpo staged do files
  channel (mime do staged vence `contentType` do payload; teto
  512 KiB→413 antes do producer, texto Bun verbatim), DELETE→wire do
  canal. Gates Bun: 401 não-autenticado → sem claim picture 404
  `route not found` → sem claim `channel-chats-v1` ou sem producer
  400 `Channel chats are not supported by this connection.`
  Registry por-Glue (sem editar `remote.go`) + `SetChatWireChannelPicture`.
- `go/internal/remote/chat_wire_filemeta.go` — binding do bridge p/
  o carimbo: `chatWireFileRequestIDToStamp` (gate Bun: streamed,
  protocol≥10, claim, id framing) + `chatWireFileMetaWireMap`
  (shape JSON testável hoje; o campo em `frames.go` é do coordenador).
- `go/internal/teamapi/chat_wire_filemeta.go` — gate puro:
  `ChatWireFileRequestIDValid` (`^[A-Za-z0-9:_-]{1,128}$`, framing),
  `ChatWireShouldStampFileRequestID`, `ChatWireStampFileMetaMap`
  (cópia, nunca muta; inline nunca carimba).
- `go/internal/teamapi/chat_wire_image_ref.go` —
  `Router.WithChatWireChannelPicture(picture)`: registra as 3 rotas
  (handlers honestos-400 p/ socket local; o REF intercepta antes do
  Router no WebRTC) e anuncia `channel-picture-v1` só com producer.
- `go/internal/teamapi/chat_wire_contextops.go` —
  `ChatWireACPSessionPort` (`PromptsExtSessionPort` real sobre
  `ChatWireACPClient{SessionReady, ResetSession}` ≡ `acp.Client`):
  compact = handoff (aposenta a sessão), ausente/sem sessão =
  `ErrPromptsExtSessionUnavailable`; reset ausente = nil.
  `ChatWireContextOps(lookup)` com guarda typed-nil (o teste pegou o
  trap: `NewPromptsExtContextOps(NewChatWireACPSessionPort(nil))`
  embrulhava typed-nil como pronto — corrigido na origem).
- Testes: `go/internal/remote/chat_wire_test.go`,
  `go/internal/teamapi/chat_wire_test.go`.

Implementado vs. bloqueado:

- **channel-picture-v1**: producer+REF+attach prontos e testados;
  anúncio só no lote do coordenador (dispatch + setter + attach,
  linhas abaixo). Hoje: NÃO anunciado (nada fiado no daemon).
- **file-request-id-v1**: gate/projetor prontos e testados; falta o
  campo `RequestID` em `webrtc.FileMeta` + carimbo em
  `handleRequest` (coordenador). NÃO anunciado até lá.
- **chat-history-v1/context-compact/reset**: port real entregue,
  MAS sem registro vivo de clientes por (agent,thread) o lookup
  não resolve nada em produção — turns encerram o cliente ACP a
  cada turno (`turns.go:621-626`) e `d.acp` é settings-only
  (`daemon.go:214-224,559-566`). NÃO fiar `ChatWireContextOps` até
  a lane turns manter clientes vivos; fiar antes anunciaria falso.

## Linhas do coordenador (exatas, lote único)

1. `go/internal/webrtc/frames.go:63` — campo em `FileMeta`
   (hoje Size/Name/MimeType/Inline):
   ```go
   RequestID string `json:"requestId,omitempty"`
   ```
2. `go/internal/remote/rpc.go` — `handleRequest`: após
   `bodyTransferID := req.Payload.BodyTransferID` (~L81) adicionar
   `contentType := req.Payload.ContentType`; capturar o peer e o
   carimbo (hoje L90 inline):
   ```go
   	peerCtx := g.peerContext(peerID, req)
   	status, bodyOut, file, after := g.dispatch(peerID, peerCtx, req.Payload.Method, path, query, body, bodyTransferID, contentType)
   	if file != nil {
   		if id, ok := chatWireFileRequestIDToStamp(requestID, peerCtx, file.IsInline()); ok {
   			file.RequestID = id
   		}
   	}
   ```
   e a assinatura de `dispatch` (L130) ganha `contentType string`.
3. `go/internal/remote/rpc.go` — `dispatch`: após o bloco REF de
   attachments GET (termina ~L149) e antes do bloco instance-transfer:
   ```go
   	// REF: channel-picture binary routes (lane chat_wire).
   	if ChatWireIsChannelImageDispatch(method, path) {
   		switch method {
   		case "GET":
   			return g.refChatWireChannelImageGet(peerID, peer, query)
   		case "PUT":
   			return g.refChatWireChannelImagePut(peerID, peer, query, contentType, bodyTransferID)
   		case "DELETE":
   			return g.refChatWireChannelImageDelete(peerID, peer, query)
   		}
   	}
   ```
4. `go/internal/daemon/daemon.go` — logo após
   `d.router.WithTurnDriver(d.turns)` (L605):
   ```go
   	channelPicture := teamapi.NewChatHistoryChannelPicture(channelStore, teamapi.NewChanExtChannelImages(filepath.Join(userData, "avatars", "channels")), d.emitChannelsChanged)
   	d.router.WithChatWireChannelPicture(channelPicture)
   	attachedChatHistory := d.router.WithChatHistoryCapabilities(teamapi.ChatHistoryDeps{
   		Store: d.sqlStore, Channels: channelStore,
   		ChannelPicture: channelPicture,
   		FileRequestID:  true, // só neste lote, com os itens 1-2
   		// ContextOps: teamapi.ChatWireContextOps(lookup) — NÃO até
   		// existir registro vivo de clientes ACP por (agent,thread).
   	})
   	d.logf("daemon: chat history attached: %v", attachedChatHistory)
   ```
   (`channelStore`/`userData` estão em escopo; `path/filepath` já
   importado em daemon.go:28; `emitChannelsChanged(id, rev)` em
   events.go:351.) Efeito: anuncia `channel-picture-v1`,
   `file-request-id-v1` e `message-client-id-v1` (wrap do caps);
   `chat-history-v1` segue OFF sem ContextOps — honesto.
5. `go/internal/daemon/daemon.go` — no bloco `if d.remoteGlue != nil`
   (L931-934), ao lado de `SetInstanceBinary`:
   ```go
   			d.remoteGlue.SetChatWireChannelPicture(channelPicture)
   ```
6. Opcional/futuro (registry → campo): mover o producer p/ campo do
   `Glue` em remote.go e trocar `chatWirePictureSvc()` — não é
   necessário p/ funcionar; o registry por-Glue já é o seam.

## Testes (executados no PC, focados)

```sh
cd go
gofmt -w internal/teamapi/chat_wire_*.go internal/remote/chat_wire_*.go  # GOFMT_OK
GOMAXPROCS=4 go build ./internal/teamapi ./internal/remote ./internal/webrtc  # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/remote ./internal/webrtc    # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChatWire|TestChatHistory' -count=1  # ok 0.043s
GOMAXPROCS=4 go test ./internal/remote -run 'TestChatWire' -count=1          # ok 0.015s
GOMAXPROCS=4 go test ./internal/remote ./internal/webrtc -count=1            # ok (suíte cheia dos pacotes)
```

Cobertura: gates REF (401/404-sem-claim/400-sem-chats/sem-producer),
GET streamed+inline, PUT staged (mime staged vence, >512KiB→413 sem
chamar producer, 415 passthrough, sem-body), DELETE, 404 de versão;
carimbo (matriz protocol/claim/inline/id, wire map, sem mutar input);
port ACP (compact vivo/morto/ausente, reset, ctx cancelado, nil
lookup); attach Router (anuncia só com producer, stubs 400,
idempotente, `Validate`).

Nota honesta: `go test ./internal/teamapi -count=1` (suíte cheia)
tem 1 FAIL pré-existente de lane irmã — `TestEmailWireMailboxUTF7`
(`email_wire_test.go:417`, encode UTF7) — sem relação com esta lane;
não toquei no arquivo. Rodadas iniciais pegaram 2 bugs reais já
corrigidos na origem: typed-nil em `ChatWireContextOps(nil)` e uma
variável trocada no teste de oversize.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane chat_wire: REF binário de `/v1/channels/image` pronto
  (GET/PUT/DELETE sobre `ChatHistoryChannelPicture`, gates Bun
  404/400/413, corpo staged) + gate/carimbo de `file-request-id-v1`
  (só streamed, protocol≥10+claim, id framing) + attach Router que
  anuncia `channel-picture-v1` com producer. `ChatWireACPSessionPort`
  entrega o port ACP real p/ `ContextOps` (handoff = aposentar
  sessão), mas segue NÃO fiado: sem registro vivo de clientes por
  thread (turns encerram o ACP por turno) fiar seria anúncio falso.
  Nada anunciado nesta lane; ativação = lote do coordenador
  (campo FileMeta + dispatch REF + setter + attach no daemon).

## Riscos/divergências honestas

- `PeerContext.Protocol` no glue é sempre 10 (host max, peer.go);
  o gate protocol≥10 vira claim-only na prática — quando houver
  negociação por peer (PERGUNTA já registrada em peer.go), o gate
  passa a valer de verdade sem mudar esta lane.
- O carimbo Go vai em `result.file` (shape REF desta host), não no
  frame `file-open` do files channel como no Bun (sendStream) — o
  host Go não emite file-open em downloads; segue a decisão já
  registrada da lane chat_history.
- `ChatHistoryWithFileRequestID` (lane anterior) segue existindo
  com regra mais frouxa (inline carimba, `validIdentifier` ≤160);
  o caminho novo (`ChatWire*`) é o estrito/Bun — coordenador não
  deve usar os dois no mesmo ponto.
- REF de imagem não popula `HiddenAgents` (o Router o preencheria
  via Dispatch); com set vazio o producer entende "nada hidden" —
  visibilidade por hidden-agents fica p/ quando o dispatch ganhar
  o snapshot (divergência registrada, fail-open só p/ esse filtro).
- Registry package-level por-Glue nunca desregistra (1 Glue por
  processo no daemon; em testes, ponteiros distintos). Trocar por
  campo do Glue é o item 6 opcional do coordenador.
- PUT sem `bodyTransferId` chega ao producer sem bytes (415/400
  dele) — paridade com corpo HTTP vazio; upload incompleto com
  transfer id responde 400 invalid-image direto no REF.

