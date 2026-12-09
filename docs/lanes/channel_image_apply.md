---
lane: channel_image_apply
status: done
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T18:53:27Z
---

# Lane channel_image_apply — relatório final

Objetivo: fechar `channel-picture-v1` + `file-request-id-v1` aplicando o
Lote B da lane `chat_final` sem editar compartilhados. Só arquivos novos
`channel_image_apply_*` em `go/internal/remote/` e `go/internal/teamapi/`.
Nada de `bun/`, `rust/`, `go.mod`, commit ou push. Nenhum arquivo
compartilhado foi editado por esta lane.

## Arquivos criados

- `go/internal/teamapi/channel_image_apply_picture.go` — builder
  `NewChannelImageApplyPicture` (producer cru + twin filtrado por
  hidden-agents sobre a MESMA instância), gate `ChannelImageApplyUsable`
  e wrapper do carimbo em mapa (`ChannelImageApplyStampFileMetaMap`).
- `go/internal/teamapi/channel_image_apply_attach.go` — attach único
  `Router.WithChannelImageApply(deps)`: registra as 3 rotas REF
  (GET/PUT/DELETE via `WithChatWireChannelPicture`) e anuncia as 2 só
  com producer utilizável + rotas servidas (+ claim do carimbo).
- `go/internal/remote/channel_image_apply_dispatch.go` — wrappers
  apply-named do dispatch REF (`ChannelImageApplyDispatchChannelImage`),
  do carimbo (`ChannelImageApplyStampFileRequestID` +
  `ChannelImageApplyFileMetaWireMap`) e o wiring no Glue
  (`ChannelImageApplyWirePicture`, que monta o decorador hidden).
- `go/internal/teamapi/channel_image_apply_test.go`,
  `go/internal/remote/channel_image_apply_test.go` — testes herméticos
  (fakes, TempDir, zero rede/chaves/userData real).

## Implementado vs. bloqueado

- **Implementado e testado**: tudo que é arquivo novo — builder com
  hidden filtering provado ponta a ponta (cru fail-open vs filtrado
  404 em GET/PUT/DELETE sobre canal real em TempDir), registro das 3
  rotas REF, matriz de gates do attach, dispatch REF pelos wrappers
  (fallthrough + GET streamado/PUT staged/DELETE + gate de claim),
  wiring WirePicture (nil desliga, producer alcança o REF), matriz do
  carimbo (streamed/inline/protocol 9/sem claim/id inválido/nil).
- **Bloqueado no coordenador (por desenho)**: o campo
  `FileMeta.RequestID`, o threading de `contentType` + bloco de
  dispatch + carimbo em `rpc.go` e a montagem no `daemon.go` são
  arquivos compartilhados — linhas exatas abaixo. Até esse lote,
  nada anuncia: `ChannelImageApplyStampFileRequestID` devolve o id
  para o call site atribuir (hoje só especificação testável via wire
  map), e anunciar `file-request-id-v1` sem o campo+carimbo seria falso.
- **Anunciadas por esta lane: NÃO** (nada fiado no daemon aqui). Com o
  Lote B aplicado, `WithChannelImageApply` anuncia
  `channel-picture-v1` + `file-request-id-v1` — e só com
  producer+rotas (file exige ainda o claim `FileRequestIDStampWired`,
  ver riscos).

## Linhas do coordenador (Lote B, lote único)

Âncoras conferidas em 2026-12-09 (daemon.go anda sendo editado por
lanes irmãs — conferir por snippet):

1. `go/internal/webrtc/frames.go` — em `FileMeta` (hoje L62-68), somar:
   ```go
   RequestID string `json:"requestId,omitempty"`
   ```
2. `go/internal/remote/rpc.go` — `handleRequest`: após
   `bodyTransferID := req.Payload.BodyTransferID` (L81) somar
   `contentType := req.Payload.ContentType`; trocar L90 por:
   ```go
   	peerCtx := g.peerContext(peerID, req)
   	status, bodyOut, file, after := g.dispatch(peerID, peerCtx, req.Payload.Method, path, query, body, bodyTransferID, contentType)
   	if file != nil {
   		if id := ChannelImageApplyStampFileRequestID(file, requestID, peerCtx); id != "" {
   			file.RequestID = id
   		}
   	}
   ```
   e a assinatura de `dispatch` (L130) ganha `contentType string`.
3. `go/internal/remote/rpc.go` — `dispatch`: após o bloco REF de
   attachments GET (termina L148) e antes do comentário
   instance-transfer (L150):
   ```go
   	if status, body, file, after, handled := g.ChannelImageApplyDispatchChannelImage(peerID, peer, method, path, query, contentType, bodyTransferID); handled {
   		return status, body, file, after
   	}
   ```
4. `go/internal/daemon/daemon.go` — logo após o bloco `WithChannels`
   (hoje L486-489; `channelStore`, `userData` L181 e `filepath` em
   escopo/importado):
   ```go
   	channelPicture, _ := teamapi.NewChannelImageApplyPicture(channelStore, teamapi.NewChanExtChannelImages(filepath.Join(userData, "avatars", "channels")), d.emitChannelsChanged, d.router)
   	if announced := d.router.WithChannelImageApply(teamapi.ChannelImageApplyDeps{Picture: channelPicture, FileRequestIDStampWired: true}); len(announced) > 0 {
   		d.logf("daemon: channel image attached: %v", announced)
   	}
   ```
   NÃO passar `ChannelPicture`/`FileRequestID:true` no `ChatHistoryDeps`
   (hoje L545-549) neste lote — o attach apply é a única porta de
   anúncio das duas; deixar o deps como está.
5. `go/internal/daemon/daemon.go` — no bloco `if d.remoteGlue != nil`
   (hoje L1094), ao lado de `SetInstanceBinary` (L1096) e antes de
   `Start()` (L1100):
   ```go
   			d.remoteGlue.ChannelImageApplyWirePicture(channelPicture, d.router)
   ```
   (decorador hidden, não a picture crua.) Efeito: anuncia
   `channel-picture-v1` + `file-request-id-v1`; GET/PUT/DELETE passam
   a servir bytes de verdade.

## Testes executados (PC, focados)

```sh
cd go
gofmt -w internal/teamapi/channel_image_apply_*.go internal/remote/channel_image_apply_*.go
GOMAXPROCS=4 go build ./internal/teamapi ./internal/remote   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/teamapi ./internal/remote     # VET_OK
GOMAXPROCS=4 go test ./internal/teamapi -run TestChannelImageApply -count=1 -v
# PASS AttachGates / PictureHiddenFiltering / StampFileMetaMap (7 subtests)  ok 0.017s
GOMAXPROCS=4 go test ./internal/remote -run TestChannelImageApply -count=1 -v
# PASS Dispatch / WirePicture / StampFileRequestID (8 subtests)  ok 0.009s
GOMAXPROCS=4 go test ./internal/teamapi -run 'TestChannelImageApply|TestChatFinal|TestChatWire' -count=1  # ok 0.046s
GOMAXPROCS=4 go test ./internal/remote -run 'TestChannelImageApply|TestChatFinal|TestChatWire' -count=1   # ok 0.019s
```

Nota honesta: durante a lane, builds focados falharam transitoriamente
por lanes irmãs editando o mesmo worktree (`mcp_signin_*`,
`memory_review_job.go`, `turns.go` — erros de redeclaração/campo
inexistente em arquivos alheios, todas autocorrigidas sem toque meu);
a rodada final acima (build+vet+testes focados das duas packages) é
verde. Pacote cheio (`go test ./internal/teamapi -count=1`) NÃO foi
rodado por regra da lane.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

- Lane channel_image_apply: Lote B da chat_final consolidado em
  adapters `channel_image_apply_*` sem tocar arquivos compartilhados —
  builder da picture com hidden filtering (uma instância, duas
  visões), attach único `WithChannelImageApply` que registra as 3
  rotas REF e anuncia `channel-picture-v1`+`file-request-id-v1` só
  com producer utilizável + rotas servidas (+claim do carimbo), e
  wrappers apply-named do dispatch REF e do carimbo requestId no
  remote. Testes herméticos 6/6 PASS nos dois pacotes, build/vet
  limpos. Falta só o lote do coordenador (campo em frames.go,
  dispatch+carimbo em rpc.go, montagem no daemon) — linhas exatas em
  docs/lanes/channel_image_apply.md; nada anunciado até lá.

## Riscos/divergências honestas

- O gate de `file-request-id-v1` exige, além do claim do carimbo, o
  producer da picture utilizável + rotas servidas (gate conjunto do
  Lote B, como no brief). É conservador: carimbo fiado sem picture
  anunciaria file-request-id só com um relaxamento futuro do gate —
  falso-negativo seguro, nunca falso-positivo.
- `FileRequestIDStampWired` é um claim booleano do coordenador (mesmo
  modelo de `ChatHistoryDeps.FileRequestID`): nada em runtime prova
  que o campo/carro foram fiados. A disciplina é o lote único das
  linhas 1-5; ligar o claim fora dele anuncia um carimbo que não
  trafega. Não empilhar com `FileRequestID:true` no ChatHistoryDeps.
- Até o campo existir em frames.go, o carimbo é só o id devolvido +
  wire map testado; nenhum byte de requestId vai à rede por esta lane.
- O attach delega o registro das rotas a `WithChatWireChannelPicture`
  (stubs honestos 400 no Router local); os bytes WebRTC dependem do
  bloco de dispatch do item 3 — anunciar antes dele (fora do lote)
  anunciaria rota que responde 400 ao app.
